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
