package alerts

import (
	"context"
	"errors"
	"fmt"
	"net"
)

// StatusError is an error of a source's API that carries the HTTP status
// the API answered with.
type StatusError interface {
	error
	HTTPStatus() int
}

// Unread says why an alert's issue could not be read, for the audit log,
// which every viewer of the dashboard reads: a fixed category, and the
// HTTP status when the API answered. The error's own text is left out: it
// may quote the API's answer, which can hold anything (a token, an
// address). The server log keeps the whole error.
func Unread(err error) string {
	const prefix = "issue could not be read"
	var se StatusError
	var ne net.Error
	switch {
	case errors.As(err, &se):
		return fmt.Sprintf("%s: HTTP %d", prefix, se.HTTPStatus())
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return prefix + ": timed out"
	case errors.As(err, &ne):
		return prefix + ": the API could not be reached"
	}
	return prefix
}
