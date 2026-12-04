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

// sessionCookie signs a session cookie the way the server does.
func sessionCookie(t *testing.T, secret, email string) *http.Cookie {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"sub": "sub-" + email, "email": email, "name": "", "exp": time.Now().Add(time.Hour).Unix()})
	require.NoError(t, err)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	return &http.Cookie{Name: "kojo_session", Value: base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))}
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
