package config_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
)

// mattermostDoc is a valid kojo.yaml around a chat.mattermost block.
func mattermostDoc(block string) []byte {
	return []byte(`
server: { public_url: https://k.example, auth: { tokens: [{ name: ci, token: 0123456789abcdef0123 }] } }
database: { url: postgres://db/kojo }
models: { tiers: { fast: { provider: anthropic, model: a }, strong: { provider: anthropic, model: b } } }
sandbox: { driver: sbx }
chat: { mattermost: ` + block + ` }
`)
}

func TestMattermostConfig(t *testing.T) {
	env := func(name string) (string, bool) {
		v, ok := map[string]string{"MM_TOKEN": "bot-token-value", "MM_SECRET": "0123456789abcdef0123456789abcdef"}[name]
		return v, ok
	}

	boot, err := config.Parse(mattermostDoc(`{ url: "https://chat.example.com", token: "${MM_TOKEN}", action_secret: "${MM_SECRET}" }`), env)
	require.NoError(t, err)
	require.NotNil(t, boot.Chat.Mattermost)
	assert.Equal(t, config.Mattermost{
		URL: "https://chat.example.com", Token: "bot-token-value", ActionSecret: "0123456789abcdef0123456789abcdef",
	}, *boot.Chat.Mattermost)

	t.Run("the secrets are masked", func(t *testing.T) {
		red := boot.Redacted()
		raw, err := json.Marshal(red)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), "bot-token-value")
		assert.NotContains(t, string(raw), "0123456789abcdef0123456789abcdef")
		assert.Equal(t, "https://chat.example.com", red.Chat.Mattermost.URL, "the URL is not a secret")
		assert.Equal(t, "bot-token-value", boot.Chat.Mattermost.Token, "the original is untouched")
	})

	t.Run("the action secret is optional", func(t *testing.T) {
		_, err := config.Parse(mattermostDoc(`{ url: "http://mattermost:8065/chat", token: tok }`), env)
		assert.NoError(t, err)
	})

	for name, tc := range map[string]struct{ block, want string }{
		"no token":         {`{ url: "https://chat.example.com" }`, "chat.mattermost needs url and token"},
		"no url":           {`{ token: tok }`, "chat.mattermost needs url and token"},
		"url without host": {`{ url: chat.example.com, token: tok }`, "is not an http(s) URL"},
		"websocket url":    {`{ url: "wss://chat.example.com", token: tok }`, "is not an http(s) URL"},
		"short secret":     {`{ url: "https://chat.example.com", token: tok, action_secret: short }`, "shorter than 16 characters"},
		"unknown key":      {`{ url: "https://chat.example.com", token: tok, team: eng }`, "team"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := config.Parse(mattermostDoc(tc.block), env)
			require.Error(t, err)
			assert.ErrorContains(t, err, tc.want)
		})
	}
}
