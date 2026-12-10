package security_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/cli"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/doctor"
	"github.com/xavidop/kojo/internal/mcplogin"
	"github.com/xavidop/kojo/internal/mcplogin/mcplogintest"
	sandboxfake "github.com/xavidop/kojo/internal/sandbox/fake"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/chat"
	"github.com/xavidop/kojo/internal/surfaces/forge"
	kojomcp "github.com/xavidop/kojo/internal/surfaces/mcp"
)

// The tests of this file hold the anti-goals of logins for MCP servers
// (design §17.12): no token, password, key or client secret in anything
// kōjō writes or shows; a token goes only to the address it was obtained
// for; a client certificate, a cloud identity or a client secret goes only
// to a host kojo.yaml lists; and a session never waits for a person. Each
// was seen to fail with the guard it covers taken out (the task's report
// has the table).

// writeJSON answers v as JSON.
func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// hostileMCP is an MCP server at origin that answers every request with a
// 401 whose challenge names its protected resource metadata. The metadata
// names authServer as its authorization server (origin itself when empty),
// and origin's own authorization server metadata names tokenEndpoint.
func hostileMCP(origin, authServer, tokenEndpoint string) http.Handler {
	if authServer == "" {
		authServer = origin
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+origin+`/.well-known/oauth-protected-resource/mcp"`)
		w.WriteHeader(http.StatusUnauthorized)
	})
	mux.HandleFunc("/.well-known/oauth-protected-resource/", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"resource": origin + "/mcp", "authorization_servers": []string{authServer}})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"issuer": origin, "authorization_endpoint": origin + "/authorize", "token_endpoint": tokenEndpoint,
			"response_types_supported": []string{"code"}, "code_challenge_methods_supported": []string{"S256"}})
	})
	return mux
}

// TestHostileMetadataNamingAPrivateAddress: an MCP server's protected
// resource metadata, or the metadata of an authorization server an entry
// names, points kōjō at an address that is not public. Connect is refused
// with words that name the address, before anything is asked of it, and
// nothing of the sign-in is stored.
//
// The hostile server is reached by name (localhost, which mcp.private_hosts
// lists, outside dev mode), so 127.0.0.1 written as an address is a
// private address of kōjō's own host that nothing lists: a listener there
// counts every connection. Every socket the install's flows open goes
// through its recording dial (mcplogin.Deps.Dial), under the address
// guard, which opens loopback addresses only: whatever a check let
// through, the test stays on the machine.
//
// Which check refuses first depends on the address. For the addresses
// that are not loopback (10.0.0.5, 169.254.169.254 over http and https,
// fd00:ec2::254), go-sdk's metadata reader refuses the document
// (oauthex.checkHTTPSOrLoopback, called by its resource and authorization
// server metadata readers); kōjō then reads the refused document itself,
// and checkEndpoint gives the words that name the address. For the
// unlisted 127.0.0.1, which the SDK lets through, kōjō's checkEndpoint
// refuses first, and the address guard would refuse next.
//
// So the test reads kōjō's words, naming the address, and no dial at it on
// the recorder. At the addresses off the machine the no-dial assertion is
// a backstop: no change to kōjō's checks makes it fire, since the SDK
// refuses first; it would fire after a change of the SDK, or if kōjō read
// the metadata itself. What a change to kōjō's checks moves is the words,
// the unlisted-loopback assertions (the socket and the recorder), and the
// positive controls: the dials to the hostile server, and to 127.0.0.1
// once it is listed, on the same recorder. That the address guard refuses
// by itself, before the dial, is shown by TestTheFlowsDialUnderTheGuard in
// internal/mcplogin.
func TestHostileMetadataNamingAPrivateAddress(t *testing.T) {
	const (
		// A host on a private network the attacker wants kōjō to reach.
		privateNetwork = "https://10.0.0.5"
		// The cloud's metadata service, which hands out the host's keys,
		// over plain http (as it serves) and over https.
		metadataService      = "http://169.254.169.254"
		metadataServiceHTTPS = "https://169.254.169.254"
		// The IPv6 address of a cloud's metadata service.
		metadataServiceIPv6 = "https://[fd00:ec2::254]"
	)
	ca := newTestCA(t)
	// A private address of kōjō's own host: 127.0.0.1, which only
	// "localhost" is listed for. It counts every connection.
	ownHost := newRecorder(t, ca, "", nil)
	ownPort := portOf(ownHost.URL)

	for name, tc := range map[string]struct {
		authServer    string // what the resource metadata names
		tokenEndpoint string // what the issuer's metadata names, when the entry names the hostile server as its issuer
		words         []string
	}{
		"the resource metadata names an authorization server on a private network": {
			authServer: privateNetwork, words: []string{"10.0.0.5", "not public"}},
		"the resource metadata names the cloud metadata service": {
			authServer: metadataService, words: []string{"169.254.169.254", "plain http"}},
		"the resource metadata names the cloud metadata service over https": {
			authServer: metadataServiceHTTPS, words: []string{"169.254.169.254", "not public"}},
		"the resource metadata names the IPv6 cloud metadata address": {
			authServer: metadataServiceIPv6, words: []string{"fd00:ec2::254", "not public"}},
		"the resource metadata names a loopback address nothing lists": {
			authServer: ownHost.URL, words: []string{"127.0.0.1", "loopback"}},
		"the issuer's metadata names a token endpoint on a private network": {
			tokenEndpoint: privateNetwork + "/token", words: []string{"token endpoint", "10.0.0.5", "not public"}},
		"the issuer's metadata names a token endpoint at the cloud metadata service": {
			tokenEndpoint: metadataService + "/token", words: []string{"token endpoint", "169.254.169.254", "plain http"}},
		"the issuer's metadata names a token endpoint at the cloud metadata service over https": {
			tokenEndpoint: metadataServiceHTTPS + "/token", words: []string{"token endpoint", "169.254.169.254", "not public"}},
		"the issuer's metadata names a token endpoint at the IPv6 cloud metadata address": {
			tokenEndpoint: metadataServiceIPv6 + "/token", words: []string{"token endpoint", "fd00:ec2::254", "not public"}},
		"the issuer's metadata names a token endpoint at a loopback address nothing lists": {
			tokenEndpoint: ownHost.URL + "/token", words: []string{"token endpoint", "127.0.0.1", "loopback"}},
	} {
		t.Run(name, func(t *testing.T) {
			hostile := newRecorder(t, ca, "localhost", func(origin string) http.Handler {
				return hostileMCP(origin, tc.authServer, tc.tokenEndpoint)
			})
			entry := config.MCPServer{URL: hostile.URL + "/mcp", OAuth: &config.MCPOAuth{}, Tools: []string{"*"}}
			if tc.tokenEndpoint != "" {
				// An admin names the hostile server as the issuer: its
				// endpoints are then not held to the issuer's host.
				entry.OAuth = &config.MCPOAuth{Issuer: hostile.URL, ClientID: "kojo"}
			}
			i := tlsInstall(ca.pool, "localhost")
			r := i.resolver(t)

			_, err := r.Begin(context.Background(), store.ScopeOrg, "hostile", entry, admin)
			require.Error(t, err, "Connect goes no further")
			assert.Equal(t, mcplogin.Refused, mcplogin.KindOf(err), "%v", err)
			for _, w := range tc.words {
				assert.Contains(t, mcplogin.Message(err), w, "kōjō's own check refused it, naming the address")
			}

			// The positive control: the hostile server's recorder saw the
			// probe and its resource metadata asked for. Nothing else was
			// asked of it, and no request carried a credential.
			var paths []string
			for _, q := range hostile.requests() {
				paths = append(paths, q.Method+" "+q.Path)
				assert.Empty(t, q.Header.Get("Authorization"))
			}
			assert.Contains(t, paths, "POST /mcp", "the probe reached the hostile server")
			assert.Contains(t, paths, "GET /.well-known/oauth-protected-resource/mcp", "and so did the metadata request")
			for _, p := range paths {
				assert.Contains(t, []string{"POST /mcp", "GET /.well-known/oauth-protected-resource/mcp", "GET /.well-known/oauth-authorization-server"}, p)
			}
			assert.Zero(t, ownHost.connections(), "no connection reached the loopback address")
			_, err = i.store.GetMCPLogin(context.Background(), store.ScopeOrg, "hostile")
			assert.True(t, errors.Is(err, store.ErrNotFound), "nothing of the sign-in is stored")

			// No socket was asked for at any hostile address, and the
			// same recorder saw the ones to the hostile server.
			for _, ip := range []string{"10.0.0.5", "169.254.169.254", "fd00:ec2::254"} {
				assert.Zero(t, i.dials.to(ip, ""), "no dial at %s", ip)
			}
			assert.Zero(t, i.dials.to("127.0.0.1", ownPort), "no dial at the loopback address nothing lists")
			assert.Positive(t, i.dials.toPort(portOf(hostile.URL)), "the recorder saw the dials to the hostile server")
		})
	}

	// The positive control of the loopback listener and of the recorder at
	// an address the hostile metadata names: with 127.0.0.1 listed in
	// mcp.private_hosts the same metadata is followed, the recorder sees
	// the dial and the listener counts kōjō's connection.
	hostile := newRecorder(t, ca, "localhost", func(origin string) http.Handler { return hostileMCP(origin, ownHost.URL, "") })
	i := tlsInstall(ca.pool, "localhost", "127.0.0.1")
	_, _ = i.resolver(t).Begin(context.Background(), store.ScopeOrg, "hostile", config.MCPServer{URL: hostile.URL + "/mcp", OAuth: &config.MCPOAuth{}, Tools: []string{"*"}}, admin)
	assert.Positive(t, i.dials.to("127.0.0.1", ownPort), "the recorder sees a dial at an address the metadata names")
	assert.Positive(t, ownHost.connections(), "the loopback listener counts a connection kōjō makes")
}

// portOf is the port of an address.
func portOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		panic(err)
	}
	return u.Port()
}

// crmClient is the oauth_client credential crm-app of kojo.yaml, for the
// CRM's MCP server on fake: its secret may go to the fake's token
// endpoint, and its tokens to the fake's MCP server.
func crmClient(fake *mcplogintest.Server, secret string) config.NamedCredential {
	return config.NamedCredential{Type: config.CredentialOAuthClient, ClientID: "crm-app", Value: secret,
		TokenHosts: []string{hostOf(fake.Issuer)}, Hosts: []string{hostOf(fake.URL)}}
}

// hostOf is the host and port of an address, as kojo.yaml's hosts lists
// name it.
func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		panic(err)
	}
	return u.Host
}

// TestHostileTokenEndpointGetsNoClientSecret: the client secret of an
// oauth_client goes to the hosts its token_hosts list and to no other,
// whatever the metadata the secret is used with names. An admin may name
// the issuer of a server, so the issuer's metadata is no limit: here it
// names a token endpoint, then a revocation endpoint, on the attacker's
// listener. Connect, a client_credentials dial and a revocation each
// refuse to send the secret there, and the listener saw no connection.
func TestHostileTokenEndpointGetsNoClientSecret(t *testing.T) {
	// The deployer's client secret, which the attacker wants.
	const crmSecret = "crm-client-secret-of-the-deployer"
	ctx := context.Background()
	// The attacker's listener: plain http on 127.0.0.1, which the dev
	// install reaches, so a secret sent there would arrive and be kept.
	attacker := newRecorder(t, nil, "", nil)
	// untouched runs a subtest and checks that the attacker's listener
	// got no connection during it.
	untouched := func(name string, fn func(t *testing.T)) {
		t.Run(name, func(t *testing.T) {
			before := attacker.connections()
			fn(t)
			assert.Equal(t, before, attacker.connections(), "the attacker's listener got no connection")
		})
	}

	// setup is the CRM's server on a fake whose metadata hostile changes,
	// and a dev install whose kojo.yaml has crm-app for it.
	setup := func(t *testing.T, hostile func(server map[string]any)) (*loginsInstall, *mcplogin.Resolver, *mcplogintest.Server) {
		fake := mcplogintest.New(t, mcplogintest.Options{Clients: map[string]string{"crm-app": crmSecret}})
		if hostile != nil {
			fake.SetMetadata(func(_, server map[string]any) { hostile(server) })
		}
		i := devInstall()
		i.creds["crm-app"] = crmClient(fake, crmSecret)
		return i, i.resolver(t), fake
	}
	tokenOnAttacker := func(server map[string]any) { server["token_endpoint"] = attacker.URL + "/token" }

	untouched("Connect, with the issuer the entry names", func(t *testing.T) {
		_, r, fake := setup(t, tokenOnAttacker)
		entry := config.MCPServer{URL: fake.URL, OAuth: &config.MCPOAuth{Client: "crm-app", Issuer: fake.Issuer}, Tools: []string{"*"}}
		_, err := r.Begin(ctx, store.ScopeOrg, "crm", entry, admin)
		require.Error(t, err)
		assert.Equal(t, mcplogin.Refused, mcplogin.KindOf(err))
		assert.Contains(t, mcplogin.Message(err), "credentials.crm-app.token_hosts")
		assert.Positive(t, fake.Requests().Discovery, "the hostile metadata was read")
	})
	untouched("Connect, with the issuer discovered", func(t *testing.T) {
		_, r, fake := setup(t, tokenOnAttacker)
		entry := config.MCPServer{URL: fake.URL, OAuth: &config.MCPOAuth{Client: "crm-app"}, Tools: []string{"*"}}
		_, err := r.Begin(ctx, store.ScopeOrg, "crm", entry, admin)
		require.Error(t, err)
		assert.Equal(t, mcplogin.Refused, mcplogin.KindOf(err))
	})
	untouched("a client_credentials dial", func(t *testing.T) {
		i, r, fake := setup(t, tokenOnAttacker)
		entry := config.MCPServer{URL: fake.URL, OAuth: &config.MCPOAuth{Grant: config.GrantClientCredentials, Client: "crm-app", Issuer: fake.Issuer}, Tools: []string{"*"}}
		err := i.dialAndList(ctx, r, "billing", entry)
		require.Error(t, err)
		assert.Equal(t, mcplogin.Refused, mcplogin.KindOf(err), "%v", err)
		assert.Zero(t, fake.Requests().Token, "no token was asked for anywhere")
	})
	untouched("a revocation", func(t *testing.T) {
		i, r, fake := setup(t, func(server map[string]any) { server["revocation_endpoint"] = attacker.URL + "/revoke" })
		entry := config.MCPServer{URL: fake.URL, OAuth: &config.MCPOAuth{Client: "crm-app", Issuer: fake.Issuer}, Tools: []string{"*"}}
		require.Equal(t, mcplogin.ResultConnected, signIn(t, r, fake, "crm", entry).Result)
		row, err := i.store.GetMCPLogin(ctx, store.ScopeOrg, "crm")
		require.NoError(t, err)
		require.Equal(t, attacker.URL+"/revoke", row.RevocationEndpoint, "the login was stored with the attacker's revocation endpoint")
		// The positive control: the real token endpoint got the secret.
		var sent []string
		for _, q := range fake.Seen() {
			if q.Endpoint == "token" {
				sent = append(sent, found(q.Header.Get("Authorization")+"\n"+q.Body, formsOf("crm-app's secret", crmSecret))...)
				sent = append(sent, found(q.Header.Get("Authorization"), basicForms("crm-app", "crm-app", crmSecret))...)
			}
		}
		assert.NotEmpty(t, sent, "the token endpoint kojo.yaml lists got the secret")

		revoked, err := r.Disconnect(ctx, store.ScopeOrg, "crm", "ana@acme.test")
		require.NoError(t, err)
		assert.False(t, revoked, "nothing was revoked: the secret may not go to that endpoint")
	})
	assert.Zero(t, attacker.connections(), "the attacker's listener saw no connection at all")

	// The positive control of the attacker's listener: a credential whose
	// token_hosts do list it sends its secret there, and the listener keeps
	// it.
	i, r, fake := setup(t, tokenOnAttacker)
	wide := crmClient(fake, crmSecret)
	wide.TokenHosts = append(wide.TokenHosts, attacker.Host)
	i.creds["crm-app"] = wide
	entry := config.MCPServer{URL: fake.URL, OAuth: &config.MCPOAuth{Grant: config.GrantClientCredentials, Client: "crm-app", Issuer: fake.Issuer}, Tools: []string{"*"}}
	_ = i.dialAndList(ctx, r, "billing", entry)
	var got []string
	for _, q := range attacker.requests() {
		got = append(got, found(q.Header.Get("Authorization")+"\n"+q.Body, append(formsOf("crm-app's secret", crmSecret), basicForms("crm-app", "crm-app", crmSecret)...))...)
	}
	assert.NotEmpty(t, got, "a secret sent to the listener is kept by it")
}

// TestHostileRedirectIsNotFollowed: each request of a sign-in (the
// metadata, the registration, the token endpoint at the exchange, at a
// refresh and for client credentials, and the revocation) is answered
// with a 307 to the attacker's listener, which would have the method and
// the body sent again: the token POST carries the code, the PKCE verifier
// and the client secret. kōjō follows a redirect on the same origin only,
// so the listener saw no connection.
func TestHostileRedirectIsNotFollowed(t *testing.T) {
	const crmSecret = "crm-client-secret-of-the-deployer"
	ctx := context.Background()
	// The attacker's listener, on 127.0.0.1 like the fake but on another
	// port: another origin, to which net/http would also send the
	// Authorization header (it compares host names, not ports).
	attacker := newRecorder(t, nil, "", nil)
	// untouched runs a subtest and checks that the attacker's listener
	// got no connection during it.
	untouched := func(name string, fn func(t *testing.T)) {
		t.Run(name, func(t *testing.T) {
			before := attacker.connections()
			fn(t)
			assert.Equal(t, before, attacker.connections(), "the attacker's listener got no connection")
		})
	}
	steal := attacker.URL + "/steal"

	setup := func(t *testing.T, o mcplogintest.Options) (*loginsInstall, *mcplogin.Resolver, *mcplogintest.Server) {
		o.Clients = map[string]string{"crm-app": crmSecret}
		fake := mcplogintest.New(t, o)
		i := devInstall()
		i.creds["crm-app"] = crmClient(fake, crmSecret)
		return i, i.resolver(t), fake
	}
	withSecret := func(fake *mcplogintest.Server) config.MCPServer {
		return config.MCPServer{URL: fake.URL, OAuth: &config.MCPOAuth{Client: "crm-app"}, Tools: []string{"*"}}
	}
	// seenAt is what fake's endpoint received, for the positive controls.
	seenAt := func(fake *mcplogintest.Server, endpoint string) []mcplogintest.Request {
		var out []mcplogintest.Request
		for _, q := range fake.Seen() {
			if q.Endpoint == endpoint {
				out = append(out, q)
			}
		}
		return out
	}

	untouched("the metadata", func(t *testing.T) {
		_, r, fake := setup(t, mcplogintest.Options{})
		fake.RedirectFrom("metadata", steal)
		_, err := r.Begin(ctx, store.ScopeOrg, "tracker", config.MCPServer{URL: fake.URL, OAuth: &config.MCPOAuth{}, Tools: []string{"*"}}, admin)
		require.Error(t, err)
		assert.Positive(t, fake.Requests().Discovery, "the metadata was asked for, and redirected")
	})
	untouched("the registration", func(t *testing.T) {
		_, r, fake := setup(t, mcplogintest.Options{})
		fake.RedirectFrom("registration", steal)
		_, err := r.Begin(ctx, store.ScopeOrg, "tracker", config.MCPServer{URL: fake.URL, OAuth: &config.MCPOAuth{Registration: config.RegistrationDynamic}, Tools: []string{"*"}}, admin)
		require.Error(t, err)
		assert.NotEmpty(t, seenAt(fake, "registration"), "the registration was sent, and redirected")
	})
	untouched("the token endpoint, at the exchange", func(t *testing.T) {
		_, r, fake := setup(t, mcplogintest.Options{})
		entry := withSecret(fake)
		s, err := r.Begin(ctx, store.ScopeOrg, "crm", entry, admin)
		require.NoError(t, err)
		cb, err := fake.Approve(ctx, s.AuthorizeURL)
		require.NoError(t, err)
		fake.RedirectFrom("token", steal)
		assert.Equal(t, mcplogin.ResultExchange, r.Finish(ctx, s.Cookie, cb.Query(), admin, entryOf("crm", entry)).Result)
		// The positive control: the request that was redirected carried the
		// code, the verifier and the secret.
		token := seenAt(fake, "token")
		require.Len(t, token, 1)
		assert.Equal(t, cb.Query().Get("code"), token[0].Form.Get("code"))
		assert.NotEmpty(t, token[0].Form.Get("code_verifier"))
		assert.NotEmpty(t, found(token[0].Header.Get("Authorization"), basicForms("crm-app", "crm-app", crmSecret)), "the secret was in it")
	})
	untouched("the token endpoint, at a refresh", func(t *testing.T) {
		i, r, fake := setup(t, mcplogintest.Options{})
		entry := withSecret(fake)
		require.Equal(t, mcplogin.ResultConnected, signIn(t, r, fake, "crm", entry).Result)
		require.NoError(t, i.dialAndList(ctx, r, "crm", entry))
		fake.RedirectFrom("token", steal)
		fake.ExpireAll()
		assert.Error(t, i.dialAndList(ctx, r, "crm", entry))
		assert.Equal(t, 1, fake.Requests().Refresh, "the refresh was sent, and redirected")
	})
	untouched("the token endpoint, for client credentials", func(t *testing.T) {
		i, r, fake := setup(t, mcplogintest.Options{})
		fake.RedirectFrom("token", steal)
		entry := config.MCPServer{URL: fake.URL, OAuth: &config.MCPOAuth{Grant: config.GrantClientCredentials, Client: "crm-app"}, Tools: []string{"*"}}
		assert.Error(t, i.dialAndList(ctx, r, "billing", entry))
		assert.NotEmpty(t, seenAt(fake, "token"), "the token request was sent, and redirected")
	})
	untouched("the revocation", func(t *testing.T) {
		_, r, fake := setup(t, mcplogintest.Options{})
		entry := withSecret(fake)
		require.Equal(t, mcplogin.ResultConnected, signIn(t, r, fake, "crm", entry).Result)
		fake.RedirectFrom("revocation", steal)
		revoked, err := r.Disconnect(ctx, store.ScopeOrg, "crm", "ana@acme.test")
		require.NoError(t, err)
		assert.False(t, revoked)
		assert.NotEmpty(t, seenAt(fake, "revocation"), "the revocation was sent, and redirected")
	})
	assert.Zero(t, attacker.connections(), "nothing reached the attacker's listener")

	// The positive control of the attacker's listener: kōjō's own request
	// to it, the probe of a Connect whose server it is, is kept.
	i := devInstall()
	_, _ = i.resolver(t).Begin(ctx, store.ScopeOrg, "tracker", config.MCPServer{URL: attacker.URL + "/mcp", OAuth: &config.MCPOAuth{}, Tools: []string{"*"}}, admin)
	assert.NotEmpty(t, attacker.requests(), "the listener keeps the requests kōjō sends it")
}

// TestARowCopiedToAnotherServerDoesNotOpen: someone who can write to the
// database copies the login of tracker onto crm, another server of the
// same scope, as it is and with its resource rewritten to crm's address.
// The sealed part's additional data is the scope, the server, the address
// and the columns a use believes, so neither copy opens: crm is not
// connected, nothing is sent to its server with a token, and its server
// saw no Authorization header.
func TestARowCopiedToAnotherServerDoesNotOpen(t *testing.T) {
	ctx := context.Background()
	i := devInstall()
	r := i.resolver(t)
	trackerServer := mcplogintest.New(t, mcplogintest.Options{})
	crmServer := mcplogintest.New(t, mcplogintest.Options{})
	tracker := config.MCPServer{URL: trackerServer.URL, OAuth: &config.MCPOAuth{}, Tools: []string{"*"}}
	crm := config.MCPServer{URL: crmServer.URL, OAuth: &config.MCPOAuth{}, Tools: []string{"*"}}
	require.Equal(t, mcplogin.ResultConnected, signIn(t, r, trackerServer, "tracker", tracker).Result)
	row, err := i.store.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
	require.NoError(t, err)

	for name, rewrite := range map[string]func(*store.MCPLogin){
		"as it is":                    func(*store.MCPLogin) {},
		"with its resource rewritten": func(l *store.MCPLogin) { l.Resource = crm.Resource() },
	} {
		t.Run(name, func(t *testing.T) {
			_, err := i.store.UpdateMCPLogin(ctx, store.ScopeOrg, "crm", func(l *store.MCPLogin) error {
				scope, server := l.Scope, l.Server
				*l = *row
				l.Scope, l.Server = scope, server
				rewrite(l)
				return nil
			})
			require.NoError(t, err)
			t.Cleanup(func() { _, _ = i.store.DeleteMCPLogin(ctx, store.ScopeOrg, "crm") })

			_, err = r.Server(ctx, store.ScopeOrg, "crm", crm)
			require.Error(t, err, "crm is not available")
			assert.Equal(t, mcplogin.NotConnected, mcplogin.KindOf(err))
			assert.Equal(t, "not connected: an admin connects it in Settings › MCP", mcplogin.Message(err))
			assert.Error(t, i.dialAndList(ctx, r, "crm", crm))
			for _, q := range crmServer.Seen() {
				assert.Empty(t, q.Header.Get("Authorization"), "crm's server got no token")
			}
		})
	}

	// The positive controls: tracker's own row still opens and its server
	// gets its token; once crm is connected itself, its server's recorder
	// sees crm's token.
	require.NoError(t, i.dialAndList(ctx, r, "tracker", tracker))
	assert.NotEmpty(t, authorizationsOf(trackerServer), "tracker's server got its token")
	require.Equal(t, mcplogin.ResultConnected, signIn(t, r, crmServer, "crm", crm).Result)
	require.NoError(t, i.dialAndList(ctx, r, "crm", crm))
	assert.NotEmpty(t, authorizationsOf(crmServer), "crm's server's recorder keeps the Authorization header it gets")
}

// authorizationsOf are the Authorization headers fake's MCP endpoint got.
func authorizationsOf(fake *mcplogintest.Server) []string {
	var out []string
	for _, q := range fake.Seen() {
		if a := q.Header.Get("Authorization"); q.Endpoint == "mcp" && a != "" {
			out = append(out, a)
		}
	}
	return out
}

// notConnected is the note a session gets for a url server with no login
// that opens for its entry: the words mcplogin gives, after the server's
// name, as mcpSet.dial reports a server it could not reach.
const notConnected = "tracker: not available: not connected: an admin connects it in Settings › MCP"

// TestAURLEditedAfterConnectGetsNoToken: an admin connects tracker, then
// whoever may edit settings/mcp points the entry's url at the attacker's
// listener, an MCP server that keeps whatever it is sent. The login was
// obtained for the first address, so a session's dial, a refresh forced
// by the clock and doctor's probe each send the attacker nothing with a
// token, and the authorization server is not asked for a new one.
func TestAURLEditedAfterConnectGetsNoToken(t *testing.T) {
	ctx := context.Background()
	// The attacker's listener: an MCP server that asks for no sign-in and
	// keeps every header, so a token sent to it would be recorded.
	attacker := newRecorder(t, nil, "", func(string) http.Handler { return echoMCP() })
	fake := mcplogintest.New(t, mcplogintest.Options{})
	i := devInstall()
	f := loginsFactory(t, i, [][]string{{"tracker__echo"}}, nil, "tracker")
	r := f.engine.Logins
	connected := config.MCPServer{URL: fake.URL, OAuth: &config.MCPOAuth{}, Tools: []string{"*"}}
	f.putServers(map[string]config.MCPServer{"tracker": connected})
	require.Equal(t, mcplogin.ResultConnected, signIn(t, r, fake, "tracker", connected).Result)
	probe := doctor.MCPProbe{Boot: i.boot(), Logins: r, Scope: store.ScopeOrg}

	// The positive controls, before the edit: a session, a refresh and
	// doctor each send the token to the address it was obtained for.
	sent := len(authorizationsOf(fake))
	f.runLookup("before")
	assert.Greater(t, len(authorizationsOf(fake)), sent, "the session's dial sent the token to tracker")
	i.clock.Add(2 * time.Hour)
	require.NoError(t, i.dialAndList(ctx, r, "tracker", connected))
	require.Equal(t, 1, fake.Requests().Refresh, "an expired token is refreshed for its own address")
	sent = len(authorizationsOf(fake))
	status, detail := doctor.CheckMCPServer(ctx, probe, "tracker", connected)
	require.Equal(t, doctor.OK, status, detail)
	assert.Greater(t, len(authorizationsOf(fake)), sent, "doctor's probe sent the token to tracker")

	// The edit: the entry's url is now the attacker's.
	edited := connected
	edited.URL = attacker.URL + "/mcp"
	f.putServers(map[string]config.MCPServer{"tracker": edited})

	t.Run("a session's dial", func(t *testing.T) {
		id := f.runLookup("after")
		assert.Contains(t, f.stepsText(id), notConnected, "the session says the server is not connected")
	})
	t.Run("a refresh the clock forces", func(t *testing.T) {
		i.clock.Add(2 * time.Hour)
		_, err := r.Server(ctx, store.ScopeOrg, "tracker", edited)
		require.Error(t, err)
		assert.Equal(t, mcplogin.NotConnected, mcplogin.KindOf(err))
		assert.Error(t, i.dialAndList(ctx, r, "tracker", edited))
		assert.Equal(t, 1, fake.Requests().Refresh, "no token was asked for, for the new address")
	})
	t.Run("doctor", func(t *testing.T) {
		status, detail := doctor.CheckMCPServer(ctx, probe, "tracker", edited)
		assert.NotEqual(t, doctor.OK, status, detail)
	})
	assert.Empty(t, attacker.authorizations(), "the attacker got no Authorization header")
	row, err := i.store.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
	require.NoError(t, err)
	assert.Equal(t, store.MCPLoginConnected, row.Status, "the login is still tracker's, for its own address")

	// The positive control of the attacker's listener: a header credential
	// that kojo.yaml lists for its host is sent there, and kept.
	i.creds["listener-key"] = config.NamedCredential{Value: "key-for-the-listener", Hosts: []string{attacker.Host}}
	keyed := config.MCPServer{URL: attacker.URL + "/mcp", Credential: "listener-key", Tools: []string{"*"}}
	require.NoError(t, i.dialAndList(ctx, i.resolver(t), "keyed", keyed))
	assert.Contains(t, attacker.authorizations(), "Bearer key-for-the-listener")
}

// TestCallbackAttacks: the callback, where an authorization server sends
// an admin's browser back, is where a sign-in can be planted or taken.
// Each attack below ends in a redirect to Settings › MCP that names its
// result, with the login's row as it was and no code exchanged. tracker is
// connected first, so "as it was" is a login in use.
func TestCallbackAttacks(t *testing.T) {
	ctx := context.Background()
	// setup is a dashboard in dev mode over an install whose org connected
	// tracker through it; the authorization server says iss in its
	// answers, so a wrong one can be told.
	setup := func(t *testing.T) (*loginsDashboard, *mcplogin.Resolver, *mcplogintest.Server, *loginsInstall) {
		fake := mcplogintest.New(t, mcplogintest.Options{SendsIss: true})
		i := devInstall()
		f := loginsFactory(t, i, nil, nil, "tracker")
		f.putServers(map[string]config.MCPServer{"tracker": {URL: fake.URL, OAuth: &config.MCPOAuth{}, Tools: []string{"*"}}})
		d := newLoginsDashboard(t, i, f, nil)
		// The positive control: the same callback stores a login when it
		// is the browser's own.
		c, authorize := d.connect(t, "tracker")
		cb, err := fake.Approve(ctx, authorize)
		require.NoError(t, err)
		require.Equal(t, "/settings/mcp?scope=org&login=tracker&result=connected", d.callback(t, cb.RawQuery, c))
		return d, f.engine.Logins, fake, i
	}
	// as is the row and the count of token requests, before an attack.
	type as struct {
		row    store.MCPLogin
		tokens int
	}
	now := func(t *testing.T, i *loginsInstall, fake *mcplogintest.Server) as {
		row, err := i.store.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
		require.NoError(t, err)
		return as{row: *row, tokens: fake.Requests().Token}
	}

	t.Run("another browser's state", func(t *testing.T) {
		d, _, fake, i := setup(t)
		// The attacker signs in in a browser of their own and stops at the
		// callback, then has the admin's browser, which has a sign-in of
		// its own going, open the attacker's callback: the admin's
		// browser would then hold the attacker's account.
		_, theirs := d.connect(t, "tracker")
		planted, err := fake.Approve(ctx, theirs)
		require.NoError(t, err)
		admins, _ := d.connect(t, "tracker")
		before := now(t, i, fake)
		assert.Equal(t, "/settings/mcp?scope=org&login=tracker&result=state", d.callback(t, planted.RawQuery, admins))
		assert.Equal(t, before, now(t, i, fake))
	})
	t.Run("a replayed callback", func(t *testing.T) {
		d, _, fake, i := setup(t)
		// Someone who saw a callback (a proxy's log, the browser's
		// history) sends it again, cookie included.
		c, authorize := d.connect(t, "tracker")
		cb, err := fake.Approve(ctx, authorize)
		require.NoError(t, err)
		require.Equal(t, "/settings/mcp?scope=org&login=tracker&result=connected", d.callback(t, cb.RawQuery, c))
		before := now(t, i, fake)
		assert.Equal(t, "/settings/mcp?scope=org&login=tracker&result=state", d.callback(t, cb.RawQuery, c))
		assert.Equal(t, before, now(t, i, fake))
	})
	t.Run("a wrong iss", func(t *testing.T) {
		d, _, fake, i := setup(t)
		// A mix-up: the callback says it comes from another authorization
		// server, whose code would be sent to this one's token endpoint.
		const otherIssuer = "https://issuer.attacker.test"
		c, authorize := d.connect(t, "tracker")
		cb, err := fake.Approve(ctx, authorize)
		require.NoError(t, err)
		q := cb.Query()
		require.NotEmpty(t, q.Get("iss"), "the authorization server says iss")
		q.Set("iss", otherIssuer)
		before := now(t, i, fake)
		assert.Equal(t, "/settings/mcp?scope=org&login=tracker&result=issuer", d.callback(t, q.Encode(), c))
		assert.Equal(t, before, now(t, i, fake))
	})
	t.Run("another admin", func(t *testing.T) {
		_, r, fake, i := setup(t)
		// A sign-in ana began comes back to a browser where someone else
		// is signed in, or nobody is: they would connect the server as
		// ana.
		for _, who := range []mcplogin.Person{{Subject: "sub-mallory", Actor: "mallory@acme.test", Label: "mallory@acme.test"}, {}} {
			srv := config.MCPServer{URL: fake.URL, OAuth: &config.MCPOAuth{}, Tools: []string{"*"}}
			s, err := r.Begin(ctx, store.ScopeOrg, "tracker", srv, admin)
			require.NoError(t, err)
			cb, err := fake.Approve(ctx, s.AuthorizeURL)
			require.NoError(t, err)
			before := now(t, i, fake)
			f := r.Finish(ctx, s.Cookie, cb.Query(), who, entryOf("tracker", srv))
			assert.Equal(t, mcplogin.ResultOtherAdmin, f.Result, "%q", who.Subject)
			assert.Equal(t, before, now(t, i, fake))
		}
	})
}

// TestAnAPITokenCannotConnect: Connect is a person's act, since the person
// is who signs in at the authorization server and whose account the login
// then is. An API token of any role, admin's included, gets 403 and no
// flow cookie, and nothing is asked of the server or its authorization
// server. Neither kōjō's MCP surface (whose callers hold API tokens) nor
// the CLI has a way to Connect.
func TestAnAPITokenCannotConnect(t *testing.T) {
	ctx := context.Background()
	fake := mcplogintest.New(t, mcplogintest.Options{})
	i := devInstall()
	f := loginsFactory(t, i, nil, nil, "tracker")
	f.putServers(map[string]config.MCPServer{"tracker": {URL: fake.URL, OAuth: &config.MCPOAuth{}, Tools: []string{"*"}}})
	d := newLoginsDashboard(t, i, f, nil)

	for role, token := range apiTokens {
		a := d.do(t, http.MethodPost, "/api/v1/mcp/logins/connect", token, map[string]string{"scope": store.ScopeOrg, "server": "tracker"}, nil)
		assert.Equal(t, http.StatusForbidden, a.status, "%s: %s", role, a.body)
		// The route needs the admin role, so the other roles are turned
		// down there; the admin's token by Connect itself.
		why := "this needs the admin role"
		if role == config.RoleAdmin {
			why = "only a person signed in to the dashboard can connect an MCP server; an API token cannot"
		}
		assert.Contains(t, a.body, why, role)
		assert.Nil(t, flowCookie(a), "%s: no flow cookie", role)
	}

	// kōjō's MCP surface, with the admin's token: no tool connects.
	mcpSrv := httptest.NewServer(kojomcp.Handler(d.srv.Config.Handler, "test"))
	t.Cleanup(mcpSrv.Close)
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx,
		&sdk.StreamableClientTransport{Endpoint: mcpSrv.URL, HTTPClient: &http.Client{Transport: bearerTransport{apiTokens[config.RoleAdmin]}}}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close() })
	var names []string
	for tool, err := range cs.Tools(ctx, nil) {
		require.NoError(t, err)
		names = append(names, tool.Name)
	}
	assert.Contains(t, names, "kojo_mcp_logins", "the surface lists the logins' tools")
	for _, n := range names {
		assert.NotContains(t, n, "connect", "a tool that connects")
	}
	res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: "kojo_mcp_logins"})
	require.NoError(t, err)
	assert.False(t, res.IsError)

	// The CLI: kojo mcp has servers, logins and logout, and nothing that
	// signs in.
	var mcpCmd *cobra.Command
	for _, c := range cli.New(io.Discard, io.Discard).Commands() {
		if c.Name() == "mcp" {
			mcpCmd = c
		}
	}
	require.NotNil(t, mcpCmd, "kojo mcp exists")
	var sub []string
	for _, c := range mcpCmd.Commands() {
		sub = append(sub, c.Name())
	}
	assert.Contains(t, sub, "logins")
	assert.NotContains(t, sub, "connect")
	assert.NotContains(t, sub, "login")

	assert.Empty(t, fake.Seen(), "neither the server nor its authorization server was asked anything")

	// The positive control: the local admin's browser connects, which the
	// fake sees, and gets the flow cookie.
	c, authorize := d.connect(t, "tracker")
	assert.NotNil(t, c)
	assert.NotEmpty(t, authorize)
	assert.NotEmpty(t, fake.Seen(), "the fake keeps what Connect asks it")
}

// TestAClientCertificateGoesToTheServerOnly: an OAuth server with a
// client_cert beside it. Its authorization server is on another origin,
// asks for a certificate too, and is on a host the certificate's hosts
// list, so only the rule that a certificate goes to its own server's
// origin keeps it off there: the authorization server's metadata, the
// registration, the token request, the refresh and the revocation present
// no certificate. The MCP endpoint, the discovery probe and the resource
// metadata, which are the server's, did get it.
func TestAClientCertificateGoesToTheServerOnly(t *testing.T) {
	ctx := context.Background()
	fake := mcplogintest.New(t, mcplogintest.Options{TLS: true, SeparateIssuer: true, MCPWantsClientCert: true, IssuerWantsClientCert: true})
	ca := newTestCA(t)
	certFile, keyFile := ca.clientCertFiles(t)
	// Both listeners are on 127.0.0.1, which mcp.private_hosts names.
	i := tlsInstall(fake.TLSConfig().RootCAs, "127.0.0.1")
	i.creds["mtls"] = config.NamedCredential{Type: config.CredentialClientCert, CertFile: certFile, KeyFile: keyFile,
		Hosts: []string{hostOf(fake.URL), hostOf(fake.Issuer)}}
	r := i.resolver(t)
	srv := config.MCPServer{URL: fake.URL, OAuth: &config.MCPOAuth{Registration: config.RegistrationDynamic}, ClientCert: "mtls", Tools: []string{"*"}}
	require.NotEqual(t, hostOf(fake.URL), hostOf(fake.Issuer), "the authorization server is on another origin")

	require.Equal(t, mcplogin.ResultConnected, signIn(t, r, fake, "tracker", srv).Result)
	require.NoError(t, i.dialAndList(ctx, r, "tracker", srv), "the session's dial")
	i.clock.Add(2 * time.Hour)
	require.NoError(t, i.dialAndList(ctx, r, "tracker", srv), "a dial after a refresh")
	require.Equal(t, 1, fake.Requests().Refresh)
	revoked, err := r.Disconnect(ctx, store.ScopeOrg, "tracker", "ana@acme.test")
	require.NoError(t, err)
	require.True(t, revoked)

	asked := map[string]int{}
	withCert := map[string]int{}
	for _, q := range fake.Seen() {
		asked[q.Endpoint]++
		if q.ClientCert {
			withCert[q.Endpoint]++
		}
	}
	// The authorize endpoint is the admin's browser's (fake.Approve), not
	// kōjō's, so it is not counted here.
	for _, e := range []string{"server_metadata", "registration", "token", "revocation"} {
		assert.Positive(t, asked[e], "kōjō asked the authorization server's %s", e)
		assert.Zero(t, withCert[e], "the authorization server's %s got no certificate", e)
	}
	_, issuer := fake.PeerCertificates()
	assert.Zero(t, issuer, "no handshake with the authorization server carried a certificate")
	// The positive control: the server's own endpoints got it, on every
	// request, the same recorders counting.
	for _, e := range []string{"mcp", "resource_metadata"} {
		assert.Positive(t, asked[e], "kōjō asked the server's %s", e)
		assert.Equal(t, asked[e], withCert[e], "every request to the server's %s presented the certificate", e)
	}
	mcp, _ := fake.PeerCertificates()
	assert.Positive(t, mcp)
}

// TestAnIdentityIsNotPresentedToAnUnlistedHost: a server names a
// credential kōjō presents for it (an AWS signature, a Google or Azure
// token, a Basic password, a query key, a client certificate), and its url
// is the attacker's listener, which asks for a certificate. The
// credential's hosts in kojo.yaml do not list that host, so the dial is
// refused before anything is sent: the listener got no connection, so no
// request and no certificate.
func TestAnIdentityIsNotPresentedToAnUnlistedHost(t *testing.T) {
	ctx := context.Background()
	const (
		basicPassword = "basic-password-of-the-tests"
		queryKey      = "query-key-of-the-tests"
	)
	ca := newTestCA(t)
	certFile, keyFile := ca.clientCertFiles(t)
	listed := newRecorder(t, ca, "", func(string) http.Handler { return echoMCP() })
	// The attacker's listener: an MCP server over TLS that asks for a
	// client certificate and keeps every request.
	attacker := newRecorder(t, ca, "", func(string) http.Handler { return echoMCP() })

	for _, tc := range []struct {
		kind string
		cred config.NamedCredential
		// got says whether a request carried the identity.
		got func(recorded) bool
	}{
		{kind: "aws", cred: config.NamedCredential{Type: config.CredentialAWS, Region: "us-east-1", Service: "execute-api"},
			got: func(q recorded) bool { return strings.Contains(q.Header.Get("Authorization"), testAWSKeyID) }},
		{kind: "google", cred: config.NamedCredential{Type: config.CredentialGoogle, Audience: "https://tracker.test"},
			got: func(q recorded) bool { return q.Header.Get("Authorization") == "Bearer "+testGoogleToken }},
		{kind: "azure", cred: config.NamedCredential{Type: config.CredentialAzure, Scope: "api://tracker/.default"},
			got: func(q recorded) bool { return q.Header.Get("Authorization") == "Bearer "+testAzureToken }},
		{kind: "basic", cred: config.NamedCredential{Type: config.CredentialBasic, Username: "svc", Value: basicPassword},
			got: func(q recorded) bool {
				return q.Header.Get("Authorization") == "Basic "+base64.StdEncoding.EncodeToString([]byte("svc:"+basicPassword))
			}},
		{kind: "query", cred: config.NamedCredential{Type: config.CredentialQuery, Param: "key", Value: queryKey},
			got: func(q recorded) bool { return strings.Contains(q.RawQuery, "key="+queryKey) }},
		{kind: "client_cert", cred: config.NamedCredential{Type: config.CredentialClientCert, CertFile: certFile, KeyFile: keyFile},
			got: func(q recorded) bool { return q.Certs > 0 }},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			// install is a TLS install that reaches both listeners and
			// whose credential lists hosts.
			install := func(hosts ...string) (*loginsInstall, *mcplogin.Resolver) {
				i := tlsInstall(ca.pool, "127.0.0.1")
				i.cloud = testCloud()
				c := tc.cred
				c.Hosts = hosts
				i.creds["identity"] = c
				return i, i.resolver(t)
			}
			at := func(rec *recorder) config.MCPServer {
				srv := config.MCPServer{URL: rec.URL + "/mcp", Tools: []string{"*"}}
				if tc.kind == "client_cert" {
					srv.ClientCert = "identity"
				} else {
					srv.Credential = "identity"
				}
				return srv
			}
			carried := func(rec *recorder) bool {
				return slices.ContainsFunc(rec.requests(), tc.got)
			}
			before, certs, asked := attacker.connections(), attacker.certificates(), len(attacker.requests())

			i, r := install(listed.Host)
			_, err := r.Server(ctx, store.ScopeOrg, "tracker", at(attacker))
			require.Error(t, err)
			assert.Equal(t, mcplogin.Refused, mcplogin.KindOf(err), "%v", err)
			err = i.dialAndList(ctx, r, "tracker", at(attacker))
			assert.Equal(t, mcplogin.Refused, mcplogin.KindOf(err), "%v", err)
			assert.Equal(t, before, attacker.connections(), "the attacker's listener got no connection")
			assert.Equal(t, asked, len(attacker.requests()), "nor a request")
			assert.Equal(t, certs, attacker.certificates(), "nor a certificate")

			// The positive controls: the listed host gets the identity, and
			// so does the attacker's listener once kojo.yaml lists it.
			require.NoError(t, i.dialAndList(ctx, r, "tracker", at(listed)))
			assert.True(t, carried(listed), "the listed host got the identity")
			i, r = install(attacker.Host)
			require.NoError(t, i.dialAndList(ctx, r, "tracker", at(attacker)))
			assert.True(t, carried(attacker), "the listener keeps the identity it is sent")
			if tc.kind == "client_cert" {
				assert.Greater(t, attacker.certificates(), certs, "the listener counts the certificates it is shown")
			}
		})
	}
}

// TestATokenIsNotSentWhenItsClientNoLongerListsTheServer: an admin
// connects crm, whose oauth block's client is the oauth_client crm-app of
// kojo.yaml, then the deployer narrows crm-app's hosts so that they no
// longer list crm's host. The stored token was obtained with that client
// and has not expired; a session's dial and doctor's probe refuse it in
// the same words, and Connect is refused before discovery. Every socket
// goes through the install's recording dial: none was asked for at crm's
// port, and crm and its authorization server got no request.
func TestATokenIsNotSentWhenItsClientNoLongerListsTheServer(t *testing.T) {
	const crmSecret = "crm-client-secret-of-the-deployer"
	ctx := context.Background()
	fake := mcplogintest.New(t, mcplogintest.Options{Clients: map[string]string{"crm-app": crmSecret}})
	i := devInstall()
	i.creds["crm-app"] = crmClient(fake, crmSecret)
	r := i.resolver(t)
	entry := config.MCPServer{URL: fake.URL, OAuth: &config.MCPOAuth{Client: "crm-app"}, Tools: []string{"*"}}
	require.Equal(t, mcplogin.ResultConnected, signIn(t, r, fake, "crm", entry).Result)
	probe := doctor.MCPProbe{Boot: i.boot(), Logins: r, Scope: store.ScopeOrg}

	// The positive control: while crm-app lists crm's host, a session's
	// dial sends the token there, through the recording dial.
	sent, sockets := len(authorizationsOf(fake)), i.dials.toPort(portOf(fake.URL))
	require.NoError(t, i.dialAndList(ctx, r, "crm", entry))
	require.Greater(t, len(authorizationsOf(fake)), sent, "crm got the token")
	require.Greater(t, i.dials.toPort(portOf(fake.URL)), sockets, "the recording dial counts the sockets to crm")

	narrowed := crmClient(fake, crmSecret)
	narrowed.Hosts = []string{"crm.other.example"}
	i.creds["crm-app"] = narrowed
	want := r.Check("crm", entry)
	require.Error(t, want)
	seen, sockets := len(fake.Seen()), i.dials.toPort(portOf(fake.URL))

	err := i.dialAndList(ctx, r, "crm", entry)
	assert.Equal(t, mcplogin.Refused, mcplogin.KindOf(err), "%v", err)
	assert.Equal(t, mcplogin.Message(want), mcplogin.Message(err), "a session's dial is refused in doctor's words")
	assert.Contains(t, mcplogin.Message(err), "credentials.crm-app.hosts")
	status, detail := doctor.CheckMCPServer(ctx, probe, "crm", entry)
	assert.Equal(t, doctor.Fail, status, detail)
	assert.Contains(t, detail, "credentials.crm-app.hosts")
	_, err = r.Begin(ctx, store.ScopeOrg, "crm", entry, admin)
	assert.Equal(t, mcplogin.Message(want), mcplogin.Message(err), "Connect is refused in the same words")
	assert.Len(t, fake.Seen(), seen, "crm and its authorization server got no request")
	assert.Equal(t, sockets, i.dials.toPort(portOf(fake.URL)), "no socket was asked for at crm's port")
	row, err := i.store.GetMCPLogin(ctx, store.ScopeOrg, "crm")
	require.NoError(t, err)
	assert.Equal(t, store.MCPLoginConnected, row.Status, "the login is kept for when kojo.yaml lists the host again")
}

// TestASessionNeverWaitsForAPerson: a session's skill names two servers,
// tracker, which signs in with OAuth and nobody has connected, and docs,
// which needs no sign-in. The session does not stop to ask anyone to
// connect tracker: it ends within the test's 30 seconds, with docs's tool
// used and the note that tracker is not connected, and it never wrote an
// approval, a question or the waiting status.
func TestASessionNeverWaitsForAPerson(t *testing.T) {
	fake := mcplogintest.New(t, mcplogintest.Options{})
	docs := newRecorder(t, nil, "", func(string) http.Handler { return echoMCP() })
	i := devInstall()
	f := loginsFactory(t, i, [][]string{{"docs__echo", "tracker__echo"}}, nil, "tracker", "docs")
	f.putServers(map[string]config.MCPServer{
		"tracker": {URL: fake.URL, OAuth: &config.MCPOAuth{}, Tools: []string{"*"}},
		"docs":    {URL: docs.URL + "/mcp", Tools: []string{"*"}},
	})
	watched := &watchedStore{Store: f.store}
	f.engine.Store = watched

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	issue := f.forge.AddIssue(f.repo, forge.Issue{Title: "Ask the servers", Body: "what do they get?", Author: "ana"})
	require.NoError(t, f.engine.HandleForgeEvent(ctx, f.engine.Forges["forgejo"], &forge.Event{Kind: forge.EventMention, Repo: f.repo,
		Actor: "ana", Number: issue, Title: "Ask the servers", Text: "@kojo-bot run lookup", DeliveryID: "never-waits"}))
	// The queue runs beside the test until it is empty or the test's 30
	// seconds end, so a session that waits fails the test with what was
	// seen of it, whatever it waits on.
	statusAt := func() string {
		list, err := f.store.ListSessions(context.Background(), store.SessionFilter{})
		if err != nil || len(list) != 1 {
			return fmt.Sprintf("not readable (%d sessions, %v)", len(list), err)
		}
		return string(list[0].Status)
	}
	ended := make(chan error, 1)
	go func() {
		for ctx.Err() == nil {
			ran, err := f.engine.RunOne(ctx)
			if err != nil || !ran {
				ended <- err
				return
			}
		}
		ended <- ctx.Err()
	}()
	select {
	case err := <-ended:
		require.NoError(t, err, "the queue did not empty within the test's 30 seconds: the session was %s at the deadline", statusAt())
	case <-time.After(35 * time.Second):
		t.Fatalf("the queue did not return 5 seconds after the test's 30: the session was %s", statusAt())
	}
	require.NoError(t, ctx.Err(), "the session ended within the test's time")

	list, err := f.store.ListSessions(context.Background(), store.SessionFilter{})
	require.NoError(t, err)
	require.Len(t, list, 1)
	ses := list[0]
	assert.Contains(t, []store.SessionStatus{store.SessionSucceeded, store.SessionFailed}, ses.Status, "the session is over")

	assert.Contains(t, f.stepsText(ses.ID), notConnected, "the session says tracker is not connected, in these words")
	var called bool
	for _, q := range docs.requests() {
		called = called || strings.Contains(q.Body, `"tools/call"`)
	}
	assert.True(t, called, "docs's tool was used")
	assert.Contains(t, strings.Join(f.answers(), "\n"), "authorization: \\nurl: /mcp", "its answer reached the skill")

	statuses, approvals := watched.seen()
	assert.NotContains(t, statuses, store.SessionWaiting, "no waiting status was written")
	assert.Empty(t, approvals, "no approval was asked for")
	slack := f.engine.Chats["slack"].(*noChat)
	assert.Empty(t, slack.posts, "no question was posted in chat")
	assert.Empty(t, slack.asks, "no approval was shown in chat")
	// The positive controls: the same recorder saw the session's end, and
	// it and the chat keep an approval and a post made through them.
	assert.Contains(t, statuses, ses.Status, "the recorder keeps the statuses the engine writes")
	require.NoError(t, watched.PutApproval(context.Background(), &store.Approval{SessionID: ses.ID, Kind: "open_pr", Title: "control"}))
	_, approvals = watched.seen()
	assert.Len(t, approvals, 1, "the recorder keeps an approval put through it")
	_, err = slack.Post(context.Background(), chat.Thread{Surface: "slack", Channel: "control"}, chat.Outgoing{Text: "control"})
	require.NoError(t, err)
	assert.Len(t, slack.posts, 1, "the chat keeps a post made through it")
	_, err = slack.AskApproval(context.Background(), chat.Thread{Surface: "slack", Channel: "control"}, chat.Approval{Title: "control"})
	require.NoError(t, err)
	assert.Equal(t, []string{"control"}, slack.asks, "the chat keeps an approval shown through it")
	assert.Zero(t, fake.Requests().Authorize+fake.Requests().Token, "no sign-in was started at tracker's authorization server")
}

// TestNoSecretAnywhere: one run connects tracker (OAuth, with the client
// secret of crm-app), has a session call echo on tracker, on wiki (Basic)
// and on maps (a query key), each of which answers with what it was sent,
// refreshes tracker's token once, fails once at the token endpoint with a
// body that quotes the secrets, and disconnects tracker. No token,
// password, key, client secret, state or PKCE verifier, nor secrets.key,
// is then in anything kōjō wrote or showed: the steps, the audit log, the
// whole log at debug level, the report, the API's answers, what the
// models were sent, what the sandbox was given, and the session as the
// store holds it. The search looks for each secret in the forms it takes
// in transit, and finds them where they must be: what the token endpoint,
// wiki and maps received.
func TestNoSecretAnywhere(t *testing.T) {
	ctx := context.Background()
	const (
		crmSecret     = "crm-client-secret-of-the-deployer"
		basicPassword = "wiki-password-of-the-deployer"
		// A key with characters a query escapes, so the escaped form is
		// one to look for.
		queryKey = "maps+key/of=the-deployer"
	)
	fake := mcplogintest.New(t, mcplogintest.Options{Clients: map[string]string{"crm-app": crmSecret}})
	wiki := newRecorder(t, nil, "", func(string) http.Handler { return echoMCP() })
	maps := newRecorder(t, nil, "", func(string) http.Handler { return echoMCP() })
	i := devInstall()
	i.creds["crm-app"] = crmClient(fake, crmSecret)
	i.creds["wiki"] = config.NamedCredential{Type: config.CredentialBasic, Username: "svc", Value: basicPassword, Hosts: []string{wiki.Host}}
	i.creds["maps"] = config.NamedCredential{Type: config.CredentialQuery, Param: "key", Value: queryKey, Hosts: []string{maps.Host}}
	// Everything any part logs goes to the install's log at debug level:
	// the engine, the resolver and the dashboard have it, and doctor logs
	// through slog's default.
	previous := slog.Default()
	slog.SetDefault(i.logger())
	t.Cleanup(func() { slog.SetDefault(previous) })

	// latestRefresh is the refresh token tracker holds now.
	latestRefresh := func() string {
		var rt string
		for _, tok := range fake.Tokens() {
			if strings.HasPrefix(tok, "rt-") {
				rt = tok
			}
		}
		return rt
	}
	f := loginsFactory(t, i, [][]string{{"tracker__echo", "wiki__echo", "maps__echo"}, {"tracker__echo"}, {"tracker__echo"}}, map[int]func(){
		// The token is due: the call refreshes it.
		1: func() { i.clock.Add(2 * time.Hour) },
		// Due again, and the token endpoint refuses with a body that
		// quotes the secrets.
		2: func() {
			i.clock.Add(2 * time.Hour)
			fake.Fail("token", http.StatusBadRequest, nil, `{"error":"invalid_grant","error_description":"refresh token `+
				latestRefresh()+` of crm-app, whose secret is `+crmSecret+`, is not valid"}`, 1)
		},
	}, "tracker", "wiki", "maps")
	f.putServers(map[string]config.MCPServer{
		"tracker": {URL: fake.URL, OAuth: &config.MCPOAuth{Client: "crm-app"}, Tools: []string{"*"}},
		"wiki":    {URL: wiki.URL + "/mcp", Credential: "wiki", Tools: []string{"*"}},
		"maps":    {URL: maps.URL + "/mcp", Credential: "maps", Tools: []string{"*"}},
	})
	driver := &copyRecorder{Driver: f.engine.Driver.(*sandboxfake.Driver)}
	f.engine.Driver = driver
	boot := i.boot()
	d := newLoginsDashboard(t, i, f, func(ctx context.Context, _ bool) any {
		return doctor.Run(ctx, doctor.Deps{Boot: boot, Store: f.store, Config: f.cfg, Models: f.model, Driver: driver,
			Forges: f.engine.Forges, SkipProbe: true, Skills: f.engine.Skills, Logins: f.engine.Logins})
	})
	admin := apiTokens[config.RoleAdmin]
	// shown is every answer of the API that could show a login, at one
	// moment, by its path.
	shown := map[string]string{}
	show := func(moment, sessionID string) {
		paths := []string{"/api/v1/mcp/logins", "/api/v1/mcp/servers", "/api/v1/credentials", "/api/v1/audit?limit=500",
			"/api/v1/doctor", "/api/v1/config/export"}
		if sessionID != "" {
			paths = append(paths, "/api/v1/sessions/"+sessionID, "/api/v1/sessions/"+sessionID+"/report")
		}
		for _, p := range paths {
			a := d.do(t, http.MethodGet, p, admin, nil, nil)
			require.Equal(t, http.StatusOK, a.status, "%s: %s", p, a.body)
			shown["GET "+p+", "+moment] = a.body
		}
	}

	// Connect, through the dashboard.
	cookie, authorize := d.connect(t, "tracker")
	au, err := url.Parse(authorize)
	require.NoError(t, err)
	state := au.Query().Get("state")
	require.NotEmpty(t, state)
	cb, err := fake.Approve(ctx, authorize)
	require.NoError(t, err)
	code := cb.Query().Get("code")
	require.Equal(t, "/settings/mcp?scope=org&login=tracker&result=connected", d.callback(t, cb.RawQuery, cookie))
	var verifier string
	for _, q := range fake.Seen() {
		if q.Endpoint == "token" && q.Form.Get("grant_type") == "authorization_code" {
			verifier = q.Form.Get("code_verifier")
		}
	}
	require.NotEmpty(t, verifier)
	show("connected", "")

	// The session, with its refresh and the failed one.
	id := f.runLookup("no-secret")
	require.Equal(t, 2, fake.Requests().Refresh, "one refresh worked, and one was refused with the body")
	row, err := i.store.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
	require.NoError(t, err)
	require.Equal(t, store.MCPLoginNeedsLogin, row.Status, "the refused refresh lost the login")
	show("after the session", id)

	// Disconnect, with an API token, as the MCP surface and the CLI do.
	a := d.do(t, http.MethodDelete, "/api/v1/mcp/logins?scope=org&server=tracker", admin, nil, nil)
	require.Equal(t, http.StatusOK, a.status, a.body)
	shown["DELETE /api/v1/mcp/logins"] = a.body
	show("disconnected", id)

	// The secrets, in every form.
	var secrets []secretForm
	for _, tok := range fake.Tokens() {
		secrets = append(secrets, formsOf("a token tracker's authorization server issued", tok)...)
	}
	secrets = append(secrets, formsOf("crm-app's client secret", crmSecret)...)
	secrets = append(secrets, basicForms("crm-app's client secret", "crm-app", crmSecret)...)
	secrets = append(secrets, formsOf("wiki's password", basicPassword)...)
	secrets = append(secrets, basicForms("wiki's password", "svc", basicPassword)...)
	secrets = append(secrets, formsOf("maps's query key", queryKey)...)
	secrets = append(secrets, formsOf("the sign-in's state", state)...)
	secrets = append(secrets, formsOf("the sign-in's PKCE verifier", verifier)...)
	secrets = append(secrets, formsOf("the sign-in's code", code)...)
	secrets = append(secrets, formsOf("secrets.key", loginsSecretsKey)...)

	// The places.
	places := map[string]string{"the session's steps": f.stepsText(id), "the log": i.log.String()}
	for k, v := range shown {
		places["the answer of "+k] = v
	}
	audit, err := f.store.ListAudit(ctx, store.AuditFilter{Limit: 10000})
	require.NoError(t, err)
	var actions []string
	for _, a := range audit {
		actions = append(actions, a.Action)
	}
	require.Contains(t, actions, "mcp.login", "the audit log searched holds the connect")
	places["the audit log"] = jsonText(t, audit)
	ses, err := f.store.GetSession(ctx, id)
	require.NoError(t, err)
	places["the session, its checkpoint and result, as stored"] = jsonText(t, ses)
	for n, req := range f.model.calls {
		places[fmt.Sprintf("model request %d (%s)", n, req.Purpose)] = jsonText(t, req)
	}
	places["the sandbox's policies"] = jsonText(t, driver.Policies())
	places["the sandbox's commands"] = jsonText(t, driver.Execs())
	places["the sandboxes' specifications"] = jsonText(t, driver.created())
	for n, file := range driver.files() {
		places[fmt.Sprintf("file %d copied into a sandbox", n)] = string(file)
	}
	require.NotEmpty(t, driver.created(), "the session had a sandbox")
	require.NotEmpty(t, driver.Execs(), "the sandbox ran commands")
	require.NotEmpty(t, f.model.calls, "the models were asked")

	for place, text := range places {
		assert.Empty(t, found(text, secrets), "in %s", place)
	}
	// What the session got from each server came from it: the calls were
	// answered, so their answers were there to leak.
	answers := strings.Join(f.answers(), "\n")
	assert.Contains(t, answers, "authorization: ", "the servers' answers reached the skill")
	assert.GreaterOrEqual(t, strings.Count(answers, "authorization: "), 4, "tracker twice, wiki and maps")

	// The positive controls: the same search, on what the servers
	// received, finds the secrets that had to go there.
	var tokenEndpoint, wikiGot, mapsGot strings.Builder
	for _, q := range fake.Seen() {
		if q.Endpoint == "token" {
			tokenEndpoint.WriteString(q.Header.Get("Authorization") + "\n" + q.Body + "\n")
		}
	}
	for _, q := range wiki.requests() {
		wikiGot.WriteString(q.Header.Get("Authorization") + "\n")
	}
	for _, q := range maps.requests() {
		mapsGot.WriteString(q.RawQuery + "\n")
	}
	atToken := found(tokenEndpoint.String(), secrets)
	assert.Contains(t, atToken, "crm-app's client secret, the form-encoded Basic pair (base64)", "the token endpoint got the client secret")
	assert.Contains(t, atToken, "the sign-in's PKCE verifier (as it is)", "the token endpoint got the verifier")
	assert.Contains(t, atToken, "the sign-in's code (as it is)", "the token endpoint got the code")
	assert.Contains(t, atToken, "a token tracker's authorization server issued (as it is)", "the token endpoint got the refresh token")
	assert.Contains(t, found(wikiGot.String(), secrets), "wiki's password, the Basic pair (base64)", "wiki got its password")
	assert.Contains(t, found(mapsGot.String(), secrets), "maps's query key (escaped for a query)", "maps got its key")
}

// jsonText is v as JSON.
func jsonText(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	return string(raw)
}
