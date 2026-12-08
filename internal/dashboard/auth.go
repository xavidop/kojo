// Package dashboard is kōjō's web UI and its API, served by the same binary
// as everything else. It is the day-2 control plane: skills, repositories,
// schedules, models, budgets, merge policy and RBAC are changed here, each
// change a versioned revision with one-click rollback. Secrets are never
// entered or shown here: the dashboard only names credentials.
package dashboard

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/netguard"
	"github.com/xavidop/kojo/internal/store"
)

// Identity is who makes a request.
type Identity struct {
	// Subject is the OIDC subject, or "token:<name>" for an API token.
	Subject string   `json:"subject"`
	Email   string   `json:"email,omitempty"`
	Name    string   `json:"name,omitempty"`
	Roles   []string `json:"roles"`
	// Token is true for API tokens, which need no CSRF header.
	Token bool `json:"token,omitempty"`
}

// Actor is the name the identity is audited under.
func (i *Identity) Actor() string {
	if i.Email != "" {
		return i.Email
	}
	return i.Subject
}

// Can reports whether the identity has at least the given role.
func (i *Identity) Can(role string) bool { return config.RoleAtLeast(i.Roles, role) }

type ctxKey struct{}

func identity(r *http.Request) *Identity {
	id, _ := r.Context().Value(ctxKey{}).(*Identity)
	return id
}

const (
	cookieSession = "kojo_session"
	cookieFlow    = "kojo_oidc"
	// hostPrefix is put before both names when the public URL is https.
	// A browser then keeps the cookie only when it is Secure, for the
	// whole site and for this host alone, so no other site, a sibling
	// subdomain included, can set or replace it: plant its own flow
	// cookie to sign someone in as itself, or a session.
	hostPrefix = "__Host-"
	sessionTTL = 12 * time.Hour
	flowTTL    = 10 * time.Minute
	// The purposes a cookie is signed for. The MAC covers the purpose, so
	// a value signed for one cookie never verifies as the other.
	purposeSession = "session"
	purposeFlow    = "flow"
	// csrfHeader must be present on state-changing requests made with the
	// session cookie. A browser only sends a custom header cross-site after
	// a CORS preflight, which this server never approves.
	csrfHeader = "X-Kojo-Csrf"
)

// auth holds the sign-in machinery.
type auth struct {
	s        *Server
	secret   []byte
	provider *oidc.Provider
	verifier *oidc.IDTokenVerifier
	oauth    *oauth2.Config
}

func newAuth(ctx context.Context, s *Server) (*auth, error) {
	a := &auth{s: s, secret: []byte(s.d.Boot.Server.Auth.SessionSecret)}
	if len(a.secret) == 0 {
		a.secret = make([]byte, 32)
		if _, err := rand.Read(a.secret); err != nil {
			return nil, err
		}
	}
	o := s.d.Boot.Server.Auth.OIDC
	if o == nil {
		return a, nil
	}
	provider, err := oidc.NewProvider(ctx, o.Issuer)
	if err != nil {
		return nil, fmt.Errorf("dashboard: OIDC issuer %s: %w", o.Issuer, err)
	}
	a.provider = provider
	a.verifier = provider.Verifier(&oidc.Config{ClientID: o.ClientID})
	a.oauth = &oauth2.Config{
		ClientID: o.ClientID, ClientSecret: o.ClientSecret, Endpoint: provider.Endpoint(), Scopes: o.Scopes,
		RedirectURL: strings.TrimSuffix(s.d.Boot.Server.PublicURL, "/") + "/auth/callback",
	}
	return a, nil
}

func (a *auth) mac(purpose string, payload []byte) []byte {
	mac := hmac.New(sha256.New, a.secret)
	mac.Write([]byte("kojo/cookie/" + purpose + "\x00"))
	mac.Write(payload)
	return mac.Sum(nil)
}

// sign makes a cookie's value: the payload and its MAC for that purpose.
func (a *auth) sign(purpose string, payload []byte) string {
	return base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(a.mac(purpose, payload))
}

// verify returns the payload of a value signed for that purpose.
func (a *auth) verify(purpose, token string) ([]byte, bool) {
	p, sig, ok := strings.Cut(token, ".")
	if !ok {
		return nil, false
	}
	payload, err1 := base64.RawURLEncoding.DecodeString(p)
	got, err2 := base64.RawURLEncoding.DecodeString(sig)
	if err1 != nil || err2 != nil {
		return nil, false
	}
	if !hmac.Equal(got, a.mac(purpose, payload)) {
		return nil, false
	}
	return payload, true
}

type sessionCookie struct {
	Subject string `json:"sub"`
	Email   string `json:"email"`
	Name    string `json:"name"`
	Expires int64  `json:"exp"`
}

func (a *auth) secure() bool { return strings.HasPrefix(a.s.d.Boot.Server.PublicURL, "https://") }

// cookieName is a cookie's name: with the __Host- prefix when the public
// URL is https, plain in development over http, where a browser would not
// keep a prefixed one.
func (a *auth) cookieName(name string) string {
	if a.secure() {
		return hostPrefix + name
	}
	return name
}

func (a *auth) setCookie(w http.ResponseWriter, name, value string, ttl time.Duration) {
	http.SetCookie(w, &http.Cookie{Name: a.cookieName(name), Value: value, Path: "/", HttpOnly: true, Secure: a.secure(),
		SameSite: http.SameSiteLaxMode, MaxAge: int(ttl.Seconds())})
}

// cookie reads a cookie set by setCookie.
func (a *auth) cookie(r *http.Request, name string) (*http.Cookie, error) {
	return r.Cookie(a.cookieName(name))
}

// identify resolves who makes the request: an API token, a signed-in user,
// or, in dev mode without OIDC, a local admin.
func (a *auth) identify(r *http.Request) *Identity {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		tok := strings.TrimPrefix(h, "Bearer ")
		for _, t := range a.s.d.Boot.Server.Auth.Tokens {
			if subtle.ConstantTimeCompare([]byte(tok), []byte(t.Token)) == 1 {
				return &Identity{Subject: "token:" + t.Name, Name: t.Name, Roles: []string{t.Role}, Token: true}
			}
		}
		return nil
	}
	if c, err := a.cookie(r, cookieSession); err == nil {
		if payload, ok := a.verify(purposeSession, c.Value); ok {
			var sc sessionCookie
			if json.Unmarshal(payload, &sc) == nil && sc.Email != "" && time.Now().Unix() < sc.Expires {
				// Roles are read on every request, so a role change in the
				// dashboard applies at once.
				roles := a.s.d.Config.Snapshot("").RBAC.RolesOf(sc.Email)
				// Someone the access settings do not name may look around
				// only when sign-in is restricted to the organization's own
				// email domains. With an open identity provider (any Google
				// account can sign in) an unknown user gets nothing.
				// A cookie can outlive the OIDC settings that made it.
				if o := a.s.d.Boot.Server.Auth.OIDC; len(roles) == 0 && o != nil && len(o.AllowedDomains) > 0 {
					roles = []string{config.RoleViewer}
				}
				return &Identity{Subject: sc.Subject, Email: sc.Email, Name: sc.Name, Roles: roles}
			}
		}
	}
	if a.devOpen() && a.localName(r.Host) {
		return &Identity{Subject: "dev", Email: "dev@localhost", Name: "Developer", Roles: []string{config.RoleAdmin}}
	}
	return nil
}

// devOpen reports whether a request without a token or a session is the
// local admin: dev mode without OIDC.
func (a *auth) devOpen() bool { return a.oauth == nil && a.s.d.Boot.Dev }

// localName reports whether a Host header names a loopback address
// (localhost, 127.0.0.0/8, ::1, any port) or the public URL's host. In dev
// mode without OIDC only these get the local admin: a web page whose name
// its owner points at 127.0.0.1 (DNS rebinding) reaches a developer's kōjō
// from their browser as same-origin, with any header it likes, and its own
// name in Host is the one thing that tells it apart.
func (a *auth) localName(host string) bool {
	name := host
	if h, _, err := net.SplitHostPort(host); err == nil {
		name = h
	}
	name = strings.TrimSuffix(strings.TrimPrefix(name, "["), "]")
	switch {
	case name == "":
		return false
	case netguard.LowerASCII(name) == "localhost":
		// Compared with A to Z lower-cased and nothing else, here and with
		// public_url's host below: strings.EqualFold takes "localhoſt"
		// (the long s) for localhost.
		return true
	}
	if ip := net.ParseIP(name); ip != nil {
		return ip.IsLoopback()
	}
	u, err := url.Parse(a.s.d.Boot.Server.PublicURL)
	return err == nil && u.Hostname() != "" && netguard.LowerASCII(name) == netguard.LowerASCII(u.Hostname())
}

// require wraps a handler with authentication, the CSRF check and a role.
func (a *auth) require(role string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := a.identify(r)
		if id == nil && a.devOpen() && !a.localName(r.Host) {
			writeError(w, http.StatusMisdirectedRequest, "in development mode without OIDC, a request without a token is answered only at localhost, "+
				"a loopback address or the host of server.public_url")
			return
		}
		if id == nil {
			writeError(w, http.StatusUnauthorized, "sign in, or send an API token as a Bearer token")
			return
		}
		if !id.Token && r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get(csrfHeader) == "" {
			writeError(w, http.StatusForbidden, "missing "+csrfHeader+" header")
			return
		}
		if len(id.Roles) == 0 {
			writeError(w, http.StatusForbidden, "you are signed in as "+id.Actor()+" but have no role in kōjō: ask an admin to add you under Settings → Access")
			return
		}
		if !id.Can(role) {
			writeError(w, http.StatusForbidden, fmt.Sprintf("this needs the %s role", role))
			return
		}
		h(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, id)))
	}
}

func randomString() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

type flowCookie struct {
	State    string `json:"state"`
	Nonce    string `json:"nonce"`
	Verifier string `json:"verifier"`
	Next     string `json:"next"`
	// Expires is when the sign-in ends, in Unix seconds. The cookie's
	// Max-Age only asks the browser to drop it; this is checked.
	Expires int64 `json:"exp"`
}

func (a *auth) login(w http.ResponseWriter, r *http.Request) {
	if a.oauth == nil {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	next := safeNext(r.URL.Query().Get("next"))
	f := flowCookie{State: randomString(), Nonce: randomString(), Verifier: oauth2.GenerateVerifier(), Next: next,
		Expires: time.Now().Add(flowTTL).Unix()}
	b, _ := json.Marshal(f)
	a.setCookie(w, cookieFlow, a.sign(purposeFlow, b), flowTTL)
	http.Redirect(w, r, a.oauth.AuthCodeURL(f.State, oidc.Nonce(f.Nonce), oauth2.S256ChallengeOption(f.Verifier)), http.StatusFound)
}

func (a *auth) callback(w http.ResponseWriter, r *http.Request) {
	if a.oauth == nil {
		http.NotFound(w, r)
		return
	}
	fail := func(status int, msg string) {
		a.s.d.Log.Warn("sign-in failed", "reason", msg)
		http.Error(w, "Sign-in failed: "+msg, status)
	}
	c, err := a.cookie(r, cookieFlow)
	if err != nil {
		fail(http.StatusBadRequest, "the sign-in expired; start again")
		return
	}
	payload, ok := a.verify(purposeFlow, c.Value)
	var f flowCookie
	if !ok || json.Unmarshal(payload, &f) != nil || f.State == "" ||
		subtle.ConstantTimeCompare([]byte(f.State), []byte(r.URL.Query().Get("state"))) != 1 {
		fail(http.StatusBadRequest, "state does not match")
		return
	}
	if time.Now().Unix() >= f.Expires {
		fail(http.StatusBadRequest, "the sign-in expired; start again")
		return
	}
	a.setCookie(w, cookieFlow, "", -time.Second)
	tok, err := a.oauth.Exchange(r.Context(), r.URL.Query().Get("code"), oauth2.VerifierOption(f.Verifier))
	if err != nil {
		fail(http.StatusBadGateway, "the identity provider refused the code")
		return
	}
	raw, _ := tok.Extra("id_token").(string)
	idt, err := a.verifier.Verify(r.Context(), raw)
	if err != nil || idt.Nonce != f.Nonce {
		fail(http.StatusUnauthorized, "the ID token does not verify")
		return
	}
	var claims struct {
		Email         string `json:"email"`
		EmailVerified *bool  `json:"email_verified"`
		Name          string `json:"name"`
	}
	if err := idt.Claims(&claims); err != nil || claims.Email == "" {
		fail(http.StatusUnauthorized, "the identity provider sent no email")
		return
	}
	switch {
	case claims.EmailVerified != nil && !*claims.EmailVerified:
		fail(http.StatusForbidden, "the email address is not verified")
		return
	case claims.EmailVerified == nil && !a.s.d.Boot.Server.Auth.OIDC.TrustUnverifiedEmail:
		// A provider that does not say an address is verified may let
		// people choose any address, an admin's included.
		fail(http.StatusForbidden, "the identity provider did not say whether the email address is verified (the ID token has no email_verified claim). "+
			"If this provider never sends that claim and only issues addresses your organization assigns, an admin can set "+
			"server.auth.oidc.trust_unverified_email: true in kojo.yaml")
		return
	}
	if foldsIntoASCII(claims.Email) {
		fail(http.StatusForbidden, "the email address has a character that reads as another once lowercased")
		return
	}
	email := strings.ToLower(claims.Email)
	if domains := a.s.d.Boot.Server.Auth.OIDC.AllowedDomains; len(domains) > 0 {
		_, domain, _ := strings.Cut(email, "@")
		if !slices.Contains(domains, domain) {
			fail(http.StatusForbidden, "this email domain is not allowed")
			return
		}
	}
	if err := a.s.d.Store.UpsertUser(r.Context(), store.User{Subject: idt.Subject, Email: email, Name: claims.Name}); err != nil {
		fail(http.StatusInternalServerError, "could not record the user")
		return
	}
	b, _ := json.Marshal(sessionCookie{Subject: idt.Subject, Email: email, Name: claims.Name, Expires: time.Now().Add(sessionTTL).Unix()})
	a.setCookie(w, cookieSession, a.sign(purposeSession, b), sessionTTL)
	_ = a.s.d.Store.AppendAudit(r.Context(), store.AuditEntry{Actor: email, Action: "auth.login"})
	// Checked again where it is used, not only where it was written.
	http.Redirect(w, r, safeNext(f.Next), http.StatusFound)
}

// foldsIntoASCII reports whether lowercasing s turns a character that is
// not ASCII into one that is: the Kelvin sign into k, a dotted capital I
// into i. Emails are compared lowercased (here, in rbac, in personal memory
// keys), so "Kim@example.com", a different address at the identity
// provider, would be read as kim@example.com and get her roles.
func foldsIntoASCII(s string) bool {
	ascii := func(s string) (n int) {
		for _, c := range s {
			if c < utf8.RuneSelf {
				n++
			}
		}
		return n
	}
	return ascii(strings.ToLower(s)) != ascii(s)
}

// safeNext is where the browser goes after signing in: a path on this site,
// never another site. Anything a browser could read as another site's
// address leads to the home page: a second slash or a backslash after the
// first (browsers read "\" as "/"), a control character (browsers drop tabs
// and newlines from a URL, so "/\t/evil.example" is "//evil.example"), a
// scheme or a host.
func safeNext(next string) string {
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.Contains(next, `\`) {
		return "/"
	}
	if strings.ContainsFunc(next, func(c rune) bool { return c < 0x20 || c == 0x7f }) {
		return "/"
	}
	if u, err := url.Parse(next); err != nil || u.Scheme != "" || u.Host != "" || u.User != nil {
		return "/"
	}
	return next
}

func (a *auth) logout(w http.ResponseWriter, r *http.Request) {
	a.setCookie(w, cookieSession, "", -time.Second)
	http.Redirect(w, r, "/", http.StatusFound)
}

var errForbidden = errors.New("forbidden")
