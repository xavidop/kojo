package mcplogin_test

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcplogin"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
)

const (
	headerSecret = "key-0123456789"
	basicSecret  = "password-1234"
	clientSecret = "secret-0123456789"
)

// credentials holds one credential of every type, each for mcp.example.
func credentials() map[string]config.NamedCredential {
	hosts := []string{"mcp.example"}
	return map[string]config.NamedCredential{
		"docs-key": {Value: headerSecret, Hosts: hosts},
		"wiki":     {Type: config.CredentialBasic, Username: "kojo", Value: basicSecret, Hosts: hosts},
		"maps":     {Type: config.CredentialQuery, Param: "api_key", Value: headerSecret, Hosts: hosts},
		"internal": {Type: config.CredentialClientCert, CertFile: "/etc/kojo/client.pem", KeyFile: "/etc/kojo/client-key.pem", Hosts: hosts},
		"gateway":  {Type: config.CredentialAWS, Region: "us-east-1", Service: "execute-api", Hosts: hosts},
		"tools":    {Type: config.CredentialGoogle, Audience: "https://tools.example", Hosts: hosts},
		"graph":    {Type: config.CredentialAzure, Scope: "api://graph/.default", Hosts: hosts},
		"crm-app":  {Type: config.CredentialOAuthClient, ClientID: "abc", Value: clientSecret, TokenHosts: []string{"auth.example"}, Hosts: hosts},
	}
}

var uses = []sandbox.CredentialUse{sandbox.UseKit, sandbox.UseEngine, sandbox.UsePlugin, sandbox.UseCommandEnv, sandbox.UseURLServer}

// Every type against every use: a header credential goes to anyone who
// names it, a basic one to anyone but an engine, the types kojo-proxy
// cannot set as a header to a url MCP server alone, and a client
// certificate or an OAuth client to no one through the credential field.
func TestCredentialByUse(t *testing.T) {
	r := mcplogin.New(mcplogin.Deps{Credentials: credentials()})
	onlyURL := func(name, kind string) map[sandbox.CredentialUse]string {
		out := map[sandbox.CredentialUse]string{sandbox.UseURLServer: ""}
		for _, u := range uses[:4] {
			out[u] = fmt.Sprintf("credential %s is of type %s, which only a url MCP server can use, not %s", name, kind, u)
		}
		return out
	}
	clientCert := onlyURL("internal", "client_cert")
	clientCert[sandbox.UseURLServer] = "credential internal is of type client_cert: name it as the server's client_cert"
	oauthClient := onlyURL("crm-app", "oauth_client")
	oauthClient[sandbox.UseURLServer] = "credential crm-app is of type oauth_client: name it in the server's oauth block as client"
	want := map[string]map[sandbox.CredentialUse]string{
		"docs-key": {},
		"wiki":     {sandbox.UseEngine: "credential wiki is of type basic: an engine's key is one value, use a header credential"},
		"maps":     onlyURL("maps", "query"),
		"gateway": {
			sandbox.UseKit:        "credential gateway is of type aws, which only a url MCP server can use, not a kit",
			sandbox.UseEngine:     "credential gateway is of type aws, which only a url MCP server can use, not an engine",
			sandbox.UsePlugin:     "credential gateway is of type aws, which only a url MCP server can use, not a plugin",
			sandbox.UseCommandEnv: "credential gateway is of type aws, which only a url MCP server can use, not a command server's env",
		},
		"tools":    onlyURL("tools", "google"),
		"graph":    onlyURL("graph", "azure"),
		"internal": clientCert,
		"crm-app":  oauthClient,
	}
	creds := credentials()
	require.Len(t, want, len(creds), "every credential type is in the table")
	for name, refusals := range want {
		for _, use := range uses {
			t.Run(name+" for "+use.String(), func(t *testing.T) {
				// With the host and without: the type is checked either way.
				for _, hosts := range [][]string{nil, {"mcp.example"}} {
					nc, err := r.Credential(use, name, hosts...)
					msg := refusals[use]
					if msg == "" {
						require.NoError(t, err)
						assert.Equal(t, creds[name], nc)
						continue
					}
					require.EqualError(t, err, msg)
					assert.Equal(t, mcplogin.Refused, mcplogin.KindOf(err))
					var e *mcplogin.Error
					require.ErrorAs(t, err, &e)
					assert.Equal(t, msg, e.Msg)
					assert.Equal(t, config.NamedCredential{}, nc, "a refusal gives nothing of the credential")
					for _, s := range []string{headerSecret, basicSecret, clientSecret} {
						assert.NotContains(t, err.Error(), s)
					}
				}
			})
		}
	}
}

// A host outside the credential's hosts is refused in the words
// config.NamedCredential.HostsError gives, for every use; a port is part
// of an entry.
func TestCredentialHosts(t *testing.T) {
	r := mcplogin.New(mcplogin.Deps{Credentials: map[string]config.NamedCredential{
		"docs-key": {Value: headerSecret, Hosts: []string{"mcp.example", "*.acme.example", "llm.internal:8443"}},
		"open":     {Value: headerSecret},
		"gateway":  {Type: config.CredentialAWS, Region: "us-east-1", Service: "execute-api", Hosts: []string{"gw.example"}},
	}})
	for _, use := range uses {
		for _, hosts := range [][]string{
			{"mcp.example"},
			{"mcp.example", "a.acme.example", "llm.internal:8443"},
		} {
			_, err := r.Credential(use, "docs-key", hosts...)
			require.NoError(t, err, "%s %v", use, hosts)
		}
		for host, refused := range map[string]string{
			"evil.example": "evil.example",
			// One host outside is enough.
			"mcp.example evil.example": "evil.example",
			// host:8443 is not covered by host, nor host by host:8443.
			"mcp.example:8443": "mcp.example:8443",
			"llm.internal":     "llm.internal",
			// A pattern wider than the credential's own.
			"*.example": "*.example",
		} {
			_, err := r.Credential(use, "docs-key", strings.Fields(host)...)
			require.EqualError(t, err, config.NamedCredential{}.HostsError("docs-key", refused).Error(), "%s %s", use, host)
			assert.Equal(t, "the credential docs-key may not be sent to "+refused+": kojo.yaml lists the hosts it is for (credentials.docs-key.hosts)", err.Error())
			assert.Equal(t, mcplogin.Refused, mcplogin.KindOf(err))
		}
		// A header credential that lists no hosts goes to any host.
		_, err := r.Credential(use, "open", "anywhere.example", "else.example:8443")
		require.NoError(t, err)
	}
	_, err := r.Credential(sandbox.UseURLServer, "gateway", "gw.example:8443")
	require.EqualError(t, err, "the credential gateway may not be sent to gw.example:8443: kojo.yaml lists the hosts it is for (credentials.gateway.hosts)")
	_, err = r.Credential(sandbox.UseURLServer, "gateway", "gw.example")
	require.NoError(t, err)
}

// A name kojo.yaml does not hold is NotFound, which is store.ErrNotFound
// as well; so is a credential sent as a header that holds no value.
func TestCredentialNotFound(t *testing.T) {
	r := mcplogin.New(mcplogin.Deps{Credentials: map[string]config.NamedCredential{
		"docs-key": {Value: headerSecret},
		"empty":    {},
		"gateway":  {Type: config.CredentialAWS, Region: "us-east-1", Service: "execute-api", Hosts: []string{"gw.example"}},
	}})
	assert.True(t, r.Has("docs-key"))
	assert.True(t, r.Has("gateway"), "a type that holds no value in kojo.yaml is held all the same")
	for _, name := range []string{"nope", "", "empty"} {
		assert.False(t, r.Has(name), name)
		_, err := r.Credential(sandbox.UseKit, name, "mcp.example")
		require.EqualError(t, err, fmt.Sprintf("credential %q is not known to this deployment", name))
		assert.Equal(t, mcplogin.NotFound, mcplogin.KindOf(err))
		require.ErrorIs(t, err, store.ErrNotFound)
		_, err = r.HostCredentials(sandbox.CredentialRef{Name: name, Hosts: []string{"mcp.example"}})
		assert.Equal(t, mcplogin.NotFound, mcplogin.KindOf(err))
	}
	assert.False(t, mcplogin.New(mcplogin.Deps{}).Has("docs-key"))
}

func TestKindOf(t *testing.T) {
	assert.Equal(t, mcplogin.Kind(0), mcplogin.KindOf(nil))
	assert.Equal(t, mcplogin.Kind(0), mcplogin.KindOf(errors.New("other")))
	refused := &mcplogin.Error{Kind: mcplogin.Refused, Msg: "no"}
	assert.Equal(t, mcplogin.Refused, mcplogin.KindOf(fmt.Errorf("wrapped: %w", refused)))
	assert.NoError(t, errors.Unwrap(refused))
	// A NotFound error built by hand is store.ErrNotFound too.
	require.ErrorIs(t, &mcplogin.Error{Kind: mcplogin.NotFound, Msg: "gone"}, store.ErrNotFound)
	assert.NotErrorIs(t, refused, store.ErrNotFound)
}

// A kit's reference to a basic credential is the Basic header on each of
// its hosts; an engine's reference, with a header and format of its own,
// sends a header credential's value that way, as before; a plugin's is set
// on git's fetch only.
func TestHostCredentialsBasic(t *testing.T) {
	creds := credentials()
	creds["wiki"] = config.NamedCredential{Type: config.CredentialBasic, Username: "kojo", Value: basicSecret, Hosts: []string{"mcp.example", "wiki.example"}}
	creds["anthropic"] = config.NamedCredential{Value: headerSecret, Header: "authorization", Format: "Key %s"}
	r := mcplogin.New(mcplogin.Deps{Credentials: creds})
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("kojo:"+basicSecret))

	got, err := r.HostCredentials(sandbox.CredentialRef{Name: "wiki", Hosts: []string{"mcp.example", "wiki.example"}})
	require.NoError(t, err)
	assert.Equal(t, []sandbox.HostCredential{
		{Name: "wiki", Host: "mcp.example", Header: "Authorization", Value: basic, Placeholder: "kojo-placeholder-wiki"},
		{Name: "wiki", Host: "wiki.example", Header: "Authorization", Value: basic, Placeholder: "kojo-placeholder-wiki"},
	}, got)

	got, err = r.HostCredentials(sandbox.CredentialRef{Name: "anthropic", Hosts: []string{"api.anthropic.com"},
		Header: "x-api-key", Format: "%s", Use: sandbox.UseEngine})
	require.NoError(t, err)
	assert.Equal(t, []sandbox.HostCredential{{Name: "anthropic", Host: "api.anthropic.com", Header: "x-api-key", Value: headerSecret,
		Placeholder: "kojo-placeholder-anthropic"}}, got)

	// Without a header of its own, the credential's header and format.
	got, err = r.HostCredentials(sandbox.CredentialRef{Name: "anthropic", Hosts: []string{"api.anthropic.com"}, Use: sandbox.UseCommandEnv})
	require.NoError(t, err)
	assert.Equal(t, "authorization", got[0].Header)
	assert.Equal(t, "Key "+headerSecret, got[0].Value)

	got, err = r.HostCredentials(sandbox.CredentialRef{Name: "docs-key", Hosts: []string{"mcp.example"}, GitFetch: true, Use: sandbox.UsePlugin})
	require.NoError(t, err)
	assert.Equal(t, []sandbox.HostCredential{{Name: "docs-key", Host: "mcp.example", Header: "Authorization", Value: "Bearer " + headerSecret,
		Placeholder: "kojo-placeholder-docs-key", ReadOnly: true, GitFetch: true}}, got)

	// A basic credential is no engine's key.
	_, err = r.HostCredentials(sandbox.CredentialRef{Name: "wiki", Hosts: []string{"wiki.example"}, Header: "x-api-key", Format: "%s", Use: sandbox.UseEngine})
	require.EqualError(t, err, "credential wiki is of type basic: an engine's key is one value, use a header credential")

	// A reference names the hosts to set the credential on.
	_, err = r.HostCredentials(sandbox.CredentialRef{Name: "wiki"})
	require.EqualError(t, err, "credential wiki: the reference names no hosts to set it on")
	assert.Equal(t, mcplogin.Refused, mcplogin.KindOf(err))
}

// kojo-proxy sets a header, so a type that is not sent as one gives no
// host credential, whoever names it: not even a url server's reference,
// for which Credential gives it.
func TestHostCredentialsSendNoEmptyHeader(t *testing.T) {
	r := mcplogin.New(mcplogin.Deps{Credentials: credentials()})
	for _, name := range []string{"maps", "gateway", "tools", "graph", "internal", "crm-app"} {
		for _, use := range uses {
			got, err := r.HostCredentials(sandbox.CredentialRef{Name: name, Hosts: []string{"mcp.example"}, Use: use})
			require.Error(t, err, "%s %s", name, use)
			assert.Equal(t, mcplogin.Refused, mcplogin.KindOf(err))
			assert.Empty(t, got)
		}
	}
	_, err := r.HostCredentials(sandbox.CredentialRef{Name: "gateway", Hosts: []string{"mcp.example"}, Use: sandbox.UseURLServer})
	require.EqualError(t, err, "credential gateway is of type aws, which is not sent as a header")
}

func TestBootDeps(t *testing.T) {
	st := memory.New()
	boot := &config.Boot{Dev: true, Credentials: credentials(), MCP: config.MCPBoot{PrivateHosts: []string{"mcp.internal"}}}
	boot.Server.PublicURL = "https://kojo.example"
	d, err := mcplogin.BootDeps(boot, st, nil)
	require.NoError(t, err)
	assert.Equal(t, boot.Credentials, d.Credentials)
	assert.Equal(t, store.Store(st), d.Store)
	assert.Equal(t, "https://kojo.example", d.PublicURL)
	assert.Equal(t, []string{"mcp.internal"}, d.PrivateHosts)
	assert.True(t, d.Dev)
	assert.Nil(t, d.Keys, "no secrets.key, no keyring")

	boot.Secrets.Key = strings.Repeat("k", 32)
	d, err = mcplogin.BootDeps(boot, st, nil)
	require.NoError(t, err)
	require.NotNil(t, d.Keys)
	assert.NotEmpty(t, d.Keys.KeyID())
	r, err := mcplogin.FromBoot(boot, st, nil)
	require.NoError(t, err)
	assert.True(t, r.Has("docs-key"))

	boot.Secrets.Key = "short-key"
	_, err = mcplogin.FromBoot(boot, st, nil)
	require.Error(t, err)
	assert.Equal(t, mcplogin.Refused, mcplogin.KindOf(err))
	assert.NotContains(t, err.Error(), "short-key")

	r, err = mcplogin.FromBoot(nil, st, nil)
	require.NoError(t, err)
	assert.False(t, r.Has("docs-key"))
}
