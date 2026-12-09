package mcplogin

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcpclient"
	"github.com/xavidop/kojo/internal/mcplogin/mcplogintest"
	"github.com/xavidop/kojo/internal/secrets"
	"github.com/xavidop/kojo/internal/store"
)

// refreshes records what Deps.OnRefresh is told, as "<server> <outcome>".
type refreshes struct {
	mu  sync.Mutex
	got []string
}

func (r *refreshes) record(server, outcome string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, server+" "+outcome)
}

func (r *refreshes) list() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.got)
}

// newRefresh is a connectEnv whose OnRefresh is recorded, with the org's
// tracker connected.
func newRefresh(t *testing.T, o mcplogintest.Options, oauth config.MCPOAuth, d Deps) (*connectEnv, *refreshes) {
	t.Helper()
	rec := &refreshes{}
	d.OnRefresh = rec.record
	e := newConnect(t, o, oauth, d)
	e.connect(t)
	return e, rec
}

// dialOptions are a session's options for the https fake.
func (e *connectEnv) dialOptions() mcpclient.Options {
	return mcpclient.Options{PrivateHosts: []string{"127.0.0.1"}, TLSConfig: e.fake.TLSConfig(), Timeout: 10 * time.Second}
}

// dial resolves the org's tracker and connects to it, as a session does.
// It is safe to call from several goroutines.
func (e *connectEnv) dial(ctx context.Context, t *testing.T) (*mcpclient.Client, *Login, error) {
	t.Helper()
	l, err := e.r.Server(ctx, store.ScopeOrg, "tracker", e.srv())
	if err != nil {
		return nil, nil, err
	}
	c, err := mcpclient.DialURL(ctx, e.srv().URL, l.Apply(e.dialOptions()))
	if err != nil {
		return nil, l, err
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, l, nil
}

// works dials and lists the fake's tools.
func (e *connectEnv) works(t *testing.T, what string) (*mcpclient.Client, *Login) {
	t.Helper()
	c, l, err := e.dial(context.Background(), t)
	require.NoError(t, err, what)
	tools, err := c.Tools(context.Background())
	require.NoError(t, err, what)
	var names []string
	for _, tl := range tools {
		names = append(names, tl.Name)
	}
	slices.Sort(names)
	assert.Equal(t, []string{"echo", "whoami"}, names, what)
	return c, l
}

// whoami calls the fake's whoami tool on c.
func whoami(t *testing.T, c *mcpclient.Client) {
	t.Helper()
	res, err := c.Call(context.Background(), "whoami", nil)
	require.NoError(t, err)
	require.False(t, res.IsError)
	assert.Equal(t, mcplogintest.Account, res.Text)
}

// bearers are the tokens the MCP requests from the nth on carried, each
// once, in order.
func (e *connectEnv) bearers(from int) []string {
	var out []string
	for _, r := range e.fake.Seen()[from:] {
		if r.Endpoint != "mcp" {
			continue
		}
		tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !slices.Contains(out, tok) {
			out = append(out, tok)
		}
	}
	return out
}

// refreshRequests are the refresh requests from the nth request on.
func (e *connectEnv) refreshRequests(from int) []mcplogintest.Request {
	var out []mcplogintest.Request
	for _, r := range e.fake.Seen()[from:] {
		if r.Endpoint == "token" && r.Form.Get("grant_type") == "refresh_token" {
			out = append(out, r)
		}
	}
	return out
}

// lostEntries are the audit log's mcp.login.lost entries.
func (e *connectEnv) lostEntries(t *testing.T) []store.AuditEntry {
	t.Helper()
	entries, err := e.st.ListAudit(context.Background(), store.AuditFilter{Action: "mcp.login.lost"})
	require.NoError(t, err)
	return entries
}

// setRow changes the stored login as a test needs it, outside any flow.
func (e *connectEnv) setRow(t *testing.T, fn func(*store.MCPLogin)) {
	t.Helper()
	_, err := e.st.Store.UpdateMCPLogin(context.Background(), store.ScopeOrg, "tracker", func(l *store.MCPLogin) error {
		fn(l)
		return nil
	})
	require.NoError(t, err)
}

// pastExpiry moves kōjō's clock a minute past the stored token's expiry.
// The fake's own clock does not move: the token still works there.
func (e *connectEnv) pastExpiry(t *testing.T) {
	t.Helper()
	e.clock.Add(e.row(t).Expiry.Sub(e.clock.Now()) + time.Minute)
}

// A connected login is used as it is stored: nothing is discovered and no
// token is asked for at a dial, and every request carries the stored token.
func TestDialUsesTheStoredToken(t *testing.T) {
	e, rec := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	token := e.sealed(t, e.row(t)).AccessToken
	before, from := e.fake.Requests(), len(e.fake.Seen())

	c, l := e.works(t, "the dial")
	whoami(t, c)
	assert.Equal(t, "oauth", l.Kind)
	after := e.fake.Requests()
	assert.Equal(t, before.Discovery, after.Discovery, "nothing is discovered at a dial")
	assert.Equal(t, before.Token, after.Token, "no token is asked for")
	assert.Equal(t, before.Unauthorized, after.Unauthorized)
	assert.Equal(t, []string{token}, e.bearers(from), "every request carried the stored token")
	assert.Empty(t, rec.list(), "nothing was refreshed")

	again, err := e.r.Server(context.Background(), store.ScopeOrg, "tracker", e.srv())
	require.NoError(t, err)
	assert.NotSame(t, l, again, "each call gives a login of its own")
}

// What Task 11 could check on the row only: while an admin connects again,
// the server keeps working with the login it has, until a sign-in
// finishes.
func TestConnectAgainKeepsTheServerWorking(t *testing.T) {
	e, _ := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	first := e.sealed(t, e.row(t)).AccessToken
	usesToken := func(what, token string) {
		t.Helper()
		from := len(e.fake.Seen())
		c, _ := e.works(t, what)
		whoami(t, c)
		assert.Equal(t, []string{token}, e.bearers(from), what)
	}

	s := e.begin(t)
	usesToken("after a second Begin", first)
	cb, err := e.fake.Deny(context.Background(), s.AuthorizeURL)
	require.NoError(t, err)
	require.Equal(t, ResultDenied, e.finish(s, cb.Query(), ana).Result)
	usesToken("after a denied callback", first)
	e.begin(t)
	usesToken("after an attempt nobody finishes", first)

	s = e.begin(t)
	require.Equal(t, ResultConnected, e.finish(s, e.approve(t, s), ana).Result)
	second := e.sealed(t, e.row(t)).AccessToken
	require.NotEqual(t, first, second)
	usesToken("after a sign-in that finished", second)
}

func TestMatch(t *testing.T) {
	creds := map[string]config.NamedCredential{
		"tracker-app": {Type: config.CredentialOAuthClient, ClientID: "app-id", Value: clientSecret, TokenHosts: []string{"auth.example"}, Hosts: []string{"mcp.example"}},
		"other-app":   {Type: config.CredentialOAuthClient, ClientID: "app-2", Value: clientSecret, TokenHosts: []string{"auth.example"}, Hosts: []string{"mcp.example"}},
		"wiki-key":    {Value: "wiki-key-0123456789", Hosts: []string{"mcp.example"}},
	}
	r, _ := testResolver(Deps{Credentials: creds})
	const at = "https://mcp.example/mcp"
	row := func(reg, clientID string) store.MCPLogin {
		return store.MCPLogin{Resource: at, Issuer: "https://auth.example", ClientID: clientID, Registration: reg}
	}
	dynamic := row(store.MCPRegDynamic, "dyn-1")
	manual := row(store.MCPRegManual, "hand-1")
	client := row(store.MCPRegClient, "app-id")
	document := row(store.MCPRegDocument, "https://kojo.test/mcp/oauth/client")
	entry := oauthEntry
	for _, tc := range []struct {
		name   string
		row    store.MCPLogin
		srv    config.MCPServer
		reason string
	}{
		{"the same server", dynamic, entry(at, config.MCPOAuth{}), ""},
		{"a changed query alone", dynamic, entry(at+"?tenant=acme", config.MCPOAuth{}), ""},
		{"a fragment", dynamic, entry(at+"#tools", config.MCPOAuth{}), ""},
		{"the issuer named", dynamic, entry(at, config.MCPOAuth{Issuer: "https://auth.example"}), ""},
		{"the issuer named with a trailing slash", dynamic, entry(at, config.MCPOAuth{Issuer: "https://auth.example/"}), ""},
		{"dynamic named", dynamic, entry(at, config.MCPOAuth{Registration: config.RegistrationDynamic}), ""},
		{"other scopes asked for", dynamic, entry(at, config.MCPOAuth{Scopes: []string{"write"}}), ""},

		{"a credential instead", dynamic, config.MCPServer{URL: at, Credential: "wiki-key"}, reasonNotOAuth},
		{"client credentials instead", dynamic, entry(at, config.MCPOAuth{Grant: config.GrantClientCredentials, Client: "tracker-app"}), reasonNotOAuth},
		{"a command server", dynamic, config.MCPServer{Command: []string{"tracker-mcp"}}, reasonNotOAuth},

		{"another host", dynamic, entry("https://mcp.other.example/mcp", config.MCPOAuth{}), reasonAddress},
		{"another path", dynamic, entry("https://mcp.example/v2/mcp", config.MCPOAuth{}), reasonAddress},
		{"another scheme", dynamic, entry("http://mcp.example/mcp", config.MCPOAuth{}), reasonAddress},
		{"another port", dynamic, entry("https://mcp.example:8443/mcp", config.MCPOAuth{}), reasonAddress},

		{"another issuer", dynamic, entry(at, config.MCPOAuth{Issuer: "https://auth.other.example"}), reasonClient},
		{"a client_id named for a dynamic client", dynamic, entry(at, config.MCPOAuth{ClientID: "dyn-1"}), reasonClient},
		{"a client named for a dynamic client", dynamic, entry(at, config.MCPOAuth{Client: "tracker-app"}), reasonClient},
		{"document named for a dynamic client", dynamic, entry(at, config.MCPOAuth{Registration: config.RegistrationDocument}), reasonClient},

		{"by hand, the same client_id", manual, entry(at, config.MCPOAuth{ClientID: "hand-1"}), ""},
		{"by hand, another client_id", manual, entry(at, config.MCPOAuth{ClientID: "hand-2"}), reasonClient},
		{"by hand, client_id dropped", manual, entry(at, config.MCPOAuth{}), reasonClient},

		{"client, the same credential", client, entry(at, config.MCPOAuth{Client: "tracker-app"}), ""},
		{"client, a credential of another client", client, entry(at, config.MCPOAuth{Client: "other-app"}), reasonClient},
		{"client, a credential kojo.yaml does not hold", client, entry(at, config.MCPOAuth{Client: "gone-app"}), reasonClient},
		{"client, a credential of another type", client, entry(at, config.MCPOAuth{Client: "wiki-key"}), reasonClient},
		{"client, its client_id named instead", client, entry(at, config.MCPOAuth{ClientID: "app-id"}), reasonClient},
		{"client dropped", client, entry(at, config.MCPOAuth{}), reasonClient},

		{"document, nothing named", document, entry(at, config.MCPOAuth{}), ""},
		{"document named", document, entry(at, config.MCPOAuth{Registration: config.RegistrationDocument}), ""},
		{"document, dynamic named", document, entry(at, config.MCPOAuth{Registration: config.RegistrationDynamic}), reasonClient},
		{"document, a client named", document, entry(at, config.MCPOAuth{Client: "tracker-app"}), reasonClient},

		{"a registration kōjō does not know", row("other", "x"), entry(at, config.MCPOAuth{}), reasonClient},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason, ok := r.match(&tc.row, tc.srv)
			assert.Equal(t, tc.reason, reason)
			assert.Equal(t, tc.reason == "", ok)
		})
	}
}

// A stored login that the entry, as it is now, does not sign in with, or
// that is not connected, is not used: not connected, with nothing sent.
func TestALoginThatNoLongerMatchesIsNotUsed(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		entry func(u string) config.MCPServer
		row   func(*store.MCPLogin)
	}{
		{name: "the url's host edited", entry: func(u string) config.MCPServer {
			return oauthEntry(strings.Replace(u, "127.0.0.1", "localhost", 1), config.MCPOAuth{})
		}},
		{name: "the url's path edited", entry: func(u string) config.MCPServer { return oauthEntry(u+"/v2", config.MCPOAuth{}) }},
		{name: "another issuer", entry: func(u string) config.MCPServer {
			return oauthEntry(u, config.MCPOAuth{Issuer: "https://auth.other.example"})
		}},
		{name: "another client_id", entry: func(u string) config.MCPServer {
			return oauthEntry(u, config.MCPOAuth{ClientID: "another-client"})
		}},
		{name: "a client named where the row is document",
			entry: func(u string) config.MCPServer { return oauthEntry(u, config.MCPOAuth{Client: "tracker-app"}) },
			row:   func(l *store.MCPLogin) { l.Registration = store.MCPRegDocument }},
		{name: "a row registered by hand whose entry dropped client_id",
			row: func(l *store.MCPLogin) { l.Registration = store.MCPRegManual }},
		{name: "status registered", row: func(l *store.MCPLogin) { l.Status = store.MCPLoginRegistered }},
		{name: "status needs_login", row: func(l *store.MCPLogin) { l.Status = store.MCPLoginNeedsLogin }},
	} {
		// A login used by mistake would send its token while it is not
		// due, and be refreshed once it is.
		for _, due := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, due %t", tc.name, due), func(t *testing.T) {
				creds := map[string]config.NamedCredential{}
				e, rec := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{Credentials: creds})
				// The client an entry may name, for the server's host, so
				// that what refuses the login is the row, not kojo.yaml.
				host := hostOf(t, e.fake.URL)
				creds["tracker-app"] = config.NamedCredential{Type: config.CredentialOAuthClient, ClientID: "kojo-app",
					Value: "tracker-app-secret-0123456789", Hosts: []string{host}, TokenHosts: []string{host}}
				if due {
					e.pastExpiry(t)
				}
				if tc.entry != nil {
					e.setEntry(tc.entry(e.fake.URL))
				}
				if tc.row != nil {
					e.setRow(t, tc.row)
				}
				from := len(e.fake.Seen())
				_, _, err := e.dial(ctx, t)
				require.Error(t, err)
				assert.Equal(t, NotConnected, KindOf(err))
				assert.Equal(t, notConnected, err.Error())
				for _, r := range e.fake.Seen()[from:] {
					assert.Empty(t, r.Header.Get("Authorization"), "no request carries a token")
					assert.NotEqual(t, "token", r.Endpoint, "no token is asked for")
				}
				assert.Empty(t, rec.list())
			})
		}
	}

	t.Run("a changed query alone", func(t *testing.T) {
		e, _ := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
		e.setEntry(oauthEntry(e.fake.URL+"?tenant=acme", config.MCPOAuth{}))
		c, _ := e.works(t, "the login is used")
		whoami(t, c)
	})
}

// With less than a minute of the access token left, a dial refreshes it
// first, with the resource, and the refresh writes the sealed part, its
// key, the expiry and the status: a sign-in under way keeps its pending
// part byte for byte.
func TestRefreshBeforeExpiry(t *testing.T) {
	e, rec := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	e.begin(t) // a sign-in under way
	before := e.row(t)
	require.NotEmpty(t, before.Pending)
	old := e.sealed(t, before)
	e.clock.Add(before.Expiry.Sub(e.clock.Now()) - 30*time.Second)
	counts, from := e.fake.Requests(), len(e.fake.Seen())

	c, _ := e.works(t, "a dial with 30 seconds left")
	whoami(t, c)
	after := e.fake.Requests()
	assert.Equal(t, 1, after.Refresh-counts.Refresh, "the token is refreshed first")
	assert.Equal(t, 0, after.Unauthorized-counts.Unauthorized, "not after a 401")
	refreshes := e.refreshRequests(from)
	require.Len(t, refreshes, 1)
	form := refreshes[0].Form
	assert.Equal(t, "refresh_token", form.Get("grant_type"))
	assert.Equal(t, old.RefreshToken, form.Get("refresh_token"))
	assert.Equal(t, e.srv().Resource(), form.Get("resource"))
	assert.Equal(t, before.ClientID, form.Get("client_id"), "a public client names itself in the form")
	assert.Empty(t, refreshes[0].Header.Get("Authorization"), "and sends no Basic header")

	row := e.row(t)
	now := e.sealed(t, row)
	assert.NotEqual(t, old.AccessToken, now.AccessToken)
	assert.NotEqual(t, old.RefreshToken, now.RefreshToken, "the rotated refresh token is kept")
	assert.Equal(t, []string{now.AccessToken}, e.bearers(from), "every MCP request carried the new token")
	assert.WithinDuration(t, e.clock.Now().Add(time.Hour), row.Expiry, time.Second, "the expiry is on kōjō's clock")
	assert.Equal(t, store.MCPLoginConnected, row.Status)
	assert.Equal(t, e.r.d.Keys.KeyID(), row.KeyID)

	assert.Equal(t, before.Pending, row.Pending, "the pending part is left byte for byte")
	assert.Equal(t, before.PendingKeyID, row.PendingKeyID)
	kept := *row
	kept.Sealed, kept.KeyID, kept.Expiry, kept.Status, kept.UpdatedAt = before.Sealed, before.KeyID, before.Expiry, before.Status, before.UpdatedAt
	assert.Equal(t, *before, kept, "a refresh writes the sealed part, its key, the expiry and the status only")
	assert.Equal(t, []string{"tracker ok"}, rec.list())
	assert.Empty(t, e.lostEntries(t))
	e.noSecretIn(t, "the log", e.log.Bytes())
}

// Review Focus 1: a token that expires while a connection is open is
// refreshed before the connection's next request, with no 401 first.
func TestATokenThatExpiresDuringAConnectionIsRefreshed(t *testing.T) {
	e, rec := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	c, _ := e.works(t, "the dial")
	whoami(t, c)
	counts := e.fake.Requests()
	e.pastExpiry(t)
	whoami(t, c)
	after := e.fake.Requests()
	assert.Equal(t, 1, after.Refresh-counts.Refresh)
	assert.Equal(t, 0, after.Unauthorized-counts.Unauthorized)
	assert.Equal(t, []string{"tracker ok"}, rec.list())
}

// Review Focus 2: a refresh answer without refresh_token leaves the one
// that was sent, which keeps working.
func TestRefreshWithoutANewRefreshTokenKeepsTheOldOne(t *testing.T) {
	e, rec := newRefresh(t, mcplogintest.Options{KeepsRefreshToken: true}, config.MCPOAuth{}, Deps{})
	first := e.sealed(t, e.row(t)).RefreshToken
	require.NotEmpty(t, first)
	from := len(e.fake.Seen())
	for i := range 2 {
		e.pastExpiry(t)
		c, _ := e.works(t, fmt.Sprintf("dial %d", i+1))
		whoami(t, c)
		row := e.row(t)
		assert.Equal(t, first, e.sealed(t, row).RefreshToken, "the refresh token is kept")
		assert.True(t, row.Refreshable)
	}
	refreshes := e.refreshRequests(from)
	require.Len(t, refreshes, 2)
	for _, r := range refreshes {
		assert.Equal(t, first, r.Form.Get("refresh_token"))
	}
	assert.Equal(t, []string{"tracker ok", "tracker ok"}, rec.list())
}

// Twenty dials at once at a token that is due, or that the server
// refuses, send one refresh: the others take what it wrote to the row, and
// no refresh token is sent twice.
func TestTwentyDialsSendOneRefresh(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stale func(*connectEnv, *testing.T)
	}{
		{"at the expiry", func(e *connectEnv, t *testing.T) { e.pastExpiry(t) }},
		{"after a 401", func(e *connectEnv, _ *testing.T) { e.fake.ExpireAll() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, rec := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
			counts := e.fake.Requests()
			tc.stale(e, t)
			var (
				wg     sync.WaitGroup
				listed atomic.Int32
				mu     sync.Mutex
				errs   []error
			)
			for range 20 {
				wg.Go(func() {
					c, _, err := e.dial(context.Background(), t)
					if err == nil {
						var tools []mcpclient.Tool
						if tools, err = c.Tools(context.Background()); err == nil && len(tools) == 2 {
							listed.Add(1)
						}
					}
					if err != nil {
						mu.Lock()
						errs = append(errs, err)
						mu.Unlock()
					}
				})
			}
			wg.Wait()
			assert.Empty(t, errs)
			assert.EqualValues(t, 20, listed.Load(), "twenty tool listings")
			assert.Equal(t, 1, e.fake.Requests().Refresh-counts.Refresh, "one refresh")
			assert.False(t, e.fake.Revoked(), "no refresh token was sent twice")
			assert.Equal(t, []string{"tracker ok"}, rec.list())
		})
	}
}

// A 401 for a token whose stored expiry is still ahead refreshes it once,
// and the request is sent again with the new token.
func TestA401ForcesOneRefreshAndOneRetry(t *testing.T) {
	e, rec := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	c, _ := e.works(t, "the dial")
	require.False(t, e.r.due(e.row(t).Expiry, refreshMargin), "the stored expiry is still ahead")
	counts := e.fake.Requests()
	e.fake.ExpireAll()
	whoami(t, c)
	after := e.fake.Requests()
	assert.Equal(t, 1, after.Refresh-counts.Refresh)
	assert.Positive(t, after.Unauthorized-counts.Unauthorized)
	assert.Equal(t, []string{"tracker ok"}, rec.list())
}

// A 401 for the token a 401 renewed is the server's answer: one refresh,
// and the login stays connected.
func TestASecond401IsTheServersAnswer(t *testing.T) {
	e, rec := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	counts := e.fake.Requests()
	e.fake.Fail("mcp", http.StatusUnauthorized, http.Header{"WWW-Authenticate": {`Bearer error="invalid_token"`}}, "", 100)
	_, _, err := e.dial(context.Background(), t)
	var se *mcpclient.StatusError
	require.ErrorAs(t, err, &se)
	assert.Equal(t, http.StatusUnauthorized, se.Code)
	assert.Equal(t, 1, e.fake.Requests().Refresh-counts.Refresh, "one refresh")
	row := e.row(t)
	assert.Equal(t, store.MCPLoginConnected, row.Status)
	assert.Empty(t, row.LastFailure)
	assert.Equal(t, []string{"tracker ok"}, rec.list())
	assert.Empty(t, e.lostEntries(t))
}

// A 401 is the server's answer only for a token a 401 renewed less than
// renewAgainAfter ago: once that has passed, a 401 for the renewed token
// renews it once more.
func TestA401AfterTheWindowRenewsAgain(t *testing.T) {
	e, rec := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	c, _ := e.works(t, "the dial")
	counts := e.fake.Requests()
	e.fake.ExpireAll()
	whoami(t, c)
	assert.Equal(t, 1, e.fake.Requests().Refresh-counts.Refresh)

	e.fake.ExpireAll()
	e.clock.Add(renewAgainAfter + time.Second)
	whoami(t, c)
	assert.Equal(t, 2, e.fake.Requests().Refresh-counts.Refresh, "one more refresh")
	assert.Equal(t, []string{"tracker ok", "tracker ok"}, rec.list())
	assert.Equal(t, store.MCPLoginConnected, e.row(t).Status)
}

// A refresh token the provider refuses (invalid_grant) makes the login
// needs_login, keeps no token, is audited and counted as lost, and the
// login is not used again.
func TestInvalidGrantNeedsLogin(t *testing.T) {
	ctx := context.Background()
	e, rec := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	e.fake.Fail("token", http.StatusBadRequest, nil, `{"error":"invalid_grant","error_description":"the grant is gone-0123"}`, 1)
	e.pastExpiry(t)
	counts := e.fake.Requests()

	_, _, err := e.dial(ctx, t)
	require.Error(t, err)
	assert.Equal(t, NotConnected, KindOf(err))
	assert.Equal(t, notConnected, Message(err))
	assert.Equal(t, 1, e.fake.Requests().Refresh-counts.Refresh)
	row := e.row(t)
	assert.Equal(t, store.MCPLoginNeedsLogin, row.Status)
	assert.Equal(t, "the provider refused the refresh token (invalid_grant)", row.LastFailure)
	assert.Nil(t, row.Sealed)
	assert.Empty(t, row.KeyID)
	assert.False(t, row.Refreshable)
	lost := e.lostEntries(t)
	require.Len(t, lost, 1)
	assert.Equal(t, "kojo", lost[0].Actor)
	assert.Equal(t, store.ScopeOrg+"/tracker", lost[0].Target)
	assert.JSONEq(t, `{"scope":"org","server":"tracker","reason":"the provider refused the refresh token (invalid_grant)"}`, string(lost[0].Detail))
	assert.Equal(t, []string{"tracker lost"}, rec.list())
	assert.NotContains(t, e.log.String(), "gone-0123", "the provider's words go nowhere")
	e.noSecretIn(t, "the log", e.log.Bytes())

	from := len(e.fake.Seen())
	_, err = e.r.Server(ctx, store.ScopeOrg, "tracker", e.srv())
	assert.Equal(t, NotConnected, KindOf(err))
	assert.Equal(t, notConnected, err.Error())
	assert.Len(t, e.fake.Seen(), from, "nothing is sent for a login that lost its grant")
}

// A refresh that may pass (503, 429, no answer in time) changes nothing:
// the dial fails with Upstream, and the next dial refreshes.
func TestATransientRefreshFailureChangesNothing(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func(*connectEnv)
	}{
		{"503", func(e *connectEnv) {
			e.fake.Fail("token", http.StatusServiceUnavailable, nil, `{"error":"temporarily_unavailable"}`, 1)
		}},
		{"429", func(e *connectEnv) {
			e.fake.Fail("token", http.StatusTooManyRequests, http.Header{"Retry-After": {"30"}}, "", 1)
		}},
		{"no answer in time", func(e *connectEnv) {
			e.r.timeout = 100 * time.Millisecond
			e.fake.Delay("token", 2*time.Second)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, rec := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
			e.pastExpiry(t)
			before := e.row(t)
			tc.fail(e)
			failing := e.fake.Requests()
			_, _, err := e.dial(context.Background(), t)
			require.Error(t, err)
			assert.Equal(t, Upstream, KindOf(err))
			assert.Equal(t, 1, e.fake.Requests().Refresh-failing.Refresh, "the dial asked once")
			assert.Equal(t, *before, *e.row(t), "nothing is written")
			assert.Equal(t, []string{"tracker failed"}, rec.list())
			assert.Empty(t, e.lostEntries(t))

			e.r.timeout = 5 * time.Second
			e.fake.Delay("token", 0)
			counts := e.fake.Requests()
			c, _ := e.works(t, "the next dial")
			whoami(t, c)
			assert.Equal(t, 1, e.fake.Requests().Refresh-counts.Refresh, "the next dial refreshes")
			assert.Equal(t, []string{"tracker failed", "tracker ok"}, rec.list())
		})
	}
}

// A renewal that failed is not asked again for the same token by the same
// dial for renewAgainAfter: the SDK's server/discover and initialize, both
// at a token that is due, ask and count it once.
func TestAFailedRenewalIsAskedOncePerCall(t *testing.T) {
	ctx := context.Background()
	e, rec := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	e.pastExpiry(t)
	e.fake.Fail("token", http.StatusServiceUnavailable, nil, "", 2)
	l, err := e.r.Server(ctx, store.ScopeOrg, "tracker", e.srv())
	require.NoError(t, err)
	a, ok := l.auth.(*storedAuth)
	require.True(t, ok)
	used := a.access
	counts := e.fake.Requests()

	_, first := a.renew(ctx, used)
	_, again := a.renew(ctx, used)
	assert.Equal(t, Upstream, KindOf(first))
	assert.Equal(t, first, again, "the same error")
	assert.Equal(t, 1, e.fake.Requests().Refresh-counts.Refresh, "asked once")

	e.clock.Add(renewAgainAfter)
	_, err = a.renew(ctx, used)
	assert.Equal(t, Upstream, KindOf(err))
	assert.Equal(t, 2, e.fake.Requests().Refresh-counts.Refresh, "asked again later")
	e.clock.Add(renewAgainAfter)
	token, err := a.renew(ctx, used)
	require.NoError(t, err, "the 503s are spent")
	assert.NotEqual(t, used, token)
	assert.Equal(t, 3, e.fake.Requests().Refresh-counts.Refresh)
	assert.Equal(t, []string{"tracker failed", "tracker failed", "tracker ok"}, rec.list())
}

// A refresh the provider refuses for another reason leaves the login
// connected, with the refusal as its last failure in fixed words.
func TestARefreshRefusedForAnotherReason(t *testing.T) {
	for _, tc := range []struct {
		name, body, failure string
		status              int
	}{
		{"invalid_client", `{"error":"invalid_client","error_description":"who are you-0123"}`,
			"refresh failed: the provider answered invalid_client", http.StatusUnauthorized},
		{"no error code", "", "refresh failed: the provider answered HTTP 400", http.StatusBadRequest},
		{"an error that is no code", `{"error":"Who are you-0123?"}`, "refresh failed: the provider answered HTTP 400", http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, rec := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
			e.pastExpiry(t)
			before := e.row(t)
			e.fake.Fail("token", tc.status, nil, tc.body, 1)
			_, _, err := e.dial(context.Background(), t)
			require.Error(t, err)
			assert.Equal(t, Upstream, KindOf(err))
			row := e.row(t)
			assert.Equal(t, store.MCPLoginConnected, row.Status)
			assert.Equal(t, tc.failure, row.LastFailure)
			assert.Equal(t, before.Sealed, row.Sealed, "the tokens are kept")
			assert.Equal(t, []string{"tracker failed"}, rec.list())
			assert.Empty(t, e.lostEntries(t))
			assert.NotContains(t, e.log.String(), "0123", "the provider's words go nowhere")

			e.begin(t) // a sign-in under way
			pending := e.row(t)
			c, _ := e.works(t, "the next dial refreshes")
			whoami(t, c)
			row = e.row(t)
			assert.Empty(t, row.LastFailure, "a refresh that succeeds clears the failure of a refresh")
			assert.Equal(t, pending.Pending, row.Pending, "the pending part is left byte for byte")
			assert.Equal(t, pending.PendingKeyID, row.PendingKeyID)
		})
	}
}

// A refresh that succeeds keeps a 403's note: a refresh grants no scope.
func TestARefreshKeepsAScopeNote(t *testing.T) {
	e, rec := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	c, _ := e.works(t, "the dial")
	e.fake.Fail("mcp", http.StatusForbidden, http.Header{"WWW-Authenticate": {`Bearer error="insufficient_scope", scope="write:issues"`}}, "", 1)
	_, err := c.Call(context.Background(), "whoami", nil)
	require.Error(t, err)
	const note = "the server asked for more scope: write:issues"
	require.Equal(t, note, e.row(t).LastFailure)

	e.pastExpiry(t)
	c, _ = e.works(t, "a dial that refreshes")
	whoami(t, c)
	assert.Equal(t, []string{"tracker ok"}, rec.list())
	assert.Equal(t, note, e.row(t).LastFailure)
}

// A 403 that asks for more scope fails the call and is the login's last
// failure, naming the scope when it is scope tokens.
func TestInsufficientScopeIsRecorded(t *testing.T) {
	for _, tc := range []struct{ name, challenge, failure string }{
		{"a scope", `Bearer error="insufficient_scope", scope="write:issues"`, "the server asked for more scope: write:issues"},
		{"a scope with a quote", `Bearer error="insufficient_scope", scope="write:\"issues\""`, "the server asked for more scope"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, rec := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
			c, _ := e.works(t, "the dial")
			counts := e.fake.Requests()
			e.fake.Fail("mcp", http.StatusForbidden, http.Header{"WWW-Authenticate": {tc.challenge}}, "", 1)
			_, err := c.Call(context.Background(), "whoami", nil)
			require.Error(t, err, "the call fails")
			row := e.row(t)
			assert.Equal(t, tc.failure, row.LastFailure)
			assert.Equal(t, store.MCPLoginConnected, row.Status)
			assert.Equal(t, counts.Refresh, e.fake.Requests().Refresh, "nobody is asked")
			assert.Empty(t, rec.list())
			// The SDK closes a connection after a 403; the login still works.
			c, _ = e.works(t, "a new dial")
			whoami(t, c)
		})
	}

	// What reaches Forbidden but not through net/http, which writes a line
	// break in a header as a space.
	for _, tc := range []struct {
		name       string
		challenges []string
		note       string
	}{
		{"two scopes", []string{`Bearer error="insufficient_scope", scope="read write:issues"`}, "the server asked for more scope: read write:issues"},
		{"a line break", []string{"Bearer error=\"insufficient_scope\", scope=\"write:\nissues\""}, "the server asked for more scope"},
		{"a quote", []string{`Bearer error="insufficient_scope", scope="write:\"issues\""`}, "the server asked for more scope"},
		{"no scope", []string{`Bearer error="insufficient_scope"`}, "the server asked for more scope"},
		{"two spaces", []string{`Bearer error="insufficient_scope", scope="read  write"`}, "the server asked for more scope"},
		{"a scope too long", []string{`Bearer error="insufficient_scope", scope="` + strings.Repeat("s", maxShownScope+1) + `"`}, "the server asked for more scope"},
		{"after another challenge", []string{`Basic realm="x"`, `Bearer error="insufficient_scope", scope="admin"`}, "the server asked for more scope: admin"},
		{"another error", []string{`Bearer error="invalid_token"`}, ""},
		{"Basic only", []string{`Basic realm="x"`}, ""},
		{"none", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			note, ok := scopeNote(tc.challenges)
			assert.Equal(t, tc.note, note)
			assert.Equal(t, tc.note != "", ok)
		})
	}
}

// A login without a refresh token is used until it expires; then it needs
// a sign-in, audited and counted as lost. A 401 before then is the
// server's answer.
func TestALoginWithoutARefreshToken(t *testing.T) {
	e, rec := newRefresh(t, mcplogintest.Options{NoRefreshToken: true}, config.MCPOAuth{}, Deps{})
	row := e.row(t)
	assert.False(t, row.Refreshable)
	assert.Empty(t, e.sealed(t, row).RefreshToken)
	c, _ := e.works(t, "while the token lasts")
	whoami(t, c)

	e.fake.ExpireAll()
	_, err := c.Call(context.Background(), "whoami", nil)
	var se *mcpclient.StatusError
	require.ErrorAs(t, err, &se, "a 401 before the expiry is the server's answer")
	assert.Equal(t, http.StatusUnauthorized, se.Code)
	sameLogin(t, row, e.row(t), "after a 401 with nothing to refresh with")
	assert.Empty(t, rec.list())

	e.pastExpiry(t)
	counts := e.fake.Requests()
	_, _, err = e.dial(context.Background(), t)
	require.Error(t, err)
	assert.Equal(t, NotConnected, KindOf(err))
	assert.Equal(t, notConnected, Message(err))
	assert.Equal(t, counts.Token, e.fake.Requests().Token, "nobody is asked")
	row = e.row(t)
	assert.Equal(t, store.MCPLoginNeedsLogin, row.Status)
	assert.Equal(t, "the sign-in expired and the provider gave no refresh token", row.LastFailure)
	assert.Nil(t, row.Sealed)
	lost := e.lostEntries(t)
	require.Len(t, lost, 1)
	assert.Equal(t, "kojo", lost[0].Actor)
	assert.Equal(t, store.ScopeOrg+"/tracker", lost[0].Target)
	assert.Contains(t, string(lost[0].Detail), "the sign-in expired and the provider gave no refresh token")
	assert.Equal(t, []string{"tracker lost"}, rec.list())
}

// A token without a refresh token is used as it is in its last minute: a
// dial uses it, and a 401 then is the server's answer, with the login
// kept. It is lost only once its expiry is reached.
func TestALoginWithoutARefreshTokenInItsLastMinute(t *testing.T) {
	ctx := context.Background()
	e, rec := newRefresh(t, mcplogintest.Options{NoRefreshToken: true}, config.MCPOAuth{}, Deps{})
	row := e.row(t)
	e.clock.Add(row.Expiry.Sub(e.clock.Now()) - 30*time.Second)
	counts := e.fake.Requests()
	c, _ := e.works(t, "a dial with 30 seconds left")
	whoami(t, c)
	sameLogin(t, row, e.row(t), "a token used in its last minute")
	assert.Empty(t, e.lostEntries(t))

	e.fake.ExpireAll()
	_, err := c.Call(ctx, "whoami", nil)
	var se *mcpclient.StatusError
	require.ErrorAs(t, err, &se, "a 401 in the last minute is the server's answer")
	assert.Equal(t, http.StatusUnauthorized, se.Code)
	sameLogin(t, row, e.row(t), "after a 401 in the last minute")
	assert.Empty(t, e.lostEntries(t))
	assert.Equal(t, counts.Token, e.fake.Requests().Token, "nobody is asked")
	assert.Empty(t, rec.list())

	e.clock.Add(30 * time.Second) // the expiry itself
	_, _, err = e.dial(ctx, t)
	require.Error(t, err)
	assert.Equal(t, NotConnected, KindOf(err))
	assert.Equal(t, store.MCPLoginNeedsLogin, e.row(t).Status)
	assert.Equal(t, lostExpired, e.row(t).LastFailure)
	assert.Len(t, e.lostEntries(t), 1)
	assert.Equal(t, []string{"tracker lost"}, rec.list())
	assert.Equal(t, counts.Token, e.fake.Requests().Token, "nobody is asked")
}

// A token stored without an expiry (an answer with no expires_in) is used
// however old it is, until a 401.
func TestATokenWithoutExpiryIsUsedUntilA401(t *testing.T) {
	e, rec := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	e.setRow(t, func(l *store.MCPLogin) { l.Expiry = time.Time{} })
	e.clock.Add(1000 * time.Hour)
	counts := e.fake.Requests()
	c, _ := e.works(t, "long after any expiry")
	whoami(t, c)
	assert.Equal(t, counts.Refresh, e.fake.Requests().Refresh, "a token without expiry is not refreshed for its age")

	e.fake.ExpireAll()
	whoami(t, c)
	assert.Equal(t, 1, e.fake.Requests().Refresh-counts.Refresh, "a 401 refreshes it")
	assert.Equal(t, []string{"tracker ok"}, rec.list())

	got, ok := e.r.tokenAnswer("application/json", []byte(`{"access_token":"tok-0123456789","token_type":"Bearer"}`))
	require.True(t, ok)
	assert.True(t, got.expiry.IsZero(), "an answer with no expires_in gives a token without expiry")
	got, ok = e.r.tokenAnswer("application/json", []byte(`{"access_token":"tok-0123456789","token_type":"Bearer","expires_in":0}`))
	require.True(t, ok)
	assert.True(t, got.expiry.IsZero(), "nor does an expires_in of 0")
}

// A row sealed under a previous key opens, is used as it is, and is
// sealed under the current key at its next refresh.
func TestARefreshReSealsUnderTheCurrentKey(t *testing.T) {
	e, rec := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	oldID := e.r.d.Keys.KeyID()
	k, err := secrets.New(strings.Repeat("t", 32), []string{strings.Repeat("s", 32)})
	require.NoError(t, err)
	require.NotEqual(t, oldID, k.KeyID())
	e.r.d.Keys = k

	counts := e.fake.Requests()
	c, _ := e.works(t, "a row sealed under the previous key")
	whoami(t, c)
	require.NoError(t, c.Close())
	assert.Equal(t, counts.Refresh, e.fake.Requests().Refresh)
	assert.Equal(t, oldID, e.row(t).KeyID, "a dial alone writes nothing")

	e.pastExpiry(t)
	c, _ = e.works(t, "a refresh")
	whoami(t, c)
	row := e.row(t)
	assert.Equal(t, k.KeyID(), row.KeyID)
	e.sealed(t, row)
	assert.Equal(t, []string{"tracker ok"}, rec.list())
}

// Without secrets.key, or with a row sealed under a key kojo.yaml does not
// list, the login is NoKey, with nothing sent and nothing changed.
func TestAStoredLoginWithoutItsKey(t *testing.T) {
	ctx := context.Background()
	e, rec := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	before := e.row(t)
	from := len(e.fake.Seen())

	k, err := secrets.New(strings.Repeat("t", 32), nil)
	require.NoError(t, err)
	e.r.d.Keys = k
	_, err = e.r.Server(ctx, store.ScopeOrg, "tracker", e.srv())
	assert.Equal(t, NoKey, KindOf(err))
	assert.Equal(t, "its login is sealed with a key kojo.yaml does not list: add it to secrets.previous_keys or connect again", err.Error())

	e.r.d.Keys = nil
	_, err = e.r.Server(ctx, store.ScopeOrg, "tracker", e.srv())
	assert.Equal(t, NoKey, KindOf(err))
	assert.Equal(t, "no secrets key: set secrets.key in kojo.yaml", err.Error())

	assert.Len(t, e.fake.Seen(), from, "nothing is sent")
	assert.Equal(t, *before, *e.row(t), "the login is kept for when the key is back")
	assert.Empty(t, rec.list())
}

// A login of an oauth_client is refreshed with the secret kojo.yaml holds
// now, as the client was registered (Basic here), and only where its
// token_hosts allow: a credential that no longer lists the token
// endpoint's host is refused before any request.
func TestAClientSecretIsCheckedAgainAtRefresh(t *testing.T) {
	const secret = "tracker-app-secret-0123456789"
	creds := map[string]config.NamedCredential{}
	rec := &refreshes{}
	e := newConnect(t, mcplogintest.Options{Clients: map[string]string{"kojo-app": secret}},
		config.MCPOAuth{Client: "tracker-app"}, Deps{Credentials: creds, OnRefresh: rec.record})
	host := hostOf(t, e.fake.URL)
	creds["tracker-app"] = config.NamedCredential{Type: config.CredentialOAuthClient, ClientID: "kojo-app", Value: secret,
		Hosts: []string{host}, TokenHosts: []string{host}}
	e.connect(t)
	row := e.row(t)
	require.Equal(t, store.MCPRegClient, row.Registration)
	require.Equal(t, oauth2.AuthStyleInHeader, e.sealed(t, row).AuthStyle)

	e.pastExpiry(t)
	from := len(e.fake.Seen())
	c, _ := e.works(t, "a refresh with the secret")
	whoami(t, c)
	require.NoError(t, c.Close())
	refreshes := e.refreshRequests(from)
	require.Len(t, refreshes, 1)
	user, pass, ok := (&http.Request{Header: refreshes[0].Header}).BasicAuth()
	require.True(t, ok, "the client authenticates as it was registered")
	assert.Equal(t, "kojo-app", user)
	assert.Equal(t, secret, pass)
	assert.Empty(t, refreshes[0].Form.Get("client_secret"))
	assert.Equal(t, e.srv().Resource(), refreshes[0].Form.Get("resource"))

	creds["tracker-app"] = config.NamedCredential{Type: config.CredentialOAuthClient, ClientID: "kojo-app", Value: secret,
		Hosts: []string{host}, TokenHosts: []string{"auth.other.example"}}
	e.pastExpiry(t)
	before := e.row(t)
	counts := e.fake.Requests()
	_, _, err := e.dial(context.Background(), t)
	require.Error(t, err)
	assert.Equal(t, Refused, KindOf(err))
	assert.Contains(t, Message(err), "token_hosts")
	assert.NotContains(t, Message(err), secret)
	assert.Equal(t, counts.Token, e.fake.Requests().Token, "the secret is not sent")
	assert.Equal(t, *before, *e.row(t), "nothing is written")
	assert.Equal(t, []string{"tracker ok"}, rec.list(), "a refusal of kōjō's own is not a refresh")
}

// A connected login whose client is a credential of kojo.yaml whose hosts
// no longer list the server's host is refused when a session or doctor
// resolves it, in the words doctor's Check gives, before the stored login
// is read: the token is not opened, and neither the MCP server nor the
// token endpoint gets a request, though the token has not expired.
func TestAStoredLoginWhoseClientNoLongerListsTheServerIsRefused(t *testing.T) {
	const secret = "tracker-app-secret-0123456789"
	creds := map[string]config.NamedCredential{}
	e := newConnect(t, mcplogintest.Options{Clients: map[string]string{"kojo-app": secret}},
		config.MCPOAuth{Client: "tracker-app"}, Deps{Credentials: creds})
	host := hostOf(t, e.fake.URL)
	client := func(hosts ...string) config.NamedCredential {
		return config.NamedCredential{Type: config.CredentialOAuthClient, ClientID: "kojo-app", Value: secret,
			Hosts: hosts, TokenHosts: []string{host}}
	}
	creds["tracker-app"] = client(host)
	e.connect(t)
	require.Equal(t, store.MCPRegClient, e.row(t).Registration)

	// The positive control: while the client lists the server's host, the
	// stored token goes to the server, and the fake's recorder counts it.
	from := len(e.fake.Seen())
	c, _ := e.works(t, "the client lists the server's host")
	whoami(t, c)
	require.NoError(t, c.Close())
	require.NotEmpty(t, e.bearers(from), "the server got the stored token")

	creds["tracker-app"] = client("mcp.other.example")
	want := e.r.Check("tracker", e.srv())
	require.Error(t, want)
	require.Equal(t, Refused, KindOf(want))
	before, seen := e.row(t), len(e.fake.Seen())
	var reads atomic.Int32
	e.st.setGet(func() { reads.Add(1) })

	l, err := e.r.Server(context.Background(), store.ScopeOrg, "tracker", e.srv())
	require.Error(t, err)
	assert.Nil(t, l)
	assert.Equal(t, Refused, KindOf(err))
	assert.Equal(t, Message(want), Message(err), "a session is refused in doctor's words")
	assert.Contains(t, Message(err), "credentials.tracker-app.hosts")
	assert.NotContains(t, Message(err), secret)
	_, _, err = e.dial(context.Background(), t)
	assert.Equal(t, Message(want), Message(err), "the session's dial stops there")
	assert.Zero(t, reads.Load(), "the stored login is not read")
	assert.Len(t, e.fake.Seen(), seen, "neither the server nor the token endpoint got a request")
	assert.Equal(t, *before, *e.row(t), "nothing is written")

	// The positive control of the count: with the server's host listed
	// again, the same call reads the stored login.
	creds["tracker-app"] = client(host)
	_, err = e.r.Server(context.Background(), store.ScopeOrg, "tracker", e.srv())
	require.NoError(t, err)
	assert.Positive(t, reads.Load(), "the count sees a read of the stored login")
	e.st.setGet(nil)
}

// A login's secrets are the tokens it was given before and after a
// refresh, so a text about the server shows none of them.
func TestLoginSecretsFollowARefresh(t *testing.T) {
	e, _ := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	first := e.sealed(t, e.row(t))
	c, l := e.works(t, "the dial")
	assert.ElementsMatch(t, []string{first.AccessToken, first.RefreshToken}, l.Secrets())
	e.pastExpiry(t)
	whoami(t, c)
	second := e.sealed(t, e.row(t))
	require.NotEqual(t, first.AccessToken, second.AccessToken)
	assert.ElementsMatch(t, []string{first.AccessToken, first.RefreshToken, second.AccessToken, second.RefreshToken}, l.Secrets())
}

// A caller that goes away during the token request does not stop the
// refresh: the row holds the new tokens, and the next dial uses them.
func TestACallerThatGoesAwayDuringARefreshKeepsItsTokens(t *testing.T) {
	e, rec := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	old := e.sealed(t, e.row(t)).AccessToken
	e.pastExpiry(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The token request is the resolver's only request here: its TLS
	// handshake is during it.
	e.r.d.TLSConfig.VerifyConnection = func(tls.ConnectionState) error {
		cancel()
		return nil
	}
	counts := e.fake.Requests()
	_, _, err := e.dial(ctx, t)
	require.Error(t, err, "the caller went away")
	e.r.d.TLSConfig.VerifyConnection = nil
	assert.Equal(t, 1, e.fake.Requests().Refresh-counts.Refresh)
	row := e.row(t)
	assert.Equal(t, store.MCPLoginConnected, row.Status)
	assert.NotEqual(t, old, e.sealed(t, row).AccessToken, "the row holds the new tokens")
	assert.Equal(t, []string{"tracker ok"}, rec.list())

	c, _ := e.works(t, "the next dial")
	whoami(t, c)
	assert.Equal(t, 1, e.fake.Requests().Refresh-counts.Refresh, "the next dial uses what was stored")
}

// A login deleted before its refresh holds the row is not made again, and
// nobody is asked: the dial is not connected, and a row that is gone did
// not lose its grant. (A delete issued while the refresh holds the row
// waits for it.)
func TestARefreshOfALoginDeletedMeanwhile(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		setup func(*connectEnv)
	}{
		{"a refresh that would succeed", nil},
		{"a refresh the provider would refuse with invalid_grant", func(e *connectEnv) {
			e.fake.Fail("token", http.StatusBadRequest, nil, `{"error":"invalid_grant"}`, 1)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, rec := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
			if tc.setup != nil {
				tc.setup(e)
			}
			e.pastExpiry(t)
			l, err := e.r.Server(ctx, store.ScopeOrg, "tracker", e.srv())
			require.NoError(t, err)
			e.st.setUpdate(onCall(1, func() {
				_, err := e.st.DeleteMCPLogin(context.Background(), store.ScopeOrg, "tracker")
				assert.NoError(t, err)
			}))
			counts := e.fake.Requests()
			_, err = mcpclient.DialURL(ctx, e.srv().URL, l.Apply(e.dialOptions()))
			require.Error(t, err)
			assert.Equal(t, NotConnected, KindOf(err))
			assert.Equal(t, notConnected, Message(err))
			_, err = e.st.Store.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
			assert.ErrorIs(t, err, store.ErrNotFound, "no row is made again")
			assert.Equal(t, counts.Token, e.fake.Requests().Token, "nobody is asked")
			assert.Empty(t, e.lostEntries(t), "a row that is gone did not lose its grant")
			assert.Empty(t, rec.list())
		})
	}
}

// A login that stopped being connected between the dial's read and its
// refresh (disconnected, or lost by another dial) is left as it is, and
// nobody is asked.
func TestARefreshOfALoginDisconnectedMeanwhile(t *testing.T) {
	ctx := context.Background()
	for _, status := range []string{store.MCPLoginRegistered, store.MCPLoginNeedsLogin} {
		t.Run(status, func(t *testing.T) {
			e, rec := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
			e.pastExpiry(t)
			l, err := e.r.Server(ctx, store.ScopeOrg, "tracker", e.srv())
			require.NoError(t, err)
			e.st.setUpdate(onCall(1, func() {
				_, err := e.st.Store.UpdateMCPLogin(context.Background(), store.ScopeOrg, "tracker", func(l *store.MCPLogin) error {
					l.Status = status
					return nil
				})
				assert.NoError(t, err)
			}))
			before := e.row(t)
			counts := e.fake.Requests()
			_, err = mcpclient.DialURL(ctx, e.srv().URL, l.Apply(e.dialOptions()))
			require.Error(t, err)
			assert.Equal(t, NotConnected, KindOf(err))
			after := e.row(t)
			assert.Equal(t, status, after.Status)
			after.Status = before.Status
			sameLogin(t, before, after, "nothing else is written")
			assert.Equal(t, counts.Token, e.fake.Requests().Token, "nobody is asked")
			assert.Empty(t, e.lostEntries(t))
			assert.Empty(t, rec.list())
		})
	}
}

// failingWrite is a store whose updates of a login fail at their write,
// after their function ran: a database that went away while a refresh
// held the row. With fails set, only that many writes fail; then runs
// after each failed write, once the row is let go.
type failingWrite struct {
	store.Store
	fails *atomic.Int32
	then  func()
}

var errDatabase = errors.New("the database went away")

func (f failingWrite) UpdateMCPLogin(ctx context.Context, scope, server string, fn func(*store.MCPLogin) error) (*store.MCPLogin, error) {
	if f.fails != nil && f.fails.Load() <= 0 {
		return f.Store.UpdateMCPLogin(ctx, scope, server, fn)
	}
	_, err := f.Store.UpdateMCPLogin(ctx, scope, server, func(l *store.MCPLogin) error {
		if err := fn(l); err != nil {
			return err
		}
		return errDatabase
	})
	if errors.Is(err, errDatabase) {
		if f.fails != nil {
			f.fails.Add(-1)
		}
		if f.then != nil {
			f.then()
		}
	}
	return nil, err
}

// failingOnce is a failingWrite whose first write fails, then runs then.
// landedOnce commits its first update of a login and answers it with an
// error, as a commit whose answer is lost does.
type landedOnce struct {
	store.Store
	done atomic.Bool
}

func (f *landedOnce) UpdateMCPLogin(ctx context.Context, scope, server string, fn func(*store.MCPLogin) error) (*store.MCPLogin, error) {
	l, err := f.Store.UpdateMCPLogin(ctx, scope, server, fn)
	if err == nil && f.done.CompareAndSwap(false, true) {
		return nil, errDatabase
	}
	return l, err
}

func failingOnce(st store.Store, then func()) failingWrite {
	fails := &atomic.Int32{}
	fails.Store(1)
	return failingWrite{Store: st, fails: fails, then: then}
}

// A refresh whose answer cannot be stored is written once more, inside the
// same bound, while the row still holds the tokens the refresh sent; nobody
// is asked again. When that write fails too, the dial fails with kōjō's
// own error (no Kind), counted as failed, and the row is as it was. With a
// provider that rotates refresh tokens the one the row holds was spent:
// the next refresh is refused, and the server needs connecting again. With
// one that keeps them, the next dial simply refreshes again.
func TestARefreshThatCannotBeStored(t *testing.T) {
	ctx := context.Background()
	t.Run("a write that fails once", func(t *testing.T) {
		e, rec := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
		e.pastExpiry(t)
		old := e.sealed(t, e.row(t))
		e.r.d.Store = failingOnce(e.st, nil)
		counts, from := e.fake.Requests(), len(e.fake.Seen())
		c, _ := e.works(t, "the second write stores the refresh")
		whoami(t, c)
		assert.Equal(t, 1, e.fake.Requests().Refresh-counts.Refresh, "nobody is asked again")
		row := e.row(t)
		now := e.sealed(t, row)
		assert.NotEqual(t, old.RefreshToken, now.RefreshToken, "the rotated refresh token is stored")
		assert.Equal(t, []string{now.AccessToken}, e.bearers(from))
		assert.Equal(t, store.MCPLoginConnected, row.Status)
		assert.Equal(t, []string{"tracker ok"}, rec.list())
		assert.NotContains(t, e.log.String(), "level=ERROR")
		e.noSecretIn(t, "the log", e.log.Bytes())

		e.r.d.Store = e.st
		e.pastExpiry(t)
		c, _ = e.works(t, "the stored refresh token refreshes")
		whoami(t, c)
		assert.Equal(t, []string{"tracker ok", "tracker ok"}, rec.list())
	})

	for _, tc := range []struct {
		name string
		o    mcplogintest.Options
		lost bool
	}{
		{"rotated refresh tokens", mcplogintest.Options{}, true},
		{"kept refresh tokens", mcplogintest.Options{KeepsRefreshToken: true}, false},
	} {
		t.Run("a write that fails twice, "+tc.name, func(t *testing.T) {
			e, rec := newRefresh(t, tc.o, config.MCPOAuth{}, Deps{})
			e.pastExpiry(t)
			before := e.row(t)
			e.r.d.Store = failingWrite{Store: e.st}
			counts := e.fake.Requests()
			_, _, err := e.dial(ctx, t)
			require.Error(t, err)
			assert.Equal(t, Kind(0), KindOf(err), "kōjō's own failure")
			assert.Equal(t, "kōjō could not refresh the login of the MCP server tracker: its database failed", Message(err))
			assert.Equal(t, 1, e.fake.Requests().Refresh-counts.Refresh, "nobody is asked again")
			assert.Equal(t, *before, *e.row(t), "nothing is written")
			assert.Equal(t, []string{"tracker failed"}, rec.list())
			assert.Contains(t, e.log.String(), "the provider may have replaced its refresh token")
			e.noSecretIn(t, "the log", e.log.Bytes())

			e.r.d.Store = e.st
			_, _, err = e.dial(ctx, t)
			if tc.lost {
				assert.Equal(t, NotConnected, KindOf(err))
				assert.Equal(t, store.MCPLoginNeedsLogin, e.row(t).Status)
				assert.Equal(t, []string{"tracker failed", "tracker lost"}, rec.list())
				return
			}
			require.NoError(t, err)
			assert.Equal(t, store.MCPLoginConnected, e.row(t).Status)
			assert.Equal(t, []string{"tracker failed", "tracker ok"}, rec.list())
		})
	}

	// A commit whose answer was lost: the row holds this refresh's tokens,
	// and the dial goes on with them.
	t.Run("a write that lands and answers an error", func(t *testing.T) {
		e, rec := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
		e.pastExpiry(t)
		e.r.d.Store = &landedOnce{Store: e.st}
		counts, from := e.fake.Requests(), len(e.fake.Seen())
		c, _ := e.works(t, "the row already holds the refresh")
		whoami(t, c)
		assert.Equal(t, 1, e.fake.Requests().Refresh-counts.Refresh, "nobody is asked again")
		now := e.sealed(t, e.row(t))
		assert.Equal(t, []string{now.AccessToken}, e.bearers(from))
		assert.Equal(t, []string{"tracker ok"}, rec.list())
	})

	t.Run("a write that fails once, the row deleted meanwhile", func(t *testing.T) {
		e, rec := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
		e.pastExpiry(t)
		var deleted error
		e.r.d.Store = failingOnce(e.st, func() { _, deleted = e.st.DeleteMCPLogin(ctx, store.ScopeOrg, "tracker") })
		counts := e.fake.Requests()
		_, _, err := e.dial(ctx, t)
		require.NoError(t, deleted)
		require.Error(t, err)
		assert.Equal(t, Kind(0), KindOf(err), "kōjō's own failure")
		assert.Equal(t, 1, e.fake.Requests().Refresh-counts.Refresh, "nobody is asked again")
		_, err = e.st.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
		assert.ErrorIs(t, err, store.ErrNotFound, "the row is not made again")
		assert.Equal(t, []string{"tracker failed"}, rec.list())
	})

	t.Run("a write that fails once, a newer login meanwhile", func(t *testing.T) {
		e, rec := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
		e.pastExpiry(t)
		var newer error
		var after *store.MCPLogin
		e.r.d.Store = failingOnce(e.st, func() {
			if newer = e.newerLogin(); newer == nil {
				after, newer = e.st.Store.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
			}
		})
		counts := e.fake.Requests()
		_, _, err := e.dial(ctx, t)
		require.NoError(t, newer)
		require.Error(t, err)
		assert.Equal(t, Kind(0), KindOf(err), "kōjō's own failure")
		assert.Equal(t, 1, e.fake.Requests().Refresh-counts.Refresh, "nobody is asked again")
		sameLogin(t, after, e.row(t), "the newer login is not overwritten")
		assert.Equal(t, "newer-access-0123456789", e.sealed(t, e.row(t)).AccessToken)
		assert.Equal(t, []string{"tracker failed"}, rec.list())
	})
}

// The refresh's request starts only when the bound leaves it its whole
// timeout and as much again for the write: a refresh that waited too long
// for the row asks nobody.
func TestARefreshThatWaitedTooLongAsksNobody(t *testing.T) {
	e, _ := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	e.pastExpiry(t)
	row := e.row(t)
	used := e.sealed(t, row).AccessToken
	ctx, cancel := context.WithTimeout(context.Background(), e.r.flowTimeout())
	defer cancel()
	counts := e.fake.Requests()
	var res renewal
	err := e.r.refreshRow(ctx, "tracker", e.srv(), row, used, &res)
	assert.ErrorIs(t, err, errNoWrite)
	assert.Equal(t, Upstream, KindOf(res.fail))
	assert.Empty(t, res.outcome, "nobody was asked")
	assert.Equal(t, counts.Token, e.fake.Requests().Token)
}

// A refresh whose bound ends while it waits for the row, held by another
// update, is the Upstream failure of a refresh that waited too long, logged
// as a warning: not a database that failed, and nobody is asked. The
// bound is the resolver's real-time deadline, so the test makes it short.
func TestARefreshThatWaitedTooLongForTheRow(t *testing.T) {
	e, rec := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	e.pastExpiry(t)
	held, release := make(chan struct{}), make(chan struct{})
	holder := make(chan error, 1)
	go func() {
		_, err := e.st.Store.UpdateMCPLogin(context.Background(), store.ScopeOrg, "tracker", func(*store.MCPLogin) error {
			close(held)
			<-release
			return errNoWrite
		})
		holder <- err
	}()
	<-held
	e.r.timeout = 20 * time.Millisecond // a bound of 60 ms
	counts := e.fake.Requests()
	_, _, err := e.dial(context.Background(), t)
	close(release)
	assert.ErrorIs(t, <-holder, errNoWrite)
	require.Error(t, err)
	assert.Equal(t, Upstream, KindOf(err))
	assert.Equal(t, "the login of the MCP server tracker was not refreshed: kōjō waited too long for the login's row or a database connection", Message(err))
	assert.Contains(t, e.log.String(), "level=WARN msg=\"mcp login: a refresh waited too long for the login's row or a database connection")
	assert.NotContains(t, e.log.String(), "level=ERROR")
	assert.Equal(t, counts.Token, e.fake.Requests().Token, "nobody is asked")
	assert.Empty(t, rec.list())
	assert.Equal(t, store.MCPLoginConnected, e.row(t).Status)
}

// failingRead is a store whose update of a login fails with err before
// its function runs.
type failingRead struct {
	store.Store
	err error
}

func (f failingRead) UpdateMCPLogin(context.Context, string, string, func(*store.MCPLogin) error) (*store.MCPLogin, error) {
	return nil, f.err
}

// A store that fails a refresh's update for another reason, its own
// deadline included, is the database that failed, logged as an error.
func TestARefreshWhoseStoreFails(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"an error", errDatabase},
		{"the store's own deadline", fmt.Errorf("the statement ran too long: %w", context.DeadlineExceeded)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, rec := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
			e.pastExpiry(t)
			e.r.d.Store = failingRead{e.st, tc.err}
			counts := e.fake.Requests()
			_, _, err := e.dial(context.Background(), t)
			require.Error(t, err)
			assert.Equal(t, Kind(0), KindOf(err), "kōjō's own failure")
			assert.Equal(t, "kōjō could not refresh the login of the MCP server tracker: its database failed", Message(err))
			assert.Contains(t, e.log.String(), "level=ERROR")
			assert.Equal(t, counts.Token, e.fake.Requests().Token, "nobody is asked")
			assert.Empty(t, rec.list())
		})
	}
}

// A 403 asking for more scope is noted only on the login it was about: a
// row deleted meanwhile is not made again, and a newer login's last
// failure is left as it is.
func TestAScopeNoteIsForTheLoginItWasAbout(t *testing.T) {
	ctx := context.Background()
	challenge := http.Header{"WWW-Authenticate": {`Bearer error="insufficient_scope", scope="write:issues"`}}

	t.Run("a deleted row", func(t *testing.T) {
		e, _ := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
		c, _ := e.works(t, "the dial")
		_, err := e.st.DeleteMCPLogin(ctx, store.ScopeOrg, "tracker")
		require.NoError(t, err)
		e.fake.Fail("mcp", http.StatusForbidden, challenge, "", 1)
		_, err = c.Call(ctx, "whoami", nil)
		require.Error(t, err)
		_, err = e.st.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
		assert.ErrorIs(t, err, store.ErrNotFound, "no row is made")
	})

	t.Run("a newer login", func(t *testing.T) {
		e, _ := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
		c, _ := e.works(t, "the dial")
		require.NoError(t, e.newerLogin())
		before := e.row(t)
		e.fake.Fail("mcp", http.StatusForbidden, challenge, "", 1)
		_, err := c.Call(ctx, "whoami", nil)
		require.Error(t, err)
		sameLogin(t, before, e.row(t), "the newer login is left as it is")
	})
}

// newerLogin writes another login's tokens into the row, as a sign-in or a
// refresh by another kōjō server would, with a last failure of its own.
func (e *connectEnv) newerLogin() error {
	_, err := e.st.Store.UpdateMCPLogin(context.Background(), store.ScopeOrg, "tracker", func(l *store.MCPLogin) error {
		sealed, keyID, err := e.r.sealJSON(sealedLogin{AccessToken: "newer-access-0123456789", RefreshToken: "newer-refresh-0123456789",
			AuthStyle: oauth2.AuthStyleInParams}, loginAAD(l))
		if err != nil {
			return err
		}
		l.Sealed, l.KeyID, l.LastFailure = sealed, keyID, "refresh failed: the newer login's own"
		return nil
	})
	return err
}
