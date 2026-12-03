//go:build !unix

package fake

import (
	"os"
	"os/exec"
)

// ownProcessGroup is a no-op where process groups do not exist: a timeout
// kills the command itself, and its children may outlive it.
func ownProcessGroup(*exec.Cmd) {}

// exitCode reports a command's exit code.
func exitCode(ps *os.ProcessState) int {
	if ps == nil {
		return -1
	}
	return ps.ExitCode()
}
