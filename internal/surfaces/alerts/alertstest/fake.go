// Package alertstest is an in-memory alert source for the core's and the
// app's tests, as trackertest is for issue trackers.
package alertstest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"

	"github.com/xavidop/kojo/internal/surfaces/alerts"
	"github.com/xavidop/kojo/internal/surfaces/tracker"
)

// SignatureHeader carries a delivery's signature: the hex HMAC-SHA256 of
// the body under the fake's secret.
const SignatureHeader = "X-Fake-Signature"

// DeliveryHeader carries a delivery's ID.
const DeliveryHeader = "X-Fake-Delivery"

// Fake is an in-memory alert source. Its webhook body is a JSON list of
// alerts.Alert, signed with Secret.
type Fake struct {
	name   string
	Secret string
	// Issues are what Enrich fills an alert in from, by issue ID: the
	// short ID, URL, status, counts and times of each. An alert whose
	// issue is not here fails to enrich, as a 404 would.
	Issues map[string]alerts.Alert
	// EnrichErr, when set, is what Enrich returns.
	EnrichErr error
	// Hold, when set, keeps Enrich waiting until it is closed or the
	// context ends: how a test holds the work behind a webhook.
	Hold chan struct{}
	// Panic, when set, is what Enrich panics with: how a test checks that
	// the work behind a webhook contains a panic.
	Panic string

	mu       sync.Mutex
	enriched int
}

// New returns a fake named name (sentry).
func New(name string) *Fake {
	return &Fake{name: name, Secret: "fake-secret"}
}

// idsOnly is a fake whose webhook, like Datadog's, carries no error.
type idsOnly struct{ *Fake }

func (idsOnly) IDsOnly() {}

// IDsOnly returns f as a source whose webhook carries IDs only
// (alerts.IDsOnly).
func IDsOnly(f *Fake) alerts.Source { return idsOnly{f} }

var _ alerts.Source = (*Fake)(nil)

// Name implements alerts.Source.
func (f *Fake) Name() string { return f.name }

// ParseWebhook implements alerts.Source.
func (f *Fake) ParseWebhook(r *http.Request, body []byte) (*alerts.Delivery, error) {
	if !tracker.ValidHMAC(f.Secret, body, r.Header.Get(SignatureHeader)) {
		return nil, alerts.ErrBadSignature
	}
	var list []alerts.Alert
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, alerts.ErrIgnored
	}
	return &alerts.Delivery{Alerts: list, DeliveryID: r.Header.Get(DeliveryHeader)}, nil
}

// Enrich implements alerts.Source.
func (f *Fake) Enrich(ctx context.Context, a *alerts.Alert) error {
	f.mu.Lock()
	f.enriched++
	hold, panicWith := f.Hold, f.Panic
	f.mu.Unlock()
	if panicWith != "" {
		panic(panicWith)
	}
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if f.EnrichErr != nil {
		return f.EnrichErr
	}
	is, ok := f.Issues[a.IssueID]
	if !ok {
		return fmt.Errorf("%s: issue %s: 404 Not Found", f.name, a.IssueID)
	}
	if is.ShortID != "" {
		a.ShortID = is.ShortID
	}
	if is.URL != "" {
		a.URL = is.URL
	}
	a.Status, a.Count, a.Users = is.Status, is.Count, is.Users
	a.FirstSeen, a.LastSeen = is.FirstSeen, is.LastSeen
	return nil
}

// Check implements alerts.Source.
func (f *Fake) Check(context.Context) error { return nil }

// Enriched is how many times Enrich was called.
func (f *Fake) Enriched() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.enriched
}

// Sign returns the signature header value of a delivery body.
func (f *Fake) Sign(body []byte) string { return tracker.SignHMAC(f.Secret, body) }
