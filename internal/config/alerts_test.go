package config_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
)

// alertsDoc is a valid kojo.yaml around an alerts block.
func alertsDoc(publicURL, extra, block string) []byte {
	return []byte(`
server: { public_url: ` + publicURL + `, auth: { tokens: [{ name: ci, token: 0123456789abcdef0123 }] } }
database: { url: postgres://db/kojo }
models: { tiers: { fast: { provider: anthropic, model: a }, strong: { provider: anthropic, model: b } } }
sandbox: { driver: sbx }
` + extra + `
alerts:
` + block)
}

func TestAlertsConfig(t *testing.T) {
	env := func(name string) (string, bool) {
		v, ok := map[string]string{"SENTRY_CLIENT_SECRET": "sentry-client-secret", "SENTRY_TOKEN": "sntrys_token"}[name]
		return v, ok
	}
	boot, err := config.Parse(alertsDoc("https://k.example", "", `
  sentry:
    org: acme
    client_secret: ${SENTRY_CLIENT_SECRET}
    token: ${SENTRY_TOKEN}
`), env)
	require.NoError(t, err)
	assert.Equal(t, []string{"sentry"}, boot.AlertSourceNames())
	assert.Equal(t, config.Sentry{BaseURL: "https://sentry.io", Org: "acme", ClientSecret: "sentry-client-secret", Token: "sntrys_token"},
		*boot.Alerts.Sentry, "base_url defaults to sentry.io")

	t.Run("the secrets are masked", func(t *testing.T) {
		b, err := json.Marshal(boot.Redacted())
		require.NoError(t, err)
		assert.NotContains(t, string(b), "sentry-client-secret")
		assert.NotContains(t, string(b), "sntrys_token")
		assert.Contains(t, string(b), `"org":"acme"`)
		assert.Equal(t, "sntrys_token", boot.Alerts.Sentry.Token, "the original is unchanged")
	})

	t.Run("no source", func(t *testing.T) {
		b, err := config.Parse(alertsDoc("https://k.example", "", "  {}\n"), env)
		require.NoError(t, err)
		assert.Empty(t, b.AlertSourceNames())
	})

	t.Run("self-hosted", func(t *testing.T) {
		b, err := config.Parse(alertsDoc("https://k.example", "", `
  sentry: { base_url: "https://sentry.acme.example/", org: acme, client_secret: s, token: t }
`), env)
		require.NoError(t, err)
		assert.Equal(t, "https://sentry.acme.example", b.Alerts.Sentry.BaseURL, "the trailing slash is dropped")
	})

	t.Run("http in dev", func(t *testing.T) {
		_, err := config.Parse(alertsDoc("http://localhost:8080", "dev: true", `
  sentry: { base_url: "http://localhost:9000", org: acme, client_secret: s, token: t }
`), env)
		require.NoError(t, err)
	})

	for name, tc := range map[string]struct{ publicURL, block, want string }{
		"no org": {"https://k.example", `
  sentry: { client_secret: s, token: t }`, "alerts.sentry needs org, client_secret and token"},
		"no client secret": {"https://k.example", `
  sentry: { org: acme, token: t }`, "alerts.sentry needs org, client_secret and token"},
		"no token": {"https://k.example", `
  sentry: { org: acme, client_secret: s }`, "alerts.sentry needs org, client_secret and token"},
		"http base_url": {"https://k.example", `
  sentry: { base_url: "http://sentry.acme.example", org: acme, client_secret: s, token: t }`, "must be https"},
		"a base_url that is not a URL": {"https://k.example", `
  sentry: { base_url: "sentry.acme.example", org: acme, client_secret: s, token: t }`, "is not an http(s) URL"},
		"a base_url with a query": {"https://k.example", `
  sentry: { base_url: "https://sentry.acme.example/?x=1", org: acme, client_secret: s, token: t }`, "has a query or a fragment"},
		"an org that is not a slug": {"https://k.example", `
  sentry: { org: "acme/../x", client_secret: s, token: t }`, "is not an organization slug"},
		"an http public URL": {"http://k.example", `
  sentry: { org: acme, client_secret: s, token: t }`, "alerts need an https server.public_url"},
		"an unknown key": {"https://k.example", `
  sentry: { org: acme, client_secret: s, token: t, secret: x }`, "secret"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := config.Parse(alertsDoc(tc.publicURL, "", tc.block), env)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestAlertSources(t *testing.T) {
	decode := func(entry string) (config.Repos, error) {
		v, err := config.DecodeObject(config.ObjRepos, []byte(`{"repos":{"github/acme/api":{"enabled":true,"alerts":[`+entry+`]}}}`))
		if err != nil {
			return config.Repos{}, err
		}
		return v.(config.Repos), nil
	}
	for _, ok := range []string{
		`{"source":"sentry","project":"api"}`,
		`{"source":"sentry","project":"api","environment":"production","skill":"fix-bug","mode":"fix","notify":"slack:C042","max_per_day":0}`,
		`{"source":"sentry","project":"api","mode":"report","notify":"C042","max_per_day":100}`,
	} {
		_, err := decode(ok)
		assert.NoError(t, err, ok)
	}
	v, err := decode(`{"source":"sentry","project":"api"}`)
	require.NoError(t, err)
	src := v.Repos["github/acme/api"].Alerts[0]
	assert.Equal(t, config.AlertModeFix, src.ModeOrDefault(), "fix is the default")
	assert.Equal(t, 10, src.MaxPerDayOrDefault(), "10 a day is the default")
	src.MaxPerDay = 3
	assert.Equal(t, 3, src.MaxPerDayOrDefault())

	for entry, want := range map[string]string{
		`{"source":"datadog","project":"api"}`:                                                                              `source "datadog" is not sentry`,
		`{"source":"sentry"}`:                                                                                               "needs a project",
		`{"source":"sentry","project":"acme/api"}`:                                                                          `project "acme/api" is not a project slug`,
		`{"source":"sentry","project":"api","mode":"merge"}`:                                                                `mode "merge" is not fix or report`,
		`{"source":"sentry","project":"api","max_per_day":101}`:                                                             "max_per_day is 101; it is 1 to 100, or 0 for the default of 10",
		`{"source":"sentry","project":"api","max_per_day":-1}`:                                                              "max_per_day is -1",
		`{"source":"sentry","project":"api","notify":"slack:"}`:                                                             `notify "slack:" is not a channel`,
		`{"source":"sentry","project":"api","notify":"a b"}`:                                                                `notify "a b" is not a channel`,
		`{"source":"sentry","project":"api","skill":"Fix Bug"}`:                                                             `skill "Fix Bug" is not a skill name`,
		`{"source":"sentry","project":"api","x":1}`:                                                                         "unknown field",
		`{"source":"sentry","project":"api","environment":" "}`:                                                             "environment is blank",
		`{"source":"sentry","project":"api"},{"source":"sentry","project":"api"}`:                                           "alerts[1] repeats alerts[0]",
		`{"source":"sentry","project":"api","environment":"prod"},{"source":"sentry","project":"API","environment":"Prod"}`: "alerts[1] repeats alerts[0]",
	} {
		_, err := decode(entry)
		require.Error(t, err, entry)
		assert.Contains(t, err.Error(), want, entry)
	}
}
