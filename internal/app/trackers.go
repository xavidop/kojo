package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/surfaces/asana"
	"github.com/xavidop/kojo/internal/surfaces/jira"
	"github.com/xavidop/kojo/internal/surfaces/linear"
	"github.com/xavidop/kojo/internal/surfaces/tracker"
)

// buildTrackers creates the configured issue trackers.
func (a *App) buildTrackers() error {
	b := a.Boot
	if c := b.Trackers.Linear; c != nil {
		t, err := linear.New(*c, linear.WithLogger(a.Log))
		if err != nil {
			return fmt.Errorf("trackers.linear: %w", err)
		}
		a.Trackers[t.Name()] = t
	}
	if c := b.Trackers.Jira; c != nil {
		t, err := jira.New(*c, jira.WithLogger(a.Log))
		if err != nil {
			return fmt.Errorf("trackers.jira: %w", err)
		}
		a.Trackers[t.Name()] = t
	}
	if c := b.Trackers.Asana; c != nil {
		t, err := asana.New(*c, asana.WithLogger(a.Log))
		if err != nil {
			return fmt.Errorf("trackers.asana: %w", err)
		}
		a.Trackers[t.Name()] = t
	}
	return nil
}

// trackerWebhook receives a tracker's deliveries at /webhooks/<name>. The
// tracker verifies the signature; the engine decides whether each event
// becomes work. An event kōjō ignores is still a successful delivery, so
// the tracker does not retry or disable the webhook.
func (a *App) trackerWebhook(t tracker.Tracker) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhook))
		if err != nil {
			http.Error(w, "body too large or unreadable", http.StatusRequestEntityTooLarge)
			return
		}
		d, err := t.ParseWebhook(r, body)
		answer := func(status int, msg string) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"status": msg})
		}
		switch {
		case errors.Is(err, tracker.ErrBadSignature):
			a.Log.Warn("webhook with a bad signature", "tracker", t.Name(), "remote", r.RemoteAddr, "err", err)
			answer(http.StatusUnauthorized, "signature does not verify")
			return
		case errors.Is(err, tracker.ErrIgnored):
			answer(http.StatusOK, "ignored")
			return
		case err != nil:
			a.Log.Error("webhook", "tracker", t.Name(), "err", err)
			answer(http.StatusInternalServerError, "could not read the event")
			return
		}
		for k, v := range d.Reply {
			w.Header()[k] = v
		}
		// Linear and Asana count only 200 (Asana also 204) as delivered.
		status, msg := http.StatusOK, "accepted"
		for _, ev := range d.Events {
			// The delivery is acknowledged whatever happens next, so the
			// work is detached from the request.
			err := a.Engine.HandleTicketEvent(context.WithoutCancel(r.Context()), t, ev)
			switch {
			case errors.Is(err, core.ErrRejected):
				msg = err.Error()
			case err != nil:
				a.Log.Error("webhook", "tracker", t.Name(), "kind", ev.Kind, "ticket", ev.TicketID, "err", err)
				status, msg = http.StatusInternalServerError, "could not handle the event"
			}
		}
		answer(status, msg)
	}
}
