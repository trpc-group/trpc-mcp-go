// Tencent is pleased to support the open source community by making trpc-mcp-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-mcp-go is licensed under the Apache License Version 2.0.

package mcp

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestStdioTransportCloseAfterProcessExit(t *testing.T) {
	executable, err := os.Executable()
	require.NoError(t, err)
	transport := newStdioClientTransport(StdioServerParameters{
		Command: executable,
		Args:    []string{"-test.run=^TestStdioTransportExitHelper$"},
		Env:     map[string]string{"TRPC_MCP_STDIO_EXIT_HELPER": "1"},
	})
	require.NoError(t, transport.startProcess())
	t.Cleanup(func() { _ = transport.close() })

	select {
	case err := <-transport.done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("stdio server did not exit")
	}

	require.NoError(t, transport.close())
	require.NoError(t, transport.close())
}

func TestStdioTransportExitHelper(t *testing.T) {
	if os.Getenv("TRPC_MCP_STDIO_EXIT_HELPER") == "1" {
		os.Exit(0)
	}
}
