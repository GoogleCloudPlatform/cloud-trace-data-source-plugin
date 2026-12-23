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

func TestNewClient_RejectsDisallowedUniverseDomain(t *testing.T) {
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
