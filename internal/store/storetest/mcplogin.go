package storetest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/store"
)

// testMCPLoginUpdate: the first update creates the row and hands fn one with
// only its scope and server; what fn leaves is written with the time of the
// write; an error from fn writes nothing, and creates nothing.
func testMCPLoginUpdate(t *testing.T, s store.Store) {
	ctx := context.Background()
	_, err := s.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
	require.ErrorIs(t, err, store.ErrNotFound)

	refused := errors.New("the authorization server did not answer")
	_, err = s.UpdateMCPLogin(ctx, store.ScopeOrg, "tracker", func(l *store.MCPLogin) error {
		l.Status = store.MCPLoginRegistered
		return refused
	})
	require.ErrorIs(t, err, refused)
	_, err = s.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
	require.ErrorIs(t, err, store.ErrNotFound, "an error from fn creates nothing")
	all, err := s.ListMCPLogins(ctx, "")
	require.NoError(t, err)
	assert.Empty(t, all)

	expiry := time.Date(2026, 12, 8, 15, 4, 5, 0, time.UTC)
	connectedAt := expiry.Add(-time.Hour)
	var seen store.MCPLogin
	created, err := s.UpdateMCPLogin(ctx, store.ScopeOrg, "tracker", func(l *store.MCPLogin) error {
		seen = *l
		l.Status = store.MCPLoginConnected
		l.Resource = "https://mcp.tracker.example/mcp"
		l.Issuer = "https://auth.tracker.example"
		l.TokenEndpoint = "https://auth.tracker.example/token"
		l.RevocationEndpoint = "https://auth.tracker.example/revoke"
		l.ClientID = "kojo-client"
		l.Registration = store.MCPRegDynamic
		l.Scopes = []string{"read", "write"}
		l.Expiry = expiry
		l.Refreshable = true
		l.ConnectedBy = "ana@example.com"
		l.ConnectedAt = connectedAt
		l.Account = "kojo-bot"
		l.KeyID = "k1"
		l.PendingKeyID = "k1"
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, store.MCPLogin{Scope: store.ScopeOrg, Server: "tracker"}, seen, "a new row has only its scope and server")
	assert.False(t, created.UpdatedAt.IsZero(), "UpdatedAt is set by the write")

	got, err := s.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
	require.NoError(t, err)
	assert.Equal(t, store.ScopeOrg, got.Scope)
	assert.Equal(t, "tracker", got.Server)
	assert.Equal(t, store.MCPLoginConnected, got.Status)
	assert.Equal(t, "https://mcp.tracker.example/mcp", got.Resource)
	assert.Equal(t, "https://auth.tracker.example", got.Issuer)
	assert.Equal(t, "https://auth.tracker.example/token", got.TokenEndpoint)
	assert.Equal(t, "https://auth.tracker.example/revoke", got.RevocationEndpoint)
	assert.Equal(t, "kojo-client", got.ClientID)
	assert.Equal(t, store.MCPRegDynamic, got.Registration)
	assert.Equal(t, []string{"read", "write"}, got.Scopes)
	assert.True(t, expiry.Equal(got.Expiry), "expiry %s", got.Expiry)
	assert.True(t, got.Refreshable)
	assert.Equal(t, "ana@example.com", got.ConnectedBy)
	assert.True(t, connectedAt.Equal(got.ConnectedAt), "connected at %s", got.ConnectedAt)
	assert.Equal(t, "kojo-bot", got.Account)
	assert.Empty(t, got.LastFailure)
	assert.Equal(t, "k1", got.KeyID)
	assert.Equal(t, "k1", got.PendingKeyID)
	assert.True(t, created.UpdatedAt.Equal(got.UpdatedAt), "the returned row is the one written")

	_, err = s.UpdateMCPLogin(ctx, store.ScopeOrg, "tracker", func(l *store.MCPLogin) error {
		l.Status = store.MCPLoginNeedsLogin
		l.Scopes = nil
		return refused
	})
	require.ErrorIs(t, err, refused)
	unchanged, err := s.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
	require.NoError(t, err)
	assert.Equal(t, store.MCPLoginConnected, unchanged.Status, "an error from fn writes nothing")
	assert.Equal(t, []string{"read", "write"}, unchanged.Scopes)

	time.Sleep(5 * time.Millisecond)
	updated, err := s.UpdateMCPLogin(ctx, store.ScopeOrg, "tracker", func(l *store.MCPLogin) error {
		assert.Equal(t, store.MCPLoginConnected, l.Status, "fn reads what was written")
		l.Status = store.MCPLoginNeedsLogin
		l.LastFailure = "the provider refused the refresh token"
		// fn does not move the row.
		l.Scope, l.Server = store.RepoScope("forgejo/acme/api"), "elsewhere"
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, store.ScopeOrg, updated.Scope)
	assert.Equal(t, "tracker", updated.Server)
	assert.True(t, updated.UpdatedAt.After(created.UpdatedAt), "UpdatedAt moves")
	got, err = s.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
	require.NoError(t, err)
	assert.Equal(t, store.MCPLoginNeedsLogin, got.Status)
	assert.Equal(t, "the provider refused the refresh token", got.LastFailure)
	assert.Equal(t, "kojo-client", got.ClientID, "what fn left alone stays")
	_, err = s.GetMCPLogin(ctx, store.RepoScope("forgejo/acme/api"), "elsewhere")
	require.ErrorIs(t, err, store.ErrNotFound)
}

// testMCPLoginSealed: the sealed parts come back byte for byte, a nil one
// stays nil, and the bytes a caller holds are not the store's.
func testMCPLoginSealed(t *testing.T, s store.Store) {
	ctx := context.Background()
	sealed := []byte{0x00, 0xff, 0x01, 0x80, 'k', 0x00, 0x7f, 0xfe}
	pending := []byte{0xde, 0xad, 0x00, 0xbe, 0xef}

	written, err := s.UpdateMCPLogin(ctx, store.ScopeOrg, "tracker", func(l *store.MCPLogin) error {
		l.Status = store.MCPLoginConnected
		l.Sealed = append([]byte(nil), sealed...)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, sealed, written.Sealed)
	assert.Nil(t, written.Pending)
	got, err := s.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
	require.NoError(t, err)
	assert.Equal(t, sealed, got.Sealed)
	assert.Nil(t, got.Pending, "a nil part stays nil")

	written.Sealed[0] = 0x42
	got.Sealed[1] = 0x42
	again, err := s.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
	require.NoError(t, err)
	assert.Equal(t, sealed, again.Sealed, "changing what the store returned changes nothing stored")

	_, err = s.UpdateMCPLogin(ctx, store.ScopeOrg, "tracker", func(l *store.MCPLogin) error {
		assert.Equal(t, sealed, l.Sealed, "fn gets the sealed part")
		assert.Nil(t, l.Pending)
		l.Sealed = nil
		l.Pending = append([]byte(nil), pending...)
		return nil
	})
	require.NoError(t, err)
	got, err = s.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
	require.NoError(t, err)
	assert.Nil(t, got.Sealed, "a part set to nil is nil")
	assert.Equal(t, pending, got.Pending)

	list, err := s.ListMCPLogins(ctx, store.ScopeOrg)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Nil(t, list[0].Sealed)
	assert.Equal(t, pending, list[0].Pending, "a listing carries the sealed parts")
}

// testMCPLoginList: a scope lists its own logins, "" lists every scope,
// ordered by scope and then server, byte by byte.
func testMCPLoginList(t *testing.T, s store.Store) {
	ctx := context.Background()
	api, web := store.RepoScope("forgejo/acme/api"), store.RepoScope("forgejo/acme/web")
	for _, k := range []struct{ scope, server string }{
		{web, "search"},
		{store.ScopeOrg, "docsearch"},
		{api, "tracker"},
		{store.ScopeOrg, "docs-v2"},
		{store.ScopeOrg, "tracker"},
	} {
		_, err := s.UpdateMCPLogin(ctx, k.scope, k.server, func(l *store.MCPLogin) error {
			l.Status = store.MCPLoginRegistered
			l.ClientID = k.scope + "/" + k.server
			return nil
		})
		require.NoError(t, err)
	}

	org, err := s.ListMCPLogins(ctx, store.ScopeOrg)
	require.NoError(t, err)
	assert.Equal(t, []string{"org/docs-v2", "org/docsearch", "org/tracker"}, loginKeys(org))
	for _, l := range org {
		assert.Equal(t, l.Scope+"/"+l.Server, l.ClientID)
		assert.Equal(t, store.MCPLoginRegistered, l.Status)
	}
	repo, err := s.ListMCPLogins(ctx, api)
	require.NoError(t, err)
	assert.Equal(t, []string{api + "/tracker"}, loginKeys(repo))
	none, err := s.ListMCPLogins(ctx, store.RepoScope("forgejo/acme/docs"))
	require.NoError(t, err)
	assert.Empty(t, none)

	all, err := s.ListMCPLogins(ctx, "")
	require.NoError(t, err)
	assert.Equal(t, []string{"org/docs-v2", "org/docsearch", "org/tracker", api + "/tracker", web + "/search"}, loginKeys(all))
}

func loginKeys(list []store.MCPLogin) []string {
	out := make([]string, 0, len(list))
	for _, l := range list {
		out = append(out, l.Scope+"/"+l.Server)
	}
	return out
}

// testMCPLoginDelete: delete returns the row as it was, and a second delete
// finds nothing.
func testMCPLoginDelete(t *testing.T, s store.Store) {
	ctx := context.Background()
	_, err := s.DeleteMCPLogin(ctx, store.ScopeOrg, "tracker")
	require.ErrorIs(t, err, store.ErrNotFound)

	_, err = s.UpdateMCPLogin(ctx, store.ScopeOrg, "tracker", func(l *store.MCPLogin) error {
		l.Status = store.MCPLoginConnected
		l.Issuer = "https://auth.tracker.example"
		l.RevocationEndpoint = "https://auth.tracker.example/revoke"
		l.Scopes = []string{"read"}
		l.KeyID = "k1"
		l.Sealed = []byte{0x01, 0x00, 0x02}
		return nil
	})
	require.NoError(t, err)
	_, err = s.UpdateMCPLogin(ctx, store.ScopeOrg, "docs", func(l *store.MCPLogin) error {
		l.Status = store.MCPLoginRegistered
		return nil
	})
	require.NoError(t, err)
	before, err := s.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
	require.NoError(t, err)

	gone, err := s.DeleteMCPLogin(ctx, store.ScopeOrg, "tracker")
	require.NoError(t, err)
	assert.Equal(t, before.Status, gone.Status)
	assert.Equal(t, before.Issuer, gone.Issuer)
	assert.Equal(t, before.RevocationEndpoint, gone.RevocationEndpoint, "what revoking the tokens needs")
	assert.Equal(t, before.Scopes, gone.Scopes)
	assert.Equal(t, before.KeyID, gone.KeyID)
	assert.Equal(t, []byte{0x01, 0x00, 0x02}, gone.Sealed, "the row as it was, sealed part included")
	assert.True(t, before.UpdatedAt.Equal(gone.UpdatedAt))

	_, err = s.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
	require.ErrorIs(t, err, store.ErrNotFound)
	_, err = s.DeleteMCPLogin(ctx, store.ScopeOrg, "tracker")
	require.ErrorIs(t, err, store.ErrNotFound, "a second delete finds nothing")
	left, err := s.ListMCPLogins(ctx, "")
	require.NoError(t, err)
	assert.Equal(t, []string{"org/docs"}, loginKeys(left), "another login stays")
}

// testMCPLoginUpdateSerializes: updates of one login run one at a time, each
// holding the row for the whole of fn, so none is lost; an update of another
// login does not wait for them.
func testMCPLoginUpdateSerializes(t *testing.T, s store.Store) {
	ctx := context.Background()
	const n = 20
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.UpdateMCPLogin(ctx, store.ScopeOrg, "tracker", func(l *store.MCPLogin) error {
				scopes := append([]string(nil), l.Scopes...)
				// fn may make HTTP requests: it takes its time.
				time.Sleep(time.Millisecond)
				l.Scopes = append(scopes, fmt.Sprintf("scope-%d", i))
				return nil
			})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	got, err := s.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
	require.NoError(t, err)
	require.Len(t, got.Scopes, n, "every update is kept")
	seen := map[string]bool{}
	for _, sc := range got.Scopes {
		seen[sc] = true
	}
	assert.Len(t, seen, n)

	inside, gate := make(chan struct{}), make(chan struct{})
	release := releaseOnce(t, gate)
	held := make(chan error, 1)
	go func() {
		_, err := s.UpdateMCPLogin(ctx, store.ScopeOrg, "tracker", func(l *store.MCPLogin) error {
			close(inside)
			<-gate
			l.Account = "held"
			return nil
		})
		held <- err
	}()
	<-inside
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err = s.UpdateMCPLogin(cctx, store.ScopeOrg, "docs", func(l *store.MCPLogin) error {
		l.Status = store.MCPLoginRegistered
		return nil
	})
	require.NoError(t, err, "another login is not held")
	_, err = s.UpdateMCPLogin(cctx, store.RepoScope("forgejo/acme/api"), "tracker", func(l *store.MCPLogin) error {
		l.Status = store.MCPLoginRegistered
		return nil
	})
	require.NoError(t, err, "the same server in another scope is not held")
	release()
	require.NoError(t, <-held)
	got, err = s.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
	require.NoError(t, err)
	assert.Equal(t, "held", got.Account)
}

// testMCPLoginDeleteWaits: a delete waits for an update that holds the row,
// and removes what that update wrote; the update does not bring the row back.
func testMCPLoginDeleteWaits(t *testing.T, s store.Store) {
	ctx := context.Background()
	_, err := s.UpdateMCPLogin(ctx, store.ScopeOrg, "tracker", func(l *store.MCPLogin) error {
		l.Status = store.MCPLoginConnected
		return nil
	})
	require.NoError(t, err)

	inside, gate := make(chan struct{}), make(chan struct{})
	release := releaseOnce(t, gate)
	held := make(chan error, 1)
	go func() {
		_, err := s.UpdateMCPLogin(ctx, store.ScopeOrg, "tracker", func(l *store.MCPLogin) error {
			close(inside)
			<-gate
			l.Account = "written while held"
			return nil
		})
		held <- err
	}()
	<-inside
	type result struct {
		login *store.MCPLogin
		err   error
	}
	deleted := make(chan result, 1)
	go func() {
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		l, err := s.DeleteMCPLogin(cctx, store.ScopeOrg, "tracker")
		deleted <- result{l, err}
	}()
	// The delete waits for the row while the update holds it: one that
	// went past it would be back before the update lets go.
	select {
	case r := <-deleted:
		t.Fatalf("the delete did not wait for the row the update holds (err %v)", r.err)
	case <-time.After(100 * time.Millisecond):
	}
	release()
	require.NoError(t, <-held)
	r := <-deleted
	require.NoError(t, r.err)
	assert.Equal(t, "written while held", r.login.Account, "the delete removes what the update wrote")
	_, err = s.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
	require.ErrorIs(t, err, store.ErrNotFound, "the update does not bring the row back")
}

// releaseOnce returns a function that opens gate, which a function holding a
// row waits on inside its update. It runs at most once, and again as a
// cleanup of the test: a failed assertion before the test's own release
// would otherwise leave the holder parked on a connection, and the store's
// close (a cleanup registered earlier, so one that runs later) would wait
// for that connection for ever.
func releaseOnce(t *testing.T, gate chan struct{}) func() {
	t.Helper()
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release)
	return release
}
