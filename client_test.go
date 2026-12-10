// Tencent is pleased to support the open source community by making trpc-mcp-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-mcp-go is licensed under the Apache License Version 2.0.

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTool is a test tool for testing
type TestTool struct {
	*Tool
}

// handleTestTool handles the test tool
func handleTestTool(ctx context.Context, req *CallToolRequest) (*CallToolResult, error) {
	name := "World"
	if nameArg, ok := req.Params.Arguments["name"]; ok {
		if nameStr, ok := nameArg.(string); ok && nameStr != "" {
			name = nameStr
		}
	}

	return NewTextResult("Hello, " + name + "!"), nil
}

// NewTestTool creates a new test tool
func NewTestTool() *Tool {
	return NewTool("test-tool",
		WithDescription("Test Tool"),
		WithString("name",
			Description("Name to greet"),
		),
	)
}

// Create test environment including server and client
func setupTestEnvironment(t *testing.T) (*Client, *httptest.Server, func()) {
	// Create MCP server
	mcpServer := NewServer(
		"Test-Server",          // Server name
		"1.0.0",                // Server version
		WithServerPath("/mcp"), // Set API path
	)

	// Register test tool
	tool := NewTestTool()
	mcpServer.RegisterTool(tool, handleTestTool)

	// Create HTTP test server
	httpServer := httptest.NewServer(mcpServer.HTTPHandler())

	// Create client
	client, err := NewClient(httpServer.URL+"/mcp", Implementation{
		Name:    "Test-Client",
		Version: "1.0.0",
	})
	require.NoError(t, err)

	// Return cleanup function
	cleanup := func() {
		client.Close()
		httpServer.Close()
	}

	return client, httpServer, cleanup
}

func TestNewClient(t *testing.T) {
	// Test client creation
	client, err := NewClient("http://localhost:3000/mcp", Implementation{
		Name:    "Test-Client",
		Version: "1.0.0",
	})

	// Verify successful object creation
	assert.NoError(t, err)
	assert.NotNil(t, client)
	assert.Equal(t, "Test-Client", client.clientInfo.Name)
	assert.Equal(t, "1.0.0", client.clientInfo.Version)
	assert.Equal(t, ProtocolVersion_2025_03_26, client.protocolVersion) // Update to current default version.
	assert.Equal(t, StateDisconnected, client.GetState())
}

func TestClient_WithProtocolVersion(t *testing.T) {
	// Test creating client with custom protocol version
	client, err := NewClient("http://localhost:3000/mcp", Implementation{
		Name:    "Test-Client",
		Version: "1.0.0",
	}, WithProtocolVersion(ProtocolVersion_2024_11_05))

	// Verify protocol version
	assert.NoError(t, err)
	assert.Equal(t, ProtocolVersion_2024_11_05, client.protocolVersion)
}

func TestClient_CallToolParams_SendEmptyToolArguments(t *testing.T) {
	req := &CallToolRequest{}
	req.Params.Name = "get_me"

	defaultParams, err := json.Marshal(callToolParams(req, false))
	require.NoError(t, err)
	assert.JSONEq(t, `{"name":"get_me"}`, string(defaultParams))

	compatParams, err := json.Marshal(callToolParams(req, true))
	require.NoError(t, err)
	assert.JSONEq(t, `{"name":"get_me","arguments":{}}`, string(compatParams))
}

func TestClient_Initialize(t *testing.T) {
	// Create test environment
	client, _, cleanup := setupTestEnvironment(t)
	defer cleanup()

	// Test initialization
	ctx := context.Background()
	resp, err := client.Initialize(ctx, &InitializeRequest{})

	// Verify results
	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.Equal(t, "Test-Server", resp.ServerInfo.Name)
	assert.Equal(t, "1.0.0", resp.ServerInfo.Version)
	assert.Equal(t, ProtocolVersion_2025_03_26, resp.ProtocolVersion)
	assert.NotNil(t, resp.Capabilities)

	// Verify client state
	assert.Equal(t, StateInitialized, client.GetState())
	assert.NotEmpty(t, client.GetSessionID())
}

func TestClient_ListTools(t *testing.T) {
	// Create test environment
	client, _, cleanup := setupTestEnvironment(t)
	defer cleanup()

	// Initialize client
	ctx := context.Background()
	_, err := client.Initialize(ctx, &InitializeRequest{})
	require.NoError(t, err)

	// Test listing tools
	toolsResult, err := client.ListTools(ctx, &ListToolsRequest{})

	// Verify results
	assert.NoError(t, err)
	assert.Len(t, toolsResult.Tools, 1)
	assert.Equal(t, "test-tool", toolsResult.Tools[0].Name)
	assert.Equal(t, "Test Tool", toolsResult.Tools[0].Description)
}

func TestClient_CallTool(t *testing.T) {
	// Create test environment
	client, _, cleanup := setupTestEnvironment(t)
	defer cleanup()

	// Initialize client
	ctx := context.Background()
	_, err := client.Initialize(ctx, &InitializeRequest{})
	require.NoError(t, err)

	// Test calling tool
	toolResult, err := client.CallTool(ctx, &CallToolRequest{
		Params: CallToolParams{
			Name: "test-tool",
			Arguments: map[string]interface{}{
				"name": "Test User",
			},
		},
	})

	// Verify results
	assert.NoError(t, err)
	assert.Len(t, toolResult.Content, 1)

	// Use type assertion to convert ToolContent interface to TextContent type
	textContent, ok := toolResult.Content[0].(TextContent)
	assert.True(t, ok, "Content should be of TextContent type")
	assert.Equal(t, "text", textContent.Type)
	assert.Equal(t, "Hello, Test User!", textContent.Text)
}

func TestClient_GetSessionID(t *testing.T) {
	// Create test environment
	client, _, cleanup := setupTestEnvironment(t)
	defer cleanup()

	// Session ID should be empty in initial state
	assert.Empty(t, client.GetSessionID())

	// Initialize client
	ctx := context.Background()
	_, err := client.Initialize(ctx, &InitializeRequest{})
	require.NoError(t, err)

	// Session ID should not be empty after initialization
	assert.NotEmpty(t, client.GetSessionID())
}

// Test WithHTTPHeaders option
func TestClient_WithHTTPHeaders(t *testing.T) {
	// Create custom headers
	headers := make(http.Header)
	headers.Set("Authorization", "Bearer test-token")
	headers.Set("User-Agent", "TestClient/1.0")
	headers.Set("X-Custom-Header", "custom-value")

	// Create client with custom headers
	client, err := NewClient("http://localhost:3000/mcp", Implementation{
		Name:    "Test-Client",
		Version: "1.0.0",
	}, WithHTTPHeaders(headers))

	// Verify successful object creation
	assert.NoError(t, err)
	assert.NotNil(t, client)
	assert.NotNil(t, client.transport)

	// Verify headers are set in transport
	if streamableTransport, ok := client.transport.(*streamableHTTPClientTransport); ok {
		assert.NotNil(t, streamableTransport.httpHeaders)
		assert.Equal(t, "Bearer test-token", streamableTransport.httpHeaders.Get("Authorization"))
		assert.Equal(t, "TestClient/1.0", streamableTransport.httpHeaders.Get("User-Agent"))
		assert.Equal(t, "custom-value", streamableTransport.httpHeaders.Get("X-Custom-Header"))
	}
}

// TestHTTPBeforeRequest tests the HTTPBeforeRequest functionality
func TestHTTPBeforeRequest(t *testing.T) {
	// Create a test server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Check if custom header was added
		if r.Header.Get("X-Custom-Header") != "test-value" {
			t.Errorf("Expected X-Custom-Header to be 'test-value', got '%s'", r.Header.Get("X-Custom-Header"))
		}
		if r.Header.Get("X-Request-ID") != "12345" {
			t.Errorf("Expected X-Request-ID to be '12345', got '%s'", r.Header.Get("X-Request-ID"))
		}

		// Return a valid MCP initialize response
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{
			"jsonrpc": "2.0",
			"id": 1,
			"result": {
				"protocolVersion": "2024-11-05",
				"capabilities": {},
				"serverInfo": {
					"name": "test-server",
					"version": "1.0.0"
				}
			}
		}`))
	}))
	defer server.Close()

	// User-defined composition function
	compose := func(fns ...HTTPBeforeRequestFunc) HTTPBeforeRequestFunc {
		return func(ctx context.Context, req *http.Request) error {
			for _, fn := range fns {
				if err := fn(ctx, req); err != nil {
					return err
				}
			}
			return nil
		}
	}

	// Create client with composed HTTPBeforeRequest functions
	client, err := NewClient(
		server.URL,
		Implementation{
			Name:    "test-client",
			Version: "1.0.0",
		},
		WithHTTPBeforeRequest(
			compose(
				func(ctx context.Context, req *http.Request) error {
					req.Header.Set("X-Custom-Header", "test-value")
					return nil
				},
				func(ctx context.Context, req *http.Request) error {
					req.Header.Set("X-Request-ID", "12345")
					return nil
				},
			),
		),
	)
	if err != nil {
		t.Fatalf("Failed to create client: %v", err)
	}

	// Initialize the client
	ctx := context.Background()
	_, err = client.Initialize(ctx, &InitializeRequest{
		Params: InitializeParams{
			ProtocolVersion: ProtocolVersion_2024_11_05,
			Capabilities:    ClientCapabilities{},
			ClientInfo: Implementation{
				Name:    "test-client",
				Version: "1.0.0",
			},
		},
	})
	if err != nil {
		t.Fatalf("Failed to initialize client: %v", err)
	}
}

// TestHTTPBeforeRequestError tests that errors from HTTPBeforeRequest functions are properly handled
func TestHTTPBeforeRequestError(t *testing.T) {
	// Create a test server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("Server should not be called when HTTPBeforeRequest returns an error")
	}))
	defer server.Close()

	// Create client with HTTPBeforeRequest that returns an error
	client, err := NewClient(
		server.URL,
		Implementation{
			Name:    "test-client",
			Version: "1.0.0",
		},
		WithHTTPBeforeRequest(func(ctx context.Context, req *http.Request) error {
			return http.ErrAbortHandler
		}),
	)
	if err != nil {
		t.Fatalf("Failed to create client: %v", err)
	}

	// Initialize the client - should fail
	ctx := context.Background()
	_, err = client.Initialize(ctx, &InitializeRequest{
		Params: InitializeParams{
			ProtocolVersion: ProtocolVersion_2024_11_05,
			Capabilities:    ClientCapabilities{},
			ClientInfo: Implementation{
				Name:    "test-client",
				Version: "1.0.0",
			},
		},
	})
	if err == nil {
		t.Fatal("Expected error from HTTPBeforeRequest, got nil")
	}
}

func TestTerminateSessionUsesHTTPRequestOptions(t *testing.T) {
	const token = "Bearer session-test"
	type authKey struct{}
	server := NewServer("test", "1.0", WithServerPath("/mcp"), WithPostSSEEnabled(false))
	serverHandler := server.Handler()
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != token || r.Header.Get("X-Custom-Handler") != "used" {
			http.Error(w, "missing request options", http.StatusUnauthorized)
			return
		}
		serverHandler.ServeHTTP(w, r)
	}))
	defer endpoint.Close()
	client, err := NewClient(endpoint.URL+"/mcp", Implementation{Name: "test", Version: "1.0"},
		WithProtocolVersion(ProtocolVersion_2025_03_26),
		WithClientGetSSEEnabled(false),
		WithHTTPReqHandler(sessionTestRequestHandler{}),
		WithHTTPBeforeRequest(func(ctx context.Context, req *http.Request) error {
			if value, ok := ctx.Value(authKey{}).(string); ok {
				req.Header.Set("Authorization", value)
			}
			return nil
		}),
	)
	require.NoError(t, err)
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), authKey{}, token), time.Second)
	defer cancel()
	_, err = client.Initialize(ctx, nil)
	require.NoError(t, err)
	require.NotEmpty(t, client.GetSessionID())
	require.NoError(t, client.TerminateSession(ctx))
	require.Empty(t, client.GetSessionID())
}

type sessionTestRequestHandler struct{}

func (sessionTestRequestHandler) Handle(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error) {
	req.Header.Set("X-Custom-Handler", "used")
	return client.Do(req.WithContext(ctx))
}

func TestInitializeCleansUpOnNotificationFailure(t *testing.T) {
	cleanupFailure := errors.New("test DELETE hook failure")
	for _, mode := range []string{"HTTP rejection", "canceled context", "cleanup error"} {
		t.Run(mode, func(t *testing.T) {
			type authKey struct{}
			const token = "test-token"
			ctx, cancel := context.WithCancel(context.WithValue(context.Background(), authKey{}, token))
			defer cancel()
			var posts, deletes atomic.Int32
			endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					deletes.Add(1)
					assert.Equal(t, "issued-session", r.Header.Get("Mcp-Session-Id"))
					assert.Equal(t, token, r.Header.Get("Authorization"))
					w.WriteHeader(http.StatusOK)
					return
				}
				var request JSONRPCRequest
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					http.Error(w, "invalid JSON", http.StatusBadRequest)
					return
				}
				if request.Method != MethodInitialize {
					http.Error(w, "notification rejected", http.StatusForbidden)
					return
				}
				w.Header().Set("Mcp-Session-Id", "issued-session")
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(JSONRPCResponse{
					JSONRPC: JSONRPCVersion, ID: request.ID,
					Result: InitializeResult{
						ProtocolVersion: ProtocolVersion_2025_03_26,
						ServerInfo:      Implementation{Name: "test", Version: "1.0"},
					},
				})
			}))
			defer endpoint.Close()
			client, err := NewClient(endpoint.URL, Implementation{Name: "test", Version: "1.0"},
				WithClientGetSSEEnabled(false),
				WithHTTPBeforeRequest(func(reqCtx context.Context, req *http.Request) error {
					if req.Method == http.MethodDelete {
						_, bounded := reqCtx.Deadline()
						assert.True(t, bounded)
						assert.NoError(t, reqCtx.Err())
						if mode == "cleanup error" {
							return cleanupFailure
						}
					}
					if req.Method == http.MethodPost && posts.Add(1) == 2 && mode == "canceled context" {
						cancel()
						return context.Canceled
					}
					if value, ok := reqCtx.Value(authKey{}).(string); ok {
						req.Header.Set("Authorization", value)
					}
					return nil
				}),
			)
			require.NoError(t, err)
			defer client.Close()
			result, err := client.Initialize(ctx, nil)
			require.Nil(t, result)
			require.ErrorContains(t, err, "failed to send initialized notification")
			switch mode {
			case "HTTP rejection":
				require.ErrorContains(t, err, "notification returned status 403")
			case "canceled context":
				require.ErrorIs(t, err, context.Canceled)
			case "cleanup error":
				require.ErrorContains(t, err, "notification returned status 403")
				require.ErrorIs(t, err, cleanupFailure)
			}
			if mode == "cleanup error" {
				require.Zero(t, deletes.Load())
			} else {
				require.Eventually(t, func() bool { return deletes.Load() == 1 }, time.Second, time.Millisecond)
			}
			require.Empty(t, client.GetSessionID())
			require.Equal(t, StateDisconnected, client.GetState())
		})
	}
}

func TestClientListToolsRawPreservesWireJSON(t *testing.T) {
	const tool = `{"name":"sample","inputSchema":{"type":"object","properties":{"value":{"exclusiveMinimum":9007199254740993,"maximum":1e309},"values":{"type":"array","items":false}}},"outputSchema":{"type":"object","properties":{"value":{"exclusiveMaximum":7}}}}`
	cases := []struct {
		name    string
		postSSE bool
		legacy  bool
	}{
		{name: "streamable JSON"},
		{name: "streamable POST SSE", postSSE: true},
		{name: "legacy HTTP and SSE", legacy: true},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			events := make(chan string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if test.legacy && r.Method == http.MethodGet {
					w.Header().Set("Content-Type", "text/event-stream")
					flusher := w.(http.Flusher)
					_, _ = fmt.Fprint(w, "event: endpoint\ndata: /message\n\n")
					flusher.Flush()
					for {
						select {
						case event := <-events:
							_, _ = fmt.Fprint(w, event)
							flusher.Flush()
						case <-r.Context().Done():
							return
						}
					}
				}
				var call struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
					Params struct {
						Cursor string `json:"cursor"`
					} `json:"params"`
				}
				if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				if len(call.ID) == 0 {
					w.WriteHeader(http.StatusAccepted)
					return
				}
				var result string
				switch call.Method {
				case MethodInitialize:
					result = `{"protocolVersion":"2025-03-26","capabilities":{"tools":{}},"serverInfo":{"name":"test","version":"1"}}`
				case MethodToolsList:
					if call.Params.Cursor == "next" {
						result = `{"tools":[]}`
					} else {
						// A result may include extension fields with the same names as the envelope.
						result = `{"tools":[` + tool + `],"nextCursor":"next","jsonrpc":"2.0","error":{"code":7,"message":"catalog metadata"}}`
					}
				default:
					http.Error(w, "unexpected method", http.StatusBadRequest)
					return
				}
				response := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":%s}`, call.ID, result)
				if call.Params.Cursor == "rpc-error" {
					response = fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"error":{"code":-32602,"message":"invalid cursor","data":{"limit":1e309}}}`, call.ID)
				}
				frame := "event: message\r\ndata: " +
					strings.ReplaceAll(strings.Replace(response, ",", ",\n", 1), "\n", "\r\ndata: ") + "\r\n\r\n"
				switch {
				case test.legacy:
					w.WriteHeader(http.StatusAccepted)
					select {
					case events <- frame:
					case <-r.Context().Done():
					}
				case test.postSSE:
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprint(w, frame)
				default:
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprint(w, response)
				}
			}))
			defer server.Close()
			newClient := NewClient
			if test.legacy {
				newClient = NewSSEClient
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			client, err := newClient(server.URL+"/mcp", Implementation{Name: "test", Version: "1"},
				WithClientGetSSEEnabled(false))
			require.NoError(t, err)
			defer func() { _ = client.Close() }()
			_, err = client.Initialize(ctx, &InitializeRequest{})
			require.NoError(t, err)

			request := &ListToolsRequest{}
			raw, err := client.ListToolsRaw(ctx, request)
			require.NoError(t, err)
			var page struct {
				Tools      []json.RawMessage `json:"tools"`
				NextCursor Cursor            `json:"nextCursor"`
			}
			require.NoError(t, json.Unmarshal(raw, &page))
			require.Len(t, page.Tools, 1)
			require.Equal(t, tool, string(page.Tools[0]))
			require.Equal(t, Cursor("next"), page.NextCursor)
			request.Params.Cursor = page.NextCursor
			raw, err = client.ListToolsRaw(ctx, request)
			require.NoError(t, err)
			require.JSONEq(t, `{"tools":[]}`, string(raw))
			request.Params.Cursor = "rpc-error"
			_, err = client.ListToolsRaw(ctx, request)
			require.ErrorContains(t, err, "invalid cursor (code: -32602)")
		})
	}
}
