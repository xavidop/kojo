// Package trackertest is an in-memory issue tracker for the core's tests,
// as forgetest is for forges.
package trackertest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/xavidop/kojo/internal/surfaces/tracker"
)

// SignatureHeader carries a delivery's signature: the hex HMAC-SHA256 of
// the body under the fake's secret.
const SignatureHeader = "X-Fake-Signature"

// Posted is a comment kōjō posted.
type Posted struct {
	TicketID string
	Text     string
}

// Moved is a status change kōjō made.
type Moved struct {
	TicketID string
	Stage    tracker.Stage
	Status   string
}

// Fake is an in-memory tracker. Its webhook body is a JSON list of
// tracker.Event, signed with Secret.
type Fake struct {
	name   string
	Secret string
	// Statuses are the status names Move uses per stage. Empty means no
	// move, as in kojo.yaml.
	Statuses map[tracker.Stage]string

	mu      sync.Mutex
	tickets map[string]*tracker.Ticket
	posted  []Posted
	moved   []Moved
	next    int
}

// New returns an empty fake named name (linear, jira or asana).
func New(name string) *Fake {
	return &Fake{name: name, Secret: "fake-secret", tickets: map[string]*tracker.Ticket{}}
}

var _ tracker.Tracker = (*Fake)(nil)

// Name implements tracker.Tracker.
func (f *Fake) Name() string { return f.name }

// AddTicket stores a ticket and returns its ID. A ticket without an ID gets
// one; without a URL, one on tracker.test.
func (f *Fake) AddTicket(t tracker.Ticket) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next++
	if t.ID == "" {
		t.ID = fmt.Sprintf("t%d", f.next)
	}
	if t.URL == "" {
		t.URL = "https://tracker.test/" + f.name + "/" + t.ID
	}
	t.Tracker = f.name
	f.tickets[t.ID] = &t
	return t.ID
}

// ParseWebhook implements tracker.Tracker.
func (f *Fake) ParseWebhook(r *http.Request, body []byte) (*tracker.Delivery, error) {
	if !tracker.ValidHMAC(f.Secret, body, r.Header.Get(SignatureHeader)) {
		return nil, tracker.ErrBadSignature
	}
	var evs []tracker.Event
	if err := json.Unmarshal(body, &evs); err != nil {
		return nil, err
	}
	if len(evs) == 0 {
		return nil, tracker.ErrIgnored
	}
	return &tracker.Delivery{Events: evs}, nil
}

// GetTicket implements tracker.Tracker.
func (f *Fake) GetTicket(_ context.Context, id string) (*tracker.Ticket, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.tickets[id]
	if !ok {
		return nil, tracker.ErrNotFound
	}
	c := *t
	c.Comments = append([]tracker.Comment(nil), t.Comments...)
	return &c, nil
}

// Comment implements tracker.Tracker: the comment is recorded, and added to
// the ticket as kōjō's.
func (f *Fake) Comment(_ context.Context, id, text string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.tickets[id]
	if !ok {
		return "", tracker.ErrNotFound
	}
	f.next++
	cid := fmt.Sprintf("c%d", f.next)
	t.Comments = append(t.Comments, tracker.Comment{ID: cid, Author: tracker.Person{ID: "kojo", Name: "kōjō"}, Body: text, CreatedAt: time.Now()})
	f.posted = append(f.posted, Posted{TicketID: id, Text: text})
	return t.URL + "#" + cid, nil
}

// Move implements tracker.Tracker.
func (f *Fake) Move(_ context.Context, id string, stage tracker.Stage) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	status := f.Statuses[stage]
	if status == "" {
		return nil
	}
	t, ok := f.tickets[id]
	if !ok {
		return tracker.ErrNotFound
	}
	if t.Status == status {
		return nil
	}
	t.Status = status
	f.moved = append(f.moved, Moved{TicketID: id, Stage: stage, Status: status})
	return nil
}

// Check implements tracker.Tracker.
func (f *Fake) Check(context.Context) error { return nil }

// Posted returns the comments kōjō posted, in order.
func (f *Fake) Posted() []Posted {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Posted(nil), f.posted...)
}

// Moved returns the status changes kōjō made, in order.
func (f *Fake) Moved() []Moved {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Moved(nil), f.moved...)
}

// Sign returns the signature header value of a delivery body.
func (f *Fake) Sign(body []byte) string { return tracker.SignHMAC(f.Secret, body) }
