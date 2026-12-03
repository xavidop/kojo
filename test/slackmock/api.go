package slackmock

import (
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf16"
)

// Slack's documented limits, enforced so that an adapter that breaks them
// fails against the mock as it would against Slack.
const (
	maxText        = 40000
	maxBlocks      = 50
	maxSectionText = 3000
	maxHeaderText  = 150
	maxButtonText  = 75
	maxID          = 255
	maxElements    = 25
	maxContext     = 10
)

// serveAPI answers a Web API call. Like Slack it always answers 200, with
// ok false and an error code when the call fails.
func (m *Mock) serveAPI(w http.ResponseWriter, r *http.Request) {
	method := r.PathValue("method")
	m.mu.Lock()
	m.calls[method]++
	m.mu.Unlock()
	params, err := apiParams(r)
	if err != nil {
		writeJSON(w, http.StatusOK, apiError("invalid_arguments"))
		return
	}
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if token == "" {
		token = params.Get("token")
	}

	var resp map[string]any
	switch {
	case token == "":
		resp = apiError("not_authed")
	case method == "apps.connections.open":
		resp = m.apiConnectionsOpen(r, token)
	case m.opts.BotToken != "" && token != m.opts.BotToken:
		resp = apiError("invalid_auth")
	default:
		switch method {
		case "auth.test":
			resp = map[string]any{
				"ok": true, "url": "https://slackmock.test/", "team": "slackmock", "user": "kojo",
				"team_id": TeamID, "user_id": BotUserID, "bot_id": BotID,
			}
		case "chat.postMessage":
			resp = m.apiPostMessage(params)
		case "chat.update":
			resp = m.apiUpdate(params)
		case "users.info":
			resp = m.apiUsersInfo(params)
		case "conversations.open":
			resp = m.apiConversationsOpen(params)
		default:
			resp = apiError("unknown_method")
		}
	}
	if code, failed := resp["error"]; failed {
		m.log.Warn("slackmock: api call failed", "method", method, "error", code)
	} else {
		m.log.Info("slackmock: api call", "method", method)
	}
	writeJSON(w, http.StatusOK, resp)
}

// apiParams reads the arguments of a call from the query, a form body or a
// JSON body.
func apiParams(r *http.Request) (url.Values, error) {
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if ct != "application/json" {
		if err := r.ParseForm(); err != nil {
			return nil, err
		}
		return r.Form, nil
	}
	params := r.URL.Query()
	var body map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && r.ContentLength > 0 {
		return nil, err
	}
	for k, raw := range body {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			params.Set(k, s)
		} else {
			params.Set(k, string(raw))
		}
	}
	return params, nil
}

func (m *Mock) apiPostMessage(p url.Values) map[string]any {
	channel := p.Get("channel")
	if channel == "" {
		return apiError("channel_not_found")
	}
	if strings.HasPrefix(channel, "U") || strings.HasPrefix(channel, "W") {
		channel = DMChannel(channel)
	}
	content, errCode := parseContent(p)
	if errCode != "" {
		return apiError(errCode)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	threadTS := p.Get("thread_ts")
	if threadTS != "" {
		root, ok := m.byRef[refKey(channel, threadTS)]
		if !ok {
			return apiError("thread_not_found")
		}
		// A reply to a reply lands in the reply's thread.
		if root.ThreadTS != "" {
			threadTS = root.ThreadTS
		}
	}
	msg := &stored{fromBot: true, user: BotUserID, Message: content}
	msg.Channel, msg.TS, msg.ThreadTS = channel, m.nextTS(), threadTS
	m.posted = append(m.posted, msg)
	m.byRef[refKey(channel, msg.TS)] = msg

	return map[string]any{"ok": true, "channel": channel, "ts": msg.TS, "message": wireMessage(msg)}
}

func (m *Mock) apiUpdate(p url.Values) map[string]any {
	content, errCode := parseContent(p)
	if errCode != "" {
		return apiError(errCode)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	msg, ok := m.byRef[refKey(p.Get("channel"), p.Get("ts"))]
	switch {
	case !ok:
		return apiError("message_not_found")
	case !msg.fromBot:
		return apiError("cant_update_message")
	}
	msg.Text, msg.Blocks, msg.BlockText, msg.Buttons = content.Text, content.Blocks, content.BlockText, content.Buttons
	msg.Updates++

	return map[string]any{"ok": true, "channel": msg.Channel, "ts": msg.TS, "text": msg.Text, "message": wireMessage(msg)}
}

func (m *Mock) apiUsersInfo(p url.Values) map[string]any {
	id := p.Get("user")
	if id == BotUserID {
		return map[string]any{"ok": true, "user": map[string]any{
			"id": BotUserID, "team_id": TeamID, "name": "kojo", "real_name": "kojo", "is_bot": true,
			"profile": map[string]any{"real_name": "kojo", "display_name": "kojo", "bot_id": BotID},
		}}
	}
	m.mu.Lock()
	u, ok := m.users[id]
	m.mu.Unlock()
	if !ok {
		return apiError("user_not_found")
	}
	return map[string]any{"ok": true, "user": map[string]any{
		"id": u.ID, "team_id": TeamID, "name": u.Name, "real_name": u.RealName, "is_bot": false,
		"profile": map[string]any{"real_name": u.RealName, "display_name": u.RealName, "email": u.Email},
	}}
}

func (m *Mock) apiConversationsOpen(p url.Values) map[string]any {
	if ch := p.Get("channel"); ch != "" {
		return map[string]any{"ok": true, "already_open": true, "channel": map[string]any{"id": ch, "is_im": true}}
	}
	users := strings.Split(p.Get("users"), ",")
	if len(users) != 1 || users[0] == "" {
		return apiError("users_list_not_supplied")
	}
	m.mu.Lock()
	_, ok := m.users[users[0]]
	m.mu.Unlock()
	if !ok {
		return apiError("user_not_found")
	}
	return map[string]any{"ok": true, "channel": map[string]any{"id": DMChannel(users[0]), "is_im": true, "user": users[0]}}
}

func (m *Mock) apiConnectionsOpen(r *http.Request, token string) map[string]any {
	if !strings.HasPrefix(token, "xapp-") || (m.opts.AppToken != "" && token != m.opts.AppToken) {
		return apiError("invalid_auth")
	}
	ticket := randomID(16)
	m.mu.Lock()
	m.tickets[ticket] = true
	m.mu.Unlock()

	scheme := "ws"
	if r.TLS != nil {
		scheme = "wss"
	}
	return map[string]any{"ok": true, "url": fmt.Sprintf("%s://%s/socket?ticket=%s", scheme, r.Host, ticket)}
}

// Block Kit, as far as the mock reads it.
type block struct {
	Type     string            `json:"type"`
	BlockID  string            `json:"block_id"`
	Text     *textObject       `json:"text"`
	Elements []json.RawMessage `json:"elements"`
}

type textObject struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type buttonElement struct {
	Type     string      `json:"type"`
	ActionID string      `json:"action_id"`
	Value    string      `json:"value"`
	Style    string      `json:"style"`
	Text     *textObject `json:"text"`
}

// parseContent reads and validates the text and blocks of a message. It
// returns the Slack error code of the first problem.
func parseContent(p url.Values) (Message, string) {
	msg := Message{Text: p.Get("text")}
	raw := strings.TrimSpace(p.Get("blocks"))
	if raw == "" || raw == "[]" {
		if msg.Text == "" {
			return msg, "no_text"
		}
		if length(msg.Text) > maxText {
			return msg, "msg_too_long"
		}
		return msg, ""
	}
	if length(msg.Text) > maxText {
		return msg, "msg_too_long"
	}

	var blocks []block
	if err := json.Unmarshal([]byte(raw), &blocks); err != nil || len(blocks) > maxBlocks {
		return msg, "invalid_blocks"
	}
	var lines []string
	actionIDs := map[string]bool{}
	for _, b := range blocks {
		if len(b.BlockID) > maxID {
			return msg, "invalid_blocks"
		}
		switch b.Type {
		case "header":
			if b.Text == nil || b.Text.Type != "plain_text" || b.Text.Text == "" || length(b.Text.Text) > maxHeaderText {
				return msg, "invalid_blocks"
			}
			lines = append(lines, b.Text.Text)
		case "section":
			if b.Text == nil || b.Text.Text == "" || length(b.Text.Text) > maxSectionText {
				return msg, "invalid_blocks"
			}
			lines = append(lines, b.Text.Text)
		case "context":
			if len(b.Elements) == 0 || len(b.Elements) > maxContext {
				return msg, "invalid_blocks"
			}
			for _, rawEl := range b.Elements {
				var t textObject
				if err := json.Unmarshal(rawEl, &t); err != nil || t.Text == "" || length(t.Text) > maxSectionText {
					return msg, "invalid_blocks"
				}
				lines = append(lines, t.Text)
			}
		case "actions":
			if len(b.Elements) == 0 || len(b.Elements) > maxElements {
				return msg, "invalid_blocks"
			}
			for _, rawEl := range b.Elements {
				var el buttonElement
				if err := json.Unmarshal(rawEl, &el); err != nil || el.Type != "button" {
					return msg, "invalid_blocks"
				}
				switch {
				case el.Text == nil || el.Text.Type != "plain_text" || el.Text.Text == "" || length(el.Text.Text) > maxButtonText,
					el.ActionID == "" || len(el.ActionID) > maxID || actionIDs[el.ActionID],
					el.Style != "" && el.Style != "primary" && el.Style != "danger":
					return msg, "invalid_blocks"
				}
				actionIDs[el.ActionID] = true
				msg.Buttons = append(msg.Buttons, Button{
					BlockID: b.BlockID, ActionID: el.ActionID, Value: el.Value, Label: el.Text.Text, Style: el.Style,
				})
			}
		case "divider":
		default:
			return msg, "invalid_blocks"
		}
	}
	msg.Blocks = json.RawMessage(raw)
	msg.BlockText = strings.Join(lines, "\n")
	return msg, ""
}

// wireMessage is a message as Slack's API and payloads show it.
func wireMessage(s *stored) map[string]any {
	msg := map[string]any{"type": "message", "user": s.user, "text": s.Text, "ts": s.TS}
	if s.fromBot {
		msg["bot_id"] = BotID
		msg["app_id"] = AppID
	}
	if s.ThreadTS != "" {
		msg["thread_ts"] = s.ThreadTS
	}
	if len(s.Blocks) > 0 {
		msg["blocks"] = s.Blocks
	}
	return msg
}

// length counts in UTF-16 code units, the strictest reading of Slack's
// character limits.
func length(s string) int { return len(utf16.Encode([]rune(s))) }

func apiError(code string) map[string]any { return map[string]any{"ok": false, "error": code} }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
