package discordmock_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/test/discordmock"
)

const (
	token     = "mock-test-token"
	userAgent = "DiscordBot (https://example.com, test)"
	channelID = "500000000000000001"
	roleID    = "300000000000000001"
)

var (
	ana = discordmock.User{ID: "400000000000000001", Username: "ana", GlobalName: "Ana Ruiz", Roles: []string{roleID}}
	eve = discordmock.User{ID: "400000000000000004", Username: "eve", Outside: true}
)

func newMock(t *testing.T, mutate ...func(*discordmock.Options)) *discordmock.Mock {
	t.Helper()
	opts := discordmock.Options{
		BotToken:            token,
		Guild:               discordmock.Guild{Name: "Acme", Roles: []discordmock.Role{{ID: roleID, Name: "ops"}}},
		Users:               []discordmock.User{ana, eve},
		InteractionDeadline: 150 * time.Millisecond,
	}
	for _, f := range mutate {
		f(&opts)
	}
	m := discordmock.New(opts)
	m.Start()
	t.Cleanup(m.Close)
	return m
}

// api calls the mock's HTTP API as the bot and decodes the JSON answer.
func api(t *testing.T, m *discordmock.Mock, method, path string, body any, header ...string) (int, map[string]any, http.Header) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req, err := http.NewRequestWithContext(t.Context(), method, m.APIURL()+"/v10"+path, &buf)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bot "+token)
	req.Header.Set("User-Agent", userAgent)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out, resp.Header
}

// frame is a gateway message.
type frame struct {
	Op int             `json:"op"`
	T  string          `json:"t"`
	S  int64           `json:"s"`
	D  json.RawMessage `json:"d"`
}

// client is a bare gateway client.
type client struct {
	t  *testing.T
	ws *websocket.Conn
}

func dial(t *testing.T, url string) *client {
	t.Helper()
	ws, resp, err := websocket.DefaultDialer.Dial(url+"?v=10&encoding=json", nil)
	require.NoError(t, err)
	_ = resp.Body.Close()
	t.Cleanup(func() { _ = ws.Close() })
	return &client{t: t, ws: ws}
}

func (c *client) read() frame {
	c.t.Helper()
	var f frame
	_ = c.ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	require.NoError(c.t, c.ws.ReadJSON(&f))
	return f
}

// closeCode reads until the connection closes and returns the close code.
func (c *client) closeCode() int {
	c.t.Helper()
	_ = c.ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		var f frame
		err := c.ws.ReadJSON(&f)
		if err == nil {
			continue
		}
		ce, ok := errors.AsType[*websocket.CloseError](err)
		require.True(c.t, ok, "the connection ended without a close code: %v", err)
		return ce.Code
	}
}

func (c *client) send(op int, d any) {
	c.t.Helper()
	require.NoError(c.t, c.ws.WriteJSON(map[string]any{"op": op, "d": d}))
}

// identify connects and identifies, and returns the session ID of Ready.
func identify(t *testing.T, m *discordmock.Mock) (*client, string) {
	t.Helper()
	c := dial(t, m.GatewayURL())
	require.Equal(t, 10, c.read().Op)
	c.send(2, map[string]any{"token": token, "intents": discordmock.IntentGuildMessages | discordmock.IntentDirectMessages})
	ready := c.read()
	require.Equal(t, "READY", ready.T)
	var d struct {
		SessionID string `json:"session_id"`
		ResumeURL string `json:"resume_gateway_url"`
		User      struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	require.NoError(t, json.Unmarshal(ready.D, &d))
	require.Equal(t, discordmock.BotUserID, d.User.ID)
	require.Equal(t, m.ResumeURL(), d.ResumeURL)
	return c, d.SessionID
}

func TestAPIIdentity(t *testing.T) {
	t.Parallel()
	m := newMock(t)

	code, me, _ := api(t, m, "GET", "/users/@me", nil)
	require.Equal(t, 200, code)
	assert.Equal(t, discordmock.BotUserID, me["id"])
	assert.Equal(t, true, me["bot"])

	code, app, _ := api(t, m, "GET", "/applications/@me", nil)
	require.Equal(t, 200, code)
	assert.Equal(t, discordmock.ApplicationID, app["id"])

	code, gw, _ := api(t, m, "GET", "/gateway/bot", nil)
	require.Equal(t, 200, code)
	assert.Equal(t, m.GatewayURL(), gw["url"])

	code, guild, _ := api(t, m, "GET", "/guilds/"+discordmock.GuildID, nil)
	require.Equal(t, 200, code)
	assert.Equal(t, "Acme", guild["name"])
	assert.Len(t, guild["roles"], 2, "@everyone and ops")

	code, member, _ := api(t, m, "GET", "/guilds/"+discordmock.GuildID+"/members/"+ana.ID, nil)
	require.Equal(t, 200, code)
	assert.Equal(t, []any{roleID}, member["roles"])

	code, fault, _ := api(t, m, "GET", "/guilds/"+discordmock.GuildID+"/members/"+eve.ID, nil)
	assert.Equal(t, 404, code)
	assert.InDelta(t, 10007, fault["code"], 0)

	assert.Equal(t, 2, m.APICalls("GET /guilds/:id/members/:id"))
	assert.Equal(t, []string{userAgent}, m.UserAgents())
}

func TestAPIRefusesWhatDiscordRefuses(t *testing.T) {
	t.Parallel()
	m := newMock(t)

	code, _, _ := api(t, m, "GET", "/users/@me", nil, "Authorization", "Bot wrong")
	assert.Equal(t, 401, code)
	code, _, _ = api(t, m, "GET", "/users/@me", nil, "Authorization", "Bearer "+token)
	assert.Equal(t, 401, code)
	code, _, _ = api(t, m, "GET", "/users/@me", nil, "User-Agent", "curl/8")
	assert.Equal(t, 400, code)
	code, _, _ = api(t, m, "GET", "/nothing/here", nil)
	assert.Equal(t, 404, code)

	post := "/channels/" + channelID + "/messages"
	tests := map[string]map[string]any{
		"an empty message":       {"content": " "},
		"2,001 characters":       {"content": strings.Repeat("x", 2001)},
		"a button outside a row": {"content": "x", "components": []any{map[string]any{"type": 2, "style": 1, "label": "a", "custom_id": "a"}}},
		"six buttons in a row": {"content": "x", "components": []any{map[string]any{"type": 1, "components": []any{
			btn("a"), btn("b"), btn("c"), btn("d"), btn("e"), btn("f"),
		}}}},
		"two buttons with one custom_id": {"content": "x", "components": []any{map[string]any{"type": 1, "components": []any{btn("a"), btn("a")}}}},
		"a custom_id of 101 characters":  {"content": "x", "components": []any{map[string]any{"type": 1, "components": []any{btn(strings.Repeat("i", 101))}}}},
		"a flag a bot may not set":       {"content": "x", "flags": 64},
		"a reply to an unknown message":  {"content": "x", "message_reference": map[string]any{"message_id": "1"}},
	}
	for name, body := range tests {
		code, _, _ := api(t, m, "POST", post, body)
		assert.Equal(t, 400, code, name)
	}
	assert.Empty(t, m.Messages())

	// 2,000 characters are fine, and so is a reply that may fall back.
	code, _, _ = api(t, m, "POST", post, map[string]any{
		"content":           strings.Repeat("é", 2000),
		"message_reference": map[string]any{"message_id": "1", "fail_if_not_exists": false},
	})
	assert.Equal(t, 200, code)
	require.Len(t, m.Messages(), 1)
	assert.Empty(t, m.Messages()[0].ReplyTo)

	// Only the bot's own messages can be edited.
	code, fault, _ := api(t, m, "PATCH", post+"/1", map[string]any{"content": "x"})
	assert.Equal(t, 404, code)
	assert.InDelta(t, 10008, fault["code"], 0)
}

func btn(customID string) map[string]any {
	return map[string]any{"type": 2, "style": 1, "label": "Go", "custom_id": customID}
}

func TestAPIRateLimits(t *testing.T) {
	t.Parallel()
	m := newMock(t)
	const route = "GET /users/@me"

	m.RateLimit(route, 1, 1500*time.Millisecond, true)
	code, body, header := api(t, m, "GET", "/users/@me", nil)
	assert.Equal(t, 429, code)
	assert.InDelta(t, 1.5, body["retry_after"], 0.001)
	assert.Equal(t, true, body["global"])
	assert.Equal(t, "1.500", header.Get("Retry-After"))
	assert.Equal(t, "true", header.Get("X-RateLimit-Global"))

	// The next answer reports an exhausted bucket; a call before it
	// resets is refused.
	m.ExhaustBucket(route, 60*time.Millisecond)
	code, _, header = api(t, m, "GET", "/users/@me", nil)
	assert.Equal(t, 200, code)
	assert.Equal(t, "0", header.Get("X-RateLimit-Remaining"))
	assert.Equal(t, "0.060", header.Get("X-RateLimit-Reset-After"))
	code, _, _ = api(t, m, "GET", "/users/@me", nil)
	assert.Equal(t, 429, code)
	assert.Equal(t, 2, m.RateLimited(route))

	time.Sleep(70 * time.Millisecond)
	code, _, _ = api(t, m, "GET", "/users/@me", nil)
	assert.Equal(t, 200, code)
}

func TestGatewayIdentifyHeartbeatAndEvents(t *testing.T) {
	t.Parallel()
	m := newMock(t)
	require.ErrorIs(t, m.Dispatch("X", nil), discordmock.ErrNotConnected, "no session yet")

	c, _ := identify(t, m)
	assert.Equal(t, discordmock.IntentGuildMessages|discordmock.IntentDirectMessages, m.LastIdentify().Intents)

	c.send(1, nil)
	assert.Equal(t, 11, c.read().Op, "a heartbeat is acknowledged")
	c.send(1, 1)
	assert.Equal(t, 11, c.read().Op)
	st := m.Stats()
	assert.Equal(t, 2, st.Heartbeats)
	require.NotNil(t, st.LastHeartbeat)
	assert.EqualValues(t, 1, *st.LastHeartbeat)

	require.NoError(t, m.RequestHeartbeat())
	assert.Equal(t, 1, c.read().Op)

	// A message without a mention comes without its text, as for a bot
	// that has no message-content intent.
	_, err := m.SendMessage(channelID, ana.ID, "lunch?")
	require.NoError(t, err)
	ev := c.read()
	assert.Equal(t, "MESSAGE_CREATE", ev.T)
	assert.EqualValues(t, 2, ev.S)
	var msg struct {
		Content string `json:"content"`
		GuildID string `json:"guild_id"`
		Member  *struct {
			Roles []string `json:"roles"`
		} `json:"member"`
		Mentions []struct {
			ID string `json:"id"`
		} `json:"mentions"`
	}
	require.NoError(t, json.Unmarshal(ev.D, &msg))
	assert.Empty(t, msg.Content)
	assert.Equal(t, discordmock.GuildID, msg.GuildID)
	require.NotNil(t, msg.Member)
	assert.Equal(t, []string{roleID}, msg.Member.Roles)

	_, err = m.SendMention(channelID, ana.ID, "hello")
	require.NoError(t, err)
	msg.Member = nil
	require.NoError(t, json.Unmarshal(c.read().D, &msg))
	assert.Equal(t, "<@"+discordmock.BotUserID+"> hello", msg.Content)
	require.Len(t, msg.Mentions, 1)
	assert.Equal(t, discordmock.BotUserID, msg.Mentions[0].ID)

	// A direct message has its text, and neither server nor member.
	_, err = m.SendDM(eve.ID, "psst")
	require.NoError(t, err)
	msg.GuildID, msg.Member = "", nil
	require.NoError(t, json.Unmarshal(c.read().D, &msg))
	assert.Equal(t, "psst", msg.Content)
	assert.Empty(t, msg.GuildID)
	assert.Nil(t, msg.Member)
}

func TestGatewayRefusals(t *testing.T) {
	t.Parallel()
	m := newMock(t)

	c := dial(t, m.GatewayURL())
	c.read()
	c.send(2, map[string]any{"token": "wrong", "intents": 0})
	assert.Equal(t, 4004, c.closeCode(), "a wrong token")

	c = dial(t, m.GatewayURL())
	c.read()
	c.send(2, map[string]any{"token": token, "intents": discordmock.IntentMessageContent})
	assert.Equal(t, 4014, c.closeCode(), "a privileged intent the application has not enabled")

	c = dial(t, m.GatewayURL())
	c.read()
	c.send(2, map[string]any{"token": token, "intents": 1 << 30})
	assert.Equal(t, 4013, c.closeCode(), "an intent that does not exist")

	c = dial(t, m.GatewayURL())
	c.read()
	c.send(3, nil)
	assert.Equal(t, 4001, c.closeCode(), "an opcode the mock does not take")

	c, _ = identify(t, m)
	c.send(2, map[string]any{"token": token, "intents": 0})
	assert.Equal(t, 4005, c.closeCode(), "a second identify")

	ws, resp, err := websocket.DefaultDialer.Dial(m.GatewayURL()+"?v=6&encoding=json", nil)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, 4012, (&client{t: t, ws: ws}).closeCode(), "a gateway version the mock does not speak")
	_ = ws.Close()

	// With the intent allowed, the text of every message comes through.
	open := newMock(t, func(o *discordmock.Options) { o.AllowedIntents = discordmock.IntentMessageContent })
	c = dial(t, open.GatewayURL())
	c.read()
	c.send(2, map[string]any{"token": token, "intents": discordmock.IntentGuildMessages | discordmock.IntentMessageContent})
	require.Equal(t, "READY", c.read().T)
	_, err = open.SendMessage(channelID, ana.ID, "lunch?")
	require.NoError(t, err)
	assert.Contains(t, string(c.read().D), `"content":"lunch?"`)
}

func TestGatewayResumeReplaysWhatWasMissed(t *testing.T) {
	t.Parallel()
	m := newMock(t)
	c, session := identify(t, m)

	_, err := m.SendMention(channelID, ana.ID, "one")
	require.NoError(t, err)
	require.EqualValues(t, 2, c.read().S)

	m.Drop()
	_, err = m.SendMention(channelID, ana.ID, "two")
	require.NoError(t, err, "the session outlives the connection")
	_, err = m.SendMention(channelID, ana.ID, "three")
	require.NoError(t, err)

	c = dial(t, m.ResumeURL())
	require.Equal(t, 10, c.read().Op)
	c.send(6, map[string]any{"token": token, "session_id": session, "seq": 2})
	assert.Contains(t, string(c.read().D), "two")
	assert.Contains(t, string(c.read().D), "three")
	resumed := c.read()
	assert.Equal(t, "RESUMED", resumed.T)
	assert.EqualValues(t, 5, resumed.S)

	st := m.Stats()
	assert.Equal(t, 1, st.Identifies)
	assert.Equal(t, 1, st.Resumes)
	assert.Equal(t, 2, st.Connections)
	assert.Equal(t, 1, st.ResumeConnections)
	assert.True(t, st.Connected)
}

func TestGatewayRefusesAResumeItCannotServe(t *testing.T) {
	t.Parallel()
	m := newMock(t)
	_, session := identify(t, m)

	// A sequence number the session never reached.
	c := dial(t, m.ResumeURL())
	c.read()
	c.send(6, map[string]any{"token": token, "session_id": session, "seq": 99})
	invalid := c.read()
	assert.Equal(t, 9, invalid.Op)
	assert.JSONEq(t, "false", string(invalid.D))

	// The session is gone now: the bot identifies again on a new connection.
	c, again := identify(t, m)
	assert.NotEqual(t, session, again)

	// Invalid Session and Reconnect, on request.
	require.NoError(t, m.InvalidateSession(true))
	invalid = c.read()
	assert.Equal(t, 9, invalid.Op)
	assert.JSONEq(t, "true", string(invalid.D))
	require.NoError(t, m.RequestReconnect())
	assert.Equal(t, 7, c.read().Op)

	m.CloseGateway(4009, "Session timed out")
	assert.Equal(t, 4009, c.closeCode())
	require.ErrorIs(t, m.RequestReconnect(), discordmock.ErrNotConnected)
}

func TestClickMustBeAcknowledgedInTime(t *testing.T) {
	t.Parallel()
	m := newMock(t)
	c, _ := identify(t, m)

	code, posted, _ := api(t, m, "POST", "/channels/"+channelID+"/messages", map[string]any{
		"content":    "Merge?",
		"components": []any{map[string]any{"type": 1, "components": []any{btn("yes")}}},
	})
	require.Equal(t, 200, code)
	messageID, _ := posted["id"].(string)

	_, err := m.ClickButton(messageID, "No such button", ana.ID)
	require.ErrorContains(t, err, "has no button")

	// Nobody answers: the click fails, as Discord shows it to the user.
	_, err = m.ClickButton(messageID, "Go", ana.ID)
	require.ErrorIs(t, err, discordmock.ErrInteractionFailed)
	var late struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	require.NoError(t, json.Unmarshal(c.read().D, &late))
	code, fault, _ := api(t, m, "POST", "/interactions/"+late.ID+"/"+late.Token+"/callback", map[string]any{"type": 6})
	assert.Equal(t, 404, code, "after the deadline the token no longer works")
	assert.InDelta(t, 10062, fault["code"], 0)

	// Answered in time.
	type result struct {
		click discordmock.Click
		err   error
	}
	done := make(chan result, 1)
	go func() {
		click, err := m.ClickButton(messageID, "Go", ana.ID)
		done <- result{click, err}
	}()
	var in struct {
		ID     string `json:"id"`
		Token  string `json:"token"`
		Member struct {
			User struct {
				ID string `json:"id"`
			} `json:"user"`
			Roles []string `json:"roles"`
		} `json:"member"`
		Data struct {
			CustomID string `json:"custom_id"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(c.read().D, &in))
	assert.Equal(t, "yes", in.Data.CustomID)
	assert.Equal(t, ana.ID, in.Member.User.ID)
	assert.Equal(t, []string{roleID}, in.Member.Roles)

	callback := "/interactions/" + in.ID + "/" + in.Token + "/callback"
	code, _, _ = api(t, m, "POST", "/webhooks/"+discordmock.ApplicationID+"/"+in.Token, map[string]any{"content": "too early"})
	assert.Equal(t, 404, code, "a follow-up needs the interaction to be answered first")
	code, _, _ = api(t, m, "POST", callback, map[string]any{"type": 6}, "Authorization", "")
	require.Equal(t, 204, code, "the token in the path is the authorisation")
	res := <-done
	require.NoError(t, res.err)
	assert.Equal(t, 6, res.click.Callback)
	assert.Equal(t, in.ID, res.click.InteractionID)

	code, fault, _ = api(t, m, "POST", callback, map[string]any{"type": 6})
	assert.Equal(t, 400, code)
	assert.InDelta(t, 40060, fault["code"], 0, "an interaction is answered once")

	code, _, _ = api(t, m, "POST", "/webhooks/"+discordmock.ApplicationID+"/"+in.Token, map[string]any{"content": "noted", "flags": 64})
	require.Equal(t, 200, code)
	assert.Equal(t, []discordmock.Followup{{InteractionID: in.ID, Content: "noted", Flags: 64}}, m.Followups())
}
