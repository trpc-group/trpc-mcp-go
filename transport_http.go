// Tencent is pleased to support the open source community by making trpc-mcp-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-mcp-go is licensed under the Apache License Version 2.0.

package mcp

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"trpc.group/trpc-go/trpc-mcp-go/internal/retry"
)

// HTTPReqHandler is a custom HTTP request handler interface. RPCMethodFromContext
// identifies the JSON-RPC method when one is available. Implementations must honor
// context cancellation and must not reconstruct or retry a body-bearing request
// whose GetBody is nil. The SDK clears GetBody for non-replayable task submissions
// and mutations, including after request hooks.
// Like http.Client.Do, Handle returns a response with an open body on success.
// If it returns both a response and an error, the handler must close the body.
type HTTPReqHandler interface {
	Handle(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error)
}

type rpcMethodContextKey struct{}

// RPCMethodFromContext returns the JSON-RPC method for an outbound MCP request
// or notification sent by either HTTP transport. The method is available on the
// context passed to HTTPReqHandler and on the HTTP request itself. It returns
// an empty string when the context carries no method.
func RPCMethodFromContext(ctx context.Context) string {
	method, _ := ctx.Value(rpcMethodContextKey{}).(string)
	return method
}

// HTTPReqHandlerOption defines options for HTTP request handler.
// The default implementation does not use these options, but custom
// implementations may use them for additional configuration.
type HTTPReqHandlerOption interface{}

// NewHTTPReqHandler returns a new default HTTP request handler.
// This can be replaced by custom implementations to customize HTTP request handling.
// It accepts an optional serviceName and additional options for extensibility.
// Note: The default implementation ignores both serviceName and options parameters,
// but custom implementations may use them for specific functionality.
var NewHTTPReqHandler = func(serviceName string, options ...HTTPReqHandlerOption) HTTPReqHandler {
	// The default implementation ignores serviceName and options.
	return NewDefaultHTTPReqHandler()
}

// defaultHTTPReqHandler is the default implementation of HTTPReqHandler
type defaultHTTPReqHandler struct{}

func (h *defaultHTTPReqHandler) Handle(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error) {
	return client.Do(req.WithContext(ctx))
}

// NewDefaultHTTPReqHandler creates a new default HTTP request handler
func NewDefaultHTTPReqHandler() HTTPReqHandler {
	return &defaultHTTPReqHandler{}
}

// Common errors
var (
	// ErrStreamingNotSupported is returned when the HTTP implementation doesn't support streaming
	ErrStreamingNotSupported = errors.New("streaming is not supported by the underlying HTTP implementation")

	// ErrMissingResultField is returned when a response is missing the required result field
	ErrMissingResultField = errors.New("response missing result field")

	// ErrInvalidRequestBody is returned when the request body cannot be parsed
	ErrInvalidRequestBody = errors.New("invalid request body")

	// ErrInvalidContentType is returned when the content type is not supported
	ErrInvalidContentType = errors.New("invalid content type")

	// ErrSessionNotFound is returned when a requested session cannot be found
	ErrSessionNotFound = errors.New("session not found")

	// ErrInvalidSessionID is returned when a session ID is invalid
	ErrInvalidSessionID = errors.New("invalid session ID")

	// ErrSessionExpired is returned when attempting to use an expired session
	ErrSessionExpired = errors.New("session expired")

	// ErrSSENotSupported is returned when SSE is not supported or enabled
	ErrSSENotSupported = errors.New("SSE not supported")

	// ErrInvalidEventFormat is returned when an SSE event has invalid format
	ErrInvalidEventFormat = errors.New("invalid SSE event format")

	// ErrResponseSerialization is returned when response serialization fails
	ErrResponseSerialization = errors.New("failed to serialize response")

	// ErrNotificationSerialization is returned when notification serialization fails
	ErrNotificationSerialization = errors.New("failed to serialize notification")

	// ErrRequestSerialization is returned when request serialization fails
	ErrRequestSerialization = errors.New("failed to serialize request")

	// ErrHTTPRequestCreation is returned when HTTP request creation fails
	ErrHTTPRequestCreation = errors.New("failed to create HTTP request")

	// ErrHTTPRequestFailed is returned when an HTTP request fails
	ErrHTTPRequestFailed = errors.New("HTTP request failed")

	// ErrResponseParsing is returned when response parsing fails
	ErrResponseParsing = errors.New("failed to parse response")

	// ErrInvalidResponseType is returned when response type is invalid
	ErrInvalidResponseType = errors.New("invalid response type")
)

// HTTPStatusError carries the status of an HTTP response rejected by the
// transport or returned alongside a handler error.
// Use errors.As to read the status and errors.Is or errors.As to inspect the cause.
type HTTPStatusError struct {
	// StatusCode is the status received from the HTTP server.
	StatusCode int
	// Method is the MCP request method, such as "tools/call" or "tasks/get".
	// It is empty for errors opening the legacy SSE connection.
	Method string
	cause  error
}

// Error describes the HTTP failure.
func (e *HTTPStatusError) Error() string {
	if e.cause != nil {
		return e.cause.Error()
	}
	return fmt.Sprintf("unexpected HTTP status %d", e.StatusCode)
}

// Unwrap returns the underlying transport or protocol error.
func (e *HTTPStatusError) Unwrap() error { return e.cause }

// HTTPStatus returns the status received from the HTTP server. Retry
// classification reads it instead of matching the error text.
func (e *HTTPStatusError) HTTPStatus() int { return e.StatusCode }

func httpRequestError(resp *http.Response, method string, err error) error {
	cause := fmt.Errorf("%w: %w", ErrHTTPRequestFailed, err)
	if resp == nil || resp.StatusCode == 0 {
		return cause
	}
	return &HTTPStatusError{StatusCode: resp.StatusCode, Method: method, cause: cause}
}

// rpcHTTPStatus records the transport metadata of a decoded JSON-RPC response.
type rpcHTTPStatus struct {
	code   int
	method string
}

func (s rpcHTTPStatus) wrap(err error) error {
	// 2xx responses succeeded at the HTTP layer. Their failures are protocol
	// errors and must not be reported as unexpected HTTP statuses.
	if s.code < http.StatusMultipleChoices {
		return err
	}
	return &HTTPStatusError{StatusCode: s.code, Method: s.method, cause: err}
}

// transport represents the interface for the communication transport layer
type transport interface {
	// Start the transport
	start(ctx context.Context) error

	// Send a request and wait for a response
	sendRequest(ctx context.Context, req *JSONRPCRequest) (*rpcResponse, error)

	// Send a notification (no response expected)
	sendNotification(ctx context.Context, notification *JSONRPCNotification) error

	// Send a response
	sendResponse(ctx context.Context, resp *JSONRPCResponse) error

	// Close the transport
	close() error

	// Set retry configuration for this transport
	setRetryConfig(config *retry.Config)
}

// httpTransport represents the interface for HTTP transport
type httpTransport interface {
	transport

	// Get the session ID
	getSessionID() string

	// Terminate the session
	terminateSession(ctx context.Context) error
}
