package discord

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/chat"
	"github.com/xavidop/kojo/test/discordmock"
)

const (
	testToken = "test-bot-token"

	roleOps   = "300000000000000001" // mapped to operator
	roleDocs  = "300000000000000002" // mapped to skill:edit
	roleOther = "300000000000000003" // not mapped

	channel = "500000000000000001"

	// wait bounds how long a test waits for something asynchronous.
	wait = 10 * time.Second
)

// The people of the test server.
var (
	// ana holds the operator role, and kojo.yaml maps her to an email.
	ana = discordmock.User{ID: "400000000000000001", Username: "ana", GlobalName: "Ana Ruiz", Roles: []string{roleOps}}
	// bo holds a mapped and an unmapped role and has a nickname.
	bo = discordmock.User{ID: "400000000000000002", Username: "bo", Nick: "Bo (docs)", Roles: []string{roleOther, roleDocs}}
	// cy is a member without roles.
	cy = discordmock.User{ID: "400000000000000003", Username: "cy"}
	// eve is not a member of the server.
	eve = discordmock.User{ID: "400000000000000004", Username: "eve", Outside: true}
)

// recorder is a chat.Handler that keeps what it receives.
type recorder struct {
	mu       sync.Mutex
	messages []chat.Incoming
	actions  []chat.Action
	err      error // returned by both methods when set
	changed  chan struct{}
}

func newRecorder() *recorder { return &recorder{changed: make(chan struct{})} }

func (r *recorder) OnMessage(_ context.Context, m chat.Incoming) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return r.err
	}
	r.messages = append(r.messages, m)
	r.wake()
	return nil
}

func (r *recorder) OnAction(_ context.Context, a chat.Action) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return r.err
	}
	r.actions = append(r.actions, a)
	r.wake()
	return nil
}

func (r *recorder) wake() {
	close(r.changed)
	r.changed = make(chan struct{})
}

func (r *recorder) fail(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.err = err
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

// waitMessages blocks until the handler has received n messages.
func (r *recorder) waitMessages(t *testing.T, n int) []chat.Incoming {
	t.Helper()
	deadline := time.After(wait)
	for {
		r.mu.Lock()
		got, changed := append([]chat.Incoming(nil), r.messages...), r.changed
		r.mu.Unlock()
		if len(got) >= n {
			return got
		}
		select {
		case <-changed:
		case <-deadline:
			t.Fatalf("the handler got %d messages, want %d", len(got), n)
		}
	}
}

// stack is an adapter connected to a Discord mock.
type stack struct {
	mock    *discordmock.Mock
	adapter *Adapter
	handler *recorder
	stop    context.CancelFunc
	done    chan error // what Run returned
}

func newMock(t *testing.T, mutate ...func(*discordmock.Options)) *discordmock.Mock {
	t.Helper()
	opts := discordmock.Options{
		BotToken: testToken,
		Guild: discordmock.Guild{Name: "Acme", Roles: []discordmock.Role{
			{ID: roleOps, Name: "ops"}, {ID: roleDocs, Name: "docs"}, {ID: roleOther, Name: "other"},
		}},
		Users: []discordmock.User{ana, bo, cy, eve},
		// Long enough that a loaded machine does not miss an
		// acknowledgement, which the adapter would take for a dead
		// connection.
		HeartbeatInterval:   400 * time.Millisecond,
		InteractionDeadline: 3 * time.Second, // Discord's
	}
	for _, f := range mutate {
		f(&opts)
	}
	mock := discordmock.New(opts)
	mock.Start()
	t.Cleanup(mock.Close)
	return mock
}

func testConfig(mock *discordmock.Mock) config.Discord {
	return config.Discord{
		BotToken:      testToken,
		ApplicationID: discordmock.ApplicationID,
		GuildID:       discordmock.GuildID,
		Roles:         map[string]string{roleOps: config.RoleOperator, roleDocs: config.RoleSkillEdit},
		Users:         map[string]string{ana.ID: "ana@example.com"},
		APIURL:        mock.APIURL(),
	}
}

// newAdapter builds an adapter against the mock, with the gateway timings
// shortened so that reconnects take milliseconds.
func newAdapter(t *testing.T, mock *discordmock.Mock, mutate ...func(*config.Discord)) *Adapter {
	t.Helper()
	cfg := testConfig(mock)
	for _, f := range mutate {
		f(&cfg)
	}
	a, err := New(cfg, WithLogger(slog.New(slog.DiscardHandler)))
	require.NoError(t, err)
	a.gw.backoffMin = 5 * time.Millisecond
	a.gw.backoffMax = 40 * time.Millisecond
	a.gw.invalidWait = func() time.Duration { return 5 * time.Millisecond }
	a.gw.jitter = func() float64 { return 0 }
	return a
}

// run starts the adapter's gateway connection and waits until the bot has
// identified. The connection is stopped when the test ends.
func run(t *testing.T, mock *discordmock.Mock, a *Adapter) *stack {
	t.Helper()
	s := &stack{mock: mock, adapter: a, handler: newRecorder(), done: make(chan error, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	s.stop = cancel
	go func() { s.done <- a.Run(ctx, s.handler) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-s.done:
			assert.NoError(t, err)
		case <-time.After(wait):
			t.Error("Run did not return after its context ended")
		}
	})
	waitFor(t, mock, "the bot to identify", func(st discordmock.Stats) bool { return st.Connected })
	return s
}

func newStack(t *testing.T) *stack {
	t.Helper()
	mock := newMock(t)
	return run(t, mock, newAdapter(t, mock))
}

// waitFor blocks until cond holds for the mock's gateway counters.
func waitFor(t *testing.T, mock *discordmock.Mock, what string, cond func(discordmock.Stats) bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	if err := mock.WaitFor(ctx, cond); err != nil {
		t.Fatalf("waiting for %s: %v (gateway: %+v)", what, err, mock.Stats())
	}
}

// settle gives events that should be ignored the time to be handled, by
// sending a mention after them and waiting for it: events are handled
// concurrently, so the adapter is also given a moment afterwards.
func (s *stack) settle(t *testing.T) {
	t.Helper()
	before := len(s.handler.Messages())
	_, err := s.mock.SendMention(channel, ana.ID, "marker")
	require.NoError(t, err)
	s.handler.waitMessages(t, before+1)
	time.Sleep(30 * time.Millisecond)
}
