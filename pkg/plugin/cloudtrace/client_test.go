// Copyright 2026 Google LLC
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
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/compute/metadata"
	trace "cloud.google.com/go/trace/apiv1"
	"cloud.google.com/go/trace/apiv1/tracepb"
	"github.com/grafana/grafana-plugin-sdk-go/backend/log"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

type fakeTraceServer struct {
	tracepb.UnimplementedTraceServiceServer
	listTracesFn func(context.Context, *tracepb.ListTracesRequest) (*tracepb.ListTracesResponse, error)
}

func (f *fakeTraceServer) ListTraces(ctx context.Context, req *tracepb.ListTracesRequest) (*tracepb.ListTracesResponse, error) {
	return f.listTracesFn(ctx, req)
}

func newTestTraceClient(t *testing.T, srv tracepb.TraceServiceServer) *Client {
	t.Helper()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	grpcServer := grpc.NewServer()
	tracepb.RegisterTraceServiceServer(grpcServer, srv)
	go func() {
		_ = grpcServer.Serve(lis)
	}()
	t.Cleanup(func() {
		grpcServer.Stop()
		_ = lis.Close()
	})

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = conn.Close()
	})

	tClient, err := trace.NewClient(context.Background(), option.WithGRPCConn(conn))
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = tClient.Close()
	})

	return &Client{tClient: tClient}
}

func TestListTraces_PropagatesFirstPageError(t *testing.T) {
	client := newTestTraceClient(t, &fakeTraceServer{
		listTracesFn: func(_ context.Context, _ *tracepb.ListTracesRequest) (*tracepb.ListTracesResponse, error) {
			return nil, status.Error(codes.PermissionDenied, "missing cloudtrace.traces.list permission")
		},
	})

	traces, err := client.ListTraces(context.Background(), &TracesQuery{
		ProjectID: "test-project",
		Limit:     10,
		TimeRange: TimeRange{From: time.Now().Add(-time.Hour), To: time.Now()},
	})

	require.Error(t, err)
	require.ErrorContains(t, err, "missing cloudtrace.traces.list permission")
	require.Nil(t, traces)
}

func TestListTraces_PropagatesSubsequentPageError(t *testing.T) {
	calls := 0
	client := newTestTraceClient(t, &fakeTraceServer{
		listTracesFn: func(_ context.Context, req *tracepb.ListTracesRequest) (*tracepb.ListTracesResponse, error) {
			calls++
			if req.PageToken == "" {
				return &tracepb.ListTracesResponse{
					Traces:        []*tracepb.Trace{{TraceId: "trace-1"}},
					NextPageToken: "page-2",
				}, nil
			}
			return nil, status.Error(codes.Internal, "backend page failure")
		},
	})

	traces, err := client.ListTraces(context.Background(), &TracesQuery{
		ProjectID: "test-project",
		Limit:     10,
		TimeRange: TimeRange{From: time.Now().Add(-time.Hour), To: time.Now()},
	})

	require.Equal(t, 2, calls)
	require.Error(t, err)
	require.ErrorContains(t, err, "backend page failure")
	require.Nil(t, traces)
}

func TestListTraces_DefaultLimitWhenZero(t *testing.T) {
	var seenPageSize int32
	client := newTestTraceClient(t, &fakeTraceServer{
		listTracesFn: func(_ context.Context, req *tracepb.ListTracesRequest) (*tracepb.ListTracesResponse, error) {
			seenPageSize = req.PageSize
			return &tracepb.ListTracesResponse{
				Traces: []*tracepb.Trace{
					{TraceId: "trace-1"},
					{TraceId: "trace-2"},
					{TraceId: "trace-3"},
				},
			}, nil
		},
	})

	traces, err := client.ListTraces(context.Background(), &TracesQuery{
		ProjectID: "test-project",
		Limit:     0,
		TimeRange: TimeRange{From: time.Now().Add(-time.Hour), To: time.Now()},
	})

	require.NoError(t, err)
	require.Equal(t, int32(defaultListTracesLimit), seenPageSize)
	require.Len(t, traces, 3)
}

func TestNewClient_RejectsDisallowedUniverseDomain(t *testing.T) {
	ctx := context.Background()
	badDomain := "attacker.example"

	_, err := NewClient(ctx, []byte(`{}`), badDomain, nil)
	require.ErrorContains(t, err, "universeDomain is restricted")

	_, err = NewClientWithGCE(ctx, badDomain, nil, nil)
	require.ErrorContains(t, err, "universeDomain is restricted")

	_, err = NewClientWithImpersonation(ctx, nil, "target@proj.iam.gserviceaccount.com", badDomain, nil, nil)
	require.ErrorContains(t, err, "universeDomain is restricted")

	_, err = NewClientWithAccessToken(ctx, "token", badDomain)
	require.ErrorContains(t, err, "universeDomain is restricted")

	_, err = NewClientWithPassThrough(ctx, map[string]string{"Authorization": "Bearer token"}, badDomain)
	require.ErrorContains(t, err, "universeDomain is restricted")
}

func TestResolveUniverseDomain_Allowlist(t *testing.T) {
	t.Run("accepts empty and allowlisted domains", func(t *testing.T) {
		require.Equal(t, []string{"googleapis.com", "s3nsapis.fr"}, AllowedUniverseDomains())

		ud, err := ResolveUniverseDomain("")
		require.NoError(t, err)
		require.Equal(t, "", ud)

		tokenURI, err := AllowedTokenURI("")
		require.NoError(t, err)
		require.Equal(t, "https://oauth2.googleapis.com/token", tokenURI)

		ud, err = ResolveUniverseDomain(DefaultUniverseDomain)
		require.NoError(t, err)
		require.Equal(t, DefaultUniverseDomain, ud)

		tokenURI, err = AllowedTokenURI(DefaultUniverseDomain)
		require.NoError(t, err)
		require.Equal(t, "https://oauth2.googleapis.com/token", tokenURI)

		ud, err = ResolveUniverseDomain("s3nsapis.fr")
		require.NoError(t, err)
		require.Equal(t, "s3nsapis.fr", ud)

		tokenURI, err = AllowedTokenURI("s3nsapis.fr")
		require.NoError(t, err)
		require.Equal(t, "https://oauth2.s3nsapis.fr/token", tokenURI)
	})

	t.Run("AllowedUniverseDomains returns a defensive copy", func(t *testing.T) {
		domains := AllowedUniverseDomains()
		domains[0] = "evil.example"
		require.Equal(t, []string{"googleapis.com", "s3nsapis.fr"}, AllowedUniverseDomains())
	})

	t.Run("ignores GOOGLE_CLOUD_UNIVERSE_DOMAIN environment variable", func(t *testing.T) {
		t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "custom-env.example")

		ud, err := ResolveUniverseDomain("")
		require.NoError(t, err)
		require.Equal(t, "", ud)

		_, err = ResolveUniverseDomain("custom-env.example")
		require.ErrorContains(t, err, "universeDomain is restricted")
	})

	t.Run("always sets the universe domain explicitly", func(t *testing.T) {
		// Without the option, the Google client libraries read
		// GOOGLE_CLOUD_UNIVERSE_DOMAIN themselves and reject every request made
		// with credentials from a different universe.
		require.Equal(t, []option.ClientOption{option.WithUniverseDomain("googleapis.com")}, universeDomainOpts(""))
		require.Equal(t, []option.ClientOption{option.WithUniverseDomain("s3nsapis.fr")}, universeDomainOpts("s3nsapis.fr"))
	})

	invalidDomains := []string{
		"attacker.example",
		"S3NSAPIS.FR",
		" s3nsapis.fr ",
		"GOOGLEAPIS.COM",
		"https://s3nsapis.fr",
		"s3nsapis.fr/evil",
		"s3nsapis.fr:443",
		"user@s3nsapis.fr",
		"s3nsapis.fr.",
		".s3nsapis.fr",
		"googleapis.com.attacker.example",
		"localhost",
		"127.0.0.1",
		"127.1",
		"::1",
	}
	for _, bad := range invalidDomains {
		t.Run("rejects "+bad, func(t *testing.T) {
			_, err := ResolveUniverseDomain(bad)
			require.ErrorContains(t, err, "universeDomain is restricted")
			require.NotContains(t, err.Error(), bad)

			_, err = AllowedTokenURI(bad)
			require.ErrorContains(t, err, "universeDomain is restricted")
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func testServiceAccountJSON(t *testing.T) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	privDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	privPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER}))
	b, err := json.Marshal(map[string]string{
		"type":         "service_account",
		"project_id":   "sa-project",
		"client_email": "caller@sa-project.iam.gserviceaccount.com",
		"private_key":  privPEM,
		"token_uri":    "https://oauth2.googleapis.com/token",
	})
	require.NoError(t, err)
	return b
}

type captureLogger struct {
	mu      sync.Mutex
	entries []string
}

func (l *captureLogger) record(level, msg string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, fmt.Sprintf("%s %s %v", level, msg, args))
}

func (l *captureLogger) joined() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.entries, "\n")
}

func (l *captureLogger) Debug(msg string, args ...any)            { l.record("DEBUG", msg, args...) }
func (l *captureLogger) Info(msg string, args ...any)             { l.record("INFO", msg, args...) }
func (l *captureLogger) Warn(msg string, args ...any)             { l.record("WARN", msg, args...) }
func (l *captureLogger) Error(msg string, args ...any)            { l.record("ERROR", msg, args...) }
func (l *captureLogger) With(_ ...any) log.Logger                 { return l }
func (l *captureLogger) Level() log.Level                         { return log.Debug }
func (l *captureLogger) FromContext(_ context.Context) log.Logger { return l }

func TestNewClient_RequiresHTTPClient(t *testing.T) {
	ctx := context.Background()
	hc := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("unexpected request")
	})}

	_, err := NewClient(ctx, []byte(`{}`), "", nil)
	require.ErrorContains(t, err, "http client is required")

	_, err = NewClientWithGCE(ctx, "", nil, hc)
	require.ErrorContains(t, err, "auth http client is required")

	_, err = NewClientWithGCE(ctx, "", hc, nil)
	require.ErrorContains(t, err, "metadata http client is required")

	_, err = NewImpersonationTokenSource(ctx, []byte(`{}`), "", "", hc, nil)
	var ve *ValidationError
	require.ErrorAs(t, err, &ve)

	_, err = NewImpersonationTokenSource(ctx, []byte(`{}`), "target@proj.iam.gserviceaccount.com", "", nil, nil)
	require.ErrorContains(t, err, "auth http client is required")

	_, err = NewImpersonationTokenSource(ctx, []byte(`{}`), "target@proj.iam.gserviceaccount.com", "", &http.Client{}, nil)
	require.ErrorContains(t, err, "auth http client transport is required")

	_, err = NewImpersonationTokenSource(ctx, nil, "target@proj.iam.gserviceaccount.com", "", hc, nil)
	require.ErrorContains(t, err, "metadata http client is required")

	_, err = DefaultProject(ctx, nil, hc)
	require.ErrorContains(t, err, "auth http client is required")

	_, err = DefaultProject(ctx, hc, nil)
	require.ErrorContains(t, err, "metadata http client is required")
}

func TestNewImpersonationTokenSource_UsesProvidedHTTPClient(t *testing.T) {
	var seenHosts []string
	var mu sync.Mutex
	expiry := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)

	authClient := &http.Client{
		Timeout: 7 * time.Second,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			seenHosts = append(seenHosts, r.URL.Host)
			mu.Unlock()

			switch r.URL.Host {
			case "oauth2.googleapis.com":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"base-tok","token_type":"Bearer","expires_in":3600}`)),
				}, nil
			case "iamcredentials.googleapis.com":
				require.Equal(t, "Bearer base-tok", r.Header.Get("Authorization"))
				body := fmt.Sprintf(`{"accessToken":"imp-tok","expireTime":%q}`, expiry)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			default:
				return nil, fmt.Errorf("unexpected host %s", r.URL.Host)
			}
		}),
	}

	t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "custom-env.example")
	ts, err := NewImpersonationTokenSource(
		context.Background(),
		testServiceAccountJSON(t),
		"target@sa-project.iam.gserviceaccount.com",
		"",
		authClient,
		nil,
	)
	require.NoError(t, err)

	tok, err := ts.Token()
	require.NoError(t, err)
	require.Equal(t, "imp-tok", tok.AccessToken)
	require.Equal(t, []string{"oauth2.googleapis.com", "iamcredentials.googleapis.com"}, seenHosts)
}

func TestDefaultProject_UsesProvidedAuthHTTPClientForFileADC(t *testing.T) {
	dir := t.TempDir()
	credsPath := filepath.Join(dir, "adc.json")
	adc := `{"type":"authorized_user","client_id":"cid","client_secret":"csec","refresh_token":"rtok","quota_project_id":"adc-proj"}`
	require.NoError(t, os.WriteFile(credsPath, []byte(adc), 0o600))
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", credsPath)
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")

	var oauthHits atomic.Int32
	authClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			require.Equal(t, "oauth2.googleapis.com", r.URL.Host)
			oauthHits.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"user-tok","token_type":"Bearer","expires_in":3600}`)),
			}, nil
		}),
	}
	metaClient := &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("metadata client must not be called for file ADC")
		}),
	}

	proj, err := DefaultProject(context.Background(), authClient, metaClient)
	require.NoError(t, err)
	// authorized_user ADC has no project_id (quota_project_id is not used as ProjectID).
	require.Empty(t, proj)
	require.Equal(t, int32(1), oauthHits.Load())
}

func TestDefaultProject_ServiceAccountFileUsesSelfSignedJWT(t *testing.T) {
	dir := t.TempDir()
	credsPath := filepath.Join(dir, "sa.json")
	require.NoError(t, os.WriteFile(credsPath, testServiceAccountJSON(t), 0o600))
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", credsPath)
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")

	noNet := &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("self-signed JWT should not make an HTTP request")
		}),
	}

	proj, err := DefaultProject(context.Background(), noNet, noNet)
	require.NoError(t, err)
	require.Equal(t, "sa-project", proj)
}

func TestNewMetadataCredentials_UsesProvidedHTTPClient(t *testing.T) {
	var universeResp atomic.Value
	universeResp.Store("s3nsapis.fr\n")
	var tokenHits atomic.Int32
	var seenMarkerHeader atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Google", r.Header.Get("Metadata-Flavor"))
		if r.Header.Get("X-SDK-Test") == "1" {
			seenMarkerHeader.Add(1)
		}
		switch r.URL.Path {
		case "/computeMetadata/v1/instance/service-accounts/default/token":
			tokenHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"meta-tok","token_type":"Bearer","expires_in":3600}`))
		case "/computeMetadata/v1/project/project-id":
			_, _ = w.Write([]byte("gce-proj\n"))
		case "/computeMetadata/v1/universe/universe-domain":
			val := universeResp.Load().(string)
			if val == "" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(val))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	t.Setenv("GCE_METADATA_HOST", srv.Listener.Addr().String())

	sdkClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			clone := r.Clone(r.Context())
			clone.Header.Set("X-SDK-Test", "1")
			return srv.Client().Transport.RoundTrip(clone)
		}),
	}
	creds := newMetadataCredentials(metadata.NewClient(sdkClient), []string{cloudPlatformScope})

	tok1, err := creds.Token(context.Background())
	require.NoError(t, err)
	require.Equal(t, "meta-tok", tok1.Value)
	tok2, err := creds.Token(context.Background())
	require.NoError(t, err)
	require.Equal(t, "meta-tok", tok2.Value)
	require.Equal(t, int32(1), tokenHits.Load(), "token should be cached")

	proj, err := creds.ProjectID(context.Background())
	require.NoError(t, err)
	require.Equal(t, "gce-proj", proj)

	ud, err := creds.UniverseDomain(context.Background())
	require.NoError(t, err)
	require.Equal(t, "s3nsapis.fr", ud)

	universeResp.Store("")
	credsDefault := newMetadataCredentials(metadata.NewClient(sdkClient), nil)
	ud, err = credsDefault.UniverseDomain(context.Background())
	require.NoError(t, err)
	require.Equal(t, DefaultUniverseDomain, ud)

	require.GreaterOrEqual(t, seenMarkerHeader.Load(), int32(4))
}

func TestListTraces_LogsSanitizedError(t *testing.T) {
	orig := log.DefaultLogger
	rec := &captureLogger{}
	log.DefaultLogger = rec
	t.Cleanup(func() { log.DefaultLogger = orig })

	client := newTestTraceClient(t, &fakeTraceServer{
		listTracesFn: func(_ context.Context, _ *tracepb.ListTracesRequest) (*tracepb.ListTracesResponse, error) {
			return nil, status.Error(codes.Unauthenticated, `transport: per-RPC creds failed due to error: impersonate: status code 403: {"error":{"message":"SUPER_SECRET_OAUTH_BODY"}}`)
		},
	})

	_, err := client.ListTraces(context.Background(), &TracesQuery{
		ProjectID: "test-project",
		Limit:     10,
		TimeRange: TimeRange{From: time.Now().Add(-time.Hour), To: time.Now()},
	})
	require.Error(t, err)
	logged := rec.joined()
	require.Contains(t, logged, AuthErrorMessage)
	require.NotContains(t, logged, "SUPER_SECRET_OAUTH_BODY")
	require.NotContains(t, logged, "impersonate:")
}
