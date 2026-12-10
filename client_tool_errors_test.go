// Tencent is pleased to support the open source community by making trpc-mcp-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-mcp-go is licensed under the Apache License Version 2.0.

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCallToolStreamableHTTPErrors(t *testing.T) {
	for _, tc := range []struct {
		name        string
		callStatus  int
		contentType string
		rpcError    bool
		toolError   bool
		retry       bool
	}{
		{name: "client error", callStatus: http.StatusBadRequest},
		{name: "server error with retries", callStatus: http.StatusServiceUnavailable, retry: true},
		{name: "server error with SSE content type", callStatus: http.StatusBadGateway, contentType: "text/event-stream"},
		{name: "JSON-RPC error over HTTP 200", callStatus: http.StatusOK, rpcError: true},
		{name: "tool execution error over HTTP 200", callStatus: http.StatusOK, toolError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req JSONRPCRequest
				require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
				switch req.Method {
				case MethodInitialize:
					w.Header().Set("Content-Type", "application/json")
					require.NoError(t, json.NewEncoder(w).Encode(newJSONRPCResponse(req.ID, testHTTPInitializeResponse())))
				case "notifications/initialized":
					w.WriteHeader(http.StatusAccepted)
				case MethodToolsCall:
					calls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					if tc.contentType != "" {
						w.Header().Set("Content-Type", tc.contentType)
					}
					w.WriteHeader(tc.callStatus)
					if tc.rpcError {
						require.NoError(t, json.NewEncoder(w).Encode(newJSONRPCErrorResponse(req.ID, ErrCodeInvalidParams, "invalid params", nil)))
					} else if tc.toolError {
						require.NoError(t, json.NewEncoder(w).Encode(newJSONRPCResponse(req.ID, map[string]interface{}{
							"isError": true, "content": []interface{}{},
						})))
					}
				default:
					t.Errorf("unexpected request method %q", req.Method)
				}
			}))
			defer server.Close()
			options := []ClientOption{WithClientGetSSEEnabled(false)}
			if tc.retry {
				options = append(options, WithRetry(smallHTTPStatusRetry()))
			}
			c, err := NewClient(server.URL, Implementation{Name: "test", Version: "1"}, options...)
			require.NoError(t, err)
			defer func() { require.NoError(t, c.Close()) }()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_, err = c.Initialize(ctx, nil)
			require.NoError(t, err)
			result, err := c.CallTool(ctx, taskToolRequest())
			switch {
			case tc.rpcError:
				_ = requireToolCallRPCError(t, err)
				var httpErr *HTTPStatusError
				require.NotErrorAs(t, err, &httpErr)
			case tc.toolError:
				require.NoError(t, err)
				require.True(t, result.IsError)
			default:
				require.ErrorIs(t, err, ErrHTTPRequestFailed)
				requireHTTPStatus(t, err, MethodToolsCall, tc.callStatus)
			}
			wantCalls := int32(1)
			if tc.retry {
				wantCalls++
			}
			require.Equal(t, wantCalls, calls.Load())
		})
	}
}

func TestCallToolStatelessHTTPAndRPCError(t *testing.T) {
	for _, withTasks := range []bool{false, true} {
		for _, failedMethod := range []string{MethodToolsCall, "tasks/get"} {
			if !withTasks && failedMethod == "tasks/get" {
				continue
			}
			t.Run(fmt.Sprintf("tasks=%v/%s", withTasks, failedMethod), func(t *testing.T) {
				var failures atomic.Int32
				c := statelessTestClient(t, func(w http.ResponseWriter, r *http.Request) {
					req := modernRequest(t, r)
					if req.Method == failedMethod {
						failures.Add(1)
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusServiceUnavailable)
						require.NoError(t, json.NewEncoder(w).Encode(newJSONRPCErrorResponse(
							req.ID, ErrCodeInvalidParams, "invalid params", map[string]string{"param": "value"},
						)))
						return
					}
					switch req.Method {
					case "server/discover":
						modernReply(t, w, req, modernDiscovery())
					case MethodToolsList:
						modernReply(t, w, req, map[string]interface{}{
							"resultType": "complete",
							"tools": []interface{}{map[string]interface{}{
								"name": taskToolRequest().Params.Name, "inputSchema": map[string]string{"type": "object"},
							}},
						})
					case MethodToolsCall:
						modernReply(t, w, req, taskHandle())
					default:
						t.Errorf("unexpected request method %q", req.Method)
					}
				}, WithRetry(smallHTTPStatusRetry()), WithTasks(withTasks))
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				_, err := c.Initialize(ctx, nil)
				require.NoError(t, err)
				_, err = c.CallTool(ctx, taskToolRequest())
				requireHTTPStatus(t, err, failedMethod, http.StatusServiceUnavailable)
				if withTasks {
					var taskErr *TaskError
					require.ErrorAs(t, err, &taskErr)
					if failedMethod == "tasks/get" {
						require.Equal(t, "task-1", taskErr.TaskID())
					}
					var rpcErr *TaskRPCError
					require.ErrorAs(t, err, &rpcErr)
					require.Equal(t, ErrCodeInvalidParams, rpcErr.Code)
					require.JSONEq(t, `{"param":"value"}`, string(rpcErr.Data))
				} else {
					rpcErr := requireToolCallRPCError(t, err)
					require.Equal(t, map[string]interface{}{"param": "value"}, rpcErr.Data)
				}
				require.EqualValues(t, 1, failures.Load(), "valid protocol errors must not be retried")
			})
		}
	}
}

func TestCallToolLegacySSEHTTPStatus(t *testing.T) {
	var messages = make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "event: endpoint\ndata: /message\n\n")
			w.(http.Flusher).Flush()
			for {
				select {
				case message := <-messages:
					_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", message)
					w.(http.Flusher).Flush()
				case <-r.Context().Done():
					return
				}
			}
		}
		var req JSONRPCRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		switch req.Method {
		case MethodInitialize:
			response, err := json.Marshal(newJSONRPCResponse(req.ID, testHTTPInitializeResponse()))
			require.NoError(t, err)
			messages <- response
			w.WriteHeader(http.StatusAccepted)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case MethodToolsCall:
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		default:
			t.Errorf("unexpected request method %q", req.Method)
		}
	}))
	defer server.Close()
	c, err := NewSSEClient(server.URL, Implementation{Name: "test", Version: "1"})
	require.NoError(t, err)
	defer func() { require.NoError(t, c.Close()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err = c.Initialize(ctx, nil)
	require.NoError(t, err)
	_, err = c.CallTool(ctx, taskToolRequest())
	require.ErrorIs(t, err, ErrHTTPRequestFailed)
	requireHTTPStatus(t, err, MethodToolsCall, http.StatusServiceUnavailable)
}

type toolTestHTTPHandler func(context.Context, *http.Client, *http.Request) (*http.Response, error)

func (h toolTestHTTPHandler) Handle(ctx context.Context, c *http.Client, req *http.Request) (*http.Response, error) {
	return h(ctx, c, req)
}

func TestCallToolPreservesTransportError(t *testing.T) {
	c, err := NewClient("http://unused", Implementation{Name: "test", Version: "1"},
		WithHTTPReqHandler(toolTestHTTPHandler(func(context.Context, *http.Client, *http.Request) (*http.Response, error) {
			return nil, context.DeadlineExceeded
		})))
	require.NoError(t, err)
	c.setState(StateInitialized)
	defer func() { require.NoError(t, c.Close()) }()
	_, err = c.CallTool(context.Background(), taskToolRequest())
	require.ErrorIs(t, err, ErrHTTPRequestFailed)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	var httpErr *HTTPStatusError
	require.NotErrorAs(t, err, &httpErr)
}

func requireHTTPStatus(t *testing.T, err error, method string, code int) {
	t.Helper()
	var status *HTTPStatusError
	require.ErrorAs(t, err, &status)
	require.Equal(t, code, status.StatusCode)
	require.Equal(t, method, status.Method)
}

func requireToolCallRPCError(t *testing.T, err error) *ToolCallRPCError {
	t.Helper()
	var rpcErr *ToolCallRPCError
	require.ErrorAs(t, err, &rpcErr)
	require.Equal(t, ErrCodeInvalidParams, rpcErr.Code)
	require.Equal(t, "invalid params", rpcErr.Message)
	return rpcErr
}

func testHTTPInitializeResponse() map[string]interface{} {
	return map[string]interface{}{
		"protocolVersion": ProtocolVersion_2025_03_26,
		"capabilities":    map[string]interface{}{},
		"serverInfo":      Implementation{Name: "test", Version: "1"},
	}
}

func smallHTTPStatusRetry() RetryConfig {
	return RetryConfig{
		MaxRetries: 1, InitialBackoff: time.Millisecond, BackoffFactor: 1, MaxBackoff: time.Millisecond,
	}
}
