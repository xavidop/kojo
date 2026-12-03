package sbx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os/exec"
	"time"

	"github.com/xavidop/kojo/internal/sandbox"
)

// Command is one invocation of the sbx CLI.
type Command struct {
	// Args are the arguments after the binary.
	Args []string
	// Stdin, Stdout and Stderr are attached when set.
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

// Runner runs sbx commands. The driver only talks to sbx through it, so tests
// swap in a fake that records the command lines.
type Runner interface {
	// Run waits for the command and returns its exit code. An error means
	// the command could not be started or ctx ended; a non-zero exit code is
	// not an error.
	Run(ctx context.Context, cmd Command) (exitCode int, err error)
}

// execRunner runs the sbx binary as a child process.
type execRunner struct {
	binary string
}

// NewExecRunner returns the Runner that runs binary ("sbx" when empty) as a
// child process.
func NewExecRunner(binary string) Runner {
	if binary == "" {
		binary = "sbx"
	}
	return execRunner{binary: binary}
}

// Run starts the binary, waits for it and maps a missing binary to
// sandbox.ErrUnavailable.
func (r execRunner) Run(ctx context.Context, c Command) (int, error) {
	cmd := exec.CommandContext(ctx, r.binary, c.Args...)
	cmd.Stdin = c.Stdin
	cmd.Stdout = c.Stdout
	cmd.Stderr = c.Stderr
	// When ctx ends the CLI is killed, but a child it left behind could keep
	// the output pipes open. Do not wait for those.
	cmd.WaitDelay = 2 * time.Second

	err := cmd.Run()
	if err == nil {
		return 0, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return -1, ctxErr
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), nil
	}
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
		return -1, fmt.Errorf("%w: %s binary not found: %w", sandbox.ErrUnavailable, r.binary, err)
	}
	return -1, fmt.Errorf("sbx: run %s: %w", r.binary, err)
}
