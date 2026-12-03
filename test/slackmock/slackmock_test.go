package slackmock

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/surfaces/chat"
)

// call makes a Web API call the way slack-go does: a form post with the
// token in the form.
func call(t *testing.T, m *Mock, method string, params url.Values) map[string]any {
	t.Helper()
	if params == nil {
		params = url.Values{}
	}
	if params.Get("token") == "" {
		params.Set("token", "xoxb-any")
	}
	req := httptest.NewRequest(http.MethodPost, "/api/"+method, strings.NewReader(params.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	m.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	return out
}

func section(text string) string {
	b, _ := json.Marshal([]map[string]any{{"type": "section", "text": map[string]string{"type": "mrkdwn", "text": text}}})
	return string(b)
}

func TestSign(t *testing.T) {
	t.Parallel()
	// The worked example of Slack's "Verifying requests from Slack" guide.
	body := "token=xyzz0WbapA4vBCDEFasx0q6G&team_id=T1DC2JH3J&team_domain=testteamnow&channel_id=G8PSS9T3V&channel_name=foobar&user_id=U2CERLKJA&user_name=roadrunner&command=%2Fwebhook-collect&text=&response_url=https%3A%2F%2Fhooks.slack.com%2Fcommands%2FT1DC2JH3J%2F397700885554%2F96rGlfmibIGlgcZRskXaIFfN&trigger_id=398738663015.47445629121.803a0bc887a14d10d2c447fce8b6703c"
	assert.Equal(t,
		"v0=a2114d57b48eac39b9ad189dd8316235a7b4a8d21a10bd27519666489c69b503",
		Sign("8f742231b10e8888abcd99yyyzzz85a5", "1531420618", []byte(body)))
}

func TestWebAPI(t *testing.T) {
	t.Parallel()
	m := New(Options{Users: []User{{ID: "U1", Name: "ana", RealName: "Ana Ruiz", Email: "ana@example.com"}}})

	auth := call(t, m, "auth.test", nil)
	assert.Equal(t, true, auth["ok"])
	assert.Equal(t, BotUserID, auth["user_id"])
	assert.Equal(t, BotID, auth["bot_id"])

	posted := call(t, m, "chat.postMessage", url.Values{"channel": {"C1"}, "text": {"hello"}})
	require.Equal(t, true, posted["ok"], posted)
	ts := posted["ts"].(string)
	reply := call(t, m, "chat.postMessage", url.Values{"channel": {"C1"}, "text": {"again"}, "thread_ts": {ts}})
	require.Equal(t, true, reply["ok"], reply)
	nested := call(t, m, "chat.postMessage", url.Values{"channel": {"C1"}, "text": {"nested"}, "thread_ts": {reply["ts"].(string)}})
	require.Equal(t, true, nested["ok"], nested)

	msgs := m.Messages()
	require.Len(t, msgs, 3)
	assert.Less(t, msgs[0].TS, msgs[1].TS, "timestamps grow")
	assert.Equal(t, ts, msgs[1].ThreadTS)
	assert.Equal(t, ts, msgs[2].ThreadTS, "a reply to a reply stays in the thread")

	updated := call(t, m, "chat.update", url.Values{"channel": {"C1"}, "ts": {ts}, "text": {"hello, world"}, "blocks": {section("hello, *world*")}})
	require.Equal(t, true, updated["ok"], updated)
	msg, ok := m.Message("C1", ts)
	require.True(t, ok)
	assert.Equal(t, "hello, world", msg.Text)
	assert.Equal(t, "hello, *world*", msg.BlockText)
	assert.Equal(t, 1, msg.Updates)

	// A user ID as channel is a DM, as on Slack.
	dm := call(t, m, "chat.postMessage", url.Values{"channel": {"U1"}, "text": {"psst"}})
	assert.Equal(t, DMChannel("U1"), dm["channel"])
	opened := call(t, m, "conversations.open", url.Values{"users": {"U1"}})
	assert.Equal(t, DMChannel("U1"), opened["channel"].(map[string]any)["id"])

	info := call(t, m, "users.info", url.Values{"user": {"U1"}})
	profile := info["user"].(map[string]any)["profile"].(map[string]any)
	assert.Equal(t, "ana@example.com", profile["email"])
	assert.Equal(t, "Ana Ruiz", profile["display_name"])
	bot := call(t, m, "users.info", url.Values{"user": {BotUserID}})
	assert.Equal(t, true, bot["user"].(map[string]any)["is_bot"])

	assert.Equal(t, 4, m.APICalls("chat.postMessage"))
	m.Reset()
	assert.Empty(t, m.Messages())
	assert.Zero(t, m.APICalls("chat.postMessage"))
}

func TestWebAPIErrors(t *testing.T) {
	t.Parallel()
	m := New(Options{BotToken: "xoxb-right", AppToken: "xapp-right"})
	ok := url.Values{"token": {"xoxb-right"}}
	with := func(kv ...string) url.Values {
		v := url.Values{"token": {"xoxb-right"}}
		for i := 0; i+1 < len(kv); i += 2 {
			v.Set(kv[i], kv[i+1])
		}
		return v
	}
	posted := call(t, m, "chat.postMessage", with("channel", "C1", "text", "root"))
	require.Equal(t, true, posted["ok"])
	user, err := m.SendMention("C1", "U9", "hi") // fails to deliver: no kōjō URL
	require.ErrorContains(t, err, "no kōjō URL")

	buttons := func(elements ...map[string]any) string {
		b, _ := json.Marshal([]map[string]any{{"type": "actions", "block_id": "b", "elements": elements}})
		return string(b)
	}
	button := func(actionID, label, style string) map[string]any {
		return map[string]any{"type": "button", "action_id": actionID, "value": "v", "style": style, "text": map[string]string{"type": "plain_text", "text": label}}
	}

	tests := []struct {
		name   string
		method string
		params url.Values
		want   string
	}{
		{name: "wrong token", method: "auth.test", params: url.Values{"token": {"xoxb-wrong"}}, want: "invalid_auth"},
		{name: "unknown method", method: "chat.delete", params: ok, want: "unknown_method"},
		{name: "no channel", method: "chat.postMessage", params: with("text", "x"), want: "channel_not_found"},
		{name: "no text", method: "chat.postMessage", params: with("channel", "C1"), want: "no_text"},
		{name: "text too long", method: "chat.postMessage", params: with("channel", "C1", "text", strings.Repeat("x", 40001)), want: "msg_too_long"},
		{name: "unknown thread", method: "chat.postMessage", params: with("channel", "C1", "text", "x", "thread_ts", "1.1"), want: "thread_not_found"},
		{name: "blocks are not JSON", method: "chat.postMessage", params: with("channel", "C1", "blocks", "{"), want: "invalid_blocks"},
		{name: "section too long", method: "chat.postMessage", params: with("channel", "C1", "blocks", section(strings.Repeat("x", 3001))), want: "invalid_blocks"},
		{name: "empty section", method: "chat.postMessage", params: with("channel", "C1", "blocks", section("")), want: "invalid_blocks"},
		{name: "too many blocks", method: "chat.postMessage", params: with("channel", "C1", "blocks", "["+strings.TrimSuffix(strings.Repeat(`{"type":"divider"},`, 51), ",")+"]"), want: "invalid_blocks"},
		{name: "unknown block", method: "chat.postMessage", params: with("channel", "C1", "blocks", `[{"type":"carousel"}]`), want: "invalid_blocks"},
		{name: "header too long", method: "chat.postMessage", params: with("channel", "C1", "blocks", `[{"type":"header","text":{"type":"plain_text","text":"`+strings.Repeat("h", 151)+`"}}]`), want: "invalid_blocks"},
		{name: "button label too long", method: "chat.postMessage", params: with("channel", "C1", "blocks", buttons(button("a", strings.Repeat("l", 76), ""))), want: "invalid_blocks"},
		{name: "button style unknown", method: "chat.postMessage", params: with("channel", "C1", "blocks", buttons(button("a", "Go", "warning"))), want: "invalid_blocks"},
		{name: "action IDs repeat", method: "chat.postMessage", params: with("channel", "C1", "blocks", buttons(button("a", "Go", ""), button("a", "Stop", ""))), want: "invalid_blocks"},
		{name: "update of nothing", method: "chat.update", params: with("channel", "C1", "ts", "1.1", "text", "x"), want: "message_not_found"},
		{name: "update of a user's message", method: "chat.update", params: with("channel", "C1", "ts", user.TS, "text", "x"), want: "cant_update_message"},
		{name: "unknown user", method: "users.info", params: with("user", "U404"), want: "user_not_found"},
		{name: "DM with nobody", method: "conversations.open", params: ok, want: "users_list_not_supplied"},
		{name: "DM with an unknown user", method: "conversations.open", params: with("users", "U404"), want: "user_not_found"},
		{name: "socket with a bot token", method: "apps.connections.open", params: ok, want: "invalid_auth"},
		{name: "socket with another app token", method: "apps.connections.open", params: url.Values{"token": {"xapp-wrong"}}, want: "invalid_auth"},
	}
	for _, tt := range tests {
		got := call(t, m, tt.method, tt.params)
		assert.Equal(t, false, got["ok"], tt.name)
		assert.Equal(t, tt.want, got["error"], tt.name)
	}

	// No token at all.
	rec := httptest.NewRecorder()
	m.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/auth.test", nil))
	assert.Contains(t, rec.Body.String(), "not_authed")

	// A JSON body with a bearer token works too.
	req := httptest.NewRequest(http.MethodPost, "/api/chat.postMessage", strings.NewReader(`{"channel":"C1","text":"json","blocks":[{"type":"divider"}]}`))
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("Authorization", "Bearer xoxb-right")
	rec = httptest.NewRecorder()
	m.ServeHTTP(rec, req)
	assert.Contains(t, rec.Body.String(), `"ok":true`)

	// The socket endpoint wants a ticket from apps.connections.open.
	rec = httptest.NewRecorder()
	m.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/socket?ticket=made-up", nil))
	assert.Equal(t, http.StatusForbidden, rec.Code)
}

// kojoStub is an http-mode kōjō that records what the mock delivers.
type kojoStub struct {
	mu       sync.Mutex
	status   int
	requests []stubRequest
}

type stubRequest struct {
	path   string
	header http.Header
	body   []byte
}

func (k *kojoStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	k.mu.Lock()
	k.requests = append(k.requests, stubRequest{path: r.URL.Path, header: r.Header.Clone(), body: body})
	status := k.status
	k.mu.Unlock()
	if status != 0 {
		http.Error(w, "no", status)
		return
	}
	var outer struct {
		Challenge string `json:"challenge"`
	}
	_ = json.Unmarshal(body, &outer)
	_, _ = w.Write([]byte(outer.Challenge))
}

func (k *kojoStub) last(t *testing.T) stubRequest {
	t.Helper()
	k.mu.Lock()
	defer k.mu.Unlock()
	require.NotEmpty(t, k.requests)
	return k.requests[len(k.requests)-1]
}

func TestDeliveries(t *testing.T) {
	t.Parallel()
	stub := &kojoStub{}
	kojo := httptest.NewServer(stub)
	t.Cleanup(kojo.Close)
	m := New(Options{SigningSecret: "s3cret", KojoURL: kojo.URL + "/"})

	signed := func(r stubRequest) {
		t.Helper()
		assert.Equal(t, Sign("s3cret", r.header.Get("X-Slack-Request-Timestamp"), r.body), r.header.Get("X-Slack-Signature"))
	}
	inner := func(r stubRequest) map[string]any {
		t.Helper()
		var outer struct {
			Type    string         `json:"type"`
			EventID string         `json:"event_id"`
			Event   map[string]any `json:"event"`
		}
		require.NoError(t, json.Unmarshal(r.body, &outer))
		assert.Equal(t, "event_callback", outer.Type)
		assert.NotEmpty(t, outer.EventID)
		return outer.Event
	}

	// A mention.
	sent, err := m.SendMention("C1", "U7", "deploy")
	require.NoError(t, err)
	r := stub.last(t)
	signed(r)
	assert.Equal(t, "/slack/events", r.path)
	assert.Empty(t, r.header.Get("X-Slack-Retry-Num"))
	ev := inner(r)
	assert.Equal(t, "app_mention", ev["type"])
	assert.Equal(t, "<@"+BotUserID+"> deploy", ev["text"])
	assert.Equal(t, sent.TS, ev["ts"])
	assert.NotContains(t, ev, "thread_ts")

	// The sender was not listed: the mock made them up.
	info := call(t, m, "users.info", url.Values{"user": {"U7"}})
	assert.Equal(t, "u7@slackmock.test", info["user"].(map[string]any)["profile"].(map[string]any)["email"])

	// A reply in the thread, a DM, a retry.
	_, err = m.SendReply("C1", sent.TS, "U7", "now")
	require.NoError(t, err)
	assert.Equal(t, sent.TS, inner(stub.last(t))["thread_ts"])
	_, err = m.SendReply("C1", "", "U7", "now")
	require.Error(t, err)
	_, err = m.SendReply("C1", "9.9", "U7", "now")
	require.ErrorIs(t, err, errNotFound)

	dm, err := m.SendDM("U7", "hello")
	require.NoError(t, err)
	ev = inner(stub.last(t))
	assert.Equal(t, "message", ev["type"])
	assert.Equal(t, "im", ev["channel_type"])
	assert.Equal(t, "hello", ev["text"])
	assert.Equal(t, DMChannel("U7"), dm.Channel)

	require.NoError(t, m.Redeliver(dm.EventID))
	r = stub.last(t)
	signed(r)
	assert.Equal(t, "1", r.header.Get("X-Slack-Retry-Num"))
	require.ErrorIs(t, m.Redeliver("EvNope"), errNotFound)

	// A click on a button kōjō posted.
	blocks := `[{"type":"actions","block_id":"kojo:approval:A1","elements":[{"type":"button","action_id":"go","value":"go","style":"primary","text":{"type":"plain_text","text":"Go"}}]}]`
	posted := call(t, m, "chat.postMessage", url.Values{"channel": {"C1"}, "thread_ts": {sent.TS}, "text": {"Go?"}, "blocks": {blocks}})
	require.Equal(t, true, posted["ok"], posted)
	ref := chat.MessageRef{Thread: chat.Thread{Channel: "C1"}, MessageID: posted["ts"].(string)}
	require.NoError(t, m.ClickButton(ref, "go", "U7"))
	r = stub.last(t)
	signed(r)
	assert.Equal(t, "/slack/interactive", r.path)
	form, err := url.ParseQuery(string(r.body))
	require.NoError(t, err)
	var payload struct {
		Type      string `json:"type"`
		TriggerID string `json:"trigger_id"`
		User      struct {
			ID string `json:"id"`
		} `json:"user"`
		Container struct {
			MessageTS string `json:"message_ts"`
			ChannelID string `json:"channel_id"`
			ThreadTS  string `json:"thread_ts"`
		} `json:"container"`
		Actions []struct {
			ActionID string `json:"action_id"`
			BlockID  string `json:"block_id"`
			Value    string `json:"value"`
		} `json:"actions"`
	}
	require.NoError(t, json.Unmarshal([]byte(form.Get("payload")), &payload))
	assert.Equal(t, "block_actions", payload.Type)
	assert.NotEmpty(t, payload.TriggerID)
	assert.Equal(t, "U7", payload.User.ID)
	assert.Equal(t, ref.MessageID, payload.Container.MessageTS)
	assert.Equal(t, sent.TS, payload.Container.ThreadTS)
	require.Len(t, payload.Actions, 1)
	assert.Equal(t, "kojo:approval:A1", payload.Actions[0].BlockID)
	assert.Equal(t, "go", payload.Actions[0].Value)

	require.ErrorIs(t, m.ClickButton(ref, "stop", "U7"), errNotFound)
	require.ErrorIs(t, m.ClickButton(chat.MessageRef{Thread: chat.Thread{Channel: "C1"}, MessageID: sent.TS}, "go", "U7"), errNotFound,
		"a user's message has no buttons to click")

	require.NoError(t, m.VerifyURL())

	// kōjō refuses: the delivery fails.
	stub.mu.Lock()
	stub.status = http.StatusInternalServerError
	stub.mu.Unlock()
	_, err = m.SendMention("C1", "U7", "again")
	require.ErrorContains(t, err, "answered 500")
	require.Error(t, m.VerifyURL())
}

func TestControlAPI(t *testing.T) {
	t.Parallel()
	stub := &kojoStub{}
	kojo := httptest.NewServer(stub)
	t.Cleanup(kojo.Close)
	m := New(Options{SigningSecret: "s3cret"})
	base := m.Start()
	t.Cleanup(m.Close)
	assert.Equal(t, base, m.URL())
	assert.Equal(t, base+"/api/", m.APIURL())

	do := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		req, err := http.NewRequestWithContext(context.Background(), method, base+path, bytes.NewBufferString(body))
		require.NoError(t, err)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		raw, _ := io.ReadAll(resp.Body)
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return resp.StatusCode, out
	}

	status, _ := do("GET", "/healthz", "")
	assert.Equal(t, http.StatusOK, status)

	// Nowhere to deliver yet.
	status, out := do("POST", "/mock/mention", `{"channel":"C1","user":"U1","text":"hi"}`)
	assert.Equal(t, http.StatusBadGateway, status)
	assert.Contains(t, out["error"], "no kōjō URL")
	m.SetKojoURL(kojo.URL)

	status, _ = do("POST", "/mock/users", `{"id":"U1","name":"ana","email":"ana@example.com"}`)
	assert.Equal(t, http.StatusOK, status)
	info := call(t, m, "users.info", url.Values{"user": {"U1"}})
	assert.Equal(t, "ana@example.com", info["user"].(map[string]any)["profile"].(map[string]any)["email"])

	status, out = do("POST", "/mock/mention", `{"channel":"C1","user":"U1","text":"hi"}`)
	require.Equal(t, http.StatusOK, status, out)
	assert.Equal(t, "C1", out["channel"])
	mentionTS := out["ts"].(string)
	status, out = do("POST", "/mock/mention", `{"channel":"C1","user":"U1","text":"more","thread_ts":"`+mentionTS+`"}`)
	require.Equal(t, http.StatusOK, status, out)
	assert.Equal(t, mentionTS, out["thread_ts"])
	status, out = do("POST", "/mock/dm", `{"user":"U1","text":"hi"}`)
	require.Equal(t, http.StatusOK, status, out)
	assert.Equal(t, DMChannel("U1"), out["channel"])
	status, _ = do("POST", "/mock/redeliver", `{"event_id":"`+out["event_id"].(string)+`"}`)
	assert.Equal(t, http.StatusOK, status)
	status, _ = do("POST", "/mock/verify", "")
	assert.Equal(t, http.StatusOK, status)

	// Messages, filtered by channel and thread.
	root := call(t, m, "chat.postMessage", url.Values{"channel": {"C1"}, "thread_ts": {mentionTS}, "text": {"in thread"}})
	call(t, m, "chat.postMessage", url.Values{"channel": {"C2"}, "text": {"elsewhere"}})
	_, out = do("GET", "/mock/messages", "")
	assert.Len(t, out["messages"], 2)
	_, out = do("GET", "/mock/messages?channel=C2", "")
	assert.Len(t, out["messages"], 1)
	_, out = do("GET", "/mock/messages?thread_ts="+mentionTS, "")
	require.Len(t, out["messages"], 1)
	assert.Equal(t, "in thread", out["messages"].([]any)[0].(map[string]any)["text"])

	// Bad requests.
	for path, body := range map[string]string{
		"/mock/mention": `{"user":"U1"}`,
		"/mock/dm":      `{"text":"hi"}`,
		"/mock/click":   `{"channel":"C1"}`,
		"/mock/users":   `{"name":"nobody"}`,
	} {
		status, out = do("POST", path, body)
		assert.Equal(t, http.StatusBadRequest, status, path)
		assert.NotEmpty(t, out["error"], path)
	}
	status, _ = do("POST", "/mock/mention", `not json`)
	assert.Equal(t, http.StatusBadRequest, status)
	status, _ = do("POST", "/mock/click", `{"channel":"C1","ts":"`+root["ts"].(string)+`","value":"approve","user":"U1"}`)
	assert.Equal(t, http.StatusNotFound, status, "the message has no buttons")
	status, _ = do("POST", "/mock/redeliver", `{"event_id":"EvNope"}`)
	assert.Equal(t, http.StatusNotFound, status)
	status, _ = do("GET", "/mock/mention", "")
	assert.Equal(t, http.StatusMethodNotAllowed, status)

	status, _ = do("POST", "/mock/reset", "")
	assert.Equal(t, http.StatusOK, status)
	_, out = do("GET", "/mock/messages", "")
	assert.Empty(t, out["messages"])
}
