package slack

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	slackapi "github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"

	"github.com/xavidop/kojo/internal/surfaces/chat"
)

const (
	headerSignature   = "X-Slack-Signature"
	headerTimestamp   = "X-Slack-Request-Timestamp"
	headerRetryNum    = "X-Slack-Retry-Num"
	headerRetryReason = "X-Slack-Retry-Reason"

	// signatureTolerance is how far a request's timestamp may be from now.
	signatureTolerance = 5 * time.Minute
	// maxBody bounds a request body. Slack's payloads are a few kilobytes;
	// an interaction carries the whole message it came from.
	maxBody = 1 << 20
)

var (
	errNoSignature    = errors.New("the signature headers are missing")
	errBadTimestamp   = errors.New("the request timestamp is not a number")
	errStaleTimestamp = errors.New("the request timestamp is more than 5 minutes from now")
	errBadSignature   = errors.New("the signature does not match")
)

// Routes returns the handlers to mount on the public server: /slack/events
// and /slack/interactive in http mode, none in socket mode.
func (a *Adapter) Routes(h chat.Handler) map[string]http.Handler {
	if a.mode != ModeHTTP {
		return nil
	}
	return map[string]http.Handler{
		EventsPath:      a.signed(func(w http.ResponseWriter, r *http.Request, body []byte) { a.serveEvent(w, r, body, h) }),
		InteractivePath: a.signed(func(w http.ResponseWriter, r *http.Request, body []byte) { a.serveInteraction(w, r, body, h) }),
	}
}

// signed reads the body of a POST and calls next only when the body carries
// a valid Slack signature.
func (a *Adapter) signed(next func(http.ResponseWriter, *http.Request, []byte)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
				http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "cannot read the request body", http.StatusBadRequest)
			return
		}
		if err := verifySignature(a.cfg.SigningSecret, r.Header, body, a.now()); err != nil {
			a.log.Warn("slack: request rejected", "path", r.URL.Path, "reason", err.Error())
			http.Error(w, "invalid signature", http.StatusUnauthorized)
			return
		}
		next(w, r, body)
	})
}

// verifySignature checks a request against Slack's v0 signing scheme: the
// signature is the HMAC-SHA256 of "v0:<timestamp>:<body>" keyed with the
// signing secret, and the timestamp must be within 5 minutes of now.
func verifySignature(secret string, header http.Header, body []byte, now time.Time) error {
	signature, timestamp := header.Get(headerSignature), header.Get(headerTimestamp)
	if secret == "" || signature == "" || timestamp == "" {
		return errNoSignature
	}
	sec, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return errBadTimestamp
	}
	if now.Sub(time.Unix(sec, 0)).Abs() > signatureTolerance {
		return errStaleTimestamp
	}
	hexSum, ok := strings.CutPrefix(signature, "v0=")
	if !ok {
		return errBadSignature
	}
	got, err := hex.DecodeString(hexSum)
	if err != nil {
		return errBadSignature
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("v0:" + timestamp + ":"))
	mac.Write(body)
	if !hmac.Equal(got, mac.Sum(nil)) {
		return errBadSignature
	}
	return nil
}

// serveEvent answers an Events API request: the URL verification challenge,
// or an event, which is acknowledged once the Handler has it.
func (a *Adapter) serveEvent(w http.ResponseWriter, r *http.Request, body []byte, h chat.Handler) {
	var outer struct {
		Type      string `json:"type"`
		Challenge string `json:"challenge"`
	}
	if err := json.Unmarshal(body, &outer); err != nil {
		http.Error(w, "the body is not JSON", http.StatusBadRequest)
		return
	}

	switch outer.Type {
	case slackevents.URLVerification:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(slackevents.ChallengeResponse{Challenge: outer.Challenge})
		return
	case slackevents.CallbackEvent:
		// Handled below.
	default:
		// app_rate_limited and whatever Slack adds later: nothing to do.
		a.log.Warn("slack: unhandled Events API request", "type", outer.Type)
		w.WriteHeader(http.StatusOK)
		return
	}

	if n := r.Header.Get(headerRetryNum); n != "" {
		a.log.Debug("slack: event redelivered", "retry", n, "reason", r.Header.Get(headerRetryReason))
	}
	ev, err := slackevents.ParseEvent(body, slackevents.OptionNoVerifyToken())
	if err != nil {
		// An event type the adapter is not subscribed to. Answering 200
		// keeps Slack from sending it again.
		a.log.Debug("slack: event ignored", "error", err)
		w.WriteHeader(http.StatusOK)
		return
	}
	if err := a.handleEvent(r.Context(), ev, h); err != nil {
		a.log.Error("slack: the handler refused an event, Slack will retry", "error", err)
		http.Error(w, "the event could not be accepted", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// serveInteraction answers a click on a button.
func (a *Adapter) serveInteraction(w http.ResponseWriter, r *http.Request, body []byte, h chat.Handler) {
	form, err := url.ParseQuery(string(body))
	if err != nil || form.Get("payload") == "" {
		http.Error(w, "the body has no payload", http.StatusBadRequest)
		return
	}
	var cb slackapi.InteractionCallback
	if err := json.Unmarshal([]byte(form.Get("payload")), &cb); err != nil {
		http.Error(w, "the payload is not an interaction", http.StatusBadRequest)
		return
	}
	if err := a.handleInteraction(r.Context(), cb, h); err != nil {
		a.log.Error("slack: the handler refused a click", "error", err)
		http.Error(w, "the click could not be accepted", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// message is the part of an app_mention or message event the adapter uses.
type message struct {
	channel  string
	user     string
	botID    string
	text     string
	ts       string
	threadTS string
	direct   bool
}

// handleEvent turns an event into a chat.Incoming and hands it to the
// Handler. It returns nil for events it ignores and for duplicates, and the
// Handler's error when the Handler refused the message.
func (a *Adapter) handleEvent(ctx context.Context, ev slackevents.EventsAPIEvent, h chat.Handler) error {
	var m message
	switch e := ev.InnerEvent.Data.(type) {
	case *slackevents.AppMentionEvent:
		m = message{channel: e.Channel, user: e.User, botID: e.BotID, text: e.Text, ts: e.TimeStamp, threadTS: e.ThreadTimeStamp}
	case *slackevents.MessageEvent:
		if e.ChannelType != slackevents.ChannelTypeIM {
			// Channel messages only count when they mention the bot, and
			// those arrive as app_mention.
			return nil
		}
		switch e.SubType {
		case "", "file_share", "thread_broadcast":
			// A message a person wrote.
		default:
			// Edits, deletions, joins and other bookkeeping.
			return nil
		}
		m = message{channel: e.Channel, user: e.User, botID: e.BotID, text: e.Text, ts: e.TimeStamp, threadTS: e.ThreadTimeStamp, direct: true}
	default:
		return nil
	}
	if m.channel == "" || m.ts == "" || m.user == "" {
		return nil
	}

	var keys []string
	if cb, ok := ev.Data.(*slackevents.EventsAPICallbackEvent); ok && cb.EventID != "" {
		keys = append(keys, "event:"+cb.EventID)
	}
	// The same message can come as two events (a mention inside a DM).
	keys = append(keys, "message:"+m.channel+":"+m.ts)

	// Everything that may call Slack (who am I, who is the sender) happens
	// inside accept, so that a slow API does not hold the acknowledgement.
	return a.accept(ctx, keys, func(ctx context.Context) error {
		self, known := a.self(ctx)
		switch {
		case known && (m.user == self.userID || (m.botID != "" && m.botID == self.botID)):
			return nil // the bot's own message
		case !known && m.botID != "":
			// Without knowing who the bot is, any bot message could be its own.
			return nil
		}

		text := m.text
		if known || !m.direct {
			// Not knowing its own ID, the bot can only tell its mention by
			// position, which holds for app_mention and not for a DM.
			text = stripMention(text, self.userID)
		}
		thread := m.threadTS
		if thread == "" {
			thread = m.ts
		}
		user := a.lookupUser(ctx, m.user)
		return h.OnMessage(ctx, chat.Incoming{
			Thread:    chat.Thread{Surface: Surface, Channel: m.channel, ThreadID: thread},
			MessageID: m.ts,
			UserID:    m.user,
			UserName:  user.name,
			UserEmail: user.email,
			Text:      strings.TrimSpace(fromSlackText(text)),
			Direct:    m.direct,
		})
	})
}

// handleInteraction turns a click on an approval button into a chat.Action.
// Other interactions are ignored.
func (a *Adapter) handleInteraction(ctx context.Context, cb slackapi.InteractionCallback, h chat.Handler) error {
	if cb.Type != slackapi.InteractionTypeBlockActions {
		return nil
	}
	var click *slackapi.BlockAction
	for _, act := range cb.ActionCallback.BlockActions {
		if act != nil && strings.HasPrefix(act.BlockID, approvalBlockPrefix) {
			click = act
			break
		}
	}
	if click == nil {
		return nil
	}
	value := click.Value
	if value == "" {
		value = strings.TrimPrefix(click.ActionID, optionActionPrefix)
	}

	channel := firstNonEmpty(cb.Container.ChannelID, cb.Channel.ID)
	ts := firstNonEmpty(cb.Container.MessageTs, cb.Message.Timestamp)
	// A click in a thread stays in the thread; a click on a top-level
	// message starts one under it.
	thread := firstNonEmpty(cb.Container.ThreadTs, cb.Message.ThreadTimestamp, ts)

	var keys []string
	if cb.TriggerID != "" {
		keys = append(keys, "trigger:"+cb.TriggerID)
	}
	return a.accept(ctx, keys, func(ctx context.Context) error {
		user := a.lookupUser(ctx, cb.User.ID)
		return h.OnAction(ctx, chat.Action{
			ApprovalID: strings.TrimPrefix(click.BlockID, approvalBlockPrefix),
			Value:      value,
			UserID:     cb.User.ID,
			UserName:   firstNonEmpty(user.name, cb.User.Name),
			UserEmail:  user.email,
			Message: chat.MessageRef{
				Thread:    chat.Thread{Surface: Surface, Channel: channel, ThreadID: thread},
				MessageID: ts,
			},
		})
	})
}

// accept runs work for a request identified by keys, unless one of the keys
// was accepted before: then the request is a duplicate and accept returns
// nil without running anything.
//
// It waits for work up to the ack budget. When work fails in that time the
// keys are forgotten and the error is returned, so that the caller does not
// acknowledge the request and Slack's retry is handled afresh. When work
// takes longer, accept returns nil and work finishes in the background: it
// is detached from ctx, which ends with the HTTP request.
func (a *Adapter) accept(ctx context.Context, keys []string, work func(context.Context) error) error {
	claimed := make([]string, 0, len(keys))
	for _, k := range keys {
		if !a.seen.addIfAbsent(k, struct{}{}) {
			a.log.Debug("slack: duplicate dropped", "key", k)
			return nil
		}
		claimed = append(claimed, k)
	}

	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), workTimeout)
	done := make(chan error, 1)
	go func() {
		defer cancel()
		defer func() {
			if p := recover(); p != nil {
				done <- fmt.Errorf("slack: the handler panicked: %v", p)
			}
		}()
		done <- work(wctx)
	}()

	timer := time.NewTimer(a.ackBudget)
	defer timer.Stop()
	select {
	case err := <-done:
		if err != nil {
			for _, k := range claimed {
				a.seen.remove(k)
			}
		}
		return err
	case <-timer.C:
		go func() {
			if err := <-done; err != nil {
				a.log.Error("slack: handling failed after the request was acknowledged", "error", err)
			}
		}()
		return nil
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
