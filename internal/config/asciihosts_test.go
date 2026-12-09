package config_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
)

// The words of every refusal of a host written outside ASCII.
const xnForm = "write an internationalized name in its xn-- form"

// TestHostAllowedNeverFoldsUnicode: a host is compared as it is written,
// its ASCII letters in lower case and nothing else changed. Go's
// strings.ToLower maps U+0130 to i and the Kelvin sign (U+212A) to k, while
// net/http dials what IDNA makes of the host: evil.kojo-cİ.example is
// evil.xn--kojo-ci-die.example there, another registrable domain.
func TestHostAllowedNeverFoldsUnicode(t *testing.T) {
	patterns := []string{"*.kojo-ci.example", "*.kojo-ki.example", "api.example.com:8443"}
	for _, h := range []string{
		"evil.kojo-cİ.example",
		"evil.kojo-Ki.example",
		"evil.kojo-cİ.example:8443",
		"a%b.kojo-ci.example",
	} {
		assert.False(t, config.HostAllowed(patterns, h), h)
	}
	// A pattern written outside ASCII matches nothing, not even the same
	// bytes: no such host is matched (validation refuses the pattern).
	assert.False(t, config.HostAllowed([]string{"evil.kojo-cİ.example"}, "evil.kojo-cİ.example"))

	assert.True(t, config.HostAllowed(patterns, "EVIL.KOJO-CI.EXAMPLE"))
	assert.True(t, config.HostAllowed(patterns, "evil.kojo-ki.example"))
	assert.True(t, config.HostAllowed([]string{"*.KOJO-CI.Example"}, "evil.kojo-ci.example"), "a pattern in upper-case ASCII")
	assert.True(t, config.HostAllowed(patterns, "API.example.com:8443"))
	assert.False(t, config.HostAllowed(patterns, "api.example.com"), "host:port rules as before")
	assert.False(t, config.HostAllowed(patterns, "evil.kojo-ci.example:8443"))
}

// A credential is never sent to a host written outside ASCII: not by its
// hosts, nor by a header credential that lists none, nor by token_hosts.
func TestACredentialAllowsNoHostOutsideASCII(t *testing.T) {
	listed := config.NamedCredential{Value: "key-0123456789", Hosts: []string{"*.kojo-ci.example"}}
	open := config.NamedCredential{Value: "key-0123456789"}
	client := config.NamedCredential{Type: config.CredentialOAuthClient, ClientID: "c", Value: "secret-0123456789",
		Hosts: []string{"*.kojo-ci.example"}, TokenHosts: []string{"*.kojo-ci.example"}}
	for _, h := range []string{"evil.kojo-cİ.example", "evil.kojo-Ki.example", "a%b.kojo-ci.example"} {
		assert.False(t, listed.AllowsHost(h), h)
		assert.False(t, open.AllowsHost(h), "a header credential without hosts: %s", h)
		assert.False(t, client.AllowsTokenHost(h), h)
	}
	assert.True(t, listed.AllowsHost("evil.kojo-ci.example"))
	assert.True(t, open.AllowsHost("anything.example"))
	assert.True(t, client.AllowsTokenHost("auth.kojo-ci.example"))
}

// An egress entry, a credential's hosts and every other host pattern are
// written in ASCII.
func TestValidHostPatternIsASCII(t *testing.T) {
	for _, bad := range []string{"evil.kojo-cİ.example", "*.kojo-Ki.example", "évil.example:8443", "a%b.example", "a%25b.example"} {
		err := config.ValidHostPattern(bad)
		require.Error(t, err, bad)
		assert.Contains(t, err.Error(), xnForm, bad)
	}
	for _, ok := range []string{"xn--kojo-ci-die.example", "*.xn--kojo-ci-die.example:8443", "API.Example.com", "10.0.0.1"} {
		assert.NoError(t, config.ValidHostPattern(ok), ok)
	}
}

// Every day-2 address a named credential can follow is refused when its
// host holds a byte outside ASCII or a percent-escape, with an error that
// names the field; an xn-- host and an IP literal are accepted.
func TestADay2AddressIsWrittenInASCII(t *testing.T) {
	type field struct {
		name   string
		object string
		body   func(url string) string
		where  string
		// noIPv6: the field refused an IPv6 literal before this rule (a
		// plugin's host becomes an egress entry, which cannot be one).
		noIPv6 bool
	}
	fields := []field{
		{"an MCP server's url", config.ObjMCP, func(u string) string {
			return serverJSON("wiki", `"url":"`+u+`/mcp","credential":"wiki","tools":["*"]`)
		}, "servers.wiki: url: ", false},
		{"an MCP server's oauth issuer", config.ObjMCP, func(u string) string {
			return serverJSON("crm", `"url":"https://mcp.crm.example/mcp","oauth":{"issuer":"`+u+`"},"tools":["*"]`)
		}, "servers.crm.oauth.issuer: ", false},
		{"an engine's base_url", config.ObjAgents, func(u string) string {
			return engineJSON(`"base_url":"` + u + `/v1"`)
		}, "engines.claude-code: base_url: ", false},
		{"a plugin's source", config.ObjAgents, func(u string) string {
			return engineJSON(`"plugins":[{"name":"p","source":"` + u + `/p.git","ref":"` + sha40 + `","credential":"x"}]`)
		}, "engines.claude-code: plugins[0]: source: ", true},
	}
	refused := []string{
		"https://evil.kojo-c%C4%B0.example",
		"https://evil.kojo-cİ.example",
		"https://evil.kojo-%E2%84%AAi.example:8443",
		"https://evil.kojo-Ki.example",
		"https://a%25b.example",
	}
	accepted := []string{"https://evil.xn--kojo-ci-die.example", "https://203.0.113.7", "https://[2001:db8::1]:8443"}
	for _, f := range fields {
		for _, u := range refused {
			_, err := config.DecodeObject(f.object, []byte(f.body(u)))
			require.Error(t, err, "%s: %s", f.name, u)
			assert.Contains(t, err.Error(), f.where+"its host holds a byte outside ASCII or a percent-escape: "+xnForm, "%s: %s", f.name, u)
			assert.Equal(t, 1, strings.Count(err.Error(), xnForm), "one error for one host: %s", err)
		}
		for _, u := range accepted {
			if f.noIPv6 && strings.Contains(u, "[") {
				continue
			}
			_, err := config.DecodeObject(f.object, []byte(f.body(u)))
			assert.NoError(t, err, "%s: %s", f.name, u)
		}
	}
}

// A forge's base_url in kojo.yaml is written in ASCII too: its host becomes
// the sandbox's allowlist entry and the host of the forge's clone
// credential, and the loader says so at start.
func TestAForgeBaseURLIsWrittenInASCII(t *testing.T) {
	env := func(string) (string, bool) { return "", false }
	for name, doc := range map[string]string{
		"forgejo": strings.Replace(credBase, "https://f.example.com", "https://f.kojo-cİ.example", 1),
		"github": credBase + "  github: { app_id: \"1\", private_key: \"k\", webhook_secret: \"0123456789abcdef0123456789abcdef\"," +
			" base_url: \"https://ghe.kojo-%E2%84%AAi.example/api/v3\" }\n",
		"gitlab": credBase + "  gitlab: { token: \"t\", webhook_secret: \"0123456789abcdef0123456789abcdef\", base_url: \"https://gitlab.kojo-c%C4%B0.example\" }\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := config.Parse([]byte(doc), env)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "forges."+name+".base_url: its host holds a byte outside ASCII or a percent-escape: "+xnForm)
		})
	}
	_, err := config.Parse([]byte(strings.Replace(credBase, "https://f.example.com", "https://f.xn--kojo-ci-die.example", 1)), env)
	assert.NoError(t, err, "an xn-- host")
}

// A model provider's endpoint is plain http only on a loopback host, named
// in ASCII: localhoſt (the long s) is not localhost, whatever
// strings.EqualFold says.
func TestALoopbackHostIsNamedInASCII(t *testing.T) {
	require.NoError(t, config.ProviderURL("http://LocalHost:8080"))
	err := config.ProviderURL("http://localhoſt:8080")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must use https")
}
