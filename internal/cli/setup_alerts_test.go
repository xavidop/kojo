package cli_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/xavidop/kojo/internal/cli"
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
