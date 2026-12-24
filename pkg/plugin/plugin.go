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

package plugin

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"strings"
	"time"

	"cloud.google.com/go/trace/apiv1/tracepb"
	cloudtrace "github.com/GoogleCloudPlatform/cloud-trace-data-source-plugin/pkg/plugin/cloudtrace"
	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/grafana-plugin-sdk-go/backend/httpclient"
	"github.com/grafana/grafana-plugin-sdk-go/backend/instancemgmt"
	"github.com/grafana/grafana-plugin-sdk-go/backend/log"
	"github.com/grafana/grafana-plugin-sdk-go/backend/proxy"
	"github.com/grafana/grafana-plugin-sdk-go/data"
	"github.com/grafana/grafana-plugin-sdk-go/experimental/featuretoggles"
)

// Make sure CloudTraceDatasource implements required interfaces
var (
	_                     backend.QueryDataHandler      = (*CloudTraceDatasource)(nil)
	_                     backend.CheckHealthHandler    = (*CloudTraceDatasource)(nil)
	_                     instancemgmt.InstanceDisposer = (*CloudTraceDatasource)(nil)
	errMissingCredentials                               = errors.New("missing credentials")
	errMissingAccessToken                               = errors.New("missing access token")
)

const (
	privateKeyKey               = "privateKey"
	gceAuthentication           = "gce"
	jwtAuthentication           = "jwt"
	accessTokenAuthentication   = "accessToken"
	accessTokenKey              = "accessToken"
	oauthPassThruAuthentication = "oauthPassthrough"
	metadataDialTimeout         = 2 * time.Second
	metadataRequestTimeout      = 5 * time.Second
)

// gceDefaultProject resolves the default project from Application Default
// Credentials (on GCE, the metadata server). It is a variable so tests can stub it.
var gceDefaultProject = cloudtrace.DefaultProject

// config is the fields parsed from the front end
type config struct {
	AuthType                    string `json:"authenticationType"`
	ClientEmail                 string `json:"clientEmail"`
	DefaultProject              string `json:"defaultProject"`
	TokenURI                    string `json:"tokenUri"`
	ServiceAccountToImpersonate string `json:"serviceAccountToImpersonate"`
	UsingImpersonation          bool   `json:"usingImpersonation"`
	OAuthPassThru               bool   `json:"oauthPassThru"`
	UniverseDomain              string `json:"universeDomain"`
}

// toServiceAccountJSON creates the serviceAccountJSON bytes from the config
// fields. token_uri is pinned to the allowlisted universe's OAuth2 endpoint so
// a user with datasources:write cannot redirect SA-signed JWT assertions to an
// arbitrary host.
func (c config) toServiceAccountJSON(privateKey string) ([]byte, error) {
	resolvedUD, tokenURI, err := c.validateEndpoints()
	if err != nil {
		return nil, err
	}
	return json.Marshal(serviceAccountJSON{
		Type:           "service_account",
		ProjectID:      c.DefaultProject,
		PrivateKey:     privateKey,
		ClientEmail:    c.ClientEmail,
		TokenURI:       tokenURI,
		UniverseDomain: resolvedUD,
	})
}

// validateEndpoints rejects jsonData endpoint values that could cause Google
// client libraries to send credentials to an untrusted host. jsonData is
// writable by any Grafana user with datasources:write, so universeDomain must
// be empty or in cloudtrace.AllowedUniverseDomains, and tokenUri must be empty
// or the matching https://oauth2.<universeDomain>/token endpoint.
func (c config) validateEndpoints() (resolvedUD string, tokenURI string, err error) {
	resolvedUD, err = cloudtrace.ResolveUniverseDomain(c.UniverseDomain)
	if err != nil {
		return "", "", err
	}
	tokenURI, err = cloudtrace.AllowedTokenURI(resolvedUD)
	if err != nil {
		return "", "", err
	}
	if c.TokenURI != "" && c.TokenURI != tokenURI {
		return "", "", fmt.Errorf("tokenUri is restricted to %q", tokenURI)
	}
	return resolvedUD, tokenURI, nil
}

// serviceAccountJSON is the expected structure of a GCP Service Account credentials file
// We mainly want to be able to pull out ProjectID to use as a default
type serviceAccountJSON struct {
	Type           string `json:"type"`
	ProjectID      string `json:"project_id"`
	PrivateKey     string `json:"private_key"`
	ClientEmail    string `json:"client_email"`
	TokenURI       string `json:"token_uri"`
	UniverseDomain string `json:"universe_domain,omitempty"`
}

// resolveAuthType sets conf.AuthType (and conf.OAuthPassThru) to the
// authentication method the plugin actually uses. NewCloudTraceDatasource and
// CheckHealth share it so the health check validates the same settings that
// queries use:
//   - a missing authentication type means JWT;
//   - a stored access token overrides the configured type;
//   - OAuth passthrough is used when either its type or its flag is set.
func resolveAuthType(conf *config, secureJSONData map[string]string) {
	if conf.AuthType == "" {
		conf.AuthType = jwtAuthentication
	}
	if accessToken, ok := secureJSONData[accessTokenKey]; ok && accessToken != "" {
		conf.AuthType = accessTokenAuthentication
	}
	if conf.AuthType == oauthPassThruAuthentication || conf.OAuthPassThru {
		conf.AuthType = oauthPassThruAuthentication
		conf.OAuthPassThru = true
	}
}

// contextWithoutProxyConfig returns ctx with the server-level Secure SOCKS
// Proxy enablement key stripped so settings.HTTPClientOptions does not parse or
// fail on malformed server proxy settings (this datasource does not enable PDC).
func contextWithoutProxyConfig(ctx context.Context) context.Context {
	cfg := backend.GrafanaConfigFromContext(ctx)
	if cfg == nil {
		return ctx
	}
	src := cfg.Config()
	if len(src) == 0 {
		return ctx
	}
	copied := make(map[string]string, len(src))
	for k, v := range src {
		if k == proxy.PluginSecureSocksProxyEnabled {
			continue
		}
		copied[k] = v
	}
	return backend.WithGrafanaConfig(ctx, backend.NewGrafanaCfg(copied))
}

// buildAuthHTTPClient builds the scoped Grafana SDK HTTP client used for Google
// authentication requests (JWT, ADC/WIF, and service account impersonation).
func buildAuthHTTPClient(ctx context.Context, settings backend.DataSourceInstanceSettings) (*http.Client, error) {
	httpOpts, err := settings.HTTPClientOptions(contextWithoutProxyConfig(ctx))
	if err != nil {
		return nil, fmt.Errorf("get http client options: %w", err)
	}
	// Scope strictly to timeouts and server TLS 1.3 policy so datasource
	// BasicAuth, custom HTTP headers, or tlsSkipVerify never apply to Google
	// OAuth2 / IAMCredentials token requests.
	authHTTPOpts := httpclient.Options{
		Timeouts: httpOpts.Timeouts,
	}
	if cfg := backend.GrafanaConfigFromContext(ctx); cfg != nil && cfg.FeatureToggles().IsEnabled(featuretoggles.PluginsForceTLS13) {
		authHTTPOpts.TLS = &httpclient.TLSOptions{
			MinVersion: tls.VersionTLS13,
			MaxVersion: tls.VersionTLS13,
		}
	}
	return newCredentialHTTPClient(authHTTPOpts)
}

// credentialClientMiddlewares returns the SDK default middlewares without
// ContextualMiddleware (and without BasicAuth, CustomHeaders and
// ResponseLimit, which have nothing to apply here). Middlewares attached to a
// request context, such as the SDK's HAR capture for Grafana diagnostics
// bundles, record request and response bodies, and credential traffic must
// never reach them: token responses carry access tokens, and user credential
// refresh requests carry the refresh token and client secret.
func credentialClientMiddlewares() []httpclient.Middleware {
	return []httpclient.Middleware{
		httpclient.TracingMiddleware(nil),
		httpclient.DataSourceMetricsMiddleware(),
		httpclient.UserAgentMiddleware(),
		httpclient.ErrorSourceMiddleware(),
	}
}

// idleClosingTransport lets http.Client.CloseIdleConnections reach the SDK
// client's underlying *http.Transport: the SDK middleware chain (a
// RoundTripperFunc) does not implement CloseIdleConnections itself.
type idleClosingTransport struct {
	http.RoundTripper
	base *http.Transport
}

func (t *idleClosingTransport) CloseIdleConnections() {
	t.base.CloseIdleConnections()
}

// newCredentialHTTPClient builds a Grafana SDK HTTP client for credential and
// metadata traffic with credentialClientMiddlewares.
func newCredentialHTTPClient(opts httpclient.Options) (*http.Client, error) {
	opts.Middlewares = credentialClientMiddlewares()
	var base *http.Transport
	configure := opts.ConfigureTransport
	opts.ConfigureTransport = func(o httpclient.Options, transport *http.Transport) {
		if configure != nil {
			configure(o, transport)
		}
		base = transport
	}
	client, err := httpclient.New(opts)
	if err != nil {
		return nil, err
	}
	if base != nil {
		client.Transport = &idleClosingTransport{RoundTripper: client.Transport, base: base}
	}
	return client, nil
}

// buildMetadataHTTPClient builds the Grafana SDK HTTP client used for link-local
// GCE metadata server lookups (169.254.169.254). Timeouts are capped to fail
// fast on non-GCE hosts and HTTP_PROXY is disabled, matching
// cloud.google.com/go/compute/metadata's defaults.
func buildMetadataHTTPClient(ctx context.Context, settings backend.DataSourceInstanceSettings) (*http.Client, error) {
	httpOpts, err := settings.HTTPClientOptions(contextWithoutProxyConfig(ctx))
	if err != nil {
		return nil, fmt.Errorf("get http client options: %w", err)
	}
	timeouts := httpclient.DefaultTimeoutOptions
	if httpOpts.Timeouts != nil {
		timeouts = *httpOpts.Timeouts
	}
	if timeouts.DialTimeout == 0 || timeouts.DialTimeout > metadataDialTimeout {
		timeouts.DialTimeout = metadataDialTimeout
	}
	if timeouts.Timeout == 0 || timeouts.Timeout > metadataRequestTimeout {
		timeouts.Timeout = metadataRequestTimeout
	}
	return newCredentialHTTPClient(httpclient.Options{
		Timeouts: &timeouts,
		ConfigureTransport: func(_ httpclient.Options, transport *http.Transport) {
			transport.Proxy = nil
		},
	})
}

// NewCloudTraceDatasource creates a new datasource instance.
func NewCloudTraceDatasource(ctx context.Context, settings backend.DataSourceInstanceSettings) (instancemgmt.Instance, error) {
	var conf config
	if err := json.Unmarshal(settings.JSONData, &conf); err != nil {
		return nil, fmt.Errorf("unmarshal: %w", err)
	}

	resolveAuthType(&conf, settings.DecryptedSecureJSONData)

	resolvedUD, _, err := conf.validateEndpoints()
	if err != nil {
		return nil, err
	}
	conf.UniverseDomain = resolvedUD

	authHTTPClient, err := buildAuthHTTPClient(ctx, settings)
	if err != nil {
		return nil, setupError("configure http client", err, httpSettingsErrorMessage)
	}
	metadataHTTPClient, err := buildMetadataHTTPClient(ctx, settings)
	if err != nil {
		return nil, setupError("configure metadata http client", err, httpSettingsErrorMessage)
	}

	// For OAuth passthrough, we don't create a persistent client.
	// Instead, a per-request client is created using the forwarded token.
	if conf.AuthType == oauthPassThruAuthentication {
		return &CloudTraceDatasource{
			oauthPassThrough:   true,
			universeDomain:     conf.UniverseDomain,
			authHTTPClient:     authHTTPClient,
			metadataHTTPClient: metadataHTTPClient,
		}, nil
	}

	var client_err error
	var client *cloudtrace.Client

	switch conf.AuthType {
	case jwtAuthentication:
		privateKey, ok := settings.DecryptedSecureJSONData[privateKeyKey]
		if !ok || privateKey == "" {
			return nil, errMissingCredentials
		}

		serviceAccount, err := conf.toServiceAccountJSON(privateKey)
		if err != nil {
			return nil, fmt.Errorf("create credentials: %w", err)
		}
		if conf.UsingImpersonation {
			client, client_err = cloudtrace.NewClientWithImpersonation(context.TODO(), serviceAccount, conf.ServiceAccountToImpersonate, conf.UniverseDomain, authHTTPClient, nil)
		} else {
			client, client_err = cloudtrace.NewClient(context.TODO(), serviceAccount, conf.UniverseDomain, authHTTPClient)
		}
	case gceAuthentication:
		if conf.UsingImpersonation {
			client, client_err = cloudtrace.NewClientWithImpersonation(context.TODO(), nil, conf.ServiceAccountToImpersonate, conf.UniverseDomain, authHTTPClient, metadataHTTPClient)
		} else {
			client, client_err = cloudtrace.NewClientWithGCE(context.TODO(), conf.UniverseDomain, authHTTPClient, metadataHTTPClient)
		}
	case accessTokenAuthentication:
		accessToken, ok := settings.DecryptedSecureJSONData[accessTokenKey]
		if !ok || accessToken == "" {
			return nil, errMissingAccessToken
		}
		client, client_err = cloudtrace.NewClientWithAccessToken(context.TODO(), accessToken, conf.UniverseDomain)
	default:
		return nil, fmt.Errorf("unknown authentication type: %s", conf.AuthType)
	}

	if client_err != nil {
		return nil, setupError("create client", client_err, clientInitErrorMessage)
	}

	return &CloudTraceDatasource{
		client:             client,
		universeDomain:     conf.UniverseDomain,
		authHTTPClient:     authHTTPClient,
		metadataHTTPClient: metadataHTTPClient,
	}, nil
}

// setupError returns a datasource creation error that carries only a sanitized
// message. Creating a datasource sends nothing to Google, so when that message
// is a generic one, the cause is a local settings or file error (for example a
// missing credentials file). It is logged here because nothing else would report
// it. Private key parsing errors have their own message and are never logged as
// is.
func setupError(step string, err error, fallback string) error {
	msg := cloudtrace.SanitizeError(err, fallback)
	if msg == fallback || msg == cloudtrace.AuthErrorMessage {
		log.DefaultLogger.Error("failed to set up the data source", "step", step, "error", localErrorCause(err))
	}
	return fmt.Errorf("%s: %s", step, msg)
}

// localErrorCause returns the text of a datasource creation error for the server
// log. File errors quote the configured path, which is the secret itself when a
// key was pasted where its path belongs, so only the system's reason is kept.
func localErrorCause(err error) string {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return "cannot read the configured file: " + pathErr.Err.Error()
	}
	return err.Error()
}

// CloudTraceDatasource is an example datasource which can respond to data queries, reports
// its health and has streaming skills.
type CloudTraceDatasource struct {
	client             cloudtrace.API
	oauthPassThrough   bool
	universeDomain     string
	authHTTPClient     *http.Client
	metadataHTTPClient *http.Client
}

// Dispose here tells plugin SDK that plugin wants to clean up resources when a new instance
// created. As soon as datasource settings change detected by SDK old datasource instance will
// be disposed and a new one will be created using NewSampleDatasource factory function.
func (d *CloudTraceDatasource) Dispose() {
	if d.client != nil {
		if err := d.client.Close(); err != nil {
			cloudtrace.LogSanitizedError("failed closing client", err, defaultErrorMessage)
		}
	}
	if d.authHTTPClient != nil {
		d.authHTTPClient.CloseIdleConnections()
	}
	if d.metadataHTTPClient != nil {
		d.metadataHTTPClient.CloseIdleConnections()
	}
}

// jsonErrorBody returns a JSON-encoded body with a "message" field so that
// Grafana's frontend can surface the actual error text instead of the generic
// "Unexpected error" fallback.
func jsonErrorBody(msg string) []byte {
	b, _ := json.Marshal(map[string]string{"message": msg})
	return b
}

// CallResource fetches some resource from GCP using the data source's credentials
//
// Currently only projects are fetched, other requests receive a 404
func (d *CloudTraceDatasource) CallResource(ctx context.Context, req *backend.CallResourceRequest, sender backend.CallResourceResponseSender) error {
	// log.DefaultLogger.Info("CallResource called")

	client := d.client

	if d.oauthPassThrough {
		headers := make(map[string]string)
		for k, v := range req.Headers {
			if strings.EqualFold(k, "Authorization") {
				headers["Authorization"] = v[0]
				break
			}
		}
		oauthClient, err := d.CreateOauthClient(ctx, headers)
		if err != nil {
			return sender.Send(&backend.CallResourceResponse{
				Status: http.StatusBadGateway,
				Body:   jsonErrorBody(sanitizeErrorMessage(err)),
			})
		}
		client = oauthClient
		defer client.Close()
	}

	var body []byte

	// Right now we only support calls to `gceDefaultProject` and `/projects`
	resource := req.Path

	if resource == "gceDefaultProject" {
		proj, err := gceDefaultProject(ctx, d.authHTTPClient, d.metadataHTTPClient)
		if err != nil {
			sanitized := cloudtrace.LogSanitizedError("problem getting GCE default project", err, gceDefaultProjectErrorMessage)
			return sender.Send(&backend.CallResourceResponse{
				Status: http.StatusBadGateway,
				Body:   jsonErrorBody(sanitized),
			})
		}
		body, err = json.Marshal(proj)
		if err != nil {
			return sender.Send(&backend.CallResourceResponse{
				Status: http.StatusInternalServerError,
				Body:   jsonErrorBody("Unable to create response"),
			})
		}
	} else if strings.ToLower(resource) != "projects" {
		return sender.Send(&backend.CallResourceResponse{
			Status: http.StatusNotFound,
			Body:   jsonErrorBody("No such path"),
		})
	} else {
		reqUrl, err := url.Parse(req.URL)
		if err != nil {
			return sender.Send(&backend.CallResourceResponse{
				Status: http.StatusBadRequest,
				Body:   jsonErrorBody("Invalid request URL"),
			})
		}
		searchQuery := reqUrl.Query().Get("query")

		projects, err := client.ListProjects(ctx, searchQuery)
		if err != nil {
			sanitized := cloudtrace.LogSanitizedError("problem listing projects", err, defaultErrorMessage)
			return sender.Send(&backend.CallResourceResponse{
				Status: http.StatusBadGateway,
				Body:   jsonErrorBody(sanitized),
			})
		}

		body, err = json.Marshal(projects)
		if err != nil {
			return sender.Send(&backend.CallResourceResponse{
				Status: http.StatusInternalServerError,
				Body:   jsonErrorBody("Unable to create response"),
			})
		}
	}

	return sender.Send(&backend.CallResourceResponse{
		Status: http.StatusOK,
		Body:   body,
	})
}

// QueryData handles multiple queries and returns multiple responses.
// req contains the queries []DataQuery (where each query contains RefID as a unique identifier).
// The QueryDataResponse contains a map of RefID to the response for each query, and each response
// contains Frames ([]*Frame).
func (d *CloudTraceDatasource) QueryData(ctx context.Context, req *backend.QueryDataRequest) (*backend.QueryDataResponse, error) {
	// log.DefaultLogger.Info("QueryData called")
	client := d.client

	if d.oauthPassThrough {
		oauthClient, err := d.CreateOauthClient(ctx, req.Headers)
		if err != nil {
			response := backend.NewQueryDataResponse()
			for _, q := range req.Queries {
				response.Responses[q.RefID] = backend.DataResponse{
					Error: fmt.Errorf("%s", sanitizeErrorMessage(err)),
				}
			}
			return response, nil
		}
		client = oauthClient
		defer client.Close()
	}

	// create response struct
	response := backend.NewQueryDataResponse()

	// loop over queries and execute them individually.
	for _, q := range req.Queries {
		res := d.query(ctx, req.PluginContext, q, client)

		// save the response in a hashmap
		// based on with RefID as identifier
		response.Responses[q.RefID] = res
	}

	return response, nil
}

// queryModel is the fields needed to query from Grafana
type queryModel struct {
	TraceID       string `json:"traceId"`
	QueryText     string `json:"queryText"`
	QueryType     string `json:"queryType"`
	ProjectID     string `json:"projectId"`
	MaxDataPoints int    `json:"MaxDataPoints"`
}

func (d *CloudTraceDatasource) query(ctx context.Context, pCtx backend.PluginContext, query backend.DataQuery, client cloudtrace.API) backend.DataResponse {
	response := backend.DataResponse{}

	var q queryModel
	response.Error = json.Unmarshal(query.JSON, &q)
	if response.Error != nil {
		return response
	}

	if q.QueryType == "traceID" && strings.TrimSpace(q.TraceID) != "" {
		f, err := d.getTraceSpanFrame(ctx, q, client)
		if err != nil {
			response.Error = fmt.Errorf("trace query: %s", sanitizeErrorMessage(err))
			return response
		}

		response.Frames = append(response.Frames, f)
	}

	if q.QueryType == "" {
		f, err := d.getTracesTableFrame(ctx, q, query, client)
		if err != nil {
			response.Error = fmt.Errorf("filter query: %s", sanitizeFilterQueryError(err))
			return response
		}

		response.Frames = append(response.Frames, f)
	}

	return response
}

func (d *CloudTraceDatasource) getTraceSpanFrame(ctx context.Context, q queryModel, client cloudtrace.API) (*data.Frame, error) {
	clientRequest := cloudtrace.TraceQuery{
		ProjectID: q.ProjectID,
		TraceID:   q.TraceID,
	}

	trace, err := client.GetTrace(ctx, &clientRequest)
	if err != nil {
		return nil, err
	}

	f := createTraceSpanFrame(trace)

	return f, nil
}

// formatSpanID converts a Cloud Trace v1 uint64 span ID into the canonical
// 16-character zero-padded lowercase hexadecimal string used by Cloud Trace v2,
// OpenTelemetry, GCP Console Trace Explorer, and Cloud Logging.
func formatSpanID(id uint64) string {
	return fmt.Sprintf("%016x", id)
}

func createTraceSpanFrame(trace *tracepb.Trace) *data.Frame {
	// Create one frame for all trace/spans
	f := data.NewFrame(trace.GetTraceId())
	f.Meta = &data.FrameMeta{}
	f.Meta.PreferredVisualization = data.VisTypeTrace

	// Create one set of fields for all trace/spans
	traceIDField := data.NewField("traceID", nil, []string{})
	spanIDField := data.NewField("spanID", nil, []string{})
	parentSpanIDField := data.NewField("parentSpanID", nil, []string{})
	operationNameField := data.NewField("operationName", nil, []string{})
	serviceNameField := data.NewField("serviceName", nil, []string{})
	serviceTagsField := data.NewField("serviceTags", nil, []json.RawMessage{})
	startTimeField := data.NewField("startTime", nil, []time.Time{})
	durationField := data.NewField("duration", nil, []float64{})
	tagsField := data.NewField("tags", nil, []json.RawMessage{})
	kindField := data.NewField("kind", nil, []string{})
	statusCodeField := data.NewField("statusCode", nil, []int64{})
	statusMessageField := data.NewField("statusMessage", nil, []string{})
	stackTracesField := data.NewField("stackTraces", nil, []*json.RawMessage{})

	// Add values to each field for each span
	for _, s := range trace.Spans {
		serviceTags, spanTags, err := cloudtrace.GetTags(s)
		if err != nil {
			log.DefaultLogger.Warn("failed getting span tags", "error", err)
			continue
		}
		tagsField.Append(spanTags)
		serviceTagsField.Append(serviceTags)

		traceIDField.Append(trace.GetTraceId())
		spanIDField.Append(formatSpanID(s.GetSpanId()))
		if parentID := s.GetParentSpanId(); parentID != 0 {
			parentSpanIDField.Append(formatSpanID(parentID))
		} else {
			parentSpanIDField.Append("")
		}
		operationNameField.Append(cloudtrace.GetSpanOperationName(s))
		serviceNameField.Append(cloudtrace.GetServiceName(s))
		startTimeField.Append(s.GetStartTime().AsTime())
		durationField.Append(spanDurationMillis(s))

		statusCode, statusMessage := cloudtrace.GetStatus(s)
		statusCodeField.Append(statusCode)
		statusMessageField.Append(statusMessage)
		kindField.Append(cloudtrace.GetSpanKind(s))
		stackTracesField.Append(cloudtrace.GetStackTraces(s))
	}

	f.Fields = append(f.Fields,
		traceIDField,
		parentSpanIDField,
		spanIDField,
		serviceNameField,
		operationNameField,
		serviceTagsField,
		tagsField,
		startTimeField,
		durationField,
		kindField,
		statusCodeField,
		statusMessageField,
		stackTracesField,
	)

	return f
}

// spanDurationMillis returns the span duration in milliseconds, or 0 when the
// span has no start or end time. Without the check, a missing end time would be
// read as the Unix epoch and produce a large negative duration.
func spanDurationMillis(s *tracepb.TraceSpan) float64 {
	if s.GetStartTime() == nil || s.GetEndTime() == nil {
		return 0
	}
	return float64(s.GetEndTime().AsTime().UnixMicro()-s.GetStartTime().AsTime().UnixMicro()) / 1000
}

func (d *CloudTraceDatasource) getTracesTableFrame(ctx context.Context, q queryModel, dQuery backend.DataQuery, client cloudtrace.API) (*data.Frame, error) {
	filter, err := cloudtrace.GetListTracesFilter(q.QueryText)
	if err != nil {
		return nil, err
	}

	clientRequest := cloudtrace.TracesQuery{
		ProjectID: q.ProjectID,
		Filter:    filter,
		Limit:     dQuery.MaxDataPoints,
		TimeRange: cloudtrace.TimeRange{
			From: dQuery.TimeRange.From,
			To:   dQuery.TimeRange.To,
		},
	}

	traces, err := client.ListTraces(ctx, &clientRequest)
	if err != nil {
		return nil, err
	}

	f := createTracesTableFrame(traces)

	return f, nil
}

func createTracesTableFrame(traces []*tracepb.Trace) *data.Frame {
	// Create one frame for all traces
	f := data.NewFrame("traceTable")
	f.Meta = &data.FrameMeta{}
	f.Meta.PreferredVisualization = data.VisTypeTable

	// Create one set of fields for all traces
	tableTraceIDField := data.NewField("Trace ID", nil, []string{})
	tableTraceNameField := data.NewField("Trace name", nil, []string{})
	tableStartTimeField := data.NewField("Start time", nil, []*time.Time{})
	tableLatencyField := data.NewField("Latency", nil, []*int64{})
	tableLatencyField.Config = &data.FieldConfig{
		Unit: "ms",
	}

	// Add values to each field for each trace
	for _, t := range traces {
		if t == nil {
			continue
		}
		tableTraceIDField.Append(t.TraceId)

		spans := t.GetSpans()
		if len(spans) < 1 {
			// Cloud Trace v1 ListTraces(View: ROOTSPAN) can return traces with no
			// root span (e.g. partial or externally propagated traces). Keep the
			// trace row with empty metadata so all columns stay aligned and the
			// user can still click through to GetTrace.
			log.DefaultLogger.Warn("trace returned without root span", "traceID", t.TraceId)
			tableTraceNameField.Append("")
			tableStartTimeField.Append(nil)
			tableLatencyField.Append(nil)
			continue
		}

		rootSpan := spans[0]
		tableTraceNameField.Append(cloudtrace.GetTraceName(rootSpan))
		var startTime *time.Time
		var latency *int64
		if rootSpan.GetStartTime() != nil {
			st := rootSpan.GetStartTime().AsTime()
			startTime = &st
			if rootSpan.GetEndTime() != nil {
				lat := rootSpan.GetEndTime().AsTime().UnixMilli() - st.UnixMilli()
				latency = &lat
			}
		}
		tableStartTimeField.Append(startTime)
		tableLatencyField.Append(latency)
	}

	f.Fields = append(f.Fields,
		tableTraceIDField,
		tableTraceNameField,
		tableStartTimeField,
		tableLatencyField,
	)

	return f
}

// CheckHealth handles health checks sent from Grafana to the plugin.
// The main use case for these health checks is the test button on the
// datasource configuration page which allows users to verify that
// a datasource is working as expected.
func (d *CloudTraceDatasource) CheckHealth(ctx context.Context, req *backend.CheckHealthRequest) (*backend.CheckHealthResult, error) {
	settings := req.PluginContext.DataSourceInstanceSettings

	var conf config
	if err := json.Unmarshal(settings.JSONData, &conf); err != nil {
		log.DefaultLogger.Error("failed to parse configuration", "error", err)
		return healthError("failed to parse configuration"), nil
	}
	resolveAuthType(&conf, settings.DecryptedSecureJSONData)

	if conf.DefaultProject == "" && conf.AuthType == gceAuthentication {
		proj, err := gceDefaultProject(ctx, d.authHTTPClient, d.metadataHTTPClient)
		if err != nil {
			cloudtrace.LogSanitizedError("failed to get GCE default project", err, gceDefaultProjectErrorMessage)
			return healthError(gceDefaultProjectErrorMessage), nil
		}
		conf.DefaultProject = proj
	}
	if conf.DefaultProject == "" && conf.OAuthPassThru {
		return healthError("Please define a default project for OAuth authentication"), nil
	}
	if conf.DefaultProject == "" {
		return healthError(missingDefaultProjectMessage(conf.AuthType)), nil
	}

	client := d.client
	if d.oauthPassThrough {
		oauthClient, err := d.CreateOauthClient(ctx, req.Headers)
		if err != nil {
			cloudtrace.LogSanitizedError("failed to create OAuth client", err, defaultErrorMessage)
			return healthError(healthAuthErrorMessage), nil
		}
		client = oauthClient
		defer client.Close()
	}

	if err := client.TestConnection(ctx, conf.DefaultProject); err != nil {
		if errors.Is(err, cloudtrace.ErrNoTraces) {
			// The project is reachable and readable; it just has no recent traces.
			return &backend.CheckHealthResult{
				Status:  backend.HealthStatusOk,
				Message: fmt.Sprintf("Successfully connected to GCP project %s, but %s", conf.DefaultProject, cloudtrace.ErrNoTraces),
			}, nil
		}
		cloudtrace.LogSanitizedError("failed to run test query", err, healthTestErrorMessage)
		return healthError(sanitizeHealthError(err)), nil
	}

	return &backend.CheckHealthResult{
		Status:  backend.HealthStatusOk,
		Message: fmt.Sprintf("Successfully queried traces from GCP project %s", conf.DefaultProject),
	}, nil
}

func healthError(message string) *backend.CheckHealthResult {
	return &backend.CheckHealthResult{
		Status:  backend.HealthStatusError,
		Message: message,
	}
}

// missingDefaultProjectMessage explains how to fix a health check that has no
// project to query, instead of surfacing the API's "projects/" InvalidArgument.
func missingDefaultProjectMessage(authType string) string {
	if authType == gceAuthentication {
		return "No default project found: neither the GCE metadata server nor Application Default Credentials " +
			"provided one (user credentials from `gcloud auth application-default login` have no project). " +
			"Set Default project in the data source settings."
	}
	return "No default project configured. Set the default project in the data source settings."
}

const (
	htmlErrorMessage              = cloudtrace.HTMLErrorMessage
	healthAuthErrorMessage        = cloudtrace.AuthErrorMessage
	healthTestErrorMessage        = "failed to run test query; check the configured credentials and data source settings"
	defaultErrorMessage           = "request failed; check the configured credentials and data source settings"
	gceDefaultProjectErrorMessage = "failed to get GCE default project; check the configured credentials or set Default project in the data source settings"
	clientInitErrorMessage        = "failed to initialize the configured credentials; check the data source settings"
	httpSettingsErrorMessage      = "invalid data source HTTP settings"
)

// sanitizeHealthError formats an error for CheckHealth without returning or
// logging raw upstream error text (such as OAuth token endpoint response bodies,
// HTML pages, internal transport details, or gRPC DebugInfo).
func sanitizeHealthError(err error) string {
	sanitized := cloudtrace.SanitizeError(err, healthTestErrorMessage)
	if strings.HasPrefix(sanitized, "rpc error:") || sanitized == cloudtrace.TimeoutErrorMessage {
		return "failed to run test query: " + sanitized
	}
	return sanitized
}

// sanitizeErrorMessage cleans up raw upstream error messages before they are
// logged or returned in resource and query responses.
func sanitizeErrorMessage(err error) string {
	return cloudtrace.SanitizeError(err, defaultErrorMessage)
}

// sanitizeFilterQueryError is sanitizeErrorMessage plus advice for trace
// searches that timed out.
func sanitizeFilterQueryError(err error) string {
	msg := sanitizeErrorMessage(err)
	if msg == cloudtrace.TimeoutErrorMessage {
		msg += "; try a shorter time range or a more specific filter"
	}
	return msg
}

func wrapOAuthClientError(err error) error {
	var ve *cloudtrace.ValidationError
	if errors.As(err, &ve) {
		return fmt.Errorf("create oauth client: %w", err)
	}
	return fmt.Errorf("create oauth client: %s", sanitizeErrorMessage(err))
}

func (d *CloudTraceDatasource) CreateOauthClient(ctx context.Context, headers map[string]string) (*cloudtrace.Client, error) {
	resolvedUD, err := cloudtrace.ResolveUniverseDomain(d.universeDomain)
	if err != nil {
		return nil, wrapOAuthClientError(err)
	}
	client, err := cloudtrace.NewClientWithPassThrough(ctx, headers, resolvedUD)
	if err != nil {
		return nil, wrapOAuthClientError(err)
	}

	return client, nil
}
