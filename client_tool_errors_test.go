// Tencent is pleased to support the open source community by making trpc-mcp-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-mcp-go is licensed under the Apache License Version 2.0.

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
		{name: "JSON-RPC body over unexpected HTTP 202", callStatus: http.StatusAccepted, rpcError: true},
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
			var methods []string
			type requestHookKey struct{}
			options := []ClientOption{
				WithClientGetSSEEnabled(false),
				WithHTTPBeforeRequest(func(ctx context.Context, req *http.Request) error {
					*req = *req.WithContext(context.WithValue(ctx, requestHookKey{}, "from hook"))
					return nil
				}),
				WithHTTPReqHandler(toolTestHTTPHandler(func(ctx context.Context, c *http.Client, req *http.Request) (*http.Response, error) {
					method := RPCMethodFromContext(ctx)
					require.Equal(t, method, RPCMethodFromContext(req.Context()))
					require.Equal(t, "from hook", ctx.Value(requestHookKey{}))
					require.Equal(t, "from hook", req.Context().Value(requestHookKey{}))
					methods = append(methods, method)
					return c.Do(req)
				})),
			}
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
			case tc.rpcError && tc.callStatus == http.StatusOK:
				require.Nil(t, requireToolCallRPCError(t, err).Data)
				var httpErr *HTTPStatusError
				require.NotErrorAs(t, err, &httpErr)
			case tc.toolError:
				require.NoError(t, err)
				require.True(t, result.IsError)
			default:
				require.ErrorIs(t, err, ErrHTTPRequestFailed)
				requireHTTPStatus(t, err, MethodToolsCall, tc.callStatus)
				var rpcErr *ToolCallRPCError
				require.NotErrorAs(t, err, &rpcErr)
			}
			wantCalls := int32(1)
			if tc.retry {
				wantCalls++
			}
			require.Equal(t, wantCalls, calls.Load())
			wantMethods := []string{MethodInitialize, "notifications/initialized"}
			for i := int32(0); i < wantCalls; i++ {
				wantMethods = append(wantMethods, MethodToolsCall)
			}
			require.Equal(t, wantMethods, methods)
		})
	}
}

func TestTaskErrorsRetainHTTPRPCAndCancellation(t *testing.T) {
	for _, tc := range []struct {
		method, protocol, taskID string
		status                   int
		rpcError                 bool
	}{
		{MethodToolsCall, ProtocolVersion_2025_03_26, "", http.StatusServiceUnavailable, false},
		{"tasks/get", ProtocolVersion_2025_03_26, "task-1", http.StatusServiceUnavailable, false},
		{"tasks/get", ProtocolVersion_2026_07_28, "task-1", http.StatusForbidden, true},
		{"tasks/get", ProtocolVersion_2025_03_26, "task-1", http.StatusOK, true},
		{MethodToolsList, ProtocolVersion_2026_07_28, "", http.StatusForbidden, true},
	} {
		t.Run(fmt.Sprintf("%s/%s/%d", tc.method, tc.protocol, tc.status), func(t *testing.T) {
			cause := errors.New("caller stopped waiting for the tool")
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			var methods []string
			handler := toolTestHTTPHandler(func(_ context.Context, _ *http.Client, req *http.Request) (*http.Response, error) {
				defer func() { require.NoError(t, req.Body.Close()) }()
				var rpc JSONRPCRequest
				require.NoError(t, json.NewDecoder(req.Body).Decode(&rpc))
				methods = append(methods, rpc.Method)
				require.Equal(t, rpc.Method, RPCMethodFromContext(req.Context()))
				resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody}
				resp.Header.Set("Content-Type", "application/json")
				var payload interface{}
				switch rpc.Method {
				case tc.method:
					cancel(cause)
					resp.StatusCode = tc.status
					if !tc.rpcError {
						return resp, nil
					}
					payload = newJSONRPCErrorResponse(rpc.ID, ErrCodeInvalidParams, "invalid params", nil)
				case MethodToolsCall:
					require.Nil(t, req.GetBody, "a task submission must never be replayed")
					payload = newJSONRPCResponse(rpc.ID, taskHandle())
				case MethodToolsList:
					payload = newJSONRPCResponse(rpc.ID, map[string]interface{}{
						"resultType": "complete",
						"tools": []interface{}{map[string]interface{}{
							"name": taskToolRequest().Params.Name, "inputSchema": map[string]string{"type": "object"},
						}},
					})
				default:
					t.Fatalf("unexpected request %s", rpc.Method)
				}
				body, err := json.Marshal(payload)
				require.NoError(t, err)
				resp.Body = io.NopCloser(bytes.NewReader(body))
				return resp, nil
			})
			client, err := NewClient("http://unused.test", Implementation{Name: "test", Version: "1"},
				WithTasks(true), WithProtocolVersion(tc.protocol), WithClientGetSSEEnabled(false),
				WithRetry(smallHTTPStatusRetry()), WithHTTPReqHandler(handler))
			require.NoError(t, err)
			client.setState(StateInitialized)
			client.openTaskCalls()
			_, err = client.CallTool(ctx, taskToolRequest())
			require.ErrorIs(t, err, context.Canceled)
			require.ErrorIs(t, err, cause)
			if tc.status != http.StatusOK {
				requireHTTPStatus(t, err, tc.method, tc.status)
			}
			expectedMethods := []string{tc.method}
			if tc.taskID != "" {
				expectedMethods = []string{MethodToolsCall, tc.method}
				if tc.protocol == ProtocolVersion_2026_07_28 {
					expectedMethods = append([]string{MethodToolsList}, expectedMethods...)
				}
			}
			require.Equal(t, expectedMethods, methods)
			if tc.method != MethodToolsList {
				var taskErr *TaskError
				require.ErrorAs(t, err, &taskErr)
				require.Equal(t, tc.taskID, taskErr.TaskID())
				require.False(t, taskErr.ToolCallReplaySafe())
				if tc.rpcError {
					var rpcErr *TaskRPCError
					require.ErrorAs(t, err, &rpcErr)
					require.Equal(t, ErrCodeInvalidParams, rpcErr.Code)
				}
			}
		})
	}
}

func TestTaskResultDecodePreservesCancellation(t *testing.T) {
	for _, method := range []string{MethodToolsCall, "tasks/get", "tasks/update", "tasks/cancel"} {
		t.Run(method, func(t *testing.T) {
			cause := errors.New("caller canceled while the task response arrived")
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			var methods []string
			handler := toolTestHTTPHandler(func(_ context.Context, _ *http.Client, req *http.Request) (*http.Response, error) {
				defer func() { require.NoError(t, req.Body.Close()) }()
				var rpc JSONRPCRequest
				require.NoError(t, json.NewDecoder(req.Body).Decode(&rpc))
				methods = append(methods, rpc.Method)
				var result interface{} = taskHandle()
				if rpc.Method == method {
					cancel(cause)
					result = map[string]interface{}{"resultType": "complete", "pollIntervalMs": "invalid"}
					if method == "tasks/update" || method == "tasks/cancel" {
						result = map[string]interface{}{"resultType": 42}
					}
				} else {
					require.Equal(t, MethodToolsCall, rpc.Method)
				}
				body, err := json.Marshal(newJSONRPCResponse(rpc.ID, result))
				require.NoError(t, err)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body))}, nil
			})
			client, err := NewClient("http://unused.test", Implementation{Name: "test", Version: "1"},
				WithTasks(true), WithRetry(smallHTTPStatusRetry()), WithHTTPReqHandler(handler))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, client.Close()) })
			client.setState(StateInitialized)
			client.openTaskCalls()
			switch method {
			case "tasks/update":
				err = client.UpdateTask(ctx, "task-1", nil)
			case "tasks/cancel":
				err = client.CancelTask(ctx, "task-1")
			default:
				_, err = client.CallTool(ctx, taskToolRequest())
			}
			require.ErrorIs(t, err, context.Canceled)
			require.ErrorIs(t, err, cause)
			var decodeErr *json.UnmarshalTypeError
			require.ErrorAs(t, err, &decodeErr)
			var taskErr *TaskError
			require.ErrorAs(t, err, &taskErr)
			wantID := "task-1"
			if method == MethodToolsCall {
				wantID = ""
			}
			require.Equal(t, wantID, taskErr.TaskID())
			wantMethods := []string{method}
			if method == "tasks/get" {
				wantMethods = []string{MethodToolsCall, method}
			}
			require.Equal(t, wantMethods, methods)
		})
	}
}

func TestCallToolStatelessHTTPAndRPCError(t *testing.T) {
	const errorData = `{"id":9007199254740993,"value":1e400}`
	for _, withTasks := range []bool{false, true} {
		for _, failedMethod := range []string{MethodToolsList, MethodToolsCall, "tasks/get"} {
			if !withTasks && failedMethod == "tasks/get" {
				continue
			}
			t.Run(fmt.Sprintf("tasks=%v/%s", withTasks, failedMethod), func(t *testing.T) {
				var failures atomic.Int32
				var submissions atomic.Int32
				status := http.StatusServiceUnavailable
				if failedMethod == MethodToolsList {
					status = http.StatusForbidden
				}
				c := statelessTestClient(t, func(w http.ResponseWriter, r *http.Request) {
					req := modernRequest(t, r)
					if req.Method == MethodToolsCall {
						submissions.Add(1)
					}
					if req.Method == failedMethod {
						failures.Add(1)
						writeToolTestRPCError(t, w, req, status, json.RawMessage(errorData))
						return
					}
					switch req.Method {
					case "server/discover":
						modernReply(t, w, req, modernDiscovery())
					case MethodToolsList:
						taskLifecycleTools(t, w, req)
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
				requireHTTPStatus(t, err, failedMethod, status)
				switch {
				case failedMethod == MethodToolsList:
					require.ErrorContains(t, err, "list tools error: invalid params (code: -32602)")
					require.Zero(t, submissions.Load())
				case withTasks:
					var taskErr *TaskError
					require.ErrorAs(t, err, &taskErr)
					if failedMethod == "tasks/get" {
						require.Equal(t, "task-1", taskErr.TaskID())
					}
					var rpcErr *TaskRPCError
					require.ErrorAs(t, err, &rpcErr)
					require.Equal(t, ErrCodeInvalidParams, rpcErr.Code)
					require.Equal(t, errorData, string(rpcErr.Data))
				default:
					rpcErr := requireToolCallRPCError(t, err)
					require.Equal(t, errorData, string(rpcErr.Data))
				}
				require.EqualValues(t, 1, failures.Load(), "valid protocol errors must not be retried")
			})
		}
	}
}

func TestCallToolStatelessIsolatesNestedHTTPStatus(t *testing.T) {
	nested := statelessTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		req := modernRequest(t, r)
		switch req.Method {
		case "server/discover":
			modernReply(t, w, req, modernDiscovery())
		case MethodToolsList:
			writeToolTestRPCError(t, w, req, http.StatusForbidden, nil)
		default:
			t.Errorf("unexpected nested request method %q", req.Method)
		}
	})
	outer := statelessTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		req := modernRequest(t, r)
		switch req.Method {
		case "server/discover":
			modernReply(t, w, req, modernDiscovery())
		case MethodToolsList:
			taskLifecycleTools(t, w, req)
		case MethodToolsCall:
			writeToolTestRPCError(t, w, req, http.StatusOK, nil)
		default:
			t.Errorf("unexpected outer request method %q", req.Method)
		}
	}, WithHTTPReqHandler(toolTestHTTPHandler(func(ctx context.Context, c *http.Client, req *http.Request) (*http.Response, error) {
		if req.Header.Get("Mcp-Method") == MethodToolsCall {
			const requests = 2
			failures := make(chan error, requests)
			for i := 0; i < requests; i++ {
				go func() {
					_, err := nested.ListTools(ctx, &ListToolsRequest{})
					failures <- err
				}()
			}
			for i := 0; i < requests; i++ {
				if err := <-failures; err == nil {
					t.Error("expected nested tools/list failure")
				}
			}
		}
		return c.Do(req.WithContext(ctx))
	})))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := nested.Initialize(ctx, nil)
	require.NoError(t, err)
	_, err = outer.Initialize(ctx, nil)
	require.NoError(t, err)
	_, err = outer.CallTool(ctx, taskToolRequest())
	require.NotNil(t, requireToolCallRPCError(t, err))
	var status *HTTPStatusError
	require.NotErrorAs(t, err, &status)
}

func TestCallToolLegacySSEHTTPStatus(t *testing.T) {
	for _, tc := range []struct {
		name       string
		cancelBody bool
		withTasks  bool
	}{
		{name: "HTTP rejection"},
		{name: "canceled body read with retry", cancelBody: true},
		{name: "canceled task body read", cancelBody: true, withTasks: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkCallToolLegacySSEHTTPStatus(t, tc.cancelBody, tc.withTasks)
		})
	}
}

func checkCallToolLegacySSEHTTPStatus(t *testing.T, cancelBody, withTasks bool) {
	t.Helper()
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
			if cancelBody {
				w.WriteHeader(http.StatusServiceUnavailable)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
				return
			}
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		default:
			t.Errorf("unexpected request method %q", req.Method)
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	callCtx, cancelCall := context.WithCancel(ctx)
	defer cancelCall()
	var methods []string
	type requestHookKey struct{}
	options := []ClientOption{
		WithRetry(smallHTTPStatusRetry()), WithTasks(withTasks),
		WithHTTPBeforeRequest(func(ctx context.Context, req *http.Request) error {
			if req.Method == http.MethodPost {
				*req = *req.WithContext(context.WithValue(ctx, requestHookKey{}, "from hook"))
			}
			return nil
		}),
		WithHTTPReqHandler(toolTestHTTPHandler(func(ctx context.Context, c *http.Client, req *http.Request) (*http.Response, error) {
			method := RPCMethodFromContext(ctx)
			require.Equal(t, method, RPCMethodFromContext(req.Context()))
			if req.Method == http.MethodPost {
				require.Equal(t, "from hook", ctx.Value(requestHookKey{}))
				require.Equal(t, "from hook", req.Context().Value(requestHookKey{}))
			}
			methods = append(methods, method)
			if withTasks && method == MethodToolsCall {
				require.Nil(t, req.GetBody)
			}
			resp, err := c.Do(req)
			if cancelBody && err == nil && resp.StatusCode == http.StatusServiceUnavailable {
				cancelCall()
			}
			return resp, err
		})),
	}
	c, err := NewSSEClient(server.URL, Implementation{Name: "test", Version: "1"}, options...)
	require.NoError(t, err)
	defer func() { require.NoError(t, c.Close()) }()
	_, err = c.Initialize(ctx, nil)
	require.NoError(t, err)
	_, err = c.CallTool(callCtx, taskToolRequest())
	require.ErrorIs(t, err, ErrHTTPRequestFailed)
	requireHTTPStatus(t, err, MethodToolsCall, http.StatusServiceUnavailable)
	wantMethods := []string{"", MethodInitialize, "notifications/initialized", MethodToolsCall}
	if !cancelBody {
		wantMethods = append(wantMethods, MethodToolsCall)
	}
	require.Equal(t, wantMethods, methods)
	if withTasks {
		var taskErr *TaskError
		require.ErrorAs(t, err, &taskErr)
	}
	if cancelBody {
		require.ErrorIs(t, err, context.Canceled)
	}
}

func TestCallToolDoesNotRetryRejectedStatus(t *testing.T) {
	// The body mentions a retryable status on purpose: classification must use
	// the response status instead of matching error text.
	const body = "forbidden: upstream status 500 while validating the caller"
	t.Run("stateless", func(t *testing.T) {
		var calls atomic.Int32
		c := statelessTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			req := modernRequest(t, r)
			switch req.Method {
			case "server/discover":
				modernReply(t, w, req, modernDiscovery())
			case MethodToolsList:
				taskLifecycleTools(t, w, req)
			case MethodToolsCall:
				calls.Add(1)
				w.Header().Set("Content-Type", "text/plain")
				w.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprint(w, body)
			default:
				t.Errorf("unexpected request method %q", req.Method)
			}
		}, WithRetry(smallHTTPStatusRetry()))
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, err := c.Initialize(ctx, nil)
		require.NoError(t, err)
		_, err = c.CallTool(ctx, taskToolRequest())
		requireHTTPStatus(t, err, MethodToolsCall, http.StatusForbidden)
		require.EqualValues(t, 1, calls.Load(), "a rejected status must not be retried")
	})
	t.Run("legacy SSE", func(t *testing.T) {
		var calls atomic.Int32
		server := newLegacySSEToolServer(t, func(w http.ResponseWriter, req *JSONRPCRequest) {
			switch req.Method {
			case MethodToolsCall:
				calls.Add(1)
				w.Header().Set("Content-Type", "text/plain")
				w.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprint(w, body)
			default:
				t.Errorf("unexpected request method %q", req.Method)
			}
		})
		c, err := NewSSEClient(server.URL, Implementation{Name: "test", Version: "1"},
			WithRetry(smallHTTPStatusRetry()))
		require.NoError(t, err)
		defer func() { require.NoError(t, c.Close()) }()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, err = c.Initialize(ctx, nil)
		require.NoError(t, err)
		_, err = c.CallTool(ctx, taskToolRequest())
		requireHTTPStatus(t, err, MethodToolsCall, http.StatusForbidden)
		require.EqualValues(t, 1, calls.Load(), "a rejected status must not be retried")
	})
}

func TestCallToolPreservesResponseStatusOnHandlerError(t *testing.T) {
	for _, transport := range []string{"streamable", "legacy SSE"} {
		for _, statusCode := range []int{http.StatusForbidden, http.StatusOK, http.StatusServiceUnavailable} {
			t.Run(fmt.Sprintf("%s/%d", transport, statusCode), func(t *testing.T) {
				var calls atomic.Int32
				toolResponse := func(w http.ResponseWriter, req *JSONRPCRequest) {
					if req.Method != MethodToolsCall {
						t.Errorf("unexpected method %q", req.Method)
						return
					}
					calls.Add(1)
					w.WriteHeader(statusCode)
				}
				cause := errors.New("HTTP handler failed while checking upstream status 500")
				handler := toolTestHTTPHandler(func(_ context.Context, c *http.Client, req *http.Request) (*http.Response, error) {
					resp, err := c.Do(req)
					if err != nil || RPCMethodFromContext(req.Context()) != MethodToolsCall {
						return resp, err
					}
					require.NoError(t, resp.Body.Close())
					return resp, cause
				})
				options := []ClientOption{WithHTTPReqHandler(handler), WithRetry(smallHTTPStatusRetry())}
				var client *Client
				var err error
				if transport == "legacy SSE" {
					server := newLegacySSEToolServer(t, toolResponse)
					client, err = NewSSEClient(server.URL, Implementation{Name: "test", Version: "1"}, options...)
				} else {
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						var req JSONRPCRequest
						if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
							t.Error(err)
							return
						}
						toolResponse(w, &req)
					}))
					t.Cleanup(server.Close)
					client, err = NewClient(server.URL, Implementation{Name: "test", Version: "1"}, options...)
				}
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, client.Close()) })
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				if transport == "legacy SSE" {
					_, err = client.Initialize(ctx, nil)
					require.NoError(t, err)
				} else {
					client.setState(StateInitialized)
				}
				_, err = client.CallTool(ctx, taskToolRequest())
				require.ErrorIs(t, err, ErrHTTPRequestFailed)
				require.ErrorIs(t, err, cause)
				requireHTTPStatus(t, err, MethodToolsCall, statusCode)
				wantCalls := int32(1)
				if statusCode == http.StatusServiceUnavailable {
					wantCalls++
				}
				require.Equal(t, wantCalls, calls.Load())
			})
		}
	}
}

func TestCallToolKeepsStatusWhenBackoffExpires(t *testing.T) {
	retry := RetryConfig{
		MaxRetries: 3, InitialBackoff: time.Second, BackoffFactor: 1, MaxBackoff: time.Second,
	}
	for _, transport := range []string{"stateless", "legacy SSE"} {
		t.Run(transport, func(t *testing.T) {
			var calls atomic.Int32
			toolCall := func(w http.ResponseWriter) {
				calls.Add(1)
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
			}
			var c *Client
			switch transport {
			case "stateless":
				c = statelessTestClient(t, func(w http.ResponseWriter, r *http.Request) {
					req := modernRequest(t, r)
					switch req.Method {
					case "server/discover":
						modernReply(t, w, req, modernDiscovery())
					case MethodToolsList:
						taskLifecycleTools(t, w, req)
					case MethodToolsCall:
						toolCall(w)
					default:
						t.Errorf("unexpected request method %q", req.Method)
					}
				}, WithRetry(retry))
			default:
				server := newLegacySSEToolServer(t, func(w http.ResponseWriter, req *JSONRPCRequest) {
					switch req.Method {
					case MethodToolsCall:
						toolCall(w)
					default:
						t.Errorf("unexpected request method %q", req.Method)
					}
				})
				client, err := NewSSEClient(server.URL, Implementation{Name: "test", Version: "1"}, WithRetry(retry))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, client.Close()) })
				c = client
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_, err := c.Initialize(ctx, nil)
			require.NoError(t, err)
			callCtx, cancelCall := context.WithTimeout(ctx, 300*time.Millisecond)
			defer cancelCall()
			_, err = c.CallTool(callCtx, taskToolRequest())
			requireHTTPStatus(t, err, MethodToolsCall, http.StatusServiceUnavailable)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.EqualValues(t, 1, calls.Load(), "the deadline must stop the retry loop")
		})
	}
}

func TestCallToolProtocolErrorOnAcceptedStatus(t *testing.T) {
	c := statelessTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		req := modernRequest(t, r)
		switch req.Method {
		case "server/discover":
			modernReply(t, w, req, modernDiscovery())
		case MethodToolsList:
			taskLifecycleTools(t, w, req)
		case MethodToolsCall:
			writeToolTestRPCError(t, w, req, http.StatusAccepted, nil)
		default:
			t.Errorf("unexpected request method %q", req.Method)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := c.Initialize(ctx, nil)
	require.NoError(t, err)
	_, err = c.CallTool(ctx, taskToolRequest())
	require.NotNil(t, requireToolCallRPCError(t, err))
	var status *HTTPStatusError
	require.NotErrorAs(t, err, &status, "a 2xx response is not an unexpected HTTP status")
}

// newLegacySSEToolServer serves the legacy SSE transport and delegates every
// request other than the session bootstrap to handle.
func newLegacySSEToolServer(t *testing.T, handle func(http.ResponseWriter, *JSONRPCRequest)) *httptest.Server {
	t.Helper()
	messages := make(chan []byte, 1)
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
		default:
			handle(w, &req)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func writeToolTestRPCError(t *testing.T, w http.ResponseWriter, req *JSONRPCRequest, status int, data interface{}) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(newJSONRPCErrorResponse(req.ID, ErrCodeInvalidParams, "invalid params", data)); err != nil {
		t.Error(err)
	}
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
