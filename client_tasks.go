// Tencent is pleased to support the open source community by making trpc-mcp-go available.
//
// Copyright (C) 2025 Tencent. All rights reserved.
//
// trpc-mcp-go is licensed under the Apache License Version 2.0.

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	mcperrors "trpc.group/trpc-go/trpc-mcp-go/internal/errors"
)

const tasksExtension = "io.modelcontextprotocol/tasks"

type taskRequestKey struct{}

// WithTasks enables experimental SEP-2663 task polling for CallTool. It preserves
// the Connector interface and is disabled by default. The endpoint must support
// the selected protocol and the Tasks extension. For stateless Streamable HTTP,
// also select WithProtocolVersion(ProtocolVersion_2026_07_28). Calls should have a
// context deadline. Cancellation or Close stops waiting, not remote execution.
func WithTasks(enabled bool) ClientOption {
	return func(c *Client) { c.tasksEnabled = enabled }
}

// TasksEnabled reports whether CallTool may wait for a task. Adapters can use
// this capability to apply an overall task deadline across connection recovery
// without changing the timeout policy for ordinary clients.
func (c *Client) TasksEnabled() bool { return c.tasksEnabled }

func (c *Client) openTaskCalls() {
	if !c.tasksEnabled {
		return
	}
	c.taskCallsMu.Lock()
	defer c.taskCallsMu.Unlock()
	c.taskCalls = make(map[uint64]context.CancelFunc)
}

func (c *Client) taskCallsOpen() bool {
	c.taskCallsMu.Lock()
	defer c.taskCallsMu.Unlock()
	return c.taskCalls != nil
}

func (c *Client) beginTaskCall(ctx context.Context) (context.Context, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, taskRequestError(ctx, err)
	}
	c.taskCallsMu.Lock()
	defer c.taskCallsMu.Unlock()
	if !c.tasksEnabled || c.taskCalls == nil {
		return nil, nil, mcperrors.ErrNotInitialized
	}
	ctx, cancel := context.WithCancel(ctx)
	c.nextTaskCall++
	id := c.nextTaskCall
	c.taskCalls[id] = cancel
	return ctx, func() {
		cancel()
		c.taskCallsMu.Lock()
		delete(c.taskCalls, id)
		c.taskCallsMu.Unlock()
	}, nil
}

func (c *Client) closeTaskCalls() {
	if !c.tasksEnabled {
		return
	}
	c.taskCallsMu.Lock()
	defer c.taskCallsMu.Unlock()
	for _, cancel := range c.taskCalls {
		cancel()
	}
	c.taskCalls = nil
}

// TaskError preserves the handle of an interrupted tool task. TaskID is empty
// when submission may have succeeded but no handle was received. Neither case
// permits replaying the original tool. ResumeToolTask may resume a nonempty
// handle on the same endpoint under the same authorization identity.
// Legacy servers may additionally bind handles to the original session.
// Status and InputRequests are snapshots and are empty when unavailable.
type TaskError struct {
	ID            string
	Status        string
	InputRequests map[string]json.RawMessage
	Cause         error
}

// Error describes the interrupted task and its cause.
func (e *TaskError) Error() string {
	return fmt.Sprintf("tool task %q (%s): %v", e.ID, e.Status, e.Cause)
}

// Unwrap returns the underlying failure, including context cancellation.
func (e *TaskError) Unwrap() error { return e.Cause }

// TaskID returns the task handle, or an empty string for an unknown submission outcome.
func (e *TaskError) TaskID() string { return e.ID }

// ToolCallReplaySafe reports whether the original tools/call can be replayed.
func (e *TaskError) ToolCallReplaySafe() bool { return false }

// TaskRPCError retains a failed task's JSON-RPC error code and data.
type TaskRPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// Error describes the task's JSON-RPC failure.
func (e *TaskRPCError) Error() string { return fmt.Sprintf("task rpc error %d: %s", e.Code, e.Message) }

type taskState struct {
	ResultType   string                     `json:"resultType"`
	ID           string                     `json:"taskId"`
	Status       string                     `json:"status"`
	PollInterval *int64                     `json:"pollIntervalMs"`
	Result       json.RawMessage            `json:"result"`
	Error        *TaskRPCError              `json:"error"`
	Inputs       map[string]json.RawMessage `json:"inputRequests"`
}

func taskMeta() map[string]interface{} {
	return map[string]interface{}{"io.modelcontextprotocol/clientCapabilities": map[string]interface{}{
		"extensions": map[string]interface{}{tasksExtension: map[string]interface{}{}}}}
}

func (c *Client) callToolTask(ctx context.Context, req *CallToolRequest) (*CallToolResult, error) {
	if req == nil {
		return nil, fmt.Errorf("nil tool request")
	}
	params := map[string]interface{}{"name": req.Params.Name}
	if len(req.Params.Arguments) > 0 {
		params["arguments"] = req.Params.Arguments
	} else if c.sendEmptyToolArguments {
		params["arguments"] = map[string]interface{}{}
	}
	meta := taskMeta()
	if req.Params.Meta != nil && req.Params.Meta.ProgressToken != nil {
		meta["progressToken"] = req.Params.Meta.ProgressToken
	}
	params["_meta"] = meta
	// Suppress retries per request, without mutating shared transport configuration.
	submitCtx := context.WithValue(ctx, taskRequestKey{}, true)
	raw, err := c.taskRequest(submitCtx, MethodToolsCall, params)
	if err != nil {
		return nil, &TaskError{Cause: err}
	}
	var state taskState
	if err := json.Unmarshal(*raw, &state); err != nil {
		return nil, &TaskError{Cause: taskRequestError(ctx, err)}
	}
	switch state.ResultType {
	case "", "complete":
		result, err := parseCallToolResult(raw)
		if err != nil {
			return nil, &TaskError{Cause: taskRequestError(ctx, err)}
		}
		return result, nil
	case "task":
		if state.ID == "" {
			return nil, &TaskError{Cause: taskRequestError(ctx, errors.New("task response has no taskId"))}
		}
		// Creation returns Task, not DetailedTask: always retrieve terminal payloads.
		interval := state.PollInterval
		if state.Status != "working" {
			interval = nil
		}
		return c.pollToolTask(ctx, state.ID, interval)
	default:
		return nil, &TaskError{Cause: taskRequestError(ctx, fmt.Errorf("unsupported tool resultType %q", state.ResultType))}
	}
}

// ResumeToolTask waits for an existing tool task without invoking tools/call.
// The caller must bind taskID to the original endpoint and authorization identity.
// A legacy server may also require the original session; an expired or inaccessible
// task is returned as an error and never recreated by invoking the tool again.
// Input requests are returned in TaskError for explicit application handling;
// the SDK never fabricates approval or executes sampling requests automatically.
func (c *Client) ResumeToolTask(ctx context.Context, taskID string) (*CallToolResult, error) {
	if taskID == "" {
		return nil, errors.New("empty task id")
	}
	ctx, finish, err := c.beginTaskCall(ctx)
	if err != nil {
		return nil, &TaskError{ID: taskID, Cause: err}
	}
	defer finish()
	return c.pollToolTask(ctx, taskID, nil)
}

func (c *Client) pollToolTask(ctx context.Context, id string, interval *int64) (*CallToolResult, error) {
	// Resume polls immediately. Subsequent polls honor server pacing; zero is
	// clamped to prevent busy loops. The context also observes client closure.
	delay := time.Duration(0)
	if interval != nil {
		delay = taskPollDelay(interval)
	}
	for {
		if err := waitTask(ctx, delay); err != nil {
			return nil, &TaskError{ID: id, Cause: err}
		}
		raw, err := c.taskRequest(ctx, "tasks/get", map[string]interface{}{"taskId": id, "_meta": taskMeta()})
		if err != nil {
			return nil, &TaskError{ID: id, Cause: err}
		}
		var state taskState
		if err := json.Unmarshal(*raw, &state); err != nil {
			return nil, &TaskError{ID: id, Cause: taskRequestError(ctx, err)}
		}
		fail := func(err error) (*CallToolResult, error) {
			return nil, &TaskError{ID: id, Status: state.Status, InputRequests: state.Inputs, Cause: taskRequestError(ctx, err)}
		}
		if state.ID != id || state.ResultType != "complete" {
			return fail(errors.New("invalid task response identity or resultType"))
		}
		switch state.Status {
		case "completed":
			result, err := parseCallToolResult(&state.Result)
			if err != nil {
				return fail(err)
			}
			return result, nil
		case "failed":
			if state.Error == nil {
				return fail(errors.New("failed task has no rpc error"))
			}
			return fail(state.Error)
		case "cancelled":
			return fail(errors.New("remote task cancelled"))
		case "input_required":
			return fail(errors.New("task requires explicit application input"))
		case "working":
			delay = taskPollDelay(state.PollInterval)
		default:
			return fail(fmt.Errorf("invalid task status %q", state.Status))
		}
	}
}

func taskPollDelay(ms *int64) time.Duration {
	if ms == nil {
		return time.Second
	}
	if *ms <= 0 {
		return 10 * time.Millisecond
	}
	// Saturate rather than overflow a time.Duration into a tight loop.
	if *ms > int64((1<<63-1)/time.Millisecond) {
		return time.Duration(1<<63 - 1)
	}
	return time.Duration(*ms) * time.Millisecond
}
func waitTask(ctx context.Context, delay time.Duration) error {
	if err := ctx.Err(); err != nil {
		return taskRequestError(ctx, err)
	}
	if delay == 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return taskRequestError(ctx, ctx.Err())
	case <-timer.C:
		return nil
	}
}

// UpdateTask supplies application-approved input responses keyed by request ID.
// Responses must obey the server request schema. The caller owns authorization
// and deduplication, including after a lost acknowledgement. No automatic retry
// occurs. A successful acknowledgement does not imply task completion.
func (c *Client) UpdateTask(ctx context.Context, taskID string, responses map[string]interface{}) error {
	return c.taskAction(ctx, "tasks/update", taskID, map[string]interface{}{"inputResponses": responses})
}

// CancelTask requests remote cancellation. Success acknowledges the request only;
// use ResumeToolTask to observe terminal state. Cancelling a CallTool context
// does not call this method. Use a live, bounded context for explicit cleanup.
func (c *Client) CancelTask(ctx context.Context, taskID string) error {
	return c.taskAction(ctx, "tasks/cancel", taskID, map[string]interface{}{})
}
func (c *Client) taskAction(ctx context.Context, method, id string, params map[string]interface{}) error {
	if id == "" {
		return errors.New("task action requires an initialized, tasks-enabled client and task id")
	}
	ctx, finish, err := c.beginTaskCall(ctx)
	if err != nil {
		return &TaskError{ID: id, Cause: err}
	}
	defer finish()
	params["taskId"], params["_meta"] = id, taskMeta()
	raw, err := c.taskRequest(context.WithValue(ctx, taskRequestKey{}, true), method, params)
	if err != nil {
		return &TaskError{ID: id, Cause: err}
	}
	var ack struct {
		ResultType string `json:"resultType"`
	}
	if err := json.Unmarshal(*raw, &ack); err != nil {
		return &TaskError{ID: id, Cause: taskRequestError(ctx, err)}
	}
	if ack.ResultType != "complete" {
		return &TaskError{ID: id, Cause: taskRequestError(ctx, errors.New("invalid task acknowledgement"))}
	}
	return nil
}
func (c *Client) taskRequest(ctx context.Context, method string, params map[string]interface{}) (*json.RawMessage, error) {
	response, err := c.transport.sendRequest(ctx, newJSONRPCRequest(c.requestID.Add(1), method, params))
	if err != nil {
		return nil, taskRequestError(ctx, err)
	}
	if len(response.Error) != 0 {
		var rpcErr TaskRPCError
		if err := json.Unmarshal(response.Error, &rpcErr); err != nil {
			return nil, taskRequestError(ctx, response.httpStatus.wrap(err))
		}
		return nil, taskRequestError(ctx, response.httpStatus.wrap(&rpcErr))
	}
	return &response.Result, nil
}

func taskRequestError(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
		err = errors.Join(err, ctxErr)
	}
	if cause := context.Cause(ctx); cause != nil && !errors.Is(err, cause) {
		err = errors.Join(err, cause)
	}
	return err
}
