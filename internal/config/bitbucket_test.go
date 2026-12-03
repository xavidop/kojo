package config_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
)

// bitbucketDoc is a valid kojo.yaml around a forges.bitbucket block.
func bitbucketDoc(block string) []byte {
	return []byte(`
server: { public_url: https://k.example, auth: { tokens: [{ name: ci, token: 0123456789abcdef0123 }] } }
database: { url: postgres://db/kojo }
models: { tiers: { fast: { provider: anthropic, model: a }, strong: { provider: anthropic, model: b } } }
sandbox: { driver: sbx }
forges: { bitbucket: ` + block + ` }
`)
}

func TestBitbucketConfig(t *testing.T) {
	env := func(name string) (string, bool) {
		v, ok := map[string]string{"BB_TOKEN": "ATATT3xFfGF0-api-token-value", "BB_SECRET": "webhook-secret-value"}[name]
		return v, ok
	}

	boot, err := config.Parse(bitbucketDoc(`{ workspace: acme, token: "${BB_TOKEN}", webhook_secret: "${BB_SECRET}" }`), env)
	require.NoError(t, err)
	require.NotNil(t, boot.Forges.Bitbucket)
	assert.Equal(t, config.Bitbucket{Workspace: "acme", Token: "ATATT3xFfGF0-api-token-value", WebhookSecret: "webhook-secret-value"}, *boot.Forges.Bitbucket)
	assert.Equal(t, []string{"bitbucket"}, boot.ForgeNames())

	t.Run("the secrets are masked", func(t *testing.T) {
		red := boot.Redacted()
		raw, err := json.Marshal(red)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), "ATATT3xFfGF0-api-token-value")
		assert.NotContains(t, string(raw), "webhook-secret-value")
		assert.Equal(t, "acme", red.Forges.Bitbucket.Workspace, "the workspace is not a secret")
		assert.Equal(t, "ATATT3xFfGF0-api-token-value", boot.Forges.Bitbucket.Token, "the original is untouched")
	})

	for name, tc := range map[string]struct{ block, want string }{
		"no workspace":      {`{ token: tok, webhook_secret: s }`, "forges.bitbucket needs workspace, token and webhook_secret"},
		"no token":          {`{ workspace: acme, webhook_secret: s }`, "forges.bitbucket needs workspace, token and webhook_secret"},
		"no webhook secret": {`{ workspace: acme, token: tok }`, "forges.bitbucket needs workspace, token and webhook_secret"},
		"a repository path": {`{ workspace: acme/widgets, token: tok, webhook_secret: s }`, "is not a workspace ID"},
		"a URL":             {`{ workspace: "https://bitbucket.org/acme", token: tok, webhook_secret: s }`, "is not a workspace ID"},
		"unknown key":       {`{ workspace: acme, token: tok, webhook_secret: s, base_url: "https://bitbucket.example.com" }`, "base_url"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := config.Parse(bitbucketDoc(tc.block), env)
			require.Error(t, err)
			assert.ErrorContains(t, err, tc.want)
		})
	}
}
