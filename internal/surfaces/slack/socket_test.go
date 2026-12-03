package slack

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/chat"
	"github.com/xavidop/kojo/test/slackmock"
)

// socketStack is a socket-mode adapter connected to a Slack mock.
type socketStack struct {
	mock    *slackmock.Mock
	adapter *Adapter
	handler *recorder
	stop    context.CancelFunc
	done    chan error // receives what Run returned
}

func newSocketStack(t *testing.T) *socketStack {
	t.Helper()
	mock := newMock(t)
	adapter, err := New(config.Slack{
		Mode:     ModeSocket,
		BotToken: testBotToken,
		AppToken: testAppToken,
		APIURL:   mock.APIURL(),
	}, WithLogger(slog.New(slog.DiscardHandler)))
	require.NoError(t, err)
	// The mock pings every 50ms; notice a dead connection quickly.
	adapter.pingInterval = time.Second
	adapter.restartDelay = 10 * time.Millisecond

	s := &socketStack{mock: mock, adapter: adapter, handler: &recorder{}, done: make(chan error, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	s.stop = cancel
	go func() { s.done <- adapter.Run(ctx, s.handler) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-s.done:
			assert.NoError(t, err)
		case <-time.After(10 * time.Second):
			t.Error("Run did not return after ctx ended")
		}
	})
	s.waitConnected(t)
	return s
}

func (s *socketStack) waitConnected(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, s.mock.WaitForSocket(ctx))
}

func TestSocketModeRoundTrip(t *testing.T) {
	t.Parallel()
	s := newSocketStack(t)
	ctx := context.Background()
	assert.Empty(t, s.adapter.Routes(s.handler))

	// A mention arrives over the socket; the mock returns once it is acked.
	sent, err := s.mock.SendMention("C0BUILD", ana.ID, "fix the build")
	require.NoError(t, err)
	got := s.handler.Messages()
	require.Len(t, got, 1)
	assert.Equal(t, chat.Incoming{
		Thread:    chat.Thread{Surface: "slack", Channel: "C0BUILD", ThreadID: sent.TS},
		MessageID: sent.TS,
		UserID:    ana.ID,
		UserName:  "Ana Ruiz",
		UserEmail: "ana@example.com",
		Text:      "fix the build",
	}, got[0])

	// So does a DM.
	_, err = s.mock.SendDM(ana.ID, "and you?")
	require.NoError(t, err)
	require.Len(t, s.handler.Messages(), 2)
	assert.True(t, s.handler.Messages()[1].Direct)

	// A redelivered envelope is acknowledged and dropped.
	require.NoError(t, s.mock.Redeliver(sent.EventID))
	assert.Len(t, s.handler.Messages(), 2)

	// An approval, clicked over the socket.
	approval := chat.Approval{ID: "A1", Title: "Merge?"}
	ref, err := s.adapter.AskApproval(ctx, got[0].Thread, approval)
	require.NoError(t, err)
	require.NoError(t, s.mock.ClickButton(ref, "deny", ana.ID))
	actions := s.handler.Actions()
	require.Len(t, actions, 1)
	assert.Equal(t, "A1", actions[0].ApprovalID)
	assert.Equal(t, "deny", actions[0].Value)
	assert.Equal(t, "ana@example.com", actions[0].UserEmail)
	assert.Equal(t, ref, actions[0].Message)
	require.NoError(t, s.adapter.ResolveApproval(ctx, ref, approval, "Denied by @Ana Ruiz"))

	// Run ends with ctx, without an error.
	s.stop()
	select {
	case err := <-s.done:
		require.NoError(t, err)
		s.done <- nil // for the cleanup
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after ctx ended")
	}
}

func TestSocketModeReconnects(t *testing.T) {
	t.Parallel()
	s := newSocketStack(t)

	_, err := s.mock.SendMention("C1", ana.ID, "before")
	require.NoError(t, err)

	// The connection dies; the adapter opens a new one.
	s.mock.DropSockets()
	s.waitConnected(t)

	_, err = s.mock.SendMention("C1", ana.ID, "after")
	require.NoError(t, err)
	got := s.handler.Messages()
	require.Len(t, got, 2)
	assert.Equal(t, "before", got[0].Text)
	assert.Equal(t, "after", got[1].Text)
	assert.GreaterOrEqual(t, s.mock.APICalls("apps.connections.open"), 2)
}

func TestSocketModeDoesNotAckRefusedEvents(t *testing.T) {
	t.Parallel()
	s := newSocketStack(t)

	// The handler cannot take the event: no ack, so Slack will send it again.
	s.handler.fail(errors.New("queue is down"))
	sent, err := s.mock.SendMention("C1", ana.ID, "ship it")
	require.ErrorContains(t, err, "not acknowledged")
	assert.Empty(t, s.handler.Messages())

	// The retry is handled, not mistaken for a duplicate.
	s.handler.fail(nil)
	require.NoError(t, s.mock.Redeliver(sent.EventID))
	require.Len(t, s.handler.Messages(), 1)
	assert.Equal(t, "ship it", s.handler.Messages()[0].Text)
}

func TestSocketModeRefusedToken(t *testing.T) {
	t.Parallel()
	mock := newMock(t)
	adapter, err := New(config.Slack{
		BotToken: testBotToken,
		AppToken: "xapp-revoked",
		APIURL:   mock.APIURL(),
	}, WithLogger(slog.New(slog.DiscardHandler)))
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = adapter.Run(ctx, &recorder{})
	require.ErrorContains(t, err, "invalid_auth", "a refused token is not retried forever")

	require.ErrorContains(t, adapter.Run(ctx, nil), "handler")
}
