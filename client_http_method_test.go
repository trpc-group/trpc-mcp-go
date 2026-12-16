// Tencent is pleased to support the open source community by making trpc-mcp-go available.
//
// Copyright (C) 2025 Tencent. All rights reserved.
//
// trpc-mcp-go is licensed under the Apache License Version 2.0.

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type httpMethodTestHandler func(context.Context, *http.Client, *http.Request) (*http.Response, error)

func (h httpMethodTestHandler) Handle(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error) {
	return h(ctx, client, req)
}

func TestRPCMethodFromContext(t *testing.T) {
	require.Empty(t, RPCMethodFromContext(context.Background()))
	for _, tc := range []struct {
		name     string
		new      func(string, Implementation, ...ClientOption) (*Client, error)
		protocol string
		methods  []string
	}{
		{"streamable", NewClient, ProtocolVersion_2025_03_26,
			[]string{MethodInitialize, "notifications/initialized", MethodToolsList, MethodToolsCall, "tasks/get"}},
		{"stateless", NewClient, ProtocolVersion_2026_07_28,
			[]string{"server/discover", MethodToolsList, MethodToolsCall, "tasks/get"}},
		{"legacy SSE", NewSSEClient, ProtocolVersion_2024_11_05,
			[]string{"", MethodInitialize, "notifications/initialized", MethodToolsList, MethodToolsCall, "tasks/get"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type callerKey struct{}
			type hookKey struct{}

			ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), callerKey{}, "caller"), 5*time.Second)
			defer cancel()
			server := newRPCMethodTestServer(t, tc.protocol)
			t.Cleanup(server.Close)
			var methods []string
			client, err := tc.new(server.URL, Implementation{Name: "rpc-method-test", Version: "1"},
				WithProtocolVersion(tc.protocol), WithTasks(true), WithClientGetSSEEnabled(false),
				WithHTTPBeforeRequest(func(ctx context.Context, req *http.Request) error {
					method := RPCMethodFromContext(ctx)
					require.Equal(t, method, RPCMethodFromContext(req.Context()))
					if req.Method == http.MethodPost {
						require.NotEmpty(t, method)
						if method == MethodToolsList {
							// Exercise replacement without the SDK's method value.
							ctx = context.Background()
						}
						*req = *req.WithContext(context.WithValue(ctx, hookKey{}, "hook"))
					}
					return nil
				}),
				WithHTTPReqHandler(httpMethodTestHandler(func(handlerCtx context.Context, client *http.Client, req *http.Request) (*http.Response, error) {
					method := RPCMethodFromContext(handlerCtx)
					require.Equal(t, method, RPCMethodFromContext(req.Context()))
					methods = append(methods, method)
					if req.Method == http.MethodPost {
						require.Equal(t, "caller", handlerCtx.Value(callerKey{}))
						wantDeadline, _ := ctx.Deadline()
						deadline, ok := handlerCtx.Deadline()
						require.True(t, ok)
						require.Equal(t, wantDeadline, deadline)
						require.Nil(t, handlerCtx.Value(hookKey{}))
						require.Equal(t, "hook", req.Context().Value(hookKey{}))
					}
					if method == MethodToolsCall {
						require.Nil(t, req.GetBody, "task submissions must remain non-replayable")
					}
					return client.Do(req.WithContext(handlerCtx))
				})),
			)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, client.Close()) })
			_, err = client.Initialize(ctx, nil)
			require.NoError(t, err)
			if tc.protocol != ProtocolVersion_2026_07_28 {
				_, err = client.ListTools(ctx, &ListToolsRequest{})
				require.NoError(t, err)
			}
			_, err = client.CallTool(ctx, taskToolRequest())
			require.NoError(t, err)
			require.Equal(t, tc.methods, methods)
		})
	}
}

func newRPCMethodTestServer(t *testing.T, protocol string) *httptest.Server {
	t.Helper()
	legacy := protocol == ProtocolVersion_2024_11_05
	messages := make(chan []byte, 1)
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if legacy && r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher := w.(http.Flusher)
			if _, err := fmt.Fprint(w, "event: endpoint\ndata: /message\n\n"); err != nil {
				return
			}
			flusher.Flush()
			for {
				select {
				case message := <-messages:
					if _, err := fmt.Fprintf(w, "event: message\ndata: %s\n\n", message); err != nil {
						return
					}
					flusher.Flush()
				case <-r.Context().Done():
					return
				}
			}
		}
		var req JSONRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		var result interface{}
		switch req.Method {
		case MethodInitialize:
			result = InitializeResult{ProtocolVersion: protocol, ServerInfo: Implementation{Name: "fixture", Version: "1"}}
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		case "server/discover":
			result = modernDiscovery()
		case MethodToolsList:
			result = map[string]interface{}{"resultType": "complete", "tools": []interface{}{
				map[string]interface{}{"name": taskToolRequest().Params.Name, "inputSchema": map[string]interface{}{"type": "object"}},
			}}
		case MethodToolsCall:
			result = taskHandle()
		case "tasks/get":
			details := taskResult("completed")
			details["result"] = NewTextResult("done")
			result = details
		default:
			t.Errorf("unexpected RPC method %q", req.Method)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if !legacy {
			taskLifecycleReply(t, w, &req, result)
			return
		}
		data, err := json.Marshal(newJSONRPCResponse(req.ID, result))
		if err != nil {
			t.Error(err)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		select {
		case messages <- data:
		case <-r.Context().Done():
		}
	}))
}
