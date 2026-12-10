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
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type lifecycleRequestHandler func(context.Context, *http.Request) (*http.Response, error)

func (h lifecycleRequestHandler) Handle(ctx context.Context, _ *http.Client, req *http.Request) (*http.Response, error) {
	return h(ctx, req)
}

func lifecycleResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func lifecycleInitializeResponse(id json.RawMessage, session string) *http.Response {
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-03-26","capabilities":{"tools":{}},"serverInfo":{"name":"test","version":"1"}}}`, id)
	response := lifecycleResponse(http.StatusOK, body)
	response.Header.Set("Mcp-Session-Id", session)
	return response
}

func lifecycleRequest(req *http.Request) (string, json.RawMessage, error) {
	var call struct {
		Method string
		ID     json.RawMessage
	}
	err := json.NewDecoder(req.Body).Decode(&call)
	return call.Method, call.ID, err
}

func awaitLifecycleValue[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the client or request handler")
		var zero T
		return zero
	}
}

func TestInitializeTimeoutOnlyCleansUpFailedSession(t *testing.T) {
	const failedID, newID = "failed-handshake", "retry-handshake"
	type authKey struct{}
	auth := context.WithValue(context.Background(), authKey{}, "test-token")
	deleteStarted := make(chan string, 1)
	finishDelete := make(chan struct{})
	deleteFinished := make(chan struct{})
	handler := lifecycleRequestHandler(func(ctx context.Context, req *http.Request) (*http.Response, error) {
		switch req.Method {
		case http.MethodDelete:
			if _, bounded := ctx.Deadline(); !bounded || ctx.Err() != nil || req.Header.Get("Authorization") != "test-token" {
				return nil, fmt.Errorf("DELETE did not inherit auth and its own deadline")
			}
			deleteStarted <- req.Header.Get("Mcp-Session-Id")
			defer close(deleteFinished)
			select {
			case <-finishDelete:
				return lifecycleResponse(http.StatusNoContent, ""), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		case http.MethodPost:
			method, id, err := lifecycleRequest(req)
			if err != nil {
				return nil, err
			}
			session := req.Header.Get("Mcp-Session-Id")
			if method == MethodInitialize {
				if session != "" {
					return nil, fmt.Errorf("initialize carried stale session %q", session)
				}
				if string(id) == "1" {
					return lifecycleInitializeResponse(id, failedID), nil
				}
				return lifecycleInitializeResponse(id, newID), nil
			}
			if session == failedID {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return lifecycleResponse(http.StatusAccepted, ""), nil
		default:
			return nil, fmt.Errorf("unexpected HTTP method: %s", req.Method)
		}
	})
	client, err := NewClient("http://localhost/mcp", Implementation{Name: "test", Version: "1"},
		WithHTTPReqHandler(handler), WithClientGetSSEEnabled(false),
		WithHTTPBeforeRequest(func(ctx context.Context, req *http.Request) error {
			if token, ok := ctx.Value(authKey{}).(string); ok {
				req.Header.Set("Authorization", token)
			}
			return nil
		}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	var releaseOnce sync.Once
	releaseDelete := func() { releaseOnce.Do(func() { close(finishDelete) }) }
	t.Cleanup(releaseDelete)
	ctx, cancel := context.WithTimeout(auth, 100*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := client.Initialize(ctx, nil)
		result <- err
	}()
	require.ErrorIs(t, awaitLifecycleValue(t, result), context.DeadlineExceeded)
	require.Equal(t, failedID, awaitLifecycleValue(t, deleteStarted))
	require.Empty(t, client.GetSessionID())
	_, err = client.Initialize(auth, nil)
	require.NoError(t, err)
	releaseDelete()
	awaitLifecycleValue(t, deleteFinished)
	require.Equal(t, newID, client.GetSessionID())
}

func TestStreamableLatePOSTDoesNotRestoreSessionAfterTermination(t *testing.T) {
	const session = "retired-session"
	getStarted := make(chan context.Context, 1)
	listStarted := make(chan struct{})
	releaseList := make(chan struct{})
	handler := lifecycleRequestHandler(func(ctx context.Context, req *http.Request) (*http.Response, error) {
		switch req.Method {
		case http.MethodGet:
			getStarted <- ctx
			<-ctx.Done()
			return nil, ctx.Err()
		case http.MethodDelete:
			return lifecycleResponse(http.StatusNoContent, ""), nil
		}
		method, id, err := lifecycleRequest(req)
		if err != nil {
			return nil, err
		}
		switch method {
		case MethodInitialize:
			return lifecycleInitializeResponse(id, session), nil
		case MethodToolsList:
			close(listStarted)
			select {
			case <-releaseList:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			data := fmt.Sprintf("id: retired-event\ndata: {\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"tools\":[]}}\n\n", id)
			response := lifecycleResponse(http.StatusOK, data)
			response.Header.Set("Content-Type", "text/event-stream")
			response.Header.Set("Mcp-Session-Id", session)
			return response, nil
		default:
			return lifecycleResponse(http.StatusAccepted, ""), nil
		}
	})
	client, err := NewClient("http://localhost/mcp", Implementation{Name: "test", Version: "1"},
		WithHTTPReqHandler(handler), WithClientGetSSEEnabled(true))
	require.NoError(t, err)
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err = client.Initialize(ctx, nil)
	require.NoError(t, err)
	getCtx := awaitLifecycleValue(t, getStarted)
	listDone := make(chan error, 1)
	go func() {
		_, err := client.ListToolsRaw(ctx, &ListToolsRequest{})
		listDone <- err
	}()
	awaitLifecycleValue(t, listStarted)
	require.NoError(t, client.TerminateSession(ctx))
	awaitLifecycleValue(t, getCtx.Done())
	close(releaseList)
	require.NoError(t, awaitLifecycleValue(t, listDone))
	require.Empty(t, client.GetSessionID())
	require.Empty(t, client.transport.(*streamableHTTPClientTransport).requestState().lastEventID)
}

func TestStreamableInitializeRegistersGetSSEBeforeClose(t *testing.T) {
	handler := lifecycleRequestHandler(func(ctx context.Context, req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		method, id, err := lifecycleRequest(req)
		if err != nil {
			return nil, err
		}
		if method == MethodInitialize {
			return lifecycleInitializeResponse(id, "open-session"), nil
		}
		return lifecycleResponse(http.StatusAccepted, ""), nil
	})
	client, err := NewClient("http://localhost/mcp", Implementation{Name: "test", Version: "1"},
		WithHTTPReqHandler(handler), WithClientGetSSEEnabled(true))
	require.NoError(t, err)
	defer client.Close()
	_, err = client.Initialize(context.Background(), nil)
	require.NoError(t, err)

	transport := client.transport.(*streamableHTTPClientTransport)
	transport.stateMutex.RLock()
	connection := transport.getSSEConn
	transport.stateMutex.RUnlock()
	require.NoError(t, client.Close())
	require.NotNil(t, connection, "Initialize returned before registering GET SSE cancellation")
	require.ErrorIs(t, connection.ctx.Err(), context.Canceled)
}

type lifecycleSSEBody struct {
	*io.PipeReader
	closed chan struct{}
}

func (b *lifecycleSSEBody) Close() error {
	err := b.PipeReader.Close()
	close(b.closed)
	return err
}

func TestLegacySSEInitializeDeadlineIncludesOpeningStream(t *testing.T) {
	for _, phase := range []string{"response headers", "endpoint event"} {
		t.Run(phase, func(t *testing.T) {
			reader, writer := io.Pipe()
			defer reader.Close()
			defer writer.Close()
			body := &lifecycleSSEBody{PipeReader: reader, closed: make(chan struct{})}
			getStarted := make(chan struct{})
			handler := lifecycleRequestHandler(func(ctx context.Context, req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet {
					return nil, fmt.Errorf("unexpected HTTP method: %s", req.Method)
				}
				close(getStarted)
				if phase == "response headers" {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       body,
				}, nil
			})
			client, err := NewSSEClient("http://localhost/sse", Implementation{Name: "test", Version: "1"},
				WithHTTPReqHandler(handler))
			require.NoError(t, err)
			t.Cleanup(func() { _ = client.Close() })
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			result := make(chan error, 1)
			go func() {
				_, err := client.Initialize(ctx, nil)
				result <- err
			}()
			awaitLifecycleValue(t, getStarted)
			require.ErrorIs(t, awaitLifecycleValue(t, result), context.DeadlineExceeded)
			if phase == "endpoint event" {
				awaitLifecycleValue(t, body.closed)
			}
		})
	}
}
