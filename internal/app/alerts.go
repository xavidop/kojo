package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/surfaces/alerts"
	"github.com/xavidop/kojo/internal/surfaces/sentry"
)

// maxAlertWork bounds the alerts one server works on at once. An alert that
// finds no room is dropped and logged: Sentry sends another the next time
// its rule fires.
const maxAlertWork = 8

// buildAlerts creates the configured alert sources.
func (a *App) buildAlerts() error {
	if c := a.Boot.Alerts.Sentry; c != nil {
		s, err := sentry.New(*c, sentry.WithLogger(a.Log))
		if err != nil {
			return fmt.Errorf("alerts.sentry: %w", err)
		}
		a.Alerts[s.Name()] = s
	}
	return nil
}

// alertWebhook receives a source's deliveries at /webhooks/<name>. Sentry
// gives a webhook one second to answer, so the answer comes before any
// work: the source verifies and reads the delivery, and each alert is
// handed to the engine behind the answer.
func (a *App) alertWebhook(src alerts.Source) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		answer := func(status int, msg string) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"status": msg})
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhook))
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
		msg := "accepted"
		for _, al := range d.Alerts {
			if !a.startAlert(r.Context(), src, al, d.DeliveryID) {
				a.Log.Warn("alert dropped: the server is working on as many alerts as it takes at once", "source", src.Name(),
					"issue", al.IssueID, "project", al.Project, "delivery", d.DeliveryID, "max", maxAlertWork)
				msg = "dropped"
			}
		}
		answer(http.StatusOK, msg)
	}
}

// startAlert hands one alert to the engine on a goroutine of its own, when
// fewer than maxAlertWork are at work. The work is detached from the
// request, which is answered at once.
func (a *App) startAlert(ctx context.Context, src alerts.Source, al alerts.Alert, deliveryID string) bool {
	a.alertOnce.Do(func() { a.alertSlots = make(chan struct{}, maxAlertWork) })
	select {
	case a.alertSlots <- struct{}{}:
	default:
		return false
	}
	a.alertWork.Add(1)
	go func() {
		defer a.alertWork.Done()
		defer func() { <-a.alertSlots }()
		err := a.Engine.HandleAlert(context.WithoutCancel(ctx), src, al, deliveryID)
		switch {
		case errors.Is(err, core.ErrRejected):
			a.Log.Info("alert not acted on", "source", src.Name(), "issue", al.IssueID, "project", al.Project, "reason", err)
		case err != nil:
			a.Log.Error("alert", "source", src.Name(), "issue", al.IssueID, "project", al.Project, "err", err)
		}
	}()
	return true
}
