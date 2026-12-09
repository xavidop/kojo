package mcplogin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcplogin/mcplogintest"
	"github.com/xavidop/kojo/internal/secrets"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
)

// repoScope is a repository's scope in these tests.
const repoScope = "repo:forgejo/acme/api"

// revocations are the revocation requests from the nth request on.
func (e *connectEnv) revocations(from int) []mcplogintest.Request {
	var out []mcplogintest.Request
	for _, r := range e.fake.Seen()[from:] {
		if r.Endpoint == "revocation" {
			out = append(out, r)
		}
	}
	return out
}

// logouts are the audit log's mcp.logout entries.
func (e *connectEnv) logouts(t *testing.T) []store.AuditEntry {
	t.Helper()
	entries, err := e.st.ListAudit(context.Background(), store.AuditFilter{Action: "mcp.logout"})
	require.NoError(t, err)
	return entries
}

// gone checks that the org's tracker has no row.
func (e *connectEnv) gone(t *testing.T, what string) {
	t.Helper()
	_, err := e.st.GetMCPLogin(context.Background(), store.ScopeOrg, "tracker")
	assert.ErrorIs(t, err, store.ErrNotFound, what)
}

// own gives the servers of a scope's own settings/mcp as the entries of e
// hold them: the org always has an object, a repository only when an entry
// is in it.
func (e *connectEnv) own(scope string) (map[string]config.MCPServer, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := map[string]config.MCPServer{}
	for k, v := range e.entries {
		i := strings.LastIndex(k, "/")
		if k[:i] == scope {
			out[k[i+1:]] = v
		}
	}
	return out, scope == store.ScopeOrg || len(out) > 0
}

// afterDelete runs then after each DeleteMCPLogin.
type afterDelete struct {
	store.Store
	then func()
}

func (a afterDelete) DeleteMCPLogin(ctx context.Context, scope, server string) (*store.MCPLogin, error) {
	l, err := a.Store.DeleteMCPLogin(ctx, scope, server)
	a.then()
	return l, err
}

// keysOf is a keyring whose current key is current and that reads under
// previous too.
func keysOf(t *testing.T, current string, previous ...string) *secrets.Keyring {
	t.Helper()
	var prev []string
	for _, p := range previous {
		prev = append(prev, strings.Repeat(p, 32))
	}
	k, err := secrets.New(strings.Repeat(current, 32), prev)
	require.NoError(t, err)
	return k
}

// Disconnect deletes the row first, then revokes at the stored revocation
// endpoint the refresh token and then the access token, and audits
// mcp.logout by the actor with no token in it.
func TestDisconnect(t *testing.T) {
	ctx := context.Background()
	e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	e.connect(t)
	row := e.row(t)
	s := e.sealed(t, row)
	require.NotEmpty(t, s.RefreshToken)
	require.NotEmpty(t, row.RevocationEndpoint)
	from := len(e.fake.Seen())

	revoked, err := e.r.Disconnect(ctx, store.ScopeOrg, "tracker", "ana@acme.test")
	require.NoError(t, err)
	assert.True(t, revoked)

	got := e.revocations(from)
	require.Len(t, got, 2)
	assert.Equal(t, s.RefreshToken, got[0].Form.Get("token"))
	assert.Equal(t, "refresh_token", got[0].Form.Get("token_type_hint"))
	assert.Equal(t, s.AccessToken, got[1].Form.Get("token"))
	assert.Equal(t, "access_token", got[1].Form.Get("token_type_hint"))
	for _, r := range got {
		assert.Equal(t, row.ClientID, r.Form.Get("client_id"), "a public client names itself")
		assert.Equal(t, http.MethodPost, r.Method)
	}
	e.gone(t, "the row is deleted")

	audit := e.logouts(t)
	require.Len(t, audit, 1)
	assert.Equal(t, "ana@acme.test", audit[0].Actor)
	assert.Equal(t, "org/tracker", audit[0].Target)
	var detail map[string]any
	require.NoError(t, json.Unmarshal(audit[0].Detail, &detail))
	assert.Equal(t, map[string]any{"scope": "org", "server": "tracker", "issuer": e.fake.Issuer, "revoked": true}, detail)
	e.noSecretIn(t, "the audit entry", audit[0].Detail)
	e.noSecretIn(t, "the log", e.log.Bytes())

	_, err = e.r.Server(ctx, store.ScopeOrg, "tracker", e.srv())
	assert.Equal(t, NotConnected, KindOf(err), "the server is not connected any more")

	_, err = e.r.Disconnect(ctx, store.ScopeOrg, "tracker", "ana@acme.test")
	require.Error(t, err)
	assert.Equal(t, NotFound, KindOf(err))
	assert.ErrorIs(t, err, store.ErrNotFound)
	assert.Equal(t, "no login of tracker in org", err.Error())
	assert.Len(t, e.logouts(t), 1, "nothing removed, nothing audited")
	assert.Len(t, e.revocations(from), 2, "nothing more is sent")
}

// A client credentials server keeps no row: there is nothing to
// disconnect.
func TestDisconnectAClientCredentialsServer(t *testing.T) {
	e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	_, err := e.r.Disconnect(context.Background(), store.ScopeOrg, "billing", "ana@acme.test")
	assert.Equal(t, NotFound, KindOf(err))
	assert.ErrorIs(t, err, store.ErrNotFound)
	assert.Equal(t, "no login of billing in org", err.Error())
	assert.Equal(t, mcplogintest.Counts{}, e.fake.Requests())
}

// Revoking is best effort: with no revocation endpoint, an endpoint that
// fails, no secrets key, a key kojo.yaml no longer lists, or a row whose
// clear columns were edited, the row is deleted all the same, revoked is
// false, and from a row that does not open nothing is sent.
func TestDisconnectIsBestEffort(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		o       mcplogintest.Options
		oauth   config.MCPOAuth
		before  func(e *connectEnv)
		attempt bool
	}{
		{name: "no revocation endpoint", o: mcplogintest.Options{NoRevocation: true}},
		{name: "the endpoint answers 500", attempt: true, before: func(e *connectEnv) {
			e.fake.Fail("revocation", http.StatusInternalServerError, nil, `{"error":"server_error","error_description":"MARKER-revoke"}`, 10)
		}},
		{name: "no secrets key", before: func(e *connectEnv) { e.r.d.Keys = nil }},
		{name: "a key kojo.yaml no longer lists", before: func(e *connectEnv) { e.r.d.Keys = keysOf(t, "b") }},
		{name: "a key kojo.yaml no longer lists, for a public client", o: mcplogintest.Options{PublicClients: []string{"kojo-public"}},
			oauth: config.MCPOAuth{ClientID: "kojo-public"}, before: func(e *connectEnv) { e.r.d.Keys = keysOf(t, "b") }},
		{name: "a revocation endpoint edited outside kōjō", before: func(e *connectEnv) {
			e.setRow(t, func(l *store.MCPLogin) { l.RevocationEndpoint += "?edited=1" })
		}},
		{name: "an issuer edited outside kōjō", before: func(e *connectEnv) {
			e.setRow(t, func(l *store.MCPLogin) { l.Issuer += "/other" })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newConnect(t, tc.o, tc.oauth, Deps{})
			e.connect(t)
			if tc.before != nil {
				tc.before(e)
			}
			was := e.row(t)
			from := len(e.fake.Seen())
			revoked, err := e.r.Disconnect(ctx, store.ScopeOrg, "tracker", "ana@acme.test")
			require.NoError(t, err)
			assert.False(t, revoked)
			e.gone(t, "the row is deleted")
			if tc.attempt {
				assert.NotEmpty(t, e.revocations(from))
			} else {
				assert.Empty(t, e.revocations(from), "nothing is sent")
			}
			audit := e.logouts(t)
			require.Len(t, audit, 1)
			want, err := json.Marshal(map[string]any{"scope": "org", "server": "tracker", "issuer": was.Issuer, "revoked": false})
			require.NoError(t, err)
			assert.JSONEq(t, string(want), string(audit[0].Detail))
			assert.NotContains(t, e.log.String(), "MARKER")
			e.noSecretIn(t, "the log", e.log.Bytes())
		})
	}
}

// Outside dev mode a revocation endpoint is https: a login made in dev
// mode against a plain-http fake on loopback, then disconnected by a
// server that is not in dev mode (127.0.0.1 listed in mcp.private_hosts,
// so the address alone would pass), sends no token. The address guard does
// not look at the scheme; checkEndpoint does.
func TestDisconnectSendsNoTokenOverPlainHTTPOutsideDevMode(t *testing.T) {
	ctx := context.Background()
	fake := mcplogintest.New(t, mcplogintest.Options{})
	e := &connectEnv{fake: fake, st: &hookStore{Store: memory.New()}, clock: newTestClock(),
		entries: map[string]config.MCPServer{"org/tracker": oauthEntry(fake.URL, config.MCPOAuth{})}}
	e.r, e.log = devResolver(Deps{Store: e.st, Keys: testKeys(t), Now: e.clock.Now})
	e.connect(t)
	row := e.row(t)
	require.True(t, strings.HasPrefix(row.RevocationEndpoint, "http://127.0.0.1:"), "the fake's revocation endpoint is plain http on loopback")
	require.NotEmpty(t, e.sealed(t, row).RefreshToken)
	from := len(e.fake.Seen())

	e.r.d.Dev, e.r.d.PrivateHosts = false, []string{"127.0.0.1"}
	revoked, err := e.r.Disconnect(ctx, store.ScopeOrg, "tracker", "ana@acme.test")
	require.NoError(t, err)
	assert.False(t, revoked)
	assert.Empty(t, e.revocations(from), "no token goes over plain http")
	e.gone(t, "the row is deleted all the same")
	assert.Contains(t, e.log.String(), "plain http")
	e.noSecretIn(t, "the log", e.log.Bytes())
}

// A login of an oauth_client revokes with the secret kojo.yaml holds, as
// the client was registered (Basic here), and only when token_hosts lists
// the revocation endpoint's host: otherwise nothing is sent.
func TestDisconnectSendsAClientSecretOnlyToItsTokenHosts(t *testing.T) {
	const secret = "tracker-app-secret-0123456789"
	ctx := context.Background()
	for _, listed := range []bool{true, false} {
		creds := map[string]config.NamedCredential{}
		e := newConnect(t, mcplogintest.Options{Clients: map[string]string{"kojo-app": secret}},
			config.MCPOAuth{Client: "tracker-app"}, Deps{Credentials: creds})
		host := hostOf(t, e.fake.URL)
		creds["tracker-app"] = config.NamedCredential{Type: config.CredentialOAuthClient, ClientID: "kojo-app", Value: secret,
			Hosts: []string{host}, TokenHosts: []string{host}}
		e.connect(t)
		require.Equal(t, store.MCPRegClient, e.row(t).Registration)
		require.Equal(t, oauth2.AuthStyleInHeader, e.sealed(t, e.row(t)).AuthStyle)
		if !listed {
			creds["tracker-app"] = config.NamedCredential{Type: config.CredentialOAuthClient, ClientID: "kojo-app", Value: secret,
				Hosts: []string{host}, TokenHosts: []string{"auth.other.example"}}
		}
		from := len(e.fake.Seen())
		revoked, err := e.r.Disconnect(ctx, store.ScopeOrg, "tracker", "ana@acme.test")
		require.NoError(t, err)
		e.gone(t, "the row is deleted")
		got := e.revocations(from)
		if !listed {
			assert.False(t, revoked)
			assert.Empty(t, got, "the secret is not sent, nor the tokens")
			continue
		}
		assert.True(t, revoked)
		require.Len(t, got, 2)
		for _, r := range got {
			user, pass, ok := (&http.Request{Header: r.Header}).BasicAuth()
			require.True(t, ok, "the client authenticates as it was registered")
			assert.Equal(t, "kojo-app", user)
			assert.Equal(t, secret, pass)
			assert.Empty(t, r.Form.Get("client_secret"))
		}
		assert.NotContains(t, e.log.String(), secret)
	}
}

// The revocation runs after the delete on a context of its own: a request
// that ends once the row is deleted (an admin's tab closed) still revokes.
// A provider that hangs costs at most the flow's bound, and the login is
// removed all the same.
func TestDisconnectOutlivesItsRequestWithinItsBound(t *testing.T) {
	e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	e.connect(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.r.d.Store = afterDelete{Store: e.st, then: cancel}
	from := len(e.fake.Seen())
	revoked, err := e.r.Disconnect(ctx, store.ScopeOrg, "tracker", "ana@acme.test")
	require.NoError(t, err)
	assert.True(t, revoked, "the request's end does not stop the revocation")
	assert.Len(t, e.revocations(from), 2)
	assert.Len(t, e.logouts(t), 1)

	e2 := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	e2.connect(t)
	e2.r.timeout = 300 * time.Millisecond
	e2.fake.Delay("revocation", time.Minute)
	start := time.Now()
	revoked, err = e2.r.Disconnect(context.Background(), store.ScopeOrg, "tracker", "ana@acme.test")
	require.NoError(t, err)
	assert.False(t, revoked)
	assert.Less(t, time.Since(start), 20*time.Second, "a provider that hangs costs at most the bound")
	e2.gone(t, "the row is deleted before any request")
}

// A Connect begun before a Disconnect and finished after it stores
// nothing: the callback finds no attempt (state), and no login comes back.
func TestDisconnectEndsASignInUnderWay(t *testing.T) {
	ctx := context.Background()
	for _, connected := range []bool{false, true} {
		e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
		if connected {
			e.connect(t)
		}
		s := e.begin(t)
		q := e.approve(t, s)
		logins := e.logins(t)
		_, err := e.r.Disconnect(ctx, store.ScopeOrg, "tracker", "ana@acme.test")
		require.NoError(t, err)
		assert.Equal(t, Finished{Scope: store.ScopeOrg, Server: "tracker", Result: ResultState}, e.finish(s, q, ana), "connected before: %v", connected)
		e.gone(t, "no login comes back")
		assert.Equal(t, logins, e.logins(t), "no mcp.login")
	}
}

// A login whose entry no longer signs in with it is a leftover, with the
// reason, and nothing is deleted: putting the entry back (a rollback)
// makes the server work with no new sign-in. A registered row whose entry
// still matches is not one, nor is a login whose url only gained a query.
func TestLeftovers(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		change func(srv config.MCPServer) (config.MCPServer, bool)
		reason string
	}{
		{name: "the server removed", reason: "no server of this name",
			change: func(srv config.MCPServer) (config.MCPServer, bool) { return srv, false }},
		{name: "its url changed", reason: "the server's address changed",
			change: func(srv config.MCPServer) (config.MCPServer, bool) { srv.URL += "/v2"; return srv, true }},
		{name: "its url changed only in case", reason: "the server's address changed",
			change: func(srv config.MCPServer) (config.MCPServer, bool) {
				srv.URL = "HTTPS" + strings.TrimPrefix(srv.URL, "https")
				return srv, true
			}},
		{name: "its issuer changed", reason: "the server names another issuer or client",
			change: func(srv config.MCPServer) (config.MCPServer, bool) {
				o := *srv.OAuth
				o.Issuer = "https://auth.other.example"
				srv.OAuth = &o
				return srv, true
			}},
		{name: "its client_id changed", reason: "the server names another issuer or client",
			change: func(srv config.MCPServer) (config.MCPServer, bool) {
				o := *srv.OAuth
				o.ClientID = "another-client"
				srv.OAuth = &o
				return srv, true
			}},
		{name: "its oauth block removed", reason: "the server no longer signs in with OAuth",
			change: func(srv config.MCPServer) (config.MCPServer, bool) { srv.OAuth = nil; return srv, true }},
		{name: "it signs in with client credentials now", reason: "the server no longer signs in with OAuth",
			change: func(srv config.MCPServer) (config.MCPServer, bool) {
				srv.OAuth = &config.MCPOAuth{Grant: config.GrantClientCredentials, Client: "tracker-app"}
				return srv, true
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
			e.connect(t)
			// A sign-in begun for another server, whose entry matches.
			e.mu.Lock()
			e.entries["org/wiki"] = e.entries["org/tracker"]
			e.mu.Unlock()
			_, err := e.r.Begin(ctx, store.ScopeOrg, "wiki", e.srv(), ana)
			require.NoError(t, err)
			kept := e.srv()
			before := e.row(t)

			list, err := e.r.Leftovers(ctx, "", e.own)
			require.NoError(t, err)
			assert.Empty(t, list, "a login and a sign-in whose entries match are no leftovers")

			srv, ok := tc.change(kept)
			e.mu.Lock()
			if ok {
				e.entries["org/tracker"] = srv
			} else {
				delete(e.entries, "org/tracker")
			}
			e.mu.Unlock()
			counts := e.fake.Requests()
			list, err = e.r.Leftovers(ctx, "", e.own)
			require.NoError(t, err)
			require.Len(t, list, 1)
			assert.Equal(t, Leftover{Scope: store.ScopeOrg, Server: "tracker", Resource: before.Resource, Issuer: before.Issuer,
				ConnectedBy: ana.Label, ConnectedAt: before.ConnectedAt, Reason: tc.reason}, list[0])
			list, err = e.r.Leftovers(ctx, store.ScopeOrg, e.own)
			require.NoError(t, err)
			assert.Len(t, list, 1, "the scope's own")
			assert.Equal(t, counts, e.fake.Requests(), "nothing is dialled")
			assert.Equal(t, *before, *e.row(t), "nothing is deleted or changed")

			e.setEntry(kept)
			from := e.fake.Requests()
			c, _ := e.works(t, "the entry put back")
			whoami(t, c)
			assert.Equal(t, from.Authorize, e.fake.Requests().Authorize, "no new sign-in")
			assert.Equal(t, from.Token, e.fake.Requests().Token, "no token asked for")
		})
	}
}

// Every row of a scope that has no settings/mcp of its own is a leftover,
// and the scope asked for decides which rows are read.
func TestLeftoversOfAScopeWithNoObject(t *testing.T) {
	ctx := context.Background()
	e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	e.connect(t)
	_, err := e.r.Begin(ctx, repoScope, "wiki", e.srv(), ana)
	require.NoError(t, err)

	list, err := e.r.Leftovers(ctx, "", e.own)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, repoScope, list[0].Scope)
	assert.Equal(t, "wiki", list[0].Server)
	assert.Equal(t, "no server of this name", list[0].Reason)
	assert.Empty(t, list[0].ConnectedBy, "a sign-in that never finished")

	list, err = e.r.Leftovers(ctx, store.ScopeOrg, e.own)
	require.NoError(t, err)
	assert.Empty(t, list)
	list, err = e.r.Leftovers(ctx, repoScope, e.own)
	require.NoError(t, err)
	assert.Len(t, list, 1)

	raw, err := json.Marshal(list[0])
	require.NoError(t, err)
	assert.JSONEq(t, `{"scope":"`+repoScope+`","server":"wiki","resource":"`+e.srv().Resource()+`","issuer":"`+e.fake.Issuer+`","reason":"no server of this name"}`, string(raw))
}

// State reads the row and compares it with the entry; it dials nothing and
// opens nothing.
func TestState(t *testing.T) {
	ctx := context.Background()
	const ttl = 30 * time.Minute
	e := newConnect(t, mcplogintest.Options{Scopes: []string{"read", "offline_access"}, AccessTTL: ttl,
		IDToken: map[string]any{"preferred_username": mcplogintest.Account}}, config.MCPOAuth{}, Deps{})
	state := func() State {
		t.Helper()
		st, err := e.r.State(ctx, store.ScopeOrg, "tracker", e.srv())
		require.NoError(t, err)
		return st
	}
	bare := func(status string) State {
		return State{Scope: store.ScopeOrg, Server: "tracker", Kind: "oauth", Status: status}
	}

	assert.Equal(t, bare(StateNotConnected), state(), "no row")
	e.begin(t)
	assert.Equal(t, bare(StateNotConnected), state(), "a registered row")

	e.connect(t)
	row := e.row(t)
	counts := e.fake.Requests()
	want := State{Scope: store.ScopeOrg, Server: "tracker", Kind: "oauth", Status: StateConnected, Issuer: e.fake.Issuer,
		Account: mcplogintest.Account, ConnectedBy: ana.Label, ConnectedAt: row.ConnectedAt, Expiry: row.Expiry,
		Refreshable: true, Scopes: []string{"read", "offline_access"}}
	assert.Equal(t, want, state())

	raw, err := json.Marshal(state())
	require.NoError(t, err)
	var keys map[string]any
	require.NoError(t, json.Unmarshal(raw, &keys))
	for _, k := range []string{"scope", "server", "kind", "status", "issuer", "account", "connected_by", "connected_at", "expiry", "refreshable", "scopes"} {
		assert.Contains(t, keys, k)
	}
	e.noSecretIn(t, "the state", raw)

	e.setRow(t, func(l *store.MCPLogin) { l.LastFailure = moreScope + ": write" })
	want.LastFailure = moreScope + ": write"
	assert.Equal(t, want, state(), "a connected login with a note")

	e.setRow(t, func(l *store.MCPLogin) {
		l.Status, l.LastFailure = store.MCPLoginNeedsLogin, lostGrant
		l.Sealed, l.KeyID, l.Refreshable = nil, "", false
	})
	want.Status, want.LastFailure, want.Refreshable = StateNeedsLogin, lostGrant, false
	assert.Equal(t, want, state())

	old := e.srv()
	moved := old
	moved.URL += "/v2"
	e.setEntry(moved)
	assert.Equal(t, bare(StateNotConnected), state(), "a login the entry no longer matches")
	e.setEntry(old)

	keys0 := e.r.d.Keys
	e.r.d.Keys = nil
	assert.Equal(t, bare(StateNoKey), state(), "no secrets key")
	e.r.d.Keys = keys0
	assert.Equal(t, counts, e.fake.Requests(), "State sends nothing")

	e.connect(t)
	counts = e.fake.Requests()
	e.r.d.Keys = keysOf(t, "b")
	got := state()
	assert.Equal(t, StateNoKey, got.Status, "a login sealed under a key kojo.yaml does not list")
	assert.Equal(t, mcplogintest.Account, got.Account)
	e.r.d.Keys = keys0

	cc := oauthEntry(e.fake.URL, config.MCPOAuth{Grant: config.GrantClientCredentials, Client: "tracker-app"})
	for _, k := range []*secrets.Keyring{keys0, nil} {
		e.r.d.Keys = k
		st, err := e.r.State(ctx, store.ScopeOrg, "billing", cc)
		require.NoError(t, err)
		assert.Equal(t, State{Scope: store.ScopeOrg, Server: "billing", Kind: "client_credentials", Status: StateConnected}, st)
	}
	e.r.d.Keys = keys0
	for _, srv := range []config.MCPServer{{URL: e.fake.URL}, {URL: e.fake.URL, Credential: "docs-key"}, {Command: []string{"srv"}}} {
		st, err := e.r.State(ctx, store.ScopeOrg, "other", srv)
		require.NoError(t, err)
		assert.Equal(t, State{Scope: store.ScopeOrg, Server: "other", Kind: srv.LoginKind()}, st, "no login to show")
	}
	assert.Equal(t, counts, e.fake.Requests(), "State sends nothing")
}

// failingReads is a store whose reads of logins fail.
type failingReads struct{ store.Store }

func (failingReads) GetMCPLogin(context.Context, string, string) (*store.MCPLogin, error) {
	return nil, errDatabase
}

func (failingReads) ListMCPLogins(context.Context, string) ([]store.MCPLogin, error) {
	return nil, errDatabase
}

// A database that fails is kōjō's own failure: no Kind, fixed words.
func TestStateAndLeftoversWhenTheDatabaseFails(t *testing.T) {
	ctx := context.Background()
	e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	e.r.d.Store = failingReads{Store: e.st}
	_, err := e.r.State(ctx, store.ScopeOrg, "tracker", e.srv())
	require.Error(t, err)
	assert.Equal(t, Kind(0), KindOf(err))
	assert.NotContains(t, err.Error(), errDatabase.Error())
	_, err = e.r.Leftovers(ctx, "", e.own)
	require.Error(t, err)
	assert.Equal(t, Kind(0), KindOf(err))
	assert.NotContains(t, err.Error(), errDatabase.Error())
}

// sealedState is a row's sealed and pending parts as they open, with the
// key IDs.
type sealedState struct {
	sealed, pending []byte
}

func openParts(t *testing.T, k *secrets.Keyring, l *store.MCPLogin) sealedState {
	t.Helper()
	var out sealedState
	var err error
	if len(l.Sealed) > 0 {
		out.sealed, err = k.Open(l.Sealed, loginAAD(l), l.KeyID)
		require.NoError(t, err)
	}
	if len(l.Pending) > 0 {
		out.pending, err = k.Open(l.Pending, pendingAAD(l.Scope, l.Server, l.Resource), l.PendingKeyID)
		require.NoError(t, err)
	}
	return out
}

// withoutParts is l without its sealed parts, their key IDs and its update
// time: what Reseal must not change.
func withoutParts(l store.MCPLogin) store.MCPLogin {
	l.Sealed, l.KeyID, l.Pending, l.PendingKeyID = nil, "", nil, ""
	l.UpdatedAt = time.Time{}
	return l
}

// Reseal seals every row under a previous key again under the current
// one: the sealed and pending parts, each as it was, and nothing else.
func TestReseal(t *testing.T) {
	ctx := context.Background()
	e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	e.connect(t)
	_, err := e.r.Begin(ctx, repoScope, "tracker", e.srv(), ana)
	require.NoError(t, err)
	a := e.r.d.Keys
	before, err := e.st.ListMCPLogins(ctx, "")
	require.NoError(t, err)
	require.Len(t, before, 2)
	for _, l := range before {
		require.NotEmpty(t, l.Pending)
		require.Equal(t, a.KeyID(), l.PendingKeyID)
	}

	b := keysOf(t, "b", "s")
	e.r.d.Keys = b
	assert.True(t, e.r.HasKey())
	counts := e.fake.Requests()
	n, err := e.r.Reseal(ctx)
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	after, err := e.st.ListMCPLogins(ctx, "")
	require.NoError(t, err)
	require.Len(t, after, 2)
	for i, l := range after {
		was := before[i]
		if len(was.Sealed) > 0 {
			assert.Equal(t, b.KeyID(), l.KeyID, "%s/%s", l.Scope, l.Server)
		} else {
			assert.Empty(t, l.Sealed)
			assert.Empty(t, l.KeyID)
		}
		assert.Equal(t, b.KeyID(), l.PendingKeyID, "%s/%s", l.Scope, l.Server)
		assert.Equal(t, withoutParts(was), withoutParts(l), "nothing else changes")
		assert.Equal(t, openParts(t, a, &was), openParts(t, b, &l), "each part holds what it held, byte for byte")
	}
	assert.Equal(t, counts, e.fake.Requests(), "nothing is sent")

	e.r.d.Keys = keysOf(t, "b")
	c, _ := e.works(t, "a resolver that knows only the new key")
	whoami(t, c)
	assert.Equal(t, counts.Token, e.fake.Requests().Token, "the tokens sealed again are used")

	e.r.d.Keys = b
	n, err = e.r.Reseal(ctx)
	require.NoError(t, err)
	assert.Zero(t, n, "nothing is under a previous key now")

	e.r.d.Keys = nil
	assert.False(t, e.r.HasKey())
	n, err = e.r.Reseal(ctx)
	require.NoError(t, err)
	assert.Zero(t, n, "without a key nothing is done")
}

// A part sealed under a key the keyring does not know, or one that does
// not open (a column edited outside kōjō), is left as it is.
func TestResealLeavesAnUnknownKeyAlone(t *testing.T) {
	ctx := context.Background()
	e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	e.connect(t)
	before := e.row(t)

	e.r.d.Keys = keysOf(t, "b", "c")
	n, err := e.r.Reseal(ctx)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Equal(t, *before, *e.row(t), "the row is left byte for byte")

	a := testKeys(t)
	e.setRow(t, func(l *store.MCPLogin) { l.Issuer += "/edited" })
	edited := e.row(t)
	e.r.d.Keys = keysOf(t, "b", "s")
	n, err = e.r.Reseal(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "the pending part is sealed again")
	after := e.row(t)
	assert.Equal(t, a.KeyID(), after.KeyID, "the sealed part that does not open is left")
	assert.Equal(t, edited.Sealed, after.Sealed)
	assert.Equal(t, e.r.d.Keys.KeyID(), after.PendingKeyID)
	assert.Contains(t, e.log.String(), "does not open")
}

// Reseal never brings a row back, and leaves a row a refresh or a sign-in
// moved meanwhile, which sealed it under the current key already.
func TestResealNeverBringsARowBack(t *testing.T) {
	ctx := context.Background()
	e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	e.connect(t)
	e.r.d.Keys = keysOf(t, "b", "s")
	e.st.setUpdate(onCall(1, func() {
		_, err := e.st.DeleteMCPLogin(ctx, store.ScopeOrg, "tracker")
		require.NoError(t, err)
	}))
	n, err := e.r.Reseal(ctx)
	require.NoError(t, err)
	assert.Zero(t, n)
	e.gone(t, "a row deleted between the listing and its update is not made again")

	e.st.setUpdate(nil)
	e.r.d.Keys = testKeys(t)
	e.connect(t)
	e.r.d.Keys = keysOf(t, "b", "s")
	var moved *store.MCPLogin
	e.st.setUpdate(onCall(1, func() {
		sealed, keyID, err := e.r.sealJSON(sealedLogin{AccessToken: "moved-access-token", AuthStyle: oauth2.AuthStyleInParams}, loginAAD(e.row(t)))
		require.NoError(t, err)
		e.setRow(t, func(l *store.MCPLogin) { l.Sealed, l.KeyID = sealed, keyID })
		moved = e.row(t)
	}))
	n, err = e.r.Reseal(ctx)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Equal(t, *moved, *e.row(t), "the row another write sealed is left as it is")
}

// A database that fails while sealing again is kōjō's own failure; the
// rows that were written are counted.
func TestResealWhenTheDatabaseFails(t *testing.T) {
	ctx := context.Background()
	e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	e.connect(t)
	e.r.d.Keys = keysOf(t, "b", "s")
	e.st.setUpdate(func() error { return errDatabase })
	n, err := e.r.Reseal(ctx)
	require.Error(t, err)
	assert.Zero(t, n)
	assert.Equal(t, Kind(0), KindOf(err))
	assert.True(t, errors.Is(err, errDatabase), "the cause is kept")
	assert.NotContains(t, err.Error(), errDatabase.Error())
	assert.True(t, bytes.Contains(e.log.Bytes(), []byte(errDatabase.Error())), "the cause is logged")
}

// listingByContext is a store whose listing fails once its context ends,
// as Postgres's does.
type listingByContext struct{ store.Store }

func (l listingByContext) ListMCPLogins(ctx context.Context, scope string) ([]store.MCPLogin, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return l.Store.ListMCPLogins(ctx, scope)
}

// cancelAfterWrite ends a context once a row was written.
type cancelAfterWrite struct {
	store.Store
	cancel func()
}

func (c cancelAfterWrite) UpdateMCPLogin(ctx context.Context, scope, server string, fn func(*store.MCPLogin) error) (*store.MCPLogin, error) {
	l, err := c.Store.UpdateMCPLogin(ctx, scope, server, fn)
	c.cancel()
	return l, err
}

// A pass whose context ends stops there: it returns the rows written so
// far with the context's error, logs nothing at Error, and leaves the rows
// it did not reach under their key. The context may end while a row is
// written, between two rows, or before the listing.
func TestResealStopsWithItsContext(t *testing.T) {
	for _, tc := range []struct {
		name string
		// during is the update hook, given the pass's cancel.
		during  func(cancel func(), ctx context.Context) func() error
		between bool
		before  bool
		written int
	}{
		{name: "while a row is written", written: 0, during: func(cancel func(), ctx context.Context) func() error {
			return func() error { cancel(); return ctx.Err() }
		}},
		{name: "between two rows", written: 1, between: true},
		{name: "before the listing", before: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
			e.connect(t)
			_, err := e.r.Begin(ctx, repoScope, "tracker", e.srv(), ana)
			require.NoError(t, err)
			a := e.r.d.Keys
			e.r.d.Keys = keysOf(t, "b", "s")
			e.r.d.Store = listingByContext{e.st}
			if tc.between {
				e.r.d.Store = listingByContext{cancelAfterWrite{e.st, cancel}}
			}
			if tc.during != nil {
				e.st.setUpdate(tc.during(cancel, ctx))
			}
			if tc.before {
				cancel()
			}
			n, err := e.r.Reseal(ctx)
			assert.Equal(t, tc.written, n)
			assert.ErrorIs(t, err, context.Canceled)
			assert.NotContains(t, e.log.String(), "level=ERROR")
			rows, err := e.st.ListMCPLogins(context.Background(), "")
			require.NoError(t, err)
			under := 0
			for _, l := range rows {
				if l.PendingKeyID == a.KeyID() {
					under++
				}
			}
			assert.Equal(t, 2-tc.written, under, "the rows not reached stay under their key")
		})
	}
}

// UnderPreviousKeys counts the stored logins with a part sealed under a
// previous key, by the rows' key IDs alone: the parts here open under no
// key, and a part under the current key, under a key the keyring does not
// know, or a key ID with no part is not counted.
func TestUnderPreviousKeys(t *testing.T) {
	ctx := context.Background()
	old, keys := keysOf(t, "a"), keysOf(t, "b", "a")
	st := memory.New()
	opaque := []byte("bytes no key opens")
	write := func(scope, server string, fn func(*store.MCPLogin)) {
		_, err := st.UpdateMCPLogin(ctx, scope, server, func(l *store.MCPLogin) error {
			l.Status = store.MCPLoginConnected
			fn(l)
			return nil
		})
		require.NoError(t, err)
	}
	write(store.ScopeOrg, "sealed-old", func(l *store.MCPLogin) { l.Sealed, l.KeyID = opaque, old.KeyID() })
	write(repoScope, "pending-old", func(l *store.MCPLogin) {
		l.Status, l.Pending, l.PendingKeyID = store.MCPLoginRegistered, opaque, old.KeyID()
	})
	write(store.ScopeOrg, "both-old", func(l *store.MCPLogin) {
		l.Sealed, l.KeyID, l.Pending, l.PendingKeyID = opaque, old.KeyID(), opaque, old.KeyID()
	})
	write(store.ScopeOrg, "current", func(l *store.MCPLogin) { l.Sealed, l.KeyID = opaque, keys.KeyID() })
	write(store.ScopeOrg, "unknown", func(l *store.MCPLogin) { l.Sealed, l.KeyID = opaque, keysOf(t, "z").KeyID() })
	write(store.ScopeOrg, "lost", func(l *store.MCPLogin) { l.Status, l.KeyID = store.MCPLoginNeedsLogin, old.KeyID() })

	n, err := New(Deps{Store: st, Keys: keys}).UnderPreviousKeys(ctx)
	require.NoError(t, err)
	assert.Equal(t, 3, n)

	n, err = New(Deps{Store: st}).UnderPreviousKeys(ctx)
	require.NoError(t, err)
	assert.Zero(t, n, "without secrets.key nothing can be sealed again")
	n, err = New(Deps{Keys: keys}).UnderPreviousKeys(ctx)
	require.NoError(t, err)
	assert.Zero(t, n, "without a store there is nothing stored")

	r, log := testResolver(Deps{Store: failingReads{Store: st}, Keys: keys})
	_, err = r.UnderPreviousKeys(ctx)
	require.EqualError(t, err, "kōjō could not read the logins of the MCP servers from its database")
	assert.Equal(t, Kind(0), KindOf(err))
	assert.Contains(t, log.String(), errDatabase.Error(), "the cause is logged")
}

// HasStore and CallbackReady say what doctor checks before an OAuth
// sign-in's state: a store to read it from, and a server.public_url an
// authorization server may send the sign-in back to, as Begin asks.
func TestHasStoreAndCallbackReady(t *testing.T) {
	var none *Resolver
	assert.False(t, none.HasStore())
	assert.False(t, none.CallbackReady())
	assert.False(t, New(Deps{}).HasStore())
	assert.True(t, New(Deps{Store: memory.New()}).HasStore())
	for _, c := range []struct {
		url   string
		dev   bool
		ready bool
	}{
		{"https://kojo.example", false, true},
		{"https://kojo.example/", false, true},
		{"", false, false},
		{"", true, false},
		{"http://kojo.example", false, false},
		{"http://kojo.example", true, true},
		{"https://", false, false},
		{"ftp://kojo.example", true, false},
	} {
		r := New(Deps{PublicURL: c.url, Dev: c.dev, Store: memory.New(), Keys: keysOf(t, "a")})
		assert.Equal(t, c.ready, r.CallbackReady(), "%q dev %v", c.url, c.dev)
		if !c.ready {
			// Begin refuses before any request.
			_, err := r.Begin(context.Background(), store.ScopeOrg, "tracker",
				config.MCPServer{URL: "https://mcp.tracker.example/mcp", OAuth: &config.MCPOAuth{}}, ana)
			assert.ErrorContains(t, err, "server.public_url is not set or not https", "Begin refuses it too: %q dev %v", c.url, c.dev)
		}
	}
}
