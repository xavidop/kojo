package mcplogin

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcplogin/mcplogintest"
	"github.com/xavidop/kojo/internal/secrets"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
)

// ana is the admin who connects in these tests.
var ana = Person{Subject: "sub-ana", Actor: "ana@acme.test", Label: "ana@acme.test"}

// testClock is a clock a test moves by hand.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock() *testClock {
	return &testClock{now: time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// testKeys is a keyring with a key and no previous one.
func testKeys(t *testing.T) *secrets.Keyring {
	t.Helper()
	k, err := secrets.New(strings.Repeat("s", 32), nil)
	require.NoError(t, err)
	return k
}

// connectEnv is a resolver with a key, the memory store and a clock of its
// own, whose org has the url server tracker at the https fake.
type connectEnv struct {
	fake  *mcplogintest.Server
	r     *Resolver
	log   *bytes.Buffer
	st    *hookStore
	clock *testClock

	mu      sync.Mutex
	entries map[string]config.MCPServer
}

func newConnect(t *testing.T, o mcplogintest.Options, oauth config.MCPOAuth, d Deps) *connectEnv {
	t.Helper()
	o.TLS = true
	fake := mcplogintest.New(t, o)
	e := &connectEnv{fake: fake, st: &hookStore{Store: memory.New()}, clock: newTestClock(),
		entries: map[string]config.MCPServer{"org/tracker": oauthEntry(fake.URL, oauth)}}
	d.Store, d.Keys, d.Now = e.st, testKeys(t), e.clock.Now
	e.r, e.log = tlsResolver(fake, d)
	return e
}

// srv is the org's entry tracker as it is now.
func (e *connectEnv) srv() config.MCPServer {
	s, _ := e.entry(store.ScopeOrg, "tracker")
	return s
}

// entry reads an entry as the dashboard reads a scope's own settings/mcp.
func (e *connectEnv) entry(scope, server string) (config.MCPServer, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	s, ok := e.entries[scope+"/"+server]
	return s, ok
}

func (e *connectEnv) setEntry(s config.MCPServer) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.entries["org/tracker"] = s
}

func (e *connectEnv) begin(t *testing.T) *Started {
	t.Helper()
	s, err := e.r.Begin(context.Background(), store.ScopeOrg, "tracker", e.srv(), ana)
	require.NoError(t, err)
	return s
}

// approve is the admin approving the sign-in at the authorization server:
// the query the browser comes back to kōjō with.
func (e *connectEnv) approve(t *testing.T, s *Started) url.Values {
	t.Helper()
	cb, err := e.fake.Approve(context.Background(), s.AuthorizeURL)
	require.NoError(t, err)
	require.Equal(t, publicURL+"/mcp/oauth/callback", cb.Scheme+"://"+cb.Host+cb.Path)
	return cb.Query()
}

func (e *connectEnv) finish(s *Started, q url.Values, who Person) Finished {
	return e.r.Finish(context.Background(), s.Cookie, q, who, e.entry)
}

// Connect with a client that names a credential of kojo.yaml is refused
// before discovery when the credential is not one doctor's Check accepts
// for the server: unknown, of another type, or whose hosts do not list
// the server's host. The words are Check's, and the fake gets no request.
// The positive control: with the host listed, Connect reads the metadata.
func TestConnectChecksANamedClientBeforeDiscovery(t *testing.T) {
	const secret = "tracker-app-secret-0123456789"
	for _, c := range []struct {
		name  string
		cred  *config.NamedCredential
		kind  Kind
		words string
	}{
		{"not in kojo.yaml", nil, NotFound, "tracker-app"},
		{"of another type", &config.NamedCredential{Value: secret}, Refused, "of type header"},
		{"for other hosts", &config.NamedCredential{Type: config.CredentialOAuthClient, ClientID: "kojo-app", Value: secret,
			Hosts: []string{"mcp.other.example"}}, Refused, "credentials.tracker-app.hosts"},
	} {
		t.Run(c.name, func(t *testing.T) {
			creds := map[string]config.NamedCredential{}
			e := newConnect(t, mcplogintest.Options{Clients: map[string]string{"kojo-app": secret}},
				config.MCPOAuth{Client: "tracker-app"}, Deps{Credentials: creds})
			host := hostOf(t, e.fake.URL)
			if c.cred != nil {
				cred := *c.cred
				cred.TokenHosts = []string{host}
				creds["tracker-app"] = cred
			}
			want := e.r.Check("tracker", e.srv())
			require.Error(t, want)

			_, err := e.r.Begin(context.Background(), store.ScopeOrg, "tracker", e.srv(), ana)
			require.Error(t, err)
			assert.Equal(t, c.kind, KindOf(err))
			assert.Equal(t, Message(want), Message(err), "Connect is refused in doctor's words")
			assert.Contains(t, Message(err), c.words)
			assert.NotContains(t, Message(err), secret)
			assert.Empty(t, e.fake.Seen(), "no request left, discovery included")
			_, err = e.st.GetMCPLogin(context.Background(), store.ScopeOrg, "tracker")
			assert.ErrorIs(t, err, store.ErrNotFound, "nothing is written")

			creds["tracker-app"] = config.NamedCredential{Type: config.CredentialOAuthClient, ClientID: "kojo-app", Value: secret,
				Hosts: []string{host}, TokenHosts: []string{host}}
			e.begin(t)
			assert.Positive(t, e.fake.Requests().Discovery, "with the client right, Connect reads the metadata")
		})
	}
}

// connect is a whole sign-in that succeeds.
func (e *connectEnv) connect(t *testing.T) {
	t.Helper()
	s := e.begin(t)
	require.Equal(t, Finished{Scope: store.ScopeOrg, Server: "tracker", Result: ResultConnected}, e.finish(s, e.approve(t, s), ana))
}

func (e *connectEnv) row(t *testing.T) *store.MCPLogin {
	t.Helper()
	l, err := e.st.GetMCPLogin(context.Background(), store.ScopeOrg, "tracker")
	require.NoError(t, err)
	return l
}

// sealed opens a row's sealed part.
func (e *connectEnv) sealed(t *testing.T, l *store.MCPLogin) sealedLogin {
	t.Helper()
	var s sealedLogin
	require.NoError(t, e.r.openJSON(l.Sealed, loginAAD(l), l.KeyID, &s))
	return s
}

// noSecretIn checks that no secret the fake issued or was given is in text.
func (e *connectEnv) noSecretIn(t *testing.T, what string, text []byte) {
	t.Helper()
	for _, tok := range e.fake.Tokens() {
		assert.False(t, bytes.Contains(text, []byte(tok)), "%s holds a secret the fake issued", what)
	}
}

func TestConnect(t *testing.T) {
	ctx := context.Background()
	const ttl = 30 * time.Minute
	e := newConnect(t, mcplogintest.Options{Scopes: []string{"read", "offline_access"}, AccessTTL: ttl,
		IDToken: map[string]any{"preferred_username": mcplogintest.Account}}, config.MCPOAuth{}, Deps{})
	d, err := e.r.discover(ctx, "tracker", e.srv())
	require.NoError(t, err)
	require.Equal(t, []string{"read", "offline_access"}, d.Scopes)

	s := e.begin(t)
	assert.Equal(t, e.fake.Issuer, s.Issuer)
	assert.Equal(t, e.fake.AuthorizeHost, s.Host)
	au, err := url.Parse(s.AuthorizeURL)
	require.NoError(t, err)
	q := au.Query()
	assert.Equal(t, "code", q.Get("response_type"))
	assert.Equal(t, "S256", q.Get("code_challenge_method"))
	assert.NotEmpty(t, q.Get("code_challenge"))
	assert.Equal(t, e.srv().Resource(), q.Get("resource"))
	assert.Equal(t, "https://kojo.test/mcp/oauth/callback", q.Get("redirect_uri"))
	assert.Equal(t, strings.Join(d.Scopes, " "), q.Get("scope"))
	assert.NotEmpty(t, q.Get("state"))
	assert.NotContains(t, s.Cookie, q.Get("state"), "the cookie is sealed")

	f := e.finish(s, e.approve(t, s), ana)
	assert.Equal(t, Finished{Scope: store.ScopeOrg, Server: "tracker", Result: ResultConnected}, f)

	l := e.row(t)
	assert.Equal(t, store.MCPLoginConnected, l.Status)
	assert.Equal(t, e.srv().Resource(), l.Resource)
	assert.Equal(t, e.fake.Issuer, l.Issuer)
	assert.Equal(t, d.TokenEndpoint, l.TokenEndpoint)
	assert.Equal(t, d.RevocationEndpoint, l.RevocationEndpoint)
	assert.Equal(t, q.Get("client_id"), l.ClientID)
	assert.Equal(t, store.MCPRegDynamic, l.Registration)
	assert.Equal(t, []string{"read", "offline_access"}, l.Scopes, "the scopes the answer granted")
	assert.WithinDuration(t, e.clock.Now().Add(ttl), l.Expiry, 5*time.Second, "the expiry is on kōjō's clock")
	assert.True(t, l.Refreshable)
	assert.Equal(t, ana.Label, l.ConnectedBy)
	assert.Equal(t, e.clock.Now(), l.ConnectedAt)
	assert.Equal(t, mcplogintest.Account, l.Account)
	assert.Empty(t, l.LastFailure)
	assert.Equal(t, e.r.d.Keys.KeyID(), l.KeyID)
	require.NotEmpty(t, l.Sealed)
	e.noSecretIn(t, "the sealed part", l.Sealed)
	row, err := json.Marshal(l)
	require.NoError(t, err)
	e.noSecretIn(t, "the row", row)

	tokens := e.fake.Tokens()
	sl := e.sealed(t, l)
	assert.Contains(t, tokens, sl.AccessToken)
	assert.Contains(t, tokens, sl.RefreshToken)
	require.NotNil(t, sl.Client, "the dynamic registration is kept with the login")
	assert.Equal(t, l.ClientID, sl.Client.ClientID)

	audit, err := e.st.ListAudit(ctx, store.AuditFilter{Action: "mcp.login"})
	require.NoError(t, err)
	require.Len(t, audit, 1)
	assert.Equal(t, ana.Actor, audit[0].Actor)
	assert.Equal(t, "org/tracker", audit[0].Target)
	var detail map[string]any
	require.NoError(t, json.Unmarshal(audit[0].Detail, &detail))
	assert.Equal(t, map[string]any{"scope": "org", "server": "tracker", "issuer": e.fake.Issuer,
		"scopes": []any{"read", "offline_access"}}, detail)
	e.noSecretIn(t, "the audit entry", audit[0].Detail)
	e.noSecretIn(t, "the log", e.log.Bytes())

	t.Run("without a scope in the answer, the scopes asked for", func(t *testing.T) {
		e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{Scopes: []string{"tickets"}}, Deps{})
		s := e.begin(t)
		q := e.approve(t, s)
		e.fake.Fail("token", http.StatusOK, nil, `{"access_token":"at-without-scope-0123","token_type":"bearer","expires_in":60}`, 1)
		require.Equal(t, ResultConnected, e.finish(s, q, ana).Result)
		l := e.row(t)
		assert.Equal(t, []string{"tickets"}, l.Scopes)
		assert.False(t, l.Refreshable, "no refresh token came")
		assert.Empty(t, l.Account, "no ID token came")
		assert.Equal(t, "at-without-scope-0123", e.sealed(t, l).AccessToken)
	})
}

func TestConnectPublicURLWithTrailingSlash(t *testing.T) {
	e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{PublicURL: "https://kojo.test/"})
	s := e.begin(t)
	au, err := url.Parse(s.AuthorizeURL)
	require.NoError(t, err)
	assert.Equal(t, "https://kojo.test/mcp/oauth/callback", au.Query().Get("redirect_uri"))
	assert.Equal(t, ResultConnected, e.finish(s, e.approve(t, s), ana).Result)
}

func TestConnectStoresTheRegistrationBeforeTheRedirect(t *testing.T) {
	e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	s := e.begin(t)
	l := e.row(t)
	assert.Equal(t, store.MCPLoginRegistered, l.Status)
	assert.Equal(t, store.MCPRegDynamic, l.Registration)
	assert.Equal(t, e.fake.Issuer, l.Issuer)
	assert.NotEmpty(t, l.ClientID)
	assert.NotEmpty(t, l.Pending)
	assert.Equal(t, e.r.d.Keys.KeyID(), l.PendingKeyID)
	assert.Empty(t, l.Sealed)
	e.noSecretIn(t, "the pending part", l.Pending)
	assert.Equal(t, 1, e.fake.Requests().Registration)

	again := e.begin(t)
	assert.Equal(t, 1, e.fake.Requests().Registration, "the second Begin reuses the registration")
	l2 := e.row(t)
	assert.Equal(t, l.ClientID, l2.ClientID)
	assert.NotEqual(t, l.Pending, l2.Pending, "the newest attempt is pending")
	assert.Equal(t, ResultState, e.finish(s, e.approve(t, s), ana).Result, "only the newest attempt finishes")
	assert.Equal(t, ResultConnected, e.finish(again, e.approve(t, again), ana).Result)
}

// sameLogin checks that a login is what it was but for its pending part.
func sameLogin(t *testing.T, before, after *store.MCPLogin, what string) {
	t.Helper()
	b, a := *before, *after
	b.Pending, b.PendingKeyID, b.UpdatedAt = nil, "", time.Time{}
	a.Pending, a.PendingKeyID, a.UpdatedAt = nil, "", time.Time{}
	assert.Equal(t, b, a, what)
}

func TestConnectAgainKeepsTheLoginUntilItSucceeds(t *testing.T) {
	e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	e.connect(t)
	before := e.row(t)
	tokens := e.sealed(t, before)

	s := e.begin(t)
	sameLogin(t, before, e.row(t), "after a second Begin")
	assert.NotEqual(t, before.Pending, e.row(t).Pending)

	cb, err := e.fake.Deny(context.Background(), s.AuthorizeURL)
	require.NoError(t, err)
	assert.Equal(t, ResultDenied, e.finish(s, cb.Query(), ana).Result)
	sameLogin(t, before, e.row(t), "after a denied callback")

	e.begin(t) // an attempt nobody finishes
	sameLogin(t, before, e.row(t), "after an attempt nobody finishes")

	s = e.begin(t)
	assert.Equal(t, ResultConnected, e.finish(s, e.approve(t, s), ana).Result)
	after := e.row(t)
	assert.Equal(t, store.MCPLoginConnected, after.Status)
	assert.NotEqual(t, before.Sealed, after.Sealed)
	assert.NotEqual(t, tokens.AccessToken, e.sealed(t, after).AccessToken)
	assert.Equal(t, 0, e.fake.Requests().Revocation, "the tokens a new sign-in replaces are not revoked")
}

func TestCallbackRefusals(t *testing.T) {
	ctx := context.Background()
	bob := Person{Subject: "sub-bob", Actor: "bob@acme.test", Label: "bob@acme.test"}
	approved := func(t *testing.T, e *connectEnv) (*Started, url.Values) {
		s := e.begin(t)
		return s, e.approve(t, s)
	}
	for _, tc := range []struct {
		name  string
		opts  mcplogintest.Options
		oauth config.MCPOAuth
		// prepare is what happens between Begin and the callback: it
		// returns the callback's cookie, its query and who brings it.
		prepare func(t *testing.T, e *connectEnv) (cookie string, q url.Values, who Person)
		want    string
		// exchanged is whether the callback reaches the token endpoint.
		exchanged bool
	}{
		{name: "the cookie of one flow with the query of another", want: ResultState,
			prepare: func(t *testing.T, e *connectEnv) (string, url.Values, Person) {
				s1 := e.begin(t)
				_, q2 := approved(t, e)
				return s1.Cookie, q2, ana
			}},
		{name: "the cookie of the newest flow with the query of an older one", want: ResultState,
			prepare: func(t *testing.T, e *connectEnv) (string, url.Values, Person) {
				_, q1 := approved(t, e)
				s2 := e.begin(t)
				return s2.Cookie, q1, ana
			}},
		{name: "the same cookie and query a second time", want: ResultState,
			prepare: func(t *testing.T, e *connectEnv) (string, url.Values, Person) {
				s, q := approved(t, e)
				require.Equal(t, ResultConnected, e.finish(s, q, ana).Result)
				return s.Cookie, q, ana
			}},
		{name: "a newer Begin, then the older callback", want: ResultState,
			prepare: func(t *testing.T, e *connectEnv) (string, url.Values, Person) {
				s, q := approved(t, e)
				e.begin(t)
				return s.Cookie, q, ana
			}},
		{name: "iss of another issuer", want: ResultIssuer,
			prepare: func(t *testing.T, e *connectEnv) (string, url.Values, Person) {
				s, q := approved(t, e)
				q.Set("iss", "https://auth.other.example")
				return s.Cookie, q, ana
			}},
		{name: "no iss when the metadata says it is sent", opts: mcplogintest.Options{SendsIss: true}, want: ResultIssuer,
			prepare: func(t *testing.T, e *connectEnv) (string, url.Values, Person) {
				s, q := approved(t, e)
				require.Equal(t, e.fake.Issuer, q.Get("iss"))
				q.Del("iss")
				return s.Cookie, q, ana
			}},
		{name: "a person with another subject", want: ResultOtherAdmin,
			prepare: func(t *testing.T, e *connectEnv) (string, url.Values, Person) {
				s, q := approved(t, e)
				return s.Cookie, q, bob
			}},
		{name: "no admin signed in", want: ResultOtherAdmin,
			prepare: func(t *testing.T, e *connectEnv) (string, url.Values, Person) {
				s, q := approved(t, e)
				return s.Cookie, q, Person{}
			}},
		{name: "eleven minutes later", want: ResultExpired,
			prepare: func(t *testing.T, e *connectEnv) (string, url.Values, Person) {
				s, q := approved(t, e)
				e.clock.Add(11 * time.Minute)
				return s.Cookie, q, ana
			}},
		{name: "no cookie", want: ResultExpired,
			prepare: func(t *testing.T, e *connectEnv) (string, url.Values, Person) {
				_, q := approved(t, e)
				return "", q, ana
			}},
		{name: "a cookie that does not open", want: ResultExpired,
			prepare: func(t *testing.T, e *connectEnv) (string, url.Values, Person) {
				s, q := approved(t, e)
				return s.Cookie[:len(s.Cookie)-2] + "AA", q, ana
			}},
		{name: "error=access_denied", want: ResultDenied,
			prepare: func(t *testing.T, e *connectEnv) (string, url.Values, Person) {
				s := e.begin(t)
				cb, err := e.fake.Deny(ctx, s.AuthorizeURL)
				require.NoError(t, err)
				require.Equal(t, "access_denied", cb.Query().Get("error"))
				return s.Cookie, cb.Query(), ana
			}},
		{name: "url edited", want: ResultReplaced,
			prepare: func(t *testing.T, e *connectEnv) (string, url.Values, Person) {
				s, q := approved(t, e)
				e.setEntry(oauthEntry(e.fake.URL+"/v2", config.MCPOAuth{}))
				return s.Cookie, q, ana
			}},
		{name: "entry removed", want: ResultReplaced,
			prepare: func(t *testing.T, e *connectEnv) (string, url.Values, Person) {
				s, q := approved(t, e)
				e.mu.Lock()
				delete(e.entries, "org/tracker")
				e.mu.Unlock()
				return s.Cookie, q, ana
			}},
		{name: "the entry's issuer changed", want: ResultReplaced,
			prepare: func(t *testing.T, e *connectEnv) (string, url.Values, Person) {
				s, q := approved(t, e)
				e.setEntry(oauthEntry(e.fake.URL, config.MCPOAuth{Issuer: "https://auth.other.example"}))
				return s.Cookie, q, ana
			}},
		{name: "the entry's client_id changed", want: ResultReplaced,
			prepare: func(t *testing.T, e *connectEnv) (string, url.Values, Person) {
				s, q := approved(t, e)
				e.setEntry(oauthEntry(e.fake.URL, config.MCPOAuth{ClientID: "someone-else"}))
				return s.Cookie, q, ana
			}},
		{name: "the token endpoint answering 500", want: ResultExchange, exchanged: true,
			prepare: func(t *testing.T, e *connectEnv) (string, url.Values, Person) {
				s, q := approved(t, e)
				e.fake.Fail("token", http.StatusInternalServerError, nil, `{"error":"server_error"}`, 1)
				return s.Cookie, q, ana
			}},
		{name: "a token_type of mac", want: ResultExchange, exchanged: true,
			prepare: func(t *testing.T, e *connectEnv) (string, url.Values, Person) {
				s, q := approved(t, e)
				e.fake.Fail("token", http.StatusOK, nil, `{"access_token":"mac-access-0123456789","token_type":"mac","expires_in":3600}`, 1)
				return s.Cookie, q, ana
			}},
		{name: "an access token of 7 bytes", want: ResultExchange, exchanged: true,
			prepare: func(t *testing.T, e *connectEnv) (string, url.Values, Person) {
				s, q := approved(t, e)
				e.fake.Fail("token", http.StatusOK, nil, `{"access_token":"1234567","token_type":"Bearer","expires_in":3600}`, 1)
				return s.Cookie, q, ana
			}},
	} {
		for _, inUse := range []bool{false, true} {
			name := tc.name + ", first sign-in"
			if inUse {
				name = tc.name + ", a login in use"
			}
			t.Run(name, func(t *testing.T) {
				e := newConnect(t, tc.opts, tc.oauth, Deps{})
				if inUse {
					e.connect(t)
				}
				cookie, q, who := tc.prepare(t, e)
				before := e.row(t)
				tokens := e.fake.Requests().Token
				if !inUse && tc.name != "the same cookie and query a second time" {
					require.Zero(t, tokens)
				}

				f := e.r.Finish(ctx, cookie, q, who, e.entry)
				assert.Equal(t, tc.want, f.Result)
				if cookie == "" || tc.name == "a cookie that does not open" {
					assert.Equal(t, Finished{Result: ResultExpired}, f)
				} else {
					assert.Equal(t, store.ScopeOrg, f.Scope)
					assert.Equal(t, "tracker", f.Server)
				}
				after := e.row(t)
				assert.Equal(t, before.Status, after.Status)
				assert.Equal(t, before.Sealed, after.Sealed)
				assert.Equal(t, before.KeyID, after.KeyID)
				if tc.exchanged {
					assert.Equal(t, tokens+1, e.fake.Requests().Token)
				} else {
					assert.Equal(t, tokens, e.fake.Requests().Token, "refused before the exchange")
				}
				e.noSecretIn(t, "the log", e.log.Bytes())
				assert.NotContains(t, e.log.String(), "mac-access-0123456789")
			})
		}
	}
}

func TestTokenEndpointErrorBodyIsNotReported(t *testing.T) {
	for _, tc := range []struct {
		name   string
		header http.Header
		body   string
		code   string
	}{
		{name: "an OAuth error with a description", body: `{"error":"invalid_request","error_description":"MARKER-7f3a the code was bad"}`, code: "invalid_request"},
		{name: "a body that is not JSON", header: http.Header{"Content-Type": {"text/html"}}, body: "<html><p>MARKER-7f3a</p></html>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
			s := e.begin(t)
			q := e.approve(t, s)
			e.fake.Fail("token", http.StatusBadRequest, tc.header, tc.body, 1)
			f := e.finish(s, q, ana)
			assert.Equal(t, ResultExchange, f.Result)
			assert.NotContains(t, fmt.Sprint(f), "MARKER")
			row, err := json.Marshal(e.row(t))
			require.NoError(t, err)
			assert.NotContains(t, string(row), "MARKER")
			assert.NotContains(t, e.log.String(), "MARKER")
			assert.Contains(t, e.log.String(), "status=400")
			if tc.code != "" {
				assert.Contains(t, e.log.String(), "it answered HTTP 400 ("+tc.code+")")
			}
		})
	}
}

// TestFlowCookieStaysUnder3800Bytes signs in to a server whose address,
// issuer and client ID are as long as kōjō takes them, in a repository
// scope of 200 bytes, at an authorization server of the test's own.
func TestFlowCookieStaysUnder3800Bytes(t *testing.T) {
	var base, issuer string
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch p := r.URL.Path; {
		case strings.HasPrefix(p, "/.well-known/oauth-authorization-server/"), strings.HasPrefix(p, "/.well-known/openid-configuration/"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer": issuer, "authorization_endpoint": base + "/authorize", "token_endpoint": base + "/token",
				"response_types_supported": []string{"code"}, "code_challenge_methods_supported": []string{"S256"},
			})
		case strings.HasPrefix(p, "/mcp/"):
			w.Header().Set("WWW-Authenticate", "Bearer")
			w.WriteHeader(http.StatusUnauthorized)
		default:
			http.NotFound(w, r)
		}
	}))
	ts.StartTLS()
	t.Cleanup(ts.Close)
	base = ts.URL
	issuer = base + "/" + strings.Repeat("i", maxFlowValue-len(base)-1)
	resource := base + "/mcp/" + strings.Repeat("r", maxFlowValue-len(base)-len("/mcp/"))
	require.Len(t, issuer, maxFlowValue)
	require.Len(t, resource, maxFlowValue)
	scope := "repo:forgejo/acme/" + strings.Repeat("a", 200-len("repo:forgejo/acme/"))
	name := strings.Repeat("s", 20)

	pool := x509.NewCertPool()
	pool.AddCert(ts.Certificate())
	r, _ := testResolver(Deps{Store: memory.New(), Keys: testKeys(t), PublicURL: publicURL,
		PrivateHosts: []string{"127.0.0.1"}, TLSConfig: &tls.Config{RootCAs: pool}})
	entry := func(clientID string) config.MCPServer {
		return oauthEntry(resource, config.MCPOAuth{Issuer: issuer, ClientID: clientID})
	}

	s, err := r.Begin(context.Background(), scope, name, entry(strings.Repeat("c", maxFlowValue)), ana)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(s.Cookie), 3800)
	t.Logf("the flow cookie is %d bytes", len(s.Cookie))
	f, ok := r.openFlow(s.Cookie)
	require.True(t, ok)
	assert.Equal(t, resource, f.Resource)
	assert.Equal(t, issuer, f.Issuer)
	assert.Equal(t, scope, f.Scope)

	_, err = r.Begin(context.Background(), scope, name, entry(strings.Repeat("c", maxFlowValue+1)), ana)
	require.Error(t, err)
	assert.Equal(t, Refused, KindOf(err))
	assert.Contains(t, err.Error(), "client ID")
	assert.Contains(t, err.Error(), "513 bytes")
}

func TestBeginWithoutAKey(t *testing.T) {
	fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
	r, _ := tlsResolver(fake, Deps{Store: memory.New()})
	_, err := r.Begin(context.Background(), store.ScopeOrg, "tracker", oauthEntry(fake.URL, config.MCPOAuth{}), ana)
	require.Error(t, err)
	assert.Equal(t, NoKey, KindOf(err))
	assert.Contains(t, err.Error(), "secrets.key")
	assert.Equal(t, mcplogintest.Counts{}, fake.Requests(), "nothing is asked without a key")

	f := r.Finish(context.Background(), "k.x", url.Values{"code": {"c"}, "state": {"s"}}, ana,
		func(string, string) (config.MCPServer, bool) { return config.MCPServer{}, false })
	assert.Equal(t, Finished{Result: ResultNoKey}, f)
}

func TestBeginForAStaticServer(t *testing.T) {
	fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
	r, _ := tlsResolver(fake, Deps{Store: memory.New(), Keys: testKeys(t)})
	for name, srv := range map[string]config.MCPServer{
		"a credential": {URL: fake.URL, Credential: "docs-key", Tools: []string{"*"}},
		"no login":     {URL: fake.URL, Tools: []string{"*"}},
		"a command":    {Command: []string{"npx", "srv"}, Tools: []string{"*"}},
	} {
		_, err := r.Begin(context.Background(), store.ScopeOrg, "tracker", srv, ana)
		require.Error(t, err, name)
		assert.Equal(t, Refused, KindOf(err), name)
		assert.Contains(t, err.Error(), "nothing to connect", name)
	}
	assert.Equal(t, mcplogintest.Counts{}, fake.Requests())
}

func TestBeginForClientCredentials(t *testing.T) {
	fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
	r, _ := tlsResolver(fake, Deps{Store: memory.New(), Keys: testKeys(t)})
	_, err := r.Begin(context.Background(), store.ScopeOrg, "tracker",
		oauthEntry(fake.URL, config.MCPOAuth{Grant: config.GrantClientCredentials, Client: "crm-app"}), ana)
	require.Error(t, err)
	assert.Equal(t, Refused, KindOf(err))
	assert.Contains(t, err.Error(), "nothing to connect")
	assert.Equal(t, mcplogintest.Counts{}, fake.Requests())
}
