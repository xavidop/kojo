package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/app"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/alerts"
	"github.com/xavidop/kojo/internal/surfaces/alerts/alertstest"
)

// syncBuffer is a log destination tests read while handlers write to it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// The alert webhook answers at once, before any work: Sentry allows a
// second. The work happens behind the answer, a bounded number at a time.
func TestAlertWebhook(t *testing.T) {
	ctx := context.Background()
	a, _, repo := newApp(t)
	logs := &syncBuffer{}
	a.Log = slog.New(slog.NewTextHandler(logs, nil))
	src := alertstest.New("sentry")
	src.Issues = map[string]alerts.Alert{}
	for i := range 10 {
		src.Issues[fmt.Sprint(100+i)] = alerts.Alert{ShortID: fmt.Sprintf("API-%d", 100+i), Status: alerts.StatusUnresolved}
	}
	a.Alerts = map[string]alerts.Source{"sentry": src}
	_, err := a.Config.Put(ctx, store.ScopeOrg, config.ObjRepos, config.Repos{Repos: map[string]config.RepoEntry{
		repo.String(): {Enabled: true, Alerts: []config.AlertSource{{Source: "sentry", Project: "api"}}}}}, "test", "")
	require.NoError(t, err)
	h, err := a.Handler(ctx)
	require.NoError(t, err)
	t.Cleanup(a.WaitAlerts)

	post := func(body []byte, sig, delivery string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/webhooks/sentry", bytes.NewReader(body))
		r.Header.Set(alertstest.SignatureHeader, sig)
		r.Header.Set(alertstest.DeliveryHeader, delivery)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}
	alert := func(issue int) []byte {
		b, err := json.Marshal([]alerts.Alert{{Source: "sentry", IssueID: fmt.Sprint(issue), Project: "api", Title: "TypeError: x is undefined"}})
		require.NoError(t, err)
		return b
	}
	sessions := func() int {
		list, err := a.Store.ListSessions(ctx, store.SessionFilter{})
		require.NoError(t, err)
		return len(list)
	}

	// Signatures and what is not an alert.
	assert.Equal(t, http.StatusUnauthorized, post(alert(100), "00", "d-0").Code)
	empty := []byte("[]")
	assert.Equal(t, http.StatusOK, post(empty, src.Sign(empty), "d-0").Code, "nothing for kōjō is still delivered")
	broken := []byte("{")
	assert.Equal(t, http.StatusBadRequest, post(broken, src.Sign(broken), "d-0").Code)

	// The answer comes while the work still waits on Sentry.
	src.Hold = make(chan struct{})
	for i := range 8 {
		b := alert(100 + i)
		rec := post(b, src.Sign(b), fmt.Sprintf("d-%d", i+1))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "accepted")
	}
	assert.Zero(t, sessions(), "nothing is queued before Sentry answers")

	// Eight alerts at work fill the server: a ninth is dropped, and the
	// answer is still 200.
	b := alert(108)
	rec := post(b, src.Sign(b), "d-9")
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "dropped")
	assert.Contains(t, logs.String(), "alert dropped")

	close(src.Hold)
	a.WaitAlerts()
	assert.Equal(t, 8, sessions())

	// Once the work is done there is room again.
	b = alert(109)
	require.Equal(t, http.StatusOK, post(b, src.Sign(b), "d-10").Code)
	require.Eventually(t, func() bool { return sessions() == 9 }, 5*time.Second, 10*time.Millisecond)
}

// alertApp is an app taking project api's alerts from a fake source, with
// its webhook handler, its logs and a count of its sessions.
func alertApp(t *testing.T) (*app.App, http.Handler, *alertstest.Fake, *syncBuffer, func() int) {
	t.Helper()
	ctx := context.Background()
	a, _, repo := newApp(t)
	logs := &syncBuffer{}
	a.Log = slog.New(slog.NewTextHandler(logs, nil))
	src := alertstest.New("sentry")
	src.Issues = map[string]alerts.Alert{"100": {ShortID: "API-100", Status: alerts.StatusUnresolved},
		"101": {ShortID: "API-101", Status: alerts.StatusUnresolved}}
	a.Alerts = map[string]alerts.Source{"sentry": src}
	_, err := a.Config.Put(ctx, store.ScopeOrg, config.ObjRepos, config.Repos{Repos: map[string]config.RepoEntry{
		repo.String(): {Enabled: true, Alerts: []config.AlertSource{{Source: "sentry", Project: "api"}}}}}, "test", "")
	require.NoError(t, err)
	h, err := a.Handler(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		// Bounded, so a test that left work stuck fails instead of hanging.
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		a.StopAlerts(sctx)
	})
	sessions := func() int {
		list, err := a.Store.ListSessions(ctx, store.SessionFilter{})
		require.NoError(t, err)
		return len(list)
	}
	return a, h, src, logs, sessions
}

func postAlert(t *testing.T, h http.Handler, src *alertstest.Fake, issue, delivery string) *httptest.ResponseRecorder {
	t.Helper()
	b, err := json.Marshal([]alerts.Alert{{Source: "sentry", IssueID: issue, Project: "api", Title: "TypeError: x is undefined"}})
	require.NoError(t, err)
	r := httptest.NewRequest(http.MethodPost, "/webhooks/sentry", bytes.NewReader(b))
	r.Header.Set(alertstest.SignatureHeader, src.Sign(b))
	r.Header.Set(alertstest.DeliveryHeader, delivery)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

// waitAlerts waits for the alerts at work, failing the test after a while.
func waitAlerts(t *testing.T, a *app.App) {
	t.Helper()
	done := make(chan struct{})
	go func() { a.WaitAlerts(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the alerts at work did not finish")
	}
}

// A panic in the work on an alert is logged and gives its slot back; it
// does not take the server down.
func TestAlertWorkPanics(t *testing.T) {
	a, h, src, logs, sessions := alertApp(t)
	src.Panic = "boom"
	require.Contains(t, postAlert(t, h, src, "100", "d-1").Body.String(), "accepted")
	waitAlerts(t, a)
	assert.Contains(t, logs.String(), "alert handling panicked")
	assert.Contains(t, logs.String(), "boom")
	assert.Zero(t, sessions())

	src.Panic = ""
	require.Contains(t, postAlert(t, h, src, "101", "d-2").Body.String(), "accepted")
	waitAlerts(t, a)
	assert.Equal(t, 1, sessions())
}

// The work on one alert has a deadline, so a call that never answers does
// not hold a slot for good.
func TestAlertWorkHasADeadline(t *testing.T) {
	app.SetAlertTimeout(t, 50*time.Millisecond)
	a, h, src, _, _ := alertApp(t)
	src.Hold = make(chan struct{}) // never closed: Sentry does not answer
	require.Contains(t, postAlert(t, h, src, "100", "d-1").Body.String(), "accepted")
	waitAlerts(t, a) // fails the test when the work outlives the deadline
}

// Shutting down stops taking alerts and waits for those at work, up to its
// own deadline.
func TestStopAlerts(t *testing.T) {
	a, h, src, logs, sessions := alertApp(t)
	src.Hold = make(chan struct{})
	require.Contains(t, postAlert(t, h, src, "100", "d-1").Body.String(), "accepted")

	short, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	assert.False(t, a.StopAlerts(short), "the alert is still at work when the deadline comes")

	rec := postAlert(t, h, src, "101", "d-2")
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "dropped")
	assert.Contains(t, logs.String(), "the server is shutting down")

	close(src.Hold)
	assert.True(t, a.StopAlerts(context.Background()))
	assert.Equal(t, 1, sessions(), "the alert at work was queued")
}

// alerts.sentry in kojo.yaml makes the source whose route is
// /webhooks/sentry.
func TestBuildAlerts(t *testing.T) {
	a, _, _ := newApp(t)
	a.Alerts = map[string]alerts.Source{}
	require.NoError(t, a.BuildAlerts())
	assert.Empty(t, a.Alerts, "no alerts section, no source")

	a.Boot.Alerts.Sentry = &config.Sentry{BaseURL: config.DefaultSentryURL, Org: "acme", ClientSecret: "s", Token: "t"}
	require.NoError(t, a.BuildAlerts())
	require.Contains(t, a.Alerts, "sentry")
	assert.Equal(t, "sentry", a.Alerts["sentry"].Name())

	a.Boot.Alerts.Sentry.Token = ""
	assert.ErrorContains(t, a.BuildAlerts(), "alerts.sentry")
}
