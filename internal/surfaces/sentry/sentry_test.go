package sentry_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/alerts"
	"github.com/xavidop/kojo/internal/surfaces/sentry"
	"github.com/xavidop/kojo/internal/surfaces/tracker"
)

const secret = "1d2a6c1f3e4b5a6978e0f1a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6f"

func newSource(t *testing.T, baseURL string) *sentry.Source {
	t.Helper()
	s, err := sentry.New(config.Sentry{BaseURL: baseURL, Org: "test-org", ClientSecret: secret, Token: "sntrys_token"},
		sentry.WithHTTPClient(&http.Client{Timeout: 5 * time.Second}))
	require.NoError(t, err)
	return s
}

// fixture is a testdata file as it is (the body Sentry signs).
func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	return b
}

// edited is event_alert.json with changes made to its decoded form.
func edited(t *testing.T, change func(p map[string]any, ev map[string]any)) []byte {
	t.Helper()
	var p map[string]any
	require.NoError(t, json.Unmarshal(fixture(t, "event_alert.json"), &p))
	change(p, p["data"].(map[string]any)["event"].(map[string]any))
	b, err := json.Marshal(p)
	require.NoError(t, err)
	return b
}

// deliver sends body as Sentry would: signed with the Client Secret, as an
// event_alert unless resource says otherwise.
func deliver(t *testing.T, s *sentry.Source, body []byte, resource string) (*alerts.Delivery, error) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/webhooks/sentry", bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Request-ID", "6f0e4b44-7f39-4a2d-9b0e-1c2d3e4f5a6b")
	r.Header.Set("Sentry-Hook-Resource", resource)
	r.Header.Set("Sentry-Hook-Timestamp", "1566248778")
	r.Header.Set("Sentry-Hook-Signature", tracker.SignHMAC(secret, body))
	return s.ParseWebhook(r, body)
}

// The documented example of an issue alert, as Sentry sends it.
func TestParseEventAlert(t *testing.T) {
	s := newSource(t, "")
	assert.Equal(t, "sentry", s.Name())
	d, err := deliver(t, s, fixture(t, "event_alert.json"), "event_alert")
	require.NoError(t, err)
	assert.Equal(t, "6f0e4b44-7f39-4a2d-9b0e-1c2d3e4f5a6b", d.DeliveryID)
	require.Len(t, d.Alerts, 1)
	a := d.Alerts[0]
	assert.Equal(t, "sentry", a.Source)
	assert.Equal(t, "1117540176", a.IssueID)
	assert.Equal(t, "front-end", a.Project, "the project's slug comes from the event's API URL")
	assert.Equal(t, "e4874d664c3540c1a32eab185f12c5ab", a.EventID)
	assert.Equal(t, "ReferenceError: heck is not defined", a.Title)
	assert.Equal(t, "?(<anonymous>)", a.Culprit)
	assert.Equal(t, "error", a.Level)
	assert.Equal(t, "Very Important Alert!", a.Rule)
	assert.Equal(t, "https://sentry.io/organizations/test-org/issues/1117540176/", a.URL, "the issue's page, not the event's")
	assert.Empty(t, a.Release, "the example's release is null")
	assert.Empty(t, a.Environment)

	require.Len(t, a.Exceptions, 1)
	ex := a.Exceptions[0]
	assert.Equal(t, "ReferenceError", ex.Type)
	assert.Equal(t, "heck is not defined", ex.Value)
	require.Len(t, ex.Frames, 3)
	assert.Equal(t, alerts.Frame{File: "/js/prod/runner-4.1.7.min.js", Module: "prod/runner-4.1.7", Line: 1, ContextLine: 0,
		Context: []string{`{snip} e(a.old),a.active=b,e(a.target,b),setTimeout(function(){c&&c();for(var b,d=a.target.getElementsByTagName("iframe"),e=d.length,f=0,g=a.active {snip}`}},
		ex.Frames[0], "oldest first, as Sentry sends them")
	assert.Equal(t, alerts.Frame{File: "<anonymous>", Line: 3, ContextLine: -1}, ex.Frames[2], "a frame without source lines")

	// Who saw the error is not copied: not the user, the request (its
	// URL and headers), the browser, or the tags beyond release,
	// environment and transaction.
	b, err := json.Marshal(a)
	require.NoError(t, err)
	for _, s := range []string{"162.218.85.90", "162.217.75.90", "null.jsbin.com", "Mozilla/5.0", "Chrome", "Mac OS X", "a8e5d37a"} {
		assert.NotContains(t, string(b), s)
	}
}

// What an application's own frames carry: the source around the line,
// the environment, the release and the transaction. Personal data next to
// them stays behind.
func TestParseInAppFramesAndTags(t *testing.T) {
	s := newSource(t, "")
	body := edited(t, func(_ map[string]any, ev map[string]any) {
		ev["release"] = "front-end@2.4.1"
		ev["tags"] = []any{[]any{"environment", "production"}, []any{"transaction", "/checkout"}, []any{"user", "email:ana@acme.test"}}
		ev["user"] = map[string]any{"email": "ana@acme.test", "ip_address": "203.0.113.7"}
		ev["breadcrumbs"] = map[string]any{"values": []any{map[string]any{"message": "GET /api/cart?token=s3cr3t"}}}
		ev["extra"] = map[string]any{"session": "sess-77"}
		ev["request"].(map[string]any)["cookies"] = "sid=abc123"
		frames := ev["exception"].(map[string]any)["values"].([]any)[0].(map[string]any)["stacktrace"].(map[string]any)["frames"].([]any)
		frames = append(frames, map[string]any{"filename": "src/cart.js", "abs_path": "https://shop.test/src/cart.js", "function": "total",
			"module": "cart", "lineno": 42, "in_app": true, "pre_context": []any{"function total(items) {", "  let sum = 0"},
			"context_line": "  return heck + sum", "post_context": []any{"}"}})
		ev["exception"].(map[string]any)["values"].([]any)[0].(map[string]any)["stacktrace"].(map[string]any)["frames"] = frames
	})
	d, err := deliver(t, s, body, "event_alert")
	require.NoError(t, err)
	a := d.Alerts[0]
	assert.Equal(t, "front-end@2.4.1", a.Release)
	assert.Equal(t, "production", a.Environment, "the environment tag")
	assert.Equal(t, "/checkout", a.Transaction)
	frames := a.Exceptions[0].Frames
	require.Len(t, frames, 4)
	assert.Equal(t, alerts.Frame{File: "src/cart.js", Function: "total", Module: "cart", Line: 42, InApp: true, ContextLine: 2,
		Context: []string{"function total(items) {", "  let sum = 0", "  return heck + sum", "}"}}, frames[3])
	b, err := json.Marshal(a)
	require.NoError(t, err)
	for _, s := range []string{"ana@acme.test", "203.0.113.7", "s3cr3t", "sess-77", "abc123"} {
		assert.NotContains(t, string(b), s)
	}

	// A release object (as Sentry's API writes one) and tags as key-value
	// objects read the same.
	body = edited(t, func(_ map[string]any, ev map[string]any) {
		ev["release"] = map[string]any{"version": "front-end@2.4.2"}
		ev["environment"] = "staging"
		ev["tags"] = []any{map[string]any{"key": "environment", "value": "production"}, map[string]any{"key": "transaction", "value": "/pay"}}
	})
	d, err = deliver(t, s, body, "event_alert")
	require.NoError(t, err)
	assert.Equal(t, "front-end@2.4.2", d.Alerts[0].Release)
	assert.Equal(t, "staging", d.Alerts[0].Environment, "the event's own field wins over its tag")
	assert.Equal(t, "/pay", d.Alerts[0].Transaction)
}

// An event with no exception (a message captured on purpose) is still an
// alert: it has a title and no frames.
func TestParseMessageEvent(t *testing.T) {
	s := newSource(t, "")
	body := edited(t, func(_ map[string]any, ev map[string]any) {
		delete(ev, "exception")
		ev["title"] = "Payment provider answered 503"
		ev["issue_id"] = 1117540177 // a number, as some payloads write it
	})
	d, err := deliver(t, s, body, "event_alert")
	require.NoError(t, err)
	assert.Equal(t, "1117540177", d.Alerts[0].IssueID)
	assert.Equal(t, "Payment provider answered 503", d.Alerts[0].Title)
	assert.Empty(t, d.Alerts[0].Exceptions)
}

func TestParseRejectsBadSignature(t *testing.T) {
	s := newSource(t, "")
	body := fixture(t, "event_alert.json")
	for name, sig := range map[string]string{"none": "", "wrong": tracker.SignHMAC("another-secret", body), "not hex": "zz"} {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/webhooks/sentry", bytes.NewReader(body))
			r.Header.Set("Sentry-Hook-Resource", "event_alert")
			r.Header.Set("Sentry-Hook-Signature", sig)
			_, err := s.ParseWebhook(r, body)
			require.ErrorIs(t, err, alerts.ErrBadSignature)
		})
	}
	// The signature covers the exact bytes: the same JSON written again
	// does not verify.
	r := httptest.NewRequest(http.MethodPost, "/webhooks/sentry", nil)
	r.Header.Set("Sentry-Hook-Resource", "event_alert")
	r.Header.Set("Sentry-Hook-Signature", tracker.SignHMAC(secret, body))
	_, err := s.ParseWebhook(r, append(bytes.TrimSpace(body), ' '))
	require.ErrorIs(t, err, alerts.ErrBadSignature)
}

func TestParseIgnores(t *testing.T) {
	s := newSource(t, "")
	for name, tc := range map[string]struct {
		resource string
		body     []byte
	}{
		"an issue webhook":        {"issue", fixture(t, "event_alert.json")},
		"an installation webhook": {"installation", []byte(`{"action":"created","data":{"installation":{"uuid":"a8e5d37a"}}}`)},
		"a metric alert":          {"metric_alert", []byte(`{"action":"critical","data":{}}`)},
		"another action": {"event_alert", edited(t, func(p map[string]any, _ map[string]any) {
			p["action"] = "resolved"
		})},
		"another organization": {"event_alert", edited(t, func(_ map[string]any, ev map[string]any) {
			ev["url"] = "https://sentry.io/api/0/projects/other-org/front-end/events/e4874d664c3540c1a32eab185f12c5ab/"
		})},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := deliver(t, s, tc.body, tc.resource)
			require.ErrorIs(t, err, alerts.ErrIgnored)
		})
	}

	// A signed delivery kōjō cannot read is an error, not an alert.
	for name, body := range map[string][]byte{
		"not JSON": []byte("{"),
		"no project": edited(t, func(_ map[string]any, ev map[string]any) {
			ev["url"] = "https://sentry.io/api/0/events/e4874d664c3540c1a32eab185f12c5ab/"
		}),
		"no issue": edited(t, func(_ map[string]any, ev map[string]any) { delete(ev, "issue_id") }),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := deliver(t, s, body, "event_alert")
			require.Error(t, err)
			assert.NotErrorIs(t, err, alerts.ErrIgnored)
			assert.NotErrorIs(t, err, alerts.ErrBadSignature)
		})
	}
}

// fakeAPI serves the two endpoints kōjō reads, from Sentry's documented
// examples.
type fakeAPI struct {
	issue  []byte
	status int
	mu     sync.Mutex
	paths  []string
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.paths = append(f.paths, r.Method+" "+r.URL.Path)
	f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer sntrys_token" {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"detail":"Invalid token"}`))
		return
	}
	if f.status != 0 {
		w.WriteHeader(f.status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/api/0/organizations/test-org/":
		_, _ = w.Write([]byte(`{"id":"2","slug":"test-org","name":"Test Org"}`))
	case "/api/0/organizations/test-org/issues/1117540176/":
		_, _ = w.Write(f.issue)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"detail":"The requested resource does not exist"}`))
	}
}

func TestEnrich(t *testing.T) {
	api := &fakeAPI{issue: fixture(t, "issue.json")}
	srv := httptest.NewServer(api)
	defer srv.Close()
	s := newSource(t, srv.URL+"/")
	ctx := context.Background()

	a := alerts.Alert{Source: "sentry", IssueID: "1117540176", Title: "ReferenceError: heck is not defined"}
	require.NoError(t, s.Enrich(ctx, &a))
	assert.Equal(t, "PUMP-STATION-1", a.ShortID)
	assert.Equal(t, "https://sentry.io/the-interstellar-jurisdiction/pump-station/issues/1/", a.URL)
	assert.Equal(t, alerts.StatusUnresolved, a.Status)
	assert.Equal(t, 150, a.Count, "count is a string in Sentry's answer")
	assert.Equal(t, 12, a.Users)
	assert.Equal(t, time.Date(2018, 11, 6, 21, 19, 55, 0, time.UTC), a.FirstSeen.UTC())
	assert.Equal(t, time.Date(2018, 12, 6, 21, 19, 55, 0, time.UTC), a.LastSeen.UTC())
	assert.Equal(t, "ReferenceError: heck is not defined", a.Title, "the title stays the event's")
	assert.Equal(t, []string{"GET /api/0/organizations/test-org/issues/1117540176/"}, api.paths)

	missing := alerts.Alert{IssueID: "9"}
	require.ErrorContains(t, s.Enrich(ctx, &missing), "404")
	odd := alerts.Alert{IssueID: "../../projects"}
	require.Error(t, s.Enrich(ctx, &odd), "an issue ID is digits")

	api.status = http.StatusInternalServerError
	require.ErrorContains(t, s.Enrich(ctx, &a), "500")
}

func TestCheck(t *testing.T) {
	api := &fakeAPI{}
	srv := httptest.NewServer(api)
	defer srv.Close()
	ctx := context.Background()
	require.NoError(t, newSource(t, srv.URL).Check(ctx))
	assert.Equal(t, []string{"GET /api/0/organizations/test-org/"}, api.paths)

	bad, err := sentry.New(config.Sentry{BaseURL: srv.URL, Org: "test-org", ClientSecret: secret, Token: "wrong"})
	require.NoError(t, err)
	require.ErrorContains(t, bad.Check(ctx), "the token was refused (HTTP 401)")

	_, err = sentry.New(config.Sentry{Org: "test-org", ClientSecret: secret})
	require.Error(t, err, "a token is required")
}
