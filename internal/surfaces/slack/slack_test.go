package slack

import (
	"context"
	"log/slog"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/chat"
)

func TestNew(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		cfg      config.Slack
		wantMode string
		wantErr  string
	}{
		{name: "socket is the default", cfg: config.Slack{BotToken: "xoxb-1", AppToken: "xapp-1"}, wantMode: ModeSocket},
		{name: "socket", cfg: config.Slack{Mode: "socket", BotToken: "xoxb-1", AppToken: "xapp-1"}, wantMode: ModeSocket},
		{name: "http", cfg: config.Slack{Mode: "HTTP", BotToken: "xoxb-1", SigningSecret: "s"}, wantMode: ModeHTTP},
		{name: "no bot token", cfg: config.Slack{AppToken: "xapp-1"}, wantErr: "bot_token is required"},
		{name: "socket without an app token", cfg: config.Slack{BotToken: "xoxb-1"}, wantErr: "app_token is required"},
		{name: "http without a signing secret", cfg: config.Slack{Mode: "http", BotToken: "xoxb-1"}, wantErr: "signing_secret is required"},
		{name: "unknown mode", cfg: config.Slack{Mode: "rtm", BotToken: "xoxb-1"}, wantErr: "unknown mode"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			a, err := New(tt.cfg)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantMode, a.Mode())
			assert.Equal(t, "slack", a.Name())
		})
	}
}

func TestRoutesAndRunByMode(t *testing.T) {
	t.Parallel()
	socket, err := New(config.Slack{BotToken: "xoxb-1", AppToken: "xapp-1"})
	require.NoError(t, err)
	assert.Empty(t, socket.Routes(&recorder{}), "socket mode needs no routes")

	web, err := New(config.Slack{Mode: "http", BotToken: "xoxb-1", SigningSecret: "s"})
	require.NoError(t, err)
	routes := web.Routes(&recorder{})
	assert.Len(t, routes, 2)
	assert.Contains(t, routes, "/slack/events")
	assert.Contains(t, routes, "/slack/interactive")

	// In http mode Run has nothing to hold: it returns when ctx ends.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- web.Run(ctx, &recorder{}) }()
	select {
	case err := <-done:
		t.Fatalf("Run returned before ctx ended: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
	}
}

func TestCheck(t *testing.T) {
	t.Parallel()
	mock := newMock(t)
	ctx := context.Background()
	quiet := WithLogger(slog.New(slog.DiscardHandler))

	t.Run("http mode with a working token", func(t *testing.T) {
		t.Parallel()
		a, err := New(config.Slack{Mode: "http", BotToken: testBotToken, SigningSecret: testSecret, APIURL: mock.APIURL()}, quiet)
		require.NoError(t, err)
		require.NoError(t, a.Check(ctx))
	})
	t.Run("the API URL may lack its trailing slash", func(t *testing.T) {
		t.Parallel()
		a, err := New(config.Slack{Mode: "http", BotToken: testBotToken, SigningSecret: testSecret, APIURL: mock.URL() + "/api"}, quiet)
		require.NoError(t, err)
		require.NoError(t, a.Check(ctx))
	})
	t.Run("socket mode with a working token", func(t *testing.T) {
		t.Parallel()
		a, err := New(config.Slack{BotToken: testBotToken, AppToken: testAppToken, APIURL: mock.APIURL()}, quiet)
		require.NoError(t, err)
		require.NoError(t, a.Check(ctx))
	})
	t.Run("a refused bot token", func(t *testing.T) {
		t.Parallel()
		a, err := New(config.Slack{Mode: "http", BotToken: "xoxb-wrong", SigningSecret: testSecret, APIURL: mock.APIURL()}, quiet)
		require.NoError(t, err)
		require.ErrorContains(t, a.Check(ctx), "invalid_auth")
	})
	t.Run("an app token that is not one", func(t *testing.T) {
		t.Parallel()
		a, err := New(config.Slack{BotToken: testBotToken, AppToken: "xoxb-pasted-the-wrong-one", APIURL: mock.APIURL()}, quiet)
		require.NoError(t, err)
		require.ErrorContains(t, a.Check(ctx), "xapp-")
	})
}

// countingTransport counts the requests of an HTTP client.
type countingTransport struct{ n atomic.Int64 }

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.n.Add(1)
	return http.DefaultTransport.RoundTrip(r)
}

func TestWithHTTPClient(t *testing.T) {
	t.Parallel()
	mock := newMock(t)
	transport := &countingTransport{}
	a, err := New(
		config.Slack{Mode: "http", BotToken: testBotToken, SigningSecret: testSecret, APIURL: mock.APIURL()},
		WithHTTPClient(&http.Client{Transport: transport}),
		WithLogger(nil), // ignored: the default stays
	)
	require.NoError(t, err)
	require.NoError(t, a.Check(context.Background()))
	_, err = a.Post(context.Background(), chat.Thread{Channel: "C1"}, chat.Outgoing{Text: "hi"})
	require.NoError(t, err)
	assert.EqualValues(t, 2, transport.n.Load(), "auth.test and chat.postMessage went through the given client")
}

func TestLRU(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	c := newLRU[string, int](2, time.Minute, func() time.Time { return now })

	assert.True(t, c.addIfAbsent("a", 1))
	assert.False(t, c.addIfAbsent("a", 9), "a is there already")
	c.put("b", 2)
	v, ok := c.get("a") // a is now the most recently used
	assert.True(t, ok)
	assert.Equal(t, 1, v)

	c.put("c", 3) // evicts b, the least recently used
	_, ok = c.get("b")
	assert.False(t, ok)
	_, ok = c.get("a")
	assert.True(t, ok)
	assert.Equal(t, 2, c.size())

	c.remove("a")
	assert.True(t, c.addIfAbsent("a", 4), "a was forgotten")
	c.put("a", 5)
	v, _ = c.get("a")
	assert.Equal(t, 5, v)

	// Entries expire.
	now = now.Add(2 * time.Minute)
	_, ok = c.get("a")
	assert.False(t, ok)
	assert.True(t, c.addIfAbsent("c", 6), "c expired")

	// A cache never holds less than one entry, and without a TTL keeps it.
	one := newLRU[string, int](0, 0, func() time.Time { return now })
	one.put("x", 1)
	now = now.Add(1000 * time.Hour)
	_, ok = one.get("x")
	assert.True(t, ok)
	one.put("y", 2)
	_, ok = one.get("x")
	assert.False(t, ok)
}
