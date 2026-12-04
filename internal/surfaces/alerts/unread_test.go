package alerts_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/xavidop/kojo/internal/surfaces/alerts"
)

type statusErr struct{ status int }

func (e statusErr) Error() string {
	return fmt.Sprintf("HTTP %d: token sk_live_1 for ops@acme.example", e.status)
}
func (e statusErr) HTTPStatus() int { return e.status }

// Unread names a category and a status, never the error's own words.
func TestUnread(t *testing.T) {
	for err, want := range map[error]string{
		fmt.Errorf("datadog: %w", statusErr{502}):                                      "issue could not be read: HTTP 502",
		fmt.Errorf("datadog: %w", context.DeadlineExceeded):                            "issue could not be read: timed out",
		&net.OpError{Op: "dial", Err: errors.New("connection refused")}:                "issue could not be read: the API could not be reached",
		errors.New("datadog: unexpected end of JSON input, token sk_live_1"):           "issue could not be read",
		fmt.Errorf("datadog: the answer is about sk_live_1: %w", alerts.ErrOtherIssue): "issue could not be read: the API answered about another issue",
	} {
		got := alerts.Unread(err)
		assert.Equal(t, want, got)
		assert.NotContains(t, got, "sk_live")
	}
}
