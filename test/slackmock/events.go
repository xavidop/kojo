package slackmock

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/surfaces/chat"
)

// errNotFound marks a message, button or event the mock does not have.
var errNotFound = errors.New("not found")

// Paths of the kōjō Slack adapter in http mode.
const (
	eventsPath      = "/slack/events"
	interactivePath = "/slack/interactive"
)

// SendMention posts "@kojo <text>" in a channel as the given user and
// delivers the app_mention event to kōjō. It fails when kōjō does not
// acknowledge the event.
func (m *Mock) SendMention(channel, user, text string) (Sent, error) {
	return m.send(channel, "", user, text)
}

// SendDM posts a direct message to the bot as the given user and delivers
// the message event to kōjō.
func (m *Mock) SendDM(user, text string) (Sent, error) {
	return m.send(DMChannel(user), "", user, text)
}

// SendReply posts a reply in an existing thread: a mention in a channel, a
// plain message in a DM channel (D…).
func (m *Mock) SendReply(channel, threadTS, user, text string) (Sent, error) {
	if threadTS == "" {
		return Sent{}, errors.New("slackmock: a reply needs the thread's ts")
	}
	return m.send(channel, threadTS, user, text)
}

// send records a user's message and delivers its event.
func (m *Mock) send(channel, threadTS, user, text string) (Sent, error) {
	if channel == "" || user == "" {
		return Sent{}, errors.New("slackmock: a message needs a channel and a user")
	}
	direct := strings.HasPrefix(channel, "D")

	m.mu.Lock()
	m.user(user)
	if threadTS != "" {
		if _, ok := m.byRef[refKey(channel, threadTS)]; !ok {
			m.mu.Unlock()
			return Sent{}, fmt.Errorf("slackmock: no message %s in %s to reply to: %w", threadTS, channel, errNotFound)
		}
	}
	ts := m.nextTS()
	sent := Sent{EventID: "Ev" + strings.ToUpper(randomID(5)), Channel: channel, TS: ts, ThreadTS: threadTS}

	inner := map[string]any{"user": user, "ts": ts, "event_ts": ts, "channel": channel, "team": TeamID}
	if direct {
		inner["type"], inner["channel_type"], inner["text"] = "message", "im", text
	} else {
		text = "<@" + BotUserID + "> " + text
		inner["type"], inner["text"] = "app_mention", text
	}
	if threadTS != "" {
		inner["thread_ts"] = threadTS
	}
	m.byRef[refKey(channel, ts)] = &stored{
		user:    user,
		Message: Message{Channel: channel, TS: ts, ThreadTS: threadTS, Text: text},
	}
	m.mu.Unlock()

	body, err := json.Marshal(map[string]any{
		"token":      "slackmock",
		"team_id":    TeamID,
		"api_app_id": AppID,
		"type":       "event_callback",
		"event_id":   sent.EventID,
		"event_time": time.Now().Unix(),
		"event":      inner,
		"authorizations": []map[string]any{
			{"team_id": TeamID, "user_id": BotUserID, "is_bot": true},
		},
	})
	if err != nil {
		return Sent{}, err
	}
	m.mu.Lock()
	m.events[sent.EventID] = event{body: body}
	m.mu.Unlock()

	return sent, m.deliverEvent(body, 0)
}

// Redeliver sends an event again, the way Slack retries one it believes was
// not received: same event ID, with X-Slack-Retry-Num set.
func (m *Mock) Redeliver(eventID string) error {
	m.mu.Lock()
	ev, ok := m.events[eventID]
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("slackmock: event %q: %w", eventID, errNotFound)
	}
	return m.deliverEvent(ev.body, 1)
}

// ClickButton clicks the button with the given value on a message kōjō
// posted, as the given user, and delivers the block_actions payload to kōjō.
// It fails when the message has no such button.
func (m *Mock) ClickButton(ref chat.MessageRef, value, user string) error {
	m.mu.Lock()
	msg, ok := m.byRef[refKey(ref.Thread.Channel, ref.MessageID)]
	if !ok || !msg.fromBot {
		m.mu.Unlock()
		return fmt.Errorf("slackmock: message %s in %s: %w", ref.MessageID, ref.Thread.Channel, errNotFound)
	}
	var button *Button
	for i := range msg.Buttons {
		if msg.Buttons[i].Value == value {
			button = &msg.Buttons[i]
			break
		}
	}
	if button == nil {
		m.mu.Unlock()
		return fmt.Errorf("slackmock: button %q on message %s: %w", value, ref.MessageID, errNotFound)
	}
	u := m.user(user)
	actionTS := m.nextTS()

	container := map[string]any{
		"type": "message", "message_ts": msg.TS, "channel_id": msg.Channel, "is_ephemeral": false,
	}
	if msg.ThreadTS != "" {
		container["thread_ts"] = msg.ThreadTS
	}
	action := map[string]any{
		"type": "button", "action_id": button.ActionID, "block_id": button.BlockID, "value": button.Value,
		"text": map[string]any{"type": "plain_text", "text": button.Label, "emoji": true}, "action_ts": actionTS,
	}
	if button.Style != "" {
		action["style"] = button.Style
	}
	payload := map[string]any{
		"type":         "block_actions",
		"token":        "slackmock",
		"api_app_id":   AppID,
		"trigger_id":   randomID(12),
		"response_url": "https://slackmock.test/actions/" + randomID(6),
		"team":         map[string]any{"id": TeamID, "domain": "slackmock"},
		"user":         map[string]any{"id": u.ID, "username": u.Name, "name": u.Name, "team_id": TeamID},
		"channel":      map[string]any{"id": msg.Channel, "name": "mock"},
		"container":    container,
		"message":      wireMessage(msg),
		"actions":      []any{action},
	}
	m.mu.Unlock()

	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if s := m.liveSocket(); s != nil {
		return m.deliverSocket(s, "interactive", body, 0)
	}
	form := url.Values{"payload": {string(body)}}
	return m.deliverHTTP(interactivePath, "application/x-www-form-urlencoded", []byte(form.Encode()), 0)
}

// VerifyURL sends kōjō the url_verification challenge Slack sends when a
// request URL is saved, and checks that the challenge comes back.
func (m *Mock) VerifyURL() error {
	challenge := randomID(16)
	body, err := json.Marshal(map[string]string{"token": "slackmock", "type": "url_verification", "challenge": challenge})
	if err != nil {
		return err
	}
	resp, err := m.post(eventsPath, "application/json", body, 0)
	if err != nil {
		return err
	}
	if !strings.Contains(resp, challenge) {
		return fmt.Errorf("slackmock: kōjō did not answer the challenge, it said %q", resp)
	}
	return nil
}

// deliverEvent sends an Events API body over Socket Mode when a connection
// is open, over HTTP otherwise.
func (m *Mock) deliverEvent(body []byte, retry int) error {
	if s := m.liveSocket(); s != nil {
		return m.deliverSocket(s, "events_api", body, retry)
	}
	return m.deliverHTTP(eventsPath, "application/json", body, retry)
}

func (m *Mock) deliverHTTP(path, contentType string, body []byte, retry int) error {
	_, err := m.post(path, contentType, body, retry)
	return err
}

// post sends a signed request to kōjō and returns the response body. A
// status other than 2xx is an error.
func (m *Mock) post(path, contentType string, body []byte, retry int) (string, error) {
	m.mu.Lock()
	base := m.kojoURL
	m.mu.Unlock()
	if base == "" {
		return "", errors.New("slackmock: no kōjō URL to deliver to and no Socket Mode connection")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("User-Agent", "Slackbot 1.0 (+https://api.slack.com/robots)")
	req.Header.Set("X-Slack-Request-Timestamp", timestamp)
	req.Header.Set("X-Slack-Signature", Sign(m.opts.SigningSecret, timestamp, body))
	if retry > 0 {
		req.Header.Set("X-Slack-Retry-Num", strconv.Itoa(retry))
		req.Header.Set("X-Slack-Retry-Reason", "http_timeout")
	}

	resp, err := m.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("slackmock: deliver to %s: %w", base+path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	answer, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	m.log.Info("slackmock: delivered", "path", path, "status", resp.StatusCode, "retry", retry)
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return "", fmt.Errorf("slackmock: %s answered %d: %s", base+path, resp.StatusCode, strings.TrimSpace(string(answer)))
	}
	return string(answer), nil
}
