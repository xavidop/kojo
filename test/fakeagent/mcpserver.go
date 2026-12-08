package main

import (
	"context"
	"errors"
	"io"
	"os"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type echoArgs struct {
	Text string `json:"text"`
}

type envArgs struct {
	Name string `json:"name"`
}

type noArgs struct{}

// exitDelay is how long the exit tool leaves its answer to be written
// before the process ends.
const exitDelay = 200 * time.Millisecond

// newMCPServer is the mcp-server mode's server:
//   - echo{text} returns the text;
//   - env{name} returns the value of an environment variable (empty when it
//     is not set), with a key that is not a placeholder replaced by its
//     variable's name;
//   - fail returns a result with isError;
//   - exit answers, then calls exit: the server going away between two
//     calls;
//   - cwd returns the process's working directory.
func newMCPServer(exit func()) *sdk.Server {
	s := sdk.NewServer(&sdk.Implementation{Name: "fakeagent", Version: "1"}, nil)
	sdk.AddTool(s, &sdk.Tool{Name: "echo", Description: "Returns the text it is given."},
		func(_ context.Context, _ *sdk.CallToolRequest, in echoArgs) (*sdk.CallToolResult, any, error) {
			return text(in.Text, false), nil, nil
		})
	sdk.AddTool(s, &sdk.Tool{Name: "env", Description: "Returns the value of an environment variable."},
		func(_ context.Context, _ *sdk.CallToolRequest, in envArgs) (*sdk.CallToolResult, any, error) {
			// Scrubbed like the log: the answer goes into a session's
			// steps, and a key in this process's environment (a
			// developer's own) must not.
			return text(scrub(os.Getenv(in.Name)), false), nil, nil
		})
	sdk.AddTool(s, &sdk.Tool{Name: "fail", Description: "Always fails."},
		func(context.Context, *sdk.CallToolRequest, noArgs) (*sdk.CallToolResult, any, error) {
			return text("failed on purpose", true), nil, nil
		})
	sdk.AddTool(s, &sdk.Tool{Name: "exit", Description: "Answers, then ends the server."},
		func(context.Context, *sdk.CallToolRequest, noArgs) (*sdk.CallToolResult, any, error) {
			go exit()
			return text("bye", false), nil, nil
		})
	sdk.AddTool(s, &sdk.Tool{Name: "cwd", Description: "Returns the working directory."},
		func(context.Context, *sdk.CallToolRequest, noArgs) (*sdk.CallToolResult, any, error) {
			dir, err := os.Getwd()
			if err != nil {
				return text(err.Error(), true), nil, nil
			}
			return text(dir, false), nil, nil
		})
	return s
}

func text(s string, isError bool) *sdk.CallToolResult {
	return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: s}}, IsError: isError}
}

// serveMCP serves newMCPServer on stdin and stdout until stdin ends.
func serveMCP(ctx context.Context) error {
	err := newMCPServer(func() {
		time.Sleep(exitDelay)
		os.Exit(0)
	}).Run(ctx, &sdk.StdioTransport{})
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}
