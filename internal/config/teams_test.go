package config_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
)

// teamsDoc is a valid kojo.yaml around a chat.teams block. head goes before
// the rest of the file, for dev: true.
func teamsDoc(head, publicURL, block string) []byte {
	return []byte(head + `
server: { public_url: "` + publicURL + `", auth: { tokens: [{ name: ci, token: 0123456789abcdef0123 }] } }
database: { url: postgres://db/kojo }
models: { tiers: { fast: { provider: anthropic, model: a }, strong: { provider: anthropic, model: b } } }
sandbox: { driver: sbx }
chat: { teams: ` + block + ` }
`)
}

func TestTeamsConfig(t *testing.T) {
	env := func(name string) (string, bool) {
		v, ok := map[string]string{"TEAMS_APP_PASSWORD": "client-secret-value"}[name]
		return v, ok
	}
	const (
		app    = "6f9619ff-8b86-4d11-b42d-00c04fc964ff"
		tenant = "72f988bf-86f1-41af-91ab-2d7cd011db47"
		single = `{ app_id: ` + app + `, app_password: "${TEAMS_APP_PASSWORD}", tenant_id: ` + tenant + ` }`
	)

	boot, err := config.Parse(teamsDoc("", "https://k.example", single), env)
	require.NoError(t, err)
	require.NotNil(t, boot.Chat.Teams)
	assert.Equal(t, config.Teams{AppID: app, AppPassword: "client-secret-value", TenantID: tenant}, *boot.Chat.Teams)

	t.Run("the password is masked", func(t *testing.T) {
		red := boot.Redacted()
		raw, err := json.Marshal(red)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), "client-secret-value")
		assert.Equal(t, app, red.Chat.Teams.AppID, "the app ID is not a secret")
		assert.Equal(t, tenant, red.Chat.Teams.TenantID)
		assert.Equal(t, "client-secret-value", boot.Chat.Teams.AppPassword, "the original is untouched")
	})

	t.Run("every setting", func(t *testing.T) {
		boot, err := config.Parse(teamsDoc("", "https://k.example", `{
  app_id: `+app+`, app_password: pw, allowed_tenants: [`+tenant+`], text_format: markdown,
  service_url: "https://smba.infra.gov.teams.microsoft.us/teams", login_url: "https://login.microsoftonline.us",
  token_scope: "https://api.botframework.us/.default",
  openid_metadata_url: "https://login.botframework.azure.us/v1/.well-known/openidconfiguration" }`), env)
		require.NoError(t, err)
		assert.Equal(t, []string{tenant}, boot.Chat.Teams.AllowedTenants)
		assert.Equal(t, "markdown", boot.Chat.Teams.TextFormat)
		assert.Equal(t, "https://api.botframework.us/.default", boot.Chat.Teams.TokenScope)
	})

	t.Run("a mock over plain HTTP needs dev mode", func(t *testing.T) {
		mock := `{ app_id: ` + app + `, app_password: pw, tenant_id: ` + tenant + `,
  service_url: "http://teamsmock:8091", login_url: "http://teamsmock:8091", openid_metadata_url: "http://teamsmock:8091/keys" }`
		_, err := config.Parse(teamsDoc("dev: true", "http://localhost:8080", mock), env)
		require.NoError(t, err)

		_, err = config.Parse(teamsDoc("", "https://k.example", mock), env)
		require.Error(t, err)
		for _, field := range []string{"service_url", "login_url", "openid_metadata_url"} {
			assert.ErrorContains(t, err, "chat.teams."+field)
		}
		assert.ErrorContains(t, err, "must be https")
	})

	for name, tc := range map[string]struct{ publicURL, block, want string }{
		"no password":             {"https://k.example", `{ app_id: ` + app + `, tenant_id: ` + tenant + ` }`, "chat.teams needs app_id and app_password"},
		"no app ID":               {"https://k.example", `{ app_password: pw, tenant_id: ` + tenant + ` }`, "chat.teams needs app_id and app_password"},
		"no tenant":               {"https://k.example", `{ app_id: ` + app + `, app_password: pw }`, "chat.teams needs tenant_id"},
		"a plain HTTP public URL": {"http://k.example", single, "chat.teams needs an https server.public_url: Teams calls http://k.example/teams/messages"},
		"an unknown format":       {"https://k.example", `{ app_id: ` + app + `, app_password: pw, tenant_id: ` + tenant + `, text_format: html }`, "text_format"},
		"a URL without host":      {"https://k.example", `{ app_id: ` + app + `, app_password: pw, tenant_id: ` + tenant + `, service_url: smba.example }`, "chat.teams.service_url"},
		"an unknown key":          {"https://k.example", `{ app_id: ` + app + `, app_password: pw, tenant_id: ` + tenant + `, bot_token: x }`, "bot_token"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := config.Parse(teamsDoc("", tc.publicURL, tc.block), env)
			require.Error(t, err)
			assert.ErrorContains(t, err, tc.want)
			assert.NotContains(t, err.Error(), "client-secret-value")
		})
	}
}
