package cli_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/xavidop/kojo/internal/cli"
	"github.com/xavidop/kojo/internal/surfaces/datadog"
)

func TestSetupSentryPrintsWhatToConfigure(t *testing.T) {
	code, out, errOut := run(t, "setup", "sentry", "--public-url", "https://kojo.example.com/")
	assert.Equal(t, cli.ExitOK, code, errOut)
	assert.Contains(t, out, "Webhook URL:          https://kojo.example.com/webhooks/sentry")
	assert.Contains(t, out, "Alert Rule Action:    on")
	assert.Contains(t, out, "Issue & Event: Read, Project: Read")
	assert.Contains(t, out, "client_secret: ${SENTRY_CLIENT_SECRET}")
	assert.Contains(t, out, "{ source: sentry, project: api, environment: production }")

	for _, args := range [][]string{
		{"setup", "sentry"},
		{"setup", "sentry", "--public-url", "http://kojo.example.com"},
	} {
		code, _, _ := run(t, args...)
		assert.Equal(t, cli.ExitUsage, code, args)
	}
}

// The command prints the webhook as the adapter reads it (its payload and
// header come from the adapter's constants) and calls no API: it has no
// keys to call one with.
func TestSetupDatadogPrintsWhatToConfigure(t *testing.T) {
	code, out, errOut := run(t, "setup", "datadog", "--public-url", "https://kojo.example.com/")
	assert.Equal(t, cli.ExitOK, code, errOut)
	assert.Contains(t, out, "URL:                  https://kojo.example.com/webhooks/datadog")
	assert.Contains(t, out, "KOJO_WEBHOOK_SECRET, the secret as its value")
	assert.Contains(t, out, `"hide from view" ticked`)
	assert.Contains(t, out, `Custom headers:       {"`+datadog.HeaderSecret+`": "$KOJO_WEBHOOK_SECRET"}`)
	assert.Contains(t, out, "Payload:              "+datadog.Payload)
	assert.Contains(t, out, "error_tracking_read")
	assert.Contains(t, out, "at least 32 bytes")
	assert.Contains(t, out, "uk1.datadoghq.com", "every site is listed")
	assert.Contains(t, out, "webhook_secret: ${KOJO_DATADOG_WEBHOOK_SECRET}")
	assert.Contains(t, out, "{ source: datadog, project: checkout-api, environment: prod }")
	assert.Contains(t, out, `error-tracking("service:checkout-api").source("backend").new().rollup("count").by("issue.id,service,env").last("1d") > 0`)
	// Datadog shows no Error Tracking query with several groups: the
	// grouping is set in the editor, and the query is an example to check.
	assert.Contains(t, out, "set its group by to issue.id, service and env\n   in the editor")
	assert.Contains(t, out, "is an example to check")
	assert.Contains(t, out, "compare it with the query of a monitor the editor made")
	assert.Contains(t, out, "@webhook-kojo")

	for _, args := range [][]string{
		{"setup", "datadog"},
		{"setup", "datadog", "--public-url", "http://kojo.example.com"},
	} {
		code, _, _ := run(t, args...)
		assert.Equal(t, cli.ExitUsage, code, args)
	}
}
