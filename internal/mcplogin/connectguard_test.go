package mcplogin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcplogin/mcplogintest"
	"github.com/xavidop/kojo/internal/secrets"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
)

// hookStore is the memory store with hooks a test sets: get runs before
// each GetMCPLogin, and update before each UpdateMCPLogin, whose call it
// fails with the hook's error. Neither is set until a test sets it.
type hookStore struct {
	store.Store
	mu     sync.Mutex
	get    func()
	update func() error
}

func (h *hookStore) setGet(f func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.get = f
}

func (h *hookStore) setUpdate(f func() error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.update = f
}

func (h *hookStore) hooks() (func(), func() error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.get, h.update
}

func (h *hookStore) GetMCPLogin(ctx context.Context, scope, server string) (*store.MCPLogin, error) {
	if get, _ := h.hooks(); get != nil {
		get()
	}
	return h.Store.GetMCPLogin(ctx, scope, server)
}

func (h *hookStore) UpdateMCPLogin(ctx context.Context, scope, server string, fn func(*store.MCPLogin) error) (*store.MCPLogin, error) {
	if _, update := h.hooks(); update != nil {
		if err := update(); err != nil {
			return nil, err
		}
	}
	return h.Store.UpdateMCPLogin(ctx, scope, server, fn)
}

// onCall is an update hook that runs f before the nth UpdateMCPLogin after
// it is set, and lets every call through.
func onCall(n int, f func()) func() error {
	calls := 0
	return func() error {
		if calls++; calls == n {
			f()
		}
		return nil
	}
}

// logins is the number of mcp.login audit entries.
func (e *connectEnv) logins(t *testing.T) int {
	t.Helper()
	audit, err := e.st.ListAudit(context.Background(), store.AuditFilter{Action: "mcp.login"})
	require.NoError(t, err)
	return len(audit)
}

// pendingState is the state hash the row's pending part holds.
func (e *connectEnv) pendingState(t *testing.T) []byte {
	t.Helper()
	l := e.row(t)
	var p pendingLogin
	require.NoError(t, e.r.openJSON(l.Pending, pendingAAD(l.Scope, l.Server, e.srv().Resource()), l.PendingKeyID, &p))
	return p.State
}

// stateOf is the state an authorization request carries.
func stateOf(t *testing.T, s *Started) string {
	t.Helper()
	u, err := url.Parse(s.AuthorizeURL)
	require.NoError(t, err)
	return u.Query().Get("state")
}

// TestAnAuthorizationEndpointWithKojosParametersIsRefused: x/oauth2 adds
// kōjō's parameters after a query the authorization endpoint already has,
// so a redirect_uri or a state there would come first, and RFC 6749 allows
// each once. Such an endpoint is refused where the metadata is read, by the
// parameter's name (never its value), before any client is registered or
// any part of the row written. A query of other parameters is kept, with
// kōjō's after it.
func TestAnAuthorizationEndpointWithKojosParametersIsRefused(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct{ query, name string }{
		{"redirect_uri=https://elsewhere.test/cb", "redirect_uri"},
		{"tenant=x&state=chosen-elsewhere", "state"},
		{"resource=chosen-elsewhere", "resource"},
		{"code_challenge_method=plain", "code_challenge_method"},
		{"%73cope=chosen-elsewhere", "scope"},
		{"request=chosen-elsewhere", "request"},
		{"tenant=x&request_uri=urn:chosen-elsewhere", "request_uri"},
	} {
		e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
		authorize := e.fake.Issuer + "/authorize"
		e.fake.SetMetadata(func(_, server map[string]any) {
			if server != nil {
				server["authorization_endpoint"] = authorize + "?" + c.query
			}
		})
		_, err := e.r.Begin(ctx, store.ScopeOrg, "tracker", e.srv(), ana)
		require.Error(t, err, c.query)
		assert.Equal(t, Refused, KindOf(err), c.query)
		// The fixed words hold "request" themselves: the parameter is named
		// where the message names it.
		assert.Contains(t, Message(err), "has "+c.name+" in its query", c.query)
		assert.NotContains(t, Message(err), "elsewhere", c.query)
		assert.NotContains(t, Message(err), "plain", c.query)
		assert.Zero(t, e.fake.Requests().Registration, c.query)
		_, err = e.st.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
		assert.ErrorIs(t, err, store.ErrNotFound, "%s: no part of the row is written", c.query)
	}

	e := newConnect(t, mcplogintest.Options{Scopes: []string{"read"}}, config.MCPOAuth{}, Deps{})
	authorize := e.fake.Issuer + "/authorize"
	e.fake.SetMetadata(func(_, server map[string]any) {
		if server != nil {
			server["authorization_endpoint"] = authorize + "?tenant=x"
		}
	})
	s := e.begin(t)
	assert.True(t, strings.HasPrefix(s.AuthorizeURL, authorize+"?tenant=x&"), "kōjō's parameters come after the endpoint's")
	u, err := url.Parse(s.AuthorizeURL)
	require.NoError(t, err)
	q := u.Query()
	assert.Equal(t, []string{"x"}, q["tenant"])
	for _, k := range []string{"response_type", "client_id", "redirect_uri", "scope", "state", "code_challenge", "code_challenge_method", "resource"} {
		assert.Len(t, q[k], 1, k)
	}
	assert.Equal(t, ResultConnected, e.finish(s, e.approve(t, s), ana).Result)
}

// TestTwoBeginsAtOnceRegisterOnce: two Connects of one server at once (two
// tabs, a double click) are taken one after the other, so the second reads
// the registration the first kept: kōjō registers once, and the row's
// pending part is the one Begin's that wrote last, whose sign-in connects
// while the other's is state. Which Begin that is does not depend on the
// order their results arrive in (the holder sends its result only after
// its deferred unlock). The first Begin is held in its read of the kept
// registration until the second waits for it (or, without the lock, reads
// as well): nothing sleeps.
func TestTwoBeginsAtOnceRegisterOnce(t *testing.T) {
	e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	arrived := make(chan struct{}, 8)
	release := make(chan struct{})
	e.st.setGet(func() {
		arrived <- struct{}{}
		<-release
	})
	waiting := make(chan struct{}, 8)
	e.r.beginWait = func() { waiting <- struct{}{} }

	type begun struct {
		s   *Started
		err error
	}
	results := make(chan begun, 2)
	for range 2 {
		go func() {
			s, err := e.r.Begin(context.Background(), store.ScopeOrg, "tracker", e.srv(), ana)
			results <- begun{s, err}
		}()
	}
	<-arrived
	select {
	case <-waiting:
	case <-arrived:
	}
	close(release)
	var started []*Started
	for range 2 {
		b := <-results
		require.NoError(t, b.err)
		require.NotNil(t, b.s)
		started = append(started, b.s)
	}
	e.st.setGet(nil)

	assert.Equal(t, 1, e.fake.Requests().Registration, "the second Begin reuses the first's registration")
	pending := e.pendingState(t)
	var later, earlier []*Started
	for _, s := range started {
		if h := sha256.Sum256([]byte(stateOf(t, s))); bytes.Equal(h[:], pending) {
			later = append(later, s)
		} else {
			earlier = append(earlier, s)
		}
	}
	require.Len(t, later, 1, "exactly one Begin's state is the row's pending one")
	require.Len(t, earlier, 1)
	assert.Equal(t, ResultState, e.finish(earlier[0], e.approve(t, earlier[0]), ana).Result)
	assert.Equal(t, ResultConnected, e.finish(later[0], e.approve(t, later[0]), ana).Result)
}

// TestABeginWaitingForAnotherEndsWithItsContext: a Begin waiting for
// another of the same server stops when its context ends, as kōjō's own
// failure, and leaves the lock to the one that holds it; once that one is
// done the lock is free.
func TestABeginWaitingForAnotherEndsWithItsContext(t *testing.T) {
	e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	arrived := make(chan struct{}, 8)
	release := make(chan struct{})
	e.st.setGet(func() {
		arrived <- struct{}{}
		<-release
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.r.beginWait = cancel
	first := make(chan error, 1)
	go func() {
		_, err := e.r.Begin(context.Background(), store.ScopeOrg, "tracker", e.srv(), ana)
		first <- err
	}()
	<-arrived
	_, err := e.r.Begin(ctx, store.ScopeOrg, "tracker", e.srv(), ana)
	require.Error(t, err)
	assert.Zero(t, KindOf(err), "a wait that ended is kōjō's own failure")
	close(release)
	require.NoError(t, <-first)
	e.st.setGet(nil)

	waited := false
	e.r.beginWait = func() { waited = true }
	e.begin(t)
	assert.False(t, waited, "the lock is free once its holder is done")
}

// TestACallbackNeverRevivesALogin: the login is written only onto a row
// that still holds the attempt's registration. A row deleted while the
// code is exchanged (a Disconnect) does not come back connected, and a
// login in use whose pending part was cleared keeps what it had: the
// callback is state, and no mcp.login is audited.
func TestACallbackNeverRevivesALogin(t *testing.T) {
	ctx := context.Background()
	t.Run("the row is deleted", func(t *testing.T) {
		e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
		s := e.begin(t)
		q := e.approve(t, s)
		e.st.setUpdate(onCall(2, func() {
			_, err := e.st.DeleteMCPLogin(ctx, store.ScopeOrg, "tracker")
			require.NoError(t, err)
		}))
		assert.Equal(t, ResultState, e.finish(s, q, ana).Result)
		_, err := e.st.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
		assert.ErrorIs(t, err, store.ErrNotFound, "no row comes back")
		assert.Zero(t, e.logins(t))
	})
	t.Run("the pending part is cleared", func(t *testing.T) {
		e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
		e.connect(t)
		before := e.row(t)
		s := e.begin(t)
		q := e.approve(t, s)
		e.st.setUpdate(onCall(2, func() {
			_, err := e.st.Store.UpdateMCPLogin(ctx, store.ScopeOrg, "tracker", func(l *store.MCPLogin) error {
				l.Pending, l.PendingKeyID = nil, ""
				return nil
			})
			require.NoError(t, err)
		}))
		assert.Equal(t, ResultState, e.finish(s, q, ana).Result)
		sameLogin(t, before, e.row(t), "the login in use")
		assert.Empty(t, e.row(t).Pending)
		assert.Equal(t, 1, e.logins(t), "only the first sign-in is audited")
	})
}

// TestLongValuesAreRefusedBeforeAnyRequest: the address, an issuer and a
// client ID the entry names, or its oauth_client credential holds, are
// known before discovery, and one over 512 bytes is refused before kōjō
// sends anything anywhere.
func TestLongValuesAreRefusedBeforeAnyRequest(t *testing.T) {
	long := strings.Repeat("a", maxFlowValue)
	client := Deps{Credentials: map[string]config.NamedCredential{"login-client": {Type: config.CredentialOAuthClient,
		ClientID: long + "a", Value: "client-secret-0123456789"}}}
	for what, c := range map[string]struct {
		entry func(u string) config.MCPServer
		deps  Deps
	}{
		"address":   {entry: func(u string) config.MCPServer { return oauthEntry(u+"/"+long, config.MCPOAuth{}) }},
		"issuer":    {entry: func(u string) config.MCPServer { return oauthEntry(u, config.MCPOAuth{Issuer: u + "/" + long}) }},
		"client ID": {entry: func(u string) config.MCPServer { return oauthEntry(u, config.MCPOAuth{ClientID: long + "a"}) }},
		"the client credential's client ID": {deps: client,
			entry: func(u string) config.MCPServer { return oauthEntry(u, config.MCPOAuth{Client: "login-client"}) }},
	} {
		entry := c.entry
		e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, c.deps)
		if cred, ok := c.deps.Credentials["login-client"]; ok {
			// For the fake's host, which is known once it runs: the
			// client's hosts are checked before its client ID.
			u, err := url.Parse(e.fake.URL)
			require.NoError(t, err)
			cred.Hosts = []string{u.Host}
			c.deps.Credentials["login-client"] = cred
		}
		_, err := e.r.Begin(context.Background(), store.ScopeOrg, "tracker", entry(e.fake.URL), ana)
		require.Error(t, err, what)
		assert.Equal(t, Refused, KindOf(err), what)
		assert.Contains(t, Message(err), "512", what)
		assert.Equal(t, mcplogintest.Counts{}, e.fake.Requests(), "%s: nothing is sent", what)
	}
}

// TestBeginNeedsAnHTTPSPublicURL: the authorization server sends the code
// back to server.public_url, so outside dev mode Begin refuses one that is
// not https, or none, before any request. Dev mode takes http.
func TestBeginNeedsAnHTTPSPublicURL(t *testing.T) {
	for _, u := range []string{"http://kojo.test", "", "kojo.test", "https://"} {
		e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
		e.r.d.PublicURL = u
		_, err := e.r.Begin(context.Background(), store.ScopeOrg, "tracker", e.srv(), ana)
		require.Error(t, err, u)
		assert.Equal(t, Refused, KindOf(err), u)
		assert.Contains(t, Message(err), "server.public_url", u)
		assert.Equal(t, mcplogintest.Counts{}, e.fake.Requests(), "%q: nothing is sent", u)
	}

	fake := mcplogintest.New(t, mcplogintest.Options{})
	r, _ := devResolver(Deps{PublicURL: "http://127.0.0.1:8080", Store: memory.New(), Keys: testKeys(t)})
	s, err := r.Begin(context.Background(), store.ScopeOrg, "tracker", oauthEntry(fake.URL, config.MCPOAuth{}), ana)
	require.NoError(t, err, "dev mode takes an http public_url")
	u, err := url.Parse(s.AuthorizeURL)
	require.NoError(t, err)
	assert.Equal(t, "http://127.0.0.1:8080/mcp/oauth/callback", u.Query().Get("redirect_uri"))
}

// TestKojosOwnFailureIsNoRefusal: when kōjō's database fails, Begin's
// error has no Kind (the dashboard answers 500), says nothing of the
// store's error, and the cause is in the log.
func TestKojosOwnFailureIsNoRefusal(t *testing.T) {
	e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	e.st.setUpdate(func() error { return errors.New("the database is on fire") })
	_, err := e.r.Begin(context.Background(), store.ScopeOrg, "tracker", e.srv(), ana)
	require.Error(t, err)
	assert.Zero(t, KindOf(err))
	assert.NotContains(t, err.Error(), "on fire")
	assert.Contains(t, e.log.String(), "on fire", "the cause is logged")
}

// TestTwoCallbacksAtOnceExchangeOnce: the browser comes back twice at once
// with one sign-in's cookie and code (a double load, a replay). Holding the
// row, the first uses up the attempt's state; the second finds none and is
// state, and the code goes to the token endpoint once. Both callbacks are
// held before they take the row until both have come: nothing sleeps.
func TestTwoCallbacksAtOnceExchangeOnce(t *testing.T) {
	e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	s := e.begin(t)
	q := e.approve(t, s)
	var mu sync.Mutex
	calls := 0
	both := make(chan struct{})
	e.st.setUpdate(func() error {
		mu.Lock()
		calls++
		n := calls
		if n == 2 {
			close(both)
		}
		mu.Unlock()
		if n <= 2 {
			<-both
		}
		return nil
	})
	results := make(chan string, 2)
	for range 2 {
		go func() { results <- e.finish(s, q, ana).Result }()
	}
	assert.ElementsMatch(t, []string{ResultConnected, ResultState}, []string{<-results, <-results})
	assert.Equal(t, 1, e.fake.Requests().Token, "the code is exchanged once")
	assert.Equal(t, 1, e.logins(t))
}

// TestACookieOfAnotherKeyHasExpired: a flow cookie names the key it was
// sealed under. One that names a key the keyring does not have (a key
// dropped since, a name made up) has expired, even when what it seals is
// the current key's, and so has one sealed by another kōjō's key. Neither
// touches the attempt, which still finishes.
func TestACookieOfAnotherKeyHasExpired(t *testing.T) {
	ctx := context.Background()
	e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	s := e.begin(t)
	q := e.approve(t, s)
	keyID, sealed, ok := strings.Cut(s.Cookie, ".")
	require.True(t, ok)
	require.NotEqual(t, "unknown", keyID)
	f := e.r.Finish(ctx, "unknown."+sealed, q, ana, e.entry)
	assert.Equal(t, Finished{Result: ResultExpired}, f, "a key ID the keyring does not have")

	other, err := secrets.New(strings.Repeat("o", 32), nil)
	require.NoError(t, err)
	d := e.r.d
	d.Keys, d.Store = other, memory.New()
	elsewhere := New(d)
	s2, err := elsewhere.Begin(ctx, store.ScopeOrg, "tracker", e.srv(), ana)
	require.NoError(t, err)
	f = e.r.Finish(ctx, s2.Cookie, e.approve(t, s2), ana, e.entry)
	assert.Equal(t, Finished{Result: ResultExpired}, f, "a cookie of another key")

	assert.Zero(t, e.fake.Requests().Token)
	assert.Equal(t, ResultConnected, e.finish(s, q, ana).Result, "the attempt is untouched")
}
