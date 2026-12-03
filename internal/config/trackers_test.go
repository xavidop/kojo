package config_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
)

// trackersDoc is a valid kojo.yaml around a trackers block.
func trackersDoc(block string) []byte {
	return []byte(`
server: { public_url: https://k.example, auth: { tokens: [{ name: ci, token: 0123456789abcdef0123 }] } }
database: { url: postgres://db/kojo }
models: { tiers: { fast: { provider: anthropic, model: a }, strong: { provider: anthropic, model: b } } }
sandbox: { driver: sbx }
trackers:
` + block)
}

func TestTrackersConfig(t *testing.T) {
	env := func(name string) (string, bool) {
		v, ok := map[string]string{"LINEAR_API_KEY": "lin_api_x", "LINEAR_WEBHOOK_SECRET": "lin_wh_x", "JIRA_API_TOKEN": "jira-token",
			"JIRA_WEBHOOK_SECRET": "jira-secret", "ASANA_TOKEN": "asana-token", "ASANA_WEBHOOK_SECRET_1": "asana-secret"}[name]
		return v, ok
	}
	boot, err := config.Parse(trackersDoc(`
  linear:
    api_key: ${LINEAR_API_KEY}
    webhook_secret: ${LINEAR_WEBHOOK_SECRET}
    labels: [kojo]
    status: { started: In Progress, review: In Review }
  jira:
    base_url: https://acme.atlassian.net
    email: kojo@acme.example
    api_token: ${JIRA_API_TOKEN}
    webhook_secret: ${JIRA_WEBHOOK_SECRET}
    users:
      "557058:f58131cb-b67d-43c7-b30d-6b58d40bd077": ana@acme.example
  asana:
    token: ${ASANA_TOKEN}
    webhook_secrets: ["${ASANA_WEBHOOK_SECRET_1}"]
    users:
      1100000000000001: ana@acme.example
`), env)
	require.NoError(t, err)
	assert.Equal(t, []string{"linear", "jira", "asana"}, boot.TrackerNames())
	assert.Equal(t, config.Linear{APIKey: "lin_api_x", WebhookSecret: "lin_wh_x", Labels: []string{"kojo"},
		Status: config.TrackerStatus{Started: "In Progress", Review: "In Review"}}, *boot.Trackers.Linear)
	assert.Equal(t, "ana@acme.example", boot.Trackers.Jira.Users["557058:f58131cb-b67d-43c7-b30d-6b58d40bd077"])
	assert.Equal(t, "ana@acme.example", boot.Trackers.Asana.Users["1100000000000001"], "an ID loads the same bare")
	assert.Equal(t, []string{"asana-secret"}, boot.Trackers.Asana.WebhookSecrets)

	t.Run("the secrets are masked", func(t *testing.T) {
		b, err := json.Marshal(boot.Redacted())
		require.NoError(t, err)
		for _, s := range []string{"lin_api_x", "lin_wh_x", "jira-token", "jira-secret", "asana-token", "asana-secret"} {
			assert.NotContains(t, string(b), s)
		}
		assert.Equal(t, "lin_api_x", boot.Trackers.Linear.APIKey, "the original is unchanged")
		assert.Equal(t, "asana-secret", boot.Trackers.Asana.WebhookSecrets[0], "the original is unchanged")
	})

	for name, tc := range map[string]struct{ block, want string }{
		"linear without a secret": {`
  linear: { api_key: k }`, "trackers.linear needs api_key and webhook_secret"},
		"jira without a secret": {`
  jira: { base_url: https://acme.atlassian.net, email: k@acme.example, api_token: t }`, "trackers.jira needs base_url, email, api_token and webhook_secret"},
		"jira over http": {`
  jira: { base_url: http://acme.atlassian.net, email: k@acme.example, api_token: t, webhook_secret: s }`, "must be https"},
		"a user mapped to no email": {`
  jira: { base_url: https://acme.atlassian.net, email: k@acme.example, api_token: t, webhook_secret: s, users: { "557058:abc": ana } }`, "not an email address"},
		"an Asana user that is not an ID": {`
  asana: { token: t, users: { greg: greg@acme.example } }`, "not an Asana user ID"},
		"asana without a token": {`
  asana: { webhook_secrets: [s] }`, "trackers.asana needs token"},
		"an empty label": {`
  linear: { api_key: k, webhook_secret: s, labels: [""] }`, "a label is empty"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := config.Parse(trackersDoc(tc.block), env)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}

	t.Run("an http public URL", func(t *testing.T) {
		doc := []byte(`
server: { public_url: http://k.example, auth: { tokens: [{ name: ci, token: 0123456789abcdef0123 }] } }
database: { url: postgres://db/kojo }
models: { tiers: { fast: { provider: anthropic, model: a }, strong: { provider: anthropic, model: b } } }
sandbox: { driver: sbx }
trackers: { asana: { token: t } }
`)
		_, err := config.Parse(doc, env)
		require.ErrorContains(t, err, "trackers need an https server.public_url")
	})
}

func TestTicketSources(t *testing.T) {
	decode := func(entry string) error {
		_, err := config.DecodeObject(config.ObjRepos, []byte(`{"repos":{"github/acme/api":{"enabled":true,"tickets":[`+entry+`]}}}`))
		return err
	}
	for _, ok := range []string{
		`{"tracker":"linear","team":"ENG"}`,
		`{"tracker":"linear","project":"Payments API","label":"api"}`,
		`{"tracker":"jira","project":"PAY"}`,
		`{"tracker":"asana","project":"1209876543210","label":"backend"}`,
	} {
		assert.NoError(t, decode(ok), ok)
	}
	for entry, want := range map[string]string{
		`{"tracker":"linear"}`:                     "a Linear source needs a team (its key) or a project",
		`{"tracker":"jira","team":"ENG"}`:          "a Jira source needs a project (its key) and no team",
		`{"tracker":"asana","project":"Payments"}`: "an Asana source needs a project ID (digits)",
		`{"tracker":"trello","project":"x"}`:       `tracker "trello" is not linear, jira or asana`,
		`{"tracker":"jira","project":"PAY","x":1}`: "unknown field",
	} {
		err := decode(entry)
		require.Error(t, err, entry)
		assert.Contains(t, err.Error(), want, entry)
	}
}
