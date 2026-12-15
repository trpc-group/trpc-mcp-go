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
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	icontext "trpc.group/trpc-go/trpc-mcp-go/internal/context"
	"trpc.group/trpc-go/trpc-mcp-go/internal/retry"
)

// sseClientTransport implements SSE-based MCP transport following the 2024-11-05 spec.
// This transport allows compatibility with MCP servers that implement the older SSE protocol.
type sseClientTransport struct {
	baseURL        *url.URL                     // Server URL for SSE connection.
	endpoint       *url.URL                     // Message endpoint URL (provided by the server).
	httpClient     *http.Client                 // HTTP client.
	httpReqHandler HTTPReqHandler               // HTTP request handler.
	httpHeaders    http.Header                  // Custom HTTP headers to be added to all requests.
	responses      map[string]chan *rpcResponse // Map of response channels for pending requests.
	responsesMu    sync.RWMutex                 // Mutex for responses map.

	sseConn struct {
		cancel    context.CancelFunc // Function to cancel the SSE connection.
		bodyClose func() error       // Function to close the response body.
		mutex     sync.Mutex         // Mutex for synchronizing connection operations.
	}

	onNotification func(notification *JSONRPCNotification) // Notification handler.
	notificationMu sync.RWMutex                            // Mutex for notification handler.

	started      atomic.Bool   // Flag indicating if transport is started.
	closed       atomic.Bool   // Flag indicating if transport is closed.
	retryConfig  *retry.Config // Retry configuration for requests.
	endpointChan chan struct{} // Channel to signal when endpoint is received.
	endpointOnce sync.Once
	logger       Logger // Logger for this client transport.

	// Fields for HTTP request handler configuration
	serviceName           string                 // Service name for custom HTTP request handlers.
	httpReqHandlerOptions []HTTPReqHandlerOption // HTTP request handler options for extensibility.

	// Client reference for accessing rootsProvider.
	client *Client // Reference to the parent client
}

// NewSSEClient creates a new client using the SSE transport from the 2024-11-05 spec.
func NewSSEClient(serverURL string, clientInfo Implementation, options ...ClientOption) (*Client, error) {
	parsedURL, err := url.Parse(serverURL)
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %w", err)
	}

	// extract transport configuration.
	config := extractTransportConfig(options)
	config.serverURL = parsedURL

	// Apply custom path to server URL if specified.
	if config.path != "" {
		parsedURL.Path = config.path
	}

	// Create client options with standard options.
	clientOptions := []ClientOption{
		WithCustomTransport(func(c *Client) {
			// create SSE transport.
			sseTransport := &sseClientTransport{
				baseURL:               parsedURL,
				httpClient:            config.httpClient,
				httpHeaders:           config.httpHeaders,
				responses:             make(map[string]chan *rpcResponse),
				endpointChan:          make(chan struct{}),
				logger:                config.logger,
				serviceName:           config.serviceName,
				httpReqHandlerOptions: config.httpReqHandlerOptions,
			}

			// Set HTTP request handler from config if provided, otherwise create default.
			if config.httpReqHandler != nil {
				sseTransport.httpReqHandler = config.httpReqHandler
			} else if sseTransport.httpReqHandler == nil {
				sseTransport.httpReqHandler = NewHTTPReqHandler(
					sseTransport.serviceName, sseTransport.httpReqHandlerOptions...)
			}

			c.transport = sseTransport

			// Set client reference in transport for roots handling.
			sseTransport.client = c
		}),
		WithProtocolVersion(ProtocolVersion_2024_11_05), // Use the 2024-11-05 protocol version.
	}

	// Append user-provided options
	clientOptions = append(clientOptions, options...)

	// Create and return the client
	c, err := NewClient(serverURL, clientInfo, clientOptions...)
	if err != nil {
		return nil, err
	}

	// Transport will auto-start on first request (e.g., Initialize) with the correct context.

	return c, nil
}

// WithCustomTransport allows setting a custom transport implementation.
func WithCustomTransport(transportSetter func(*Client)) ClientOption {
	return func(c *Client) {
		transportSetter(c)
	}
}

// Start establishes the SSE connection to the server and waits for the endpoint URL.
func (t *sseClientTransport) start(ctx context.Context) (err error) {
	if t.closed.Load() {
		return errors.New("transport is closed")
	}

	if t.started.Load() {
		return nil // Already started.
	}

	// The GET stream outlives initialization. Until its endpoint arrives,
	// cancellation of the startup budget must also interrupt the GET request.
	startupCtx, stopStartup := context.WithTimeout(ctx, 60*time.Second)
	defer stopStartup()
	sseCtx, cancel := context.WithCancel(icontext.WithoutCancel(ctx))
	t.sseConn.mutex.Lock()
	if t.closed.Load() {
		t.sseConn.mutex.Unlock()
		cancel()
		return errors.New("transport is closed")
	}
	t.sseConn.cancel = cancel
	t.sseConn.mutex.Unlock()
	startupFinished := make(chan struct{})
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		select {
		case <-startupCtx.Done():
			cancel()
		case <-startupFinished:
		}
	}()
	streamOpened := false
	defer func() {
		close(startupFinished)
		<-watcherDone
		if cause := startupCtx.Err(); cause != nil {
			err = fmt.Errorf("start SSE connection: %w", cause)
		}
		if err != nil {
			cancel()
			if streamOpened {
				_ = t.close()
			}
			return
		}
		t.started.Store(true)
	}()

	// Create request to establish SSE connection
	req, err := http.NewRequestWithContext(sseCtx, http.MethodGet, t.baseURL.String(), nil)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrHTTPRequestCreation, err)
	}

	// Set headers for SSE connection
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("Connection", "keep-alive")
	req.Header.Set("X-MCP-Version", ProtocolVersion_2024_11_05) // Explicitly specify protocol version.

	// Add custom headers.
	for key, values := range t.httpHeaders {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}

	// Apply HTTP before-request functions.
	if t.client != nil {
		if err := t.client.applyHTTPBeforeRequest(sseCtx, req); err != nil {
			return fmt.Errorf("HTTP before-request failed: %w", err)
		}
	}

	// Send the request.
	resp, err := t.httpReqHandler.Handle(sseCtx, t.httpClient, req)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrHTTPRequestFailed, err)
	}

	// Check status code.
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return &HTTPStatusError{
			StatusCode: resp.StatusCode,
			cause:      fmt.Errorf("unexpected status code: %d, body: %s", resp.StatusCode, string(body)),
		}
	}

	// Check content type.
	contentType := resp.Header.Get("Content-Type")
	if !strings.Contains(contentType, "text/event-stream") {
		resp.Body.Close()
		return fmt.Errorf("%w: expected text/event-stream, got %s", ErrInvalidContentType, contentType)
	}

	t.sseConn.mutex.Lock()
	if t.closed.Load() || startupCtx.Err() != nil {
		t.sseConn.mutex.Unlock()
		resp.Body.Close()
		if err := startupCtx.Err(); err != nil {
			return err
		}
		return errors.New("transport is closed")
	}
	t.sseConn.bodyClose = resp.Body.Close
	t.sseConn.mutex.Unlock()

	// Start reading SSE events.
	streamOpened = true
	go t.readSSE(resp.Body)

	// Wait until the SSE server supplies the POST endpoint.
	select {
	case <-t.endpointChan:
		return sseCtx.Err()
	case <-sseCtx.Done():
		return fmt.Errorf("wait for SSE endpoint: %w", sseCtx.Err())
	}
}

// readSSE continuously reads the SSE stream and dispatches complete events.
func (t *sseClientTransport) readSSE(body io.ReadCloser) {
	defer t.close()
	reader := newSSEEventReader(body)
	for !t.closed.Load() {
		event, err := reader.next()
		if err != nil {
			if !t.closed.Load() && err != io.EOF && t.logger != nil {
				t.logger.Errorf("Error reading SSE stream: %v", err)
			}
			return
		}
		if event.data != "" {
			t.handleEvent(event.name, event.data)
		}
	}
}

// handleEvent processes SSE events based on their type.
func (t *sseClientTransport) handleEvent(eventType, eventData string) {
	switch eventType {
	case "endpoint":
		t.handleEndpointEvent(eventData)
	case "", "message":
		t.handleMessageEvent(eventData)
	default:
		if t.logger != nil {
			t.logger.Debugf("Received unknown event type: %s, data: %s", eventType, eventData)
		}
	}
}

// handleEndpointEvent processes the endpoint event from the server.
func (t *sseClientTransport) handleEndpointEvent(endpointURL string) {
	parsedURL, err := url.Parse(endpointURL)
	if err != nil {
		if t.logger != nil {
			t.logger.Errorf("Invalid endpoint URL: %v", err)
		}
		return
	}

	// If the URL is relative, resolve it against the base URL.
	if !parsedURL.IsAbs() {
		parsedURL = t.baseURL.ResolveReference(parsedURL)
	}

	t.endpointOnce.Do(func() {
		t.endpoint = parsedURL
		close(t.endpointChan)
	})
}

// handleMessageEvent processes message events from the server.
func (t *sseClientTransport) handleMessageEvent(data string) {
	var message struct {
		rpcResponse
		Method json.RawMessage `json:"method"`
	}
	if err := json.Unmarshal([]byte(data), &message); err != nil {
		if t.logger != nil {
			t.logger.Errorf("Error parsing message event: %v", err)
		}
		return
	}
	switch {
	case len(message.ID) > 0 && len(message.Method) > 0:
		t.handleIncomingRequest(data)
	case len(message.ID) > 0:
		t.handleResponse(&message.rpcResponse)
	case len(message.Method) > 0:
		t.handleNotification(data)
	default:
		if t.logger != nil {
			t.logger.Errorf("Received invalid message: %s", data)
		}
	}
}

// handleResponse delivers the JSON-RPC envelope to the pending request.
func (t *sseClientTransport) handleResponse(response *rpcResponse) {
	idStr := responseID(response.ID)

	// Keep the channel open until delivery completes.
	delivered := false
	t.responsesMu.RLock()
	responseChan, ok := t.responses[idStr]
	if ok {
		select {
		case responseChan <- response:
			delivered = true
		default:
		}
	}
	t.responsesMu.RUnlock()
	if t.logger == nil {
		return
	}
	if !ok {
		t.logger.Debugf("Received response for unknown request ID: %s", idStr)
	} else if !delivered {
		t.logger.Errorf("Response channel for ID %s is full", idStr)
	}
}

// handleNotification processes notification messages.
func (t *sseClientTransport) handleNotification(data string) {
	var notification JSONRPCNotification
	if err := json.Unmarshal([]byte(data), &notification); err != nil {
		if t.logger != nil {
			t.logger.Errorf("Error parsing notification: %v", err)
		}
		return
	}

	t.notificationMu.RLock()
	handler := t.onNotification
	t.notificationMu.RUnlock()

	if handler != nil {
		handler(&notification)
	}
}

// handleIncomingRequest processes request messages from the server.
func (t *sseClientTransport) handleIncomingRequest(data string) {
	var request JSONRPCRequest
	if err := json.Unmarshal([]byte(data), &request); err != nil {
		if t.logger != nil {
			t.logger.Errorf("Error parsing incoming request: %v", err)
		}
		return
	}

	// Handle different types of requests.
	switch request.Method {
	case MethodPing:
		t.handlePingRequest(&request)
	case MethodRootsList:
		t.handleRootsListRequest(&request)
	default:
		// Send method not found error.
		t.sendErrorResponse(&request, ErrCodeMethodNotFound, fmt.Sprintf("Method not found: %s", request.Method))
	}
}

// handlePingRequest handles ping requests from the server (MCP utilities/ping).
// The receiver MUST respond promptly with an empty result object.
func (t *sseClientTransport) handlePingRequest(request *JSONRPCRequest) {
	response := &JSONRPCResponse{
		JSONRPC: JSONRPCVersion,
		ID:      request.ID,
		Result:  struct{}{},
	}
	t.sendResponseMessage(response)
}

// handleRootsListRequest handles roots/list requests from the server.
func (t *sseClientTransport) handleRootsListRequest(request *JSONRPCRequest) {
	// Get roots from the client if it has a reference.
	var roots []Root
	if t.client != nil {
		t.client.rootsMu.RLock()
		provider := t.client.rootsProvider
		t.client.rootsMu.RUnlock()

		if provider != nil {
			roots = provider.GetRoots()
		}
	}

	if roots == nil {
		roots = []Root{}
	}

	result := &ListRootsResult{
		Roots: roots,
	}

	response := &JSONRPCResponse{
		JSONRPC: JSONRPCVersion,
		ID:      request.ID,
		Result:  result,
	}

	// Send response.
	t.sendResponseMessage(response)
}

// sendErrorResponse sends an error response to the server.
func (t *sseClientTransport) sendErrorResponse(request *JSONRPCRequest, code int, message string) {
	errorResp := newJSONRPCErrorResponse(request.ID, code, message, nil)
	t.sendResponseMessage(errorResp)
}

// sendResponseMessage sends a response back to the server.
func (t *sseClientTransport) sendResponseMessage(response interface{}) {
	if t.endpoint == nil {
		if t.logger != nil {
			t.logger.Errorf("Cannot send response: endpoint not available")
		}
		return
	}

	respBytes, err := json.Marshal(response)
	if err != nil {
		if t.logger != nil {
			t.logger.Errorf("Error marshaling response: %v", err)
		}
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, t.endpoint.String(), bytes.NewReader(respBytes))
	if err != nil {
		if t.logger != nil {
			t.logger.Errorf("Error creating HTTP request for response: %v", err)
		}
		return
	}

	httpReq.Header.Set("Content-Type", "application/json")

	// Add custom headers.
	for key, values := range t.httpHeaders {
		for _, value := range values {
			httpReq.Header.Add(key, value)
		}
	}

	var resp *http.Response
	resp, err = t.httpReqHandler.Handle(ctx, t.httpClient, httpReq) // Always use httpReqHandler consistently.

	if err != nil {
		t.logger.Errorf("Error sending response to server: %v", err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusAccepted { // According to MCP protocol, response should be 202 Accepted.
		// Read response body for error details.
		bodyBytes, bodyErr := io.ReadAll(resp.Body)
		if bodyErr != nil {
			t.logger.Errorf("Unexpected response status when sending response: %d, failed to read body: %v", resp.StatusCode, bodyErr)
		} else {
			t.logger.Errorf("Unexpected response status when sending response: %d, body: %s", resp.StatusCode, string(bodyBytes))
		}
	}
}

// setRetryConfig sets the retry configuration for this transport
func (t *sseClientTransport) setRetryConfig(config *retry.Config) {
	t.retryConfig = config
}

// sendRequest sends a request and waits for a response with retry support.
func (t *sseClientTransport) sendRequest(ctx context.Context, req *JSONRPCRequest) (*rpcResponse, error) {
	// If no retry config, use original implementation
	if t.retryConfig == nil || ctx.Value(taskRequestKey{}) == true {
		return t.sendRequestInternal(ctx, req)
	}

	// Define the operation to be retried
	var result *rpcResponse
	operation := func() error {
		var err error
		result, err = t.sendRequestInternal(ctx, req)
		return err
	}

	// Execute with retry
	operationName := fmt.Sprintf("sendRequest(%s)", req.Request.Method)
	err := retry.Execute(ctx, operation, t.retryConfig, operationName)
	if err != nil {
		return nil, err
	}

	return result, nil
}

// sendRequestInternal is the original implementation without retry logic
func (t *sseClientTransport) sendRequestInternal(ctx context.Context, req *JSONRPCRequest) (*rpcResponse, error) {
	// Auto-start the transport if not already started.
	if !t.started.Load() {
		if err := t.start(ctx); err != nil {
			return nil, fmt.Errorf("failed to start transport: %w", err)
		}
	}

	if t.closed.Load() {
		return nil, errors.New("transport is closed")
	}

	if t.endpoint == nil {
		return nil, errors.New("endpoint URL not received")
	}

	// Marshal the request.
	reqBytes, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrRequestSerialization, err)
	}

	// Create a response channel.
	idStr := fmt.Sprintf("%v", req.ID)
	responseChan := make(chan *rpcResponse, 1)

	// Register the response channel.
	t.responsesMu.Lock()
	if t.closed.Load() {
		t.responsesMu.Unlock()
		return nil, errors.New("transport is closed")
	}
	t.responses[idStr] = responseChan
	t.responsesMu.Unlock()

	// Ensure we clean up the response channel when done.
	defer func() {
		t.responsesMu.Lock()
		delete(t.responses, idStr)
		t.responsesMu.Unlock()
	}()

	// Send the HTTP request.
	requestCtx := context.WithValue(ctx, rpcMethodContextKey{}, req.Method)
	httpReq, err := http.NewRequestWithContext(requestCtx, http.MethodPost, t.endpoint.String(), bytes.NewReader(reqBytes))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrHTTPRequestCreation, err)
	}

	// Set content type.
	httpReq.Header.Set("Content-Type", "application/json")

	// Add custom headers.
	for key, values := range t.httpHeaders {
		for _, value := range values {
			httpReq.Header.Add(key, value)
		}
	}

	// Apply HTTP before-request functions.
	if t.client != nil {
		if err := t.client.applyHTTPBeforeRPCRequest(httpReq, req.Method); err != nil {
			return nil, fmt.Errorf("HTTP before-request failed: %w", err)
		}
	}

	// Send the request.
	if ctx.Value(taskRequestKey{}) == true {
		// Disable net/http body replay as well as the SDK retry loop.
		httpReq.GetBody = nil
	}
	resp, err := t.httpReqHandler.Handle(httpReq.Context(), t.httpClient, httpReq)
	if err != nil {
		return nil, httpRequestError(resp, req.Method, err)
	}
	defer resp.Body.Close()

	// Check response status.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		bodyBytes, readErr := io.ReadAll(resp.Body)
		cause := fmt.Errorf("%w: status code %d, body: %s", ErrHTTPRequestFailed, resp.StatusCode, bodyBytes)
		if readErr != nil {
			cause = fmt.Errorf("%w: failed to read response body: %w", cause, readErr)
		}
		return nil, &HTTPStatusError{
			StatusCode: resp.StatusCode,
			Method:     req.Method,
			cause:      cause,
		}
	}

	// In the SSE transport, the response should come via the SSE stream.
	// So here we just wait for the response on the channel.
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case response, ok := <-responseChan:
		if !ok {
			return nil, errors.New("response channel closed")
		}
		if err := response.checkResult(); err != nil {
			return nil, err
		}
		return response, nil
	}
}

// sendNotification sends a notification without expecting a response.
func (t *sseClientTransport) sendNotification(ctx context.Context, notification *JSONRPCNotification) error {
	// Auto-start the transport if not already started.
	if !t.started.Load() {
		return errors.New("transport not started")
	}

	if t.closed.Load() {
		return errors.New("transport is closed")
	}

	if t.endpoint == nil {
		return errors.New("endpoint URL not received")
	}

	// Marshal the notification.
	notificationBytes, err := json.Marshal(notification)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrNotificationSerialization, err)
	}

	// Create HTTP request.
	requestCtx := context.WithValue(ctx, rpcMethodContextKey{}, notification.Method)
	httpReq, err := http.NewRequestWithContext(requestCtx, http.MethodPost, t.endpoint.String(), bytes.NewReader(notificationBytes))
	if err != nil {
		return fmt.Errorf("%w: %v", ErrHTTPRequestCreation, err)
	}

	// Set content type.
	httpReq.Header.Set("Content-Type", "application/json")

	// Add custom headers.
	for key, values := range t.httpHeaders {
		for _, value := range values {
			httpReq.Header.Add(key, value)
		}
	}

	// Apply HTTP before-request functions.
	if t.client != nil {
		if err := t.client.applyHTTPBeforeRPCRequest(httpReq, notification.Method); err != nil {
			return fmt.Errorf("HTTP before-request failed: %w", err)
		}
	}

	// Send the request.
	resp, err := t.httpReqHandler.Handle(httpReq.Context(), t.httpClient, httpReq)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrHTTPRequestFailed, err)
	}
	defer resp.Body.Close()

	// Check response status (for notifications, servers typically return 202 Accepted)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("%w: status code %d, body: %s", ErrHTTPRequestFailed, resp.StatusCode, string(bodyBytes))
	}

	return nil
}

// sendResponse sends a response (client doesn't send responses in standard case).
func (t *sseClientTransport) sendResponse(ctx context.Context, resp *JSONRPCResponse) error {
	// In typical client usage, this shouldn't be called
	return errors.New("SSE client transport doesn't support sending responses")
}

// close closes the transport.
func (t *sseClientTransport) close() error {
	if !t.closed.CompareAndSwap(false, true) {
		return nil // Already closed.
	}

	// Cancel the stream before closing the body to unblock the reader.
	t.sseConn.mutex.Lock()
	cancel, closeBody := t.sseConn.cancel, t.sseConn.bodyClose
	t.sseConn.cancel, t.sseConn.bodyClose = nil, nil
	t.sseConn.mutex.Unlock()
	if cancel != nil {
		cancel()
	}
	if closeBody != nil {
		closeBody()
	}

	// Close all response channels.
	t.responsesMu.Lock()
	for _, ch := range t.responses {
		close(ch)
	}
	t.responses = make(map[string]chan *rpcResponse)
	t.responsesMu.Unlock()

	return nil
}

// getSessionID returns the session ID (not applicable for SSE transport).
func (t *sseClientTransport) getSessionID() string {
	return "" // SSE transport doesn't use session IDs in the same way as streamable-http.
}

// terminateSession terminates the session (not applicable for SSE transport).
func (t *sseClientTransport) terminateSession(ctx context.Context) error {
	// SSE transport doesn't have explicit session termination.
	return nil
}
