// Tencent is pleased to support the open source community by making trpc-mcp-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-mcp-go is licensed under the Apache License Version 2.0.

package mcp

import (
	"bufio"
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

	// Session ID
	sessionID string

	// Notification handlers
	notificationHandlers map[string]NotificationHandler

	// Last event ID (for connection recovery)
	lastEventID string

	// Whether GET SSE is enabled
	enableGetSSE bool

	// Protects sessionID, lastEventID, enableGetSSE, and isStateless.
	stateMutex sync.RWMutex

	// Retry configuration
	retryConfig *retry.Config

	// GET SSE connection
	getSSEConn struct {
		active bool
		ctx    context.Context
		cancel context.CancelFunc
		mutex  sync.Mutex
	}

	// Notification handlers mutex
	handlersMutex sync.RWMutex

	// Whether in stateless mode
	// In stateless mode, the client will not send a session ID and will not attempt to establish a GET SSE connection.
	// This field is set by auto-detection when no session ID is provided in the initialize response.
	isStateless bool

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
		t.setSSEEnabled(enabled)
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

// start is a no-op for streamableHTTPClientTransport.
func (t *streamableHTTPClientTransport) start(ctx context.Context) error {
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
) (*json.RawMessage, error) {
	// If no retry config, use original implementation
	if t.retryConfig == nil || ctx.Value(taskRequestKey{}) == true {
		return t.send(ctx, req, nil)
	}

	// Define the operation to be retried
	var result *json.RawMessage
	operation := func() error {
		var err error
		result, err = t.send(ctx, req, nil)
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
) (*json.RawMessage, error) {
	modern := t.client != nil && t.client.usesStatelessProtocol()
	sessionID, lastEventID, stateless := t.requestState()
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
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, t.serverURL.String(), bytes.NewReader(reqBytes))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrHTTPRequestCreation, err)
	}
	if len(t.path) != 0 {
		httpReq.URL.Path = t.path
	}

	// Set request headers - accept both SSE and JSON responses
	httpReq.Header.Set(httputil.ContentTypeHeader, httputil.ContentTypeJSON)
	httpReq.Header.Set(httputil.AcceptHeader, httputil.ContentTypeJSON+", "+httputil.ContentTypeSSE)
	if sessionID != "" && !stateless {
		httpReq.Header.Set(httputil.SessionIDHeader, sessionID)
	}

	// If lastEventID is provided, attach it to the request
	if options != nil && options.lastEventID != "" {
		httpReq.Header.Set(httputil.LastEventIDHeader, options.lastEventID)
	} else if lastEventID != "" {
		httpReq.Header.Set(httputil.LastEventIDHeader, lastEventID)
	}

	// Add custom headers
	for key, values := range t.httpHeaders {
		for _, value := range values {
			httpReq.Header.Add(key, value)
		}
	}

	// Apply HTTP before-request functions.
	if t.client != nil {
		if err := t.client.applyHTTPBeforeRequest(ctx, httpReq); err != nil {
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
	httpResp, err := t.httpReqHandler.Handle(ctx, t.httpClient, httpReq)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrHTTPRequestFailed, err)
	}

	defer httpResp.Body.Close()

	// Handle session ID only for legacy requests.
	if sessionID := httpResp.Header.Get(httputil.SessionIDHeader); !modern && sessionID != "" {
		t.setSessionID(sessionID)
		t.setStateStateless(false)
	} else if !modern && req.Method == MethodInitialize && !stateless {
		// If this is an initialize request and no session ID was received, auto-detect as stateless mode
		t.setStateStateless(true)
		t.setSSEEnabled(false) // Disable GET SSE in stateless mode
	}

	// Check content type
	contentType := httpResp.Header.Get(httputil.ContentTypeHeader)
	if strings.Contains(contentType, httputil.ContentTypeSSE) && (!modern || httpResp.StatusCode == http.StatusOK) {
		// Handle response as SSE
		raw, err := t.handleSSEResponse(ctx, httpResp, req.ID, options)
		if modern && err == nil {
			return validateStatelessResult(raw, req.Method, t.client.tasksEnabled)
		}
		return raw, err
	}

	// Modern servers carry protocol errors in non-2xx JSON responses too.
	if modern {
		body, err := io.ReadAll(httpResp.Body)
		if err != nil {
			return nil, err
		}
		raw, parseErr := statelessHTTPResponse(body, req.ID, httpResp.StatusCode)
		if parseErr != nil {
			return nil, fmt.Errorf("stateless HTTP status %d: %w", httpResp.StatusCode, parseErr)
		}
		if httpResp.StatusCode != http.StatusOK && !isErrorResponse(raw) {
			return nil, fmt.Errorf("unexpected stateless HTTP status %d", httpResp.StatusCode)
		}
		return validateStatelessResult(raw, req.Method, t.client.tasksEnabled)
	}

	// If not SSE, handle as JSON

	// Check status code
	if httpResp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: status code %d", ErrHTTPRequestFailed, httpResp.StatusCode)
	}

	// Read response body
	respBytes, err := io.ReadAll(httpResp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	// Parse the response as a JSON-RPC response
	var jsonResp map[string]json.RawMessage
	if err := json.Unmarshal(respBytes, &jsonResp); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrResponseParsing, err)
	}

	// Check if this is an error response
	if _, hasError := jsonResp["error"]; hasError {
		// Return the raw error response for error handling
		rawMessage := json.RawMessage(respBytes)
		return &rawMessage, nil
	}

	result, ok := jsonResp["result"]
	if !ok {
		return nil, ErrMissingResultField
	}
	return &result, nil
}

// processEventData processes SSE event data and returns the processed message
func (t *streamableHTTPClientTransport) processEventData(
	data string,
	reqID interface{},
	handlers map[string]NotificationHandler,
) (*json.RawMessage, error) {
	// Create a raw message from the data
	rawMessage := json.RawMessage(data)

	if t.client != nil && t.client.usesStatelessProtocol() {
		var envelope map[string]json.RawMessage
		if err := json.Unmarshal(rawMessage, &envelope); err != nil {
			return nil, err
		}
		if _, hasID := envelope["id"]; hasID {
			return statelessResponse([]byte(data), reqID)
		}
		return t.handleNotificationMessage(rawMessage, handlers)
	}

	// First, check if it's a response to our request by looking at the ID
	var jsonResp map[string]json.RawMessage
	if err := json.Unmarshal(rawMessage, &jsonResp); err == nil {
		var id interface{}
		if encodedID, hasID := jsonResp["id"]; hasID &&
			json.Unmarshal(encodedID, &id) == nil && fmt.Sprintf("%v", id) == fmt.Sprintf("%v", reqID) {
			return t.handleResponseMessage(jsonResp, &rawMessage)
		}
	}

	// Check if it's a notification
	return t.handleNotificationMessage(rawMessage, handlers)
}

// handleResponseMessage processes a response message and returns the result
func (t *streamableHTTPClientTransport) handleResponseMessage(
	jsonResp map[string]json.RawMessage,
	rawMessage *json.RawMessage,
) (*json.RawMessage, error) {
	// Check if it's an error response
	if _, hasError := jsonResp["error"]; hasError {
		t.logger.Infof("Received error response for ID: %s", jsonResp["id"])
		return rawMessage, nil
	}

	if result, hasResult := jsonResp["result"]; hasResult {
		return &result, nil
	}

	return nil, nil
}

// handleNotificationMessage processes a notification message
func (t *streamableHTTPClientTransport) handleNotificationMessage(
	rawMessage json.RawMessage,
	handlers map[string]NotificationHandler,
) (*json.RawMessage, error) {
	var notification JSONRPCNotification
	if err := json.Unmarshal(rawMessage, &notification); err != nil {
		return nil, err
	}

	if handler, ok := handlers[notification.Method]; ok {
		if err := handler(&notification); err != nil {
			t.logger.Debugf("Failed to handle notification: %s, error: %v",
				formatJSONRPCMessage(notification), err)
		}
	}
	return nil, nil
}

// Handle SSE response
func (t *streamableHTTPClientTransport) handleSSEResponse(
	ctx context.Context,
	httpResp *http.Response,
	reqID interface{},
	options *streamOptions,
) (*json.RawMessage, error) {
	reader := bufio.NewReader(httpResp.Body)
	var rawResult *json.RawMessage
	var resultReceived bool
	var eventData []string
	modern := t.client != nil && t.client.usesStatelessProtocol()
	firstLine, skipLF := true, false

	// Merge notification handlers
	handlers := make(map[string]NotificationHandler)

	// Add global handlers first
	t.handlersMutex.RLock()
	for method, handler := range t.notificationHandlers {
		handlers[method] = handler
	}
	t.handlersMutex.RUnlock()

	// Add request-specific handlers (if any)
	if options != nil && options.notificationHandlers != nil {
		for method, handler := range options.notificationHandlers {
			handlers[method] = handler
		}
	}

	for {
		select {
		case <-ctx.Done():
			return rawResult, ctx.Err()
		default:
			// Read SSE event
			var line string
			var err error
			if modern {
				line, err = readStatelessSSELine(reader, &skipLF)
				if firstLine {
					line = strings.TrimPrefix(line, "\ufeff")
					firstLine = false
				}
			} else {
				line, err = reader.ReadString('\n')
			}
			if err != nil {
				if err == io.EOF {
					if resultReceived {
						return rawResult, nil
					}
					return nil, fmt.Errorf("connection closed but no final response received")
				}
				return nil, fmt.Errorf("failed to read SSE event: %w", err)
			}

			if modern {
				// SSE data fields form one JSON message at the blank-line
				// boundary; parsing each field separately breaks multiline JSON.
				if strings.HasPrefix(line, "data:") {
					value := strings.TrimPrefix(line, "data:")
					eventData = append(eventData, strings.TrimPrefix(value, " "))
				} else if line == "" && len(eventData) > 0 {
					result, err := t.processEventData(strings.Join(eventData, "\n"), reqID, handlers)
					eventData = nil
					if err != nil || result != nil {
						return result, err
					}
				}
				// Stateless streams have no resumable event IDs.
				continue
			}
			line = strings.TrimSpace(line)
			if line == "" {
				continue // Empty line is event delimiter
			}

			// Process event ID
			if strings.HasPrefix(line, "id:") {
				t.setLastEventID(strings.TrimSpace(strings.TrimPrefix(line, "id:")))
				continue
			}

			// Process event data
			if strings.HasPrefix(line, "data:") {
				data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				result, err := t.processEventData(data, reqID, handlers)
				if err != nil {
					return nil, err
				}
				if result != nil {
					rawResult = result
					resultReceived = true
					if len(handlers) == 0 {
						return rawResult, nil
					}
				}
			}
		}
	}
}

// readStatelessSSELine recognizes LF, CRLF and CR without waiting for another
// byte after CR. A following LF is consumed on the next call, even across reads.
func readStatelessSSELine(reader *bufio.Reader, skipLF *bool) (string, error) {
	var line strings.Builder
	for {
		b, err := reader.ReadByte()
		if err != nil {
			return line.String(), err
		}
		if *skipLF {
			*skipLF = false
			if b == '\n' {
				continue
			}
		}
		switch b {
		case '\r':
			*skipLF = true
			return line.String(), nil
		case '\n':
			return line.String(), nil
		default:
			line.WriteByte(b)
		}
	}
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
	// Serialize notification to JSON
	notifBytes, err := json.Marshal(notification)
	if err != nil {
		return fmt.Errorf("failed to serialize notification: %w", err)
	}

	// Create HTTP request
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, t.serverURL.String(), bytes.NewReader(notifBytes))
	if err != nil {
		return fmt.Errorf("%w: %v", ErrHTTPRequestCreation, err)
	}
	if len(t.path) != 0 {
		httpReq.URL.Path = t.path
	}

	// Set request headers - must accept both JSON and SSE responses per MCP specification.
	httpReq.Header.Set(httputil.ContentTypeHeader, httputil.ContentTypeJSON)
	httpReq.Header.Set(httputil.AcceptHeader, httputil.ContentTypeJSON+", "+httputil.ContentTypeSSE)
	if sessionID := t.getSessionID(); sessionID != "" {
		httpReq.Header.Set(httputil.SessionIDHeader, sessionID)
	}

	// Add custom headers
	for key, values := range t.httpHeaders {
		for _, value := range values {
			httpReq.Header.Add(key, value)
		}
	}

	// Apply HTTP before-request functions.
	if t.client != nil {
		if err := t.client.applyHTTPBeforeRequest(ctx, httpReq); err != nil {
			return fmt.Errorf("HTTP before-request failed: %w", err)
		}
	}

	// Send HTTP request.
	var httpResp *http.Response
	if t.httpReqHandler != nil {
		httpResp, err = t.httpReqHandler.Handle(ctx, t.httpClient, httpReq) // Always use httpReqHandler as there's always a default value.
	} else {
		httpResp, err = t.httpClient.Do(httpReq)
	}

	if err != nil {
		return fmt.Errorf("failed to send notification: %w", err)
	}
	defer httpResp.Body.Close()

	// Handle session ID
	if sessionID := httpResp.Header.Get(httputil.SessionIDHeader); sessionID != "" {
		t.setSessionID(sessionID)
	}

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

// Close closes the transport connection
func (t *streamableHTTPClientTransport) close() error {
	// close GET SSE connection
	t.getSSEConn.mutex.Lock()
	if t.getSSEConn.active && t.getSSEConn.cancel != nil {
		t.getSSEConn.cancel()
		t.getSSEConn.active = false
	}
	t.getSSEConn.mutex.Unlock()

	// Clear notification handlers
	t.handlersMutex.Lock()
	t.notificationHandlers = make(map[string]NotificationHandler)
	t.handlersMutex.Unlock()

	return nil
}

// GetSessionID gets the session ID
func (t *streamableHTTPClientTransport) getSessionID() string {
	t.stateMutex.RLock()
	defer t.stateMutex.RUnlock()
	return t.sessionID
}

// SetSessionID sets the session ID
func (t *streamableHTTPClientTransport) setSessionID(sessionID string) {
	t.stateMutex.Lock()
	defer t.stateMutex.Unlock()
	t.sessionID = sessionID
}

func (t *streamableHTTPClientTransport) requestState() (string, string, bool) {
	t.stateMutex.RLock()
	defer t.stateMutex.RUnlock()
	return t.sessionID, t.lastEventID, t.isStateless
}

func (t *streamableHTTPClientTransport) getLastEventID() string {
	t.stateMutex.RLock()
	defer t.stateMutex.RUnlock()
	return t.lastEventID
}

func (t *streamableHTTPClientTransport) setLastEventID(eventID string) {
	t.stateMutex.Lock()
	defer t.stateMutex.Unlock()
	t.lastEventID = eventID
}

func (t *streamableHTTPClientTransport) setSSEEnabled(enabled bool) {
	t.stateMutex.Lock()
	defer t.stateMutex.Unlock()
	t.enableGetSSE = enabled
}

func (t *streamableHTTPClientTransport) sseEnabled() bool {
	t.stateMutex.RLock()
	defer t.stateMutex.RUnlock()
	return t.enableGetSSE
}

func (t *streamableHTTPClientTransport) setStateStateless(stateless bool) {
	t.stateMutex.Lock()
	defer t.stateMutex.Unlock()
	t.isStateless = stateless
}

func (t *streamableHTTPClientTransport) stateStateless() bool {
	t.stateMutex.RLock()
	defer t.stateMutex.RUnlock()
	return t.isStateless
}

// Establish GET SSE connection
func (t *streamableHTTPClientTransport) establishGetSSE(parentCtx context.Context) {
	// Get lock to ensure only one active connection
	t.getSSEConn.mutex.Lock()
	defer t.getSSEConn.mutex.Unlock()

	// If there's already an active connection, cancel the old one
	if t.getSSEConn.active && t.getSSEConn.cancel != nil {
		t.getSSEConn.cancel()
	}

	// Create new context that inherits values from parent but not cancellation.
	ctx, cancel := context.WithCancel(icontext.WithoutCancel(parentCtx))
	t.getSSEConn.ctx = ctx
	t.getSSEConn.cancel = cancel

	// Mark as active
	t.getSSEConn.active = true

	// Release lock and establish connection in a separate goroutine
	go func() {
		// Reset connection state when function exits
		defer func() {
			t.getSSEConn.mutex.Lock()
			t.getSSEConn.active = false
			t.getSSEConn.mutex.Unlock()
		}()

		// Try to establish GET SSE connection
		if err := t.connectGetSSE(ctx); err != nil {
			t.logger.Infof("GET SSE connection failed: %v", err)
		}
	}()
}

// Connect to GET SSE endpoint
func (t *streamableHTTPClientTransport) connectGetSSE(ctx context.Context) error {
	// Check if there's a session ID
	sessionID := t.getSessionID()
	if sessionID == "" {
		return fmt.Errorf("cannot establish GET SSE connection: session ID is empty")
	}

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
	if lastEventID := t.getLastEventID(); lastEventID != "" {
		req.Header.Set(httputil.LastEventIDHeader, lastEventID)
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

	// Handle SSE event stream
	return t.handleGetSSEEvents(ctx, resp.Body)
}

// Handle GET SSE event stream
func (t *streamableHTTPClientTransport) handleGetSSEEvents(ctx context.Context, body io.ReadCloser) error {
	scanner := bufio.NewScanner(body)
	var eventID, eventData string

	for scanner.Scan() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
			// Process SSE line
			line := scanner.Text()

			// Skip empty lines
			if line == "" {
				// Check if there's a complete event
				if eventData != "" {
					t.processSSEEvent(eventID, eventData)
					eventID, eventData = "", ""
				}
				continue
			}

			// Parse SSE fields
			if strings.HasPrefix(line, "id:") {
				eventID = strings.TrimPrefix(line, "id:")
				eventID = strings.TrimSpace(eventID)
				t.setLastEventID(eventID)
			} else if strings.HasPrefix(line, "data:") {
				data := strings.TrimPrefix(line, "data:")
				data = strings.TrimSpace(data)
				eventData = data
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return fmt.Errorf("failed to read SSE event stream: %w", err)
	}

	return nil
}

// Process SSE event.
func (t *streamableHTTPClientTransport) processSSEEvent(eventID, eventData string) {
	// Store the last event ID for connection recovery.
	t.setLastEventID(eventID)

	// Skip empty events.
	if eventData == "" {
		return
	}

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
		handlers := make(map[string]NotificationHandler, len(t.notificationHandlers))
		for method, handler := range t.notificationHandlers {
			handlers[method] = handler
		}
		t.handlersMutex.RUnlock()

		// Handle notification.
		if handler, ok := handlers[notification.Method]; ok {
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
		t.handleIncomingRequest(&request)
	default:
		t.logger.Debugf("Received unexpected message type via SSE: %s", msgType)
	}
}

// handleIncomingRequest handles JSON-RPC requests from the server.
func (t *streamableHTTPClientTransport) handleIncomingRequest(request *JSONRPCRequest) {
	// Handle different types of requests.
	switch request.Method {
	case MethodRootsList:
		t.handleRootsListRequest(request)
	default:
		// Send method not found error.
		t.sendErrorResponse(request, ErrCodeMethodNotFound, fmt.Sprintf("Method not found: %s", request.Method))
	}
}

// handleRootsListRequest handles roots/list requests from the server.
func (t *streamableHTTPClientTransport) handleRootsListRequest(request *JSONRPCRequest) {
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
	t.sendResponseToServer(response)
}

// sendErrorResponse sends an error response to the server.
func (t *streamableHTTPClientTransport) sendErrorResponse(request *JSONRPCRequest, code int, message string) {
	errorResp := newJSONRPCErrorResponse(request.ID, code, message, nil)
	t.sendResponseToServer(errorResp)
}

// sendResponseToServer sends a response back to the server via HTTP POST.
func (t *streamableHTTPClientTransport) sendResponseToServer(response interface{}) {
	respBytes, err := json.Marshal(response)
	if err != nil {
		t.logger.Errorf("Error marshaling response: %v", err)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, t.serverURL.String(), bytes.NewReader(respBytes))
	if err != nil {
		t.logger.Errorf("Error creating HTTP request for response: %v", err)
		return
	}

	httpReq.Header.Set("Content-Type", "application/json")

	// Add custom headers
	for key, values := range t.httpHeaders {
		for _, value := range values {
			httpReq.Header.Add(key, value)
		}
	}

	// Add session ID if available
	if sessionID := t.getSessionID(); sessionID != "" {
		httpReq.Header.Set(httputil.SessionIDHeader, sessionID) // Use correct MCP protocol header: Mcp-Session-Id.
	}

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

// terminateSession terminates the session
func (t *streamableHTTPClientTransport) terminateSession(ctx context.Context) error {
	// Create HTTP DELETE request
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodDelete, t.serverURL.String(), nil)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrHTTPRequestCreation, err)
	}
	if len(t.path) != 0 {
		httpReq.URL.Path = t.path
	}

	// Set session ID header
	sessionID := t.getSessionID()
	if sessionID != "" {
		httpReq.Header.Set(httputil.SessionIDHeader, sessionID)
	} else {
		return fmt.Errorf("no active session")
	}

	// Add custom headers
	for key, values := range t.httpHeaders {
		for _, value := range values {
			httpReq.Header.Add(key, value)
		}
	}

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

	// Check status code
	if httpResp.StatusCode == http.StatusMethodNotAllowed {
		return fmt.Errorf("server does not support client session termination")
	} else if httpResp.StatusCode != http.StatusOK {
		return fmt.Errorf("session termination failed, status code: %d", httpResp.StatusCode)
	}

	// Session successfully terminated, clear session ID
	t.setSessionID("")

	return nil
}

// isStatelessMode returns whether the client is in stateless mode
//
// The client automatically detects if the server is in stateless mode: when no session ID
// is provided in the initialize response, the client automatically sets itself to stateless
// mode and disables GET SSE connections.
//
// If it returns true, the client is currently running in stateless mode and will not include
// a session ID in requests or attempt to establish GET SSE connections.
func (t *streamableHTTPClientTransport) isStatelessMode() bool {
	return t.stateStateless() || (t.client != nil && t.client.usesStatelessProtocol())
}

// sendRequestWithStream sends a request with streaming options
func (t *streamableHTTPClientTransport) sendRequestWithStream(
	ctx context.Context,
	req *JSONRPCRequest,
	options *streamOptions,
) (*json.RawMessage, error) {
	return t.send(ctx, req, options)
}

// establishGetSSEConnection attempts to establish a GET SSE connection if enabled
func (t *streamableHTTPClientTransport) establishGetSSEConnection(ctx context.Context) {
	if !t.sseEnabled() {
		t.logger.Debug("GET SSE is not enabled, will not establish GET SSE connection")
		return
	}

	if t.getSessionID() == "" {
		t.logger.Debug("Session ID is empty, cannot establish GET SSE connection")
		return
	}

	t.establishGetSSE(ctx)
}
