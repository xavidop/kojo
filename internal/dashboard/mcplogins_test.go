package dashboard_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/dashboard"
	"github.com/xavidop/kojo/internal/mcplogin"
	"github.com/xavidop/kojo/internal/mcplogin/mcplogintest"
	"github.com/xavidop/kojo/internal/store"
)

// flowCookie is the flow cookie's name with the https public URL of newEnv.
const flowCookie = "__Host-kojo_mcp_oauth"

// loginEnv is a dashboard in dev mode, whose local admin is a person
// signed in, with the org's url server tracker at a plain http fake on
// loopback (which dev mode reaches), and a secrets key when key is set.
// The dashboard builds its resolver from kojo.yaml (Deps.Logins is nil).
func loginEnv(t *testing.T, key bool) (*env, *mcplogintest.Server) {
	t.Helper()
	return loginEnvWith(t, key, nil)
}

// loginEnvWith is loginEnv with deps changing the dashboard's Deps.
func loginEnvWith(t *testing.T, key bool, deps func(*dashboard.Deps)) (*env, *mcplogintest.Server) {
	t.Helper()
	fake := mcplogintest.New(t, mcplogintest.Options{})
	e := newEnvWith(t, func(b *config.Boot) {
		b.Dev = true
		if key {
			b.Secrets.Key = strings.Repeat("k", 32)
		}
	}, deps)
	put(t, e, store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
		"tracker": {URL: fake.URL, OAuth: &config.MCPOAuth{}, Tools: []string{"*"}},
		"static":  {URL: fake.URL, Tools: []string{"*"}},
	}})
	return e, fake
}

// noRedirects is a client that follows no redirect.
var noRedirects = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// connectAs posts to Connect, with token or, when token is empty, as the
// browser of dev mode's local admin (with the CSRF header). It returns the
// answer and its decoded body.
func connectAs(t *testing.T, e *env, token string, body any) (*http.Response, map[string]string) {
	t.Helper()
	b, err := json.Marshal(body)
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPost, e.srv.URL+"/api/v1/mcp/logins/connect", bytes.NewReader(b))
	require.NoError(t, err)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	} else {
		req.Header.Set("X-Kojo-Csrf", "1")
	}
	resp, err := noRedirects.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	var out map[string]string
	_ = json.Unmarshal(raw, &out)
	return resp, out
}

// callback is the browser coming back to kōjō with query and the flow
// cookie c (none when nil).
func callback(t *testing.T, e *env, query string, c *http.Cookie) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, e.srv.URL+"/mcp/oauth/callback?"+query, nil)
	require.NoError(t, err)
	if c != nil {
		req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	resp, err := noRedirects.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	return resp
}

func TestConnectNeedsAPerson(t *testing.T) {
	const refusal = "forbidden: only a person signed in to the dashboard can connect an MCP server; an API token cannot"
	for _, key := range []bool{false, true} {
		e, fake := loginEnv(t, key)
		resp, out := connectAs(t, e, adminTok, map[string]string{"scope": "org", "server": "tracker"})
		assert.Equal(t, http.StatusForbidden, resp.StatusCode, "key %v", key)
		assert.Equal(t, refusal, out["error"], "key %v", key)
		assert.Nil(t, cookieNamed(resp, flowCookie))
		assert.Equal(t, mcplogintest.Counts{}, fake.Requests(), "an API token starts nothing")
	}
	e, _ := loginEnv(t, true)
	resp, out := connectAs(t, e, "", map[string]string{"scope": "org", "server": "tracker"})
	assert.Equal(t, http.StatusOK, resp.StatusCode, out["error"])
	assert.NotEmpty(t, out["authorize_url"])
}

func TestConnectWithoutASecretsKey(t *testing.T) {
	e, fake := loginEnv(t, false)
	resp, out := connectAs(t, e, "", map[string]string{"server": "tracker"})
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	assert.Contains(t, out["error"], "secrets.key")
	assert.Nil(t, cookieNamed(resp, flowCookie))
	assert.Equal(t, mcplogintest.Counts{}, fake.Requests())
}

func TestConnectErrors(t *testing.T) {
	e, fake := loginEnv(t, true)
	// forgejo/acme/api is configured (disabled, which keeps its servers);
	// forgejo/acme/old is not, so its settings/mcp has no servers of its
	// own and its entry is nowhere to connect from.
	repos(t, e, map[string]config.RepoEntry{"forgejo/acme/api": {}})
	put(t, e, "repo:forgejo/acme/api", config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
		"wiki": {URL: fake.URL, OAuth: &config.MCPOAuth{}, Tools: []string{"*"}},
	}})
	put(t, e, "repo:forgejo/acme/old", config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
		"notes": {URL: fake.URL, OAuth: &config.MCPOAuth{}, Tools: []string{"*"}},
	}})
	for _, tc := range []struct {
		name string
		body any
		code int
		// words are in the error; never are not.
		words []string
		never []string
	}{
		{name: "a refusal", body: map[string]string{"server": "static"}, code: http.StatusBadRequest,
			words: []string{"the MCP server static has no oauth block: there is nothing to connect"}},
		{name: "a server whose entry is the org's, in a repository", body: map[string]string{"scope": "repo:forgejo/acme/api", "server": "tracker"},
			code: http.StatusBadRequest, words: []string{"its entry is in the settings/mcp of org, and is connected from there"}},
		{name: "a server whose entry is a repository's, in the org", body: map[string]string{"scope": "org", "server": "wiki"},
			code: http.StatusBadRequest, words: []string{"its entry is in the settings/mcp of repo:forgejo/acme/api"}},
		{name: "an unknown server", body: map[string]string{"server": "nope"}, code: http.StatusNotFound},
		{name: "a server only a repository that is not configured has, in the org", body: map[string]string{"server": "notes"},
			code: http.StatusNotFound, words: []string{"no settings/mcp has an MCP server notes"}, never: []string{"acme/old"}},
		{name: "a server only a repository that is not configured has, in another repository", body: map[string]string{"scope": "repo:forgejo/acme/api", "server": "notes"},
			code: http.StatusNotFound, words: []string{"no settings/mcp has an MCP server notes"}, never: []string{"acme/old"}},
		{name: "a scope that is not one", body: map[string]string{"scope": "team:x", "server": "tracker"}, code: http.StatusBadRequest},
		{name: "a body with another field", body: map[string]string{"server": "tracker", "token": "x"}, code: http.StatusBadRequest},
	} {
		resp, out := connectAs(t, e, "", tc.body)
		assert.Equal(t, tc.code, resp.StatusCode, tc.name)
		for _, w := range tc.words {
			assert.Contains(t, out["error"], w, tc.name)
		}
		for _, w := range tc.never {
			assert.NotContains(t, out["error"], w, tc.name)
		}
	}
	assert.Equal(t, mcplogintest.Counts{}, fake.Requests(), "nothing was asked of the server")

	// A failure of a server kōjō asks: fixed words, never the answer.
	fake.Fail("server_metadata", http.StatusInternalServerError, nil, `{"error":"server_error","error_description":"MARKER-5c1e"}`, 10)
	resp, out := connectAs(t, e, "", map[string]string{"server": "tracker"})
	assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
	assert.Contains(t, out["error"], "reading the authorization server's metadata")
	assert.Contains(t, out["error"], "it answered HTTP 500")
	assert.NotContains(t, out["error"], "MARKER")
	assert.Nil(t, cookieNamed(resp, flowCookie))
}

// A repository that is not in repos has no MCP servers of its own, even
// while its settings/mcp is still active: Connect there is refused before
// kōjō asks the MCP server or its authorization server anything, whatever
// the server, and nothing is stored.
func TestConnectInARepositoryThatIsNotConfigured(t *testing.T) {
	const scope = "repo:forgejo/acme/api"
	e, fake := loginEnv(t, true)
	repos(t, e, map[string]config.RepoEntry{"forgejo/acme/web": {Enabled: true}})
	put(t, e, scope, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
		"wiki": {URL: fake.URL, OAuth: &config.MCPOAuth{}, Tools: []string{"*"}},
	}})
	_, ok := e.cfg.Active(scope, config.ObjMCP)
	require.True(t, ok)
	for _, server := range []string{"wiki", "tracker", "nope"} {
		resp, out := connectAs(t, e, "", map[string]string{"scope": scope, "server": server})
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, server)
		assert.Equal(t, "the settings/mcp of repo:forgejo/acme/api has no MCP server "+server+
			": the repository forgejo/acme/api is not in repos, and a repository that is not configured has no MCP servers of its own",
			out["error"], server)
		assert.Nil(t, cookieNamed(resp, flowCookie), server)
		_, err := e.store.GetMCPLogin(context.Background(), scope, server)
		assert.ErrorIs(t, err, store.ErrNotFound, "%s: no row", server)
	}
	assert.Equal(t, mcplogintest.Counts{}, fake.Requests(), "neither the MCP server nor its authorization server was asked anything")
}

// A repository removed from repos while a person signs in to one of its
// servers: the callback ends as it does for a server whose entry is gone
// (replaced), the code is not exchanged, and no login is stored. The row
// the Connect made, which holds no token, stays as it was.
func TestCallbackForARepositoryRemovedDuringTheSignIn(t *testing.T) {
	ctx := context.Background()
	const scope = "repo:forgejo/acme/api"
	e, fake := loginEnv(t, true)
	repos(t, e, map[string]config.RepoEntry{"forgejo/acme/api": {Enabled: true}, "forgejo/acme/web": {Enabled: true}})
	put(t, e, scope, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
		"wiki": {URL: fake.URL, OAuth: &config.MCPOAuth{}, Tools: []string{"*"}},
	}})
	resp, out := connectAs(t, e, "", map[string]string{"scope": scope, "server": "wiki"})
	require.Equal(t, http.StatusOK, resp.StatusCode, out["error"])
	c := cookieNamed(resp, flowCookie)
	require.NotNil(t, c)
	cb, err := fake.Approve(ctx, out["authorize_url"])
	require.NoError(t, err)

	repos(t, e, map[string]config.RepoEntry{"forgejo/acme/web": {Enabled: true}})
	_, ok := e.cfg.Active(scope, config.ObjMCP)
	require.True(t, ok, "its settings/mcp is still active")
	before, issued := fake.Requests(), fake.Tokens()
	resp = callback(t, e, cb.RawQuery, c)
	assert.Equal(t, http.StatusSeeOther, resp.StatusCode)
	assert.Equal(t, "/settings/mcp?scope="+url.QueryEscape(scope)+"&login=wiki&result=replaced", resp.Header.Get("Location"))
	assert.Equal(t, before, fake.Requests(), "the code was not exchanged")
	assert.Equal(t, issued, fake.Tokens(), "no token was issued")
	l, err := e.store.GetMCPLogin(ctx, scope, "wiki")
	require.NoError(t, err)
	assert.Equal(t, store.MCPLoginRegistered, l.Status, "no login was stored")
	assert.Empty(t, l.Sealed)
	assert.Empty(t, l.ConnectedBy)
	assert.Empty(t, e.auditOf("mcp.login"))

	// That row is a leftover, which an admin can remove.
	var got loginsAnswer
	require.Equal(t, http.StatusOK, e.call(adminTok, "GET", "/api/v1/mcp/logins?scope="+scope, nil, &got))
	require.Len(t, got.Leftovers, 1)
	assert.Equal(t, "wiki", got.Leftovers[0].Server)
	assert.Equal(t, "no server of this name", got.Leftovers[0].Reason)
	assert.Empty(t, got.Leftovers[0].ConnectedBy)
}

func TestConnectSetsTheFlowCookie(t *testing.T) {
	e, _ := loginEnv(t, true)
	resp, out := connectAs(t, e, "", map[string]string{"scope": "org", "server": "tracker"})
	require.Equal(t, http.StatusOK, resp.StatusCode, out["error"])
	c := cookieNamed(resp, flowCookie)
	require.NotNil(t, c)
	assert.True(t, c.HttpOnly)
	assert.True(t, c.Secure)
	assert.Equal(t, http.SameSiteLaxMode, c.SameSite)
	assert.Equal(t, 600, c.MaxAge)
	assert.Equal(t, "/", c.Path)
	assert.NotEmpty(t, c.Value)
	assert.LessOrEqual(t, len(c.Value), 3800)
	assert.Contains(t, out["authorize_url"], "/authorize?")
	assert.NotEmpty(t, out["issuer"])
	assert.NotEmpty(t, out["host"])
	assert.True(t, strings.HasPrefix(out["authorize_url"], "http://"+out["host"]+"/"), out["authorize_url"])
}

func TestCallbackRedirectsToSettings(t *testing.T) {
	ctx := context.Background()
	e, fake := loginEnv(t, true)
	begin := func() (*http.Cookie, string) {
		resp, out := connectAs(t, e, "", map[string]string{"scope": "org", "server": "tracker"})
		require.Equal(t, http.StatusOK, resp.StatusCode, out["error"])
		c := cookieNamed(resp, flowCookie)
		require.NotNil(t, c)
		return c, out["authorize_url"]
	}
	cleared := func(resp *http.Response, what string) {
		t.Helper()
		c := cookieNamed(resp, flowCookie)
		require.NotNil(t, c, "%s: the flow cookie is cleared", what)
		assert.Empty(t, c.Value, what)
		assert.Negative(t, c.MaxAge, what)
		assert.Equal(t, "no-referrer", resp.Header.Get("Referrer-Policy"), what)
		assert.Equal(t, "no-store", resp.Header.Get("Cache-Control"), what)
	}

	c, authorize := begin()
	cb, err := fake.Approve(ctx, authorize)
	require.NoError(t, err)
	resp := callback(t, e, cb.RawQuery, c)
	assert.Equal(t, http.StatusSeeOther, resp.StatusCode)
	loc := resp.Header.Get("Location")
	assert.Equal(t, "/settings/mcp?scope=org&login=tracker&result=connected", loc)
	assert.NotContains(t, loc, cb.Query().Get("code"))
	assert.NotContains(t, loc, cb.Query().Get("state"))
	cleared(resp, "connected")
	l, err := e.store.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
	require.NoError(t, err)
	assert.Equal(t, store.MCPLoginConnected, l.Status)
	assert.Equal(t, "dev@localhost", l.ConnectedBy)
	audit := e.auditOf("mcp.login")
	require.Len(t, audit, 1)
	assert.Equal(t, "dev@localhost", audit[0].Actor)
	assert.Equal(t, "org/tracker", audit[0].Target)

	c, authorize = begin()
	cb, err = fake.Deny(ctx, authorize)
	require.NoError(t, err)
	resp = callback(t, e, cb.RawQuery, c)
	assert.Equal(t, http.StatusSeeOther, resp.StatusCode)
	assert.Equal(t, "/settings/mcp?scope=org&login=tracker&result=denied", resp.Header.Get("Location"))
	cleared(resp, "denied")

	_, authorize = begin()
	cb, err = fake.Approve(ctx, authorize)
	require.NoError(t, err)
	resp = callback(t, e, cb.RawQuery, nil)
	assert.Equal(t, http.StatusSeeOther, resp.StatusCode)
	assert.Equal(t, "/settings/mcp?result=expired", resp.Header.Get("Location"), "no cookie")
	cleared(resp, "no cookie")
}

// A callback that is not the attempt's own leaves the flow's cookie: any
// site's link to the callback with a state of its own, or the callback of
// an older Connect in another tab, does not end the sign-in under way.
func TestAStrayCallbackLeavesTheFlowCookie(t *testing.T) {
	ctx := context.Background()
	e, fake := loginEnv(t, true)
	begin := func() (*http.Cookie, string) {
		resp, out := connectAs(t, e, "", map[string]string{"scope": "org", "server": "tracker"})
		require.Equal(t, http.StatusOK, resp.StatusCode, out["error"])
		c := cookieNamed(resp, flowCookie)
		require.NotNil(t, c)
		return c, out["authorize_url"]
	}

	_, olderURL := begin()
	c, authorize := begin()
	resp := callback(t, e, "state=x&code=y", c)
	assert.Equal(t, "/settings/mcp?scope=org&login=tracker&result=state", resp.Header.Get("Location"))
	assert.Nil(t, cookieNamed(resp, flowCookie), "a state of another's leaves the cookie")

	cb, err := fake.Approve(ctx, olderURL)
	require.NoError(t, err)
	resp = callback(t, e, cb.RawQuery, c)
	assert.Equal(t, "/settings/mcp?scope=org&login=tracker&result=state", resp.Header.Get("Location"))
	assert.Nil(t, cookieNamed(resp, flowCookie), "the older Connect's callback leaves the newer one's cookie")

	cb, err = fake.Approve(ctx, authorize)
	require.NoError(t, err)
	resp = callback(t, e, cb.RawQuery, c)
	assert.Equal(t, "/settings/mcp?scope=org&login=tracker&result=connected", resp.Header.Get("Location"))
	cleared := cookieNamed(resp, flowCookie)
	require.NotNil(t, cleared, "the attempt's own callback ends it")
	assert.Negative(t, cleared.MaxAge)
}

func TestClientDocumentIsPublic(t *testing.T) {
	want := mcplogin.New(mcplogin.Deps{PublicURL: "https://kojo.test"}).ClientDocument()
	require.NotEmpty(t, want)
	for _, key := range []bool{false, true} {
		e, _ := loginEnv(t, key)
		resp, err := noRedirects.Get(e.srv.URL + "/mcp/oauth/client.json")
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
		assert.Equal(t, "nosniff", resp.Header.Get("X-Content-Type-Options"))
		assert.Equal(t, string(want), string(body))
	}

	e := newEnv(t, func(b *config.Boot) { b.Server.PublicURL = "" })
	resp, err := noRedirects.Get(e.srv.URL + "/mcp/oauth/client.json")
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, "no public_url, no document")
}

// failingLogins is a store whose writes of a server's login fail.
type failingLogins struct{ store.Store }

func (failingLogins) UpdateMCPLogin(context.Context, string, string, func(*store.MCPLogin) error) (*store.MCPLogin, error) {
	return nil, errors.New("the database is on fire")
}

// TestConnectWhenTheDatabaseFails: kōjō's own failure is neither a refusal
// (400) nor the server's (502): 500 with fixed words and nothing of the
// store's error.
func TestConnectWhenTheDatabaseFails(t *testing.T) {
	e, fake := loginEnvWith(t, true, func(d *dashboard.Deps) {
		logins, err := mcplogin.FromBoot(d.Boot, failingLogins{d.Store}, d.Log)
		require.NoError(t, err)
		d.Logins = logins
	})
	resp, body := connectAs(t, e, "", map[string]string{"server": "tracker"})
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.Equal(t, map[string]string{"error": "internal error"}, body)
	assert.Positive(t, fake.Requests().Discovery, "the failure is the write after discovery")
}

// connectTracker connects the org's tracker as dev mode's local admin,
// through Connect, the fake's sign-in and the callback.
func connectTracker(t *testing.T, e *env, fake *mcplogintest.Server) {
	t.Helper()
	resp, out := connectAs(t, e, "", map[string]string{"scope": "org", "server": "tracker"})
	require.Equal(t, http.StatusOK, resp.StatusCode, out["error"])
	cb, err := fake.Approve(context.Background(), out["authorize_url"])
	require.NoError(t, err)
	resp = callback(t, e, cb.RawQuery, cookieNamed(resp, flowCookie))
	require.Equal(t, "/settings/mcp?scope=org&login=tracker&result=connected", resp.Header.Get("Location"))
}

// rawGet is a GET of the API with token, and its status and body.
func rawGet(t *testing.T, e *env, token, path string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, e.srv.URL+path, nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := noRedirects.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, raw
}

// loginsAnswer is the answer of GET /api/v1/mcp/logins.
type loginsAnswer struct {
	SecretsKey bool                `json:"secrets_key"`
	Logins     []mcplogin.State    `json:"logins"`
	Leftovers  []mcplogin.Leftover `json:"leftovers"`
}

// orgServers puts the org's settings/mcp: tracker (OAuth sign-in), static
// (no login), keyed (a credential) and billing (client credentials), all
// at the fake, or the subset names lists.
func orgServers(t *testing.T, e *env, fake *mcplogintest.Server, names ...string) {
	t.Helper()
	all := map[string]config.MCPServer{
		"tracker": {URL: fake.URL, OAuth: &config.MCPOAuth{}, Tools: []string{"*"}},
		"static":  {URL: fake.URL, Tools: []string{"*"}},
		"keyed":   {URL: fake.URL, Credential: "docs-key", Tools: []string{"*"}},
		"billing": {URL: fake.URL, OAuth: &config.MCPOAuth{Grant: config.GrantClientCredentials, Client: "billing-app"}, Tools: []string{"*"}},
	}
	servers := map[string]config.MCPServer{}
	for n, s := range all {
		if len(names) == 0 || slices.Contains(names, n) {
			servers[n] = s
		}
	}
	put(t, e, store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: servers})
}

// TestMCPLoginsAPI: the logins of a scope's servers that sign in with
// OAuth or client credentials, as their rows and entries say, the logins
// no entry signs in with, and whether secrets.key is set. Nothing in the
// answer is a token, a secret or a sealed part.
func TestMCPLoginsAPI(t *testing.T) {
	e, fake := loginEnv(t, true)
	orgServers(t, e, fake)
	// Configured, though disabled: it keeps its servers.
	repos(t, e, map[string]config.RepoEntry{"forgejo/acme/api": {}})
	put(t, e, "repo:forgejo/acme/api", config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
		"wiki": {URL: fake.URL, OAuth: &config.MCPOAuth{}, Tools: []string{"*"}},
	}})
	connectTracker(t, e, fake)
	// A sign-in to the repository's wiki begun and not finished.
	resp, out := connectAs(t, e, "", map[string]string{"scope": "repo:forgejo/acme/api", "server": "wiki"})
	require.Equal(t, http.StatusOK, resp.StatusCode, out["error"])
	counts := fake.Requests()

	read := func(path string) (loginsAnswer, []byte) {
		t.Helper()
		code, raw := rawGet(t, e, adminTok, path)
		require.Equal(t, http.StatusOK, code, string(raw))
		var got loginsAnswer
		require.NoError(t, json.Unmarshal(raw, &got))
		for _, w := range []string{"sealed", "pending", "access_token", "refresh_token", "client_secret"} {
			assert.NotContains(t, string(raw), w, path)
		}
		for _, tok := range fake.Tokens() {
			assert.NotContains(t, string(raw), tok, path)
		}
		return got, raw
	}

	got, raw := read("/api/v1/mcp/logins?scope=org")
	assert.True(t, got.SecretsKey)
	require.Len(t, got.Logins, 2, "static and keyed keep no login")
	assert.Equal(t, mcplogin.State{Scope: "org", Server: "billing", Kind: "client_credentials", Status: "connected"}, got.Logins[0])
	tr := got.Logins[1]
	assert.Equal(t, "tracker", tr.Server)
	assert.Equal(t, "org", tr.Scope)
	assert.Equal(t, "oauth", tr.Kind)
	assert.Equal(t, "connected", tr.Status)
	assert.Equal(t, "dev@localhost", tr.ConnectedBy)
	assert.Equal(t, fake.Issuer, tr.Issuer)
	assert.True(t, tr.Refreshable)
	assert.False(t, tr.ConnectedAt.IsZero())
	assert.NotNil(t, got.Leftovers)
	assert.Empty(t, got.Leftovers)
	assert.Contains(t, string(raw), `"leftovers":[]`)

	got, _ = read("/api/v1/mcp/logins?scope=repo:forgejo/acme/api")
	require.Len(t, got.Logins, 3)
	scopes := map[string]string{}
	statuses := map[string]string{}
	for _, l := range got.Logins {
		scopes[l.Server], statuses[l.Server] = l.Scope, l.Status
	}
	assert.Equal(t, map[string]string{"billing": "org", "tracker": "org", "wiki": "repo:forgejo/acme/api"}, scopes,
		"an inherited server signs in with the org's login")
	assert.Equal(t, map[string]string{"billing": "connected", "tracker": "connected", "wiki": "not_connected"}, statuses)

	// The tracker's and the wiki's entries removed: their logins are kept,
	// as leftovers.
	orgServers(t, e, fake, "static", "billing")
	put(t, e, "repo:forgejo/acme/api", config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
		"notes": {URL: fake.URL, Tools: []string{"*"}},
	}})
	got, _ = read("/api/v1/mcp/logins?scope=org")
	require.Len(t, got.Logins, 1)
	require.Len(t, got.Leftovers, 1)
	assert.Equal(t, mcplogin.Leftover{Scope: "org", Server: "tracker", Resource: fake.URL, Issuer: fake.Issuer,
		ConnectedBy: "dev@localhost", ConnectedAt: tr.ConnectedAt, Reason: "no server of this name"}, got.Leftovers[0])
	got, _ = read("/api/v1/mcp/logins")
	left := map[string]string{}
	for _, l := range got.Leftovers {
		left[l.Scope+"/"+l.Server] = l.Reason
	}
	assert.Equal(t, map[string]string{"org/tracker": "no server of this name", "repo:forgejo/acme/api/wiki": "no server of this name"}, left,
		"without a scope, every scope's leftovers")
	got, _ = read("/api/v1/mcp/logins?scope=repo:forgejo/acme/api")
	require.Len(t, got.Leftovers, 1, "a repository's own leftovers")
	assert.Equal(t, "wiki", got.Leftovers[0].Server)
	assert.Equal(t, counts, fake.Requests(), "nothing is dialled")

	code, _ := rawGet(t, e, adminTok, "/api/v1/mcp/logins?scope=team:x")
	assert.Equal(t, http.StatusBadRequest, code)

	e2, fake2 := loginEnv(t, false)
	got = loginsAnswer{}
	require.Equal(t, http.StatusOK, e2.call(adminTok, "GET", "/api/v1/mcp/logins", nil, &got))
	assert.False(t, got.SecretsKey)
	require.Len(t, got.Logins, 1)
	assert.Equal(t, mcplogin.State{Scope: "org", Server: "tracker", Kind: "oauth", Status: "no_key"}, got.Logins[0])
	assert.Equal(t, mcplogintest.Counts{}, fake2.Requests())
}

// TestMCPLogoutWithAToken: an admin, a person or an API token, disconnects
// a login: the row is deleted, its tokens revoked, mcp.logout audited.
// Below admin the router refuses; no login is 404.
func TestMCPLogoutWithAToken(t *testing.T) {
	ctx := context.Background()
	e, fake := loginEnv(t, true)
	connectTracker(t, e, fake)
	const path = "/api/v1/mcp/logins?scope=org&server=tracker"

	code, msg := e.answer(operatorTok, http.MethodDelete, path, nil)
	assert.Equal(t, http.StatusForbidden, code)
	assert.Equal(t, roleRefusal(admin), msg)
	_, err := e.store.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
	require.NoError(t, err, "the operator removed nothing")

	var out map[string]any
	require.Equal(t, http.StatusOK, e.call(adminTok, http.MethodDelete, path, nil, &out))
	assert.Equal(t, map[string]any{"removed": true, "revoked": true}, out)
	assert.Equal(t, 2, fake.Requests().Revocation)
	_, err = e.store.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
	assert.ErrorIs(t, err, store.ErrNotFound)
	audit := e.auditOf("mcp.logout")
	require.Len(t, audit, 1)
	assert.Equal(t, "token:admin", audit[0].Actor)
	assert.Equal(t, "org/tracker", audit[0].Target)

	code, msg = e.answer(adminTok, http.MethodDelete, path, nil)
	assert.Equal(t, http.StatusNotFound, code)
	assert.Equal(t, "no login of tracker in org", msg)
	code, msg = e.answer(adminTok, http.MethodDelete, "/api/v1/mcp/logins?server=billing", nil)
	assert.Equal(t, http.StatusNotFound, code, "the scope defaults to org")
	assert.Equal(t, "no login of billing in org", msg)
	for _, bad := range []string{"/api/v1/mcp/logins", "/api/v1/mcp/logins?server=no%20such", "/api/v1/mcp/logins?scope=team:x&server=tracker"} {
		code, _ = e.answer(adminTok, http.MethodDelete, bad, nil)
		assert.Equal(t, http.StatusBadRequest, code, bad)
	}
	assert.Len(t, e.auditOf("mcp.logout"), 1)
}

// TestCredentialsAPIShowsNoValue: the names, types and hosts of kojo.yaml's
// credentials, for an admin, and nothing else of them.
func TestCredentialsAPIShowsNoValue(t *testing.T) {
	never := []string{"docs-value-0123456789", "kojo-wiki-user", "wiki-password-0123456789", "/etc/kojo/tls/tls.crt",
		"/etc/kojo/tls/tls.key", "crm-client-id-abc", "crm-secret-0123456789", "auth.crm.example"}
	e := newEnv(t, func(b *config.Boot) {
		b.Credentials = map[string]config.NamedCredential{
			"docs-key": {Value: never[0], Hosts: []string{"mcp.docs.example"}},
			"wiki":     {Type: config.CredentialBasic, Username: never[1], Value: never[2], Hosts: []string{"wiki.example"}},
			"internal": {Type: config.CredentialClientCert, CertFile: never[3], KeyFile: never[4], Hosts: []string{"mcp.internal.example"}},
			"crm-app": {Type: config.CredentialOAuthClient, ClientID: never[5], Value: never[6], TokenHosts: []string{never[7]},
				Hosts: []string{"mcp.crm.example"}},
		}
	})
	code, raw := rawGet(t, e, adminTok, "/api/v1/credentials")
	require.Equal(t, http.StatusOK, code, string(raw))
	for _, v := range never {
		assert.NotContains(t, string(raw), v)
	}
	var list []map[string]any
	require.NoError(t, json.Unmarshal(raw, &list))
	require.Len(t, list, 4)
	var names []string
	for _, c := range list {
		keys := make([]string, 0, len(c))
		for k := range c {
			keys = append(keys, k)
		}
		assert.ElementsMatch(t, []string{"name", "type", "hosts"}, keys)
		names = append(names, c["name"].(string))
	}
	assert.Equal(t, []string{"crm-app", "docs-key", "internal", "wiki"}, names)
	assert.Equal(t, map[string]any{"name": "wiki", "type": "basic", "hosts": []any{"wiki.example"}}, list[3])

	code, msg := e.answer(operatorTok, http.MethodGet, "/api/v1/credentials", nil)
	assert.Equal(t, http.StatusForbidden, code)
	assert.Equal(t, roleRefusal(admin), msg)

	e = newEnv(t, nil)
	code, raw = rawGet(t, e, adminTok, "/api/v1/credentials")
	assert.Equal(t, http.StatusOK, code)
	assert.JSONEq(t, `[]`, string(raw))
}

// TestMCPServersRowsCarryLogin: each row of GET /api/v1/mcp/servers says
// how the server signs in and, for a login kōjō keeps, its status.
func TestMCPServersRowsCarryLogin(t *testing.T) {
	e, fake := loginEnv(t, true)
	orgServers(t, e, fake)
	type login struct {
		Kind   string `json:"kind"`
		Status string `json:"status"`
	}
	logins := func() map[string]login {
		t.Helper()
		var rows []struct {
			Name  string `json:"name"`
			Login *login `json:"login"`
		}
		require.Equal(t, http.StatusOK, e.call(adminTok, "GET", "/api/v1/mcp/servers", nil, &rows))
		out := map[string]login{}
		for _, r := range rows {
			require.NotNil(t, r.Login, r.Name)
			out[r.Name] = *r.Login
		}
		return out
	}
	assert.Equal(t, map[string]login{
		"tracker": {Kind: "oauth", Status: "not_connected"},
		"static":  {Kind: "none"},
		"keyed":   {Kind: "credential"},
		"billing": {Kind: "client_credentials", Status: "connected"},
	}, logins())
	connectTracker(t, e, fake)
	assert.Equal(t, login{Kind: "oauth", Status: "connected"}, logins()["tracker"])
}

// repos puts the org's repos object.
func repos(t *testing.T, e *env, entries map[string]config.RepoEntry) {
	t.Helper()
	put(t, e, store.ScopeOrg, config.ObjRepos, config.Repos{Repos: entries})
}

// A repository that is no longer in repos has no servers of its own: its
// settings/mcp revision may still be active, but every login stored under
// its scope is one without a server, and its logins list is the org's. A
// disabled repository is still configured and keeps its servers.
func TestMCPLoginsOfARepositoryThatIsGone(t *testing.T) {
	const scope = "repo:forgejo/acme/api"
	e, fake := loginEnv(t, true)
	repos(t, e, map[string]config.RepoEntry{"forgejo/acme/api": {Enabled: true}, "forgejo/acme/web": {Enabled: true}})
	put(t, e, scope, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
		"wiki": {URL: fake.URL, OAuth: &config.MCPOAuth{}, Tools: []string{"*"}},
	}})
	resp, out := connectAs(t, e, "", map[string]string{"scope": scope, "server": "wiki"})
	require.Equal(t, http.StatusOK, resp.StatusCode, out["error"])
	cb, err := fake.Approve(context.Background(), out["authorize_url"])
	require.NoError(t, err)
	resp = callback(t, e, cb.RawQuery, cookieNamed(resp, flowCookie))
	require.Equal(t, "/settings/mcp?scope="+url.QueryEscape(scope)+"&login=wiki&result=connected", resp.Header.Get("Location"))

	read := func(path string) loginsAnswer {
		t.Helper()
		var got loginsAnswer
		require.Equal(t, http.StatusOK, e.call(adminTok, "GET", path, nil, &got))
		return got
	}
	servers := func(a loginsAnswer) map[string]string {
		out := map[string]string{}
		for _, l := range a.Logins {
			out[l.Server] = l.Scope + " " + l.Status
		}
		return out
	}
	for i, entries := range []map[string]config.RepoEntry{
		nil, // as put above: enabled
		{"forgejo/acme/api": {}, "forgejo/acme/web": {Enabled: true}},
	} {
		if i > 0 {
			repos(t, e, entries)
		}
		got := read("/api/v1/mcp/logins?scope=" + scope)
		assert.Equal(t, map[string]string{"tracker": "org not_connected", "wiki": scope + " connected"}, servers(got))
		assert.Empty(t, got.Leftovers)
		assert.Empty(t, read("/api/v1/mcp/logins").Leftovers)
	}

	// The repository removed from repos; its settings/mcp is still active.
	repos(t, e, map[string]config.RepoEntry{"forgejo/acme/web": {Enabled: true}})
	_, ok := e.cfg.Active(scope, config.ObjMCP)
	require.True(t, ok)
	want := []mcplogin.Leftover{{Scope: scope, Server: "wiki", Resource: fake.URL, Issuer: fake.Issuer,
		ConnectedBy: "dev@localhost", Reason: "no server of this name"}}
	for _, path := range []string{"/api/v1/mcp/logins", "/api/v1/mcp/logins?scope=" + scope} {
		got := read(path)
		for i := range got.Leftovers {
			assert.False(t, got.Leftovers[i].ConnectedAt.IsZero())
			got.Leftovers[i].ConnectedAt = time.Time{}
		}
		assert.Equal(t, want, got.Leftovers, path)
	}
	got := read("/api/v1/mcp/logins?scope=" + scope)
	assert.Equal(t, map[string]string{"tracker": "org not_connected"}, servers(got),
		"a repository that is gone lists the org's servers only")
}
