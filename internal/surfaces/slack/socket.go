package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	slackapi "github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
	"github.com/slack-go/slack/socketmode"

	"github.com/xavidop/kojo/internal/surfaces/chat"
)

// ackTimeout bounds the queueing of one Socket Mode acknowledgement.
const ackTimeout = 5 * time.Second

// Run holds the adapter's connection until ctx ends, then returns nil.
//
// In socket mode it keeps a Socket Mode connection open: it reconnects when
// the connection drops or Slack asks for it, and acknowledges every envelope
// the Handler accepted. It returns an error only when Slack refuses the
// app-level token, which no retry fixes. In http mode there is no connection
// to hold: Run blocks on ctx.
func (a *Adapter) Run(ctx context.Context, h chat.Handler) error {
	if a.mode != ModeSocket {
		<-ctx.Done()
		return nil
	}
	if h == nil {
		return errors.New("slack: Run needs a handler")
	}
	for {
		err := a.runSocket(ctx, h)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil && !errors.Is(err, context.Canceled) {
			// socketmode retries what can be retried by itself; what it
			// returns is a refused token or a wrong API URL.
			return fmt.Errorf("slack: socket mode: %w", err)
		}
		a.log.Warn("slack: socket mode stopped, starting it again", "error", err, "in", a.restartDelay)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(a.restartDelay):
		}
	}
}

// runSocket runs one Socket Mode client until it gives up or ctx ends.
func (a *Adapter) runSocket(ctx context.Context, h chat.Handler) error {
	opts := []socketmode.Option{socketmode.OptionLog(logOutput{a.log})}
	if a.pingInterval > 0 {
		opts = append(opts, socketmode.OptionPingInterval(a.pingInterval))
	}
	client := socketmode.New(a.api, opts...)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case evt := <-client.Events:
				a.onSocketEvent(ctx, &wg, client, evt, h)
			}
		}
	})

	err := client.RunContext(ctx)
	cancel()
	wg.Wait()
	return err
}

// onSocketEvent handles one event of the Socket Mode client. Events and
// clicks are handled on their own goroutine, so that a slow user lookup does
// not delay the acknowledgement of the envelopes behind it.
func (a *Adapter) onSocketEvent(ctx context.Context, wg *sync.WaitGroup, client *socketmode.Client, evt socketmode.Event, h chat.Handler) {
	switch evt.Type {
	case socketmode.EventTypeConnecting:
		a.log.Debug("slack: socket mode connecting")
	case socketmode.EventTypeConnected:
		a.log.Info("slack: socket mode connected")
	case socketmode.EventTypeHello:
		a.log.Debug("slack: socket mode hello")
	case socketmode.EventTypeConnectionError, socketmode.EventTypeIncomingError, socketmode.EventTypeInvalidAuth:
		a.log.Warn("slack: socket mode error", "type", string(evt.Type), "detail", eventDetail(evt.Data))
	case socketmode.EventTypeErrorWriteFailed:
		if e, ok := evt.Data.(*socketmode.ErrorWriteFailed); ok {
			a.log.Warn("slack: socket mode write failed", "error", e.Cause)
		}

	case socketmode.EventTypeErrorBadMessage:
		// An envelope slack-go could not parse, such as an event type the
		// app is not meant to receive. Acknowledge it or Slack repeats it.
		e, ok := evt.Data.(*socketmode.ErrorBadMessage)
		if !ok {
			return
		}
		var env struct {
			EnvelopeID string `json:"envelope_id"`
		}
		_ = json.Unmarshal(e.Message, &env)
		a.log.Debug("slack: socket mode message ignored", "error", e.Cause)
		a.ack(ctx, client, env.EnvelopeID)

	case socketmode.EventTypeEventsAPI:
		ev, ok := evt.Data.(slackevents.EventsAPIEvent)
		if !ok || evt.Request == nil {
			return
		}
		req := *evt.Request
		if req.RetryAttempt > 0 {
			a.log.Debug("slack: event redelivered", "retry", req.RetryAttempt, "reason", req.RetryReason)
		}
		wg.Go(func() {
			if err := a.handleEvent(ctx, ev, h); err != nil {
				a.log.Error("slack: the handler refused an event, Slack will retry", "error", err)
				return
			}
			a.ack(ctx, client, req.EnvelopeID)
		})

	case socketmode.EventTypeInteractive:
		cb, ok := evt.Data.(slackapi.InteractionCallback)
		if !ok || evt.Request == nil {
			return
		}
		req := *evt.Request
		wg.Go(func() {
			if err := a.handleInteraction(ctx, cb, h); err != nil {
				a.log.Error("slack: the handler refused a click", "error", err)
				return
			}
			a.ack(ctx, client, req.EnvelopeID)
		})

	default:
		// Slash commands and anything else the adapter does not use.
		if evt.Request != nil {
			a.ack(ctx, client, evt.Request.EnvelopeID)
		}
	}
}

// ack acknowledges an envelope.
func (a *Adapter) ack(ctx context.Context, client *socketmode.Client, envelopeID string) {
	if envelopeID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, ackTimeout)
	defer cancel()
	if err := client.AckCtx(ctx, envelopeID, nil); err != nil {
		a.log.Warn("slack: socket mode ack failed", "envelope", envelopeID, "error", err)
	}
}

// eventDetail describes the payload of a Socket Mode client event for a log
// line.
func eventDetail(data any) string {
	switch d := data.(type) {
	case nil:
		return ""
	case error:
		return d.Error()
	default:
		return fmt.Sprintf("%+v", d)
	}
}
