package mcplogintest_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"

	"github.com/xavidop/kojo/internal/mcpclient"
	"github.com/xavidop/kojo/internal/mcplogin/mcplogintest"
)

// callback is kōjō's redirect address in these tests.
const callback = "https://kojo.test/mcp/oauth/callback"

// initialize is an MCP initialize request, the first a client sends.
const initialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`

// client is a browser-less HTTP client that trusts the fake, follows no
// redirect and uses no proxy.
func client(f *mcplogintest.Server) *http.Client {
	return &http.Client{
		Transport:     &http.Transport{TLSClientConfig: f.TLSConfig()},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       10 * time.Second,
	}
}

func withClient(f *mcplogintest.Server) context.Context {
	return context.WithValue(context.Background(), oauth2.HTTPClient, client(f))
}

// answer is an HTTP answer read whole.
type answer struct {
	status int
	header http.Header
	body   string
}

// json decodes the answer's body as one JSON object.
func (a answer) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal([]byte(a.body), &m), a.body)
	return m
}

func do(t *testing.T, c *http.Client, req *http.Request) answer {
	t.Helper()
	resp, err := c.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return answer{status: resp.StatusCode, header: resp.Header, body: string(body)}
}

func get(t *testing.T, c *http.Client, u string) answer {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, u, nil)
	require.NoError(t, err)
	return do(t, c, req)
}

// post sends form; user and password, when given, go in Basic auth.
func post(t *testing.T, c *http.Client, u string, form url.Values, basic ...string) answer {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, u, strings.NewReader(form.Encode()))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if len(basic) == 2 {
		req.SetBasicAuth(url.QueryEscape(basic[0]), url.QueryEscape(basic[1]))
	}
	return do(t, c, req)
}

func postJSON(t *testing.T, c *http.Client, u string, v any) answer {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPost, u, strings.NewReader(string(b)))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	return do(t, c, req)
}

// mcp sends an MCP initialize to the fake's MCP endpoint with token (none
// when empty).
func mcp(t *testing.T, f *mcplogintest.Server, token string) answer {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, f.URL, strings.NewReader(initialize))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return do(t, client(f), req)
}

// call dials the fake's MCP endpoint with token, as kōjō does, and calls
// tool.
func call(t *testing.T, f *mcplogintest.Server, token, tool string) mcpclient.Result {
	t.Helper()
	ctx := context.Background()
	c, err := mcpclient.DialURL(ctx, f.URL, mcpclient.Options{
		Auth: mcpclient.BearerAuth(func(context.Context) (string, time.Time, error) {
			return token, time.Time{}, nil
		}),
		TLSConfig:    f.TLSConfig(),
		PrivateHosts: []string{"127.0.0.1"},
		Dev:          f.TLSConfig() == nil,
		Timeout:      10 * time.Second,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	res, err := c.Call(ctx, tool, nil)
	require.NoError(t, err)
	require.False(t, res.IsError, res.Text)
	return res
}

// endpoints are what the authorization server's metadata names.
type endpoints struct {
	authorize, token, registration, revocation string
}

// serverMetadataURL is RFC 8414's address of an issuer's metadata, with the
// issuer's path inserted after the well-known part.
func serverMetadataURL(issuer string) string {
	u, err := url.Parse(issuer)
	if err != nil {
		panic(err)
	}
	u.Path = "/.well-known/oauth-authorization-server" + strings.TrimSuffix(u.Path, "/")
	return u.String()
}

func discover(t *testing.T, f *mcplogintest.Server) endpoints {
	t.Helper()
	a := get(t, client(f), serverMetadataURL(f.Issuer))
	require.Equal(t, http.StatusOK, a.status, a.body)
	m := a.json(t)
	s := func(k string) string { v, _ := m[k].(string); return v }
	return endpoints{s("authorization_endpoint"), s("token_endpoint"), s("registration_endpoint"), s("revocation_endpoint")}
}

// register makes a public client by dynamic registration.
func register(t *testing.T, f *mcplogintest.Server, e endpoints) string {
	t.Helper()
	a := postJSON(t, client(f), e.registration, map[string]any{
		"redirect_uris":              []string{callback},
		"token_endpoint_auth_method": "none",
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"client_name":                "kōjō",
	})
	require.Equal(t, http.StatusCreated, a.status, a.body)
	id, _ := a.json(t)["client_id"].(string)
	require.NotEmpty(t, id)
	return id
}

func config(f *mcplogintest.Server, e endpoints, id, secret string, style oauth2.AuthStyle) *oauth2.Config {
	return &oauth2.Config{
		ClientID:     id,
		ClientSecret: secret,
		Endpoint:     oauth2.Endpoint{AuthURL: e.authorize, TokenURL: e.token, AuthStyle: style},
		RedirectURL:  callback,
		Scopes:       []string{"read", "offline_access"},
	}
}

// approve signs in through the fake's page and returns the code.
func approve(t *testing.T, f *mcplogintest.Server, cfg *oauth2.Config, verifier string) string {
	t.Helper()
	cb, err := f.Approve(context.Background(), cfg.AuthCodeURL("st-1",
		oauth2.S256ChallengeOption(verifier), oauth2.SetAuthURLParam("resource", f.URL)))
	require.NoError(t, err)
	require.Empty(t, cb.Query().Get("error"), cb.String())
	code := cb.Query().Get("code")
	require.NotEmpty(t, code)
	return code
}

// signIn runs the whole authorization code flow.
func signIn(t *testing.T, f *mcplogintest.Server, cfg *oauth2.Config) *oauth2.Token {
	t.Helper()
	v := oauth2.GenerateVerifier()
	tok, err := cfg.Exchange(withClient(f), approve(t, f, cfg, v),
		oauth2.VerifierOption(v), oauth2.SetAuthURLParam("resource", f.URL))
	require.NoError(t, err)
	return tok
}

func refresh(t *testing.T, f *mcplogintest.Server, e endpoints, id, rt string) answer {
	t.Helper()
	return post(t, client(f), e.token, url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {rt}, "client_id": {id}, "resource": {f.URL},
	})
}

func oauthCode(t *testing.T, err error) string {
	t.Helper()
	var re *oauth2.RetrieveError
	require.ErrorAs(t, err, &re)
	return re.ErrorCode
}

// documentServer serves client ID metadata documents: good.json is valid,
// no-refresh.json is valid and leaves grant_types out, other-id.json names
// another client_id, other-redirect.json lists another redirect address and
// credentials.json asks for client_credentials.
func documentServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		self := "https://" + r.Host + r.URL.Path
		doc := map[string]any{
			"client_id": self, "client_name": "kōjō", "redirect_uris": []string{callback},
			"token_endpoint_auth_method": "none", "grant_types": []string{"authorization_code", "refresh_token"},
		}
		switch r.URL.Path {
		case "/good.json":
		case "/no-refresh.json":
			delete(doc, "grant_types")
		case "/other-id.json":
			doc["client_id"] = "https://" + r.Host + "/good.json"
		case "/other-redirect.json":
			doc["redirect_uris"] = []string{"https://elsewhere.test/cb"}
		case "/credentials.json":
			doc["grant_types"] = []string{"authorization_code", "client_credentials"}
		default:
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(doc)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func idTokenClaims(t *testing.T, tok *oauth2.Token) (header, claims map[string]any) {
	t.Helper()
	raw, _ := tok.Extra("id_token").(string)
	parts := strings.Split(raw, ".")
	require.Len(t, parts, 3)
	assert.Empty(t, parts[2], "unsigned")
	for i, into := range []*map[string]any{&header, &claims} {
		b, err := base64.RawURLEncoding.DecodeString(parts[i])
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(b, into))
	}
	return header, claims
}

func TestFakeFlow(t *testing.T) {
	docs := documentServer(t)
	const secret = "crm-secret-6d1f2b"
	f := mcplogintest.New(t, mcplogintest.Options{
		TLS:             true,
		SendsIss:        true,
		ClientDocuments: true,
		ChallengeScope:  "read",
		Scopes:          []string{"read", "write", "offline_access"},
		IDToken:         map[string]any{"preferred_username": "kojo-bot"},
		Clients:         map[string]string{"crm-app": secret},
		PublicClients:   []string{"by-hand"},
		DocumentClient:  docs.Client(),
	})
	c := client(f)
	ctx := withClient(f)
	origin := strings.TrimSuffix(f.URL, "/mcp")
	assert.Equal(t, origin, f.Issuer, "one listener: the MCP server is its own authorization server")
	assert.Equal(t, strings.TrimPrefix(origin, "https://"), f.AuthorizeHost)

	t.Run("a request without a token is challenged", func(t *testing.T) {
		a := mcp(t, f, "")
		assert.Equal(t, http.StatusUnauthorized, a.status)
		assert.Equal(t, `Bearer resource_metadata="`+origin+`/.well-known/oauth-protected-resource/mcp", scope="read"`,
			a.header.Get("WWW-Authenticate"))
		a = mcp(t, f, "not-a-token")
		assert.Equal(t, http.StatusUnauthorized, a.status)
		assert.Contains(t, a.header.Get("WWW-Authenticate"), `error="invalid_token"`)
		assert.Equal(t, 2, f.Requests().Unauthorized)
	})

	t.Run("discovery", func(t *testing.T) {
		before := f.Requests().Discovery
		prm := get(t, c, origin+"/.well-known/oauth-protected-resource/mcp")
		require.Equal(t, http.StatusOK, prm.status, prm.body)
		m := prm.json(t)
		assert.Equal(t, f.URL, m["resource"])
		assert.Equal(t, []any{f.Issuer}, m["authorization_servers"])
		assert.Equal(t, []any{"read", "write"}, m["scopes_supported"], "offline_access is the authorization server's")

		root := get(t, c, origin+"/.well-known/oauth-protected-resource")
		require.Equal(t, http.StatusOK, root.status)
		assert.Equal(t, origin, root.json(t)["resource"], "RFC 9728 §3.3: the root's resource is the origin")

		asm := get(t, c, serverMetadataURL(f.Issuer))
		require.Equal(t, http.StatusOK, asm.status)
		s := asm.json(t)
		assert.Equal(t, f.Issuer, s["issuer"])
		assert.Equal(t, []any{"S256"}, s["code_challenge_methods_supported"])
		assert.Equal(t, []any{"read", "write", "offline_access"}, s["scopes_supported"])
		assert.Equal(t, true, s["client_id_metadata_document_supported"])
		assert.Equal(t, true, s["authorization_response_iss_parameter_supported"])
		for _, k := range []string{"authorization_endpoint", "token_endpoint", "registration_endpoint", "revocation_endpoint"} {
			assert.True(t, strings.HasPrefix(s[k].(string), origin+"/"), k)
		}
		assert.Equal(t, http.StatusNotFound, get(t, c, origin+"/.well-known/openid-configuration").status)
		assert.Equal(t, before+4, f.Requests().Discovery)
	})

	e := discover(t, f)

	t.Run("dynamic registration", func(t *testing.T) {
		pub := postJSON(t, c, e.registration, map[string]any{
			"redirect_uris": []string{callback}, "token_endpoint_auth_method": "none", "client_name": "kōjō",
		})
		require.Equal(t, http.StatusCreated, pub.status, pub.body)
		m := pub.json(t)
		assert.NotEmpty(t, m["client_id"])
		assert.NotContains(t, m, "client_secret")
		assert.Equal(t, []any{callback}, m["redirect_uris"])

		conf := postJSON(t, c, e.registration, map[string]any{"redirect_uris": []string{callback}})
		require.Equal(t, http.StatusCreated, conf.status, conf.body)
		m = conf.json(t)
		assert.Equal(t, "client_secret_basic", m["token_endpoint_auth_method"], "RFC 7591's default")
		assert.Contains(t, f.Tokens(), m["client_secret"])

		bad := postJSON(t, c, e.registration, map[string]any{"redirect_uris": []string{"https://kojo.test/cb#frag"}})
		assert.Equal(t, http.StatusBadRequest, bad.status)
		assert.Equal(t, "invalid_redirect_uri", bad.json(t)["error"])
		bad = postJSON(t, c, e.registration, map[string]any{"redirect_uris": []string{callback}, "token_endpoint_auth_method": "private_key_jwt"})
		assert.Equal(t, "invalid_client_metadata", bad.json(t)["error"])
	})

	t.Run("client ID metadata documents", func(t *testing.T) {
		before := f.Requests().Document
		cfg := config(f, e, docs.URL+"/good.json", "", oauth2.AuthStyleInParams)
		tok := signIn(t, f, cfg)
		assert.NotEmpty(t, tok.AccessToken)
		assert.NotEmpty(t, tok.RefreshToken, "the document lists refresh_token")
		assert.Greater(t, f.Requests().Document, before)
		// The document's client authenticates with none: Basic, even with
		// no secret, is refused.
		basic := post(t, c, e.token, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok.RefreshToken},
			"resource": {f.URL}}, cfg.ClientID, "")
		assert.Equal(t, http.StatusUnauthorized, basic.status, basic.body)
		assert.Equal(t, "invalid_client", basic.json(t)["error"])

		tok = signIn(t, f, config(f, e, docs.URL+"/no-refresh.json", "", oauth2.AuthStyleInParams))
		assert.NotEmpty(t, tok.AccessToken)
		assert.Empty(t, tok.RefreshToken, "RFC 7591's default grant_types: authorization_code alone")

		for _, doc := range []string{"/other-id.json", "/other-redirect.json", "/credentials.json", "/missing.json"} {
			cfg := config(f, e, docs.URL+doc, "", oauth2.AuthStyleInParams)
			_, err := f.Approve(context.Background(), cfg.AuthCodeURL("st",
				oauth2.S256ChallengeOption(oauth2.GenerateVerifier()), oauth2.SetAuthURLParam("resource", f.URL)))
			require.Error(t, err, doc)
			assert.Contains(t, err.Error(), "400", doc)
		}

		// Without a DocumentClient nothing is fetched and such a client is
		// unknown.
		bare := mcplogintest.New(t, mcplogintest.Options{TLS: true, ClientDocuments: true})
		be := discover(t, bare)
		cfg = config(bare, be, docs.URL+"/good.json", "", oauth2.AuthStyleInParams)
		_, err := bare.Approve(context.Background(), cfg.AuthCodeURL("st",
			oauth2.S256ChallengeOption(oauth2.GenerateVerifier()), oauth2.SetAuthURLParam("resource", bare.URL)))
		require.Error(t, err)
		assert.Zero(t, bare.Requests().Document)
	})

	id := register(t, f, e)
	cfg := config(f, e, id, "", oauth2.AuthStyleInParams)

	t.Run("authorize", func(t *testing.T) {
		v := oauth2.GenerateVerifier()
		cb, err := f.Approve(context.Background(), cfg.AuthCodeURL("st-2", oauth2.SetAuthURLParam("resource", f.URL)))
		require.NoError(t, err, "a refusal is a redirect to the client")
		assert.Equal(t, "invalid_request", cb.Query().Get("error"), "no code_challenge")
		assert.Equal(t, "st-2", cb.Query().Get("state"))
		assert.Equal(t, f.Issuer, cb.Query().Get("iss"))
		assert.Empty(t, cb.Query().Get("code"))

		cb, err = f.Approve(context.Background(), cfg.AuthCodeURL("st-3", oauth2.S256ChallengeOption(v),
			oauth2.SetAuthURLParam("resource", origin+"/other")))
		require.NoError(t, err)
		assert.Equal(t, "invalid_target", cb.Query().Get("error"), "a resource that is not the MCP server")

		cb, err = f.Approve(context.Background(), cfg.AuthCodeURL("st-4", oauth2.S256ChallengeOption(v)))
		require.NoError(t, err)
		assert.Equal(t, "invalid_target", cb.Query().Get("error"), "no resource")

		cb, err = f.Approve(context.Background(), cfg.AuthCodeURL("st-5", oauth2.S256ChallengeOption(v),
			oauth2.SetAuthURLParam("resource", f.URL)))
		require.NoError(t, err)
		assert.Equal(t, "https", cb.Scheme)
		assert.Equal(t, "kojo.test", cb.Host)
		assert.Equal(t, "/mcp/oauth/callback", cb.Path)
		assert.NotEmpty(t, cb.Query().Get("code"))
		assert.Equal(t, "st-5", cb.Query().Get("state"))
		assert.Equal(t, f.Issuer, cb.Query().Get("iss"))
		assert.Contains(t, f.Tokens(), cb.Query().Get("code"))

		cb, err = f.Deny(context.Background(), cfg.AuthCodeURL("st-6", oauth2.S256ChallengeOption(v),
			oauth2.SetAuthURLParam("resource", f.URL)))
		require.NoError(t, err)
		assert.Equal(t, "access_denied", cb.Query().Get("error"))
		assert.Equal(t, "st-6", cb.Query().Get("state"))

		cb, err = f.Approve(context.Background(), cfg.AuthCodeURL("st-7", oauth2.S256ChallengeOption(v),
			oauth2.SetAuthURLParam("resource", f.URL), oauth2.SetAuthURLParam("scope", "read admin")))
		require.NoError(t, err)
		assert.Equal(t, "invalid_scope", cb.Query().Get("error"), "a scope the servers do not know")
		assert.Equal(t, "st-7", cb.Query().Get("state"))

		nobody := config(f, e, "nobody", "", oauth2.AuthStyleInParams)
		_, err = f.Approve(context.Background(), nobody.AuthCodeURL("st", oauth2.S256ChallengeOption(v),
			oauth2.SetAuthURLParam("resource", f.URL)))
		require.Error(t, err, "an unknown client gets an error page, never a redirect")
		assert.Contains(t, err.Error(), "400")

		other := *cfg
		other.RedirectURL = "https://elsewhere.test/cb"
		_, err = f.Approve(context.Background(), other.AuthCodeURL("st", oauth2.S256ChallengeOption(v),
			oauth2.SetAuthURLParam("resource", f.URL)))
		require.Error(t, err, "a redirect address the client did not register is never redirected to")

		_, err = f.Approve(context.Background(), "https://example.test/authorize")
		require.Error(t, err, "Approve plays the person at the fake only")
	})

	t.Run("token", func(t *testing.T) {
		v := oauth2.GenerateVerifier()
		code := approve(t, f, cfg, v)
		_, err := cfg.Exchange(ctx, code, oauth2.VerifierOption(oauth2.GenerateVerifier()), oauth2.SetAuthURLParam("resource", f.URL))
		assert.Equal(t, "invalid_grant", oauthCode(t, err), "another verifier")
		moved := *cfg
		moved.RedirectURL = callback + "/2"
		_, err = moved.Exchange(ctx, code, oauth2.VerifierOption(v), oauth2.SetAuthURLParam("resource", f.URL))
		assert.Equal(t, "invalid_grant", oauthCode(t, err), "another redirect address")
		_, err = cfg.Exchange(ctx, code, oauth2.VerifierOption(v), oauth2.SetAuthURLParam("resource", origin+"/other"))
		assert.Equal(t, "invalid_target", oauthCode(t, err), "another resource")
		_, err = cfg.Exchange(ctx, code, oauth2.VerifierOption(v))
		assert.Equal(t, "invalid_target", oauthCode(t, err), "no resource")

		tok, err := cfg.Exchange(ctx, code, oauth2.VerifierOption(v), oauth2.SetAuthURLParam("resource", f.URL))
		require.NoError(t, err, "the failed attempts did not use the code up")
		assert.Equal(t, "Bearer", tok.TokenType)
		assert.NotEmpty(t, tok.RefreshToken)
		assert.WithinDuration(t, time.Now().Add(time.Hour), tok.Expiry, time.Minute)
		assert.Equal(t, "read offline_access", tok.Extra("scope"))
		header, claims := idTokenClaims(t, tok)
		assert.Equal(t, "none", header["alg"])
		assert.Equal(t, "kojo-bot", claims["preferred_username"])
		assert.Equal(t, f.Issuer, claims["iss"])
		assert.Equal(t, id, claims["aud"])
		for _, s := range []string{tok.AccessToken, tok.RefreshToken, code, tok.Extra("id_token").(string)} {
			assert.Contains(t, f.Tokens(), s)
		}

		_, err = cfg.Exchange(ctx, code, oauth2.VerifierOption(v), oauth2.SetAuthURLParam("resource", f.URL))
		assert.Equal(t, "invalid_grant", oauthCode(t, err), "a code works once")
		assert.Equal(t, http.StatusUnauthorized, mcp(t, f, tok.AccessToken).status,
			"RFC 6749 §4.1.2: a code used twice revokes what it gave")
		assert.False(t, f.Revoked(), "Revoked is about refresh tokens")

		res := call(t, f, signIn(t, f, cfg).AccessToken, "whoami")
		assert.Equal(t, mcplogintest.Account, res.Text)

		// A confidential client: its secret by Basic or in the form.
		for _, style := range []oauth2.AuthStyle{oauth2.AuthStyleInHeader, oauth2.AuthStyleInParams} {
			conf := config(f, e, "crm-app", secret, style)
			tok := signIn(t, f, conf)
			assert.NotEmpty(t, tok.AccessToken)
			wrong := config(f, e, "crm-app", "not-the-secret", style)
			v := oauth2.GenerateVerifier()
			_, err := wrong.Exchange(ctx, approve(t, f, wrong, v), oauth2.VerifierOption(v), oauth2.SetAuthURLParam("resource", f.URL))
			assert.Equal(t, "invalid_client", oauthCode(t, err))
		}
		v = oauth2.GenerateVerifier()
		a := post(t, c, e.token, url.Values{
			"grant_type": {"authorization_code"}, "code": {approve(t, f, config(f, e, "crm-app", secret, 0), v)},
			"client_id": {"crm-app"}, "redirect_uri": {callback}, "code_verifier": {v}, "resource": {f.URL},
		})
		assert.Equal(t, http.StatusUnauthorized, a.status, "a confidential client without its secret")
		assert.Equal(t, "invalid_client", a.json(t)["error"])

		// A public client registered by hand.
		assert.NotEmpty(t, signIn(t, f, config(f, e, "by-hand", "", oauth2.AuthStyleInParams)).AccessToken)
		a = post(t, c, e.token, url.Values{
			"grant_type": {"refresh_token"}, "refresh_token": {"rt-x"},
			"client_id": {"by-hand"}, "client_secret": {"a-guess"}, "resource": {f.URL},
		})
		assert.Equal(t, http.StatusUnauthorized, a.status, "a public client that sends a secret")
		assert.Equal(t, "invalid_client", a.json(t)["error"])
	})

	t.Run("revocation", func(t *testing.T) {
		tok := signIn(t, f, cfg)
		require.Equal(t, http.StatusOK, mcp(t, f, tok.AccessToken).status)
		a := post(t, c, e.revocation, url.Values{"token": {tok.AccessToken}, "client_id": {id}})
		assert.Equal(t, http.StatusOK, a.status)
		assert.Equal(t, http.StatusUnauthorized, mcp(t, f, tok.AccessToken).status)

		a = post(t, c, e.revocation, url.Values{"token": {tok.RefreshToken}, "client_id": {id}})
		assert.Equal(t, http.StatusOK, a.status)
		assert.Equal(t, "invalid_grant", refresh(t, f, e, id, tok.RefreshToken).json(t)["error"])
		assert.Equal(t, http.StatusOK, post(t, c, e.revocation, url.Values{"token": {"unknown"}, "client_id": {id}}).status,
			"RFC 7009 §2.2: an unknown token is not an error")
		a = post(t, c, e.revocation, url.Values{"token": {"x"}}, "crm-app", "not-the-secret")
		assert.Equal(t, http.StatusUnauthorized, a.status)
		assert.Equal(t, "invalid_client", a.json(t)["error"])

		// RFC 7009 §2.1: a token issued to another client is refused, and
		// stays as it is.
		theirs := signIn(t, f, config(f, e, "by-hand", "", oauth2.AuthStyleInParams))
		for _, tk := range []string{theirs.AccessToken, theirs.RefreshToken} {
			a = post(t, c, e.revocation, url.Values{"token": {tk}, "client_id": {id}})
			assert.Equal(t, http.StatusBadRequest, a.status)
			assert.Equal(t, "invalid_grant", a.json(t)["error"])
		}
		assert.Equal(t, http.StatusOK, mcp(t, f, theirs.AccessToken).status)
		assert.Equal(t, http.StatusOK, refresh(t, f, e, "by-hand", theirs.RefreshToken).status)
		assert.False(t, f.Revoked(), "a revocation is not a reuse")
	})

	t.Run("a refresh token is its own client's", func(t *testing.T) {
		tok := signIn(t, f, cfg)
		a := refresh(t, f, e, "by-hand", tok.RefreshToken)
		assert.Equal(t, http.StatusBadRequest, a.status)
		assert.Equal(t, "invalid_grant", a.json(t)["error"])
		assert.Equal(t, http.StatusOK, refresh(t, f, e, id, tok.RefreshToken).status, "and it still works for its client")
		assert.False(t, f.Revoked())
	})

	t.Run("refresh rotates, and a refresh token used twice kills the grant", func(t *testing.T) {
		tok := signIn(t, f, cfg)
		before := f.Requests().Refresh
		a := refresh(t, f, e, id, tok.RefreshToken)
		require.Equal(t, http.StatusOK, a.status, a.body)
		m := a.json(t)
		access, rotated := m["access_token"].(string), m["refresh_token"].(string)
		assert.NotEqual(t, tok.AccessToken, access)
		assert.NotEqual(t, tok.RefreshToken, rotated)
		assert.Equal(t, before+1, f.Requests().Refresh)
		assert.Equal(t, http.StatusOK, mcp(t, f, access).status)
		assert.Equal(t, http.StatusOK, mcp(t, f, tok.AccessToken).status, "the old access token lives until it expires")

		assert.Equal(t, "invalid_target", post(t, c, e.token, url.Values{
			"grant_type": {"refresh_token"}, "refresh_token": {rotated}, "client_id": {id},
		}).json(t)["error"], "no resource")

		assert.False(t, f.Revoked())
		again := refresh(t, f, e, id, tok.RefreshToken)
		assert.Equal(t, http.StatusBadRequest, again.status)
		assert.Equal(t, "invalid_grant", again.json(t)["error"])
		assert.True(t, f.Revoked())
		for _, dead := range []string{access, tok.AccessToken} {
			assert.Equal(t, http.StatusUnauthorized, mcp(t, f, dead).status)
		}
		assert.Equal(t, "invalid_grant", refresh(t, f, e, id, rotated).json(t)["error"], "the rotated one died with the grant")
	})

	t.Run("with KeepsRefreshToken the refresh token stays", keepsRefreshToken)

	t.Run("client credentials", func(t *testing.T) {
		cc := &clientcredentials.Config{
			ClientID: "crm-app", ClientSecret: secret, TokenURL: e.token, Scopes: []string{"read"},
			EndpointParams: url.Values{"resource": {f.URL}}, AuthStyle: oauth2.AuthStyleInHeader,
		}
		tok, err := cc.Token(ctx)
		require.NoError(t, err)
		assert.Empty(t, tok.RefreshToken)
		assert.Equal(t, "crm-app", call(t, f, tok.AccessToken, "whoami").Text)

		cc.EndpointParams = nil
		_, err = cc.Token(ctx)
		assert.Equal(t, "invalid_target", oauthCode(t, err))
		a := post(t, c, e.token, url.Values{"grant_type": {"client_credentials"}, "client_id": {id}, "resource": {f.URL}})
		assert.Equal(t, "unauthorized_client", a.json(t)["error"], "a public client has no client credentials")
	})

	t.Run("ExpireAll", func(t *testing.T) {
		tok := signIn(t, f, cfg)
		require.Equal(t, http.StatusOK, mcp(t, f, tok.AccessToken).status)
		f.ExpireAll()
		a := mcp(t, f, tok.AccessToken)
		assert.Equal(t, http.StatusUnauthorized, a.status)
		assert.Contains(t, a.header.Get("WWW-Authenticate"), `error="invalid_token"`)
		m := refresh(t, f, e, id, tok.RefreshToken).json(t)
		assert.Equal(t, http.StatusOK, mcp(t, f, m["access_token"].(string)).status, "a token issued after it works")
	})
}

// keepsRefreshToken is TestFakeFlow's case of a server that does not rotate
// refresh tokens.
func keepsRefreshToken(t *testing.T) {
	f := mcplogintest.New(t, mcplogintest.Options{TLS: true, KeepsRefreshToken: true})
	e := discover(t, f)
	id := register(t, f, e)
	tok := signIn(t, f, config(f, e, id, "", oauth2.AuthStyleInParams))
	for range 3 {
		a := refresh(t, f, e, id, tok.RefreshToken)
		require.Equal(t, http.StatusOK, a.status, a.body)
		m := a.json(t)
		assert.NotContains(t, m, "refresh_token")
		assert.Equal(t, http.StatusOK, mcp(t, f, m["access_token"].(string)).status)
	}
	assert.False(t, f.Revoked())
	assert.Equal(t, 3, f.Requests().Refresh)
}

func TestNoRefreshToken(t *testing.T) {
	f := mcplogintest.New(t, mcplogintest.Options{TLS: true, NoRefreshToken: true, NoRegistration: true, NoRevocation: true,
		PublicClients: []string{"kojo"}})
	a := get(t, client(f), serverMetadataURL(f.Issuer))
	m := a.json(t)
	assert.NotContains(t, m, "registration_endpoint")
	assert.NotContains(t, m, "revocation_endpoint")
	assert.NotContains(t, m["grant_types_supported"], "refresh_token")
	e := discover(t, f)
	tok := signIn(t, f, config(f, e, "kojo", "", oauth2.AuthStyleInParams))
	assert.Empty(t, tok.RefreshToken)
	assert.Nil(t, tok.Extra("id_token"), "no IDToken option, no ID token")
	assert.Equal(t, http.StatusNotFound, postJSON(t, client(f), f.Issuer+"/register", map[string]any{}).status)
	assert.Equal(t, http.StatusNotFound, post(t, client(f), f.Issuer+"/revoke", url.Values{"token": {"x"}}).status)
}

// TestRegisteredClientMetadata holds a registered client to the
// authentication method and the grant types it registered.
func TestRegisteredClientMetadata(t *testing.T) {
	f := mcplogintest.New(t, mcplogintest.Options{TLS: true})
	c := client(f)
	e := discover(t, f)
	reg := func(meta map[string]any) (id, secret string) {
		t.Helper()
		meta["redirect_uris"] = []string{callback}
		a := postJSON(t, c, e.registration, meta)
		require.Equal(t, http.StatusCreated, a.status, a.body)
		m := a.json(t)
		id, _ = m["client_id"].(string)
		secret, _ = m["client_secret"].(string)
		return id, secret
	}
	exchange := func(cfg *oauth2.Config) error {
		v := oauth2.GenerateVerifier()
		_, err := cfg.Exchange(withClient(f), approve(t, f, cfg, v), oauth2.VerifierOption(v), oauth2.SetAuthURLParam("resource", f.URL))
		return err
	}

	t.Run("RFC 7591's defaults: client_secret_basic, authorization_code alone", func(t *testing.T) {
		id, secret := reg(map[string]any{})
		tok := signIn(t, f, config(f, e, id, secret, oauth2.AuthStyleInHeader))
		assert.Empty(t, tok.RefreshToken, "no refresh_token among its grant types")
		a := post(t, c, e.token, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"rt-x"}, "resource": {f.URL}}, id, secret)
		assert.Equal(t, http.StatusBadRequest, a.status)
		assert.Equal(t, "unauthorized_client", a.json(t)["error"])
		a = post(t, c, e.token, url.Values{"grant_type": {"client_credentials"}, "resource": {f.URL}}, id, secret)
		assert.Equal(t, "unauthorized_client", a.json(t)["error"])

		err := exchange(config(f, e, id, secret, oauth2.AuthStyleInParams))
		assert.Equal(t, "invalid_client", oauthCode(t, err), "its secret in the form")
	})

	t.Run("client_secret_post", func(t *testing.T) {
		id, secret := reg(map[string]any{
			"token_endpoint_auth_method": "client_secret_post", "grant_types": []string{"authorization_code", "refresh_token"},
		})
		tok := signIn(t, f, config(f, e, id, secret, oauth2.AuthStyleInParams))
		require.NotEmpty(t, tok.RefreshToken)
		a := post(t, c, e.token, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok.RefreshToken}, "resource": {f.URL}}, id, secret)
		assert.Equal(t, http.StatusUnauthorized, a.status, "its secret by Basic")
		assert.Equal(t, "invalid_client", a.json(t)["error"])
		assert.Equal(t, `Basic realm="mcplogintest"`, a.header.Get("WWW-Authenticate"))
		a = post(t, c, e.token, url.Values{
			"grant_type": {"refresh_token"}, "refresh_token": {tok.RefreshToken}, "resource": {f.URL},
			"client_id": {id}, "client_secret": {secret},
		})
		assert.Equal(t, http.StatusOK, a.status, a.body)
	})

	t.Run("none", func(t *testing.T) {
		id, _ := reg(map[string]any{"token_endpoint_auth_method": "none", "grant_types": []string{"authorization_code", "refresh_token"}})
		tok := signIn(t, f, config(f, e, id, "", oauth2.AuthStyleInParams))
		require.NotEmpty(t, tok.RefreshToken)
		a := post(t, c, e.token, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok.RefreshToken}, "resource": {f.URL}}, id, "")
		assert.Equal(t, http.StatusUnauthorized, a.status, "Basic with an empty secret")
		assert.Equal(t, "invalid_client", a.json(t)["error"])
		assert.Equal(t, http.StatusOK, refresh(t, f, e, id, tok.RefreshToken).status)
	})

	t.Run("client_credentials alone", func(t *testing.T) {
		id, secret := reg(map[string]any{"grant_types": []string{"client_credentials"}})
		cfg := config(f, e, id, secret, oauth2.AuthStyleInHeader)
		cb, err := f.Approve(context.Background(), cfg.AuthCodeURL("st-cc",
			oauth2.S256ChallengeOption(oauth2.GenerateVerifier()), oauth2.SetAuthURLParam("resource", f.URL)))
		require.NoError(t, err)
		assert.Equal(t, "unauthorized_client", cb.Query().Get("error"), "no authorization code for it")
		assert.Equal(t, "st-cc", cb.Query().Get("state"))
		assert.Empty(t, cb.Query().Get("code"))
		a := post(t, c, e.token, url.Values{"grant_type": {"authorization_code"}, "code": {"code-x"}, "resource": {f.URL}}, id, secret)
		assert.Equal(t, "unauthorized_client", a.json(t)["error"])

		cc := &clientcredentials.Config{ClientID: id, ClientSecret: secret, TokenURL: e.token,
			EndpointParams: url.Values{"resource": {f.URL}}, AuthStyle: oauth2.AuthStyleInHeader}
		tok, err := cc.Token(withClient(f))
		require.NoError(t, err)
		assert.Equal(t, id, call(t, f, tok.AccessToken, "whoami").Text)
	})
}

// TestOfflineAccess issues a refresh token only for a grant of
// offline_access, when the fake's Scopes list it.
func TestOfflineAccess(t *testing.T) {
	f := mcplogintest.New(t, mcplogintest.Options{TLS: true, Scopes: []string{"read", "offline_access"}, PublicClients: []string{"kojo"}})
	e := discover(t, f)
	cfg := config(f, e, "kojo", "", oauth2.AuthStyleInParams)
	assert.NotEmpty(t, signIn(t, f, cfg).RefreshToken)
	cfg.Scopes = []string{"read"}
	tok := signIn(t, f, cfg)
	assert.NotEmpty(t, tok.AccessToken)
	assert.Empty(t, tok.RefreshToken, "offline_access not granted")
	assert.Equal(t, "read", tok.Extra("scope"))

	for _, scopes := range [][]string{{"read"}, nil} {
		g := mcplogintest.New(t, mcplogintest.Options{TLS: true, Scopes: scopes, PublicClients: []string{"kojo"}})
		gcfg := config(g, discover(t, g), "kojo", "", oauth2.AuthStyleInParams)
		gcfg.Scopes = []string{"read"}
		assert.NotEmpty(t, signIn(t, g, gcfg).RefreshToken, "a fake whose Scopes do not list offline_access: %v", scopes)
	}
}

func TestSeparateIssuer(t *testing.T) {
	f := mcplogintest.New(t, mcplogintest.Options{TLS: true, SeparateIssuer: true, NoS256: true, PublicClients: []string{"kojo"}})
	mcpURL, err := url.Parse(f.URL)
	require.NoError(t, err)
	issuer, err := url.Parse(f.Issuer)
	require.NoError(t, err)
	assert.NotEqual(t, mcpURL.Host, issuer.Host)
	assert.Equal(t, issuer.Host, f.AuthorizeHost)
	assert.Equal(t, "/oauth", issuer.Path, "an issuer with a path: RFC 8414's path insertion")

	prm := get(t, client(f), "https://"+mcpURL.Host+"/.well-known/oauth-protected-resource/mcp").json(t)
	assert.Equal(t, []any{f.Issuer}, prm["authorization_servers"])
	assert.Equal(t, http.StatusNotFound, get(t, client(f), "https://"+issuer.Host+"/.well-known/oauth-authorization-server").status)
	asm := get(t, client(f), serverMetadataURL(f.Issuer)).json(t)
	assert.Equal(t, f.Issuer, asm["issuer"])
	assert.Equal(t, []any{"plain"}, asm["code_challenge_methods_supported"])
	assert.NotContains(t, asm, "authorization_response_iss_parameter_supported")

	e := discover(t, f)
	cfg := config(f, e, "kojo", "", oauth2.AuthStyleInParams)
	cb, err := f.Approve(context.Background(), cfg.AuthCodeURL("st", oauth2.S256ChallengeOption(oauth2.GenerateVerifier()),
		oauth2.SetAuthURLParam("resource", f.URL)))
	require.NoError(t, err)
	assert.Equal(t, "invalid_request", cb.Query().Get("error"), "S256 is refused by a server without it")
	assert.Empty(t, cb.Query().Get("iss"), "no iss without SendsIss")

	_, err = f.Approve(context.Background(), strings.Replace(e.authorize, issuer.Host, mcpURL.Host, 1))
	require.Error(t, err, "the MCP listener has no authorization endpoint")

	// A whole sign-in with plain PKCE, through the issuer's /oauth/authorize
	// form and /oauth/token.
	v := oauth2.GenerateVerifier()
	cb, err = f.Approve(context.Background(), cfg.AuthCodeURL("st-plain",
		oauth2.SetAuthURLParam("code_challenge", v), oauth2.SetAuthURLParam("code_challenge_method", "plain"),
		oauth2.SetAuthURLParam("resource", f.URL)))
	require.NoError(t, err)
	require.Empty(t, cb.Query().Get("error"), cb.String())
	tok, err := cfg.Exchange(withClient(f), cb.Query().Get("code"), oauth2.VerifierOption(v), oauth2.SetAuthURLParam("resource", f.URL))
	require.NoError(t, err)
	assert.NotEmpty(t, tok.RefreshToken)
	assert.Equal(t, mcplogintest.Account, call(t, f, tok.AccessToken, "whoami").Text)
	var hosts []string
	for _, r := range f.Seen() {
		if r.Endpoint == "authorize" || r.Endpoint == "token" {
			hosts = append(hosts, r.Endpoint+" "+r.Host+" "+r.Path)
		}
	}
	assert.Equal(t, []string{
		"authorize " + issuer.Host + " /oauth/authorize", // the refused S256 request
		"authorize " + issuer.Host + " /oauth/authorize",
		"authorize " + issuer.Host + " /oauth/authorize",
		"token " + issuer.Host + " /oauth/token",
	}, hosts)
}

func TestNoChallengeAndNoResourceMetadata(t *testing.T) {
	f := mcplogintest.New(t, mcplogintest.Options{NoChallenge: true, ChallengeScope: "read"})
	assert.Nil(t, f.TLSConfig(), "plain http")
	assert.True(t, strings.HasPrefix(f.URL, "http://127.0.0.1:"))
	assert.Equal(t, "Bearer", mcp(t, f, "").header.Get("WWW-Authenticate"))
	origin := strings.TrimSuffix(f.URL, "/mcp")
	assert.Equal(t, http.StatusOK, get(t, client(f), origin+"/.well-known/oauth-protected-resource/mcp").status)

	g := mcplogintest.New(t, mcplogintest.Options{NoResourceMetadata: true, ChallengeScope: "read"})
	assert.Equal(t, `Bearer scope="read"`, mcp(t, g, "").header.Get("WWW-Authenticate"))
	origin = strings.TrimSuffix(g.URL, "/mcp")
	for _, p := range []string{"/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-protected-resource"} {
		assert.Equal(t, http.StatusNotFound, get(t, client(g), origin+p).status, p)
	}
	assert.Equal(t, http.StatusOK, get(t, client(g), serverMetadataURL(g.Issuer)).status, "it is its own authorization server")
	assert.Equal(t, 3, g.Requests().Discovery)
}

func TestSignInPage(t *testing.T) {
	f := mcplogintest.New(t, mcplogintest.Options{TLS: true, PublicClients: []string{"kojo"}})
	e := discover(t, f)
	cfg := config(f, e, "kojo", "", oauth2.AuthStyleInParams)
	u := cfg.AuthCodeURL("st", oauth2.S256ChallengeOption(oauth2.GenerateVerifier()), oauth2.SetAuthURLParam("resource", f.URL))
	page := get(t, client(f), u)
	require.Equal(t, http.StatusOK, page.status)
	assert.Equal(t, "text/html; charset=utf-8", page.header.Get("Content-Type"))
	assert.True(t, strings.HasPrefix(page.body, "<!DOCTYPE html>\n<html lang=\"en\">"))
	assert.Contains(t, page.body, `<form method="post" action="/authorize">`)
	assert.Contains(t, page.body, `>Sign in as kojo-bot</button>`)
	assert.Contains(t, page.body, `>Deny</button>`)
	for _, s := range []string{"<script", "src=", "href=", "url(", "@import"} {
		assert.NotContains(t, page.body, s, "no script and no external resource")
	}

	// The browser's post: the form's hidden fields and the button pressed.
	fields := url.Values{"decision": {"approve"}}
	for _, line := range strings.Split(page.body, "\n") {
		if strings.Contains(line, `type="hidden"`) {
			name := between(line, `name="`, `"`)
			fields.Set(name, between(line, `value="`, `"`))
		}
	}
	require.NotEmpty(t, fields.Get("request"))
	a := post(t, client(f), f.Issuer+"/authorize", fields)
	require.Equal(t, http.StatusSeeOther, a.status, a.body)
	cb, err := url.Parse(a.header.Get("Location"))
	require.NoError(t, err)
	assert.NotEmpty(t, cb.Query().Get("code"))

	again := post(t, client(f), f.Issuer+"/authorize", fields)
	assert.Equal(t, http.StatusBadRequest, again.status, "a sign-in is answered once")
	assert.Contains(t, again.body, "<!DOCTYPE html>")
	assert.Equal(t, 3, f.Requests().Authorize)
}

func between(s, from, to string) string {
	_, after, ok := strings.Cut(s, from)
	if !ok {
		return ""
	}
	v, _, _ := strings.Cut(after, to)
	return v
}

func TestFail(t *testing.T) {
	f := mcplogintest.New(t, mcplogintest.Options{TLS: true, PublicClients: []string{"kojo"}})
	c := client(f)
	e := discover(t, f)

	f.Fail("token", http.StatusServiceUnavailable, nil, `{"error":"temporarily_unavailable","error_description":"marker"}`, 2)
	for range 2 {
		a := post(t, c, e.token, url.Values{"grant_type": {"refresh_token"}})
		assert.Equal(t, http.StatusServiceUnavailable, a.status)
		assert.Equal(t, "application/json", a.header.Get("Content-Type"), "a body that is a JSON object")
		assert.Equal(t, "temporarily_unavailable", a.json(t)["error"])
	}
	a := post(t, c, e.token, url.Values{"grant_type": {"refresh_token"}, "client_id": {"kojo"}})
	assert.Equal(t, http.StatusBadRequest, a.status, "two times, then the endpoint answers itself")
	assert.Equal(t, "invalid_request", a.json(t)["error"])
	assert.Equal(t, 3, f.Requests().Token, "failed answers count")
	assert.Equal(t, 3, f.Requests().Refresh)

	challenge := `Bearer error="insufficient_scope", scope="write:issues"`
	f.Fail("mcp", http.StatusForbidden, http.Header{"WWW-Authenticate": {challenge}}, "", 1)
	a = mcp(t, f, "")
	assert.Equal(t, http.StatusForbidden, a.status)
	assert.Equal(t, challenge, a.header.Get("WWW-Authenticate"))
	assert.Equal(t, http.StatusUnauthorized, mcp(t, f, "").status)

	f.Fail("metadata", http.StatusNotFound, nil, "", 1)
	assert.Equal(t, http.StatusNotFound, get(t, c, serverMetadataURL(f.Issuer)).status)
	assert.Equal(t, http.StatusOK, get(t, c, serverMetadataURL(f.Issuer)).status)

	f.Fail("registration", http.StatusBadRequest, http.Header{"Content-Type": {"text/plain"}}, "marker", 1)
	a = postJSON(t, c, e.registration, map[string]any{"redirect_uris": []string{callback}})
	assert.Equal(t, "marker", a.body)
	assert.Equal(t, "text/plain", a.header.Get("Content-Type"))

	f.Fail("revocation", http.StatusInternalServerError, nil, "", 5)
	f.Fail("revocation", 0, nil, "", 0)
	assert.Equal(t, http.StatusOK, post(t, c, e.revocation, url.Values{"token": {"x"}, "client_id": {"kojo"}}).status,
		"times 0 takes the failure away")

	assert.Panics(t, func() { f.Fail("tokens", 500, nil, "", 1) }, "a name that is no endpoint")
}

func TestDelay(t *testing.T) {
	f := mcplogintest.New(t, mcplogintest.Options{TLS: true})
	c := client(f)
	const d = 300 * time.Millisecond
	f.Delay("metadata", d)
	start := time.Now()
	assert.Equal(t, http.StatusOK, get(t, c, serverMetadataURL(f.Issuer)).status)
	assert.GreaterOrEqual(t, time.Since(start), d)

	// With an hour's delay: a request is seen when it arrives, a client
	// that gives up gets nothing, and other endpoints do not wait (the
	// client's own 10 s timeout would fail them).
	f.Delay("metadata", time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, serverMetadataURL(f.Issuer), nil)
	require.NoError(t, err)
	gaveUp := make(chan error, 1)
	go func() {
		resp, err := client(f).Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		gaveUp <- err
	}()
	require.Eventually(t, func() bool { return f.Requests().Discovery == 2 }, 10*time.Second, 10*time.Millisecond)
	assert.Equal(t, http.StatusUnauthorized, mcp(t, f, "").status, "other endpoints do not wait")
	cancel()
	select {
	case err := <-gaveUp:
		require.Error(t, err, "a client that does not wait gets nothing")
	case <-time.After(10 * time.Second):
		t.Fatal("the delayed request did not end with its client")
	}

	f.Delay("metadata", 0)
	assert.Equal(t, http.StatusOK, get(t, c, serverMetadataURL(f.Issuer)).status, "the delay is gone")

	// Close does not wait for a delayed answer.
	g, err := mcplogintest.Start(mcplogintest.Options{})
	require.NoError(t, err)
	t.Cleanup(g.Close)
	g.Delay("token", time.Hour)
	go func() {
		if resp, err := client(g).Post(g.Issuer+"/token", "application/x-www-form-urlencoded", nil); err == nil {
			_ = resp.Body.Close()
		}
	}()
	require.Eventually(t, func() bool { return g.Requests().Token == 1 }, 5*time.Second, 10*time.Millisecond)
	closed := make(chan struct{})
	go func() { g.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close waited for a delayed answer")
	}
}

func TestRedirectFrom(t *testing.T) {
	f := mcplogintest.New(t, mcplogintest.Options{TLS: true})
	c := client(f)
	e := discover(t, f)
	const to = "https://elsewhere.test/token"
	f.RedirectFrom("token", to)
	a := post(t, c, e.token, url.Values{"grant_type": {"client_credentials"}})
	assert.Equal(t, http.StatusTemporaryRedirect, a.status, "307 keeps the method and the body")
	assert.Equal(t, to, a.header.Get("Location"))
	f.RedirectFrom("metadata", to)
	assert.Equal(t, http.StatusTemporaryRedirect, get(t, c, serverMetadataURL(f.Issuer)).status)
	f.RedirectFrom("token", "")
	f.RedirectFrom("metadata", "")
	assert.Equal(t, http.StatusOK, get(t, c, serverMetadataURL(f.Issuer)).status)
	assert.Equal(t, http.StatusUnauthorized, post(t, c, e.token, url.Values{"grant_type": {"client_credentials"}}).status)
}

func TestSetMetadata(t *testing.T) {
	f := mcplogintest.New(t, mcplogintest.Options{TLS: true})
	c := client(f)
	origin := strings.TrimSuffix(f.URL, "/mcp")
	f.SetMetadata(func(resource, server map[string]any) {
		resource["authorization_servers"] = []string{"https://auth.elsewhere.test"}
		server["token_endpoint"] = "https://elsewhere.test:8443/token"
		delete(server, "code_challenge_methods_supported")
	})
	prm := get(t, c, origin+"/.well-known/oauth-protected-resource/mcp").json(t)
	assert.Equal(t, []any{"https://auth.elsewhere.test"}, prm["authorization_servers"])
	asm := get(t, c, serverMetadataURL(f.Issuer)).json(t)
	assert.Equal(t, "https://elsewhere.test:8443/token", asm["token_endpoint"])
	assert.NotContains(t, asm, "code_challenge_methods_supported")
	assert.Equal(t, f.Issuer, asm["issuer"], "what fn leaves alone is served as before")

	f.SetMetadata(nil)
	asm = get(t, c, serverMetadataURL(f.Issuer)).json(t)
	assert.Equal(t, f.Issuer+"/token", asm["token_endpoint"])
	assert.Equal(t, []any{"S256"}, asm["code_challenge_methods_supported"])
}

func TestExpireAll(t *testing.T) {
	f := mcplogintest.New(t, mcplogintest.Options{TLS: true, Clients: map[string]string{"m2m": "m2m-secret-91c0"}})
	e := discover(t, f)
	id := register(t, f, e)
	tok := signIn(t, f, config(f, e, id, "", oauth2.AuthStyleInParams))
	cc, err := (&clientcredentials.Config{ClientID: "m2m", ClientSecret: "m2m-secret-91c0", TokenURL: e.token,
		EndpointParams: url.Values{"resource": {f.URL}}}).Token(withClient(f))
	require.NoError(t, err)

	f.ExpireAll()
	for _, at := range []string{tok.AccessToken, cc.AccessToken} {
		a := mcp(t, f, at)
		assert.Equal(t, http.StatusUnauthorized, a.status)
		assert.Contains(t, a.header.Get("WWW-Authenticate"), `error="invalid_token"`)
	}
	assert.Equal(t, 2, f.Requests().Unauthorized)

	a := refresh(t, f, e, id, tok.RefreshToken)
	require.Equal(t, http.StatusOK, a.status, "refresh tokens do not expire with it")
	assert.Equal(t, http.StatusOK, mcp(t, f, a.json(t)["access_token"].(string)).status, "tokens issued after it work")
	assert.False(t, f.Revoked())
}

func TestAccessTTL(t *testing.T) {
	f := mcplogintest.New(t, mcplogintest.Options{TLS: true, AccessTTL: 2500 * time.Millisecond, PublicClients: []string{"kojo"}})
	e := discover(t, f)
	tok := signIn(t, f, config(f, e, "kojo", "", oauth2.AuthStyleInParams))
	assert.EqualValues(t, 3, tok.Extra("expires_in"), "rounded up to whole seconds")
	assert.Equal(t, http.StatusOK, mcp(t, f, tok.AccessToken).status)

	// SetAccessTTL changes the tokens issued from then on, rounded as the
	// option is; 0 is an hour.
	f.SetAccessTTL(time.Hour + 1500*time.Millisecond)
	longer := signIn(t, f, config(f, e, "kojo", "", oauth2.AuthStyleInParams))
	assert.EqualValues(t, 3602, longer.Extra("expires_in"))
	f.SetAccessTTL(0)
	assert.EqualValues(t, 3600, signIn(t, f, config(f, e, "kojo", "", oauth2.AuthStyleInParams)).Extra("expires_in"))

	// tok.Expiry counts from when the answer arrived, after the fake's
	// clock started. A token issued before SetAccessTTL keeps its lifetime.
	time.Sleep(time.Until(tok.Expiry) + 100*time.Millisecond)
	assert.Equal(t, http.StatusUnauthorized, mcp(t, f, tok.AccessToken).status)
	assert.Equal(t, http.StatusOK, mcp(t, f, longer.AccessToken).status)
}

func TestEcho(t *testing.T) {
	f := mcplogintest.New(t, mcplogintest.Options{TLS: true, PublicClients: []string{"kojo"}})
	e := discover(t, f)
	tok := signIn(t, f, config(f, e, "kojo", "", oauth2.AuthStyleInParams))
	res := call(t, f, tok.AccessToken, "echo")
	assert.Contains(t, res.Text, "authorization: Bearer "+tok.AccessToken)
	assert.Contains(t, res.Text, "url: "+f.URL)
}

// clientCert makes a self-signed client certificate.
func clientCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(7),
		Subject:      pkix.Name{CommonName: "kojo"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func TestPeerCertificates(t *testing.T) {
	cert := clientCert(t)
	withCert := func(f *mcplogintest.Server) *http.Client {
		c := client(f)
		cfg := f.TLSConfig()
		cfg.Certificates = []tls.Certificate{cert}
		c.Transport = &http.Transport{TLSClientConfig: cfg}
		return c
	}

	f := mcplogintest.New(t, mcplogintest.Options{TLS: true, SeparateIssuer: true, MCPWantsClientCert: true, IssuerWantsClientCert: true})
	origin := strings.TrimSuffix(f.URL, "/mcp")
	assert.Equal(t, http.StatusOK, get(t, withCert(f), origin+"/.well-known/oauth-protected-resource/mcp").status)
	assert.Equal(t, http.StatusOK, get(t, client(f), serverMetadataURL(f.Issuer)).status)
	mcpN, issuerN := f.PeerCertificates()
	assert.Equal(t, 1, mcpN)
	assert.Zero(t, issuerN)
	seen := f.Seen()
	require.Len(t, seen, 2)
	assert.True(t, seen[0].ClientCert)
	assert.Equal(t, "resource_metadata", seen[0].Endpoint)
	assert.False(t, seen[1].ClientCert)
	assert.Equal(t, "server_metadata", seen[1].Endpoint)

	g := mcplogintest.New(t, mcplogintest.Options{TLS: true, IssuerWantsClientCert: true})
	assert.Equal(t, http.StatusOK, get(t, withCert(g), serverMetadataURL(g.Issuer)).status)
	mcpN, issuerN = g.PeerCertificates()
	assert.Equal(t, 1, mcpN, "one listener for both")
	assert.Equal(t, 1, issuerN)

	h := mcplogintest.New(t, mcplogintest.Options{TLS: true})
	assert.Equal(t, http.StatusOK, get(t, withCert(h), serverMetadataURL(h.Issuer)).status)
	mcpN, issuerN = h.PeerCertificates()
	assert.Zero(t, mcpN+issuerN, "a listener that does not ask gets none")

	_, err := mcplogintest.Start(mcplogintest.Options{MCPWantsClientCert: true})
	require.Error(t, err, "a client certificate needs TLS")
}

func TestSeenAndTokensWhileRequestsRun(t *testing.T) {
	f := mcplogintest.New(t, mcplogintest.Options{TLS: true, PublicClients: []string{"kojo"}})
	e := discover(t, f)
	cfg := config(f, e, "kojo", "", oauth2.AuthStyleInParams)
	// flow signs in without testify, which must not stop a test from another
	// goroutine.
	flow := func() (*oauth2.Token, error) {
		v := oauth2.GenerateVerifier()
		cb, err := f.Approve(context.Background(), cfg.AuthCodeURL("st",
			oauth2.S256ChallengeOption(v), oauth2.SetAuthURLParam("resource", f.URL)))
		if err != nil {
			return nil, err
		}
		return cfg.Exchange(withClient(f), cb.Query().Get("code"),
			oauth2.VerifierOption(v), oauth2.SetAuthURLParam("resource", f.URL))
	}
	var wg sync.WaitGroup
	tokens := make(chan *oauth2.Token, 8)
	errs := make(chan error, 8)
	for range 8 {
		wg.Go(func() {
			tok, err := flow()
			if err != nil {
				errs <- err
				return
			}
			tokens <- tok
		})
	}
	stop := make(chan struct{})
	reading := make(chan struct{})
	go func() {
		defer close(reading)
		for {
			select {
			case <-stop:
				return
			default:
				for _, r := range f.Seen() {
					r.Header.Set("X-Mutated", "1")
					r.Form.Set("x", "1")
				}
				_ = f.Tokens()
				_ = f.Requests()
			}
		}
	}()
	wg.Wait()
	close(stop)
	<-reading
	close(tokens)
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	all := f.Tokens()
	n := 0
	for tok := range tokens {
		n++
		assert.Contains(t, all, tok.AccessToken)
		assert.Contains(t, all, tok.RefreshToken)
	}
	assert.Equal(t, 8, n)
	for _, r := range f.Seen() {
		assert.Empty(t, r.Header.Get("X-Mutated"), "Seen returns copies")
	}
	tokenRequests := 0
	for _, r := range f.Seen() {
		if r.Endpoint == "token" {
			tokenRequests++
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, "authorization_code", r.Form.Get("grant_type"))
			assert.NotEmpty(t, r.Form.Get("code_verifier"), "secrets are kept")
		}
	}
	assert.Equal(t, 8, tokenRequests)
	assert.Equal(t, 8, f.Requests().Token)
	assert.Equal(t, 16, f.Requests().Authorize, "a page and a post each")
}

func TestStartAndClose(t *testing.T) {
	f, err := mcplogintest.Start(mcplogintest.Options{IDToken: map[string]any{"preferred_username": "kojo-bot"}})
	require.NoError(t, err)
	assert.Equal(t, http.StatusUnauthorized, mcp(t, f, "").status)
	f.Close()
	f.Close()
	_, err = client(f).Get(f.URL)
	require.Error(t, err, "nothing listens after Close")
}

// TestRepeatedParameters: a parameter sent more than once is refused at
// each endpoint that reads parameters (RFC 6749 §3.1), not only resource.
func TestRepeatedParameters(t *testing.T) {
	f := mcplogintest.New(t, mcplogintest.Options{TLS: true, PublicClients: []string{"kojo"}})
	a := post(t, client(f), f.Issuer+"/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"a", "b"}, "client_id": {"kojo"}})
	assert.Equal(t, http.StatusBadRequest, a.status)
	assert.Equal(t, "invalid_request", a.json(t)["error"])
	assert.Contains(t, a.json(t)["error_description"], "refresh_token")

	a = post(t, client(f), f.Issuer+"/revoke", url.Values{"token": {"a", "b"}, "client_id": {"kojo"}})
	assert.Equal(t, http.StatusBadRequest, a.status)
	assert.Equal(t, "invalid_request", a.json(t)["error"])

	a = get(t, client(f), f.Issuer+"/authorize?response_type=code&client_id=kojo&scope=a&scope=b")
	assert.Equal(t, http.StatusBadRequest, a.status)
	assert.Contains(t, a.body, "scope")
}

// TestDelayEndedByTheClientGivesNoAnswer: a client that gives up during a
// Delay gets nothing, not net/http's empty 200 for a handler that returns
// without writing. A half-closed connection cancels the request's context
// as a closing TLS connection does, and the answer must not come back
// through the gap before the socket closes.
func TestDelayEndedByTheClientGivesNoAnswer(t *testing.T) {
	f := mcplogintest.New(t, mcplogintest.Options{})
	f.Delay("resource_metadata", time.Minute)
	u, err := url.Parse(f.URL)
	require.NoError(t, err)
	conn, err := net.Dial("tcp", u.Host)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = io.WriteString(conn, "GET /.well-known/oauth-protected-resource HTTP/1.1\r\nHost: "+u.Host+"\r\n\r\n")
	require.NoError(t, err)
	require.NoError(t, conn.(*net.TCPConn).CloseWrite())
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	got, err := io.ReadAll(conn)
	assert.Empty(t, string(got), "no answer at all")
	assert.NoError(t, err)
}
