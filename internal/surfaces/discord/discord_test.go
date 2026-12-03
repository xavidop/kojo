package discord

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/test/discordmock"
)

func TestNew(t *testing.T) {
	t.Parallel()
	a, err := New(config.Discord{BotToken: "  Bot abc.def  ", GuildID: "1"})
	require.NoError(t, err)
	assert.Equal(t, "abc.def", a.cfg.BotToken, "the token is used bare, however it was pasted")
	assert.Equal(t, "https://discord.com/api/v10", a.rest.base)
	assert.Equal(t, "discord", a.Name())

	a, err = New(config.Discord{BotToken: "t", GuildID: "1", APIURL: "http://mock:8090/api/"})
	require.NoError(t, err)
	assert.Equal(t, "http://mock:8090/api/v10", a.rest.base)

	bad := map[string]config.Discord{
		"bot_token is required":           {GuildID: "1"},
		"guild_id is required":            {BotToken: "t"},
		`"owner" (role 5) is not a kōjō`:  {BotToken: "t", GuildID: "1", Roles: map[string]string{"5": "owner"}},
		`"Operator" (role 5) is not a kō`: {BotToken: "t", GuildID: "1", Roles: map[string]string{"5": "Operator"}},
	}
	for want, cfg := range bad {
		_, err := New(cfg)
		require.ErrorContains(t, err, want)
	}
}

func TestIntents(t *testing.T) {
	t.Parallel()
	// GUILD_MESSAGES (1 << 9) and DIRECT_MESSAGES (1 << 12): no privileged
	// intent, so nothing has to be enabled in the developer portal.
	assert.Equal(t, 4608, Intents)
}

func TestCheck(t *testing.T) {
	t.Parallel()
	mock := newMock(t)
	var logs bytes.Buffer
	a, err := New(testConfig(mock), WithLogger(slog.New(slog.NewTextHandler(&logs, nil))),
		WithHTTPClient(&http.Client{Timeout: 5 * time.Second}))
	require.NoError(t, err)

	require.NoError(t, a.Check(t.Context()))
	assert.Equal(t, discordmock.BotUserID, a.self().userID)
	// kojo doctor shows the log: it names the bot and the server.
	assert.Contains(t, logs.String(), "bot=kojo")
	assert.Contains(t, logs.String(), "server=Acme")
	assert.NotContains(t, logs.String(), testToken)
}

func TestCheckFindsWhatIsWrong(t *testing.T) {
	t.Parallel()
	mock := newMock(t)
	tests := []struct {
		name   string
		mutate func(*config.Discord)
		want   string
	}{
		{"a wrong token", func(c *config.Discord) { c.BotToken = "wrong" }, "Discord refused bot_token"},
		{"a token of another application", func(c *config.Discord) { c.ApplicationID = "123" },
			"bot_token belongs to application " + discordmock.ApplicationID + ", not to application_id 123"},
		{"a server the bot is not in", func(c *config.Discord) { c.GuildID = "100000000000000099" },
			"the bot is not a member of server 100000000000000099"},
		{"role IDs the server does not have", func(c *config.Discord) {
			c.Roles = map[string]string{roleOps: "operator", "309": "admin", "308": "viewer"}
		}, `server "Acme" has no role with ID 308, 309`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := newAdapter(t, mock, tt.mutate).Check(t.Context())
			require.ErrorContains(t, err, tt.want)
			assert.NotContains(t, err.Error(), "wrong")
		})
	}

	// No application_id: the application is not asked about. The server's
	// own ID is a role every member has.
	a := newAdapter(t, mock, func(c *config.Discord) {
		c.ApplicationID = ""
		c.Roles = map[string]string{discordmock.GuildID: "viewer"}
	})
	before := mock.APICalls("GET /applications/@me")
	require.NoError(t, a.Check(t.Context()))
	assert.Equal(t, before, mock.APICalls("GET /applications/@me"))
}

func TestCheckRefusesAUserToken(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "1", "username": "ana"})
	}))
	t.Cleanup(srv.Close)
	a, err := New(config.Discord{BotToken: "t", GuildID: "1", APIURL: srv.URL}, WithLogger(slog.New(slog.DiscardHandler)))
	require.NoError(t, err)
	require.ErrorContains(t, a.Check(t.Context()), "does not belong to a bot user")
}

func TestCheckWhenDiscordIsDown(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	a, err := New(config.Discord{BotToken: "t", GuildID: "1", APIURL: srv.URL}, WithLogger(slog.New(slog.DiscardHandler)))
	require.NoError(t, err)
	require.ErrorContains(t, a.Check(t.Context()), "discord: get the bot's user: GET /users/@me:")
}

func TestInviteURL(t *testing.T) {
	t.Parallel()
	got, err := InviteURL("900000000000000002", "")
	require.NoError(t, err)
	// View Channel, Send Messages, Read Message History, Send Messages in Threads.
	assert.Equal(t, "https://discord.com/oauth2/authorize?client_id=900000000000000002&permissions=274877975552&scope=bot", got)
	assert.Equal(t, 1<<10|1<<11|1<<16|1<<38, Permissions)

	got, err = InviteURL("900000000000000002", "100000000000000001")
	require.NoError(t, err)
	assert.Equal(t, "https://discord.com/oauth2/authorize?client_id=900000000000000002&disable_guild_select=true&guild_id=100000000000000001&permissions=274877975552&scope=bot", got)

	_, err = InviteURL("", "")
	require.ErrorContains(t, err, "not an application ID")
	_, err = InviteURL("my-app", "")
	require.Error(t, err)
	_, err = InviteURL("1", "my server")
	require.ErrorContains(t, err, "not a server ID")
}

func TestIsSnowflake(t *testing.T) {
	t.Parallel()
	for _, ok := range []string{"1", "900000000000000001", "18446744073709551615"} {
		assert.True(t, isSnowflake(ok), ok)
	}
	for _, bad := range []string{"", "12a", "-1", "1.5", " 1", "１２３", "184467440737095516150"} {
		assert.False(t, isSnowflake(bad), bad)
	}
}

func TestLRU(t *testing.T) {
	t.Parallel()
	now := time.Unix(1000, 0)
	c := newLRU[string, int](2, time.Minute, func() time.Time { return now })

	assert.True(t, c.addIfAbsent("a", 1))
	assert.False(t, c.addIfAbsent("a", 2), "already there")
	c.put("b", 2)
	v, ok := c.get("a") // a is now the most recently used
	assert.True(t, ok)
	assert.Equal(t, 1, v)

	c.put("c", 3) // evicts b, the least recently used
	_, ok = c.get("b")
	assert.False(t, ok)
	assert.Equal(t, 2, c.size())

	c.remove("a")
	assert.True(t, c.addIfAbsent("a", 4))

	now = now.Add(2 * time.Minute)
	_, ok = c.get("c")
	assert.False(t, ok, "expired")
	assert.True(t, c.addIfAbsent("a", 5), "an expired key can be added again")

	forever := newLRU[string, int](0, 0, func() time.Time { return now })
	forever.put("x", 1)
	now = now.Add(1000 * time.Hour)
	_, ok = forever.get("x")
	assert.True(t, ok, "ttl 0 never expires")
	forever.put("y", 2)
	assert.Equal(t, 1, forever.size(), "the limit is at least one")
}
