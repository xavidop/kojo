package mattermost

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
)

func quiet() Option { return WithLogger(slog.New(slog.DiscardHandler)) }

func TestNew(t *testing.T) {
	ok := config.Mattermost{URL: "https://chat.example.com", Token: "tok", ActionSecret: "s"}

	t.Run("derives the WebSocket and action URLs", func(t *testing.T) {
		a, err := New(ok, "https://kojo.example.com/", quiet())
		require.NoError(t, err)
		assert.Equal(t, "mattermost", a.Name())
		assert.Equal(t, "https://chat.example.com", a.base)
		assert.Equal(t, "wss://chat.example.com/api/v4/websocket", a.wsURL)
		assert.Equal(t, "https://kojo.example.com/mattermost/actions", a.actionURL)
	})

	t.Run("keeps a subpath and drops the trailing slash", func(t *testing.T) {
		cfg := ok
		cfg.URL = "http://intranet.example.com:8065/chat/"
		a, err := New(cfg, "http://kojo:8080", quiet())
		require.NoError(t, err)
		assert.Equal(t, "http://intranet.example.com:8065/chat", a.base)
		assert.Equal(t, "ws://intranet.example.com:8065/chat/api/v4/websocket", a.wsURL)
	})

	t.Run("refuses what cannot work", func(t *testing.T) {
		for name, tc := range map[string]struct {
			cfg    config.Mattermost
			public string
			want   string
		}{
			"no url":        {config.Mattermost{Token: "tok"}, "https://kojo.example.com", "url"},
			"bad url":       {config.Mattermost{URL: "chat.example.com", Token: "tok"}, "https://kojo.example.com", "not an http(s) URL"},
			"no token":      {config.Mattermost{URL: "https://chat.example.com"}, "https://kojo.example.com", "token is required"},
			"no public url": {ok, "", "public URL"},
		} {
			_, err := New(tc.cfg, tc.public, quiet())
			require.Error(t, err, name)
			assert.ErrorContains(t, err, tc.want, name)
		}
	})

	t.Run("makes up an action secret when none is configured", func(t *testing.T) {
		cfg := ok
		cfg.ActionSecret = ""
		logs := &syncBuffer{}
		a, err := New(cfg, "https://kojo.example.com", WithLogger(slog.New(slog.NewTextHandler(logs, nil))))
		require.NoError(t, err)
		b, err := New(cfg, "https://kojo.example.com", quiet())
		require.NoError(t, err)

		assert.Len(t, a.secret, 32)
		assert.NotEqual(t, a.secret, b.secret, "every process gets its own secret")
		assert.Contains(t, logs.String(), "no action_secret is configured")
	})
}

func TestCheck(t *testing.T) {
	t.Run("accepts a working token and learns who the bot is", func(t *testing.T) {
		s := newStack(t)
		require.NoError(t, s.adapter.Check(ctxT(t)))

		id, known := s.adapter.identity()
		require.True(t, known)
		assert.Equal(t, identity{userID: fakeBot.ID, username: "kojo", isBot: true}, id)
		assert.Contains(t, s.logs.String(), "username=kojo")
		assert.Contains(t, s.logs.String(), "user_id="+fakeBot.ID)
		assert.NotContains(t, s.logs.String(), fakeToken, "the token is never logged")
	})

	t.Run("fails on the token of a person", func(t *testing.T) {
		s := newStack(t)
		s.fake.mu.Lock()
		s.fake.bot.IsBot = false
		s.fake.mu.Unlock()
		err := s.adapter.Check(ctxT(t))
		require.Error(t, err)
		assert.ErrorContains(t, err, "belongs to the user account @kojo, not to a bot account")

		// Running with it is not refused, but it is said.
		s.run(t)
		require.Eventually(t, func() bool {
			return strings.Contains(s.logs.String(), "every direct message to that person is taken for a request")
		}, 5*time.Second, 5*time.Millisecond)
	})

	t.Run("fails on a token the server refuses", func(t *testing.T) {
		s := newStack(t)
		s.fake.setToken("another-token")
		err := s.adapter.Check(ctxT(t))
		require.Error(t, err)
		assert.ErrorContains(t, err, "does not accept the token")
		assert.ErrorContains(t, err, "HTTP 401")
		assert.NotContains(t, err.Error(), fakeToken)
	})

	t.Run("fails on a URL that is not a Mattermost server", func(t *testing.T) {
		other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"hello":"world"}`))
		}))
		t.Cleanup(other.Close)
		a, err := New(config.Mattermost{URL: other.URL, Token: "tok", ActionSecret: "s"}, "https://kojo.example.com", quiet())
		require.NoError(t, err)
		assert.ErrorContains(t, a.Check(ctxT(t)), "is this the URL of a Mattermost server")
	})

	t.Run("fails when the server cannot be reached", func(t *testing.T) {
		other := httptest.NewServer(http.NotFoundHandler())
		other.Close()
		a, err := New(config.Mattermost{URL: other.URL, Token: "tok", ActionSecret: "s"}, "https://kojo.example.com", quiet())
		require.NoError(t, err)
		assert.ErrorContains(t, a.Check(ctxT(t)), "users/me")
	})
}

func TestCallRetriesWhenRateLimited(t *testing.T) {
	s := newStack(t)
	s.fake.failOnce("GET /users/me", http.StatusTooManyRequests)

	require.NoError(t, s.adapter.Check(ctxT(t)))
	assert.Equal(t, 2, s.fake.called("GET /users/me"), "the rate limited call is made again")
}

func TestCallReportsTheServersError(t *testing.T) {
	s := newStack(t)
	s.fake.failOnce("GET /users/me", http.StatusInternalServerError)

	err := s.adapter.call(context.Background(), http.MethodGet, "/users/me", nil, nil)
	apiErr, ok := err.(*apiError)
	require.True(t, ok, "an *apiError, got %T", err)
	assert.Equal(t, http.StatusInternalServerError, apiErr.StatusCode)
	assert.Equal(t, "api.test.queued", apiErr.ID)
	assert.False(t, refused(err))
}

func TestLookupUser(t *testing.T) {
	s := newStack(t)
	ctx := ctxT(t)

	assert.Equal(t, userInfo{name: "Ana Ruiz", email: "ana@example.com"}, s.adapter.lookupUser(ctx, ana.ID))
	assert.Equal(t, userInfo{name: "Bo", email: "bo@example.com"}, s.adapter.lookupUser(ctx, bo.ID), "the nickname when there is no full name")
	assert.Equal(t, userInfo{}, s.adapter.lookupUser(ctx, "nobody"), "a failed lookup gives nothing")
	assert.Equal(t, userInfo{}, s.adapter.lookupUser(ctx, ""))

	// An answer with an email is cached.
	before := s.fake.called("GET /users/" + ana.ID)
	s.adapter.lookupUser(ctx, ana.ID)
	assert.Equal(t, before, s.fake.called("GET /users/"+ana.ID))
}
