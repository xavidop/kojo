package discordmock

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Discord's limits and flags the mock enforces.
const (
	maxContent  = 2000
	maxLabel    = 80
	maxCustomID = 100
	maxRows     = 5
	maxPerRow   = 5

	flagSuppressEmbeds        = 1 << 2
	flagSuppressNotifications = 1 << 12

	typeDefault = 0
	typeReply   = 19
)

// wireComponent is an action row or a button of a request.
type wireComponent struct {
	Type       int             `json:"type"`
	Style      int             `json:"style,omitempty"`
	Label      string          `json:"label,omitempty"`
	CustomID   string          `json:"custom_id,omitempty"`
	Components []wireComponent `json:"components,omitempty"`
}

// messageRequest is the body of a message create or edit.
type messageRequest struct {
	Content         *string `json:"content"`
	AllowedMentions *struct {
		Parse       []string `json:"parse"`
		RepliedUser bool     `json:"replied_user"`
	} `json:"allowed_mentions"`
	MessageReference *struct {
		MessageID       string `json:"message_id"`
		FailIfNotExists *bool  `json:"fail_if_not_exists"`
	} `json:"message_reference"`
	Components *[]wireComponent `json:"components"`
	Flags      *int             `json:"flags"`
}

// apiFault is an error answer of the API.
type apiFault struct {
	status  int
	code    int
	message string
}

func fault(status, code int, message string) *apiFault { return &apiFault{status, code, message} }

func (m *Mock) registerAPI() {
	m.mux.HandleFunc("/api/v10/", m.serveAPI)
}

// routeOf names a call: the method and the path with :id for IDs and :token
// for interaction tokens.
func routeOf(method string, seg []string) string {
	out := make([]string, len(seg))
	for i, s := range seg {
		switch {
		case i == 2 && (seg[0] == "interactions" || seg[0] == "webhooks"):
			out[i] = ":token"
		case s != "" && strings.Trim(s, "0123456789") == "":
			out[i] = ":id"
		default:
			out[i] = s
		}
	}
	return method + " /" + strings.Join(out, "/")
}

func (m *Mock) serveAPI(w http.ResponseWriter, r *http.Request) {
	seg := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v10"), "/"), "/")
	route := routeOf(r.Method, seg)
	interaction := seg[0] == "interactions" || seg[0] == "webhooks"

	m.mu.Lock()
	m.calls[route]++
	if ua := r.Header.Get("User-Agent"); !slices.Contains(m.agents, ua) {
		m.agents = append(m.agents, ua)
	}
	var wait time.Duration
	global := false
	if l := m.limits[route]; l != nil && l.remaining > 0 {
		l.remaining--
		wait, global = l.retryAfter, l.global
	} else if until := m.exhaust[route]; time.Now().Before(until) {
		wait = time.Until(until)
	}
	if wait > 0 {
		m.limited[route]++
	}
	m.mu.Unlock()
	m.log.Debug("discordmock: api call", "route", route, "rate_limited", wait > 0)

	if wait > 0 {
		writeRateLimit(w, wait, global)
		return
	}
	if !strings.HasPrefix(r.Header.Get("User-Agent"), "DiscordBot (") {
		writeFault(w, fault(http.StatusBadRequest, 0, "the User-Agent is not of the form DiscordBot ($url, $version)"))
		return
	}
	if !interaction && !m.authorized(r.Header.Get("Authorization")) {
		writeFault(w, fault(http.StatusUnauthorized, 0, "401: Unauthorized"))
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		writeFault(w, fault(http.StatusRequestEntityTooLarge, 0, "request entity too large"))
		return
	}

	status, answer, f := m.call(route, seg, body, r.Host)
	if f != nil {
		writeFault(w, f)
		return
	}

	// A bucket a test asked to exhaust reports it on this answer.
	m.mu.Lock()
	if d, ok := m.exhaustD[route]; ok {
		delete(m.exhaustD, route)
		m.exhaust[route] = time.Now().Add(d)
		w.Header().Set("X-RateLimit-Limit", "5")
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset-After", strconv.FormatFloat(d.Seconds(), 'f', 3, 64))
		w.Header().Set("X-RateLimit-Bucket", "mockbucket")
	}
	m.mu.Unlock()

	if status == http.StatusNoContent {
		w.WriteHeader(status)
		return
	}
	writeJSON(w, status, answer)
}

// call runs one API call and returns the status and the answer. host is the
// host the request came to: the gateway is served on the same one.
func (m *Mock) call(route string, seg []string, body []byte, host string) (int, any, *apiFault) {
	m.mu.Lock()
	defer m.mu.Unlock()

	switch route {
	case "GET /users/@me":
		return http.StatusOK, userObject(botUser()), nil

	case "GET /applications/@me":
		return http.StatusOK, map[string]any{"id": ApplicationID, "name": BotUsername, "bot_public": false}, nil

	case "GET /gateway/bot":
		remaining, reset := 1000, time.Duration(0)
		if m.sessionStarts >= 0 {
			remaining, reset = m.sessionStarts, m.sessionResetAfter
		}
		return http.StatusOK, map[string]any{
			"url":    "ws://" + host + gatewayPath,
			"shards": 1,
			"session_start_limit": map[string]any{
				"total": 1000, "remaining": remaining, "reset_after": reset.Milliseconds(), "max_concurrency": 1,
			},
		}, nil

	case "GET /guilds/:id":
		if seg[1] != m.opts.Guild.ID {
			return 0, nil, fault(http.StatusNotFound, 10004, "Unknown Guild")
		}
		roles := []map[string]any{{"id": m.opts.Guild.ID, "name": "@everyone"}}
		for _, r := range m.opts.Guild.Roles {
			roles = append(roles, map[string]any{"id": r.ID, "name": r.Name})
		}
		return http.StatusOK, map[string]any{"id": m.opts.Guild.ID, "name": m.opts.Guild.Name, "roles": roles}, nil

	case "GET /guilds/:id/members/:id":
		if seg[1] != m.opts.Guild.ID {
			return 0, nil, fault(http.StatusNotFound, 10004, "Unknown Guild")
		}
		u, ok := m.users[seg[3]]
		if !ok || u.Outside {
			return 0, nil, fault(http.StatusNotFound, 10007, "Unknown Member")
		}
		member := memberObject(u)
		member["user"] = userObject(u)
		return http.StatusOK, member, nil

	case "POST /users/@me/channels":
		var req struct {
			RecipientID string `json:"recipient_id"`
		}
		if json.Unmarshal(body, &req) != nil || req.RecipientID == "" {
			return 0, nil, fault(http.StatusBadRequest, 50035, "Invalid Form Body")
		}
		if _, ok := m.users[req.RecipientID]; !ok {
			return 0, nil, fault(http.StatusBadRequest, 50033, "Invalid Recipient(s)")
		}
		return http.StatusOK, map[string]any{"id": m.dmChannel(req.RecipientID), "type": 1}, nil

	case "POST /channels/:id/messages":
		return m.createMessage(seg[1], body)

	case "PATCH /channels/:id/messages/:id":
		return m.editMessage(seg[1], seg[3], body)

	case "POST /interactions/:id/:token/callback":
		return m.interactionCallback(seg[1], seg[2], body)

	case "POST /webhooks/:id/:token":
		return m.followup(seg[1], seg[2], body)
	}
	return 0, nil, fault(http.StatusNotFound, 0, "404: Not Found")
}

func (m *Mock) authorized(header string) bool {
	token, ok := strings.CutPrefix(header, "Bot ")
	return ok && m.tokenOK(token)
}

func (m *Mock) tokenOK(token string) bool {
	if m.opts.BotToken != "" {
		return token == m.opts.BotToken
	}
	return token != ""
}

// createMessage is POST /channels/{id}/messages. The caller holds the lock.
func (m *Mock) createMessage(channelID string, body []byte) (int, any, *apiFault) {
	var req messageRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return 0, nil, fault(http.StatusBadRequest, 50109, "The request body contains invalid JSON.")
	}
	msg := &stored{authorID: BotUserID}
	msg.ChannelID = channelID
	if _, dm := m.dmUsers[channelID]; !dm {
		msg.guildID = m.opts.Guild.ID
	}
	if req.Content != nil {
		msg.Content = *req.Content
	}
	if req.Components != nil {
		buttons, f := checkComponents(*req.Components)
		if f != nil {
			return 0, nil, f
		}
		msg.Buttons = buttons
	}
	if f := checkContent(msg.Content, len(msg.Buttons) > 0); f != nil {
		return 0, nil, f
	}
	if req.Flags != nil {
		if *req.Flags&^(flagSuppressEmbeds|flagSuppressNotifications) != 0 {
			return 0, nil, fault(http.StatusBadRequest, 50035, "Invalid Form Body: flags")
		}
		msg.Flags = *req.Flags
	}
	if am := req.AllowedMentions; am != nil {
		msg.AllowedParse = am.Parse
		if msg.AllowedParse == nil {
			msg.AllowedParse = []string{}
		}
	}
	if ref := req.MessageReference; ref != nil {
		if m.noHistory[channelID] {
			return 0, nil, fault(http.StatusForbidden, 160002, "Cannot reply without permission to read message history")
		}
		target, ok := m.byID[ref.MessageID]
		switch {
		case ok && target.ChannelID == channelID:
			msg.ReplyTo = ref.MessageID
			// Without allowed_mentions a reply pings; with it, only
			// when replied_user says so.
			msg.PingsReply = req.AllowedMentions == nil || req.AllowedMentions.RepliedUser
		case ref.FailIfNotExists == nil || *ref.FailIfNotExists:
			return 0, nil, fault(http.StatusBadRequest, 50035, "Invalid Form Body: message_reference: Unknown message")
		}
	}

	msg.ID = m.newID()
	m.messages = append(m.messages, msg)
	m.byID[msg.ID] = msg
	return http.StatusOK, botMessageObject(msg), nil
}

// editMessage is PATCH /channels/{id}/messages/{id}. The caller holds the lock.
func (m *Mock) editMessage(channelID, messageID string, body []byte) (int, any, *apiFault) {
	var req messageRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return 0, nil, fault(http.StatusBadRequest, 50109, "The request body contains invalid JSON.")
	}
	msg, ok := m.byID[messageID]
	switch {
	case !ok || msg.ChannelID != channelID:
		return 0, nil, fault(http.StatusNotFound, 10008, "Unknown Message")
	case msg.authorID != BotUserID:
		return 0, nil, fault(http.StatusForbidden, 50005, "Cannot edit a message authored by another user")
	}
	content, buttons := msg.Content, msg.Buttons
	if req.Content != nil {
		content = *req.Content
	}
	if req.Components != nil {
		var f *apiFault
		if buttons, f = checkComponents(*req.Components); f != nil {
			return 0, nil, f
		}
	}
	if f := checkContent(content, len(buttons) > 0); f != nil {
		return 0, nil, f
	}
	msg.Content, msg.Buttons = content, buttons
	if req.Flags != nil {
		msg.Flags = *req.Flags
	}
	if am := req.AllowedMentions; am != nil {
		msg.AllowedParse = am.Parse
		if msg.AllowedParse == nil {
			msg.AllowedParse = []string{}
		}
	}
	msg.Edits++
	return http.StatusOK, botMessageObject(msg), nil
}

// interactionCallback is POST /interactions/{id}/{token}/callback. The
// caller holds the lock.
func (m *Mock) interactionCallback(id, token string, body []byte) (int, any, *apiFault) {
	var req struct {
		Type int `json:"type"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Type == 0 {
		return 0, nil, fault(http.StatusBadRequest, 50035, "Invalid Form Body")
	}
	click, ok := m.pending[id]
	switch {
	case !ok || click.token != token:
		return 0, nil, fault(http.StatusNotFound, 10062, "Unknown interaction")
	case click.acked:
		return 0, nil, fault(http.StatusBadRequest, 40060, "Interaction has already been acknowledged.")
	case time.Since(click.sent) > m.opts.InteractionDeadline:
		// Too late: the token no longer works.
		return 0, nil, fault(http.StatusNotFound, 10062, "Unknown interaction")
	}
	click.acked, click.callback, click.after = true, req.Type, time.Since(click.sent)
	close(click.done)
	return http.StatusNoContent, nil, nil
}

// followup is POST /webhooks/{application id}/{token}. The caller holds the
// lock.
func (m *Mock) followup(applicationID, token string, body []byte) (int, any, *apiFault) {
	var req messageRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return 0, nil, fault(http.StatusBadRequest, 50109, "The request body contains invalid JSON.")
	}
	var click *pendingClick
	for _, c := range m.pending {
		if c.token == token {
			click = c
		}
	}
	switch {
	case applicationID != ApplicationID || click == nil || !click.acked:
		return 0, nil, fault(http.StatusNotFound, 10015, "Unknown Webhook")
	case req.Content == nil:
		return 0, nil, fault(http.StatusBadRequest, 50006, "Cannot send an empty message")
	}
	if f := checkContent(*req.Content, false); f != nil {
		return 0, nil, f
	}
	fu := Followup{InteractionID: click.id, Content: *req.Content}
	if req.Flags != nil {
		fu.Flags = *req.Flags
	}
	m.followups = append(m.followups, fu)
	return http.StatusOK, map[string]any{"id": m.newID(), "content": fu.Content, "flags": fu.Flags}, nil
}

func checkContent(content string, hasComponents bool) *apiFault {
	switch {
	case utf8.RuneCountInString(content) > maxContent:
		return fault(http.StatusBadRequest, 50035, fmt.Sprintf("Invalid Form Body: content: Must be %d or fewer in length.", maxContent))
	case strings.TrimSpace(content) == "" && !hasComponents:
		return fault(http.StatusBadRequest, 50006, "Cannot send an empty message")
	}
	return nil
}

// checkComponents validates the action rows of a message and returns their
// buttons.
func checkComponents(rows []wireComponent) ([]Button, *apiFault) {
	bad := func(why string) ([]Button, *apiFault) {
		return nil, fault(http.StatusBadRequest, 50035, "Invalid Form Body: components: "+why)
	}
	if len(rows) > maxRows {
		return bad("more than 5 action rows")
	}
	var buttons []Button
	seen := map[string]bool{}
	for _, row := range rows {
		if row.Type != 1 {
			return bad("a top-level component is not an action row")
		}
		if len(row.Components) == 0 || len(row.Components) > maxPerRow {
			return bad("an action row needs 1 to 5 buttons")
		}
		for _, b := range row.Components {
			switch {
			case b.Type != 2:
				return bad("an action row child is not a button")
			case b.Style < 1 || b.Style > 4:
				return bad("a button's style is not 1 to 4")
			case b.CustomID == "" || utf8.RuneCountInString(b.CustomID) > maxCustomID:
				return bad("a button's custom_id is not 1 to 100 characters")
			case seen[b.CustomID]:
				return bad("two buttons share a custom_id")
			case b.Label == "" || utf8.RuneCountInString(b.Label) > maxLabel:
				return bad("a button's label is not 1 to 80 characters")
			}
			seen[b.CustomID] = true
			buttons = append(buttons, Button{Label: b.Label, CustomID: b.CustomID, Style: b.Style})
		}
	}
	return buttons, nil
}

// botMessageObject is a message of the bot as the API returns it.
func botMessageObject(s *stored) map[string]any {
	out := map[string]any{
		"id":         s.ID,
		"channel_id": s.ChannelID,
		"author":     userObject(botUser()),
		"content":    s.Content,
		"type":       typeDefault,
		"mentions":   []any{},
		"flags":      s.Flags,
		"components": componentObjects(s.Buttons),
	}
	if s.ReplyTo != "" {
		out["type"] = typeReply
		out["message_reference"] = map[string]any{"message_id": s.ReplyTo, "channel_id": s.ChannelID}
	}
	return out
}

func componentObjects(buttons []Button) []any {
	rows := []any{}
	for i := 0; i < len(buttons); i += maxPerRow {
		var row []any
		for _, b := range buttons[i:min(i+maxPerRow, len(buttons))] {
			row = append(row, map[string]any{"type": 2, "style": b.Style, "label": b.Label, "custom_id": b.CustomID})
		}
		rows = append(rows, map[string]any{"type": 1, "components": row})
	}
	return rows
}

func writeRateLimit(w http.ResponseWriter, wait time.Duration, global bool) {
	w.Header().Set("Retry-After", strconv.FormatFloat(wait.Seconds(), 'f', 3, 64))
	w.Header().Set("X-RateLimit-Scope", "user")
	if global {
		w.Header().Set("X-RateLimit-Global", "true")
		w.Header().Set("X-RateLimit-Scope", "global")
	}
	writeJSON(w, http.StatusTooManyRequests, map[string]any{
		"message": "You are being rate limited.", "retry_after": wait.Seconds(), "global": global,
	})
}

func writeFault(w http.ResponseWriter, f *apiFault) {
	writeJSON(w, f.status, map[string]any{"code": f.code, "message": f.message})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
