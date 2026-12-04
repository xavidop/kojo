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

// ddSecret is a webhook secret of 64 bytes.
const ddSecret = "6b2f0c1e9d8a7b6c5d4e3f2a1b0c9d8e7f6a5b4c3d2e1f0a9b8c7d6e5f4a3b2c"

func TestDatadogConfig(t *testing.T) {
	env := func(name string) (string, bool) {
		v, ok := map[string]string{"DD_API_KEY": "dd-api-key-value", "DD_APP_KEY": "dd-app-key-value", "KOJO_DATADOG_SECRET": ddSecret}[name]
		return v, ok
	}
	boot, err := config.Parse(alertsDoc("https://k.example", "", `
  datadog:
    api_key: ${DD_API_KEY}
    app_key: ${DD_APP_KEY}
    webhook_secret: ${KOJO_DATADOG_SECRET}
`), env)
	require.NoError(t, err)
	assert.Equal(t, []string{"datadog"}, boot.AlertSourceNames())
	dd := *boot.Alerts.Datadog
	assert.Equal(t, config.Datadog{Site: "datadoghq.com", APIKey: "dd-api-key-value", AppKey: "dd-app-key-value", WebhookSecret: ddSecret},
		dd, "site defaults to datadoghq.com")
	assert.Equal(t, "https://api.datadoghq.com", dd.APIURL())
	assert.Equal(t, "https://app.datadoghq.com", dd.AppURL())

	t.Run("the secrets are masked", func(t *testing.T) {
		b, err := json.Marshal(boot.Redacted())
		require.NoError(t, err)
		for _, s := range []string{"dd-api-key-value", "dd-app-key-value", ddSecret} {
			assert.NotContains(t, string(b), s)
		}
		assert.Contains(t, string(b), `"site":"datadoghq.com"`)
		assert.Equal(t, ddSecret, boot.Alerts.Datadog.WebhookSecret, "the original is unchanged")
	})

	t.Run("every site", func(t *testing.T) {
		want := map[string][2]string{
			"datadoghq.com":     {"https://api.datadoghq.com", "https://app.datadoghq.com"},
			"us3.datadoghq.com": {"https://api.us3.datadoghq.com", "https://us3.datadoghq.com"},
			"us5.datadoghq.com": {"https://api.us5.datadoghq.com", "https://us5.datadoghq.com"},
			"datadoghq.eu":      {"https://api.datadoghq.eu", "https://app.datadoghq.eu"},
			"ap1.datadoghq.com": {"https://api.ap1.datadoghq.com", "https://ap1.datadoghq.com"},
			"ap2.datadoghq.com": {"https://api.ap2.datadoghq.com", "https://ap2.datadoghq.com"},
			"uk1.datadoghq.com": {"https://api.uk1.datadoghq.com", "https://uk1.datadoghq.com"},
			"ddog-gov.com":      {"https://api.ddog-gov.com", "https://app.ddog-gov.com"},
			"us2.ddog-gov.com":  {"https://api.us2.ddog-gov.com", "https://us2.ddog-gov.com"},
		}
		assert.Len(t, config.DatadogSites(), len(want))
		for site, urls := range want {
			b, err := config.Parse(alertsDoc("https://k.example", "", `
  datadog: { site: `+site+`, api_key: a, app_key: b, webhook_secret: `+ddSecret+` }
`), env)
			require.NoError(t, err, site)
			assert.Equal(t, urls[0], b.Alerts.Datadog.APIURL(), site)
			assert.Equal(t, urls[1], b.Alerts.Datadog.AppURL(), site)
		}
	})

	t.Run("base_url replaces the API's address", func(t *testing.T) {
		b, err := config.Parse(alertsDoc("https://k.example", "", `
  datadog: { base_url: "https://dd-proxy.acme.example/", api_key: a, app_key: b, webhook_secret: `+ddSecret+` }
`), env)
		require.NoError(t, err)
		assert.Equal(t, "https://dd-proxy.acme.example", b.Alerts.Datadog.APIURL(), "the trailing slash is dropped")
		assert.Equal(t, "https://app.datadoghq.com", b.Alerts.Datadog.AppURL(), "the web app stays the site's")
	})

	t.Run("http in dev", func(t *testing.T) {
		_, err := config.Parse(alertsDoc("http://localhost:8080", "dev: true", `
  datadog: { base_url: "http://localhost:9000", api_key: a, app_key: b, webhook_secret: `+ddSecret+` }
`), env)
		require.NoError(t, err)
	})

	// An error names the base_url without its user information, which may
	// be a credential, for both sources, whether or not the URL parses.
	t.Run("a base_url's user information is not shown", func(t *testing.T) {
		for _, block := range []string{
			`
  datadog: { base_url: "http://ops:hunter2pass@dd.acme.example", api_key: a, app_key: b, webhook_secret: ` + ddSecret + ` }`,
			`
  datadog: { base_url: "https://ops:hunter2pass@dd.acme.example/?x=1", api_key: a, app_key: b, webhook_secret: ` + ddSecret + ` }`,
			`
  datadog: { base_url: "ht tp://ops:hunter2pass@dd.acme.example", api_key: a, app_key: b, webhook_secret: ` + ddSecret + ` }`,
			`
  datadog: { base_url: "ops:hunter2pass@dd.acme.example", api_key: a, app_key: b, webhook_secret: ` + ddSecret + ` }`,
			`
  datadog: { base_url: "https://ops:hunter2pass/x@y@dd.acme.example/?x=1", api_key: a, app_key: b, webhook_secret: ` + ddSecret + ` }`,
			`
  sentry: { org: acme, client_secret: s, token: t, base_url: "http://ops:hunter2pass@sentry.acme.example" }`,
		} {
			_, err := config.Parse(alertsDoc("https://k.example", "", block), env)
			require.Error(t, err, block)
			assert.NotContains(t, err.Error(), "hunter2pass", block)
			assert.NotContains(t, err.Error(), "ops:", block)
			assert.Contains(t, err.Error(), "acme.example", "the host is still named")
		}
	})

	t.Run("with Sentry", func(t *testing.T) {
		b, err := config.Parse(alertsDoc("https://k.example", "", `
  sentry: { org: acme, client_secret: s, token: t }
  datadog: { api_key: a, app_key: b, webhook_secret: `+ddSecret+` }
`), env)
		require.NoError(t, err)
		assert.Equal(t, []string{"sentry", "datadog"}, b.AlertSourceNames())
	})

	for name, tc := range map[string]struct{ publicURL, block, want string }{
		"no api key": {"https://k.example", `
  datadog: { app_key: b, webhook_secret: ` + ddSecret + ` }`, "alerts.datadog needs api_key, app_key and webhook_secret"},
		"no app key": {"https://k.example", `
  datadog: { api_key: a, webhook_secret: ` + ddSecret + ` }`, "alerts.datadog needs api_key, app_key and webhook_secret"},
		"no webhook secret": {"https://k.example", `
  datadog: { api_key: a, app_key: b }`, "alerts.datadog needs api_key, app_key and webhook_secret"},
		"a short webhook secret": {"https://k.example", `
  datadog: { api_key: a, app_key: b, webhook_secret: "` + ddSecret[:31] + `" }`, "webhook_secret is 31 bytes; it needs at least 32"},
		"an unknown site": {"https://k.example", `
  datadog: { site: datadoghq.org, api_key: a, app_key: b, webhook_secret: ` + ddSecret + ` }`, `alerts.datadog.site "datadoghq.org" is not a Datadog site`},
		"a site with its API host": {"https://k.example", `
  datadog: { site: api.datadoghq.com, api_key: a, app_key: b, webhook_secret: ` + ddSecret + ` }`, `alerts.datadog.site "api.datadoghq.com" is not a Datadog site`},
		"http base_url": {"https://k.example", `
  datadog: { base_url: "http://dd.acme.example", api_key: a, app_key: b, webhook_secret: ` + ddSecret + ` }`, "must be https"},
		"a base_url that is not a URL": {"https://k.example", `
  datadog: { base_url: "dd.acme.example", api_key: a, app_key: b, webhook_secret: ` + ddSecret + ` }`, "is not an http(s) URL"},
		"a base_url with a query": {"https://k.example", `
  datadog: { base_url: "https://dd.acme.example/?x=1", api_key: a, app_key: b, webhook_secret: ` + ddSecret + ` }`, "has a query or a fragment"},
		"an http public URL": {"http://k.example", `
  datadog: { api_key: a, app_key: b, webhook_secret: ` + ddSecret + ` }`, "alerts need an https server.public_url"},
		"an unknown key": {"https://k.example", `
  datadog: { api_key: a, app_key: b, webhook_secret: ` + ddSecret + `, org_id: 7 }`, "org_id"},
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
		// A Datadog entry's project is a service name, a tag value.
		`{"source":"datadog","project":"checkout-api","environment":"prod"}`,
		`{"source":"datadog","project":"team/checkout.api:v2"}`,
		// The same name on two sources is two entries.
		`{"source":"sentry","project":"api"},{"source":"datadog","project":"api"}`,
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
		`{"source":"pagerduty","project":"api"}`:                                                                            `source "pagerduty" is not sentry or datadog`,
		`{"source":"datadog","project":"9api"}`:                                                                             `project "9api" is not a Datadog service name`,
		`{"source":"datadog","project":"check out"}`:                                                                        `project "check out" is not a Datadog service name`,
		`{"source":"datadog","project":"api"},{"source":"datadog","project":"API"}`:                                         "alerts[1] repeats alerts[0]",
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
