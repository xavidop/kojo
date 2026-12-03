package config_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
)

// discordDoc is a valid kojo.yaml around a chat.discord block.
func discordDoc(block string) []byte {
	return []byte(`
server: { public_url: https://k.example, auth: { tokens: [{ name: ci, token: 0123456789abcdef0123 }] } }
database: { url: postgres://db/kojo }
models: { tiers: { fast: { provider: anthropic, model: a }, strong: { provider: anthropic, model: b } } }
sandbox: { driver: sbx }
chat:
  discord:
` + block)
}

func TestDiscordConfig(t *testing.T) {
	env := func(name string) (string, bool) {
		v, ok := map[string]string{"DISCORD_BOT_TOKEN": "bot-token-value", "DISCORD_GUILD_ID": "100000000000000001"}[name]
		return v, ok
	}

	// IDs are numbers of 17 to 20 digits. They load the same quoted and
	// bare, as a value and as a key.
	boot, err := config.Parse(discordDoc(`
    bot_token: "${DISCORD_BOT_TOKEN}"
    application_id: 900000000000000002
    guild_id: "${DISCORD_GUILD_ID}"
    roles:
      "300000000000000001": operator
      300000000000000002: skill:edit
      18446744073709551615: admin
      "100000000000000001": viewer
    users:
      "400000000000000001": ana@example.com
`), env)
	require.NoError(t, err)
	require.NotNil(t, boot.Chat.Discord)
	assert.Equal(t, config.Discord{
		BotToken:      "bot-token-value",
		ApplicationID: "900000000000000002",
		GuildID:       "100000000000000001",
		Roles: map[string]string{
			"300000000000000001":   config.RoleOperator,
			"300000000000000002":   config.RoleSkillEdit,
			"18446744073709551615": config.RoleAdmin,
			"100000000000000001":   config.RoleViewer,
		},
		Users: map[string]string{"400000000000000001": "ana@example.com"},
	}, *boot.Chat.Discord)

	t.Run("the token is masked", func(t *testing.T) {
		red := boot.Redacted()
		raw, err := json.Marshal(red)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), "bot-token-value")
		assert.Equal(t, "100000000000000001", red.Chat.Discord.GuildID, "IDs are not secrets")
		assert.Equal(t, boot.Chat.Discord.Roles, red.Chat.Discord.Roles)
		assert.Equal(t, "bot-token-value", boot.Chat.Discord.BotToken, "the original is untouched")
	})

	t.Run("the token and the server are enough", func(t *testing.T) {
		_, err := config.Parse(discordDoc(`    { bot_token: tok, guild_id: "1" }`), env)
		assert.NoError(t, err)
	})

	for name, tc := range map[string]struct{ block, want string }{
		"no token":            {`    { guild_id: "1" }`, "chat.discord needs bot_token and guild_id"},
		"no server":           {`    { bot_token: tok }`, "chat.discord needs bot_token and guild_id"},
		"unset variable":      {`    { bot_token: tok, guild_id: "${DISCORD_SERVER}" }`, "DISCORD_SERVER"},
		"server by name":      {`    { bot_token: tok, guild_id: acme }`, `chat.discord.guild_id "acme" is not a Discord ID`},
		"application by name": {`    { bot_token: tok, guild_id: "1", application_id: kojo }`, `chat.discord.application_id "kojo" is not a Discord ID`},
		"role by name":        {`    { bot_token: tok, guild_id: "1", roles: { maintainers: operator } }`, `"maintainers" is not a Discord role ID`},
		"not a kōjō role":     {`    { bot_token: tok, guild_id: "1", roles: { "5": owner } }`, `role 5 is mapped to "owner", which is not a kōjō role (want one of viewer, skill:edit, operator, admin)`},
		"role in capitals":    {`    { bot_token: tok, guild_id: "1", roles: { "5": Admin } }`, `"Admin", which is not a kōjō role`},
		"empty role":          {`    { bot_token: tok, guild_id: "1", roles: { "5": "" } }`, "which is not a kōjō role"},
		"user by name":        {`    { bot_token: tok, guild_id: "1", users: { ana: ana@example.com } }`, `"ana" is not a Discord user ID`},
		"user without email":  {`    { bot_token: tok, guild_id: "1", users: { "7": ana } }`, `user 7 is mapped to "ana", which is not an email address`},
		"api url":             {`    { bot_token: tok, guild_id: "1", api_url: discord.test }`, `chat.discord.api_url "discord.test" is not an http(s) URL`},
		"unknown key":         {`    { bot_token: tok, guild_id: "1", public_key: abc }`, "public_key"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := config.Parse(discordDoc(tc.block), env)
			require.Error(t, err)
			assert.ErrorContains(t, err, tc.want)
		})
	}
}
