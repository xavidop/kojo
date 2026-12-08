package config_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
)

// secretsDoc is a valid kojo.yaml followed by block, a secrets section.
func secretsDoc(block string) []byte {
	return []byte(`
server: { public_url: https://k.example, auth: { tokens: [{ name: ci, token: 0123456789abcdef0123 }] } }
database: { url: postgres://db/kojo }
models: { tiers: { fast: { provider: anthropic, model: a }, strong: { provider: anthropic, model: b } } }
sandbox: { driver: sbx }
` + block + "\n")
}

const (
	secretsKey   = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	previousKey  = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	shortSecrets = "abcdefghijklmnopqrstuvwxyz01234" // 31 bytes
)

func secretsEnv(name string) (string, bool) {
	v, ok := map[string]string{"KEY": secretsKey, "OLD": previousKey, "SHORT": shortSecrets}[name]
	return v, ok
}

func TestSecretsValidation(t *testing.T) {
	for name, tc := range map[string]struct {
		block string
		want  config.Secrets
	}{
		"no section":         {"", config.Secrets{}},
		"an empty section":   {"secrets: {}", config.Secrets{}},
		"a key":              {`secrets: { key: "${KEY}" }`, config.Secrets{Key: secretsKey}},
		"a key and an older": {`secrets: { key: "${KEY}", previous_keys: ["${OLD}"] }`, config.Secrets{Key: secretsKey, PreviousKeys: []string{previousKey}}},
	} {
		t.Run(name, func(t *testing.T) {
			boot, err := config.Parse(secretsDoc(tc.block), secretsEnv)
			require.NoError(t, err)
			assert.Equal(t, tc.want, boot.Secrets)
		})
	}

	for name, tc := range map[string]struct{ block, want string }{
		"a short key": {
			`secrets: { key: "${SHORT}" }`,
			"secrets.key is 31 bytes: it must be at least 32 bytes",
		},
		"previous keys without a key": {
			`secrets: { previous_keys: ["${OLD}"] }`,
			"secrets.previous_keys needs secrets.key",
		},
		"a previous key that is the key": {
			`secrets: { key: "${KEY}", previous_keys: ["${KEY}"] }`,
			"secrets.previous_keys[0] is secrets.key",
		},
		"a short previous key": {
			`secrets: { key: "${KEY}", previous_keys: ["${OLD}", "${SHORT}"] }`,
			"secrets.previous_keys[1] is 31 bytes: it must be at least 32 bytes",
		},
		"an unknown key": {
			`secrets: { key: "${KEY}", rotate: true }`,
			"rotate",
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := config.Parse(secretsDoc(tc.block), secretsEnv)
			require.ErrorContains(t, err, tc.want)
			for _, v := range []string{secretsKey, previousKey, shortSecrets} {
				assert.NotContains(t, err.Error(), v, "a key is never in an error")
			}
		})
	}
}

func TestRedactedMasksTheSecretsKey(t *testing.T) {
	b := &config.Boot{Secrets: config.Secrets{Key: secretsKey, PreviousKeys: []string{previousKey}}}
	red := b.Redacted()
	assert.Equal(t, config.Secrets{Key: "***", PreviousKeys: []string{"***"}}, red.Secrets)
	raw, err := json.Marshal(red)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), secretsKey)
	assert.NotContains(t, string(raw), previousKey)

	assert.Equal(t, config.Secrets{Key: secretsKey, PreviousKeys: []string{previousKey}}, b.Secrets, "the original is untouched")
	assert.Equal(t, config.Secrets{}, (&config.Boot{}).Redacted().Secrets, "no key stays no key")
}

// A deployment that leaves KOJO_SECRETS_KEY unset runs without the key:
// everything but OAuth sign-in to MCP servers works.
func TestAnUnsetSecretsKeyVariableMeansNoKey(t *testing.T) {
	doc := secretsDoc(`secrets: {key: "${KOJO_SECRETS_KEY:-}"}`)
	boot, err := config.Parse(doc, func(string) (string, bool) { return "", false })
	require.NoError(t, err)
	assert.Empty(t, boot.Secrets.Key)

	boot, err = config.Parse(doc, func(name string) (string, bool) { return secretsKey, name == "KOJO_SECRETS_KEY" })
	require.NoError(t, err)
	assert.Equal(t, secretsKey, boot.Secrets.Key)
}
