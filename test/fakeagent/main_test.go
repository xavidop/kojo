package main

import (
	"bytes"
	"context"
	"os"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUnknownModeIsAUsageError(t *testing.T) {
	var stderr bytes.Buffer
	assert.Equal(t, 2, run(context.Background(), []string{"nope"}, &stderr))
	assert.Contains(t, stderr.String(), `unknown mode "nope"`)
	stderr.Reset()
	assert.Equal(t, 2, run(context.Background(), nil, &stderr))
	assert.Contains(t, stderr.String(), "usage")
}

func TestMCPServerTools(t *testing.T) {
	t.Setenv("FAKEAGENT_TEST", "kojo-placeholder-x")
	ctx := context.Background()
	st, ct := sdk.NewInMemoryTransports()
	exited := make(chan struct{})
	ss, err := newMCPServer(func() { close(exited) }).Connect(ctx, st, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, ct, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close() })

	call := func(name string, args map[string]any) *sdk.CallToolResult {
		t.Helper()
		res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: name, Arguments: args})
		require.NoError(t, err)
		require.Len(t, res.Content, 1)
		return res
	}
	res := call("echo", map[string]any{"text": "hi"})
	assert.Equal(t, "hi", res.Content[0].(*sdk.TextContent).Text)
	assert.False(t, res.IsError)

	res = call("env", map[string]any{"name": "FAKEAGENT_TEST"})
	assert.Equal(t, "kojo-placeholder-x", res.Content[0].(*sdk.TextContent).Text)

	res = call("fail", nil)
	assert.True(t, res.IsError)

	res = call("cwd", nil)
	wd, err := os.Getwd()
	require.NoError(t, err)
	assert.Equal(t, wd, res.Content[0].(*sdk.TextContent).Text)

	res = call("exit", nil)
	assert.Equal(t, "bye", res.Content[0].(*sdk.TextContent).Text)
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("exit did not end the server")
	}
}
