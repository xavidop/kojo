package mattermost

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/chat"
)

const testSecret = "test-action-secret"

// recorder is a chat.Handler that keeps what it receives.
type recorder struct {
	mu       sync.Mutex
	messages []chat.Incoming
	actions  []chat.Action
	calls    int
	errs     []error       // returned by the next calls, one each
	err      error         // returned by every call once errs is used up
	delay    time.Duration // how long OnAction takes
	onAction func(chat.Action)
}

func (r *recorder) next() error {
	r.calls++
	if len(r.errs) > 0 {
		err := r.errs[0]
		r.errs = r.errs[1:]
		return err
	}
	return r.err
}

func (r *recorder) OnMessage(_ context.Context, m chat.Incoming) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.next(); err != nil {
		return err
	}
	r.messages = append(r.messages, m)
	return nil
}

func (r *recorder) OnAction(_ context.Context, a chat.Action) error {
	r.mu.Lock()
	delay, hook := r.delay, r.onAction
	r.mu.Unlock()
	time.Sleep(delay)

	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.next(); err != nil {
		return err
	}
	r.actions = append(r.actions, a)
	if hook != nil {
		hook(a)
	}
	return nil
}

func (r *recorder) fail(always error, first ...error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.err, r.errs = always, first
}

func (r *recorder) Messages() []chat.Incoming {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]chat.Incoming(nil), r.messages...)
}

func (r *recorder) Actions() []chat.Action {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]chat.Action(nil), r.actions...)
}

func (r *recorder) Calls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

// syncBuffer is a bytes.Buffer that several goroutines may write to.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// stack is an adapter wired to a fake Mattermost server in both directions:
// the adapter calls the fake's API and WebSocket, and the fake posts clicks
// to the adapter's route on a kōjō test server.
type stack struct {
	fake    *fakeServer
	adapter *Adapter
	handler *recorder
	kojo    *httptest.Server
	logs    *syncBuffer
}

func newStack(t *testing.T) *stack {
	t.Helper()
	fake := newFakeServer(t)
	mux := http.NewServeMux()
	kojo := httptest.NewServer(mux)
	t.Cleanup(kojo.Close)

	logs := &syncBuffer{}
	adapter, err := New(
		config.Mattermost{URL: fake.url(), Token: fakeToken, ActionSecret: testSecret},
		kojo.URL,
		WithLogger(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))),
	)
	require.NoError(t, err)
	// Short pauses, so that reconnects and retries do not slow the tests.
	adapter.backoffMin, adapter.backoffMax = 5*time.Millisecond, 20*time.Millisecond
	adapter.deliveryPause = 5 * time.Millisecond

	handler := &recorder{}
	for path, h := range adapter.Routes(handler) {
		mux.Handle(path, h)
	}
	return &stack{fake: fake, adapter: adapter, handler: handler, kojo: kojo, logs: logs}
}

// running is a Run in progress: done is closed when it returns, and err is
// then what it returned.
type running struct {
	done chan struct{}
	err  error
}

// wait returns what Run returned, failing the test when it does not return.
func (r *running) wait(t *testing.T) error {
	t.Helper()
	select {
	case <-r.done:
		return r.err
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
		return nil
	}
}

// run starts the adapter's connection and waits until it is up.
func (s *stack) run(t *testing.T) *running {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := &running{done: make(chan struct{})}
	go func() {
		r.err = s.adapter.Run(ctx, s.handler)
		close(r.done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-r.done:
		case <-time.After(5 * time.Second):
			t.Error("Run did not return after its context ended")
		}
	})
	s.waitLive(t, 1)
	return r
}

// waitLive waits until the fake has n open WebSockets.
func (s *stack) waitLive(t *testing.T, n int) {
	t.Helper()
	require.Eventually(t, func() bool { return s.fake.live() == n }, 5*time.Second, 5*time.Millisecond,
		"the fake server should have %d open WebSocket(s)", n)
}

// waitMessages waits until the handler has n messages and returns them.
func (s *stack) waitMessages(t *testing.T, n int) []chat.Incoming {
	t.Helper()
	require.Eventually(t, func() bool { return len(s.handler.Messages()) >= n }, 5*time.Second, 5*time.Millisecond,
		"the handler should receive %d message(s)", n)
	return s.handler.Messages()
}

// markerText is the text of the message settle sends.
const markerText = "marker"

// settle is for events that must not turn into messages. The adapter drops
// those while it reads them, in order, so once a marker message sent after
// them has arrived they have all been looked at. It returns the messages
// received so far, markers left out.
func (s *stack) settle(t *testing.T) []chat.Incoming {
	t.Helper()
	marker := s.fake.say(bo, chanFactory.ID, "@kojo "+markerText, "")
	var got []chat.Incoming
	require.Eventually(t, func() bool {
		got = s.handler.Messages()
		for _, m := range got {
			if m.MessageID == marker.ID {
				return true
			}
		}
		return false
	}, 5*time.Second, 5*time.Millisecond, "the marker message should arrive")
	var out []chat.Incoming
	for _, m := range got {
		if m.Text != markerText {
			out = append(out, m)
		}
	}
	return out
}

func ctxT(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}
