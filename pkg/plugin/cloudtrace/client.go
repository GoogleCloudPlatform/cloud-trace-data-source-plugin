// Copyright 2023 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package cloudtrace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/auth/credentials"
	"cloud.google.com/go/compute/metadata"
	resourcemanager "cloud.google.com/go/resourcemanager/apiv3"
	resourcemanagerpb "cloud.google.com/go/resourcemanager/apiv3/resourcemanagerpb"
	trace "cloud.google.com/go/trace/apiv1"
	"cloud.google.com/go/trace/apiv1/tracepb"
	"github.com/grafana/grafana-plugin-sdk-go/backend/log"
	"golang.org/x/oauth2"
	"google.golang.org/api/impersonate"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	htransport "google.golang.org/api/transport/http"
	"google.golang.org/protobuf/types/known/timestamppb"

	cloudtracepb "cloud.google.com/go/trace/apiv1/tracepb"
)

const (
	testConnectionTimeWindow = time.Hour * 24 * 30 // 30 days
	cloudPlatformScope       = "https://www.googleapis.com/auth/cloud-platform"
	// DefaultUniverseDomain is the default Google Cloud universe domain.
	DefaultUniverseDomain = "googleapis.com"
)

// allowedUniverseDomains is the built-in allowlist of Google Cloud and
// sovereign cloud universe domains permitted in datasource configuration.
var allowedUniverseDomains = []string{
	DefaultUniverseDomain,
	"s3nsapis.fr",
}

// AllowedUniverseDomains returns a copy of the permitted universe domains.
func AllowedUniverseDomains() []string {
	return slices.Clone(allowedUniverseDomains)
}

// AllowedTokenURI returns the canonical OAuth2 token endpoint for the given
// allowed universe domain (defaulting to DefaultUniverseDomain when empty).
func AllowedTokenURI(universeDomain string) (string, error) {
	resolved, err := ResolveUniverseDomain(universeDomain)
	if err != nil {
		return "", err
	}
	if resolved == "" {
		resolved = DefaultUniverseDomain
	}
	return fmt.Sprintf("https://oauth2.%s/token", resolved), nil
}

// ResolveUniverseDomain validates a datasource-configured universeDomain
// against the built-in allowlist (AllowedUniverseDomains).
//
// Because datasource jsonData is writable by Grafana users with
// datasources:write, arbitrary universeDomain values would redirect
// credentialed requests to untrusted hosts. Only "" (meaning the default
// googleapis.com) or an exact match in allowedUniverseDomains is permitted.
func ResolveUniverseDomain(configured string) (string, error) {
	if configured == "" {
		return "", nil
	}
	if !slices.Contains(allowedUniverseDomains, configured) {
		return "", newValidationError("universeDomain is restricted to: %s", strings.Join(allowedUniverseDomains, ", "))
	}
	return configured, nil
}

// ErrNoTraces is returned by TestConnection when the project can be queried
// but has no traces in the last testConnectionTimeWindow.
var ErrNoTraces = errors.New("no traces found in the last 30 days")

// API implements the methods we need to query traces and list projects from GCP
type API interface {
	// ListTraces retrieves all traces matching some query filter up to the given limit
	ListTraces(context.Context, *TracesQuery) ([]*cloudtracepb.Trace, error)
	// GetTrace retrieves a trace matching a trace ID
	GetTrace(context.Context, *TraceQuery) (*cloudtracepb.Trace, error)
	// TestConnection queries for any trace from the given project
	TestConnection(ctx context.Context, projectID string) error
	// ListProjects returns the project IDs of all visible projects.
	// If query is non-empty it is forwarded to the Resource Manager search filter.
	ListProjects(ctx context.Context, query string) ([]string, error)
	// Close closes the underlying connection to the GCP API
	Close() error
}

// Client wraps a GCP trace client to fetch traces and spans,
// and a resourcemanager client to list projects
type Client struct {
	tClient *trace.Client
	rClient *resourcemanager.ProjectsClient
}

// universeDomainOpts always sets the universe domain explicitly. Without the
// option, the Google client libraries fall back to the
// GOOGLE_CLOUD_UNIVERSE_DOMAIN environment variable of the plugin process.
func universeDomainOpts(universeDomain string) []option.ClientOption {
	if universeDomain == "" {
		universeDomain = DefaultUniverseDomain
	}
	return []option.ClientOption{option.WithUniverseDomain(universeDomain)}
}

type metadataTokenProvider struct {
	client *metadata.Client
	scopes []string
}

// computeTokenMetadata is the token metadata cloud.google.com/go/auth sets on
// its own GCE metadata server tokens. The auth gRPC and HTTP transports skip
// their per-request universe-domain check for tokens marked this way, so
// without it every RPC would query the metadata server's universe domain.
var computeTokenMetadata = map[string]interface{}{
	"auth.google.tokenSource":    "compute-metadata",
	"auth.google.serviceAccount": "default",
}

// metadataUniverseDomainTimeout matches the timeout cloud.google.com/go/auth
// applies to universe domain lookups on the metadata server.
const metadataUniverseDomainTimeout = time.Second

func (p *metadataTokenProvider) Token(ctx context.Context) (*auth.Token, error) {
	suffix := "instance/service-accounts/default/token"
	if len(p.scopes) > 0 {
		v := url.Values{}
		v.Set("scopes", strings.Join(p.scopes, ","))
		suffix += "?" + v.Encode()
	}
	tokenJSON, err := p.client.GetWithContext(ctx, suffix)
	if err != nil {
		return nil, fmt.Errorf("metadata: cannot fetch token: %w", err)
	}
	var res struct {
		AccessToken  string `json:"access_token"`
		ExpiresInSec int    `json:"expires_in"`
		TokenType    string `json:"token_type"`
	}
	if err := json.Unmarshal([]byte(tokenJSON), &res); err != nil {
		return nil, fmt.Errorf("metadata: invalid token response: %w", err)
	}
	if res.AccessToken == "" || res.ExpiresInSec <= 0 {
		return nil, errors.New("metadata: incomplete token response")
	}
	return &auth.Token{
		Value:    res.AccessToken,
		Type:     res.TokenType,
		Expiry:   time.Now().Add(time.Duration(res.ExpiresInSec) * time.Second),
		Metadata: computeTokenMetadata,
	}, nil
}

// metadataUniverseDomainProvider reads the universe domain from the metadata
// server once and caches it (failed lookups are retried on the next call),
// like cloud.google.com/go/auth's own GCE universe domain provider.
type metadataUniverseDomainProvider struct {
	client *metadata.Client
	mu     sync.Mutex
	value  string
}

func (p *metadataUniverseDomainProvider) GetProperty(ctx context.Context) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.value != "" {
		return p.value, nil
	}
	ctx, cancel := context.WithTimeout(ctx, metadataUniverseDomainTimeout)
	defer cancel()
	ud, err := p.client.GetWithContext(ctx, "universe/universe-domain")
	if err != nil {
		var notDefined metadata.NotDefinedError
		if !errors.As(err, &notDefined) {
			return "", err
		}
		ud = ""
	}
	ud = strings.TrimSpace(ud)
	if ud == "" {
		ud = DefaultUniverseDomain
	}
	p.value = ud
	return ud, nil
}

func newMetadataCredentials(mc *metadata.Client, scopes []string) *auth.Credentials {
	tp := auth.NewCachedTokenProvider(&metadataTokenProvider{
		client: mc,
		scopes: slices.Clone(scopes),
	}, nil)
	return auth.NewCredentials(&auth.CredentialsOptions{
		TokenProvider: tp,
		ProjectIDProvider: auth.CredentialsPropertyFunc(func(ctx context.Context) (string, error) {
			return mc.ProjectIDWithContext(ctx)
		}),
		UniverseDomainProvider: &metadataUniverseDomainProvider{client: mc},
	})
}

// usesCertificateCredentialSource reports whether credsJSON is an
// external_account (workload identity federation) configuration whose subject
// token is an X.509 workload certificate.
func usesCertificateCredentialSource(credsJSON []byte) bool {
	var f struct {
		Type             string `json:"type"`
		CredentialSource *struct {
			Certificate json.RawMessage `json:"certificate"`
		} `json:"credential_source"`
	}
	if err := json.Unmarshal(credsJSON, &f); err != nil {
		return false
	}
	if f.Type != string(credentials.ExternalAccount) || f.CredentialSource == nil {
		return false
	}
	cert := strings.TrimSpace(string(f.CredentialSource.Certificate))
	return cert != "" && cert != "null"
}

func buildAuthCreds(jsonCreds []byte, universeDomain string, authHTTPClient, metadataHTTPClient *http.Client, scopes []string, useSelfSignedJWT bool) (*auth.Credentials, error) {
	detectOpts := &credentials.DetectOptions{
		Scopes:           scopes,
		Client:           authHTTPClient,
		UniverseDomain:   universeDomain,
		UseSelfSignedJWT: useSelfSignedJWT,
	}
	if jsonCreds != nil {
		return credentials.NewCredentialsFromJSON(credentials.ServiceAccount, jsonCreds, detectOpts)
	}
	creds, err := credentials.DetectDefault(detectOpts)
	if err != nil {
		return nil, err
	}
	// credentials.DetectDefault hardcodes UseDefaultClient: true on its GCE
	// metadata client (ignoring detectOpts.Client). When ADC resolves to the
	// compute metadata server (JSON is nil), replace it with a metadata.Client
	// backed by Grafana's SDK metadataHTTPClient so token fetches, project ID
	// lookups, and universe domain reads also use the SDK client.
	if creds.JSON() == nil {
		if metadataHTTPClient == nil {
			return nil, errors.New("metadata http client is required")
		}
		return newMetadataCredentials(metadata.NewClient(metadataHTTPClient), scopes), nil
	}
	// X.509 workload identity federation exchanges the workload certificate
	// with STS over mTLS. When DetectOptions.Client is set, the auth library
	// uses that client as is (without the certificate) for configurations that
	// use use_default_certificate_config, so the exchange fails. Only the auth
	// library can build the client with the certificate it resolves from the
	// certificate configuration, so rebuild these credentials without Client.
	if usesCertificateCredentialSource(creds.JSON()) {
		certOpts := *detectOpts
		certOpts.Client = nil
		return credentials.NewCredentialsFromJSON(credentials.ExternalAccount, creds.JSON(), &certOpts)
	}
	return creds, nil
}

// DefaultProject resolves the default GCP project from Application Default
// Credentials or the GCE metadata server using Grafana's SDK HTTP clients and
// verifies that a credential token can be obtained.
func DefaultProject(ctx context.Context, authHTTPClient, metadataHTTPClient *http.Client) (string, error) {
	if authHTTPClient == nil {
		return "", errors.New("auth http client is required")
	}
	if metadataHTTPClient == nil {
		return "", errors.New("metadata http client is required")
	}
	creds, err := buildAuthCreds(nil, "", authHTTPClient, metadataHTTPClient, trace.DefaultAuthScopes(), true)
	if err != nil {
		return "", err
	}
	tok, err := creds.Token(ctx)
	if err != nil {
		return "", err
	}
	if tok == nil || tok.Value == "" {
		return "", errors.New("credentials: failed to validate GCP credentials")
	}
	return creds.ProjectID(ctx)
}

func newClientPair(ctx context.Context, universeDomain string, traceAuthOpt, rmAuthOpt option.ClientOption) (*Client, error) {
	baseOpts := append([]option.ClientOption{
		option.WithUserAgent("googlecloud-trace-datasource"),
	}, universeDomainOpts(universeDomain)...)

	tOpts := append([]option.ClientOption{traceAuthOpt}, baseOpts...)
	client, err := trace.NewClient(ctx, tOpts...)
	if err != nil {
		return nil, err
	}
	rOpts := append([]option.ClientOption{rmAuthOpt}, baseOpts...)
	rClient, err := resourcemanager.NewProjectsClient(ctx, rOpts...)
	if err != nil {
		_ = client.Close()
		return nil, err
	}

	return &Client{
		tClient: client,
		rClient: rClient,
	}, nil
}

// NewClient creates a new Client using jsonCreds for authentication and routes
// outbound credential HTTP requests through httpClient.
func NewClient(ctx context.Context, jsonCreds []byte, universeDomain string, httpClient *http.Client) (*Client, error) {
	resolvedUD, err := ResolveUniverseDomain(universeDomain)
	if err != nil {
		return nil, err
	}
	if httpClient == nil {
		return nil, errors.New("http client is required")
	}
	tCreds, err := buildAuthCreds(jsonCreds, resolvedUD, httpClient, nil, trace.DefaultAuthScopes(), true)
	if err != nil {
		return nil, err
	}
	rCreds, err := buildAuthCreds(jsonCreds, resolvedUD, httpClient, nil, resourcemanager.DefaultAuthScopes(), true)
	if err != nil {
		return nil, err
	}
	return newClientPair(ctx, resolvedUD, option.WithAuthCredentials(tCreds), option.WithAuthCredentials(rCreds))
}

// NewClientWithGCE creates a new Client using ADC or GCE metadata for
// authentication, routing outbound HTTP through authHTTPClient and
// metadataHTTPClient.
func NewClientWithGCE(ctx context.Context, universeDomain string, authHTTPClient, metadataHTTPClient *http.Client) (*Client, error) {
	resolvedUD, err := ResolveUniverseDomain(universeDomain)
	if err != nil {
		return nil, err
	}
	if authHTTPClient == nil {
		return nil, errors.New("auth http client is required")
	}
	if metadataHTTPClient == nil {
		return nil, errors.New("metadata http client is required")
	}
	tCreds, err := buildAuthCreds(nil, resolvedUD, authHTTPClient, metadataHTTPClient, trace.DefaultAuthScopes(), true)
	if err != nil {
		return nil, err
	}
	rCreds, err := buildAuthCreds(nil, resolvedUD, authHTTPClient, metadataHTTPClient, resourcemanager.DefaultAuthScopes(), true)
	if err != nil {
		return nil, err
	}
	return newClientPair(ctx, resolvedUD, option.WithAuthCredentials(tCreds), option.WithAuthCredentials(rCreds))
}

// NewImpersonationTokenSource builds an OAuth2 token source for service account
// impersonation, routing token and IAMCredentials HTTP calls through
// authHTTPClient (and metadata calls through metadataHTTPClient when jsonCreds
// is nil).
func NewImpersonationTokenSource(ctx context.Context, jsonCreds []byte, impersonateSA string, universeDomain string, authHTTPClient, metadataHTTPClient *http.Client) (oauth2.TokenSource, error) {
	resolvedUD, err := ResolveUniverseDomain(universeDomain)
	if err != nil {
		return nil, err
	}
	if impersonateSA == "" {
		return nil, newValidationError("impersonate: a target service account must be provided")
	}
	if authHTTPClient == nil {
		return nil, errors.New("auth http client is required")
	}
	if authHTTPClient.Transport == nil {
		return nil, errors.New("auth http client transport is required")
	}
	if jsonCreds == nil && metadataHTTPClient == nil {
		return nil, errors.New("metadata http client is required")
	}

	baseCreds, err := buildAuthCreds(jsonCreds, resolvedUD, authHTTPClient, metadataHTTPClient, []string{cloudPlatformScope}, false)
	if err != nil {
		return nil, err
	}
	baseAuthOpts := append([]option.ClientOption{
		option.WithAuthCredentials(baseCreds),
		option.WithScopes(cloudPlatformScope),
	}, universeDomainOpts(resolvedUD)...)
	authTransport, err := htransport.NewTransport(ctx, authHTTPClient.Transport, baseAuthOpts...)
	if err != nil {
		return nil, err
	}
	// Preserve Grafana's SDK HTTP client settings (timeout, redirect policy,
	// underlying transport/TLS) while layering base credential authentication.
	impHTTPClient := *authHTTPClient
	impHTTPClient.Transport = authTransport

	impersonateOpts := append([]option.ClientOption{
		option.WithHTTPClient(&impHTTPClient),
	}, universeDomainOpts(resolvedUD)...)

	return impersonate.CredentialsTokenSource(ctx, impersonate.CredentialsConfig{
		TargetPrincipal: impersonateSA,
		Scopes:          []string{cloudPlatformScope},
	}, impersonateOpts...)
}

// NewClientWithImpersonation creates a new Client using service account impersonation.
func NewClientWithImpersonation(ctx context.Context, jsonCreds []byte, impersonateSA string, universeDomain string, authHTTPClient, metadataHTTPClient *http.Client) (*Client, error) {
	resolvedUD, err := ResolveUniverseDomain(universeDomain)
	if err != nil {
		return nil, err
	}
	ts, err := NewImpersonationTokenSource(ctx, jsonCreds, impersonateSA, resolvedUD, authHTTPClient, metadataHTTPClient)
	if err != nil {
		return nil, err
	}
	authOpt := option.WithTokenSource(ts)
	return newClientPair(ctx, resolvedUD, authOpt, authOpt)
}

// NewClientWithAccessToken creates a new Client using an access token for authentication.
// Since the datasource is re-created whenever the token changes, we can treat this token as static.
func NewClientWithAccessToken(ctx context.Context, accessToken string, universeDomain string) (*Client, error) {
	resolvedUD, err := ResolveUniverseDomain(universeDomain)
	if err != nil {
		return nil, err
	}
	authOpt := option.WithTokenSource(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: accessToken}))
	return newClientPair(ctx, resolvedUD, authOpt, authOpt)
}

// NewClientWithPassThrough creates a new Client using OAuth browser credentials
func NewClientWithPassThrough(ctx context.Context, headers map[string]string, universeDomain string) (*Client, error) {
	resolvedUD, err := ResolveUniverseDomain(universeDomain)
	if err != nil {
		return nil, err
	}
	token, found := strings.CutPrefix(headers["Authorization"], "Bearer ")
	if !found || token == "" {
		return nil, newValidationError("missing or invalid Authorization header")
	}

	authOpt := option.WithTokenSource(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token}))
	return newClientPair(ctx, resolvedUD, authOpt, authOpt)
}

// Close closes the underlying connection to the GCP API
func (c *Client) Close() error {
	c.rClient.Close()
	return c.tClient.Close()
}

// TracesQuery is the information from a Grafana query needed to query GCP for traces
type TracesQuery struct {
	ProjectID string
	Filter    string
	Limit     int64
	TimeRange TimeRange
}

// TraceQuery is the information from a Grafana query needed to query GCP for a trace
type TraceQuery struct {
	ProjectID string
	TraceID   string
}

// ListProjects returns the project IDs of all visible projects.
// If query is non-empty it is forwarded to the Resource Manager
// SearchProjects API which supports free-text search (AIP-160).
// Results are capped at maxProjects.
const maxProjects = 100

func (c *Client) ListProjects(ctx context.Context, query string) ([]string, error) {
	filter := ""
	if query != "" {
		filter = fmt.Sprintf("id:*%s* OR name:*%s*", query, query)
	}

	projectIDs := []string{}
	req := &resourcemanagerpb.SearchProjectsRequest{
		Query:    filter,
		PageSize: maxProjects,
	}
	it := c.rClient.SearchProjects(ctx, req)
	for {
		project, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, err
		}
		if project.State != resourcemanagerpb.Project_ACTIVE {
			continue
		}
		projectIDs = append(projectIDs, project.ProjectId)
		if len(projectIDs) >= maxProjects {
			break
		}
	}
	return projectIDs, nil
}

// TestConnection queries for any trace from the given project
func (c *Client) TestConnection(ctx context.Context, projectID string) error {
	start := time.Now()

	listCtx, cancel := context.WithTimeout(ctx, time.Duration(time.Minute*1))

	defer func() {
		cancel()
		log.DefaultLogger.Info("Finished testConnection", "duration", time.Since(start).String())
	}()

	it := c.tClient.ListTraces(listCtx, &cloudtracepb.ListTracesRequest{
		ProjectId: projectID,
		PageSize:  1,
		StartTime: timestamppb.New(time.Now().Add(-testConnectionTimeWindow)),
	})

	if listCtx.Err() != nil {
		return errors.New("timeout")
	}

	entry, err := it.Next()
	if err == iterator.Done {
		return ErrNoTraces
	}
	if err == context.DeadlineExceeded {
		return errors.New("list traces: timeout")
	}
	if err != nil {
		return fmt.Errorf("list traces: %w", err)
	}
	if entry == nil {
		return ErrNoTraces
	}

	return nil
}

const defaultListTracesLimit = 100

// ListTraces retrieves all traces matching some query filter up to the given limit
func (c *Client) ListTraces(ctx context.Context, q *TracesQuery) ([]*cloudtracepb.Trace, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = defaultListTracesLimit
	}
	// Never exceed the maximum page size
	pageSize := int32(math.Min(float64(limit), 1000))

	req := cloudtracepb.ListTracesRequest{
		ProjectId: q.ProjectID,
		Filter:    q.Filter,
		StartTime: timestamppb.New(q.TimeRange.From),
		EndTime:   timestamppb.New(q.TimeRange.To),
		OrderBy:   "start desc",
		PageSize:  pageSize,
		View:      tracepb.ListTracesRequest_ROOTSPAN,
	}

	start := time.Now()
	defer func() {
		log.DefaultLogger.Info("Finished listing traces", "duration", time.Since(start).String())
	}()

	it := c.tClient.ListTraces(ctx, &req)
	if it == nil {
		return nil, errors.New("nil response")
	}

	var i int64
	entries := []*cloudtracepb.Trace{}
	for {
		resp, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			LogSanitizedError("error getting page", err, "failed to list traces")
			return nil, err
		}

		entries = append(entries, resp)
		i++
		if i >= limit {
			break
		}
	}
	return entries, nil
}

// GetTrace retrieves a single trace given a trace ID
func (c *Client) GetTrace(ctx context.Context, q *TraceQuery) (*cloudtracepb.Trace, error) {
	req := cloudtracepb.GetTraceRequest{
		ProjectId: q.ProjectID,
		TraceId:   q.TraceID,
	}

	start := time.Now()
	defer func() {
		log.DefaultLogger.Info(fmt.Sprintf("Finished getting trace: %s", q.TraceID), "duration", time.Since(start).String())
	}()

	trace, err := c.tClient.GetTrace(ctx, &req)
	if err != nil {
		return nil, err
	}
	if trace == nil {
		return nil, errors.New("nil response")
	}

	return trace, nil
}
