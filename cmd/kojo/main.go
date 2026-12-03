// Command kojo is kōjō: the server, the egress proxy and the CLI in one
// binary.
package main

import (
	"os"

	"github.com/xavidop/kojo/internal/cli"
)

func main() {
	os.Exit(cli.Main(os.Args[1:], os.Stdout, os.Stderr))
}
