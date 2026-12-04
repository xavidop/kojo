package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/surfaces/alerts"
	"github.com/xavidop/kojo/internal/surfaces/datadog"
	"github.com/xavidop/kojo/internal/surfaces/sentry"
)

// maxAlertWork bounds the alerts one server works on at once. An alert that
// finds no room is dropped and logged: the source sends another the next
// time its rule or monitor fires.
const maxAlertWork = 8

// alertTimeout bounds the work on one alert: a few store reads, one call to
// the source for the issue (the Sentry and Datadog clients give up after 10
// seconds), and queueing a session, behind at most maxAlertWork-1 others
// doing the same under the engine's alert lock. Two minutes leaves room for
// a slow store and the queue, and a call that never answers gives its slot
// back instead of holding it until the process ends. A variable for tests.
var alertTimeout = 2 * time.Minute

// alertReadTimeout bounds reading the issues of one delivery before it is
// answered (readAlerts). Datadog waits 15 seconds for an answer; 8 leaves
// room for reading the body and a slow network. A variable for tests.
var alertReadTimeout = 8 * time.Second

// buildAlerts creates the configured alert sources.
func (a *App) buildAlerts() error {
	if c := a.Boot.Alerts.Sentry; c != nil {
		s, err := sentry.New(*c, sentry.WithLogger(a.Log))
		if err != nil {
			return fmt.Errorf("alerts.sentry: %w", err)
		}
		a.Alerts[s.Name()] = s
	}
	if c := a.Boot.Alerts.Datadog; c != nil {
		s, err := datadog.New(*c, datadog.WithLogger(a.Log))
		if err != nil {
			return fmt.Errorf("alerts.datadog: %w", err)
		}
		a.Alerts[s.Name()] = s
	}
	return nil
}

// alertWebhook receives a source's deliveries at /webhooks/<name>. Sentry
// gives a webhook one second to answer (Datadog fifteen), so the answer
// comes before the work: the source verifies and reads the delivery, a
// source whose webhook carries IDs only has its issues read
// (readAlerts), and each alert is handed to the engine behind the answer.
func (a *App) alertWebhook(src alerts.Source) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		answer := func(status int, msg string) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"status": msg})
		}
		// A source that proves its deliveries by a header (Datadog) is
		// checked before the body is read, and bounds the body itself.
		limit := int64(maxWebhook)
		if g, ok := src.(alerts.Gate); ok {
			if err := g.Admit(r); err != nil {
				a.Log.Warn("webhook with a bad signature", "source", src.Name(), "remote", r.RemoteAddr)
				answer(http.StatusUnauthorized, "signature does not verify")
				return
			}
			limit = g.MaxBody()
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
		if err != nil {
			answer(http.StatusRequestEntityTooLarge, "body too large or unreadable")
			return
		}
		d, err := src.ParseWebhook(r, body)
		switch {
		case errors.Is(err, alerts.ErrBadSignature):
			a.Log.Warn("webhook with a bad signature", "source", src.Name(), "remote", r.RemoteAddr)
			answer(http.StatusUnauthorized, "signature does not verify")
			return
		case errors.Is(err, alerts.ErrIgnored):
			answer(http.StatusOK, "ignored")
			return
		case err != nil:
			a.Log.Warn("webhook", "source", src.Name(), "err", err)
			answer(http.StatusBadRequest, "could not read the alert")
			return
		}
		read, ok := a.readAlerts(r.Context(), src, d)
		if !ok {
			answer(http.StatusServiceUnavailable, "the issue could not be read; send the delivery again")
			return
		}
		msg := "accepted"
		for i, al := range d.Alerts {
			work := src
			if read != nil {
				work = readSource{Source: src, err: read[i]}
			}
			if why := a.startAlert(r.Context(), work, al, d.DeliveryID); why != "" {
				a.Log.Warn("alert dropped: "+why, "source", src.Name(),
					"issue", al.IssueID, "project", al.Project, "delivery", d.DeliveryID, "max", maxAlertWork)
				msg = "dropped"
			}
		}
		answer(http.StatusOK, msg)
	}
}

// readAlerts reads the issue of each alert of a delivery before it is
// answered, for a source whose webhook carries IDs only (alerts.IDsOnly,
// Datadog): such an alert has nothing to work from without its issue, and
// Datadog retries a delivery answered 5xx, which Sentry, whose alerts carry
// the error, does not need. It returns what each read returned, nil for
// another source, and false when a read failed in a way that may pass
// (alerts.Transient): the delivery is then answered 503 and nothing
// starts, so the retry, with the same delivery ID, is new to the engine,
// and a delivery that did start a session starts nothing more. The reads
// share alertReadTimeout, well inside Datadog's 15 seconds.
func (a *App) readAlerts(ctx context.Context, src alerts.Source, d *alerts.Delivery) ([]error, bool) {
	if _, ok := src.(alerts.IDsOnly); !ok {
		return nil, true
	}
	ctx, cancel := context.WithTimeout(ctx, alertReadTimeout)
	defer cancel()
	read := make([]error, len(d.Alerts))
	for i := range d.Alerts {
		read[i] = src.Enrich(ctx, &d.Alerts[i])
		if alerts.Transient(read[i]) {
			a.Log.Warn("could not read an alert's issue; the source is asked to send the delivery again", "source", src.Name(),
				"issue", d.Alerts[i].IssueID, "delivery", d.DeliveryID, "err", read[i])
			return nil, false
		}
	}
	return read, true
}

// readSource is a source whose issue was read before the delivery was
// answered: Enrich returns what that read returned, and the alert handed to
// the engine already holds what it filled in.
type readSource struct {
	alerts.Source
	err error
}

func (r readSource) Enrich(context.Context, *alerts.Alert) error { return r.err }

// IDsOnly keeps the core's rule for a source whose webhook carries no
// error: only such sources are read before the answer.
func (readSource) IDsOnly() {}

// startAlert hands one alert to the engine on a goroutine of its own, when
// fewer than maxAlertWork are at work and the server is not shutting down.
// The work is detached from the request, which is answered at once, and
// bounded by alertTimeout. It returns why the alert was not taken, or "".
func (a *App) startAlert(ctx context.Context, src alerts.Source, al alerts.Alert, deliveryID string) string {
	a.alertOnce.Do(func() { a.alertSlots = make(chan struct{}, maxAlertWork) })
	a.alertMu.Lock()
	defer a.alertMu.Unlock()
	if a.alertsStopped {
		return "the server is shutting down"
	}
	select {
	case a.alertSlots <- struct{}{}:
	default:
		return "the server is working on as many alerts as it takes at once"
	}
	a.alertWork.Add(1)
	go func() {
		defer a.alertWork.Done()
		defer func() { <-a.alertSlots }()
		defer func() {
			if p := recover(); p != nil {
				a.Log.Error("alert handling panicked", "source", src.Name(), "issue", al.IssueID, "project", al.Project, "panic", fmt.Sprint(p))
			}
		}()
		wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), alertTimeout)
		defer cancel()
		err := a.Engine.HandleAlert(wctx, src, al, deliveryID)
		switch {
		case errors.Is(err, core.ErrRejected):
			a.Log.Info("alert not acted on", "source", src.Name(), "issue", al.IssueID, "project", al.Project, "reason", err)
		case err != nil:
			a.Log.Error("alert", "source", src.Name(), "issue", al.IssueID, "project", al.Project, "err", err)
		}
	}()
	return ""
}

// StopAlerts stops taking alerts and waits for those at work until ctx
// ends. It reports whether they all finished. An alert cut off by the
// process ending is not lost for good: the source sends another the next
// time its rule or monitor fires.
func (a *App) StopAlerts(ctx context.Context) bool {
	a.alertMu.Lock()
	a.alertsStopped = true
	a.alertMu.Unlock()
	done := make(chan struct{})
	go func() {
		a.alertWork.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}
