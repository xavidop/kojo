package alerts

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
)

// ErrOtherIssue is returned by Enrich when the API answered about another
// issue than the alert's, or about none.
var ErrOtherIssue = errors.New("alerts: the API answered about another issue")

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
	case errors.Is(err, ErrOtherIssue):
		return prefix + ": the API answered about another issue"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return prefix + ": timed out"
	case errors.As(err, &ne):
		return prefix + ": the API could not be reached"
	}
	return prefix
}

// Transient reports whether reading an issue failed in a way that may pass
// by itself, so that the same delivery sent again may succeed: the API
// answered 5xx, 429 or 408, the call timed out or was cut off, or the API
// could not be reached. A refusal (401, 403, 404), an answer about another
// issue and an answer that does not parse are not transient.
func Transient(err error) bool {
	if err == nil {
		return false
	}
	var se StatusError
	if errors.As(err, &se) {
		s := se.HTTPStatus()
		return s >= 500 || s == http.StatusTooManyRequests || s == http.StatusRequestTimeout
	}
	var ne net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || errors.As(err, &ne)
}
