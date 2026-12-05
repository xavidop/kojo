// Package alerts is the interface every source of production alerts
// implements: an error tracker (Sentry) whose alert rule fires starts a
// session that reproduces and fixes the error on the repository the alert's
// project maps to.
//
// Everything an alert holds (the error message, the stack frames and their
// source lines, the release) comes from a running program, so anyone who can
// make that program fail controls it: the core puts it inside the untrusted
// fence, never into a model's instructions. An adapter copies only the fields
// below out of an event; who saw the error (user, IP address, request,
// cookies, breadcrumbs, contexts) is never read.
package alerts

import (
	"context"
	"errors"
	"net/http"
	"time"
)

// Errors a source returns for the cases the core and the app handle.
var (
	// ErrBadSignature is returned by ParseWebhook for a delivery whose
	// signature does not verify.
	ErrBadSignature = errors.New("alerts: webhook signature does not verify")
	// ErrIgnored is returned by ParseWebhook for a delivery kōjō has no use
	// for: another resource, another action, another organization.
	ErrIgnored = errors.New("alerts: event ignored")
)

// Frame is one frame of a stack trace.
type Frame struct {
	File     string `json:"file,omitempty"`
	Function string `json:"function,omitempty"`
	Module   string `json:"module,omitempty"`
	Line     int    `json:"line,omitempty"`
	// InApp is a frame of the application's own code, as the source's SDK
	// decided, not of a library.
	InApp bool `json:"in_app,omitempty"`
	// Context is the source around the line: the lines before it, the line,
	// and the lines after it.
	Context []string `json:"context,omitempty"`
	// ContextLine is the index in Context of the frame's own line, or -1
	// when Context does not hold it.
	ContextLine int `json:"context_line"`
}

// Exception is one exception of an event. An event of a chained error has
// several, the first one raised first.
type Exception struct {
	Type  string `json:"type,omitempty"`
	Value string `json:"value,omitempty"`
	// Frames are oldest first, as the sources send them: the frame that
	// raised is the last one.
	Frames []Frame `json:"frames,omitempty"`
}

// Alert is one firing of an alert rule for one issue: a group of events of
// the same error. The fields from ShortID to Status are the issue's, filled
// in by Enrich.
type Alert struct {
	// Source is the name of the source (sentry).
	Source string `json:"source"`
	// IssueID is the source's ID of the issue: what repeated alerts of the
	// same error share.
	IssueID     string `json:"issue_id"`
	Project     string `json:"project"`
	Environment string `json:"environment,omitempty"`
	Release     string `json:"release,omitempty"`
	Title       string `json:"title,omitempty"`
	Culprit     string `json:"culprit,omitempty"`
	Level       string `json:"level,omitempty"`
	// Transaction is the route or task the event happened in.
	Transaction string `json:"transaction,omitempty"`
	EventID     string `json:"event_id,omitempty"`
	// Rule is the name of the alert rule that fired.
	Rule string `json:"rule,omitempty"`
	// URL is the issue's page on the source.
	URL string `json:"url,omitempty"`

	// ShortID is the issue's short name, such as FRONT-END-1F.
	ShortID string `json:"short_id,omitempty"`
	// Count is how many events the issue has had, Users how many people
	// they reached.
	Count     int       `json:"count,omitempty"`
	Users     int       `json:"users,omitempty"`
	FirstSeen time.Time `json:"first_seen,omitzero"`
	LastSeen  time.Time `json:"last_seen,omitzero"`
	// Status is resolved, unresolved or ignored.
	Status string `json:"status,omitempty"`

	Exceptions []Exception `json:"exceptions,omitempty"`
}

// Delivery is one verified webhook request.
type Delivery struct {
	Alerts []Alert
	// DeliveryID names the request, so the same request delivered twice
	// starts one session.
	DeliveryID string
}

// Issue statuses.
const (
	StatusResolved   = "resolved"
	StatusUnresolved = "unresolved"
	StatusIgnored    = "ignored"
)

// Source is one configured source of alerts.
type Source interface {
	// Name is the source's name (sentry): the path of its webhook, the
	// surface of its requests, the source a repository maps.
	Name() string
	// ParseWebhook verifies and decodes one webhook delivery, without any
	// network call: a source may give its webhook as little as a second to
	// answer. It returns ErrBadSignature for a delivery that does not verify
	// and ErrIgnored for one with nothing for kōjō.
	ParseWebhook(r *http.Request, body []byte) (*Delivery, error)
	// Enrich reads the alert's issue from the source's API: its short ID,
	// URL, status, counts and when it was first and last seen.
	Enrich(ctx context.Context, a *Alert) error
	// Check verifies the credentials work. It is what kojo doctor runs.
	Check(ctx context.Context) error
}

// IDsOnly is implemented by a source whose webhook carries the issue's IDs
// and no error of its own (Datadog's). Its alert needs its issue: when
// Enrich fails, nothing starts, where another source's alert starts from
// what its webhook carried.
type IDsOnly interface {
	IDsOnly()
}

// Gate is implemented by a source whose deliveries prove themselves by a
// header and not by a signature of the body (Datadog's secret). The route
// calls Admit before it reads the body, so a request without the header
// costs nothing to refuse, and then reads at most MaxBody bytes.
type Gate interface {
	// Admit returns ErrBadSignature for a request that does not carry the
	// source's proof. It reads no body.
	Admit(r *http.Request) error
	// MaxBody bounds the body of a delivery, in bytes.
	MaxBody() int64
}
