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
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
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

	"cloud.google.com/go/trace/apiv1/tracepb"
	cloudtrace "github.com/GoogleCloudPlatform/cloud-trace-data-source-plugin/pkg/plugin/cloudtrace"
	"github.com/GoogleCloudPlatform/cloud-trace-data-source-plugin/pkg/plugin/mocks"
	"github.com/googleapis/gax-go/v2/apierror"
	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/grafana-plugin-sdk-go/backend/httpclient"
	"github.com/grafana/grafana-plugin-sdk-go/backend/log"
	"github.com/grafana/grafana-plugin-sdk-go/backend/proxy"
	"github.com/grafana/grafana-plugin-sdk-go/data"
	"github.com/grafana/grafana-plugin-sdk-go/experimental/featuretoggles"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// This is where the tests for the datasource backend live.
func TestQueryData(t *testing.T) {
	ds := CloudTraceDatasource{}

	resp, err := ds.QueryData(
		context.Background(),
		&backend.QueryDataRequest{
			Queries: []backend.DataQuery{
				{RefID: "A"},
			},
		},
	)
	if err != nil {
		t.Error(err)
	}

	if len(resp.Responses) != 1 {
		t.Fatal("QueryData must return a response")
	}
}

func TestQueryData_InvalidJSON(t *testing.T) {
	client := mocks.NewAPI(t)
	ds := CloudTraceDatasource{
		client: client,
	}
	refID := "test"
	resp, err := ds.QueryData(context.Background(), &backend.QueryDataRequest{
		Queries: []backend.DataQuery{
			{
				JSON:  []byte(`Not JSON`),
				RefID: refID,
			},
		},
	})

	require.NoError(t, err)
	require.Error(t, resp.Responses[refID].Error)
	require.Nil(t, resp.Responses[refID].Frames)
	client.AssertExpectations(t)
}

func TestQueryData_ListTracesGCPError(t *testing.T) {
	to := time.Now()
	from := to.Add(-1 * time.Hour)
	expectedErr := errors.New("something was wrong with the request")

	client := mocks.NewAPI(t)
	client.On("ListTraces", mock.Anything, &cloudtrace.TracesQuery{
		ProjectID: "testing",
		Filter:    `resource.type:"testing"`,
		Limit:     20,
		TimeRange: cloudtrace.TimeRange{
			From: from,
			To:   to,
		},
	}).Return(nil, expectedErr)

	ds := CloudTraceDatasource{
		client: client,
	}
	refID := "test"
	resp, err := ds.QueryData(context.Background(), &backend.QueryDataRequest{
		Queries: []backend.DataQuery{
			{
				JSON:  []byte(`{"projectId": "testing", "queryText": "resource.type:\"testing\""}`),
				RefID: refID,
				TimeRange: backend.TimeRange{
					From: from,
					To:   to,
				},
				MaxDataPoints: 20,
			},
		},
	})

	require.NoError(t, err)
	require.ErrorContains(t, resp.Responses[refID].Error, defaultErrorMessage)
	require.NotContains(t, resp.Responses[refID].Error.Error(), expectedErr.Error())
	require.Nil(t, resp.Responses[refID].Frames)
	client.AssertExpectations(t)
}

func TestQueryData_GetTraceGCPError(t *testing.T) {
	to := time.Now()
	from := to.Add(-1 * time.Hour)
	expectedErr := errors.New("something was wrong with the request")

	client := mocks.NewAPI(t)
	client.On("GetTrace", mock.Anything, &cloudtrace.TraceQuery{
		ProjectID: "testing",
		TraceID:   "123",
	}).Return(nil, expectedErr)

	ds := CloudTraceDatasource{
		client: client,
	}
	refID := "test"
	resp, err := ds.QueryData(context.Background(), &backend.QueryDataRequest{
		Queries: []backend.DataQuery{
			{
				JSON:  []byte(`{"projectId": "testing", "queryType": "traceID", "traceId": "123", "queryText": "resource.type:\"testing\""}`),
				RefID: refID,
				TimeRange: backend.TimeRange{
					From: from,
					To:   to,
				},
				MaxDataPoints: 20,
			},
		},
	})

	require.NoError(t, err)
	require.ErrorContains(t, resp.Responses[refID].Error, defaultErrorMessage)
	require.NotContains(t, resp.Responses[refID].Error.Error(), expectedErr.Error())
	require.Nil(t, resp.Responses[refID].Frames)
	client.AssertExpectations(t)
}

func TestQueryData_BadFilter(t *testing.T) {
	to := time.Now()
	from := to.Add(-1 * time.Hour)

	client := mocks.NewAPI(t)
	ds := CloudTraceDatasource{
		client: client,
	}
	refID := "test"
	resp, err := ds.QueryData(context.Background(), &backend.QueryDataRequest{
		Queries: []backend.DataQuery{
			{
				JSON:  []byte(`{"projectId": "testing", "traceId": "123", "queryText": "resource.type.testing"}`),
				RefID: refID,
				TimeRange: backend.TimeRange{
					From: from,
					To:   to,
				},
				MaxDataPoints: 20,
			},
		},
	})

	require.NoError(t, err)
	require.ErrorContains(t, resp.Responses[refID].Error, "bad filter [resource.type.testing]. Must be in form [key]:[value]")
	require.Nil(t, resp.Responses[refID].Frames)
	client.AssertExpectations(t)
}

func TestQueryData_SingleTraceSpans(t *testing.T) {
	to := time.Now()
	from := to.Add(-1 * time.Hour)
	traceID := "123"
	startTime := timestamppb.New(time.UnixMilli(1660920349373))
	endTime := timestamppb.New(time.UnixMilli(1660920349374))

	spans := []*tracepb.TraceSpan{
		{
			SpanId:    1,
			Kind:      tracepb.TraceSpan_RPC_SERVER,
			Name:      "spanName",
			StartTime: startTime,
			EndTime:   endTime,
			Labels:    map[string]string{"key1": "value1"},
		},
	}
	trace := tracepb.Trace{
		ProjectId: "testProject",
		TraceId:   traceID,
		Spans:     spans,
	}

	client := mocks.NewAPI(t)
	client.On("GetTrace", mock.Anything, &cloudtrace.TraceQuery{
		ProjectID: "testing",
		TraceID:   traceID,
	}).Return(&trace, nil)
	client.On("Close").Return(nil)

	ds := CloudTraceDatasource{
		client: client,
	}
	refID := "test"
	resp, err := ds.QueryData(context.Background(), &backend.QueryDataRequest{
		Queries: []backend.DataQuery{
			{
				JSON:  []byte(`{"projectId": "testing", "queryType": "traceID", "traceId": "123", "queryText": "resource.type:\"testing\""}`),
				RefID: refID,
				TimeRange: backend.TimeRange{
					From: from,
					To:   to,
				},
				MaxDataPoints: 20,
			},
		},
	})
	ds.Dispose()
	require.NoError(t, err)
	require.Len(t, resp.Responses[refID].Frames, 1)

	traceFrame := resp.Responses[refID].Frames[0]
	require.Equal(t, traceID, traceFrame.Name)
	require.Len(t, traceFrame.Fields, 13)
	require.Equal(t, data.VisTypeTrace, string(traceFrame.Meta.PreferredVisualization))

	expectedFrame := []byte(`{"schema":{"name":"123","meta":{"typeVersion":[0,0],"preferredVisualisationType":"trace"},"fields":[{"name":"traceID","type":"string","typeInfo":{"frame":"string"}},{"name":"parentSpanID","type":"string","typeInfo":{"frame":"string"}},{"name":"spanID","type":"string","typeInfo":{"frame":"string"}},{"name":"serviceName","type":"string","typeInfo":{"frame":"string"}},{"name":"operationName","type":"string","typeInfo":{"frame":"string"}},{"name":"serviceTags","type":"other","typeInfo":{"frame":"json.RawMessage"}},{"name":"tags","type":"other","typeInfo":{"frame":"json.RawMessage"}},{"name":"startTime","type":"time","typeInfo":{"frame":"time.Time"}},{"name":"duration","type":"number","typeInfo":{"frame":"float64"}},{"name":"kind","type":"string","typeInfo":{"frame":"string"}},{"name":"statusCode","type":"number","typeInfo":{"frame":"int64"}},{"name":"statusMessage","type":"string","typeInfo":{"frame":"string"}},{"name":"stackTraces","type":"other","typeInfo":{"frame":"json.RawMessage","nullable":true}}]},"data":{"values":[["123"],[""],["0000000000000001"],[""],["spanName"],[[]],[[{"key":"key1","value":"value1"}]],[1660920349373],[1],["server"],[0],[""],[null]]}}`)

	serializedFrame, err := traceFrame.MarshalJSON()
	require.NoError(t, err)
	require.Equal(t, string(expectedFrame), string(serializedFrame))

	client.AssertExpectations(t)
}

func TestCreateTraceSpanFrame_HexSpanIDs(t *testing.T) {
	startTime := timestamppb.New(time.UnixMilli(1660920349373))
	endTime := timestamppb.New(time.UnixMilli(1660920349375))

	trace := &tracepb.Trace{
		ProjectId: "testProject",
		TraceId:   "0123456789abcdef0123456789abcdef",
		Spans: []*tracepb.TraceSpan{
			{
				SpanId:       0x4a,
				ParentSpanId: 0,
				Name:         "root",
				StartTime:    startTime,
				EndTime:      endTime,
			},
			{
				SpanId:       0xfedcba9876543210, // > math.MaxInt64
				ParentSpanId: 0x4a,
				Name:         "child",
				StartTime:    startTime,
				EndTime:      endTime,
			},
		},
	}

	frame := createTraceSpanFrame(trace)
	fieldsByName := map[string]*data.Field{}
	for _, field := range frame.Fields {
		fieldsByName[field.Name] = field
	}

	require.Equal(t, "000000000000004a", fieldsByName["spanID"].At(0))
	require.Equal(t, "", fieldsByName["parentSpanID"].At(0))
	require.Equal(t, "fedcba9876543210", fieldsByName["spanID"].At(1))
	require.Equal(t, "000000000000004a", fieldsByName["parentSpanID"].At(1))
}

func TestQueryData_TraceSpansWithError(t *testing.T) {
	to := time.Now()
	from := to.Add(-1 * time.Hour)
	traceID := "456"
	startTime := timestamppb.New(time.UnixMilli(1660920349373))
	endTime := timestamppb.New(time.UnixMilli(1660920349374))
	stackTrace := `{"stack_frame":[{"method_name":"main"}]}`

	spans := []*tracepb.TraceSpan{
		{
			SpanId:    1,
			Kind:      tracepb.TraceSpan_RPC_CLIENT,
			Name:      "failedSpan",
			StartTime: startTime,
			EndTime:   endTime,
			Labels: map[string]string{
				"/error/message": "something went wrong",
				"/stacktrace":    stackTrace,
			},
		},
	}
	trace := tracepb.Trace{
		ProjectId: "testProject",
		TraceId:   traceID,
		Spans:     spans,
	}

	client := mocks.NewAPI(t)
	client.On("GetTrace", mock.Anything, &cloudtrace.TraceQuery{
		ProjectID: "testing",
		TraceID:   traceID,
	}).Return(&trace, nil)
	client.On("Close").Return(nil)

	ds := CloudTraceDatasource{
		client: client,
	}
	refID := "test"
	resp, err := ds.QueryData(context.Background(), &backend.QueryDataRequest{
		Queries: []backend.DataQuery{
			{
				JSON:  []byte(`{"projectId": "testing", "queryType": "traceID", "traceId": "456"}`),
				RefID: refID,
				TimeRange: backend.TimeRange{
					From: from,
					To:   to,
				},
				MaxDataPoints: 20,
			},
		},
	})
	ds.Dispose()
	require.NoError(t, err)
	require.Len(t, resp.Responses[refID].Frames, 1)

	traceFrame := resp.Responses[refID].Frames[0]
	fieldsByName := map[string]*data.Field{}
	for _, field := range traceFrame.Fields {
		fieldsByName[field.Name] = field
	}

	require.Equal(t, int64(2), fieldsByName["statusCode"].At(0))
	require.Equal(t, "something went wrong", fieldsByName["statusMessage"].At(0))
	require.Equal(t, "client", fieldsByName["kind"].At(0))

	stackTraces := fieldsByName["stackTraces"].At(0).(*json.RawMessage)
	require.NotNil(t, stackTraces)
	var traces []string
	require.NoError(t, json.Unmarshal(*stackTraces, &traces))
	require.Equal(t, []string{stackTrace}, traces)

	var spanTags []map[string]any
	require.NoError(t, json.Unmarshal(fieldsByName["tags"].At(0).(json.RawMessage), &spanTags))
	require.Contains(t, spanTags, map[string]any{"key": "error", "value": true})

	client.AssertExpectations(t)
}

func TestQueryData_SingleTraceTable(t *testing.T) {
	to := time.Now()
	from := to.Add(-1 * time.Hour)
	tableFrameName := "traceTable"
	traceID := "123"
	startTime := timestamppb.New(time.UnixMilli(1660920349373))
	endTime := timestamppb.New(time.UnixMilli(1660920349374))

	spans := []*tracepb.TraceSpan{
		{
			SpanId:    1,
			Kind:      tracepb.TraceSpan_RPC_SERVER,
			Name:      "spanName",
			StartTime: startTime,
			EndTime:   endTime,
			Labels:    map[string]string{"key1": "value1"},
		},
	}
	trace := tracepb.Trace{
		ProjectId: "testProject",
		TraceId:   traceID,
		Spans:     spans,
	}

	client := mocks.NewAPI(t)
	client.On("ListTraces", mock.Anything, &cloudtrace.TracesQuery{
		ProjectID: "testing",
		Filter:    `resource.type:"testing"`,
		Limit:     20,
		TimeRange: cloudtrace.TimeRange{
			From: from,
			To:   to,
		},
	}).Return([]*tracepb.Trace{&trace}, nil)
	client.On("Close").Return(nil)

	ds := CloudTraceDatasource{
		client: client,
	}
	refID := "test"
	resp, err := ds.QueryData(context.Background(), &backend.QueryDataRequest{
		Queries: []backend.DataQuery{
			{
				JSON:  []byte(`{"projectId": "testing", "traceId": "123", "queryText": "resource.type:\"testing\""}`),
				RefID: refID,
				TimeRange: backend.TimeRange{
					From: from,
					To:   to,
				},
				MaxDataPoints: 20,
			},
		},
	})
	ds.Dispose()
	require.NoError(t, err)
	require.Len(t, resp.Responses[refID].Frames, 1)

	tableFrame := resp.Responses[refID].Frames[0]
	require.Equal(t, tableFrameName, tableFrame.Name)
	require.Len(t, tableFrame.Fields, 4)
	require.Equal(t, data.VisTypeTable, string(tableFrame.Meta.PreferredVisualization))

	expectedFrame := []byte(`{"schema":{"name":"traceTable","meta":{"typeVersion":[0,0],"preferredVisualisationType":"table"},"fields":[{"name":"Trace ID","type":"string","typeInfo":{"frame":"string"}},{"name":"Trace name","type":"string","typeInfo":{"frame":"string"}},{"name":"Start time","type":"time","typeInfo":{"frame":"time.Time","nullable":true}},{"name":"Latency","type":"number","typeInfo":{"frame":"int64","nullable":true},"config":{"unit":"ms"}}]},"data":{"values":[["123"],["spanName"],[1660920349373],[1]]}}`)

	serializedFrame, err := tableFrame.MarshalJSON()
	require.NoError(t, err)
	require.Equal(t, string(expectedFrame), string(serializedFrame))
	client.AssertExpectations(t)
}

func TestCreateTracesTableFrame_RootlessAndIncompleteTraces(t *testing.T) {
	startTime := time.UnixMilli(1660920349373).UTC()
	endTime := time.UnixMilli(1660920349380).UTC()

	traces := []*tracepb.Trace{
		{
			ProjectId: "testProject",
			TraceId:   "rootless-trace",
			Spans:     nil,
		},
		nil,
		{
			ProjectId: "testProject",
			TraceId:   "normal-trace",
			Spans: []*tracepb.TraceSpan{
				{
					SpanId:    1,
					Name:      "GET /health",
					StartTime: timestamppb.New(startTime),
					EndTime:   timestamppb.New(endTime),
				},
			},
		},
		{
			ProjectId: "testProject",
			TraceId:   "no-endtime-trace",
			Spans: []*tracepb.TraceSpan{
				{
					SpanId:    2,
					Name:      "in-flight",
					StartTime: timestamppb.New(startTime),
				},
			},
		},
	}

	frame := createTracesTableFrame(traces)

	rows, err := frame.RowLen()
	require.NoError(t, err)
	require.Equal(t, 3, rows)

	fieldsByName := map[string]*data.Field{}
	for _, f := range frame.Fields {
		fieldsByName[f.Name] = f
	}

	// Row 0: rootless trace keeps aligned columns and remains clickable
	require.Equal(t, "rootless-trace", fieldsByName["Trace ID"].At(0))
	require.Equal(t, "", fieldsByName["Trace name"].At(0))
	require.Nil(t, fieldsByName["Start time"].At(0))
	require.Nil(t, fieldsByName["Latency"].At(0))

	// Row 1: normal trace
	require.Equal(t, "normal-trace", fieldsByName["Trace ID"].At(1))
	require.Equal(t, "GET /health", fieldsByName["Trace name"].At(1))
	require.Equal(t, &startTime, fieldsByName["Start time"].At(1))
	expectedLatency := int64(7)
	require.Equal(t, &expectedLatency, fieldsByName["Latency"].At(1))

	// Row 2: root span missing EndTime
	require.Equal(t, "no-endtime-trace", fieldsByName["Trace ID"].At(2))
	require.Equal(t, "in-flight", fieldsByName["Trace name"].At(2))
	require.Equal(t, &startTime, fieldsByName["Start time"].At(2))
	require.Nil(t, fieldsByName["Latency"].At(2))
}

func TestSanitizeErrorMessage_PlainError(t *testing.T) {
	err := errors.New("connection refused")
	require.Equal(t, defaultErrorMessage, sanitizeErrorMessage(err))
}

func TestSanitizeErrorMessage_HTMLPage(t *testing.T) {
	err := errors.New(`<html><body><h1>502 Bad Gateway</h1></body></html>`)
	result := sanitizeErrorMessage(err)
	require.Contains(t, result, "HTML error page")
	require.NotContains(t, result, "<html>")
}

func TestSanitizeErrorMessage_DoctypeHTML(t *testing.T) {
	err := errors.New(`<!DOCTYPE html><html><body>Error</body></html>`)
	result := sanitizeErrorMessage(err)
	require.Contains(t, result, "HTML error page")
}

func TestSanitizeErrorMessage_ContentTypeHTML(t *testing.T) {
	err := errors.New(`received unexpected content-type: text/html`)
	result := sanitizeErrorMessage(err)
	require.Contains(t, result, "HTML error page")
}

func TestSanitizeErrorMessage_GoAngleBrackets(t *testing.T) {
	// Non-gRPC Go errors containing <nil> should map to the generic message, not HTML or raw text.
	err := errors.New("x509: cannot parse <nil> as ASN.1")
	require.Equal(t, defaultErrorMessage, sanitizeErrorMessage(err))

	// Genuine gRPC errors containing <nil> should NOT be treated as HTML.
	grpcErr := status.Error(codes.InvalidArgument, "field <nil> is invalid")
	require.Equal(t, "rpc error: code = InvalidArgument desc = field <nil> is invalid", sanitizeErrorMessage(grpcErr))
}

func TestSanitizeErrorMessage_ImpersonationAndAuthErrors(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		want      string
		forbidden string
	}{
		{
			name:      "non-gRPC impersonate body",
			err:       errors.New(`impersonate: status code 403: {"error":{"message":"RAW_IAM_BODY"}}`),
			want:      impersonationFailedMessage("403"),
			forbidden: "RAW_IAM_BODY",
		},
		{
			name:      "non-gRPC impersonate HTML",
			err:       errors.New(`impersonate: status code 502: <html><body>Bad Gateway</body></html>`),
			want:      htmlErrorMessage,
			forbidden: "Bad Gateway",
		},
		{
			name:      "gRPC per-RPC creds wraps impersonate body",
			err:       status.Error(codes.Unauthenticated, `transport: per-RPC creds failed due to error: impersonate: status code 403: {"error":"SECRET_TOKEN_RESP"}`),
			want:      impersonationFailedMessage("403"),
			forbidden: "SECRET_TOKEN_RESP",
		},
		{
			name:      "gRPC direct impersonate prefix",
			err:       status.Error(codes.Unauthenticated, `impersonate: status code 401: SECRET_TOKEN_RESP`),
			want:      impersonationFailedMessage("401"),
			forbidden: "SECRET_TOKEN_RESP",
		},
		{
			name:      "gRPC unexpected HTTP status without HTML",
			err:       status.Error(codes.Unavailable, `unexpected HTTP status code received from server: 502 (Bad Gateway)`),
			want:      defaultErrorMessage,
			forbidden: "502",
		},
		{
			name:      "local validation error is preserved",
			err:       fmt.Errorf("filter query: %w", func() error { _, e := cloudtrace.GetListTracesFilter("bad"); return e }()),
			want:      "bad filter [bad]. Must be in form [key]:[value]",
			forbidden: "filter query:",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sanitizeErrorMessage(tt.err)
			require.Equal(t, tt.want, got)
			require.NotContains(t, got, tt.forbidden)
		})
	}
}

// responseSender is a test helper that captures the CallResource response
type responseSender struct {
	resp *backend.CallResourceResponse
}

func (s *responseSender) Send(resp *backend.CallResourceResponse) error {
	s.resp = resp
	return nil
}

func TestCallResource_Projects(t *testing.T) {
	expectedProjects := []string{"project-a", "project-b", "project-c"}

	client := mocks.NewAPI(t)
	client.On("ListProjects", mock.Anything, "").Return(expectedProjects, nil)

	ds := &CloudTraceDatasource{
		client: client,
	}

	sender := &responseSender{}
	err := ds.CallResource(context.Background(), &backend.CallResourceRequest{
		Path: "projects",
		URL:  "projects",
	}, sender)

	require.NoError(t, err)
	require.NotNil(t, sender.resp)
	require.Equal(t, 200, sender.resp.Status)

	var projects []string
	err = json.Unmarshal(sender.resp.Body, &projects)
	require.NoError(t, err)
	require.Equal(t, expectedProjects, projects)
	client.AssertExpectations(t)
}

func TestCallResource_ProjectsWithQuery(t *testing.T) {
	expectedProjects := []string{"proj-a"}

	client := mocks.NewAPI(t)
	client.On("ListProjects", mock.Anything, "proj-a").Return(expectedProjects, nil)

	ds := &CloudTraceDatasource{
		client: client,
	}

	sender := &responseSender{}
	err := ds.CallResource(context.Background(), &backend.CallResourceRequest{
		Path: "projects",
		URL:  "projects?query=proj-a",
	}, sender)

	require.NoError(t, err)
	require.NotNil(t, sender.resp)
	require.Equal(t, 200, sender.resp.Status)

	var projects []string
	err = json.Unmarshal(sender.resp.Body, &projects)
	require.NoError(t, err)
	require.Equal(t, expectedProjects, projects)
	client.AssertExpectations(t)
}

func TestCallResource_ProjectsError(t *testing.T) {
	rec := installCaptureLogger(t)
	client := mocks.NewAPI(t)
	client.On("ListProjects", mock.Anything, "").Return(nil, errors.New(`oauth2: cannot fetch token: 400 Response: {"secret":"RAW_PROJ_ERR"}`))

	ds := &CloudTraceDatasource{
		client: client,
	}

	sender := &responseSender{}
	err := ds.CallResource(context.Background(), &backend.CallResourceRequest{
		Path: "projects",
		URL:  "projects",
	}, sender)

	require.NoError(t, err)
	require.NotNil(t, sender.resp)
	require.Equal(t, 502, sender.resp.Status)

	var body map[string]string
	err = json.Unmarshal(sender.resp.Body, &body)
	require.NoError(t, err)
	require.Equal(t, healthAuthErrorMessage+" (HTTP 400)", body["message"])
	require.NotContains(t, body["message"], "RAW_PROJ_ERR")
	require.NotContains(t, rec.joined(), "RAW_PROJ_ERR")
	require.Contains(t, rec.joined(), healthAuthErrorMessage+" (HTTP 400)")
	client.AssertExpectations(t)
}

func TestCallResource_ProjectsGRPCError(t *testing.T) {
	rec := installCaptureLogger(t)
	client := mocks.NewAPI(t)
	client.On("ListProjects", mock.Anything, "").Return(nil, status.Error(codes.PermissionDenied, "caller lacks resourcemanager.projects.search"))

	ds := &CloudTraceDatasource{client: client}
	sender := &responseSender{}
	err := ds.CallResource(context.Background(), &backend.CallResourceRequest{Path: "projects", URL: "projects"}, sender)

	require.NoError(t, err)
	require.Equal(t, 502, sender.resp.Status)
	var body map[string]string
	require.NoError(t, json.Unmarshal(sender.resp.Body, &body))
	require.Equal(t, "rpc error: code = PermissionDenied desc = caller lacks resourcemanager.projects.search", body["message"])
	require.Contains(t, rec.joined(), "PermissionDenied")
}

func TestCallResource_GCEDefaultProjectErrorAndClientForwarding(t *testing.T) {
	rec := installCaptureLogger(t)
	wantAuth := &http.Client{Timeout: 3 * time.Second}
	wantMeta := &http.Client{Timeout: 2 * time.Second}
	stubGCEDefaultProject(t, func(_ context.Context, auth, meta *http.Client) (string, error) {
		require.Same(t, wantAuth, auth)
		require.Same(t, wantMeta, meta)
		return "", errors.New(`oauth2: cannot fetch token: 400 Response: {"secret":"RAW_GCE_ERR"}`)
	})

	ds := &CloudTraceDatasource{authHTTPClient: wantAuth, metadataHTTPClient: wantMeta}
	sender := &responseSender{}
	err := ds.CallResource(context.Background(), &backend.CallResourceRequest{Path: "gceDefaultProject", URL: "gceDefaultProject"}, sender)

	require.NoError(t, err)
	require.Equal(t, 502, sender.resp.Status)
	var body map[string]string
	require.NoError(t, json.Unmarshal(sender.resp.Body, &body))
	require.Equal(t, healthAuthErrorMessage+" (HTTP 400)", body["message"])
	require.NotContains(t, rec.joined(), "RAW_GCE_ERR")
}

func TestCallResource_NotFound(t *testing.T) {
	client := mocks.NewAPI(t)

	ds := &CloudTraceDatasource{
		client: client,
	}

	sender := &responseSender{}
	err := ds.CallResource(context.Background(), &backend.CallResourceRequest{
		Path: "unknown",
		URL:  "unknown",
	}, sender)

	require.NoError(t, err)
	require.NotNil(t, sender.resp)
	require.Equal(t, 404, sender.resp.Status)

	var body map[string]string
	err = json.Unmarshal(sender.resp.Body, &body)
	require.NoError(t, err)
	require.Equal(t, "No such path", body["message"])
}

func newHealthRequest(jsonData string) *backend.CheckHealthRequest {
	return &backend.CheckHealthRequest{
		PluginContext: backend.PluginContext{
			DataSourceInstanceSettings: &backend.DataSourceInstanceSettings{JSONData: []byte(jsonData)},
		},
	}
}

func stubGCEDefaultProject(t *testing.T, fn func(context.Context, *http.Client, *http.Client) (string, error)) {
	t.Helper()
	orig := gceDefaultProject
	gceDefaultProject = fn
	t.Cleanup(func() { gceDefaultProject = orig })
}

func TestCheckHealth_GCEWithoutResolvableProject(t *testing.T) {
	// e.g. local `gcloud auth application-default login` user credentials carry no project.
	stubGCEDefaultProject(t, func(context.Context, *http.Client, *http.Client) (string, error) { return "", nil })
	client := mocks.NewAPI(t)
	ds := CloudTraceDatasource{client: client}

	res, err := ds.CheckHealth(context.Background(), newHealthRequest(`{"authenticationType":"gce"}`))

	require.NoError(t, err)
	require.Equal(t, backend.HealthStatusError, res.Status)
	require.Contains(t, res.Message, "Set Default project in the data source settings")
	client.AssertNotCalled(t, "TestConnection", mock.Anything, mock.Anything)
}

func TestCheckHealth_GCEUsesResolvedProject(t *testing.T) {
	stubGCEDefaultProject(t, func(context.Context, *http.Client, *http.Client) (string, error) { return "vm-project", nil })
	client := mocks.NewAPI(t)
	client.On("TestConnection", mock.Anything, "vm-project").Return(nil)
	ds := CloudTraceDatasource{client: client}

	res, err := ds.CheckHealth(context.Background(), newHealthRequest(`{"authenticationType":"gce"}`))

	require.NoError(t, err)
	require.Equal(t, backend.HealthStatusOk, res.Status)
	require.Equal(t, "Successfully queried traces from GCP project vm-project", res.Message)
}

func TestCheckHealth_GCELookupError(t *testing.T) {
	rec := installCaptureLogger(t)
	stubGCEDefaultProject(t, func(context.Context, *http.Client, *http.Client) (string, error) {
		return "", errors.New("could not find default credentials: RAW_ADC_SECRET")
	})
	client := mocks.NewAPI(t)
	ds := CloudTraceDatasource{client: client}

	res, err := ds.CheckHealth(context.Background(), newHealthRequest(`{"authenticationType":"gce"}`))

	require.NoError(t, err)
	require.Equal(t, backend.HealthStatusError, res.Status)
	require.Equal(t, gceDefaultProjectErrorMessage, res.Message)
	require.NotContains(t, res.Message, "could not find default credentials")
	require.NotContains(t, rec.joined(), "RAW_ADC_SECRET")
}

func TestCheckHealth_ExplicitDefaultProjectSkipsGCELookup(t *testing.T) {
	stubGCEDefaultProject(t, func(context.Context, *http.Client, *http.Client) (string, error) {
		t.Fatal("the GCE default project lookup must not run when defaultProject is set")
		return "", nil
	})
	client := mocks.NewAPI(t)
	client.On("TestConnection", mock.Anything, "explicit-project").Return(nil)
	ds := CloudTraceDatasource{client: client}

	res, err := ds.CheckHealth(context.Background(), newHealthRequest(`{"authenticationType":"gce","defaultProject":"explicit-project"}`))

	require.NoError(t, err)
	require.Equal(t, backend.HealthStatusOk, res.Status)
}

func TestCheckHealth_AccessTokenWithoutProject(t *testing.T) {
	client := mocks.NewAPI(t)
	ds := CloudTraceDatasource{client: client}

	res, err := ds.CheckHealth(context.Background(), newHealthRequest(`{"authenticationType":"accessToken"}`))

	require.NoError(t, err)
	require.Equal(t, backend.HealthStatusError, res.Status)
	require.Equal(t, "No default project configured. Set the default project in the data source settings.", res.Message)
	client.AssertNotCalled(t, "TestConnection", mock.Anything, mock.Anything)
}

func TestCheckHealth_OAuthWithoutProjectKeepsMessage(t *testing.T) {
	// The project check runs before an OAuth client is created from the request headers.
	ds := CloudTraceDatasource{oauthPassThrough: true}

	res, err := ds.CheckHealth(context.Background(), newHealthRequest(`{"authenticationType":"oauthPassthrough","oauthPassThru":true}`))

	require.NoError(t, err)
	require.Equal(t, backend.HealthStatusError, res.Status)
	require.Equal(t, "Please define a default project for OAuth authentication", res.Message)
}

func TestCheckHealth_OAuthTypeWithoutFlag(t *testing.T) {
	// NewCloudTraceDatasource uses OAuth passthrough when either the type or the flag is set.
	ds := CloudTraceDatasource{oauthPassThrough: true}

	res, err := ds.CheckHealth(context.Background(), newHealthRequest(`{"authenticationType":"oauthPassthrough"}`))

	require.NoError(t, err)
	require.Equal(t, backend.HealthStatusError, res.Status)
	require.Equal(t, "Please define a default project for OAuth authentication", res.Message)
}

func TestCheckHealth_StoredAccessTokenOverridesGCE(t *testing.T) {
	stubGCEDefaultProject(t, func(context.Context, *http.Client, *http.Client) (string, error) {
		t.Fatal("queries use the access token, so the health check must not look up the GCE project")
		return "", nil
	})
	client := mocks.NewAPI(t)
	ds := CloudTraceDatasource{client: client}
	req := newHealthRequest(`{"authenticationType":"gce"}`)
	req.PluginContext.DataSourceInstanceSettings.DecryptedSecureJSONData = map[string]string{accessTokenKey: "token"}

	res, err := ds.CheckHealth(context.Background(), req)

	require.NoError(t, err)
	require.Equal(t, backend.HealthStatusError, res.Status)
	require.Equal(t, "No default project configured. Set the default project in the data source settings.", res.Message)
	client.AssertNotCalled(t, "TestConnection", mock.Anything, mock.Anything)
}

func TestCheckHealth_ProjectWithoutRecentTracesIsHealthy(t *testing.T) {
	client := mocks.NewAPI(t)
	client.On("TestConnection", mock.Anything, "quiet-project").Return(cloudtrace.ErrNoTraces)
	ds := CloudTraceDatasource{client: client}

	res, err := ds.CheckHealth(context.Background(), newHealthRequest(`{"authenticationType":"accessToken","defaultProject":"quiet-project"}`))

	require.NoError(t, err)
	require.Equal(t, backend.HealthStatusOk, res.Status)
	require.Equal(t, "Successfully connected to GCP project quiet-project, but no traces found in the last 30 days", res.Message)
}

func TestCheckHealth_InvalidJSON(t *testing.T) {
	ds := CloudTraceDatasource{}

	res, err := ds.CheckHealth(context.Background(), newHealthRequest(`{not-json`))

	require.NoError(t, err)
	require.Equal(t, backend.HealthStatusError, res.Status)
	require.Equal(t, "failed to parse configuration", res.Message)
}

func TestCheckHealth_OAuthClientError(t *testing.T) {
	ds := CloudTraceDatasource{oauthPassThrough: true}
	req := newHealthRequest(`{"authenticationType":"oauthPassthrough","oauthPassThru":true,"defaultProject":"p"}`)

	res, err := ds.CheckHealth(context.Background(), req)

	require.NoError(t, err)
	require.Equal(t, backend.HealthStatusError, res.Status)
	require.Equal(t, healthAuthErrorMessage, res.Message)
	require.NotContains(t, res.Message, "Authorization")
}

func TestCheckHealth_TestConnectionError(t *testing.T) {
	rec := installCaptureLogger(t)
	client := mocks.NewAPI(t)
	client.On("TestConnection", mock.Anything, "p").Return(errors.New(`oauth2: cannot fetch token: 400 Bad Request Response: {"error":"invalid_grant","secret":"token-body"}`))
	ds := CloudTraceDatasource{client: client}

	res, err := ds.CheckHealth(context.Background(), newHealthRequest(`{"authenticationType":"accessToken","defaultProject":"p"}`))

	require.NoError(t, err)
	require.Equal(t, backend.HealthStatusError, res.Status)
	require.Equal(t, healthAuthErrorMessage+" (HTTP 400)", res.Message)
	require.NotContains(t, res.Message, "invalid_grant")
	require.NotContains(t, res.Message, "token-body")
	require.NotContains(t, rec.joined(), "invalid_grant")
	require.NotContains(t, rec.joined(), "token-body")
}

func TestCheckHealth_TestConnectionGRPCError(t *testing.T) {
	st, err := status.New(codes.PermissionDenied, "caller lacks cloudtrace.traces.list").WithDetails(&errdetails.DebugInfo{
		Detail:       "internal detail",
		StackEntries: []string{"internal frame"},
	})
	require.NoError(t, err)
	apiErr, ok := apierror.FromError(st.Err())
	require.True(t, ok)

	client := mocks.NewAPI(t)
	client.On("TestConnection", mock.Anything, "p").Return(fmt.Errorf("list traces raw-prefix: %w", apiErr))
	ds := CloudTraceDatasource{client: client}

	res, err := ds.CheckHealth(context.Background(), newHealthRequest(`{"authenticationType":"accessToken","defaultProject":"p"}`))

	require.NoError(t, err)
	require.Equal(t, backend.HealthStatusError, res.Status)
	require.Equal(t, "failed to run test query: rpc error: code = PermissionDenied desc = caller lacks cloudtrace.traces.list", res.Message)
	require.NotContains(t, res.Message, "DebugInfo")
	require.NotContains(t, res.Message, "raw-prefix")
}

func TestCheckHealth_TestConnectionGRPCAuthAndTransportErrors(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		want      string
		forbidden string
	}{
		{
			name:      "per-RPC creds wraps oauth2 body",
			err:       fmt.Errorf("list traces: %w", status.Error(codes.Unauthenticated, `transport: per-RPC creds failed due to error: oauth2: "invalid_grant" "raw-oauth-body"`)),
			want:      healthAuthErrorMessage + " (invalid_grant)",
			forbidden: "raw-oauth-body",
		},
		{
			name:      "per-RPC creds internal status",
			err:       status.Error(codes.Internal, `transport: per-RPC creds failed due to error: sensitive-creds-detail`),
			want:      healthAuthErrorMessage,
			forbidden: "sensitive-creds-detail",
		},
		{
			name:      "gRPC transport dialing error",
			err:       status.Error(codes.Unavailable, `connection error: desc = "transport: Error while dialing: dial tcp 10.0.0.1:443: i/o timeout"`),
			want:      healthTestErrorMessage,
			forbidden: "10.0.0.1",
		},
		{
			name:      "gRPC HTML response",
			err:       status.Error(codes.Unavailable, `unexpected HTTP status code received from server: 502 (Bad Gateway); transport: received unexpected content-type "text/html"`),
			want:      htmlErrorMessage,
			forbidden: "502",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := mocks.NewAPI(t)
			client.On("TestConnection", mock.Anything, "p").Return(tt.err)
			ds := CloudTraceDatasource{client: client}

			res, err := ds.CheckHealth(context.Background(), newHealthRequest(`{"authenticationType":"accessToken","defaultProject":"p"}`))

			require.NoError(t, err)
			require.Equal(t, backend.HealthStatusError, res.Status)
			require.Equal(t, tt.want, res.Message)
			require.NotContains(t, res.Message, tt.forbidden)
		})
	}
}

func TestResolveAuthType(t *testing.T) {
	tests := []struct {
		name      string
		conf      config
		secure    map[string]string
		wantType  string
		wantOAuth bool
	}{
		{name: "missing type means JWT", conf: config{}, wantType: jwtAuthentication},
		{name: "explicit GCE", conf: config{AuthType: gceAuthentication}, wantType: gceAuthentication},
		{name: "stored token overrides GCE", conf: config{AuthType: gceAuthentication}, secure: map[string]string{accessTokenKey: "t"}, wantType: accessTokenAuthentication},
		{name: "empty token is ignored", conf: config{AuthType: gceAuthentication}, secure: map[string]string{accessTokenKey: ""}, wantType: gceAuthentication},
		{name: "OAuth type sets the flag", conf: config{AuthType: oauthPassThruAuthentication}, wantType: oauthPassThruAuthentication, wantOAuth: true},
		{name: "OAuth flag wins over a token", conf: config{AuthType: jwtAuthentication, OAuthPassThru: true}, secure: map[string]string{accessTokenKey: "t"}, wantType: oauthPassThruAuthentication, wantOAuth: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conf := tt.conf
			resolveAuthType(&conf, tt.secure)
			require.Equal(t, tt.wantType, conf.AuthType)
			require.Equal(t, tt.wantOAuth, conf.OAuthPassThru)
		})
	}
}

func TestCreateTraceSpanFrame_MissingEndTime(t *testing.T) {
	trace := &tracepb.Trace{
		ProjectId: "testProject",
		TraceId:   "0123456789abcdef0123456789abcdef",
		Spans: []*tracepb.TraceSpan{
			{SpanId: 1, Name: "open span", StartTime: timestamppb.New(time.UnixMilli(1660920349373))},
		},
	}

	frame := createTraceSpanFrame(trace)

	for _, field := range frame.Fields {
		if field.Name == "duration" {
			require.Equal(t, 0.0, field.At(0))
			return
		}
	}
	t.Fatal("duration field not found")
}

func TestSanitizeErrorMessage_DropsGRPCErrorDetails(t *testing.T) {
	st, err := status.New(codes.NotFound, "projects/missing does not exist").WithDetails(&errdetails.DebugInfo{
		Detail:       "[ORIGINAL ERROR] generic::not_found: internal detail",
		StackEntries: []string{"internal frame"},
	})
	require.NoError(t, err)
	apiErr, ok := apierror.FromError(st.Err())
	require.True(t, ok)
	wrapped := fmt.Errorf("list traces: %w", apiErr)
	require.Contains(t, wrapped.Error(), "DebugInfo", "the client library error text includes the details")

	require.Equal(t, "rpc error: code = NotFound desc = projects/missing does not exist", sanitizeErrorMessage(wrapped))
}

func testPrivateKeyPEM(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	privDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER}))
}

func TestNewCloudTraceDatasource_EndpointValidation(t *testing.T) {
	pemKey := testPrivateKeyPEM(t)

	t.Run("rejects attacker tokenUri with impersonation and makes no outbound call", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		payload, err := json.Marshal(map[string]any{
			"authenticationType":          "jwt",
			"clientEmail":                 "sa@test-project.iam.gserviceaccount.com",
			"defaultProject":              "test-project",
			"tokenUri":                    srv.URL + "/token",
			"usingImpersonation":          true,
			"serviceAccountToImpersonate": "target@test-project.iam.gserviceaccount.com",
		})
		require.NoError(t, err)

		_, err = NewCloudTraceDatasource(context.Background(), backend.DataSourceInstanceSettings{
			JSONData:                payload,
			DecryptedSecureJSONData: map[string]string{"privateKey": pemKey},
		})
		require.ErrorContains(t, err, "tokenUri is restricted")
		require.Equal(t, int32(0), hits.Load())
	})

	badTokenURIs := []string{
		"http://127.0.0.1:9000/token",
		"http://169.254.169.254/latest/meta-data/",
		"https://oauth2.googleapis.com/token@attacker.example",
		"https://oauth2.googleapis.com/token/../evil",
		"https://oauth2.googleapis.com/token%2f..",
		"https://oauth2.googleapis.com:8443/token",
		"http://oauth2.googleapis.com/token",
		"https://evil.googleapis.com/token",
		"https://oauth2.s3nsapis.fr/token",
	}
	for _, uri := range badTokenURIs {
		t.Run("rejects tokenUri "+uri, func(t *testing.T) {
			payload, err := json.Marshal(map[string]any{
				"authenticationType": "jwt",
				"clientEmail":        "sa@test-project.iam.gserviceaccount.com",
				"defaultProject":     "test-project",
				"tokenUri":           uri,
			})
			require.NoError(t, err)

			_, err = NewCloudTraceDatasource(context.Background(), backend.DataSourceInstanceSettings{
				JSONData:                payload,
				DecryptedSecureJSONData: map[string]string{"privateKey": pemKey},
			})
			require.ErrorContains(t, err, "tokenUri is restricted")
		})
	}

	badDomains := []string{
		"attacker.example",
		"127.0.0.1:1234",
		"googleapis.com.attacker.example",
		"googleapis.com/evil",
		"googleapis.com%2fevil",
		"googleapis.com:443",
		" googleapis.com ",
		"GOOGLEAPIS.COM",
	}
	authConfigs := []struct {
		name     string
		jsonData map[string]any
		secure   map[string]string
	}{
		{
			name: "jwt",
			jsonData: map[string]any{
				"authenticationType": "jwt",
				"clientEmail":        "sa@test-project.iam.gserviceaccount.com",
				"defaultProject":     "test-project",
			},
			secure: map[string]string{"privateKey": pemKey},
		},
		{
			name: "jwt_impersonation",
			jsonData: map[string]any{
				"authenticationType":          "jwt",
				"clientEmail":                 "sa@test-project.iam.gserviceaccount.com",
				"defaultProject":              "test-project",
				"usingImpersonation":          true,
				"serviceAccountToImpersonate": "target@test-project.iam.gserviceaccount.com",
			},
			secure: map[string]string{"privateKey": pemKey},
		},
		{
			name: "gce",
			jsonData: map[string]any{
				"authenticationType": "gce",
				"defaultProject":     "test-project",
			},
		},
		{
			name: "accessToken",
			jsonData: map[string]any{
				"authenticationType": "accessToken",
				"defaultProject":     "test-project",
			},
			secure: map[string]string{"accessToken": "test-access-token"},
		},
		{
			name: "oauthPassthrough",
			jsonData: map[string]any{
				"authenticationType": "oauthPassthrough",
				"oauthPassThru":      true,
				"defaultProject":     "test-project",
			},
		},
	}

	for _, auth := range authConfigs {
		for _, dom := range badDomains {
			t.Run("rejects universeDomain "+dom+" for "+auth.name, func(t *testing.T) {
				cfg := make(map[string]any, len(auth.jsonData)+1)
				for k, v := range auth.jsonData {
					cfg[k] = v
				}
				cfg["universeDomain"] = dom
				payload, err := json.Marshal(cfg)
				require.NoError(t, err)

				_, err = NewCloudTraceDatasource(context.Background(), backend.DataSourceInstanceSettings{
					JSONData:                payload,
					DecryptedSecureJSONData: auth.secure,
				})
				require.ErrorContains(t, err, "universeDomain is restricted")
			})
		}
	}

	t.Run("toServiceAccountJSON pins token_uri and rejects invalid endpoints", func(t *testing.T) {
		saBytes, err := (config{
			ClientEmail:    "sa@test-project.iam.gserviceaccount.com",
			DefaultProject: "test-project",
		}).toServiceAccountJSON(pemKey)
		require.NoError(t, err)

		var parsed serviceAccountJSON
		require.NoError(t, json.Unmarshal(saBytes, &parsed))
		require.Equal(t, "https://oauth2.googleapis.com/token", parsed.TokenURI)
		require.Equal(t, "", parsed.UniverseDomain)

		_, err = (config{TokenURI: "http://attacker.example/token"}).toServiceAccountJSON(pemKey)
		require.ErrorContains(t, err, "tokenUri is restricted")

		_, err = (config{UniverseDomain: "attacker.example"}).toServiceAccountJSON(pemKey)
		require.ErrorContains(t, err, "universeDomain is restricted")
	})

	t.Run("CreateOauthClient rejects non-default universeDomain", func(t *testing.T) {
		ds := &CloudTraceDatasource{
			oauthPassThrough: true,
			universeDomain:   "attacker.example",
		}
		_, err := ds.CreateOauthClient(context.Background(), map[string]string{"Authorization": "Bearer test-token"})
		require.ErrorContains(t, err, "universeDomain is restricted")
	})

	t.Run("accepts default tokenUri and universeDomain", func(t *testing.T) {
		inst, err := NewCloudTraceDatasource(context.Background(), backend.DataSourceInstanceSettings{
			JSONData:                json.RawMessage(`{"authenticationType":"jwt","clientEmail":"sa@test-project.iam.gserviceaccount.com","defaultProject":"test-project","tokenUri":"https://oauth2.googleapis.com/token","universeDomain":"googleapis.com"}`),
			DecryptedSecureJSONData: map[string]string{"privateKey": pemKey},
		})
		require.NoError(t, err)
		ds := inst.(*CloudTraceDatasource)
		defer ds.Dispose()
		require.Equal(t, "googleapis.com", ds.universeDomain)
	})
}

func TestNewCloudTraceDatasource_AllowlistedUniverseDomain(t *testing.T) {
	pemKey := testPrivateKeyPEM(t)

	t.Run("accepts matching s3nsapis.fr universeDomain and tokenUri for JWT", func(t *testing.T) {
		inst, err := NewCloudTraceDatasource(context.Background(), backend.DataSourceInstanceSettings{
			JSONData: json.RawMessage(`{
				"authenticationType": "jwt",
				"clientEmail": "sa@s3ns-project.iam.gserviceaccount.com",
				"defaultProject": "s3ns:project-1",
				"tokenUri": "https://oauth2.s3nsapis.fr/token",
				"universeDomain": "s3nsapis.fr"
			}`),
			DecryptedSecureJSONData: map[string]string{"privateKey": pemKey},
		})
		require.NoError(t, err)
		ds := inst.(*CloudTraceDatasource)
		defer ds.Dispose()
		require.Equal(t, "s3nsapis.fr", ds.universeDomain)
	})

	t.Run("pins token_uri to matching allowlisted universeDomain when tokenUri is omitted", func(t *testing.T) {
		saBytes, err := (config{
			ClientEmail:    "sa@s3ns-project.iam.gserviceaccount.com",
			DefaultProject: "s3ns:project-1",
			UniverseDomain: "s3nsapis.fr",
		}).toServiceAccountJSON(pemKey)
		require.NoError(t, err)

		var parsed serviceAccountJSON
		require.NoError(t, json.Unmarshal(saBytes, &parsed))
		require.Equal(t, "https://oauth2.s3nsapis.fr/token", parsed.TokenURI)
		require.Equal(t, "s3nsapis.fr", parsed.UniverseDomain)
	})

	t.Run("rejects mismatched universeDomain/tokenUri pairs and non-allowlisted domains", func(t *testing.T) {
		_, err := NewCloudTraceDatasource(context.Background(), backend.DataSourceInstanceSettings{
			JSONData:                json.RawMessage(`{"authenticationType":"accessToken","defaultProject":"s3ns:project-1","universeDomain":"attacker.example"}`),
			DecryptedSecureJSONData: map[string]string{"accessToken": "sovereign-token"},
		})
		require.ErrorContains(t, err, "universeDomain is restricted")

		_, err = NewCloudTraceDatasource(context.Background(), backend.DataSourceInstanceSettings{
			JSONData:                json.RawMessage(`{"authenticationType":"jwt","clientEmail":"sa@s3ns-project.iam.gserviceaccount.com","defaultProject":"s3ns:project-1","tokenUri":"https://oauth2.googleapis.com/token","universeDomain":"s3nsapis.fr"}`),
			DecryptedSecureJSONData: map[string]string{"privateKey": pemKey},
		})
		require.ErrorContains(t, err, `tokenUri is restricted to "https://oauth2.s3nsapis.fr/token"`)

		_, err = NewCloudTraceDatasource(context.Background(), backend.DataSourceInstanceSettings{
			JSONData:                json.RawMessage(`{"authenticationType":"jwt","clientEmail":"sa@test-project.iam.gserviceaccount.com","defaultProject":"test-project","tokenUri":"https://oauth2.s3nsapis.fr/token"}`),
			DecryptedSecureJSONData: map[string]string{"privateKey": pemKey},
		})
		require.ErrorContains(t, err, `tokenUri is restricted to "https://oauth2.googleapis.com/token"`)
	})
}

func TestSanitizeErrorMessage_PlainGRPCError(t *testing.T) {
	err := fmt.Errorf("filter query: %w", status.Error(codes.PermissionDenied, "caller lacks cloudtrace.traces.list"))

	require.Equal(t, "rpc error: code = PermissionDenied desc = caller lacks cloudtrace.traces.list", sanitizeErrorMessage(err))
}

type testCaptureLogger struct {
	mu      sync.Mutex
	entries []string
}

func installCaptureLogger(t *testing.T) *testCaptureLogger {
	t.Helper()
	orig := log.DefaultLogger
	rec := &testCaptureLogger{}
	log.DefaultLogger = rec
	t.Cleanup(func() { log.DefaultLogger = orig })
	return rec
}

func (l *testCaptureLogger) record(level, msg string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, fmt.Sprintf("%s %s %v", level, msg, args))
}

func (l *testCaptureLogger) joined() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.entries, "\n")
}

func (l *testCaptureLogger) Debug(msg string, args ...any)            { l.record("DEBUG", msg, args...) }
func (l *testCaptureLogger) Info(msg string, args ...any)             { l.record("INFO", msg, args...) }
func (l *testCaptureLogger) Warn(msg string, args ...any)             { l.record("WARN", msg, args...) }
func (l *testCaptureLogger) Error(msg string, args ...any)            { l.record("ERROR", msg, args...) }
func (l *testCaptureLogger) With(_ ...any) log.Logger                 { return l }
func (l *testCaptureLogger) Level() log.Level                         { return log.Debug }
func (l *testCaptureLogger) FromContext(_ context.Context) log.Logger { return l }

func TestBuildHTTPClients_ScopingAndTLS13(t *testing.T) {
	var offeredVersions []uint16
	var seenAuth, seenCustom string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		seenCustom = r.Header.Get("X-Datasource-Secret")
		w.WriteHeader(http.StatusOK)
	}))
	srv.TLS = &tls.Config{
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			offeredVersions = append([]uint16(nil), hello.SupportedVersions...)
			return nil, nil
		},
	}
	srv.StartTLS()
	defer srv.Close()

	// Include malformed server proxy config to verify it does not break Trace.
	cfg := backend.NewGrafanaCfg(map[string]string{
		featuretoggles.EnabledFeatures:           featuretoggles.PluginsForceTLS13,
		proxy.PluginSecureSocksProxyEnabled:      "true",
		proxy.PluginSecureSocksProxyProxyAddress: "://not-valid",
	})
	ctx := backend.WithGrafanaConfig(context.Background(), cfg)
	settings := backend.DataSourceInstanceSettings{
		BasicAuthEnabled: true,
		BasicAuthUser:    "user",
		JSONData:         json.RawMessage(`{"timeout":12,"tlsSkipVerify":true,"httpHeaderName1":"X-Datasource-Secret"}`),
		DecryptedSecureJSONData: map[string]string{
			"basicAuthPassword": "pass",
			"httpHeaderValue1":  "topsecret",
		},
	}

	authClient, err := buildAuthHTTPClient(ctx, settings)
	require.NoError(t, err)
	require.Equal(t, 12*time.Second, authClient.Timeout)

	// Self-signed cert must still be rejected (tlsSkipVerify ignored) and only TLS 1.3 offered.
	_, err = authClient.Get(srv.URL)
	require.Error(t, err)
	var unknownAuth x509.UnknownAuthorityError
	require.ErrorAs(t, err, &unknownAuth)
	require.Equal(t, []uint16{tls.VersionTLS13}, offeredVersions)
	require.Empty(t, seenAuth)
	require.Empty(t, seenCustom)

	// Also verify over plain HTTP that BasicAuth and custom headers are not sent.
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		seenCustom = r.Header.Get("X-Datasource-Secret")
		w.WriteHeader(http.StatusOK)
	}))
	defer plain.Close()
	resp, err := authClient.Get(plain.URL)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Empty(t, seenAuth)
	require.Empty(t, seenCustom)

	// Metadata client caps timeout at 5s, bypasses HTTP_PROXY, and honors smaller configured timeouts.
	// Go never proxies loopback addresses, so a request to an httptest server
	// cannot show whether the proxy is bypassed: check the transport instead.
	metaClient, err := buildMetadataHTTPClient(ctx, settings)
	require.NoError(t, err)
	require.Equal(t, metadataRequestTimeout, metaClient.Timeout)
	require.Nil(t, baseTransport(t, metaClient).Proxy, "metadata client must not use HTTP_PROXY")
	require.NotNil(t, baseTransport(t, authClient).Proxy, "control: the auth client honors proxy environment variables")
	metaResp, err := metaClient.Get(plain.URL)
	require.NoError(t, err)
	_ = metaResp.Body.Close()

	shortMeta, err := buildMetadataHTTPClient(ctx, backend.DataSourceInstanceSettings{
		JSONData: json.RawMessage(`{"timeout":1}`),
	})
	require.NoError(t, err)
	require.Equal(t, 1*time.Second, shortMeta.Timeout)
}

func TestNewCloudTraceDatasource_SanitizesClientInitErrorAndSetsHTTPClients(t *testing.T) {
	t.Run("sets SDK HTTP clients on oauthPassthrough instance", func(t *testing.T) {
		inst, err := NewCloudTraceDatasource(context.Background(), backend.DataSourceInstanceSettings{
			JSONData: json.RawMessage(`{"authenticationType":"oauthPassthrough","oauthPassThru":true}`),
		})
		require.NoError(t, err)
		ds := inst.(*CloudTraceDatasource)
		defer ds.Dispose()
		require.NotNil(t, ds.authHTTPClient)
		require.NotNil(t, ds.metadataHTTPClient)
	})

	t.Run("preserves impersonation validation error and hides malformed private key details", func(t *testing.T) {
		pemKey := testPrivateKeyPEM(t)
		_, err := NewCloudTraceDatasource(context.Background(), backend.DataSourceInstanceSettings{
			JSONData:                json.RawMessage(`{"authenticationType":"jwt","clientEmail":"sa@p.iam.gserviceaccount.com","usingImpersonation":true}`),
			DecryptedSecureJSONData: map[string]string{"privateKey": pemKey},
		})
		require.ErrorContains(t, err, "target service account must be provided")

		_, err = NewCloudTraceDatasource(context.Background(), backend.DataSourceInstanceSettings{
			JSONData:                json.RawMessage(`{"authenticationType":"jwt","clientEmail":"sa@p.iam.gserviceaccount.com"}`),
			DecryptedSecureJSONData: map[string]string{"privateKey": "NOT_A_PEM_KEY"},
		})
		require.ErrorContains(t, err, cloudtrace.InvalidPrivateKeyMessage)
		require.NotContains(t, err.Error(), "NOT_A_PEM_KEY")
	})
}

// impersonationFailedMessage is the sanitized message for an IAM Credentials
// generateAccessToken failure with the given HTTP status (401, 403 or 404).
func impersonationFailedMessage(code string) string {
	return healthAuthErrorMessage + ": service account impersonation failed (HTTP " + code + "); " +
		"check that the IAM Service Account Credentials API is enabled, the target service account exists, " +
		"and the credentials have the Service Account Token Creator role (roles/iam.serviceAccountTokenCreator) on it"
}

// baseTransport returns the *http.Transport underneath an SDK credential client.
func baseTransport(t *testing.T, c *http.Client) *http.Transport {
	t.Helper()
	it, ok := c.Transport.(*idleClosingTransport)
	require.True(t, ok, "credential client transport should expose its base *http.Transport")
	require.NotNil(t, it.base)
	return it.base
}

func TestCredentialHTTPClients_SkipContextualMiddleware(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// The SDK's HAR capture (X-Grafana-HAR-Capture) attaches a contextual
	// middleware like this one that records request and response bodies.
	var captured atomic.Int32
	ctx := httpclient.WithContextualMiddleware(context.Background(), httpclient.NamedMiddlewareFunc("capture", func(_ httpclient.Options, next http.RoundTripper) http.RoundTripper {
		return httpclient.RoundTripperFunc(func(r *http.Request) (*http.Response, error) {
			captured.Add(1)
			return next.RoundTrip(r)
		})
	}))
	get := func(c *http.Client) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
		require.NoError(t, err)
		resp, err := c.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
	}

	// Control: a default SDK client runs contextual middlewares.
	defaultClient, err := httpclient.New()
	require.NoError(t, err)
	get(defaultClient)
	require.Equal(t, int32(1), captured.Load())

	authClient, err := buildAuthHTTPClient(context.Background(), backend.DataSourceInstanceSettings{})
	require.NoError(t, err)
	metaClient, err := buildMetadataHTTPClient(context.Background(), backend.DataSourceInstanceSettings{})
	require.NoError(t, err)
	get(authClient)
	get(metaClient)
	require.Equal(t, int32(1), captured.Load(), "credential clients must not run contextual middlewares such as HAR capture")
}

func TestDispose_ClosesIdleCredentialConnections(t *testing.T) {
	var closed atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateClosed {
			closed.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	authClient, err := buildAuthHTTPClient(context.Background(), backend.DataSourceInstanceSettings{})
	require.NoError(t, err)
	metaClient, err := buildMetadataHTTPClient(context.Background(), backend.DataSourceInstanceSettings{})
	require.NoError(t, err)
	for _, c := range []*http.Client{authClient, metaClient} {
		resp, err := c.Get(srv.URL)
		require.NoError(t, err)
		_ = resp.Body.Close()
	}

	ds := &CloudTraceDatasource{authHTTPClient: authClient, metadataHTTPClient: metaClient}
	ds.Dispose()
	require.Eventually(t, func() bool { return closed.Load() == 2 }, 5*time.Second, 10*time.Millisecond,
		"Dispose should close the idle connections of both credential clients")
}

func TestCheckHealth_TestConnectionErrorLogsGRPCCode(t *testing.T) {
	rec := installCaptureLogger(t)
	client := mocks.NewAPI(t)
	client.On("TestConnection", mock.Anything, "p").Return(fmt.Errorf("list traces: %w",
		status.Error(codes.Unauthenticated, `transport: per-RPC creds failed due to error: impersonate: status code 403: {"error":"RAW_IAM_BODY"}`)))
	ds := CloudTraceDatasource{client: client}

	res, err := ds.CheckHealth(context.Background(), newHealthRequest(`{"authenticationType":"accessToken","defaultProject":"p"}`))

	require.NoError(t, err)
	require.Equal(t, impersonationFailedMessage("403"), res.Message)
	logged := rec.joined()
	require.Contains(t, logged, "failed to run test query")
	require.Contains(t, logged, "service account impersonation failed (HTTP 403)")
	require.Contains(t, logged, "code Unauthenticated")
	require.NotContains(t, logged, "RAW_IAM_BODY")
	require.NotContains(t, res.Message, "RAW_IAM_BODY")
}

func TestTimeoutsAreNotReportedAsCredentialsProblems(t *testing.T) {
	client := mocks.NewAPI(t)
	client.On("ListTraces", mock.Anything, mock.Anything).Return(nil, context.DeadlineExceeded)
	client.On("TestConnection", mock.Anything, "p").Return(fmt.Errorf("list traces: %w", context.DeadlineExceeded))
	ds := &CloudTraceDatasource{client: client}

	resp, err := ds.QueryData(context.Background(), &backend.QueryDataRequest{
		Queries: []backend.DataQuery{{RefID: "A", JSON: []byte(`{"projectId":"p","queryText":""}`)}},
	})
	require.NoError(t, err)
	require.EqualError(t, resp.Responses["A"].Error, "filter query: the request timed out; try a shorter time range or a more specific filter")

	res, err := ds.CheckHealth(context.Background(), newHealthRequest(`{"authenticationType":"accessToken","defaultProject":"p"}`))
	require.NoError(t, err)
	require.Equal(t, "failed to run test query: the request timed out", res.Message)
}

func TestNewCloudTraceDatasource_SetupErrorCauses(t *testing.T) {
	keyPEM := testPrivateKeyPEM(t)
	pastedKey, err := json.Marshal(map[string]string{"type": "service_account", "private_key": keyPEM})
	require.NoError(t, err)
	notJSON := filepath.Join(t.TempDir(), "adc.json")
	require.NoError(t, os.WriteFile(notJSON, []byte("not json"), 0o600))

	for _, tt := range []struct {
		name    string
		adc     string
		wantLog string
	}{
		{name: "missing credentials file", adc: "/nonexistent/adc.json", wantLog: "step create client error cannot read the configured file: no such file or directory"},
		{name: "key JSON pasted into GOOGLE_APPLICATION_CREDENTIALS", adc: string(pastedKey), wantLog: "step create client error cannot read the configured file: "},
		{name: "credentials file is not JSON", adc: notJSON, wantLog: "step create client error invalid character"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := installCaptureLogger(t)
			t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", tt.adc)
			_, err := NewCloudTraceDatasource(context.Background(), backend.DataSourceInstanceSettings{
				JSONData: json.RawMessage(`{"authenticationType":"gce"}`),
			})
			require.EqualError(t, err, "create client: "+clientInitErrorMessage)
			require.Contains(t, rec.joined(), "ERROR failed to set up the data source [")
			require.Contains(t, rec.joined(), tt.wantLog)
			// Neither the path nor a key pasted in its place may be reported.
			for _, secret := range []string{"PRIVATE KEY", keyPEM[60:100], "/nonexistent"} {
				require.NotContains(t, err.Error()+rec.joined(), secret)
			}
		})
	}

	t.Run("invalid inline key keeps its own message and is not logged", func(t *testing.T) {
		rec := installCaptureLogger(t)
		_, err := NewCloudTraceDatasource(context.Background(), backend.DataSourceInstanceSettings{
			JSONData:                json.RawMessage(`{"authenticationType":"jwt","clientEmail":"sa@p.iam.gserviceaccount.com"}`),
			DecryptedSecureJSONData: map[string]string{"privateKey": "-----BEGIN PRIVATE KEY-----\nbm90LWEta2V5\n-----END PRIVATE KEY-----\n"},
		})
		require.EqualError(t, err, "create client: "+cloudtrace.InvalidPrivateKeyMessage)
		require.NotContains(t, rec.joined(), "ERROR")
	})
}
