package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
)

// cli runs the docker command line client. The driver uses the CLI and not
// the Docker SDK so kojo carries no Docker dependency for a driver that is
// for development only.
type cli struct {
	bin string
}

// cliError is a docker command that exited non-zero.
type cliError struct {
	verb   string
	code   int
	stderr string
}

func (e *cliError) Error() string {
	msg := strings.TrimSpace(e.stderr)
	if msg == "" {
		msg = fmt.Sprintf("exit status %d", e.code)
	}
	return fmt.Sprintf("docker %s: %s", e.verb, msg)
}

// notFound reports whether docker said the object does not exist.
func (e *cliError) notFound() bool {
	s := strings.ToLower(e.stderr)
	return strings.Contains(s, "no such container") || strings.Contains(s, "no such object") ||
		strings.Contains(s, "no such volume") || strings.Contains(s, "no such network") ||
		(strings.Contains(s, "network") && strings.Contains(s, "not found"))
}

func isNotFound(err error) bool {
	var ce *cliError
	return errors.As(err, &ce) && ce.notFound()
}

func isConflict(err error) bool {
	var ce *cliError
	if !errors.As(err, &ce) {
		return false
	}
	s := strings.ToLower(ce.stderr)
	return strings.Contains(s, "already in use") || strings.Contains(s, "already exists")
}

// run executes docker with args and returns its standard output, trimmed.
func (c cli) run(ctx context.Context, args ...string) (string, error) {
	return c.runIn(ctx, nil, args...)
}

// runIn is run with data on the command's standard input.
func (c cli) runIn(ctx context.Context, stdin io.Reader, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, c.bin, args...)
	cmd.Stdin = stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err == nil {
		return strings.TrimSpace(stdout.String()), nil
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return strings.TrimSpace(stdout.String()), &cliError{verb: verbOf(args), code: exit.ExitCode(), stderr: stderr.String()}
	}
	return "", fmt.Errorf("docker %s: %w", verbOf(args), err)
}

// verbOf names a docker invocation in an error without repeating all of its
// arguments, which may be long and are never needed to tell what failed.
func verbOf(args []string) string {
	var words []string
	for _, a := range args {
		if strings.HasPrefix(a, "-") || len(words) == 2 {
			break
		}
		words = append(words, a)
	}
	return strings.Join(words, " ")
}
