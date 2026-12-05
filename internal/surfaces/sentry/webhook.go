package sentry

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/xavidop/kojo/internal/surfaces/alerts"
	"github.com/xavidop/kojo/internal/surfaces/tracker"
)

// Headers of a Sentry webhook.
const (
	// HeaderSignature is the hex HMAC-SHA256 of the body under the
	// integration's Client Secret.
	HeaderSignature = "Sentry-Hook-Signature"
	// HeaderResource names what the webhook is about: installation,
	// event_alert, issue, metric_alert, error, comment and more.
	HeaderResource = "Sentry-Hook-Resource"
	// HeaderRequestID is unique per delivery.
	HeaderRequestID = "Request-ID"
)

// resourceEventAlert is the resource of an issue alert rule's action.
const resourceEventAlert = "event_alert"

// Bounds of what one event puts into an alert. The core cuts the text it
// makes from an alert further; these keep a large event from being copied
// whole.
const (
	maxExceptions = 10
	maxFrames     = 100
	maxContext    = 10
)

// payload is an issue alert's webhook: "Issue Alerts" in Sentry's
// integration platform documentation. Only the fields kōjō copies are
// decoded: who saw the error (user, request, contexts, breadcrumbs, extra,
// most tags) is never read.
type payload struct {
	Action string `json:"action"`
	Data   struct {
		Event         event  `json:"event"`
		TriggeredRule string `json:"triggered_rule"`
		IssueAlert    *struct {
			Title string `json:"title"`
		} `json:"issue_alert"`
	} `json:"data"`
}

type event struct {
	EventID     string     `json:"event_id"`
	IssueID     flexString `json:"issue_id"`
	URL         string     `json:"url"`
	WebURL      string     `json:"web_url"`
	Title       string     `json:"title"`
	Culprit     string     `json:"culprit"`
	Level       string     `json:"level"`
	Release     release    `json:"release"`
	Environment string     `json:"environment"`
	Transaction string     `json:"transaction"`
	Tags        tags       `json:"tags"`
	Exception   *struct {
		Values []exception `json:"values"`
	} `json:"exception"`
}

type exception struct {
	Type       string `json:"type"`
	Value      string `json:"value"`
	Stacktrace *struct {
		Frames []frame `json:"frames"`
	} `json:"stacktrace"`
}

type frame struct {
	Filename    string   `json:"filename"`
	AbsPath     string   `json:"abs_path"`
	Function    string   `json:"function"`
	Module      string   `json:"module"`
	Lineno      int      `json:"lineno"`
	InApp       bool     `json:"in_app"`
	ContextLine *string  `json:"context_line"`
	PreContext  []string `json:"pre_context"`
	PostContext []string `json:"post_context"`
}

// ParseWebhook implements alerts.Source. The signature is checked before
// anything is read, over the exact bytes Sentry signed.
func (s *Source) ParseWebhook(r *http.Request, body []byte) (*alerts.Delivery, error) {
	if !tracker.ValidHMAC(s.cfg.ClientSecret, body, r.Header.Get(HeaderSignature)) {
		return nil, alerts.ErrBadSignature
	}
	if res := r.Header.Get(HeaderResource); res != resourceEventAlert {
		return nil, fmt.Errorf("%w: resource %q", alerts.ErrIgnored, res)
	}
	var p payload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, fmt.Errorf("sentry: %w", err)
	}
	if p.Action != "triggered" {
		return nil, fmt.Errorf("%w: action %q", alerts.ErrIgnored, p.Action)
	}
	ev := &p.Data.Event
	org, project, ok := projectOf(ev.URL)
	if !ok {
		return nil, fmt.Errorf("sentry: the event's url %q names no project", ev.URL)
	}
	if !strings.EqualFold(org, s.cfg.Org) {
		return nil, fmt.Errorf("%w: organization %q is not %s", alerts.ErrIgnored, org, s.cfg.Org)
	}
	issueID := string(ev.IssueID)
	if !digitsOnly(issueID) {
		return nil, fmt.Errorf("sentry: the event has no issue ID")
	}
	a := alerts.Alert{
		Source: s.Name(), IssueID: issueID, Project: project, EventID: ev.EventID,
		Title: ev.Title, Culprit: ev.Culprit, Level: ev.Level,
		Release:     firstNonEmpty(string(ev.Release), ev.Tags.get("release")),
		Environment: firstNonEmpty(ev.Environment, ev.Tags.get("environment")),
		Transaction: firstNonEmpty(ev.Transaction, ev.Tags.get("transaction")),
		Rule:        p.Data.TriggeredRule,
		URL:         issuePage(ev.WebURL, issueID),
	}
	if a.Rule == "" && p.Data.IssueAlert != nil {
		a.Rule = p.Data.IssueAlert.Title
	}
	if ev.Exception != nil {
		values := ev.Exception.Values
		if len(values) > maxExceptions {
			values = values[len(values)-maxExceptions:]
		}
		for _, x := range values {
			a.Exceptions = append(a.Exceptions, exceptionOf(x))
		}
	}
	return &alerts.Delivery{Alerts: []alerts.Alert{a}, DeliveryID: r.Header.Get(HeaderRequestID)}, nil
}

// projectOf reads the organization and project slugs out of an event's API
// URL: https://sentry.io/api/0/projects/{org}/{project}/events/{event_id}/.
// The payload's project field is a number.
func projectOf(raw string) (org, project string, ok bool) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", false
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	for i := 0; i+2 < len(parts); i++ {
		if parts[i] == "projects" && parts[i+1] != "" && parts[i+2] != "" {
			return parts[i+1], parts[i+2], true
		}
	}
	return "", "", false
}

// issuePage is the issue's page from the event's (web_url ends in
// /issues/{id}/events/{event_id}/), or the event's page when it has another
// shape. Only an http(s) address is kept.
func issuePage(webURLStr, issueID string) string {
	if !webURL(webURLStr) {
		return ""
	}
	marker := "/issues/" + issueID + "/"
	if i := strings.Index(webURLStr, marker); i >= 0 {
		return webURLStr[:i+len(marker)]
	}
	return webURLStr
}

func exceptionOf(x exception) alerts.Exception {
	out := alerts.Exception{Type: x.Type, Value: x.Value}
	if x.Stacktrace == nil {
		return out
	}
	frames := x.Stacktrace.Frames
	if len(frames) > maxFrames {
		// The frames that raised are the last ones.
		frames = frames[len(frames)-maxFrames:]
	}
	for _, f := range frames {
		fr := alerts.Frame{File: firstNonEmpty(f.Filename, f.AbsPath), Function: f.Function, Module: f.Module,
			Line: f.Lineno, InApp: f.InApp, ContextLine: -1}
		pre, post := f.PreContext, f.PostContext
		if len(pre) > maxContext {
			pre = pre[len(pre)-maxContext:]
		}
		if len(post) > maxContext {
			post = post[:maxContext]
		}
		ctx := append([]string(nil), pre...)
		if f.ContextLine != nil {
			fr.ContextLine = len(ctx)
			ctx = append(ctx, *f.ContextLine)
		}
		ctx = append(ctx, post...)
		if len(ctx) > 0 {
			fr.Context = ctx
		}
		out.Frames = append(out.Frames, fr)
	}
	return out
}

// flexString is a JSON string or number, as an ID can be either.
type flexString string

func (f *flexString) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	switch {
	case bytes.Equal(b, []byte("null")):
		*f = ""
	case len(b) > 0 && b[0] == '"':
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*f = flexString(s)
	default:
		var n json.Number
		if err := json.Unmarshal(b, &n); err != nil {
			return err
		}
		*f = flexString(n.String())
	}
	return nil
}

// release is an event's release: a version string, or an object with one
// (as Sentry's API writes it), or null.
type release string

func (r *release) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	switch {
	case len(b) > 0 && b[0] == '"':
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*r = release(s)
	case len(b) > 0 && b[0] == '{':
		var o struct {
			Version string `json:"version"`
		}
		if err := json.Unmarshal(b, &o); err != nil {
			return err
		}
		*r = release(o.Version)
	default:
		*r = ""
	}
	return nil
}

// tags are an event's tags: pairs ([["release", "1.2"]]) in a webhook,
// objects ([{"key": "release", "value": "1.2"}]) in the API. Only release,
// environment and transaction are ever read.
type tags map[string]string

func (t *tags) UnmarshalJSON(b []byte) error {
	var list []json.RawMessage
	if err := json.Unmarshal(b, &list); err != nil {
		// A shape kōjō does not know is no tags, not a broken delivery.
		return nil
	}
	out := tags{}
	for _, raw := range list {
		var pair []flexString
		if json.Unmarshal(raw, &pair) == nil && len(pair) == 2 {
			out.keep(string(pair[0]), string(pair[1]))
			continue
		}
		var kv struct {
			Key   string     `json:"key"`
			Value flexString `json:"value"`
		}
		if json.Unmarshal(raw, &kv) == nil {
			out.keep(kv.Key, string(kv.Value))
		}
	}
	*t = out
	return nil
}

func (t tags) keep(key, value string) {
	switch key {
	case "release", "environment", "transaction":
		t[key] = value
	}
}

func (t tags) get(key string) string { return t[key] }

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
