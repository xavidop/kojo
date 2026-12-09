package app_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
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

// connectUnder stores the org's login of tracker, at a fake authorization
// server on loopback (dev mode), sealed under keys.
func connectUnder(t *testing.T, st store.Store, keys *secrets.Keyring) {
	t.Helper()
	ctx := context.Background()
	fake := mcplogintest.New(t, mcplogintest.Options{})
	srv := config.MCPServer{URL: fake.URL, OAuth: &config.MCPOAuth{}, Tools: []string{"*"}}
	r := mcplogin.New(mcplogin.Deps{Store: st, Keys: keys, PublicURL: "https://kojo.test", Dev: true})
	ana := mcplogin.Person{Subject: "ana", Actor: "ana@acme.test", Label: "ana@acme.test"}
	started, err := r.Begin(ctx, store.ScopeOrg, "tracker", srv, ana)
	require.NoError(t, err)
	cb, err := fake.Approve(ctx, started.AuthorizeURL)
	require.NoError(t, err)
	done := r.Finish(ctx, started.Cookie, cb.Query(), ana, func(scope, server string) (config.MCPServer, bool) {
		return srv, scope == store.ScopeOrg && server == "tracker"
	})
	require.Equal(t, mcplogin.ResultConnected, done.Result)
}

// leads records the leads a store was asked for. With failList, its
// logins of MCP servers cannot be listed.
type leads struct {
	store.Store
	failList bool
	mu       sync.Mutex
	names    []string
}

func (l *leads) ListMCPLogins(ctx context.Context, scope string) ([]store.MCPLogin, error) {
	if l.failList {
		return nil, errors.New("the database is down")
	}
	return l.Store.ListMCPLogins(ctx, scope)
}

func (l *leads) TryLead(ctx context.Context, name string) (func(), bool, error) {
	l.mu.Lock()
	l.names = append(l.names, name)
	l.mu.Unlock()
	return l.Store.TryLead(ctx, name)
}

func (l *leads) asked(name string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, n := range l.names {
		if n == name {
			return true
		}
	}
	return false
}

// serving runs a.Serve, with its log in a buffer and its store asked for
// leads through l, until stop or the end of the test. Serve returns once
// every routine it started has, so after stop the secrets routine is over.
func serving(t *testing.T, a *app.App, l *leads) (log *syncBuffer, stop func()) {
	t.Helper()
	log = &syncBuffer{}
	a.Log = slog.New(slog.NewTextHandler(log, nil))
	a.Store = l
	a.Boot.Server.Listen = freeAddr(t)
	a.Boot.Server.MetricsListen = "off"
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Serve(ctx) }()
	var once sync.Once
	stop = func() {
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

// At start, one kōjō server (the lead "secrets") seals again under the
// current key every login a previous key sealed. Without a key nothing is
// done and no lead is taken; when another server holds the lead, this one
// leaves the logins alone. Nothing of it stops the start.
func TestServeResealsAtStart(t *testing.T) {
	ctx := context.Background()
	a, _, _ := newApp(t)
	connectUnder(t, a.Store, keyring(t, "a"))
	before, err := a.Store.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
	require.NoError(t, err)
	current := keyring(t, "b", "a")
	require.NotEqual(t, current.KeyID(), before.KeyID)

	a.Engine.Logins = mcplogin.New(mcplogin.Deps{Store: a.Store, Keys: current})
	log, _ := serving(t, a, &leads{Store: a.Store})
	require.Eventually(t, func() bool {
		l, err := a.Store.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
		return err == nil && l.KeyID == current.KeyID()
	}, 10*time.Second, 20*time.Millisecond)
	require.Eventually(t, func() bool { return strings.Contains(log.String(), "sealed_again=1") }, 10*time.Second, 20*time.Millisecond)
	require.Eventually(t, func() bool {
		release, ok, err := a.Store.TryLead(ctx, "secrets")
		if ok {
			release()
		}
		return err == nil && ok
	}, 10*time.Second, 20*time.Millisecond, "the lead is let go")
	after, err := a.Store.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
	require.NoError(t, err)
	assert.NotEqual(t, before.Sealed, after.Sealed)
	assert.Equal(t, before.Issuer, after.Issuer)
	assert.Equal(t, before.Status, after.Status)
}

func TestServeResealsOnlyWithAKeyAndTheLead(t *testing.T) {
	ctx := context.Background()

	t.Run("no key", func(t *testing.T) {
		a, _, _ := newApp(t)
		a.Engine.Logins = mcplogin.New(mcplogin.Deps{Store: a.Store})
		l := &leads{Store: a.Store}
		_, stop := serving(t, a, l)
		require.Eventually(t, func() bool { return healthy(a.Boot.Server.Listen) }, 10*time.Second, 20*time.Millisecond)
		stop()
		assert.False(t, l.asked("secrets"))
	})

	t.Run("no resolver", func(t *testing.T) {
		a, _, _ := newApp(t)
		a.Engine.Logins = nil
		l := &leads{Store: a.Store}
		_, stop := serving(t, a, l)
		require.Eventually(t, func() bool { return healthy(a.Boot.Server.Listen) }, 10*time.Second, 20*time.Millisecond)
		stop()
		assert.False(t, l.asked("secrets"))
	})

	t.Run("a database that fails", func(t *testing.T) {
		a, _, _ := newApp(t)
		connectUnder(t, a.Store, keyring(t, "a"))
		l := &leads{Store: a.Store, failList: true}
		a.Engine.Logins = mcplogin.New(mcplogin.Deps{Store: l, Keys: keyring(t, "b", "a")})
		log, stop := serving(t, a, l)
		require.Eventually(t, func() bool { return strings.Contains(log.String(), "sealed_again=0") }, 10*time.Second, 20*time.Millisecond)
		assert.True(t, healthy(a.Boot.Server.Listen), "the server serves")
		stop() // Serve returns no error
		assert.Contains(t, log.String(), "could not be sealed again under the current key")
		assert.NotContains(t, log.String(), "the database is down", "fixed words, not the cause")
	})

	t.Run("another server leads", func(t *testing.T) {
		a, _, _ := newApp(t)
		connectUnder(t, a.Store, keyring(t, "a"))
		before, err := a.Store.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
		require.NoError(t, err)
		release, ok, err := a.Store.TryLead(ctx, "secrets")
		require.NoError(t, err)
		require.True(t, ok)
		defer release()

		a.Engine.Logins = mcplogin.New(mcplogin.Deps{Store: a.Store, Keys: keyring(t, "b", "a")})
		l := &leads{Store: a.Store}
		log, stop := serving(t, a, l)
		require.Eventually(t, func() bool { return healthy(a.Boot.Server.Listen) }, 10*time.Second, 20*time.Millisecond)
		stop()
		assert.True(t, l.asked("secrets"))
		assert.Contains(t, log.String(), "another kōjō server")
		after, err := a.Store.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
		require.NoError(t, err)
		assert.Equal(t, before.KeyID, after.KeyID)
		assert.Equal(t, before.Sealed, after.Sealed)
	})
}
