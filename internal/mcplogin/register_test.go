package mcplogin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcplogin/mcplogintest"
	"github.com/xavidop/kojo/internal/store"
)

// clientSecret is the secret of the oauth_client credential crm-app.
const clientSecret = "crm-client-secret-0123456789"

func oauthClients() map[string]config.NamedCredential {
	return map[string]config.NamedCredential{
		"crm-app": {Type: config.CredentialOAuthClient, ClientID: "crm-client", Value: clientSecret,
			TokenHosts: []string{"auth.crm.example"}, Hosts: []string{"mcp.crm.example"}},
		"docs-key": {Value: "docs-key-0123456789", Hosts: []string{"mcp.crm.example"}},
	}
}

func TestClientFor(t *testing.T) {
	ctx := context.Background()
	crm := "https://mcp.crm.example/mcp"
	onCRM := func(methods ...string) *discovery {
		return &discovery{Resource: crm, Issuer: "https://auth.crm.example", TokenEndpoint: "https://auth.crm.example/token", TokenAuthMethods: methods}
	}
	for _, tc := range []struct {
		name      string
		public    string
		srv       config.MCPServer
		d         *discovery
		want      oauthClient
		kind      Kind
		words     []string
		forbidden []string
	}{
		{name: "client, Basic when listed", srv: oauthEntry(crm, config.MCPOAuth{Client: "crm-app"}),
			d:    onCRM("client_secret_post", "client_secret_basic"),
			want: oauthClient{ID: "crm-client", Secret: clientSecret, Registration: store.MCPRegClient, AuthStyle: oauth2.AuthStyleInHeader}},
		{name: "client, Basic when nothing is listed (RFC 8414's default)", srv: oauthEntry(crm, config.MCPOAuth{Client: "crm-app"}),
			d:    onCRM(),
			want: oauthClient{ID: "crm-client", Secret: clientSecret, Registration: store.MCPRegClient, AuthStyle: oauth2.AuthStyleInHeader}},
		{name: "client, in the form when Basic is not listed", srv: oauthEntry(crm, config.MCPOAuth{Client: "crm-app"}),
			d:    onCRM("client_secret_post"),
			want: oauthClient{ID: "crm-client", Secret: clientSecret, Registration: store.MCPRegClient, AuthStyle: oauth2.AuthStyleInParams}},
		{name: "client whose token endpoint is not in token_hosts", srv: oauthEntry(crm, config.MCPOAuth{Client: "crm-app"}),
			d:    &discovery{Resource: crm, Issuer: "https://auth.evil.example", TokenEndpoint: "https://auth.evil.example/token"},
			kind: Refused, words: []string{"auth.evil.example", "crm-app", "token_hosts"}, forbidden: []string{clientSecret}},
		{name: "client whose token endpoint is on a port token_hosts does not list", srv: oauthEntry(crm, config.MCPOAuth{Client: "crm-app"}),
			d:    &discovery{Resource: crm, Issuer: "https://auth.crm.example:8443", TokenEndpoint: "https://auth.crm.example:8443/token"},
			kind: Refused, words: []string{"auth.crm.example:8443", "crm-app"}},
		{name: "client whose token endpoint takes neither Basic nor the form", srv: oauthEntry(crm, config.MCPOAuth{Client: "crm-app"}),
			d:    onCRM("private_key_jwt", "none"),
			kind: Refused, words: []string{"client_secret_basic", "client_secret_post", "crm-app", "crm"}, forbidden: []string{clientSecret}},
		{name: "client whose token endpoint's host is not printable", srv: oauthEntry(crm, config.MCPOAuth{Client: "crm-app"}),
			d:    &discovery{Resource: crm, Issuer: "https://auth.crm.example", TokenEndpoint: "https://%E2%80%A8auth.crm.example/token"},
			kind: Refused, words: []string{"%E2%80%A8auth.crm.example", "token_hosts"}, forbidden: []string{"\u2028", clientSecret}},
		{name: "client whose token endpoint's host has the Kelvin sign", srv: oauthEntry(crm, config.MCPOAuth{Client: "crm-app"}),
			d:    &discovery{Resource: crm, Issuer: "https://auth.crm.example", TokenEndpoint: "https://%E2%84%AAauth.crm.example/token"},
			kind: Refused, words: []string{"may not be sent to %E2%84%AAauth.crm.example:", "token_hosts"}, forbidden: []string{"kauth", clientSecret}},
		{name: "client whose server is not in hosts", srv: oauthEntry("https://mcp.other.example/mcp", config.MCPOAuth{Client: "crm-app"}),
			d:    onCRM(),
			kind: Refused, words: []string{"mcp.other.example", "crm-app", "credentials.crm-app.hosts"}, forbidden: []string{clientSecret}},
		{name: "client whose server's host is not printable", srv: oauthEntry("https://%E2%80%A8mcp.crm.example/mcp", config.MCPOAuth{Client: "crm-app"}),
			d:    onCRM(),
			kind: Refused, words: []string{"has the host %E2%80%A8mcp.crm.example,", "write an internationalized name in its xn-- form"}, forbidden: []string{"\u2028", clientSecret}},
		{name: "client whose server's host has a capital I with a dot", srv: oauthEntry("https://%C4%B0mcp.crm.example/mcp", config.MCPOAuth{Client: "crm-app"}),
			d:    onCRM(),
			kind: Refused, words: []string{"has the host %C4%B0mcp.crm.example,", "write an internationalized name in its xn-- form"}, forbidden: []string{"imcp", clientSecret}},
		{name: "client that is not a credential", srv: oauthEntry(crm, config.MCPOAuth{Client: "nope"}),
			d: onCRM(), kind: NotFound, words: []string{"nope"}},
		{name: "client of another type", srv: oauthEntry(crm, config.MCPOAuth{Client: "docs-key"}),
			d: onCRM(), kind: Refused, words: []string{"docs-key", "oauth_client"}},
		{name: "client_id", srv: oauthEntry(crm, config.MCPOAuth{ClientID: "public-client"}),
			d:    onCRM("client_secret_basic"),
			want: oauthClient{ID: "public-client", Registration: store.MCPRegManual, AuthStyle: oauth2.AuthStyleInParams}},
		{name: "auto with documents and an https public_url", public: publicURL,
			srv:  oauthEntry(crm, config.MCPOAuth{}),
			d:    &discovery{Resource: crm, Issuer: "https://auth.crm.example", TokenEndpoint: "https://auth.crm.example/token", ClientDocuments: true, RegistrationEndpoint: "https://auth.crm.example/register"},
			want: oauthClient{ID: publicURL + "/mcp/oauth/client.json", Registration: store.MCPRegDocument, AuthStyle: oauth2.AuthStyleInParams}},
		{name: "auto with neither", public: publicURL, srv: oauthEntry(crm, config.MCPOAuth{}), d: onCRM(),
			kind: Refused, words: []string{"the authorization server registers no client by itself: register one by hand and set client_id"}},
		{name: "auto with documents only, and an http public_url", public: "http://kojo.test", srv: oauthEntry(crm, config.MCPOAuth{}),
			d:    &discovery{Resource: crm, Issuer: "https://auth.crm.example", TokenEndpoint: "https://auth.crm.example/token", ClientDocuments: true},
			kind: Refused, words: []string{"crm", "reads client ID metadata documents", "an https server.public_url", "register a client by hand and set client_id"},
			forbidden: []string{noClient}},
		{name: "document without documents", public: publicURL, srv: oauthEntry(crm, config.MCPOAuth{Registration: config.RegistrationDocument}),
			d: onCRM(), kind: Refused, words: []string{"client ID metadata documents"}},
		{name: "document with an http public_url", public: "http://kojo.test", srv: oauthEntry(crm, config.MCPOAuth{Registration: config.RegistrationDocument}),
			d:    &discovery{Resource: crm, Issuer: "https://auth.crm.example", TokenEndpoint: "https://auth.crm.example/token", ClientDocuments: true},
			kind: Refused, words: []string{"https", "server.public_url"}},
		{name: "document without a public_url", srv: oauthEntry(crm, config.MCPOAuth{Registration: config.RegistrationDocument}),
			d:    &discovery{Resource: crm, Issuer: "https://auth.crm.example", TokenEndpoint: "https://auth.crm.example/token", ClientDocuments: true},
			kind: Refused, words: []string{"server.public_url"}},
		{name: "dynamic without a registration endpoint", public: publicURL, srv: oauthEntry(crm, config.MCPOAuth{Registration: config.RegistrationDynamic}),
			d:    &discovery{Resource: crm, Issuer: "https://auth.crm.example", TokenEndpoint: "https://auth.crm.example/token", ClientDocuments: true},
			kind: Refused, words: []string{"registration endpoint"}},
		{name: "dynamic without a public_url", srv: oauthEntry(crm, config.MCPOAuth{Registration: config.RegistrationDynamic}),
			d:    &discovery{Resource: crm, Issuer: "https://auth.crm.example", TokenEndpoint: "https://auth.crm.example/token", RegistrationEndpoint: "https://auth.crm.example/register"},
			kind: Refused, words: []string{"server.public_url"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := testResolver(Deps{Credentials: oauthClients(), PublicURL: tc.public})
			got, reg, err := r.clientFor(ctx, "crm", tc.srv, tc.d, nil)
			if tc.kind != 0 {
				require.Error(t, err)
				assert.Equal(t, tc.kind, KindOf(err))
				for _, w := range tc.words {
					assert.Contains(t, Message(err), w)
				}
				for _, w := range tc.forbidden {
					assert.NotContains(t, Message(err), w)
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			assert.Nil(t, reg, "nothing is registered")
		})
	}

	t.Run("auto with an http public_url registers", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{TLS: true, ClientDocuments: true})
		r, _ := tlsResolver(fake, Deps{PublicURL: "http://kojo.test"})
		srv := oauthEntry(fake.URL, config.MCPOAuth{})
		d, err := r.discover(ctx, "tracker", srv)
		require.NoError(t, err)
		require.True(t, d.ClientDocuments)

		got, reg, err := r.clientFor(ctx, "tracker", srv, d, nil)
		require.NoError(t, err)
		assert.Equal(t, store.MCPRegDynamic, got.Registration)
		require.NotNil(t, reg)
		assert.Equal(t, "http://kojo.test/mcp/oauth/callback", reg.Redirect)
		assert.Equal(t, 1, fake.Requests().Registration)
	})

	t.Run("auto with documents and an https public_url registers nothing", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{TLS: true, ClientDocuments: true})
		r, _ := tlsResolver(fake, Deps{})
		srv := oauthEntry(fake.URL, config.MCPOAuth{})
		d, err := r.discover(ctx, "tracker", srv)
		require.NoError(t, err)

		got, reg, err := r.clientFor(ctx, "tracker", srv, d, nil)
		require.NoError(t, err)
		assert.Equal(t, oauthClient{ID: publicURL + "/mcp/oauth/client.json", Registration: store.MCPRegDocument, AuthStyle: oauth2.AuthStyleInParams}, got)
		assert.Nil(t, reg)
		assert.Zero(t, fake.Requests().Registration)
	})
}

func TestDynamicRegistration(t *testing.T) {
	ctx := context.Background()
	fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
	r, _ := tlsResolver(fake, Deps{})
	srv := oauthEntry(fake.URL, config.MCPOAuth{Registration: config.RegistrationDynamic})
	d, err := r.discover(ctx, "tracker", srv)
	require.NoError(t, err)

	got, reg, err := r.clientFor(ctx, "tracker", srv, d, nil)
	require.NoError(t, err)
	require.NotNil(t, reg)
	assert.Equal(t, store.MCPRegDynamic, got.Registration)
	assert.True(t, strings.HasPrefix(got.ID, "client-"), got.ID)
	assert.Empty(t, got.Secret)
	assert.Equal(t, oauth2.AuthStyleInParams, got.AuthStyle)
	assert.Equal(t, registration{Issuer: fake.Issuer, Redirect: publicURL + "/mcp/oauth/callback", ClientID: got.ID, AuthMethod: "none"}, *reg)

	var asked map[string]any
	for _, s := range fake.Seen() {
		if s.Endpoint == "registration" {
			require.NoError(t, json.Unmarshal([]byte(s.Body), &asked))
			assert.Equal(t, "application/json", s.Header.Get("Content-Type"))
		}
	}
	require.NotNil(t, asked)
	assert.Equal(t, "none", asked["token_endpoint_auth_method"])
	assert.Equal(t, "kōjō", asked["client_name"])
	assert.Equal(t, []any{publicURL + "/mcp/oauth/callback"}, asked["redirect_uris"])
	assert.Equal(t, []any{"authorization_code", "refresh_token"}, asked["grant_types"])
	assert.Equal(t, []any{"code"}, asked["response_types"])

	t.Run("a kept registration for the same issuer and redirect is reused", func(t *testing.T) {
		again, kept, err := r.clientFor(ctx, "tracker", srv, d, reg)
		require.NoError(t, err)
		assert.Equal(t, got, again)
		assert.Same(t, reg, kept)
		assert.Equal(t, 1, fake.Requests().Registration)
	})

	t.Run("one for another issuer is not", func(t *testing.T) {
		other := *reg
		other.Issuer = "https://auth.other.example"
		again, kept, err := r.clientFor(ctx, "tracker", srv, d, &other)
		require.NoError(t, err)
		assert.NotEqual(t, other.ClientID, again.ID)
		assert.Equal(t, fake.Issuer, kept.Issuer)
		assert.Equal(t, 2, fake.Requests().Registration)
	})

	t.Run("nor one for another redirect address", func(t *testing.T) {
		other := *reg
		other.Redirect = "https://old.kojo.test/mcp/oauth/callback"
		_, kept, err := r.clientFor(ctx, "tracker", srv, d, &other)
		require.NoError(t, err)
		assert.Equal(t, publicURL+"/mcp/oauth/callback", kept.Redirect)
		assert.Equal(t, 3, fake.Requests().Registration)
	})

	t.Run("a client that was given a secret", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
		// An authorization server that registers a client with a secret
		// although none was asked for.
		fake.Fail("registration", http.StatusCreated, nil,
			`{"client_id":"confidential-1","client_secret":"cs-0123456789abcdef","token_endpoint_auth_method":"client_secret_post"}`, 1)
		r, log := tlsResolver(fake, Deps{})
		srv := oauthEntry(fake.URL, config.MCPOAuth{Registration: config.RegistrationDynamic})
		d, err := r.discover(ctx, "tracker", srv)
		require.NoError(t, err)

		got, reg, err := r.clientFor(ctx, "tracker", srv, d, nil)
		require.NoError(t, err)
		assert.Equal(t, oauthClient{ID: "confidential-1", Secret: "cs-0123456789abcdef", Registration: store.MCPRegDynamic, AuthStyle: oauth2.AuthStyleInParams}, got)
		assert.Equal(t, "client_secret_post", reg.AuthMethod)
		again, _, err := r.clientFor(ctx, "tracker", srv, d, reg)
		require.NoError(t, err)
		assert.Equal(t, got, again, "a reused registration authenticates as it registered")
		assert.NotContains(t, log.String(), "cs-0123456789abcdef")
	})
}

func TestRegistrationErrorBodyIsNotReported(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		status int
		header http.Header
		body   string
		marker string
		words  []string
	}{
		{name: "an OAuth error", status: http.StatusBadRequest, marker: "marker-7c1e",
			body:  `{"error":"invalid_client_metadata","error_description":"marker-7c1e"}`,
			words: []string{"400", "invalid_client_metadata"}},
		{name: "a body that is not JSON", status: http.StatusBadRequest, marker: "marker-2b9f",
			header: http.Header{"Content-Type": {"text/plain"}}, body: "no JSON here: marker-2b9f",
			words: []string{"400"}},
		{name: "a server error", status: http.StatusInternalServerError, marker: "marker-44aa",
			header: http.Header{"Content-Type": {"text/html"}}, body: "<p>marker-44aa</p>",
			words: []string{"500"}},
		{name: "a code that is not one", status: http.StatusBadRequest, marker: "marker-9c0e",
			body:  `{"error":"marker-9c0e"}`,
			words: []string{"400"}},
		{name: "a success that is not JSON", status: http.StatusCreated, marker: "marker-61d3",
			body: `{"client_id": marker-61d3`},
		{name: "a success without a client ID", status: http.StatusCreated, marker: "marker-8f2c",
			body: `{"client_name":"marker-8f2c"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
			fake.Fail("registration", tc.status, tc.header, tc.body, 1)
			r, log := tlsResolver(fake, Deps{})
			srv := oauthEntry(fake.URL, config.MCPOAuth{Registration: config.RegistrationDynamic})
			d, err := r.discover(ctx, "tracker", srv)
			require.NoError(t, err)

			_, _, err = r.clientFor(ctx, "tracker", srv, d, nil)
			require.Error(t, err)
			assert.Equal(t, Upstream, KindOf(err))
			for _, w := range tc.words {
				assert.Contains(t, Message(err), w)
				assert.Contains(t, log.String(), w)
			}
			for e := error(err); e != nil; e = errors.Unwrap(e) {
				assert.NotContains(t, e.Error(), tc.marker)
			}
			assert.NotContains(t, log.String(), tc.marker)
			assert.Contains(t, log.String(), "server=tracker")
		})
	}
}

func TestAnAnswerOver64KiBIsRefused(t *testing.T) {
	ctx := context.Background()
	fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
	// A registration answer of 70 KiB: under the 1 MiB metadata is read up
	// to, over the 64 KiB of a token or registration answer.
	fake.Fail("registration", http.StatusCreated, nil,
		`{"client_id":"big-1","client_name":"`+strings.Repeat("x", 70<<10)+`"}`, 1)
	r, _ := tlsResolver(fake, Deps{})
	srv := oauthEntry(fake.URL, config.MCPOAuth{Registration: config.RegistrationDynamic})
	d, err := r.discover(ctx, "tracker", srv)
	require.NoError(t, err)

	_, _, err = r.clientFor(ctx, "tracker", srv, d, nil)
	require.Error(t, err)
	assert.Equal(t, Upstream, KindOf(err))
	assert.Contains(t, Message(err), "64 KiB")
}

func TestRegisteredClientIDIsBounded(t *testing.T) {
	ctx := context.Background()
	for _, id := range []string{strings.Repeat("c", 513), "client\x01id"} {
		fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
		b, err := json.Marshal(map[string]string{"client_id": id})
		require.NoError(t, err)
		fake.Fail("registration", http.StatusCreated, nil, string(b), 1)
		r, _ := tlsResolver(fake, Deps{})
		srv := oauthEntry(fake.URL, config.MCPOAuth{Registration: config.RegistrationDynamic})
		d, err := r.discover(ctx, "tracker", srv)
		require.NoError(t, err)
		_, _, err = r.clientFor(ctx, "tracker", srv, d, nil)
		require.Error(t, err)
		assert.Equal(t, Upstream, KindOf(err))
		assert.NotContains(t, Message(err), id)
	}
}

func TestClientDocument(t *testing.T) {
	r, _ := testResolver(Deps{PublicURL: publicURL})
	doc := r.ClientDocument()
	var got map[string]any
	require.NoError(t, json.Unmarshal(doc, &got))
	assert.Equal(t, map[string]any{
		"client_id":                  publicURL + "/mcp/oauth/client.json",
		"client_name":                "kōjō",
		"redirect_uris":              []any{publicURL + "/mcp/oauth/callback"},
		"token_endpoint_auth_method": "none",
		"grant_types":                []any{"authorization_code", "refresh_token"},
		"response_types":             []any{"code"},
	}, got)
	assert.Equal(t, publicURL+"/mcp/oauth/client.json", r.documentURL())
	assert.Equal(t, publicURL+"/mcp/oauth/callback", r.redirectURL())

	for _, p := range []string{publicURL + "/", publicURL + "//"} {
		slash, _ := testResolver(Deps{PublicURL: p})
		assert.Equal(t, string(doc), string(slash.ClientDocument()), p)
	}

	under, _ := testResolver(Deps{PublicURL: "https://example.test/kojo/"})
	assert.Equal(t, "https://example.test/kojo/mcp/oauth/client.json", under.documentURL())
	assert.Equal(t, "https://example.test/kojo/mcp/oauth/callback", under.redirectURL())

	none, _ := testResolver(Deps{})
	assert.Nil(t, none.ClientDocument(), "no public_url, no document")
}
