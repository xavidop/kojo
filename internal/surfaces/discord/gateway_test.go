package discord

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/test/discordmock"
)

func TestRunIdentifiesWithTheMinimalIntents(t *testing.T) {
	t.Parallel()
	s := newStack(t)

	id := s.mock.LastIdentify()
	assert.Equal(t, discordmock.IntentGuildMessages|discordmock.IntentDirectMessages, id.Intents,
		"server messages and direct messages, and no privileged intent")
	assert.Equal(t, map[string]string{"os": runtime.GOOS, "browser": "kojo", "device": "kojo"}, id.Properties)

	st := s.mock.Stats()
	assert.Equal(t, 1, st.Identifies)
	assert.Equal(t, 0, st.ResumeConnections, "a new session connects to the URL of GET /gateway/bot")
	assert.Equal(t, 1, s.mock.APICalls("GET /gateway/bot"))
	require.Eventually(t, func() bool {
		return s.adapter.self() == identity{userID: discordmock.BotUserID, username: discordmock.BotUsername}
	}, wait, 2*time.Millisecond, "Ready tells the bot who it is")
	assert.Nil(t, s.adapter.Routes(s.handler), "nothing to mount: clicks come over the gateway")
	assert.Equal(t, "discord", s.adapter.Name())
}

func TestRunSendsHeartbeats(t *testing.T) {
	t.Parallel()
	s := newStack(t)

	waitFor(t, s.mock, "three heartbeats", func(st discordmock.Stats) bool { return st.Heartbeats >= 3 })
	st := s.mock.Stats()
	require.NotNil(t, st.LastHeartbeat, "a heartbeat carries the last sequence number")
	assert.Equal(t, st.Sequence, *st.LastHeartbeat)
	assert.Equal(t, 1, st.Connections, "acknowledged heartbeats keep the connection")
}

func TestRunAnswersAHeartbeatRequest(t *testing.T) {
	t.Parallel()
	// With an hour between heartbeats, only the first one (sent at once:
	// the test's jitter is 0) and requested ones are sent.
	mock := newMock(t, func(o *discordmock.Options) { o.HeartbeatInterval = time.Hour })
	s := run(t, mock, newAdapter(t, mock))

	waitFor(t, mock, "the first heartbeat", func(st discordmock.Stats) bool { return st.Heartbeats == 1 })
	require.NoError(t, s.mock.RequestHeartbeat())
	waitFor(t, mock, "the requested heartbeat", func(st discordmock.Stats) bool { return st.Heartbeats == 2 })
}

func TestRunResumesAfterTheConnectionDrops(t *testing.T) {
	t.Parallel()
	s := newStack(t)

	_, err := s.mock.SendMention(channel, ana.ID, "before the drop")
	require.NoError(t, err)
	s.handler.waitMessages(t, 1)

	s.mock.Drop()
	// Sent while the bot is away: Discord keeps it for the resume.
	_, err = s.mock.SendMention(channel, ana.ID, "during the drop")
	require.NoError(t, err)

	waitFor(t, s.mock, "a resume", func(st discordmock.Stats) bool { return st.Resumes == 1 && st.Connected })
	got := s.handler.waitMessages(t, 2)
	assert.Equal(t, "during the drop", got[1].Text, "the missed event is replayed")

	st := s.mock.Stats()
	assert.Equal(t, 1, st.Identifies, "resuming does not identify again")
	assert.Equal(t, 1, st.ResumeConnections, "the resume goes to resume_gateway_url")
	assert.Equal(t, 1, s.mock.APICalls("GET /gateway/bot"))

	// The resumed connection works like the first one.
	_, err = s.mock.SendMention(channel, ana.ID, "after the resume")
	require.NoError(t, err)
	got = s.handler.waitMessages(t, 3)
	assert.Equal(t, "after the resume", got[2].Text)
	assert.Len(t, s.handler.Messages(), 3, "nothing was delivered twice")
}

func TestRunResumesWhenDiscordAsksToReconnect(t *testing.T) {
	t.Parallel()
	s := newStack(t)

	require.NoError(t, s.mock.RequestReconnect())
	waitFor(t, s.mock, "a resume", func(st discordmock.Stats) bool { return st.Resumes == 1 && st.Connected })
	assert.Equal(t, 1, s.mock.Stats().Identifies)
}

func TestRunResumesAfterAResumableInvalidSession(t *testing.T) {
	t.Parallel()
	s := newStack(t)

	require.NoError(t, s.mock.InvalidateSession(true))
	waitFor(t, s.mock, "a resume", func(st discordmock.Stats) bool { return st.Resumes == 1 && st.Connected })
	assert.Equal(t, 1, s.mock.Stats().Identifies)
}

func TestRunIdentifiesAgainAfterInvalidSession(t *testing.T) {
	t.Parallel()
	s := newStack(t)

	require.NoError(t, s.mock.InvalidateSession(false))
	waitFor(t, s.mock, "a second identify", func(st discordmock.Stats) bool { return st.Identifies == 2 && st.Connected })
	st := s.mock.Stats()
	assert.Equal(t, 0, st.Resumes)
	assert.Equal(t, 0, st.ResumeConnections, "a new session starts at the URL of GET /gateway/bot")
	assert.Equal(t, 2, s.mock.APICalls("GET /gateway/bot"))

	_, err := s.mock.SendMention(channel, ana.ID, "still there?")
	require.NoError(t, err)
	s.handler.waitMessages(t, 1)
}

func TestRunIdentifiesAgainWhenTheResumeIsRefused(t *testing.T) {
	t.Parallel()
	s := newStack(t)

	// The session times out while the bot is away.
	s.mock.ExpireSession()
	s.mock.Drop()
	waitFor(t, s.mock, "a second identify", func(st discordmock.Stats) bool { return st.Identifies == 2 && st.Connected })
	st := s.mock.Stats()
	assert.Equal(t, 0, st.Resumes, "the resume was answered with Invalid Session")
	assert.Equal(t, 1, st.ResumeConnections, "it was tried first")
}

func TestRunReconnectsWhenHeartbeatsGoUnacknowledged(t *testing.T) {
	t.Parallel()
	s := newStack(t)

	s.mock.AckHeartbeats(false)
	waitFor(t, s.mock, "a new connection", func(st discordmock.Stats) bool { return st.Connections >= 2 })
	s.mock.AckHeartbeats(true)
	waitFor(t, s.mock, "a resume", func(st discordmock.Stats) bool { return st.Resumes >= 1 && st.Connected })
	assert.Equal(t, 1, s.mock.Stats().Identifies, "a dead connection is resumed, not started over")

	_, err := s.mock.SendMention(channel, ana.ID, "back")
	require.NoError(t, err)
	s.handler.waitMessages(t, 1)
}

func TestRunAfterACloseCode(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		code         int
		wantIdentify int
		wantResume   int
	}{
		{name: "unknown error: resume", code: 4000, wantIdentify: 1, wantResume: 1},
		{name: "rate limited: resume", code: 4008, wantIdentify: 1, wantResume: 1},
		{name: "invalid seq: new session", code: 4007, wantIdentify: 2},
		{name: "session timed out: new session", code: 4009, wantIdentify: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newStack(t)
			s.mock.CloseGateway(tt.code, "test")
			waitFor(t, s.mock, "the next session", func(st discordmock.Stats) bool {
				return st.Connected && st.Identifies == tt.wantIdentify && st.Resumes == tt.wantResume
			})
		})
	}
}

func TestRunStopsOnACloseCodeNoReconnectFixes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		code int
		want string
	}{
		{4004, "the bot token was refused"},
		{4011, "kōjō does not shard"},
		{4012, "gateway version 10 is no longer accepted"},
		{4014, "the gateway intents were refused"},
	}
	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			t.Parallel()
			s := newStack(t)
			s.mock.CloseGateway(tt.code, "test")
			select {
			case err := <-s.done:
				require.ErrorContains(t, err, tt.want)
				assert.ErrorContains(t, err, "discord: gateway:")
			case <-time.After(wait):
				t.Fatal("Run kept going")
			}
			s.done <- nil // for the cleanup of run
			assert.Equal(t, 1, s.mock.Stats().Connections, "it did not connect again")
		})
	}
}

func TestRunStopsWhenTheTokenIsRefused(t *testing.T) {
	t.Parallel()
	mock := newMock(t)
	a := newAdapter(t, mock, func(c *config.Discord) { c.BotToken = "not-the-token" })

	err := a.Run(context.Background(), newRecorder())
	require.ErrorContains(t, err, "refused bot_token")
	assert.NotContains(t, err.Error(), "not-the-token")
	assert.Equal(t, 0, mock.Stats().Connections)
}

func TestRunEndsTheSessionWhenItsContextEnds(t *testing.T) {
	t.Parallel()
	s := newStack(t)

	s.stop()
	select {
	case err := <-s.done:
		require.NoError(t, err)
	case <-time.After(wait):
		t.Fatal("Run did not return")
	}
	s.done <- nil
	waitFor(t, s.mock, "the connection to close", func(st discordmock.Stats) bool { return !st.Connected })
	// A normal closure ends the session: there is nothing left to resume.
	require.ErrorIs(t, s.mock.Dispatch("MESSAGE_CREATE", map[string]any{}), discordmock.ErrNotConnected)
}

func TestRunNeedsAHandler(t *testing.T) {
	t.Parallel()
	mock := newMock(t)
	require.ErrorContains(t, newAdapter(t, mock).Run(context.Background(), nil), "needs a handler")
}

func TestRunWaitsWhenNoSessionStartsAreLeft(t *testing.T) {
	t.Parallel()
	mock := newMock(t)
	mock.SetSessionStarts(0, 20*time.Millisecond)
	a := newAdapter(t, mock)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx, newRecorder()) }()
	t.Cleanup(func() {
		cancel()
		assert.NoError(t, <-done)
	})

	// It asks again after the reset time instead of identifying.
	require.Eventually(t, func() bool { return mock.APICalls("GET /gateway/bot") >= 3 }, wait, 5*time.Millisecond)
	assert.Equal(t, 0, mock.Stats().Connections)

	mock.SetSessionStarts(10, 0)
	waitFor(t, mock, "the bot to identify", func(st discordmock.Stats) bool { return st.Connected })
}

func TestRunKeepsTryingWhileDiscordIsUnreachable(t *testing.T) {
	t.Parallel()
	mock := newMock(t)
	// Longer than the REST client waits for a rate limit: each try fails.
	mock.RateLimit("GET /gateway/bot", 2, time.Hour, false)
	a := newAdapter(t, mock)
	a.rest.maxWait = 10 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx, newRecorder()) }()
	t.Cleanup(func() {
		cancel()
		assert.NoError(t, <-done)
	})
	// The bucket stays closed for an hour: Run keeps trying without calling.
	require.Eventually(t, func() bool { return mock.APICalls("GET /gateway/bot") == 1 }, wait, 2*time.Millisecond)
	time.Sleep(60 * time.Millisecond)
	assert.Equal(t, 0, mock.Stats().Connections)
	assert.Equal(t, 1, mock.APICalls("GET /gateway/bot"), "a closed bucket is not called again")
	select {
	case err := <-done:
		t.Fatalf("Run gave up: %v", err)
	default:
	}
}

func TestBackoff(t *testing.T) {
	t.Parallel()
	a := &Adapter{gw: gatewayTuning{backoffMin: time.Second, backoffMax: 10 * time.Second, jitter: func() float64 { return 0 }}}
	assert.Equal(t, time.Second, a.backoff(0), "after a connection that worked")
	assert.Equal(t, time.Second, a.backoff(1))
	assert.Equal(t, 2*time.Second, a.backoff(2))
	assert.Equal(t, 8*time.Second, a.backoff(4))
	assert.Equal(t, 10*time.Second, a.backoff(5), "capped")
	assert.Equal(t, 10*time.Second, a.backoff(60))

	a.gw.jitter = func() float64 { return 0.999 }
	assert.InDelta(t, float64(5*time.Second), float64(a.backoff(60)), float64(50*time.Millisecond), "at most half is taken off")
}

func TestGatewayURL(t *testing.T) {
	t.Parallel()
	got, err := gatewayURL("wss://gateway.discord.gg")
	require.NoError(t, err)
	assert.Equal(t, "wss://gateway.discord.gg/?encoding=json&v=10", got)

	got, err = gatewayURL("wss://gateway-us-east1-b.discord.gg/?v=9")
	require.NoError(t, err)
	assert.Equal(t, "wss://gateway-us-east1-b.discord.gg/?encoding=json&v=10", got)

	for _, bad := range []string{"", "https://discord.com", "gateway.discord.gg", "://x"} {
		_, err := gatewayURL(bad)
		assert.Error(t, err, bad)
	}
}
