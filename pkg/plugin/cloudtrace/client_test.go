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
	"net"
	"testing"
	"time"

	trace "cloud.google.com/go/trace/apiv1"
	"cloud.google.com/go/trace/apiv1/tracepb"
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

func TestNewClient_RejectsNonDefaultUniverseDomain(t *testing.T) {
	t.Setenv(UniverseDomainEnvVar, "")
	ctx := context.Background()
	badDomain := "attacker.example"

	_, err := NewClient(ctx, []byte(`{}`), badDomain)
	require.ErrorContains(t, err, "universeDomain is restricted")

	_, err = NewClientWithGCE(ctx, badDomain)
	require.ErrorContains(t, err, "universeDomain is restricted")

	_, err = NewClientWithImpersonation(ctx, nil, "target@proj.iam.gserviceaccount.com", badDomain)
	require.ErrorContains(t, err, "universeDomain is restricted")

	_, err = NewClientWithAccessToken(ctx, "token", badDomain)
	require.ErrorContains(t, err, "universeDomain is restricted")

	_, err = NewClientWithPassThrough(ctx, map[string]string{"Authorization": "Bearer token"}, badDomain)
	require.ErrorContains(t, err, "universeDomain is restricted")
}

func TestResolveUniverseDomain_EnvOverride(t *testing.T) {
	t.Run("default when env unset", func(t *testing.T) {
		t.Setenv(UniverseDomainEnvVar, "")

		ud, err := ResolveUniverseDomain("")
		require.NoError(t, err)
		require.Equal(t, "", ud)

		ud, err = ResolveUniverseDomain(DefaultUniverseDomain)
		require.NoError(t, err)
		require.Equal(t, DefaultUniverseDomain, ud)

		tokenURI, err := AllowedTokenURI()
		require.NoError(t, err)
		require.Equal(t, "https://oauth2.googleapis.com/token", tokenURI)

		_, err = ResolveUniverseDomain("s3nsapis.fr")
		require.ErrorContains(t, err, "universeDomain is restricted")
		require.ErrorContains(t, err, UniverseDomainEnvVar)
	})

	t.Run("allows operator-configured sovereign cloud domain and normalizes env", func(t *testing.T) {
		t.Setenv(UniverseDomainEnvVar, " S3NSAPIS.FR ")

		ud, err := ResolveUniverseDomain("")
		require.NoError(t, err)
		require.Equal(t, "s3nsapis.fr", ud)

		ud, err = ResolveUniverseDomain("s3nsapis.fr")
		require.NoError(t, err)
		require.Equal(t, "s3nsapis.fr", ud)

		tokenURI, err := AllowedTokenURI()
		require.NoError(t, err)
		require.Equal(t, "https://oauth2.s3nsapis.fr/token", tokenURI)

		_, err = ResolveUniverseDomain("attacker.example")
		require.ErrorContains(t, err, `universeDomain is restricted to "s3nsapis.fr"`)

		_, err = ResolveUniverseDomain(DefaultUniverseDomain)
		require.ErrorContains(t, err, `universeDomain is restricted to "s3nsapis.fr"`)
	})

	invalidEnvValues := []string{
		"https://s3nsapis.fr",
		"s3nsapis.fr/evil",
		"s3nsapis.fr:443",
		"user@s3nsapis.fr",
		"s3nsapis.fr.",
		".s3nsapis.fr",
		"localhost",
		"127.0.0.1",
		"127.1",
		"::1",
		"bad_domain.example",
		"a..b.example",
	}
	for _, bad := range invalidEnvValues {
		t.Run("rejects invalid env "+bad, func(t *testing.T) {
			t.Setenv(UniverseDomainEnvVar, bad)
			_, err := ResolveUniverseDomain("")
			require.ErrorContains(t, err, "invalid GOOGLE_CLOUD_UNIVERSE_DOMAIN")
			require.NotContains(t, err.Error(), bad)
		})
	}
}
