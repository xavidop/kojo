// Command fakeagent stands in, in tests, for the programs kōjō runs inside a
// sandbox. Its first argument is the mode:
//
//	fakeagent mcp-server   a stdio MCP server with the tools echo, env, fail, exit and cwd
package main

import (
	"context"
	"fmt"
	"io"
	"os"
)

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Stderr))
}

// run starts the mode args[0] names and returns the exit code: 0 ok, 1
// failed, 2 usage.
func run(ctx context.Context, args []string, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, "usage: fakeagent <mode>; modes: mcp-server")
		return 2
	}
	var err error
	switch args[0] {
	case "mcp-server":
		err = serveMCP(ctx)
	default:
		_, _ = fmt.Fprintf(stderr, "fakeagent: unknown mode %q; modes: mcp-server\n", args[0])
		return 2
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "fakeagent:", err)
		return 1
	}
	return 0
}
