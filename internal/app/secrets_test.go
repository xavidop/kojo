package app_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/app"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcplogin"
	"github.com/xavidop/kojo/internal/mcplogin/mcplogintest"
	"github.com/xavidop/kojo/internal/secrets"
	"github.com/xavidop/kojo/internal/store"
)

// keyring is a secrets.key of 32 times current, with the previous keys
// made the same way.
func keyring(t *testing.T, current string, previous ...string) *secrets.Keyring {
	t.Helper()
	var prev []string
	for _, p := range previous {
		prev = append(prev, strings.Repeat(p, 32))
	}
	k, err := secrets.New(strings.Repeat(current, 32), prev)
	require.NoError(t, err)
	return k
}

// devEntry is a url server at the fake that signs in with OAuth.
func devEntry(fake *mcplogintest.Server) config.MCPServer {
	return config.MCPServer{URL: fake.URL, OAuth: &config.MCPOAuth{}, Tools: []string{"*"}}
}

// connectUnder stores the org's login of server, at a fake authorization
// server on loopback (dev mode), sealed under keys, and returns the fake.
func connectUnder(t *testing.T, st store.Store, keys *secrets.Keyring, server string) *mcplogintest.Server {
	t.Helper()
	ctx := context.Background()
	fake := mcplogintest.New(t, mcplogintest.Options{})
	srv := devEntry(fake)
	r := mcplogin.New(mcplogin.Deps{Store: st, Keys: keys, PublicURL: "https://kojo.test", Dev: true})
	ana := mcplogin.Person{Subject: "ana", Actor: "ana@acme.test", Label: "ana@acme.test"}
	started, err := r.Begin(ctx, store.ScopeOrg, server, srv, ana)
	require.NoError(t, err)
	cb, err := fake.Approve(ctx, started.AuthorizeURL)
	require.NoError(t, err)
	done := r.Finish(ctx, started.Cookie, cb.Query(), ana, func(scope, name string) (config.MCPServer, bool) {
		return srv, scope == store.ScopeOrg && name == server
	})
	require.Equal(t, mcplogin.ResultConnected, done.Result)
	return fake
}

// watched is a store that fails the test when it is asked for the lead
// "secrets" (the secrets routine takes none; the scheduler's and other
// routines' leads go to the store), and that can fail its listing of
// logins, hold every caller of ListMCPLogins until both of two have
// listed, count the writes of UpdateMCPLogin per row, and hold the nth
// UpdateMCPLogin until its context ends. watching puts it in every place
// the app holds the store.
type watched struct {
	store.Store
	t        *testing.T
	failList bool
	// pair makes the first two listings wait for each other.
	pair bool
	// holdFrom, when above 0, is the call of UpdateMCPLogin (from 1) that
	// waits for its context to end; held is closed when it starts.
	holdFrom int
	held     chan struct{}

	mu     sync.Mutex
	listed int
	both   chan struct{}
	calls  int
	writes map[string]int
}

func newWatched(t *testing.T, st store.Store) *watched {
	return &watched{Store: st, t: t, both: make(chan struct{}), held: make(chan struct{}), writes: map[string]int{}}
}

func (w *watched) TryLead(ctx context.Context, name string) (func(), bool, error) {
	if name == "secrets" {
		w.t.Errorf("the store was asked for the lead %q", name)
	}
	return w.Store.TryLead(ctx, name)
}

// watching wraps a's store in a watched one and puts that in every place
// the app holds the store and the secrets routine can reach: the app's,
// the engine's, the eval runner's when there is one, and a resolver of
// logins with keys (none when keys is nil). The config manager keeps the
// store it was built with: its store is unexported, the routine reaches it
// only through the manager's methods, and none of them takes a lead.
func watching(t *testing.T, a *app.App, keys *secrets.Keyring) *watched {
	t.Helper()
	w := newWatched(t, a.Store)
	a.Store, a.Engine.Store = w, w
	if a.Eval != nil {
		a.Eval.Store = w
	}
	if keys != nil {
		a.Engine.Logins = mcplogin.New(mcplogin.Deps{Store: w, Keys: keys, Log: a.Log})
	}
	return w
}

func (w *watched) ListMCPLogins(ctx context.Context, scope string) ([]store.MCPLogin, error) {
	if w.failList {
		return nil, errors.New("the database is down")
	}
	rows, err := w.Store.ListMCPLogins(ctx, scope)
	if w.pair {
		w.mu.Lock()
		w.listed++
		if w.listed == 2 {
			close(w.both)
		}
		w.mu.Unlock()
		select {
		case <-w.both:
		case <-time.After(10 * time.Second):
			w.t.Error("the second pass did not list the logins")
		}
	}
	return rows, err
}

func (w *watched) UpdateMCPLogin(ctx context.Context, scope, server string, fn func(*store.MCPLogin) error) (*store.MCPLogin, error) {
	w.mu.Lock()
	w.calls++
	hold := w.holdFrom > 0 && w.calls == w.holdFrom
	w.mu.Unlock()
	if hold {
		close(w.held)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return w.Store.UpdateMCPLogin(ctx, scope, server, func(l *store.MCPLogin) error {
		if err := fn(l); err != nil {
			return err
		}
		w.mu.Lock()
		w.writes[scope+"/"+server]++
		w.mu.Unlock()
		return nil
	})
}

func (w *watched) written() map[string]int {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := map[string]int{}
	for k, v := range w.writes {
		out[k] = v
	}
	return out
}

// logTo sends a's log, and the resolver's, to a buffer.
func logTo(a *app.App) *syncBuffer {
	log := &syncBuffer{}
	a.Log = slog.New(slog.NewTextHandler(log, nil))
	return log
}

// serving runs a.Serve, with its log in log (a new buffer when nil), until
// stop or the end of the test. Serve returns once every routine it started
// has, so after stop the secrets routine is over.
func serving(t *testing.T, a *app.App, log *syncBuffer) (*syncBuffer, func()) {
	t.Helper()
	if log == nil {
		log = logTo(a)
	}
	a.Boot.Server.Listen = freeAddr(t)
	a.Boot.Server.MetricsListen = "off"
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Serve(ctx) }()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				assert.NoError(t, err)
			case <-time.After(30 * time.Second):
				t.Error("Serve did not return after its context ended")
			}
		})
	}
	t.Cleanup(stop)
	return log, stop
}

// healthy reports whether the server at addr answers /healthz.
func healthy(addr string) bool {
	resp, err := http.Get("http://" + addr + "/healthz") //nolint:gosec,noctx // a test server on loopback
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// routineLines are the secrets routine's own lines of log: those whose
// message begins "mcp logins:".
func routineLines(log string) []string {
	var out []string
	for l := range strings.SplitSeq(log, "\n") {
		if strings.Contains(l, `msg="mcp logins:`) {
			out = append(out, l)
		}
	}
	return out
}

var sealedAgain = regexp.MustCompile(`sealed_again=(\d+)`)

// sealedCounts are the counts a log says were sealed again.
func sealedCounts(log string) []int {
	var out []int
	for _, m := range sealedAgain.FindAllStringSubmatch(log, -1) {
		n, _ := strconv.Atoi(m[1])
		out = append(out, n)
	}
	return out
}

// At start, every kōjō server seals again under the current key every
// login a previous key sealed, beside the rest of the start and without a
// lead, which would hold a pool connection for the whole pass.
func TestServeResealsAtStart(t *testing.T) {
	ctx := context.Background()
	a, _, _ := newApp(t)
	connectUnder(t, a.Store, keyring(t, "a"), "tracker")
	before, err := a.Store.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
	require.NoError(t, err)
	current := keyring(t, "b", "a")
	require.NotEqual(t, current.KeyID(), before.KeyID)

	log := logTo(a)
	w := watching(t, a, current)
	_, stop := serving(t, a, log)
	require.Eventually(t, func() bool {
		l, err := w.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
		return err == nil && l.KeyID == current.KeyID()
	}, 10*time.Second, 20*time.Millisecond)
	require.Eventually(t, func() bool { return len(routineLines(log.String())) > 0 }, 10*time.Second, 20*time.Millisecond)
	stop() // the routine is over: its lines are all there
	after, err := w.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
	require.NoError(t, err)
	assert.NotEqual(t, before.Sealed, after.Sealed)
	assert.Equal(t, before.Issuer, after.Issuer)
	assert.Equal(t, before.Status, after.Status)
	lines := routineLines(log.String())
	require.Len(t, lines, 1, "one line for the pass")
	assert.Contains(t, lines[0], "level=INFO")
	assert.Contains(t, lines[0], "sealed_again=1")
	assert.NotContains(t, lines[0], "lead")
}

// Without a key, or without a resolver, nothing is sealed or logged.
func TestServeResealsOnlyWithAKey(t *testing.T) {
	for name, logins := range map[string]func(st store.Store) *mcplogin.Resolver{
		"no key":      func(st store.Store) *mcplogin.Resolver { return mcplogin.New(mcplogin.Deps{Store: st}) },
		"no resolver": func(store.Store) *mcplogin.Resolver { return nil },
	} {
		t.Run(name, func(t *testing.T) {
			a, _, _ := newApp(t)
			w := watching(t, a, nil)
			a.Engine.Logins = logins(w)
			log, stop := serving(t, a, nil)
			require.Eventually(t, func() bool { return healthy(a.Boot.Server.Listen) }, 10*time.Second, 20*time.Millisecond)
			stop()
			assert.Empty(t, routineLines(log.String()))
			assert.NotContains(t, log.String(), "sealed again")
		})
	}
}

// A pass that fails is logged at Error with fixed words and the count, and
// the server serves all the same.
func TestServeResealsWhenTheDatabaseFails(t *testing.T) {
	a, _, _ := newApp(t)
	connectUnder(t, a.Store, keyring(t, "a"), "tracker")
	w := watching(t, a, keyring(t, "b", "a"))
	w.failList = true
	log, stop := serving(t, a, nil)
	require.Eventually(t, func() bool { return strings.Contains(log.String(), "sealed_again=0") }, 10*time.Second, 20*time.Millisecond)
	assert.True(t, healthy(a.Boot.Server.Listen), "the server serves")
	stop() // Serve returns no error
	assert.Contains(t, log.String(), "level=ERROR")
	assert.Contains(t, log.String(), "could not be sealed again under the current key")
	assert.NotContains(t, log.String(), "the database is down", "fixed words, not the cause")
}

// Two servers that start at once both run the pass, both list the logins
// before either writes, and each row is still sealed once, under the
// current key, where a resolver with that key alone opens it.
func TestResealLoginsTwoAtOnce(t *testing.T) {
	ctx := context.Background()
	a, _, _ := newApp(t)
	fakes := map[string]*mcplogintest.Server{}
	for _, server := range []string{"tracker", "wiki"} {
		fakes[server] = connectUnder(t, a.Store, keyring(t, "a"), server)
	}
	current := keyring(t, "b", "a")
	b, _, _ := newApp(t)
	logs := []*syncBuffer{logTo(a), logTo(b)}
	w := watching(t, a, current)
	w.pair = true
	// b holds a's store, through the same watched one, wherever it holds
	// one, as a second server on the same database does.
	b.Store, b.Engine.Store = w, w
	b.Engine.Logins = mcplogin.New(mcplogin.Deps{Store: w, Keys: current, Log: b.Log})

	var wg sync.WaitGroup
	for _, x := range []*app.App{a, b} {
		wg.Go(func() { assert.NoError(t, x.ResealLogins(ctx)) })
	}
	wg.Wait()

	assert.Equal(t, map[string]int{"org/tracker": 1, "org/wiki": 1}, w.written(), "each row is written once")
	total := 0
	for _, log := range logs {
		counts := sealedCounts(log.String())
		require.Len(t, counts, 1, log.String())
		total += counts[0]
		assert.NotContains(t, log.String(), "level=ERROR")
	}
	assert.Equal(t, 2, total)

	only := mcplogin.New(mcplogin.Deps{Store: w, Keys: keyring(t, "b"), PublicURL: "https://kojo.test", Dev: true})
	for server, fake := range fakes {
		l, err := w.GetMCPLogin(ctx, store.ScopeOrg, server)
		require.NoError(t, err)
		assert.Equal(t, current.KeyID(), l.KeyID, server)
		revoked, err := only.Disconnect(ctx, store.ScopeOrg, server, "test")
		require.NoError(t, err)
		assert.True(t, revoked, "%s opens under the current key alone", server)
		assert.Equal(t, 2, fake.Requests().Revocation, server)
	}
}

// A pass that the server's shutdown cuts is no failure: it says at Info how
// many rows it sealed and that it stopped with the server.
func TestResealLoginsStopsWithTheServer(t *testing.T) {
	a, _, _ := newApp(t)
	for _, server := range []string{"tracker", "wiki"} {
		connectUnder(t, a.Store, keyring(t, "a"), server)
	}
	log := logTo(a)
	w := watching(t, a, keyring(t, "b", "a"))
	w.holdFrom = 2

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.ResealLogins(ctx) }()
	select {
	case <-w.held:
	case <-time.After(10 * time.Second):
		t.Fatal("the pass did not reach its second row")
	}
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the pass did not stop with its context")
	}
	assert.NotContains(t, log.String(), "level=ERROR")
	assert.NotContains(t, log.String(), "level=WARN")
	assert.Contains(t, log.String(), "level=INFO")
	assert.Contains(t, log.String(), "stopped with the server")
	assert.Equal(t, []int{1}, sealedCounts(log.String()))
}

// A pass has a bound of its own: one that a stalled database holds past it
// gives way, says how many rows it sealed, and that the next start goes on.
// The first write is held, so the pass seals nothing whether the bound
// ends it there or, on a slow machine, while it lists the logins: the
// result does not depend on how fast the machine is.
func TestResealLoginsHasABound(t *testing.T) {
	app.SetResealTimeout(t, 100*time.Millisecond)
	a, _, _ := newApp(t)
	for _, server := range []string{"tracker", "wiki"} {
		connectUnder(t, a.Store, keyring(t, "a"), server)
	}
	log := logTo(a)
	w := watching(t, a, keyring(t, "b", "a"))
	w.holdFrom = 1

	done := make(chan error, 1)
	go func() { done <- a.ResealLogins(context.Background()) }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the pass did not give way at its bound")
	}
	assert.NotContains(t, log.String(), "level=ERROR")
	assert.Contains(t, log.String(), "level=WARN")
	assert.Contains(t, log.String(), "the next start goes on")
	assert.Equal(t, []int{0}, sealedCounts(log.String()))
	assert.Empty(t, w.written(), "no row was written")
}
