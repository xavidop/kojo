// Command fakeagent stands in, in tests, for the programs kōjō runs inside a
// sandbox. Its first argument is the mode:
//
//	fakeagent mcp-server   a stdio MCP server with the tools echo, env, fail, exit and cwd
//	fakeagent cli          a coding-agent CLI that follows a script (cli.go)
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

const modes = "mcp-server, cli"

// run starts the mode args[0] names and returns the exit code: 0 ok, 1
// failed, 2 usage; the cli mode returns the one its script gives.
func run(ctx context.Context, args []string, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, "usage: fakeagent <mode>; modes: "+modes)
		return 2
	}
	var err error
	switch args[0] {
	case "mcp-server":
		err = serveMCP(ctx)
	case "cli":
		return runCLI(ctx, args[1:], os.Stdin, os.Stdout, stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "fakeagent: unknown mode %q; modes: %s\n", args[0], modes)
		return 2
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "fakeagent:", err)
		return 1
	}
	return 0
}
