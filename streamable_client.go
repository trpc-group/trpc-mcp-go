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
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	icontext "trpc.group/trpc-go/trpc-mcp-go/internal/context"
	"trpc.group/trpc-go/trpc-mcp-go/internal/httputil"
	"trpc.group/trpc-go/trpc-mcp-go/internal/retry"
)

// streamableHTTPClientTransport implements an HTTP-based MCP transport
type streamableHTTPClientTransport struct {
	// Server URL
	serverURL *url.URL

	path string

	// HTTP client
	httpClient *http.Client

	// HTTP request handler
	httpReqHandler HTTPReqHandler

	// Custom HTTP headers to be added to all requests
	httpHeaders http.Header

	// Notification handlers
	notificationHandlers map[string]NotificationHandler

	// Whether GET SSE is enabled
	enableGetSSE bool

	// stateMutex protects session and getSSEConn.
	stateMutex sync.RWMutex
	session    streamableSessionState

	// Retry configuration
	retryConfig *retry.Config

	// GET SSE connection
	getSSEConn *getSSEClientConnection

	// Notification handlers mutex
	handlersMutex sync.RWMutex

	// Logger for this client transport.
	logger Logger

	// Service name for custom HTTP request handlers.
	// This field is typically not used by the default handler, but may be used by custom
	// implementations that replace the default NewHTTPReqHandler function.
	serviceName string

	// HTTP request handler options.
	// These options are typically not used by the default handler, but may be used by custom
	// implementations that replace the default NewHTTPReqHandler function for extensibility.
	httpReqHandlerOptions []HTTPReqHandlerOption

	// Client reference for accessing rootsProvider.
	client *Client
}

type streamableSessionState struct {
	id          string
	lastEventID string
	stateless   bool
	generation  uint64
	closed      bool
}

type getSSEClientConnection struct {
	ctx    context.Context
	cancel context.CancelFunc
}

// NotificationHandler is a handler for notifications.
type NotificationHandler func(notification *JSONRPCNotification) error

// streamOptions represents streaming options
type streamOptions struct {
	// Event ID (for stream recovery)
	lastEventID string

	// Notification handlers
	notificationHandlers map[string]NotificationHandler
}

// newStreamableHTTPClientTransport creates a new client transport.

func newStreamableHTTPClientTransport(config *transportConfig, options ...transportOption) *streamableHTTPClientTransport {
	// use config to create transport.
	transport := &streamableHTTPClientTransport{
		serverURL:             config.serverURL,
		httpClient:            config.httpClient,
		httpHeaders:           config.httpHeaders,
		notificationHandlers:  make(map[string]NotificationHandler),
		enableGetSSE:          config.enableGetSSE,
		logger:                config.logger,
		serviceName:           config.serviceName,
		httpReqHandlerOptions: config.httpReqHandlerOptions,
		path:                  config.path,
	}

	// apply extra options.
	for _, option := range options {
		option(transport)
	}

	// create HTTP request handler only if not already set.
	if transport.httpReqHandler == nil {
		transport.httpReqHandler = NewHTTPReqHandler(
			transport.serviceName, transport.httpReqHandlerOptions...)
	}

	return transport
}

// transportOption transport option function
type transportOption func(*streamableHTTPClientTransport)

// withClientTransportGetSSEEnabled sets whether GET SSE is enabled
func withClientTransportGetSSEEnabled(enabled bool) transportOption {
	return func(t *streamableHTTPClientTransport) {
		t.enableGetSSE = enabled
	}
}

// withClientTransportLogger sets the logger for the client transport.
func withClientTransportLogger(logger Logger) transportOption {
	return func(t *streamableHTTPClientTransport) {
		t.logger = logger
	}
}

// withClientTransportPath sets the path for the client transport.
func withClientTransportPath(path string) transportOption {
	return func(t *streamableHTTPClientTransport) {
		t.path = path
	}
}

// withTransportHTTPReqHandler sets the HTTP request handler
func withTransportHTTPReqHandler(handler HTTPReqHandler) transportOption {
	return func(t *streamableHTTPClientTransport) {
		if handler != nil {
			t.httpReqHandler = handler
		}
	}
}

// withTransportHTTPHeaders sets custom HTTP headers for all requests
func withTransportHTTPHeaders(headers http.Header) transportOption {
	return func(t *streamableHTTPClientTransport) {
		if t.httpHeaders == nil {
			t.httpHeaders = make(http.Header)
		}
		for k, v := range headers {
			t.httpHeaders[k] = v
		}
	}
}

// withTransportServiceName sets the service name for custom HTTP request handlers.
// This is typically only needed when using custom implementations of HTTPReqHandler.
func withTransportServiceName(serviceName string) transportOption {
	return func(t *streamableHTTPClientTransport) {
		t.serviceName = serviceName
	}
}

// withTransportHTTPReqHandlerOption adds an option for HTTP request handler.
// This is typically only needed when using custom implementations of HTTPReqHandler
// that support additional configuration options.
func withTransportHTTPReqHandlerOption(option HTTPReqHandlerOption) transportOption {
	return func(t *streamableHTTPClientTransport) {
		t.httpReqHandlerOptions = append(t.httpReqHandlerOptions, option)
	}
}

// start reopens a closed transport before an explicit initialization.
func (t *streamableHTTPClientTransport) start(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	t.stateMutex.Lock()
	defer t.stateMutex.Unlock()
	if t.session.closed {
		t.session.generation++
		t.session.closed = false
	}
	return nil
}

// setRetryConfig sets the retry configuration for this transport
func (t *streamableHTTPClientTransport) setRetryConfig(config *retry.Config) {
	t.retryConfig = config
}

// SendRequest sends a request and waits for a response with retry support
func (t *streamableHTTPClientTransport) sendRequest(
	ctx context.Context,
	req *JSONRPCRequest,
) (*rpcResponse, error) {
	generation := t.requestState().generation
	if t.retryConfig == nil || ctx.Value(taskRequestKey{}) == true {
		return t.send(ctx, req, nil, generation)
	}

	// Define the operation to be retried
	var result *rpcResponse
	operation := func() error {
		var err error
		result, err = t.send(ctx, req, nil, generation)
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

// send sends a request and handles the response
func (t *streamableHTTPClientTransport) send(
	ctx context.Context,
	req *JSONRPCRequest,
	options *streamOptions,
	generation uint64,
) (*rpcResponse, error) {
	state := t.requestState()
	if state.closed || state.generation != generation {
		return nil, ErrSessionExpired
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	modern := t.client != nil && t.client.usesStatelessProtocol()
	if modern {
		var err error
		req, err = t.client.statelessRequest(req)
		if err != nil {
			return nil, err
		}
	}
	// Serialize request to JSON
	reqBytes, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrRequestSerialization, err)
	}

	// Create HTTP request
	requestCtx := context.WithValue(ctx, rpcMethodContextKey{}, req.Method)
	httpReq, err := http.NewRequestWithContext(requestCtx, http.MethodPost, t.serverURL.String(), bytes.NewReader(reqBytes))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrHTTPRequestCreation, err)
	}
	if len(t.path) != 0 {
		httpReq.URL.Path = t.path
	}

	// Set request headers - accept both SSE and JSON responses
	httpReq.Header.Set(httputil.ContentTypeHeader, httputil.ContentTypeJSON)
	httpReq.Header.Set(httputil.AcceptHeader, httputil.ContentTypeJSON+", "+httputil.ContentTypeSSE)
	if state.id != "" && !state.stateless {
		httpReq.Header.Set(httputil.SessionIDHeader, state.id)
	}

	// If lastEventID is provided, attach it to the request
	if options != nil && options.lastEventID != "" {
		httpReq.Header.Set(httputil.LastEventIDHeader, options.lastEventID)
	} else if state.lastEventID != "" {
		httpReq.Header.Set(httputil.LastEventIDHeader, state.lastEventID)
	}

	// Add custom headers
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

	if params, ok := req.Params.(map[string]interface{}); ok {
		if id, ok := params["taskId"].(string); ok && (req.Method == "tasks/get" || req.Method == "tasks/update" || req.Method == "tasks/cancel") {
			httpReq.Header.Set("Mcp-Name", encodeMCPHeader(id))
			httpReq.Header.Set("Mcp-Method", req.Method)
		}
	}

	if modern {
		statelessHeaders(httpReq.Header, req)
		if err := t.client.applyToolHeaders(httpReq.Context(), httpReq.Header, req); err != nil {
			return nil, err
		}
	}

	if ctx.Value(taskRequestKey{}) == true {
		// A replayable body also enables net/http redirects and transparent
		// retries, independently of this transport's retry configuration.
		httpReq.GetBody = nil
	}

	// Send request using the handler
	httpResp, err := t.httpReqHandler.Handle(httpReq.Context(), t.httpClient, httpReq)
	if err != nil {
		return nil, httpRequestError(httpResp, req.Method, err)
	}

	defer httpResp.Body.Close()

	// A legacy server assigns the session ID in its initialize response.
	if !modern && req.Method == MethodInitialize {
		id := httpResp.Header.Get(httputil.SessionIDHeader)
		if !t.acceptSession(state.generation, id) {
			return nil, ErrSessionExpired
		}
	}

	// Check content type
	contentType := httpResp.Header.Get(httputil.ContentTypeHeader)
	successStatus := httpResp.StatusCode >= http.StatusOK && httpResp.StatusCode < http.StatusMultipleChoices
	if strings.Contains(contentType, httputil.ContentTypeSSE) && successStatus && (!modern || httpResp.StatusCode == http.StatusOK) {
		// Handle response as SSE
		raw, err := t.handleSSEResponse(ctx, httpResp, req.ID, options, state.generation)
		if modern && err == nil {
			return validateStatelessResult(raw, req.Method, t.client.tasksEnabled)
		}
		return raw, err
	}

	// Modern servers carry protocol errors in non-2xx JSON responses too.
	if modern {
		return t.readStatelessResponse(httpResp, req)
	}

	// Older Streamable HTTP JSON responses to requests require HTTP 200.
	if httpResp.StatusCode != http.StatusOK {
		return nil, &HTTPStatusError{
			StatusCode: httpResp.StatusCode,
			Method:     req.Method,
			cause:      fmt.Errorf("%w: status code %d", ErrHTTPRequestFailed, httpResp.StatusCode),
		}
	}

	// Read response body
	respBytes, err := io.ReadAll(httpResp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	var response rpcResponse
	if err := json.Unmarshal(respBytes, &response); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrResponseParsing, err)
	}
	if err := response.checkResult(); err != nil {
		return nil, err
	}
	return &response, nil
}

func (t *streamableHTTPClientTransport) readStatelessResponse(
	resp *http.Response,
	req *JSONRPCRequest,
) (*rpcResponse, error) {
	status := rpcHTTPStatus{code: resp.StatusCode, method: req.Method}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, status.wrap(err)
	}
	response, err := statelessHTTPResponse(body, req.ID, resp.StatusCode)
	if err != nil {
		return nil, status.wrap(fmt.Errorf("stateless HTTP status %d: %w", resp.StatusCode, err))
	}
	if resp.StatusCode != http.StatusOK && len(response.Error) == 0 {
		return nil, status.wrap(fmt.Errorf("unexpected stateless HTTP status %d", resp.StatusCode))
	}
	// Keep decoded protocol errors on the response so transport retry sees
	// only transport failures, even when the HTTP status is retryable.
	response.httpStatus = status
	return validateStatelessResult(response, req.Method, t.client.tasksEnabled)
}

// processEventData handles a complete JSON-RPC message from a POST SSE event.
func (t *streamableHTTPClientTransport) processEventData(
	data string,
	reqID interface{},
	handlers map[string]NotificationHandler,
	modern bool,
) (*rpcResponse, error) {
	raw := json.RawMessage(data)
	var response rpcResponse
	if err := json.Unmarshal(raw, &response); err != nil {
		return nil, err
	}
	if len(response.ID) > 0 {
		if modern {
			if err := validateStatelessResponse(&response, reqID, http.StatusOK); err != nil {
				return nil, err
			}
			return &response, nil
		}
		if responseID(response.ID) == fmt.Sprint(reqID) && response.checkResult() == nil {
			return &response, nil
		}
	}

	return nil, t.handleNotificationMessage(raw, handlers)
}

// handleNotificationMessage processes a notification message
func (t *streamableHTTPClientTransport) handleNotificationMessage(
	rawMessage json.RawMessage,
	handlers map[string]NotificationHandler,
) error {
	var notification JSONRPCNotification
	if err := json.Unmarshal(rawMessage, &notification); err != nil {
		return err
	}

	if handler, ok := handlers[notification.Method]; ok {
		if err := handler(&notification); err != nil {
			t.logger.Debugf("Failed to handle notification: %s, error: %v",
				formatJSONRPCMessage(notification), err)
		}
	}
	return nil
}

// handleSSEResponse reads the POST response and any notifications on that stream.
func (t *streamableHTTPClientTransport) handleSSEResponse(
	ctx context.Context,
	httpResp *http.Response,
	reqID interface{},
	options *streamOptions,
	generation uint64,
) (*rpcResponse, error) {
	reader := newSSEEventReader(httpResp.Body)
	modern := t.client != nil && t.client.usesStatelessProtocol()
	handlers := t.copyNotificationHandlers()
	if options != nil {
		for method, handler := range options.notificationHandlers {
			handlers[method] = handler
		}
	}

	var response *rpcResponse
	for {
		if err := ctx.Err(); err != nil {
			return response, err
		}
		event, err := reader.next()
		if err == io.EOF {
			if response != nil {
				return response, nil
			}
			return nil, fmt.Errorf("connection closed but no final response received")
		}
		if err != nil {
			return nil, fmt.Errorf("failed to read SSE event: %w", err)
		}
		if !modern && event.id != nil {
			t.recordLastEventID(ctx, generation, *event.id)
		}
		if event.data == "" {
			continue
		}
		result, err := t.processEventData(event.data, reqID, handlers, modern)
		if err != nil {
			return nil, err
		}
		if result != nil {
			response = result
			if modern || len(handlers) == 0 {
				return response, nil
			}
		}
	}
}

func (t *streamableHTTPClientTransport) copyNotificationHandlers() map[string]NotificationHandler {
	t.handlersMutex.RLock()
	defer t.handlersMutex.RUnlock()
	handlers := make(map[string]NotificationHandler, len(t.notificationHandlers))
	for method, handler := range t.notificationHandlers {
		handlers[method] = handler
	}
	return handlers
}

// registerNotificationHandler registers a notification handler
func (t *streamableHTTPClientTransport) registerNotificationHandler(method string, handler NotificationHandler) {
	t.handlersMutex.Lock()
	defer t.handlersMutex.Unlock()

	t.notificationHandlers[method] = handler
}

// unregisterNotificationHandler unregisters a notification handler
func (t *streamableHTTPClientTransport) unregisterNotificationHandler(method string) {
	t.handlersMutex.Lock()
	defer t.handlersMutex.Unlock()

	delete(t.notificationHandlers, method)
}

// sendNotification sends a notification (no response expected)
func (t *streamableHTTPClientTransport) sendNotification(ctx context.Context, notification *JSONRPCNotification) error {
	if t.client != nil && t.client.usesStatelessProtocol() {
		return fmt.Errorf("client notifications are not supported on stateless HTTP")
	}
	state := t.requestState()
	if state.closed {
		return ErrSessionExpired
	}
	// Serialize notification to JSON
	notifBytes, err := json.Marshal(notification)
	if err != nil {
		return fmt.Errorf("failed to serialize notification: %w", err)
	}

	// Create HTTP request
	requestCtx := context.WithValue(ctx, rpcMethodContextKey{}, notification.Method)
	httpReq, err := http.NewRequestWithContext(requestCtx, http.MethodPost, t.serverURL.String(), bytes.NewReader(notifBytes))
	if err != nil {
		return fmt.Errorf("%w: %v", ErrHTTPRequestCreation, err)
	}
	if len(t.path) != 0 {
		httpReq.URL.Path = t.path
	}

	// Set request headers - must accept both JSON and SSE responses per MCP specification.
	httpReq.Header.Set(httputil.ContentTypeHeader, httputil.ContentTypeJSON)
	httpReq.Header.Set(httputil.AcceptHeader, httputil.ContentTypeJSON+", "+httputil.ContentTypeSSE)
	if state.id != "" {
		httpReq.Header.Set(httputil.SessionIDHeader, state.id)
	}

	// Add custom headers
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

	// Send HTTP request.
	var httpResp *http.Response
	if t.httpReqHandler != nil {
		httpResp, err = t.httpReqHandler.Handle(httpReq.Context(), t.httpClient, httpReq)
	} else {
		httpResp, err = t.httpClient.Do(httpReq)
	}

	if err != nil {
		return fmt.Errorf("failed to send notification: %w", err)
	}
	defer httpResp.Body.Close()

	// Check status code
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return fmt.Errorf("%w: notification returned status %d", ErrHTTPRequestFailed, httpResp.StatusCode)
	}
	if httpResp.StatusCode != http.StatusAccepted {
		bodyBytes, bodyErr := io.ReadAll(httpResp.Body)
		if bodyErr != nil {
			t.logger.Warnf("Unexpected response status when sending response: %d, failed to read body: %v",
				httpResp.StatusCode, bodyErr)
		} else {
			t.logger.Warnf("Unexpected response status when sending response: %d, body: %s",
				httpResp.StatusCode, string(bodyBytes))
		}
	}

	return nil
}

// SendResponse sends a response (clients don't need to implement this method)
func (t *streamableHTTPClientTransport) sendResponse(ctx context.Context, resp *JSONRPCResponse) error {
	return fmt.Errorf("client transport does not support sending responses")
}

// Close stops the GET stream. The session ID remains available for DELETE.
func (t *streamableHTTPClientTransport) close() error {
	t.stateMutex.Lock()
	t.session.closed = true
	t.cancelGetSSELocked()
	t.stateMutex.Unlock()

	t.handlersMutex.Lock()
	t.notificationHandlers = make(map[string]NotificationHandler)
	t.handlersMutex.Unlock()
	return nil
}

func (t *streamableHTTPClientTransport) getSessionID() string {
	return t.requestState().id
}

func (t *streamableHTTPClientTransport) requestState() streamableSessionState {
	t.stateMutex.RLock()
	defer t.stateMutex.RUnlock()
	return t.session
}

func (t *streamableHTTPClientTransport) acceptSession(generation uint64, sessionID string) bool {
	t.stateMutex.Lock()
	defer t.stateMutex.Unlock()
	if t.session.closed || t.session.generation != generation {
		return false
	}
	// A retry can reuse an assigned ID even if the reply omits the header.
	if sessionID == "" && t.session.id != "" {
		return true
	}
	if sessionID != t.session.id {
		t.session.lastEventID = ""
	}
	t.session.id = sessionID
	t.session.stateless = sessionID == ""
	return true
}

func (t *streamableHTTPClientTransport) recordLastEventID(ctx context.Context, generation uint64, id string) {
	t.stateMutex.Lock()
	defer t.stateMutex.Unlock()
	if !t.session.closed && t.session.generation == generation && ctx.Err() == nil {
		t.session.lastEventID = id
	}
}

// cancelGetSSELocked cancels the current connection. stateMutex must be held.
func (t *streamableHTTPClientTransport) cancelGetSSELocked() {
	if t.getSSEConn != nil {
		t.getSSEConn.cancel()
		t.getSSEConn = nil
	}
}

// establishGetSSEConnection registers cancellation before starting the request.
func (t *streamableHTTPClientTransport) establishGetSSEConnection(parentCtx context.Context) {
	t.stateMutex.Lock()
	if t.session.closed || !t.enableGetSSE || t.session.stateless || t.session.id == "" {
		t.stateMutex.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(icontext.WithoutCancel(parentCtx))
	conn := &getSSEClientConnection{ctx: ctx, cancel: cancel}
	state := t.session
	t.cancelGetSSELocked()
	t.getSSEConn = conn
	t.stateMutex.Unlock()

	go func() {
		defer func() {
			cancel()
			t.stateMutex.Lock()
			if t.getSSEConn == conn {
				t.getSSEConn = nil
			}
			t.stateMutex.Unlock()
		}()
		if err := t.connectGetSSE(conn.ctx, state); err != nil && conn.ctx.Err() == nil {
			t.logger.Infof("GET SSE connection failed: %v", err)
		}
	}()
}

// Connect to GET SSE endpoint.
func (t *streamableHTTPClientTransport) connectGetSSE(ctx context.Context, state streamableSessionState) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	sessionID := state.id

	// Build GET request
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.serverURL.String(), nil)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrHTTPRequestCreation, err)
	}
	if len(t.path) != 0 {
		req.URL.Path = t.path
	}

	// Set necessary headers
	req.Header.Set(httputil.AcceptHeader, httputil.ContentTypeSSE)
	req.Header.Set(httputil.SessionIDHeader, sessionID)
	if state.lastEventID != "" {
		req.Header.Set(httputil.LastEventIDHeader, state.lastEventID)
	}

	// Add custom headers
	for key, values := range t.httpHeaders {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}

	// Apply HTTP before-request functions.
	if t.client != nil {
		if err := t.client.applyHTTPBeforeRequest(ctx, req); err != nil {
			return fmt.Errorf("HTTP before-request failed: %w", err)
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	t.logger.Debugf("Attempting to establish GET SSE connection, session ID: %s", sessionID)

	// Send request
	resp, err := t.httpReqHandler.Handle(ctx, t.httpClient, req)
	if err != nil {
		return fmt.Errorf("GET SSE connection request failed: %w", err)
	}
	defer resp.Body.Close()

	// Check response status
	if resp.StatusCode != http.StatusOK {
		// If server doesn't support GET SSE, this is acceptable
		if resp.StatusCode == http.StatusMethodNotAllowed {
			t.logger.Infof("Server does not support GET SSE, status code: %d", resp.StatusCode)
			return fmt.Errorf("server does not support GET SSE: %s", resp.Status)
		}
		return fmt.Errorf("GET SSE connection failed, status code: %d", resp.StatusCode)
	}

	// Handle response
	t.logger.Debugf("GET SSE connection established, session ID: %s", sessionID)

	return t.handleGetSSEEvents(ctx, resp.Body, state)
}

func (t *streamableHTTPClientTransport) handleGetSSEEvents(ctx context.Context, body io.Reader, state streamableSessionState) error {
	reader := newSSEEventReader(body)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		event, err := reader.next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("failed to read SSE event stream: %w", err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if event.id != nil {
			t.recordLastEventID(ctx, state.generation, *event.id)
		}
		if event.data != "" {
			t.processSSEEvent(ctx, state.id, event.data)
		}
	}
}

// Process an event received on the independent GET stream.
func (t *streamableHTTPClientTransport) processSSEEvent(ctx context.Context, sessionID, eventData string) {
	// Parse the event data as JSON.
	var rawMsg json.RawMessage
	if err := json.Unmarshal([]byte(eventData), &rawMsg); err != nil {
		t.logger.Errorf("Failed to parse SSE event data as JSON: %v", err)
		return
	}

	// Determine the message type.
	msgType, err := parseJSONRPCMessageType(rawMsg)
	if err != nil {
		t.logger.Errorf("Failed to determine JSON-RPC message type: %v", err)
		return
	}

	// Process the message based on its type.
	switch msgType {
	case JSONRPCMessageTypeNotification:
		// Parse notification.
		var notification JSONRPCNotification
		if err := json.Unmarshal(rawMsg, &notification); err != nil {
			t.logger.Errorf("Failed to parse notification: %v", err)
			return
		}

		// Get notification handlers.
		t.handlersMutex.RLock()
		handler, ok := t.notificationHandlers[notification.Method]
		t.handlersMutex.RUnlock()

		// Handle notification.
		if ok {
			if err := handler(&notification); err != nil {
				t.logger.Errorf("Failed to handle notification: %v", err)
			}
		} else {
			t.logger.Debugf("Received unhandled notification: %s", notification.Method)
		}
	case JSONRPCMessageTypeRequest:
		// Parse request
		var request JSONRPCRequest
		if err := json.Unmarshal(rawMsg, &request); err != nil {
			t.logger.Errorf("Failed to parse request: %v", err)
			return
		}

		// Handle server-to-client request.
		t.handleIncomingRequest(ctx, sessionID, &request)
	default:
		t.logger.Debugf("Received unexpected message type via SSE: %s", msgType)
	}
}

// handleIncomingRequest handles JSON-RPC requests from the server.
func (t *streamableHTTPClientTransport) handleIncomingRequest(ctx context.Context, sessionID string, request *JSONRPCRequest) {
	// Handle different types of requests.
	switch request.Method {
	case MethodRootsList:
		t.handleRootsListRequest(ctx, sessionID, request)
	default:
		// Send method not found error.
		t.sendResponseToServer(ctx, sessionID, newJSONRPCErrorResponse(request.ID, ErrCodeMethodNotFound,
			fmt.Sprintf("Method not found: %s", request.Method), nil))
	}
}

// handleRootsListRequest handles roots/list requests from the server.
func (t *streamableHTTPClientTransport) handleRootsListRequest(ctx context.Context, sessionID string, request *JSONRPCRequest) {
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

	// Send response through HTTP POST.
	t.sendResponseToServer(ctx, sessionID, response)
}

// sendResponseToServer sends a response through the session that made the request.
func (t *streamableHTTPClientTransport) sendResponseToServer(parentCtx context.Context, sessionID string, response interface{}) {
	if parentCtx.Err() != nil {
		return
	}
	respBytes, err := json.Marshal(response)
	if err != nil {
		t.logger.Errorf("Error marshaling response: %v", err)
		return
	}

	ctx, cancel := context.WithTimeout(parentCtx, 30*time.Second)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, t.serverURL.String(), bytes.NewReader(respBytes))
	if err != nil {
		t.logger.Errorf("Error creating HTTP request for response: %v", err)
		return
	}

	if len(t.path) != 0 {
		httpReq.URL.Path = t.path
	}
	httpReq.Header.Set(httputil.ContentTypeHeader, httputil.ContentTypeJSON)

	// Add custom headers
	for key, values := range t.httpHeaders {
		for _, value := range values {
			httpReq.Header.Add(key, value)
		}
	}

	httpReq.Header.Set(httputil.SessionIDHeader, sessionID)

	var resp *http.Response
	resp, err = t.httpReqHandler.Handle(ctx, t.httpClient, httpReq) // Always use httpReqHandler as there's always a default value.

	if err != nil {
		t.logger.Errorf("Error sending response to server: %v", err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusAccepted { // According to MCP protocol, response should be 202 Accepted not 200 OK.
		// Read response body for error details.
		bodyBytes, bodyErr := io.ReadAll(resp.Body)
		if bodyErr != nil {
			t.logger.Errorf("Unexpected response status when sending response: %d, failed to read body: %v", resp.StatusCode, bodyErr)
		} else {
			t.logger.Errorf("Unexpected response status when sending response: %d, body: %s", resp.StatusCode, string(bodyBytes))
		}
	}
}

// terminateSession retires the local state only after the server accepts DELETE.
func (t *streamableHTTPClientTransport) terminateSession(ctx context.Context) error {
	state := t.requestState()
	if state.id == "" {
		return fmt.Errorf("no active session")
	}
	if err := t.deleteSession(ctx, state.id); err != nil {
		return err
	}

	t.stateMutex.Lock()
	defer t.stateMutex.Unlock()
	if t.session.generation == state.generation && t.session.id == state.id {
		t.session.id = ""
		t.session.lastEventID = ""
		t.session.generation++
		t.cancelGetSSELocked()
	}
	return nil
}

// detachSession removes a failed handshake's session before a caller can retry.
func (t *streamableHTTPClientTransport) detachSession() string {
	t.stateMutex.Lock()
	defer t.stateMutex.Unlock()
	id := t.session.id
	t.session.id, t.session.lastEventID = "", ""
	t.session.generation++
	t.cancelGetSSELocked()
	return id
}

// cleanupInitializationSession attempts DELETE once with the original request
// values. The caller waits only while its initialization context is live.
func (t *streamableHTTPClientTransport) cleanupInitializationSession(ctx context.Context, id string) error {
	cleanupCtx, cancel := context.WithTimeout(icontext.WithoutCancel(ctx), 5*time.Second)
	done := make(chan error, 1)
	go func() {
		defer cancel()
		err := t.deleteSession(cleanupCtx, id)
		if err != nil {
			err = fmt.Errorf("terminate failed MCP initialization session: %w", err)
			t.logger.Warnf("%v", err)
		}
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return nil
	}
}

func (t *streamableHTTPClientTransport) deleteSession(ctx context.Context, sessionID string) error {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodDelete, t.serverURL.String(), nil)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrHTTPRequestCreation, err)
	}
	if len(t.path) != 0 {
		httpReq.URL.Path = t.path
	}
	for key, values := range t.httpHeaders {
		for _, value := range values {
			httpReq.Header.Add(key, value)
		}
	}
	httpReq.Header.Set(httputil.SessionIDHeader, sessionID)
	if t.client != nil {
		if err := t.client.applyHTTPBeforeRequest(ctx, httpReq); err != nil {
			return fmt.Errorf("HTTP before-request failed: %w", err)
		}
	}
	httpResp, err := t.httpReqHandler.Handle(ctx, t.httpClient, httpReq)
	if err != nil {
		return fmt.Errorf("HTTP request failed: %w", err)
	}
	defer httpResp.Body.Close()

	switch httpResp.StatusCode {
	case http.StatusOK, http.StatusNoContent:
		return nil
	case http.StatusMethodNotAllowed:
		return fmt.Errorf("server does not support client session termination")
	default:
		return fmt.Errorf("session termination failed, status code: %d", httpResp.StatusCode)
	}
}

// isStatelessMode reports whether the protocol or handshake is stateless.
func (t *streamableHTTPClientTransport) isStatelessMode() bool {
	return t.requestState().stateless || (t.client != nil && t.client.usesStatelessProtocol())
}

// sendRequestWithStream sends a request with streaming options.
func (t *streamableHTTPClientTransport) sendRequestWithStream(
	ctx context.Context, req *JSONRPCRequest, options *streamOptions,
) (*rpcResponse, error) {
	return t.send(ctx, req, options, t.requestState().generation)
}
