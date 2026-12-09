package mcpclient

import (
	"context"
	"fmt"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/xavidop/kojo/internal/sandbox"
)

// DialSandbox starts an MCP server with command in the sandbox, over a
// server pipe in dir (OpenServerPipe), and connects to it. env is the
// server's extra environment: placeholders, never secrets. Of the options,
// Timeout (the start, each call and each write) and MaxResult apply. The
// server runs until Close, which also ends its Exec and removes the FIFO.
func DialSandbox(ctx context.Context, sb sandbox.Sandbox, dir string, command []string, env map[string]string, o Options) (*Client, error) {
	o = o.withDefaults()
	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()
	p, err := OpenServerPipe(ctx, sb, dir, command, env)
	if err != nil {
		return nil, err
	}
	p.SetWriteTimeout(o.Timeout)
	cs, err := sdk.NewClient(clientImplementation, nil).Connect(ctx, p.Transport(), nil)
	if err != nil {
		_ = p.Close()
		return nil, fmt.Errorf("mcp connect: %w", err)
	}
	return &Client{session: cs, pipe: p, timeout: o.Timeout, maxResult: o.MaxResult, redact: o.Redact}, nil
}
