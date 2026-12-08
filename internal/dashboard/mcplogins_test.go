package dashboard_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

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
	put(t, e, "repo:forgejo/acme/api", config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
		"wiki": {URL: fake.URL, OAuth: &config.MCPOAuth{}, Tools: []string{"*"}},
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
		{name: "a scope that is not one", body: map[string]string{"scope": "team:x", "server": "tracker"}, code: http.StatusBadRequest},
		{name: "a body with another field", body: map[string]string{"server": "tracker", "token": "x"}, code: http.StatusBadRequest},
	} {
		resp, out := connectAs(t, e, "", tc.body)
		assert.Equal(t, tc.code, resp.StatusCode, tc.name)
		for _, w := range tc.words {
			assert.Contains(t, out["error"], w, tc.name)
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
