package config_test

import (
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
		"name":    "credentials:\n  Bad_Name: { value: k }\n",
		"forge":   "credentials:\n  forgejo: { value: k }\n",
		"empty":   "credentials:\n  a: { value: \"${EMPTY}\" }\n",
		"header":  "credentials:\n  a: { value: k, header: \"bad header\" }\n",
		"format":  "credentials:\n  a: { value: k, format: \"Bearer\" }\n",
		"format2": "credentials:\n  a: { value: k, format: \"%s %s\" }\n",
		"crlf":    "credentials:\n  a: { value: \"k\\r\\nX-Evil: 1\" }\n",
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
	_, err = config.Parse([]byte(credBase+"credentials:\n  anthropic: { value: k, header: x-api-key, format: \"%s\" }\nmcp:\n  private_hosts: [mcp.svc]\n"), env)
	require.NoError(t, err)
}

func TestRedactedMasksCredentials(t *testing.T) {
	b := &config.Boot{Credentials: map[string]config.NamedCredential{"a": {Value: "secret"}}}
	assert.Equal(t, "***", b.Redacted().Credentials["a"].Value)
	assert.Equal(t, "secret", b.Credentials["a"].Value)
}
