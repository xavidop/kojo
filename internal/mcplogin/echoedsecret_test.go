package mcplogin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcplogin/mcplogintest"
	"github.com/xavidop/kojo/internal/store"
)

// unsignedIDToken is an ID token of claims with alg none, as accountOf
// reads one.
func unsignedIDToken(t *testing.T, claims map[string]any) string {
	t.Helper()
	body, err := json.Marshal(claims)
	require.NoError(t, err)
	return base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`)) + "." + base64.RawURLEncoding.EncodeToString(body) + "."
}

// tokenAnswer is a token endpoint's answer of the access and refresh
// tokens given, with the extra members.
func tokenAnswer(t *testing.T, access, refresh string, extra map[string]any) string {
	t.Helper()
	a := map[string]any{"access_token": access, "token_type": "Bearer", "expires_in": 3600, "refresh_token": refresh}
	for k, v := range extra {
		a[k] = v
	}
	b, err := json.Marshal(a)
	require.NoError(t, err)
	return string(b)
}

// A 403 whose scope holds a secret of the login (the bearer token the
// request carried, the refresh token) is noted in the fixed words alone:
// the row, which every page and API answer reads, never holds the token.
func TestAScopeNoteThatHoldsTheLoginsTokenIsNotKept(t *testing.T) {
	for _, tc := range []struct {
		name  string
		scope func(s sealedLogin) string
	}{
		{"the access token", func(s sealedLogin) string { return s.AccessToken }},
		{"the access token among scopes", func(s sealedLogin) string { return "read " + s.AccessToken + " write" }},
		{"the refresh token", func(s sealedLogin) string { return s.RefreshToken }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, _ := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
			c, _ := e.works(t, "the dial")
			s := e.sealed(t, e.row(t))
			require.NotEmpty(t, s.RefreshToken)
			e.fake.Fail("mcp", http.StatusForbidden, http.Header{"WWW-Authenticate": {`Bearer error="insufficient_scope", scope="` + tc.scope(s) + `"`}}, "", 1)
			_, err := c.Call(context.Background(), "whoami", nil)
			require.Error(t, err)

			row := e.row(t)
			assert.Equal(t, moreScope, row.LastFailure)
			st, err := e.r.State(context.Background(), store.ScopeOrg, "tracker", e.srv())
			require.NoError(t, err)
			assert.Equal(t, moreScope, st.LastFailure)
			plain := *row
			plain.Sealed = nil
			b, err := json.Marshal(plain)
			require.NoError(t, err)
			e.noSecretIn(t, "the row", b)
			e.noSecretIn(t, "the log", e.log.Bytes())
		})
	}
}

// A client credentials token's 403 is logged; a scope that holds the token
// is logged in the fixed words alone.
func TestAClientCredentialsScopeNoteThatHoldsTheTokenIsNotLogged(t *testing.T) {
	e := newClientCreds(t, mcplogintest.Options{}, config.MCPOAuth{})
	c, _ := e.works(t, "the dial")
	var token string
	for _, tok := range e.fake.Tokens() {
		if strings.HasPrefix(tok, "at-") {
			token = tok
		}
	}
	require.NotEmpty(t, token)
	e.fake.Fail("mcp", http.StatusForbidden, http.Header{"WWW-Authenticate": {`Bearer error="insufficient_scope", scope="` + token + `"`}}, "", 1)
	_, err := c.Call(context.Background(), "whoami", nil)
	require.Error(t, err)
	assert.Contains(t, e.log.String(), moreScope)
	assert.NotContains(t, e.log.String(), token)
}

// The scope a token answer grants and the account its ID token names are
// kept without what holds one of the login's secrets: a scope token that
// is a token is left out, and a claim that holds one (even beyond the
// characters shown) is passed over for the next.
func TestGrantedScopeAndAccountThatHoldATokenAreNotKept(t *testing.T) {
	const access, refresh = "kept_access_token_1", "kept_refresh_token_1"
	e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	e.fake.Fail("token", http.StatusOK, nil, tokenAnswer(t, access, refresh, map[string]any{
		"scope": "read " + access + " write:issues " + refresh,
		"id_token": unsignedIDToken(t, map[string]any{
			"email":              access,
			"preferred_username": strings.Repeat("a", 70) + refresh,
			"name":               "Ana Example",
		}),
	}), 1)
	e.connect(t)

	row := e.row(t)
	assert.Equal(t, []string{"read", "write:issues"}, row.Scopes)
	assert.Equal(t, "Ana Example", row.Account)
	plain := *row
	plain.Sealed = nil
	b, err := json.Marshal(plain)
	require.NoError(t, err)
	assert.NotContains(t, string(b), "kept_")
	entries, err := e.st.ListAudit(context.Background(), store.AuditFilter{Action: "mcp.login"})
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.NotContains(t, string(entries[0].Detail), "kept_")
	assert.Contains(t, string(entries[0].Detail), "write:issues")
}

// An ID token whose every claim holds a token names no account.
func TestAnAccountThatIsATokenIsNotKept(t *testing.T) {
	const access, refresh = "kept_access_token_2", "kept_refresh_token_2"
	e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	e.fake.Fail("token", http.StatusOK, nil, tokenAnswer(t, access, refresh, map[string]any{
		"id_token": unsignedIDToken(t, map[string]any{"sub": access}),
	}), 1)
	e.connect(t)
	assert.Empty(t, e.row(t).Account)
}

// A refresh refused with an error code that is one of the secrets the
// request carried does not repeat it: the row's last failure, the dial's
// error and the log say the status alone.
func TestARefreshErrorCodeThatIsATokenIsNotRepeated(t *testing.T) {
	for _, code := range []string{"kept_refresh_token_c", "kept_access_token_c"} {
		t.Run(code, func(t *testing.T) {
			e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
			e.fake.Fail("token", http.StatusOK, nil, tokenAnswer(t, "kept_access_token_c", "kept_refresh_token_c", nil), 1)
			e.connect(t)
			e.pastExpiry(t)
			e.fake.Fail("token", http.StatusBadRequest, nil, `{"error":"`+code+`"}`, 1)
			_, _, err := e.dial(context.Background(), t)
			require.Error(t, err)
			assert.NotContains(t, Message(err), "kept_")
			assert.Contains(t, Message(err), "400")
			assert.Equal(t, refreshFailed+"the provider answered HTTP 400", e.row(t).LastFailure)
			assert.NotContains(t, e.log.String(), "kept_")
		})
	}
}

// A registration whose client ID holds the client secret it gave is
// refused: the ID is in the authorize address and on every page.
func TestARegistrationWhoseClientIDHoldsItsSecretIsRefused(t *testing.T) {
	ctx := context.Background()
	fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
	fake.Fail("registration", http.StatusCreated, nil,
		`{"client_id":"cid-kept_client_secret_4","client_secret":"kept_client_secret_4","token_endpoint_auth_method":"client_secret_post"}`, 1)
	r, log := tlsResolver(fake, Deps{})
	srv := oauthEntry(fake.URL, config.MCPOAuth{Registration: config.RegistrationDynamic})
	d, err := r.discover(ctx, "tracker", srv)
	require.NoError(t, err)
	_, _, err = r.clientFor(ctx, "tracker", srv, d, nil)
	require.Error(t, err)
	assert.Equal(t, Upstream, KindOf(err))
	assert.NotContains(t, Message(err), "kept_")
	assert.NotContains(t, log.String(), "kept_")
}
