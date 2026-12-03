package cli_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/xavidop/kojo/internal/cli"
)

func TestSetupDiscordPrintsTheInviteURL(t *testing.T) {
	code, out, errOut := run(t, "setup", "discord", "--application-id", "1200000000000000001")
	assert.Equal(t, cli.ExitOK, code, errOut)
	// Only the URL goes to standard output, so it can be piped.
	assert.Equal(t, "https://discord.com/oauth2/authorize?client_id=1200000000000000001&permissions=274877975552&scope=bot\n", out)
	assert.Contains(t, errOut, `application_id: "1200000000000000001"`)
	assert.Contains(t, errOut, `guild_id: "<server ID>"`)
	assert.Contains(t, errOut, "bot_token: ${DISCORD_BOT_TOKEN}")

	code, out, errOut = run(t, "setup", "discord", "--application-id", "1200000000000000001", "--guild-id", "1100000000000000001")
	assert.Equal(t, cli.ExitOK, code, errOut)
	assert.Contains(t, out, "guild_id=1100000000000000001&")
	assert.Contains(t, out, "disable_guild_select=true")
	assert.Contains(t, errOut, `guild_id: "1100000000000000001"`)

	code, out, errOut = run(t, "setup", "discord")
	assert.Equal(t, cli.ExitUsage, code)
	assert.Empty(t, out)
	assert.Contains(t, errOut, "--application-id is required")

	code, _, errOut = run(t, "setup", "discord", "--application-id", "my-app")
	assert.Equal(t, cli.ExitUsage, code)
	assert.Contains(t, errOut, "not an application ID")
}
