package dashboard_test

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
)

// idp is a minimal OpenID Connect provider: discovery, keys, and a token
// endpoint that signs an ID token for whoever the test says is signing in.
type idp struct {
	srv   *httptest.Server
	key   *rsa.PrivateKey
	email string
	nonce string
	// verified is the email_verified claim; nil leaves it out.
	verified any
	// page is the body of the last callback's answer.
	page string
	// tokens counts the codes kōjō exchanged.
	tokens atomic.Int32
}

func newIDP(t *testing.T) *idp {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	p := &idp{key: key, verified: true}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": p.srv.URL, "authorization_endpoint": p.srv.URL + "/authorize", "token_endpoint": p.srv.URL + "/token",
			"jwks_uri": p.srv.URL + "/keys", "id_token_signing_alg_values_supported": []string{"RS256"}})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "k1",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes())}}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
		p.tokens.Add(1)
		claims := jwt.MapClaims{
			"iss": p.srv.URL, "aud": "kojo-client", "sub": "sub-" + p.email, "email": p.email,
			"name": "Test User", "nonce": p.nonce, "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix()}
		if p.verified != nil {
			claims["email_verified"] = p.verified
		}
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
		tok.Header["kid"] = "k1"
		signed, err := tok.SignedString(key)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "token_type": "Bearer", "id_token": signed})
	})
	p.srv = httptest.NewServer(mux)
	t.Cleanup(p.srv.Close)
	return p
}

// signIn walks the browser's side of the code flow and returns a client that
// holds the session cookie.
func (p *idp) signIn(t *testing.T, e *env, email string) (*http.Client, int) {
	t.Helper()
	c, code, _ := p.signInTo(t, e, email, "/sessions")
	return c, code
}

// signInTo signs in from a login link that names next, and returns where
// the callback sends the browser.
func (p *idp) signInTo(t *testing.T, e *env, email, next string) (*http.Client, int, string) {
	t.Helper()
	p.email = email
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	c := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Get(e.srv.URL + "/auth/login?next=" + url.QueryEscape(next))
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusFound, resp.StatusCode)
	authURL, err := url.Parse(resp.Header.Get("Location"))
	require.NoError(t, err)
	q := authURL.Query()
	assert.Equal(t, "S256", q.Get("code_challenge_method"), "the flow uses PKCE")
	p.nonce = q.Get("nonce")
	resp, err = c.Get(e.srv.URL + "/auth/callback?code=abc&state=" + url.QueryEscape(q.Get("state")))
	require.NoError(t, err)
	page, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	p.page = string(page)
	return c, resp.StatusCode, resp.Header.Get("Location")
}

func status(t *testing.T, c *http.Client, method, u string) int {
	t.Helper()
	req, err := http.NewRequest(method, u, nil)
	require.NoError(t, err)
	if method != http.MethodGet {
		req.Header.Set("X-Kojo-Csrf", "1")
	}
	resp, err := c.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	return resp.StatusCode
}

func TestOIDCSignIn(t *testing.T) {
	p := newIDP(t)
	oidc := func(domains ...string) func(*config.Boot) {
		return func(b *config.Boot) {
			b.Server.Auth.OIDC = &config.OIDC{Issuer: p.srv.URL, ClientID: "kojo-client", Scopes: []string{"openid", "email"}, AllowedDomains: domains}
			b.Server.Auth.Admins = []string{"ana@acme.test"}
			b.Server.Auth.SessionSecret = "a-session-secret-for-the-test"
		}
	}

	t.Run("open provider", func(t *testing.T) {
		e := newEnv(t, oidc())
		// The admin named in kojo.yaml signs in and is an admin.
		admin, code := p.signIn(t, e, "ana@acme.test")
		require.Equal(t, http.StatusFound, code)
		assert.Equal(t, http.StatusOK, status(t, admin, "GET", e.srv.URL+"/api/v1/users"))
		// With a session cookie, a state-changing request needs the CSRF header.
		req, _ := http.NewRequest("POST", e.srv.URL+"/api/v1/sessions/ses_x/cancel", nil)
		resp, err := admin.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusForbidden, resp.StatusCode)
		assert.Equal(t, http.StatusNotFound, status(t, admin, "POST", e.srv.URL+"/api/v1/sessions/ses_x/cancel"))

		// Anyone else the provider lets in has no role: nothing is visible.
		stranger, code := p.signIn(t, e, "mallory@gmail.test")
		require.Equal(t, http.StatusFound, code)
		assert.Equal(t, http.StatusForbidden, status(t, stranger, "GET", e.srv.URL+"/api/v1/sessions"))

		// Signing out ends the session.
		assert.Equal(t, http.StatusFound, status(t, admin, "GET", e.srv.URL+"/auth/logout"))
		assert.Equal(t, http.StatusUnauthorized, status(t, admin, "GET", e.srv.URL+"/api/v1/sessions"))
	})

	t.Run("restricted domains", func(t *testing.T) {
		e := newEnv(t, oidc("acme.test"))
		// A colleague not named in the access settings may look, not act.
		viewer, code := p.signIn(t, e, "bo@acme.test")
		require.Equal(t, http.StatusFound, code)
		assert.Equal(t, http.StatusOK, status(t, viewer, "GET", e.srv.URL+"/api/v1/sessions"))
		assert.Equal(t, http.StatusForbidden, status(t, viewer, "GET", e.srv.URL+"/api/v1/users"))
		// Another domain cannot sign in at all.
		_, code = p.signIn(t, e, "mallory@gmail.test")
		assert.Equal(t, http.StatusForbidden, code)
	})

	t.Run("forged callback", func(t *testing.T) {
		e := newEnv(t, oidc())
		c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := c.Get(e.srv.URL + "/auth/callback?code=abc&state=guess")
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "a callback without the flow's cookie and state is refused")
		assert.Equal(t, http.StatusUnauthorized, status(t, c, "GET", e.srv.URL+"/api/v1/sessions"))
	})
}

// TestSignInStaysOnSite checks where the callback sends the browser. The
// login link's next is a path on this site; anything a browser could read
// as another site (a backslash, which browsers take for a slash, a tab or
// a newline, which they drop, a scheme or a host) leads to the home page.
func TestSignInStaysOnSite(t *testing.T) {
	p := newIDP(t)
	e := newEnv(t, func(b *config.Boot) {
		b.Server.Auth.OIDC = &config.OIDC{Issuer: p.srv.URL, ClientID: "kojo-client", Scopes: []string{"openid", "email"}}
		b.Server.Auth.Admins = []string{"ana@acme.test"}
		b.Server.Auth.SessionSecret = "a-session-secret-for-the-test"
	})
	for next, want := range map[string]string{
		"/sessions":                 "/sessions",
		"/sessions/ses_1?step=st_2": "/sessions/ses_1?step=st_2",
		"/":                         "/",
		"":                          "/",
		"//evil.example":            "/",
		`/\evil.example`:            "/",
		`/\/evil.example`:           "/",
		"/\t/evil.example":          "/",
		"/\n/evil.example":          "/",
		"/\r/evil.example":          "/",
		"https://evil.example/":     "/",
		"javascript:alert(1)":       "/",
		"sessions":                  "/",
	} {
		_, code, loc := p.signInTo(t, e, "ana@acme.test", next)
		require.Equal(t, http.StatusFound, code, "next %q", next)
		assert.Equal(t, want, loc, "next %q", next)
	}
}

// TestSignInEmailIsNotFoldedIntoAnother checks that an email address whose
// lowercase turns a character that is not ASCII into one that is (the
// Kelvin sign into k, a dotted capital I into i) is refused: the access
// settings would read it as the address of the person it imitates.
func TestSignInEmailIsNotFoldedIntoAnother(t *testing.T) {
	p := newIDP(t)
	e := newEnv(t, func(b *config.Boot) {
		b.Server.Auth.OIDC = &config.OIDC{Issuer: p.srv.URL, ClientID: "kojo-client", Scopes: []string{"openid", "email"}}
		b.Server.Auth.Admins = []string{"kim@acme.test", "liv@acme.test"}
		b.Server.Auth.SessionSecret = "a-session-secret-for-the-test"
	})
	for _, email := range []string{"Kim@acme.test", "lİv@acme.test"} {
		c, code := p.signIn(t, e, email)
		assert.Equal(t, http.StatusForbidden, code, email)
		assert.Equal(t, http.StatusUnauthorized, status(t, c, "GET", e.srv.URL+"/api/v1/users"), email)
	}
	// The people themselves, in any ASCII case, sign in as before.
	admin, code := p.signIn(t, e, "Kim@ACME.test")
	require.Equal(t, http.StatusFound, code)
	assert.Equal(t, http.StatusOK, status(t, admin, "GET", e.srv.URL+"/api/v1/users"))
}

// TestSignInNeedsAVerifiedEmail: an ID token must say the email address is
// verified. A provider that leaves the claim out may let people pick any
// address, an admin's included, so kōjō refuses it unless an admin says the
// provider can be trusted without it (trust_unverified_email: some never
// send the claim). An address the provider says is not verified is refused
// either way.
func TestSignInNeedsAVerifiedEmail(t *testing.T) {
	p := newIDP(t)
	boot := func(trust bool) func(*config.Boot) {
		return func(b *config.Boot) {
			b.Server.Auth.OIDC = &config.OIDC{Issuer: p.srv.URL, ClientID: "kojo-client", Scopes: []string{"openid", "email"}, TrustUnverifiedEmail: trust}
			b.Server.Auth.Admins = []string{"ana@acme.test"}
			b.Server.Auth.SessionSecret = "a-session-secret-for-the-test"
		}
	}
	e := newEnv(t, boot(false))
	for _, verified := range []any{nil, false} {
		p.verified = verified
		c, code := p.signIn(t, e, "ana@acme.test")
		assert.Equal(t, http.StatusForbidden, code, "email_verified: %v", verified)
		assert.Equal(t, http.StatusUnauthorized, status(t, c, "GET", e.srv.URL+"/api/v1/users"), "email_verified: %v", verified)
	}
	p.verified = nil
	_, _ = p.signIn(t, e, "ana@acme.test")
	assert.Contains(t, p.page, "server.auth.oidc.trust_unverified_email", "the page names the setting")
	p.verified = true
	c, code := p.signIn(t, e, "ana@acme.test")
	require.Equal(t, http.StatusFound, code)
	assert.Equal(t, http.StatusOK, status(t, c, "GET", e.srv.URL+"/api/v1/users"))

	trusting := newEnv(t, boot(true))
	p.verified = nil
	c, code = p.signIn(t, trusting, "ana@acme.test")
	require.Equal(t, http.StatusFound, code, "an admin trusts the provider without the claim")
	assert.Equal(t, http.StatusOK, status(t, c, "GET", trusting.srv.URL+"/api/v1/users"))
	p.verified = false
	_, code = p.signIn(t, trusting, "ana@acme.test")
	assert.Equal(t, http.StatusForbidden, code, "an address the provider says is not verified is refused all the same")
}

// signCookie signs a cookie's value the way the server does: the MAC covers
// what the cookie is for, so one cookie's value never verifies as another's.
func signCookie(secret, purpose string, claims map[string]any) string {
	payload, _ := json.Marshal(claims)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("kojo/cookie/" + purpose + "\x00"))
	mac.Write(payload)
	return base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// sessionCookie signs a session cookie the way the server does. The test
// server's public URL is https, so the cookie has the __Host- prefix.
func sessionCookie(t *testing.T, secret, email string) *http.Cookie {
	t.Helper()
	return &http.Cookie{Name: "__Host-kojo_session", Value: signCookie(secret, "session",
		map[string]any{"sub": "sub-" + email, "email": email, "name": "", "exp": time.Now().Add(time.Hour).Unix()})}
}

// cookieNamed returns the cookie of that name an answer sets.
func cookieNamed(resp *http.Response, name string) *http.Cookie {
	for _, c := range resp.Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// TestSignInCookies covers the two cookies of sign-in. With an https public
// URL their names carry the __Host- prefix, so a browser keeps them only
// when they are Secure, for the whole site and for this host alone: a
// sibling subdomain cannot plant a flow cookie of its own (login CSRF) or
// a session. Over http, in development, they keep their plain names. The
// flow cookie's expiry is inside its signed value, so a captured one is
// refused after its 10 minutes even when a client sends it again; and a
// value signed for one cookie is not accepted as the other.
func TestSignInCookies(t *testing.T) {
	const secret = "a-session-secret-for-the-test"
	p := newIDP(t)
	boot := func(publicURL string) func(*config.Boot) {
		return func(b *config.Boot) {
			b.Server.PublicURL = publicURL
			b.Server.Auth.OIDC = &config.OIDC{Issuer: p.srv.URL, ClientID: "kojo-client", Scopes: []string{"openid", "email"}, AllowedDomains: []string{"acme.test"}}
			b.Server.Auth.Admins = []string{"ana@acme.test"}
			b.Server.Auth.SessionSecret = secret
		}
	}
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	do := func(e *env, path string, cookies ...*http.Cookie) *http.Response {
		req, err := http.NewRequest(http.MethodGet, e.srv.URL+path, nil)
		require.NoError(t, err)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		resp, err := noRedirect.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		return resp
	}

	e := newEnv(t, boot("https://kojo.test"))
	login := do(e, "/auth/login")
	flow := cookieNamed(login, "__Host-kojo_oidc")
	require.NotNil(t, flow, "the flow cookie has the __Host- prefix")
	assert.True(t, flow.Secure)
	assert.Equal(t, "/", flow.Path)
	assert.Empty(t, flow.Domain)
	assert.Nil(t, cookieNamed(login, "kojo_oidc"))

	// The expiry is part of the signed value.
	raw, err := base64.RawURLEncoding.DecodeString(strings.Split(flow.Value, ".")[0])
	require.NoError(t, err)
	var f struct {
		Expires int64 `json:"exp"`
	}
	require.NoError(t, json.Unmarshal(raw, &f))
	assert.WithinDuration(t, time.Now().Add(10*time.Minute), time.Unix(f.Expires, 0), time.Minute)

	// A flow cookie past its expiry is refused before any code is exchanged.
	stale := signCookie(secret, "flow", map[string]any{"state": "s1", "nonce": "n1", "verifier": "v1", "next": "/",
		"exp": time.Now().Add(-time.Second).Unix()})
	resp := do(e, "/auth/callback?code=c&state=s1", &http.Cookie{Name: "__Host-kojo_oidc", Value: stale})
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Zero(t, p.tokens.Load(), "no code is exchanged for an expired sign-in")

	// The session cookie: under its __Host- name only.
	c, code := p.signIn(t, e, "ana@acme.test")
	require.Equal(t, http.StatusFound, code)
	u, err := url.Parse(e.srv.URL)
	require.NoError(t, err)
	var session *http.Cookie
	for _, ck := range c.Jar.Cookies(u) {
		if ck.Name == "__Host-kojo_session" {
			session = ck
		}
	}
	require.NotNil(t, session, "the session cookie has the __Host- prefix")
	assert.Equal(t, http.StatusOK, do(e, "/api/v1/users", session).StatusCode)
	assert.Equal(t, http.StatusUnauthorized, do(e, "/api/v1/users", &http.Cookie{Name: "kojo_session", Value: session.Value}).StatusCode,
		"the name without the prefix, which a sibling subdomain could set, is not read")

	// One cookie's value is not the other's. A flow cookie, which anyone
	// gets from /auth/login, is no session (here, where allowed_domains
	// gives viewer to anyone signed in); a session cookie is no flow.
	assert.Equal(t, http.StatusUnauthorized, do(e, "/api/v1/sessions", &http.Cookie{Name: "__Host-kojo_session", Value: flow.Value}).StatusCode)
	before := p.tokens.Load()
	resp = do(e, "/auth/callback?code=c&state=", &http.Cookie{Name: "__Host-kojo_oidc", Value: session.Value})
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Equal(t, before, p.tokens.Load(), "no code is exchanged for a session cookie sent as a flow cookie")

	// Over http, in development, the plain names.
	dev := newEnv(t, boot("http://localhost:8080"))
	login = do(dev, "/auth/login")
	flow = cookieNamed(login, "kojo_oidc")
	require.NotNil(t, flow)
	assert.False(t, flow.Secure)
}

// TestSessionCookieWithoutOIDC covers a session cookie that still verifies
// after OIDC was removed from kojo.yaml (the session secret stays, as it
// signs report links): its holder gets the roles rbac gives, and one with
// none is refused, not a crash on the missing OIDC settings.
func TestSessionCookieWithoutOIDC(t *testing.T) {
	const secret = "a-session-secret-for-the-test"
	e := newEnv(t, func(b *config.Boot) { b.Server.Auth.SessionSecret = secret })
	_, err := e.cfg.Put(context.Background(), "org", config.ObjRBAC, config.RBAC{Users: map[string][]string{
		"ana@acme.test": {config.RoleAdmin}, "bo@acme.test": {config.RoleViewer}}}, "test", "")
	require.NoError(t, err)
	get := func(email string) int {
		req, err := http.NewRequest(http.MethodGet, e.srv.URL+"/api/v1/sessions", nil)
		require.NoError(t, err)
		req.AddCookie(sessionCookie(t, secret, email))
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err, email)
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	assert.Equal(t, http.StatusOK, get("bo@acme.test"))
	assert.Equal(t, http.StatusForbidden, get("nobody@acme.test"))
}
