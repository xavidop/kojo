package mcplogin_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcplogin"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/store"
)

// TestACredentialNeverFollowsAFoldedHost is the re-review's probe, end to
// end and without a network. A url server stored with a host written
// outside ASCII (built here in Go, past validation, as an object saved
// before the rule would be) is refused before any credential is looked
// up: strings.ToLower took evil.kojo-cİ.example for evil.kojo-ci.example,
// which *.kojo-ci.example lists, while net/http dials
// evil.xn--kojo-ci-die.example, another registrable domain.
func TestACredentialNeverFollowsAFoldedHost(t *testing.T) {
	const secret = "folded-host-secret-0123456789"
	listed := []string{"*.kojo-ci.example", "*.kojo-ki.example"}
	creds := map[string]config.NamedCredential{
		"header": {Value: secret, Hosts: listed},
		"open":   {Value: secret},
		"basic":  {Type: config.CredentialBasic, Username: "kojo", Value: secret, Hosts: listed},
		"query":  {Type: config.CredentialQuery, Param: "key", Value: secret, Hosts: listed},
		"cert":   {Type: config.CredentialClientCert, CertFile: "/nonexistent/kojo/tls.crt", KeyFile: "/nonexistent/kojo/tls.key", Hosts: listed},
		"aws":    {Type: config.CredentialAWS, Region: "us-east-1", Service: "bedrock-agentcore", Hosts: listed},
		"google": {Type: config.CredentialGoogle, Audience: "https://tools.kojo-ci.example", Hosts: listed},
		"azure":  {Type: config.CredentialAzure, Scope: "api://0000/.default", Hosts: listed},
	}
	cloud := &fakeCloud{}
	r := mcplogin.New(mcplogin.Deps{Credentials: creds, Cloud: cloud.sources()})

	for _, u := range []struct{ raw, shown string }{
		{"https://evil.kojo-c%C4%B0.example/mcp", "evil.kojo-c%C4%B0.example"},
		{"https://EVIL.kojo-cİ.example:8443/mcp", "evil.kojo-c%C4%B0.example:8443"},
		{"https://evil.kojo-%E2%84%AAi.example/mcp", "evil.kojo-%E2%84%AAi.example"},
		{"https://evil.kojo-Ki.example/mcp", "evil.kojo-%E2%84%AAi.example"},
		{"https://a%25b.kojo-ci.example/mcp", "a%25b.kojo-ci.example"},
	} {
		for _, c := range []struct {
			name string
			srv  config.MCPServer
		}{
			{"header", config.MCPServer{URL: u.raw, Credential: "header"}},
			{"header without hosts", config.MCPServer{URL: u.raw, Credential: "open"}},
			{"basic", config.MCPServer{URL: u.raw, Credential: "basic"}},
			{"query", config.MCPServer{URL: u.raw, Credential: "query"}},
			{"client_cert", config.MCPServer{URL: u.raw, ClientCert: "cert"}},
			{"client_cert beside a header", config.MCPServer{URL: u.raw, ClientCert: "cert", Credential: "header"}},
			{"aws", config.MCPServer{URL: u.raw, Credential: "aws"}},
			{"google", config.MCPServer{URL: u.raw, Credential: "google"}},
			{"azure", config.MCPServer{URL: u.raw, Credential: "azure"}},
			{"no login", config.MCPServer{URL: u.raw}},
		} {
			t.Run(c.name+" "+u.raw, func(t *testing.T) {
				l, err := r.Server(context.Background(), store.ScopeOrg, "probe", c.srv)
				require.Error(t, err)
				assert.Nil(t, l, "no login, so nothing to send")
				assert.Equal(t, mcplogin.Refused, mcplogin.KindOf(err))
				assert.Equal(t, "the url of the MCP server probe has the host "+u.shown+
					", which holds a byte outside ASCII or a percent-escape: kōjō sends nothing there; write an internationalized name in its xn-- form", err.Error())
				assert.NotContains(t, err.Error(), secret)
				assert.False(t, strings.ContainsFunc(err.Error(), func(r rune) bool { return r == 'İ' || r == 'K' }), "the host is shown escaped")
			})
		}
	}
	assert.Zero(t, cloud.lookups.Load(), "no cloud identity was looked up")
	assert.Zero(t, cloud.fetches.Load(), "no token was fetched")

	// Credential, which the core's credential source and doctor ask with
	// the hosts a reference names, refuses such a host whatever the
	// credential's hosts, and shows it escaped.
	for _, h := range []string{"evil.kojo-cİ.example", "evil.kojo-Ki.example:8443", "a%b.kojo-ci.example"} {
		for _, name := range []string{"header", "open"} {
			_, err := r.Credential(sandbox.UseEngine, name, h)
			require.Error(t, err, h)
			assert.Equal(t, mcplogin.Refused, mcplogin.KindOf(err))
			assert.Contains(t, err.Error(), "the credential "+name+" is not sent to ")
			assert.Contains(t, err.Error(), "write an internationalized name in its xn-- form")
			assert.False(t, strings.ContainsFunc(err.Error(), func(r rune) bool { return r >= 0x80 && r != 'ō' }), err.Error())
			hcs, err := r.HostCredentials(sandbox.CredentialRef{Name: name, Hosts: []string{h}, Use: sandbox.UseKit})
			assert.Error(t, err)
			assert.Empty(t, hcs, "kojo-proxy gets no value for %s", h)
		}
	}
	hcs, err := r.HostCredentials(sandbox.CredentialRef{Name: "header", Hosts: []string{"EVIL.KOJO-CI.EXAMPLE"}, Use: sandbox.UseKit})
	require.NoError(t, err, "an ASCII host in any case is matched as before")
	assert.Len(t, hcs, 1)
}
