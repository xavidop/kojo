package alertstest_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/surfaces/alerts"
	"github.com/xavidop/kojo/internal/surfaces/alerts/alertstest"
)

func TestFake(t *testing.T) {
	ctx := context.Background()
	f := alertstest.New("sentry")
	assert.Equal(t, "sentry", f.Name())
	require.NoError(t, f.Check(ctx))

	body, err := json.Marshal([]alerts.Alert{{Source: "sentry", IssueID: "42", Project: "adder", Title: "TypeError: x"}})
	require.NoError(t, err)
	r := httptest.NewRequest(http.MethodPost, "/webhooks/sentry", bytes.NewReader(body))
	_, err = f.ParseWebhook(r, body)
	require.ErrorIs(t, err, alerts.ErrBadSignature, "an unsigned delivery is refused")

	r.Header.Set(alertstest.SignatureHeader, f.Sign(body))
	r.Header.Set(alertstest.DeliveryHeader, "d-1")
	d, err := f.ParseWebhook(r, body)
	require.NoError(t, err)
	require.Len(t, d.Alerts, 1)
	assert.Equal(t, "42", d.Alerts[0].IssueID)
	assert.Equal(t, "d-1", d.DeliveryID)

	empty := []byte("[]")
	r = httptest.NewRequest(http.MethodPost, "/webhooks/sentry", bytes.NewReader(empty))
	r.Header.Set(alertstest.SignatureHeader, f.Sign(empty))
	_, err = f.ParseWebhook(r, empty)
	require.ErrorIs(t, err, alerts.ErrIgnored, "a delivery without alerts has nothing for kōjō")

	// Enrich copies what the fake's issue holds, and leaves the rest.
	seen := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	f.Issues = map[string]alerts.Alert{"42": {ShortID: "ADDER-1", URL: "https://sentry.test/issues/42/", Status: "unresolved", Count: 150,
		Users: 12, FirstSeen: seen, LastSeen: seen.Add(time.Hour)}}
	a := d.Alerts[0]
	require.NoError(t, f.Enrich(ctx, &a))
	assert.Equal(t, "ADDER-1", a.ShortID)
	assert.Equal(t, 150, a.Count)
	assert.Equal(t, 12, a.Users)
	assert.Equal(t, "unresolved", a.Status)
	assert.True(t, seen.Equal(a.FirstSeen))
	assert.Equal(t, "TypeError: x", a.Title, "what the issue does not hold is kept")
	assert.Equal(t, 1, f.Enriched())

	unknown := alerts.Alert{IssueID: "7"}
	require.Error(t, f.Enrich(ctx, &unknown), "an issue the fake does not hold is an error, as a 404 would be")

	f.EnrichErr = errors.New("sentry is down")
	require.ErrorContains(t, f.Enrich(ctx, &a), "sentry is down")
}

// Hold keeps Enrich waiting until it is closed or the context ends.
func TestFakeHold(t *testing.T) {
	f := alertstest.New("sentry")
	f.Issues = map[string]alerts.Alert{"42": {Status: "unresolved"}}
	f.Hold = make(chan struct{})
	done := make(chan error, 1)
	go func() {
		a := alerts.Alert{IssueID: "42"}
		done <- f.Enrich(context.Background(), &a)
	}()
	select {
	case err := <-done:
		t.Fatalf("Enrich returned while held: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(f.Hold)
	require.NoError(t, <-done)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f.Hold = make(chan struct{})
	a := alerts.Alert{IssueID: "42"}
	require.ErrorIs(t, f.Enrich(ctx, &a), context.Canceled)
}
