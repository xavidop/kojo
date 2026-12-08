package config_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
)

func TestNamedCredentialDefaults(t *testing.T) {
	c := config.NamedCredential{Value: "k"}
	assert.Equal(t, "Authorization", c.HeaderName())
	assert.Equal(t, "Bearer k", c.HeaderValue())
	c = config.NamedCredential{Value: "k", Header: "x-api-key", Format: "%s"}
	assert.Equal(t, "x-api-key", c.HeaderName())
	assert.Equal(t, "k", c.HeaderValue())
}

const credBase = `
server:
  public_url: https://kojo.example.com
  auth:
    tokens:
      - name: admin
        token: "0123456789abcdef0123456789abcdef"
database:
  url: postgres://u:p@h/db
models:
  tiers:
    fast: { provider: anthropic, model: claude-opus-5-5 }
    strong: { provider: anthropic, model: claude-opus-5-5 }
sandbox:
  driver: fake
dev: true
forges:
  forgejo: { base_url: "https://f.example.com", token: "t", webhook_secret: "0123456789abcdef0123456789abcdef" }
`

func TestBootRefusesBadCredentials(t *testing.T) {
	env := func(n string) (string, bool) { return "", n == "EMPTY" }
	cases := map[string]string{
		"name":    "credentials:\n  Bad_Name: { value: key-0123456789 }\n",
		"forge":   "credentials:\n  forgejo: { value: key-0123456789 }\n",
		"empty":   "credentials:\n  a: { value: \"${EMPTY}\" }\n",
		"header":  "credentials:\n  a: { value: key-0123456789, header: \"bad header\" }\n",
		"format":  "credentials:\n  a: { value: key-0123456789, format: \"Bearer\" }\n",
		"format2": "credentials:\n  a: { value: key-0123456789, format: \"%s %s\" }\n",
		"crlf":    "credentials:\n  a: { value: \"key-0123456789\\r\\nX-Evil: 1\" }\n",
		"port":    "mcp:\n  private_hosts: [\"mcp.svc:8080\"]\n",
	}
	_, err := config.Parse([]byte(credBase), env)
	require.NoError(t, err, "the base file is valid")
	for name, extra := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := config.Parse([]byte(credBase+extra), env)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "unmarshal")
			assert.NotContains(t, err.Error(), "X-Evil")
		})
	}
	_, err = config.Parse([]byte(credBase+"credentials:\n  anthropic: { value: key-0123456789, header: x-api-key, format: \"%s\" }\nmcp:\n  private_hosts: [mcp.svc]\n"), env)
	require.NoError(t, err)
}

// A credential's value is taken out, as text, of what an MCP server that
// was given it answers. A value of a few bytes would take ordinary text out
// of every answer, and cannot be kept out of one: the loader refuses a
// value shorter than 8 bytes, without quoting it.
func TestBootRefusesAShortCredential(t *testing.T) {
	env := func(n string) (string, bool) { return "abc", n == "SHORT" }
	for name, c := range map[string]struct {
		value string
		bytes int
	}{
		"one byte":             {"k", 1},
		"seven bytes":          {"1234567", 7},
		"from the environment": {`"${SHORT}"`, 3},
		"six bytes of three":   {"ééé", 6},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := config.Parse([]byte(credBase+"credentials:\n  a: { value: "+c.value+" }\n"), env)
			require.ErrorContains(t, err, fmt.Sprintf("credentials.a.value is %d bytes: a credential shorter than 8 bytes cannot be kept out of what a server answers", c.bytes))
			assert.NotContains(t, err.Error(), "1234567")
			assert.NotContains(t, err.Error(), "abc")
		})
	}
	for name, value := range map[string]string{"eight bytes": "12345678", "eight bytes of four": "éééé"} {
		t.Run(name, func(t *testing.T) {
			_, err := config.Parse([]byte(credBase+"credentials:\n  a: { value: "+value+" }\n"), env)
			require.NoError(t, err)
		})
	}
	// An empty value is said to be empty, once.
	_, err := config.Parse([]byte(credBase+"credentials:\n  a: { value: \"  \" }\n"), env)
	require.ErrorContains(t, err, "credentials.a.value is empty")
	assert.NotContains(t, err.Error(), "bytes")
}

func TestRedactedMasksCredentials(t *testing.T) {
	b := &config.Boot{Credentials: map[string]config.NamedCredential{"a": {Value: "secret"}}}
	assert.Equal(t, "***", b.Redacted().Credentials["a"].Value)
	assert.Equal(t, "secret", b.Credentials["a"].Value)
}

// A credential may list the only hosts it is for, written as egress entries.
func TestCredentialHosts(t *testing.T) {
	env := func(string) (string, bool) { return "", false }
	b, err := config.Parse([]byte(credBase+"credentials:\n  anthropic: { value: key-0123456789, hosts: [api.anthropic.com, \"*.acme.example\", \"llm.internal:8443\"] }\n  open: { value: key-0123456789 }\n"), env)
	require.NoError(t, err)
	nc := b.Credentials["anthropic"]
	for host, want := range map[string]bool{
		"api.anthropic.com":      true,
		"API.Anthropic.com":      true,
		"gw.acme.example":        true,
		"llm.internal:8443":      true,
		"llm.internal":           false, // the entry names a port: 443 is another
		"api.anthropic.com:8443": false, // and an entry without one is 443 and 80
		"api.openai.com":         false,
		"evil.example":           false,
		"acme.example":           false,
	} {
		assert.Equal(t, want, nc.AllowsHost(host), host)
	}
	// Without hosts it may go anywhere a day-2 object names.
	assert.True(t, b.Credentials["open"].AllowsHost("evil.example"))
	assert.ErrorContains(t, nc.HostsError("anthropic", "evil.example"), "credentials.anthropic.hosts")

	for name, hosts := range map[string]string{
		"a url":    "[\"https://api.anthropic.com\"]",
		"a path":   "[\"api.anthropic.com/v1\"]",
		"port 0":   "[\"api.anthropic.com:0\"]",
		"wildcard": "[\"*\"]",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := config.Parse([]byte(credBase+"credentials:\n  a: { value: key-0123456789, hosts: "+hosts+" }\n"), env)
			require.ErrorContains(t, err, "credentials.a.hosts")
		})
	}
}
