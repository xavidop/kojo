package main

import (
	"context"
	"errors"
	"io"
	"os"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type echoArgs struct {
	Text string `json:"text"`
}

type envArgs struct {
	Name string `json:"name"`
}

type noArgs struct{}

// newMCPServer is the mcp-server mode's server:
//   - echo{text} returns the text;
//   - env{name} returns the value of an environment variable (empty when it
//     is not set);
//   - fail returns a result with isError.
func newMCPServer() *sdk.Server {
	s := sdk.NewServer(&sdk.Implementation{Name: "fakeagent", Version: "1"}, nil)
	sdk.AddTool(s, &sdk.Tool{Name: "echo", Description: "Returns the text it is given."},
		func(_ context.Context, _ *sdk.CallToolRequest, in echoArgs) (*sdk.CallToolResult, any, error) {
			return text(in.Text, false), nil, nil
		})
	sdk.AddTool(s, &sdk.Tool{Name: "env", Description: "Returns the value of an environment variable."},
		func(_ context.Context, _ *sdk.CallToolRequest, in envArgs) (*sdk.CallToolResult, any, error) {
			return text(os.Getenv(in.Name), false), nil, nil
		})
	sdk.AddTool(s, &sdk.Tool{Name: "fail", Description: "Always fails."},
		func(context.Context, *sdk.CallToolRequest, noArgs) (*sdk.CallToolResult, any, error) {
			return text("failed on purpose", true), nil, nil
		})
	return s
}

func text(s string, isError bool) *sdk.CallToolResult {
	return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: s}}, IsError: isError}
}

// serveMCP serves newMCPServer on stdin and stdout until stdin ends.
func serveMCP(ctx context.Context) error {
	err := newMCPServer().Run(ctx, &sdk.StdioTransport{})
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}
