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

// Transient is what may pass if the delivery is sent again: the API's
// own trouble, a timeout, no connection. Not a refusal, not an answer.
func TestTransient(t *testing.T) {
	for err, want := range map[error]bool{
		fmt.Errorf("datadog: %w", statusErr{500}):                       true,
		fmt.Errorf("datadog: %w", statusErr{503}):                       true,
		fmt.Errorf("datadog: %w", statusErr{429}):                       true,
		fmt.Errorf("datadog: %w", statusErr{408}):                       true,
		fmt.Errorf("datadog: %w", context.DeadlineExceeded):             true,
		fmt.Errorf("datadog: %w", context.Canceled):                     true,
		&net.OpError{Op: "dial", Err: errors.New("connection refused")}: true,
		fmt.Errorf("datadog: %w", statusErr{302}):                       false,
		fmt.Errorf("datadog: %w", statusErr{401}):                       false,
		fmt.Errorf("datadog: %w", statusErr{403}):                       false,
		fmt.Errorf("datadog: %w", statusErr{404}):                       false,
		fmt.Errorf("datadog: %w", alerts.ErrOtherIssue):                 false,
		fmt.Errorf("%w: another service", alerts.ErrIgnored):            false,
		errors.New("datadog: unexpected end of JSON input"):             false,
	} {
		assert.Equal(t, want, alerts.Transient(err), err.Error())
	}
	assert.False(t, alerts.Transient(nil))
}
