package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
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
	"github.com/xavidop/kojo/internal/surfaces/datadog"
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

	// alerts.datadog makes the source whose route is /webhooks/datadog.
	a.Boot.Alerts.Sentry = nil
	a.Alerts = map[string]alerts.Source{}
	a.Boot.Alerts.Datadog = &config.Datadog{Site: config.DefaultDatadogSite, APIKey: "a", AppKey: "b", WebhookSecret: ddSecret}
	require.NoError(t, a.BuildAlerts())
	require.Contains(t, a.Alerts, "datadog")
	assert.Equal(t, "datadog", a.Alerts["datadog"].Name())

	a.Boot.Alerts.Datadog.AppKey = ""
	assert.ErrorContains(t, a.BuildAlerts(), "alerts.datadog")
}

// ddSecret is the Datadog webhook's secret in these tests.
const ddSecret = "6b2f0c1e9d8a7b6c5d4e3f2a1b0c9d8e7f6a5b4c3d2e1f0a9b8c7d6e5f4a3b2c"

// ddIssue is the issue Datadog's API holds, of service api.
const ddIssue = "c1726a66-1f64-11ee-b338-da7ad0900002"

// datadogApp is an app taking the Datadog service api's alerts through the
// real adapter, against a fake of Datadog's API that serves one issue as
// GetIssue answers (IssueResponse), and counts its calls. A fail hook,
// given the request and the call's number from 1, may answer instead and
// return true.
func datadogApp(t *testing.T, fail ...func(w http.ResponseWriter, r *http.Request, call int) bool) (*app.App, http.Handler, func() int, func() int) {
	t.Helper()
	ctx := context.Background()
	var mu sync.Mutex
	calls := 0
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		call := calls
		mu.Unlock()
		for _, f := range fail {
			if f(w, r, call) {
				return
			}
		}
		if r.URL.Path != "/api/v2/error-tracking/issues/"+ddIssue || r.Header.Get("DD-APPLICATION-KEY") != "app-key" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"data":{"id":"` + ddIssue + `","type":"issue","attributes":{"error_type":"TypeError",
			"error_message":"x is undefined","service":"api","state":"OPEN"}}}`))
	}))
	t.Cleanup(api.Close)
	a, _, repo := newApp(t)
	src, err := datadog.New(config.Datadog{Site: config.DefaultDatadogSite, BaseURL: api.URL, APIKey: "api-key", AppKey: "app-key", WebhookSecret: ddSecret})
	require.NoError(t, err)
	a.Alerts = map[string]alerts.Source{"datadog": src}
	_, err = a.Config.Put(ctx, store.ScopeOrg, config.ObjRepos, config.Repos{Repos: map[string]config.RepoEntry{
		repo.String(): {Enabled: true, Alerts: []config.AlertSource{{Source: "datadog", Project: "api", Environment: "prod"}}}}}, "test", "")
	require.NoError(t, err)
	h, err := a.Handler(ctx)
	require.NoError(t, err)
	t.Cleanup(a.WaitAlerts)
	sessions := func() int {
		list, err := a.Store.ListSessions(ctx, store.SessionFilter{})
		require.NoError(t, err)
		return len(list)
	}
	return a, h, sessions, func() int { mu.Lock(); defer mu.Unlock(); return calls }
}

// ddDelivery is a monitor's notification as the webhook kōjō documents
// sends it.
func ddDelivery(id, transition string) []byte {
	return []byte(`{"id":"` + id + `","event_type":"error_tracking_alert","alert_id":"1234567","transition":"` + transition +
		`","cycle_key":"9bd4ac313a4d1e8fae2482df7b77628","scope":"issue.id:` + ddIssue + `, service:api, env:prod","org_id":"11023","date":"1406662672000"}`)
}

func postDatadog(h http.Handler, body []byte, secret string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/webhooks/datadog", bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if secret != "" {
		r.Header.Set("X-Kojo-Webhook-Secret", secret)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

// The Datadog route: the secret header or 401, the answer before the work,
// and one session for a delivery Datadog sends twice.
func TestDatadogWebhook(t *testing.T) {
	a, h, sessions, apiCalls := datadogApp(t)

	wrong := []byte(ddSecret)
	wrong[len(wrong)-1] ^= 1
	for name, secret := range map[string]string{"no secret": "", "a wrong secret of the same length": string(wrong)} {
		rec := postDatadog(h, ddDelivery("7412589630", "Triggered"), secret)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, name)
	}
	a.WaitAlerts()
	assert.Zero(t, sessions(), "nothing is queued without the secret")
	assert.Zero(t, apiCalls(), "and Datadog is not called")

	rec := postDatadog(h, ddDelivery("7412589631", "Recovered"), ddSecret)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "ignored")
	assert.Equal(t, http.StatusBadRequest, postDatadog(h, []byte(`{"id":"1"}`), ddSecret).Code, "a payload that is not kōjō's template")

	rec = postDatadog(h, ddDelivery("7412589630", "Triggered"), ddSecret)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "accepted")
	waitAlerts(t, a)
	require.Equal(t, 1, sessions())
	list, err := a.Store.ListSessions(context.Background(), store.SessionFilter{})
	require.NoError(t, err)
	assert.Equal(t, "datadog", list[0].Request.Surface)
	assert.Equal(t, "alert:datadog:api", list[0].Request.Actor.ID)
	assert.Equal(t, "7412589630", list[0].Request.Alert.Delivery)
	assert.Equal(t, "c1726a66: TypeError: x is undefined", list[0].Request.Title)

	// Datadog retries a delivery on a 5xx: the same event ID again is
	// answered, and starts nothing.
	rec = postDatadog(h, ddDelivery("7412589630", "Triggered"), ddSecret)
	require.Equal(t, http.StatusOK, rec.Code)
	waitAlerts(t, a)
	assert.Equal(t, 1, sessions(), "one session for one delivery")
}

// rejects are the request.reject audit entries.
func rejects(t *testing.T, a *app.App) []store.AuditEntry {
	t.Helper()
	list, err := a.Store.ListAudit(context.Background(), store.AuditFilter{Action: "request.reject"})
	require.NoError(t, err)
	return list
}

// Datadog's delivery carries IDs only, so its issue is read before the
// answer. A failure that may pass (a 502, a 429, a 503) is answered 503,
// which Datadog retries, and starts and audits nothing. The retry, with the
// same event ID, starts the one session; a retry after that starts nothing.
func TestDatadogReadsTheIssueBeforeAnswering(t *testing.T) {
	failing := map[int]int{1: http.StatusBadGateway, 2: http.StatusTooManyRequests, 3: http.StatusServiceUnavailable}
	a, h, sessions, apiCalls := datadogApp(t, func(w http.ResponseWriter, _ *http.Request, call int) bool {
		status, ok := failing[call]
		if ok {
			w.WriteHeader(status)
		}
		return ok
	})
	delivery := ddDelivery("7412589630", "Triggered")
	for range len(failing) {
		rec := postDatadog(h, delivery, ddSecret)
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	}
	waitAlerts(t, a)
	assert.Zero(t, sessions(), "nothing starts on a 503")
	assert.Empty(t, rejects(t, a), "a delivery Datadog sends again is not turned down")

	rec := postDatadog(h, delivery, ddSecret)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "accepted")
	waitAlerts(t, a)
	require.Equal(t, 1, sessions())
	list, err := a.Store.ListSessions(context.Background(), store.SessionFilter{})
	require.NoError(t, err)
	assert.Equal(t, "c1726a66: TypeError: x is undefined", list[0].Request.Title, "from the issue read before the answer")
	assert.Equal(t, "7412589630", list[0].Request.Alert.Delivery)

	rec = postDatadog(h, delivery, ddSecret)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	waitAlerts(t, a)
	assert.Equal(t, 1, sessions(), "one session for one delivery")
	assert.Equal(t, 5, apiCalls(), "the issue is read once per delivery")
}

// A refusal does not pass by itself: the delivery is answered 200, so
// Datadog does not send it again, and audited alert_unread.
func TestDatadogIssueRefusedIsAnswered(t *testing.T) {
	a, h, sessions, _ := datadogApp(t, func(w http.ResponseWriter, _ *http.Request, _ int) bool {
		w.WriteHeader(http.StatusForbidden)
		return true
	})
	rec := postDatadog(h, ddDelivery("7412589630", "Triggered"), ddSecret)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	waitAlerts(t, a)
	assert.Zero(t, sessions())
	list := rejects(t, a)
	require.Len(t, list, 1)
	assert.Contains(t, string(list[0].Detail), "alert_unread")
	assert.Contains(t, string(list[0].Detail), "issue could not be read: HTTP 403")
}

// An API that does not answer is a failure that may pass: the delivery is
// answered 503 once alertReadTimeout is over, within Datadog's 15 seconds.
func TestDatadogIssueReadHasADeadline(t *testing.T) {
	app.SetAlertReadTimeout(t, 200*time.Millisecond)
	a, h, sessions, _ := datadogApp(t, func(w http.ResponseWriter, r *http.Request, _ int) bool {
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
			w.WriteHeader(http.StatusOK)
		}
		return true
	})
	start := time.Now()
	rec := postDatadog(h, ddDelivery("7412589630", "Triggered"), ddSecret)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	assert.Less(t, time.Since(start), 5*time.Second)
	waitAlerts(t, a)
	assert.Zero(t, sessions())
	assert.Empty(t, rejects(t, a))
}

// countingBody is a request body that counts the bytes read from it.
type countingBody struct {
	n, left int
}

func (c *countingBody) Read(p []byte) (int, error) {
	if c.left == 0 {
		return 0, io.EOF
	}
	n := min(len(p), c.left)
	for i := range p[:n] {
		p[i] = ' '
	}
	c.n += n
	c.left -= n
	return n, nil
}

// The Datadog route checks the secret header before it reads the body: a
// request without it is refused without a byte read, however large its
// body. With the secret, the body is bounded far below other webhooks':
// the payload is under 1 KiB.
func TestDatadogSecretBeforeBody(t *testing.T) {
	_, h, sessions, _ := datadogApp(t)
	post := func(secret string, body *countingBody) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/webhooks/datadog", body)
		r.ContentLength = int64(body.left)
		if secret != "" {
			r.Header.Set("X-Kojo-Webhook-Secret", secret)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}

	body := &countingBody{left: 25 << 20}
	rec := post("", body)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Zero(t, body.n, "the body of a request without the secret is not read")
	body = &countingBody{left: 25 << 20}
	assert.Equal(t, http.StatusUnauthorized, post("not the secret", body).Code)
	assert.Zero(t, body.n)

	body = &countingBody{left: 64<<10 + 1}
	assert.Equal(t, http.StatusRequestEntityTooLarge, post(ddSecret, body).Code)
	assert.LessOrEqual(t, body.n, 64<<10+1, "the body is read no further than the bound")
	assert.Zero(t, sessions())
}
