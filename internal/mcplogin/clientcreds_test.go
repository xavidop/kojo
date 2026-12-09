package mcplogin

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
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

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcpclient"
	"github.com/xavidop/kojo/internal/mcplogin/mcplogintest"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
)

// ccClientID and ccSecret are the client the fake has registered by hand,
// which the oauth_client credential billing-app holds.
const (
	ccClientID = "abc"
	ccSecret   = "billing-client-secret-0123456789"
)

// ccEnv is a resolver with the memory store and no secrets key, whose
// org's url server billing at the https fake signs in with client
// credentials as billing-app: a credential whose hosts and token_hosts
// list the fake.
type ccEnv struct {
	fake  *mcplogintest.Server
	r     *Resolver
	log   *bytes.Buffer
	st    store.Store
	clock *testClock
	srv   config.MCPServer
}

func newClientCreds(t *testing.T, o mcplogintest.Options, oauth config.MCPOAuth) *ccEnv {
	t.Helper()
	o.TLS = true
	o.Clients = map[string]string{ccClientID: ccSecret}
	fake := mcplogintest.New(t, o)
	e := &ccEnv{fake: fake, st: memory.New(), clock: newTestClock()}
	app := config.NamedCredential{Type: config.CredentialOAuthClient, ClientID: ccClientID, Value: ccSecret,
		Hosts: []string{hostOf(t, fake.URL)}, TokenHosts: []string{hostOf(t, fake.Issuer)}}
	creds := map[string]config.NamedCredential{"billing-app": app, "billing-app-2": app}
	e.r, e.log = tlsResolver(fake, Deps{Credentials: creds, Store: e.st, Now: e.clock.Now})
	oauth.Grant, oauth.Client = config.GrantClientCredentials, "billing-app"
	e.srv = oauthEntry(fake.URL, oauth)
	return e
}

// dialEntry resolves the org's server name with the entry srv and connects
// to it, as a session does. It is safe to call from several goroutines.
func (e *ccEnv) dialEntry(ctx context.Context, t *testing.T, name string, srv config.MCPServer) (*mcpclient.Client, *Login, error) {
	t.Helper()
	l, err := e.r.Server(ctx, store.ScopeOrg, name, srv)
	if err != nil {
		return nil, nil, err
	}
	o := mcpclient.Options{PrivateHosts: []string{"127.0.0.1"}, TLSConfig: e.fake.TLSConfig(), Timeout: 10 * time.Second}
	c, err := mcpclient.DialURL(ctx, srv.URL, l.Apply(o))
	if err != nil {
		return nil, l, err
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, l, nil
}

// dial dials billing.
func (e *ccEnv) dial(ctx context.Context, t *testing.T) (*mcpclient.Client, *Login, error) {
	t.Helper()
	return e.dialEntry(ctx, t, "billing", e.srv)
}

// works dials billing and lists the fake's tools.
func (e *ccEnv) works(t *testing.T, what string) (*mcpclient.Client, *Login) {
	t.Helper()
	c, l, err := e.dial(context.Background(), t)
	require.NoError(t, err, what)
	tools, err := c.Tools(context.Background())
	require.NoError(t, err, what)
	assert.Len(t, tools, 2, what)
	return c, l
}

// whoamiClient calls the fake's whoami on c: a client credentials token
// belongs to its client.
func whoamiClient(t *testing.T, c *mcpclient.Client) {
	t.Helper()
	res, err := c.Call(context.Background(), "whoami", nil)
	require.NoError(t, err)
	require.False(t, res.IsError)
	assert.Equal(t, ccClientID, res.Text)
}

// requests are the fake's requests to endpoint from the nth on.
func (e *ccEnv) requests(endpoint string, from int) []mcplogintest.Request {
	var out []mcplogintest.Request
	for _, r := range e.fake.Seen()[from:] {
		if r.Endpoint == endpoint {
			out = append(out, r)
		}
	}
	return out
}

// bearers are the tokens the MCP requests from the nth on carried, each
// once, in order.
func (e *ccEnv) bearers(from int) []string {
	var out []string
	for _, r := range e.requests("mcp", from) {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if ok && !slices.Contains(out, tok) {
			out = append(out, tok)
		}
	}
	return out
}

// noSecretIn checks that neither the client's secret nor anything the fake
// issued is in text.
func (e *ccEnv) noSecretIn(t *testing.T, what string, text string) {
	t.Helper()
	assert.NotContains(t, text, ccSecret, what)
	for _, tok := range e.fake.Tokens() {
		assert.NotContains(t, text, tok, "%s holds a secret the fake issued", what)
	}
}

// A server that signs in with client credentials needs no Connect and no
// secrets key: its token is asked for at the dial with the client
// credentials grant, the resource and the entry's scopes, and nothing is
// stored.
func TestClientCredentialsNeedNoConnect(t *testing.T) {
	ctx := context.Background()
	e := newClientCreds(t, mcplogintest.Options{Scopes: []string{"read", "write"}}, config.MCPOAuth{Scopes: []string{"read"}})
	require.Nil(t, e.r.d.Keys, "no secrets key")
	c, l := e.works(t, "a dial with no row and no secrets key")
	whoamiClient(t, c)
	assert.Equal(t, "client_credentials", l.Kind)

	_, err := e.st.GetMCPLogin(ctx, store.ScopeOrg, "billing")
	assert.ErrorIs(t, err, store.ErrNotFound, "nothing is stored")
	audit, err := e.st.ListAudit(ctx, store.AuditFilter{})
	require.NoError(t, err)
	assert.Empty(t, audit, "nothing is audited")

	tokens := e.requests("token", 0)
	require.Len(t, tokens, 1)
	f := tokens[0].Form
	assert.Equal(t, []string{"client_credentials"}, f["grant_type"])
	assert.Equal(t, []string{e.fake.URL}, f["resource"])
	assert.Equal(t, []string{"read"}, f["scope"], "the entry's scopes")
	got := e.bearers(0)
	require.Len(t, got, 1, "every request carried the one token")
	assert.Equal(t, []string{got[0]}, l.Secrets(), "the login's secrets hold its token")
	e.noSecretIn(t, "the log", e.log.String())
}

// A token is kept in memory: a second dial asks for none and discovers
// nothing; once less than a minute of it is left, the next dial asks for a
// new one at the token endpoint it knows, and a connection whose own token
// is due takes that one.
func TestClientCredentialsTokenIsKeptInMemory(t *testing.T) {
	e := newClientCreds(t, mcplogintest.Options{AccessTTL: 30 * time.Minute}, config.MCPOAuth{})
	c, _ := e.works(t, "the first dial")
	first := e.fake.Requests()
	require.Equal(t, 1, first.Token)
	require.Positive(t, first.Discovery)
	token := e.bearers(0)[0]

	e.clock.Add(28 * time.Minute)
	e.works(t, "a second dial, two minutes before the expiry")
	assert.Equal(t, 1, e.fake.Requests().Token, "one token request")
	assert.Equal(t, first.Discovery, e.fake.Requests().Discovery, "one discovery")

	e.clock.Add(90 * time.Second)
	from := len(e.fake.Seen())
	e.works(t, "a dial with less than a minute left")
	after := e.fake.Requests()
	assert.Equal(t, 2, after.Token, "a second token request")
	assert.Equal(t, first.Discovery, after.Discovery, "no second discovery")
	renewed := e.bearers(from)
	require.Len(t, renewed, 1)
	assert.NotEqual(t, token, renewed[0])

	from = len(e.fake.Seen())
	whoamiClient(t, c)
	assert.Equal(t, 2, e.fake.Requests().Token, "the first connection takes the token the cache holds")
	assert.Equal(t, renewed, e.bearers(from))
}

// Twenty dials at once make one token request: at the first dial, at a
// token that is due, and after a 401 for the token the cache holds.
func TestClientCredentialsTwentyDials(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stale func(*ccEnv, *testing.T)
	}{
		{"at the first dial", func(*ccEnv, *testing.T) {}},
		{"at a token that is due", func(e *ccEnv, t *testing.T) {
			e.works(t, "the dial before")
			e.clock.Add(time.Hour)
		}},
		{"after a 401", func(e *ccEnv, t *testing.T) {
			e.works(t, "the dial before")
			e.fake.ExpireAll()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newClientCreds(t, mcplogintest.Options{}, config.MCPOAuth{})
			tc.stale(e, t)
			counts, from := e.fake.Requests(), len(e.fake.Seen())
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
			assert.Equal(t, 1, e.fake.Requests().Token-counts.Token, "one token request")
			assert.LessOrEqual(t, len(e.requests("server_metadata", from)), 1, "at most one discovery")
		})
	}
}

// The client's secret is sent once per token request, in the place the
// token endpoint's token_endpoint_auth_methods_supported says, and a
// refusal is not tried again in the other place.
func TestTheClientSecretIsSentOnce(t *testing.T) {
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte(ccClientID+":"+ccSecret))
	for _, tc := range []struct {
		name    string
		methods []string
		inForm  bool
	}{
		{"no method named (client_secret_basic)", nil, false},
		{"client_secret_basic", []string{"client_secret_basic"}, false},
		{"client_secret_post", []string{"client_secret_post"}, true},
		{"both", []string{"client_secret_post", "client_secret_basic"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newClientCreds(t, mcplogintest.Options{}, config.MCPOAuth{})
			e.fake.SetMetadata(func(_, srv map[string]any) {
				if tc.methods == nil {
					delete(srv, "token_endpoint_auth_methods_supported")
				} else {
					srv["token_endpoint_auth_methods_supported"] = tc.methods
				}
			})
			e.fake.Fail("token", http.StatusUnauthorized, http.Header{"WWW-Authenticate": {`Basic realm="token"`}}, `{"error":"invalid_client"}`, 1)
			_, _, err := e.dial(context.Background(), t)
			require.Error(t, err)
			assert.Equal(t, Upstream, KindOf(err))
			assert.Equal(t, 1, e.fake.Requests().Token, "a refusal is not tried in the other place")

			e.works(t, "the next dial")
			tokens := e.requests("token", 0)
			require.Len(t, tokens, 2, "one request per fetch")
			for _, r := range tokens {
				if tc.inForm {
					assert.Empty(t, r.Header.Get("Authorization"))
					assert.Equal(t, []string{ccClientID}, r.Form["client_id"])
					assert.Equal(t, []string{ccSecret}, r.Form["client_secret"])
				} else {
					assert.Equal(t, basic, r.Header.Get("Authorization"))
					assert.NotContains(t, r.Form, "client_secret")
				}
			}
		})
	}
}

// The client's secret goes only to a token endpoint on one of the
// credential's token_hosts: metadata naming one elsewhere is refused,
// naming that host and the credential, before anything is sent there.
func TestTheClientSecretGoesOnlyToTokenHosts(t *testing.T) {
	for _, tc := range []struct {
		name      string
		setIssuer bool
		words     []string
	}{
		// With the issuer the entry names, any token endpoint passes
		// discovery: token_hosts decide.
		{"the entry names the issuer", true, []string{"the credential billing-app may not be sent to", "credentials.billing-app.token_hosts"}},
		// A discovered issuer's token endpoint stays on its host.
		{"the issuer is discovered", false, []string{"the token endpoint is on"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newClientCreds(t, mcplogintest.Options{}, config.MCPOAuth{})
			if tc.setIssuer {
				e.srv.OAuth.Issuer = e.fake.Issuer
			}
			rec := newRecorder(t)
			e.fake.SetMetadata(func(_, srv map[string]any) { srv["token_endpoint"] = rec.url("/token") })
			_, _, err := e.dial(context.Background(), t)
			require.Error(t, err)
			assert.Equal(t, Refused, KindOf(err))
			for _, w := range tc.words {
				assert.Contains(t, Message(err), w)
			}
			assert.Contains(t, Message(err), rec.ln.Addr().String(), "the refusal names the host")
			assert.Zero(t, rec.accepted.Load(), "nothing reached the token endpoint the metadata named")
			assert.Zero(t, e.fake.Requests().Token)
			e.noSecretIn(t, "the log", e.log.String())
		})
	}
}

// A 401 for the token fetches a new one, and the call succeeds with it.
func TestClientCredentialsA401FetchesANewToken(t *testing.T) {
	e := newClientCreds(t, mcplogintest.Options{}, config.MCPOAuth{})
	c, l := e.works(t, "the dial")
	counts, from := e.fake.Requests(), len(e.fake.Seen())
	e.fake.ExpireAll()
	whoamiClient(t, c)
	after := e.fake.Requests()
	assert.Equal(t, 1, after.Token-counts.Token, "one more token request")
	assert.Positive(t, after.Unauthorized-counts.Unauthorized)
	assert.Equal(t, counts.Discovery, after.Discovery, "nothing is discovered again")
	sent := e.bearers(0)
	require.Len(t, sent, 2)
	assert.Equal(t, sent[1:], e.bearers(from)[1:], "the call went again with the new token")
	assert.ElementsMatch(t, sent, l.Secrets(), "the login's secrets follow its tokens")
}

// A 401 for the token a 401 gave is the server's answer: one new token.
func TestAClientCredentialsSecond401IsTheServersAnswer(t *testing.T) {
	e := newClientCreds(t, mcplogintest.Options{}, config.MCPOAuth{})
	e.works(t, "the dial before")
	counts := e.fake.Requests()
	e.fake.Fail("mcp", http.StatusUnauthorized, http.Header{"WWW-Authenticate": {`Bearer error="invalid_token"`}}, "", 100)
	_, _, err := e.dial(context.Background(), t)
	var se *mcpclient.StatusError
	require.ErrorAs(t, err, &se)
	assert.Equal(t, http.StatusUnauthorized, se.Code)
	assert.Equal(t, 1, e.fake.Requests().Token-counts.Token, "one new token")
}

// "Again" is only within renewAgainAfter of the token a 401 gave: a 401 for
// it then is the server's answer, and one after that fetches a new token.
func TestAClientCredentials401AfterTheWindowFetchesAgain(t *testing.T) {
	e := newClientCreds(t, mcplogintest.Options{}, config.MCPOAuth{})
	c, l := e.works(t, "the dial")
	a, ok := l.auth.(*clientCredsAuth)
	require.True(t, ok)
	counts := e.fake.Requests()
	e.fake.ExpireAll()
	whoamiClient(t, c)
	assert.Equal(t, 1, e.fake.Requests().Token-counts.Token)

	// A 401 for the token the 401 gave, within the window.
	refused, err := http.NewRequest(http.MethodPost, e.srv.URL, nil)
	require.NoError(t, err)
	refused.Header.Set("Authorization", "Bearer "+a.access)
	e.clock.Add(renewAgainAfter - time.Second)
	assert.ErrorIs(t, a.Unauthorized(context.Background(), refused), errRefusedAgain, "the server's answer")
	assert.Equal(t, 1, e.fake.Requests().Token-counts.Token)

	e.clock.Add(2 * time.Second)
	e.fake.ExpireAll()
	whoamiClient(t, c)
	assert.Equal(t, 2, e.fake.Requests().Token-counts.Token, "after the window, a new token")
}

// A fetch that failed is not asked again by the same dial, for the same
// token, for renewAgainAfter: the SDK's requests of one call share its
// error. A later one asks again.
func TestAFailedClientCredentialsFetchIsAskedOncePerDial(t *testing.T) {
	ctx := context.Background()
	e := newClientCreds(t, mcplogintest.Options{}, config.MCPOAuth{})
	l, err := e.r.Server(ctx, store.ScopeOrg, "billing", e.srv)
	require.NoError(t, err)
	a, ok := l.auth.(*clientCredsAuth)
	require.True(t, ok)
	used := a.access
	e.fake.Fail("token", http.StatusServiceUnavailable, nil, "", 2)
	counts := e.fake.Requests()

	_, first := a.renew(ctx, used)
	_, again := a.renew(ctx, used)
	assert.Equal(t, Upstream, KindOf(first))
	assert.Same(t, first, again, "the same error")
	assert.Equal(t, 1, e.fake.Requests().Token-counts.Token, "asked once")

	e.clock.Add(renewAgainAfter)
	_, err = a.renew(ctx, used)
	assert.Equal(t, Upstream, KindOf(err))
	assert.Equal(t, 2, e.fake.Requests().Token-counts.Token, "asked again later")
	e.clock.Add(renewAgainAfter)
	token, err := a.renew(ctx, used)
	require.NoError(t, err, "the 503s are spent")
	assert.NotEqual(t, used, token)
	assert.Equal(t, 3, e.fake.Requests().Token-counts.Token)
}

// A token request that fails drops what discovery found: the next dial
// discovers again, whether the first token or a later one failed.
func TestAFailedTokenRequestDropsTheDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before func(*ccEnv, *testing.T)
	}{
		{"the first token", func(*ccEnv, *testing.T) {}},
		{"a token that is due", func(e *ccEnv, t *testing.T) {
			e.works(t, "the dial before")
			e.clock.Add(time.Hour)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newClientCreds(t, mcplogintest.Options{}, config.MCPOAuth{})
			tc.before(e, t)
			counts := e.fake.Requests()
			e.fake.Fail("token", http.StatusInternalServerError, nil, "", 1)
			_, _, err := e.dial(context.Background(), t)
			require.Error(t, err)
			assert.Equal(t, Upstream, KindOf(err))
			failed := e.fake.Requests()
			assert.Equal(t, 1, failed.Token-counts.Token)

			e.works(t, "the next dial")
			after := e.fake.Requests()
			assert.Equal(t, 2, after.Token-counts.Token)
			assert.Greater(t, after.Discovery, failed.Discovery, "the next dial discovers again")
		})
	}
}

// What the token endpoint says beyond its status and its error code goes
// into no error and no log line.
func TestClientCredentialsErrorBodyIsNotReported(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		header http.Header
		body   string
		words  string
	}{
		{name: "an OAuth error with a description", status: http.StatusBadRequest,
			body: `{"error":"invalid_scope","error_description":"MARKER-7f3a the scope was bad"}`, words: "it answered HTTP 400 (invalid_scope)"},
		{name: "an error code that is not one", status: http.StatusBadRequest,
			body: `{"error":"MARKER-7f3a","error_description":"MARKER-7f3a"}`, words: "it answered HTTP 400"},
		{name: "a body that is not JSON", status: http.StatusBadRequest, header: http.Header{"Content-Type": {"text/html"}},
			body: "<html><p>MARKER-7f3a</p></html>", words: "it answered HTTP 400"},
		{name: "an error with status 200", status: http.StatusOK,
			body: `{"error":"invalid_client","error_description":"MARKER-7f3a"}`, words: "it answered with a document kōjō cannot read"},
		{name: "a token kōjō does not keep", status: http.StatusOK,
			body: `{"access_token":"MARKER-7f3a","token_type":"mac","error_description":"MARKER-7f3a"}`, words: "its answer is not a token kōjō keeps"},
		{name: "an answer over 64 KiB", status: http.StatusOK,
			body: `{"access_token":"MARKER-7f3a-0123","token_type":"Bearer","padding":"` + strings.Repeat("MARKER-7f3a ", 6000) + `"}`, words: "its answer is over 64 KiB"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newClientCreds(t, mcplogintest.Options{}, config.MCPOAuth{})
			e.fake.Fail("token", tc.status, tc.header, tc.body, 1)
			_, _, err := e.dial(context.Background(), t)
			require.Error(t, err)
			assert.Equal(t, Upstream, KindOf(err))
			assert.Contains(t, Message(err), tc.words)
			assert.NotContains(t, fmt.Sprint(err), "MARKER")
			assert.NotContains(t, Message(err), "MARKER")
			assert.NotContains(t, e.log.String(), "MARKER")
			if tc.status != http.StatusOK {
				assert.Contains(t, e.log.String(), fmt.Sprintf("status=%d", tc.status))
			}
			e.noSecretIn(t, "the log", e.log.String())
		})
	}
}

// A token whose answer gave no expires_in is used until a 401, however
// long: then a new one is fetched.
func TestAClientCredentialsTokenWithoutExpiryIsUsedUntilA401(t *testing.T) {
	ctx := context.Background()
	e := newClientCreds(t, mcplogintest.Options{}, config.MCPOAuth{})
	const forever = "token-without-expiry-0123"
	e.fake.Fail("token", http.StatusOK, nil, `{"access_token":"`+forever+`","token_type":"Bearer"}`, 1)
	l, err := e.r.Server(ctx, store.ScopeOrg, "billing", e.srv)
	require.NoError(t, err)
	assert.Equal(t, []string{forever}, l.Secrets())

	e.clock.Add(10 * 365 * 24 * time.Hour)
	counts, from := e.fake.Requests(), len(e.fake.Seen())
	c, _ := e.works(t, "a dial ten years on")
	whoamiClient(t, c)
	after := e.fake.Requests()
	assert.Equal(t, 1, after.Token-counts.Token, "one token, after the 401")
	assert.Positive(t, after.Unauthorized-counts.Unauthorized)
	sent := e.bearers(from)
	require.Len(t, sent, 2)
	assert.Equal(t, forever, sent[0], "the token without expiry was sent first")
}

// The cache keeps one token per entry: the resource, the client, the
// issuer the entry names and its scopes. Another name, or another query
// of the same address, shares it.
func TestClientCredentialsCacheKey(t *testing.T) {
	e := newClientCreds(t, mcplogintest.Options{Scopes: []string{"read", "write"}}, config.MCPOAuth{Scopes: []string{"read"}})
	e.works(t, "billing")
	with := func(change func(*config.MCPOAuth)) config.MCPServer {
		o := *e.srv.OAuth
		o.Scopes = slices.Clone(o.Scopes)
		change(&o)
		s := e.srv
		s.OAuth = &o
		return s
	}
	for _, tc := range []struct {
		name   string
		srv    config.MCPServer
		tokens int
	}{
		{"another name", e.srv, 0},
		{"another query", func() config.MCPServer { s := e.srv; s.URL += "?team=1"; return s }(), 0},
		{"other scopes", with(func(o *config.MCPOAuth) { o.Scopes = []string{"write"} }), 1},
		{"no scopes", with(func(o *config.MCPOAuth) { o.Scopes = nil }), 1},
		{"an issuer named", with(func(o *config.MCPOAuth) { o.Issuer = e.fake.Issuer }), 1},
		{"another client", with(func(o *config.MCPOAuth) { o.Client = "billing-app-2" }), 1},
	} {
		counts := e.fake.Requests()
		c, _, err := e.dialEntry(context.Background(), t, "billing-"+strings.ReplaceAll(tc.name, " ", "-"), tc.srv)
		require.NoError(t, err, tc.name)
		whoamiClient(t, c)
		assert.Equal(t, tc.tokens, e.fake.Requests().Token-counts.Token, tc.name)
	}
}

// A caller that goes away while its token is asked for does not stop the
// request: the token is kept, and the next dial uses it.
func TestAClientCredentialsCallerThatGoesAwayKeepsItsToken(t *testing.T) {
	e := newClientCreds(t, mcplogintest.Options{}, config.MCPOAuth{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The caller goes away at the resolver's first TLS handshake, the
	// discovery's probe: the discovery and the token request go on.
	e.r.d.TLSConfig.VerifyConnection = func(tls.ConnectionState) error {
		cancel()
		return nil
	}
	_, _, err := e.dial(ctx, t)
	require.Error(t, err, "the caller went away")
	e.r.d.TLSConfig.VerifyConnection = nil
	counts := e.fake.Requests()
	assert.Equal(t, 1, counts.Token, "the token was asked for all the same")

	c, _ := e.works(t, "the next dial")
	whoamiClient(t, c)
	assert.Equal(t, counts.Token, e.fake.Requests().Token, "the next dial uses it")
	assert.Equal(t, counts.Discovery, e.fake.Requests().Discovery)
}

// A dial waits for another request of its entry's token at most the
// resolver's bound, or until its caller goes away; it asks nobody.
func TestAClientCredentialsDialThatWaitsForAnother(t *testing.T) {
	e := newClientCreds(t, mcplogintest.Options{}, config.MCPOAuth{})
	held := e.r.tokens.entry(clientKey(e.srv))
	held.turn <- struct{}{}
	defer func() { <-held.turn }()

	e.r.timeout = 20 * time.Millisecond
	_, err := e.r.Server(context.Background(), store.ScopeOrg, "billing", e.srv)
	require.Error(t, err)
	assert.Equal(t, Upstream, KindOf(err))
	assert.Contains(t, Message(err), "kōjō waited too long for another request of its token")
	assert.Contains(t, e.log.String(), "level=WARN")

	e.r.timeout = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = e.r.Server(ctx, store.ScopeOrg, "billing", e.srv)
	require.Error(t, err)
	assert.Equal(t, Upstream, KindOf(err))
	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, mcplogintest.Counts{}, e.fake.Requests(), "nobody was asked")
}

// A 403 that asks for more scope fails the call and is logged with the
// scope it names; no token is asked for.
func TestAClientCredentialsServerAskingForScopeIsLogged(t *testing.T) {
	e := newClientCreds(t, mcplogintest.Options{}, config.MCPOAuth{})
	c, _ := e.works(t, "the dial")
	counts := e.fake.Requests()
	e.fake.Fail("mcp", http.StatusForbidden, http.Header{"WWW-Authenticate": {`Bearer error="insufficient_scope", scope="invoices:write"`}}, "", 1)
	_, err := c.Call(context.Background(), "whoami", nil)
	require.Error(t, err)
	assert.Contains(t, e.log.String(), "the server asked for more scope: invoices:write")
	assert.Equal(t, counts.Token, e.fake.Requests().Token)
}

// A token request that fails answers the dials that waited for it: twenty
// dials waiting for one entry's token make one discovery and one token
// request, and each fails with the same words. A dial that begins after
// the failure discovers and asks again.
func TestAClientCredentialsFailureAnswersTheDialsBehindIt(t *testing.T) {
	e := newClientCreds(t, mcplogintest.Options{}, config.MCPOAuth{})
	e.fake.Fail("token", http.StatusInternalServerError, nil, `{"error":"server_error","error_description":"MARKER-5c1e"}`, 100)
	// The test holds the entry's turn until every dial waits for it.
	held := e.r.tokens.entry(clientKey(e.srv))
	held.turn <- struct{}{}
	var waiting sync.WaitGroup
	waiting.Add(20)
	e.r.tokens.waiting = waiting.Done
	errs := make(chan error, 20)
	var dials sync.WaitGroup
	for range 20 {
		dials.Go(func() {
			_, err := e.r.Server(context.Background(), store.ScopeOrg, "billing", e.srv)
			errs <- err
		})
	}
	waiting.Wait()
	e.r.tokens.waiting = nil
	// The request one of them makes ends after they all began to wait.
	e.clock.Add(time.Second)
	<-held.turn
	dials.Wait()
	close(errs)

	var words []string
	for err := range errs {
		require.Error(t, err)
		assert.Equal(t, Upstream, KindOf(err))
		words = append(words, Message(err))
	}
	require.Len(t, words, 20)
	assert.Contains(t, words[0], "asking the token endpoint for a client credentials token at")
	assert.Contains(t, words[0], "it answered HTTP 500 (server_error)")
	for _, w := range words {
		assert.Equal(t, words[0], w, "the same fixed words")
		assert.NotContains(t, w, "MARKER-5c1e")
	}
	assert.NotContains(t, e.log.String(), "MARKER-5c1e")
	assert.Equal(t, 1, e.fake.Requests().Token, "one token request")
	assert.Len(t, e.requests("server_metadata", 0), 1, "one discovery")

	e.fake.Fail("token", 0, nil, "", 0)
	e.works(t, "a dial that began after the failure")
	assert.Equal(t, 2, e.fake.Requests().Token, "a second token request")
	assert.Len(t, e.requests("server_metadata", 0), 2, "a second discovery")
}

// A token that lives a minute or less is renewed once half its life has
// passed, not at every request: the margin is the smaller of a minute and
// half the lifetime the answer gave.
func TestAShortClientCredentialsTokenIsRenewedHalfwayThrough(t *testing.T) {
	e := newClientCreds(t, mcplogintest.Options{AccessTTL: 30 * time.Second}, config.MCPOAuth{})
	c, _ := e.works(t, "the first dial")
	require.Equal(t, 1, e.fake.Requests().Token)

	e.clock.Add(14 * time.Second)
	e.works(t, "a dial at half the lifetime less a second")
	whoamiClient(t, c)
	assert.Equal(t, 1, e.fake.Requests().Token, "no token request before half the lifetime")

	e.clock.Add(time.Second)
	from := len(e.fake.Seen())
	e.works(t, "a dial at half the lifetime")
	assert.Equal(t, 2, e.fake.Requests().Token, "a token request at half the lifetime")
	whoamiClient(t, c)
	assert.Equal(t, 2, e.fake.Requests().Token, "the first dial's connection takes the new token")
	assert.Len(t, e.bearers(from), 1, "every request since carried the new token")
}

// Two entries that differ only in their client_cert have a token each, and
// each entry's requests carry its own certificate.
func TestAClientCredentialsTokenIsPerClientCertificate(t *testing.T) {
	ctx := context.Background()
	e := newClientCreds(t, mcplogintest.Options{MCPWantsClientCert: true}, config.MCPOAuth{})
	certFile, keyFile := clientCertFiles(t)
	e.r.d.Credentials["billing-cert"] = config.NamedCredential{Type: config.CredentialClientCert, CertFile: certFile, KeyFile: keyFile,
		Hosts: []string{hostOf(t, e.fake.URL)}}
	e.works(t, "the entry without a certificate")
	require.Equal(t, 1, e.fake.Requests().Token)

	withCert := e.srv
	withCert.ClientCert = "billing-cert"
	from := len(e.fake.Seen())
	c, _, err := e.dialEntry(ctx, t, "billing-with-cert", withCert)
	require.NoError(t, err)
	whoamiClient(t, c)
	assert.Equal(t, 2, e.fake.Requests().Token, "a token of its own")
	mcp := e.requests("mcp", from)
	require.NotEmpty(t, mcp)
	for _, s := range mcp {
		assert.True(t, s.ClientCert, "the entry's requests carry its certificate")
	}
}

// A token endpoint that redirects is refused: the client's secret does not
// follow the redirect, and nothing reaches the address it names.
func TestTheClientSecretDoesNotFollowARedirect(t *testing.T) {
	e := newClientCreds(t, mcplogintest.Options{}, config.MCPOAuth{})
	rec := newRecorder(t)
	e.fake.RedirectFrom("token", rec.url("/token"))
	_, _, err := e.dial(context.Background(), t)
	require.Error(t, err)
	assert.Equal(t, Refused, KindOf(err))
	assert.Contains(t, Message(err), "it redirected to another origin, which kōjō does not follow")
	assert.Zero(t, rec.accepted.Load(), "nothing reached the address the redirect named")
	assert.Equal(t, 1, e.fake.Requests().Token, "the token endpoint was asked once")
	e.noSecretIn(t, "the error", Message(err))
	e.noSecretIn(t, "the log", e.log.String())
}

// A failed attempt answers only the dials of the server it was made for:
// two entries under two names that share a token each make their own
// attempt, and each fails in words that name it.
func TestAClientCredentialsFailureAnswersOnlyItsOwnServer(t *testing.T) {
	e := newClientCreds(t, mcplogintest.Options{}, config.MCPOAuth{})
	// A token endpoint that takes neither way of sending a secret: the
	// refusal names the server.
	e.fake.SetMetadata(func(_, srv map[string]any) {
		srv["token_endpoint_auth_methods_supported"] = []string{"private_key_jwt"}
	})
	held := e.r.tokens.entry(clientKey(e.srv))
	held.turn <- struct{}{}
	var waiting sync.WaitGroup
	waiting.Add(2)
	e.r.tokens.waiting = waiting.Done
	var (
		mu    sync.Mutex
		errs  = map[string]error{}
		dials sync.WaitGroup
	)
	for _, name := range []string{"billing", "billing-ro"} {
		dials.Go(func() {
			_, err := e.r.Server(context.Background(), store.ScopeOrg, name, e.srv)
			mu.Lock()
			errs[name] = err
			mu.Unlock()
		})
	}
	waiting.Wait()
	e.r.tokens.waiting = nil
	// The attempt one of them makes ends after both began to wait.
	e.clock.Add(time.Second)
	<-held.turn
	dials.Wait()

	for name, other := range map[string]string{"billing": "billing-ro", "billing-ro": "billing"} {
		err := errs[name]
		require.Error(t, err, name)
		assert.Equal(t, Refused, KindOf(err), name)
		assert.Contains(t, Message(err), "the token endpoint of the MCP server "+name+" takes neither", name)
		assert.NotContains(t, Message(err), "MCP server "+other+" ", "%s's failure names %s", name, other)
	}
	assert.Len(t, e.requests("server_metadata", 0), 2, "each made its own attempt")
	assert.Zero(t, e.fake.Requests().Token, "the secret was sent nowhere")
}

// An entry whose oauth block names no client, which validation refuses, is
// refused from the entry alone, before any request: a client_id makes no
// client of this grant.
func TestAClientCredentialsEntryWithoutAClientIsRefusedBeforeAnyRequest(t *testing.T) {
	for _, clientID := range []string{"", "public-app"} {
		e := newClientCreds(t, mcplogintest.Options{}, config.MCPOAuth{})
		e.srv.OAuth.Client, e.srv.OAuth.ClientID = "", clientID
		_, err := e.r.Server(context.Background(), store.ScopeOrg, "billing", e.srv)
		require.EqualError(t, err, "the MCP server billing signs in with client_credentials, which needs a client: name an oauth_client credential as the oauth block's client", "client_id %q", clientID)
		assert.Equal(t, Refused, KindOf(err))
		assert.Equal(t, mcplogintest.Counts{}, e.fake.Requests(), "nothing was asked (client_id %q)", clientID)
	}
}
