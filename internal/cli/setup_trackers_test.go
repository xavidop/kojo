package cli_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/cli"
)

func TestSetupLinearAndJiraPrintWhatToConfigure(t *testing.T) {
	code, out, errOut := run(t, "setup", "linear", "--public-url", "https://kojo.example.com/")
	assert.Equal(t, cli.ExitOK, code, errOut)
	assert.Contains(t, out, "https://kojo.example.com/webhooks/linear")
	assert.Contains(t, out, "Data change events: Issues, Comments")
	assert.Contains(t, out, "webhook_secret: ${LINEAR_WEBHOOK_SECRET}")
	assert.Contains(t, out, "{ tracker: linear, team: ENG }")

	code, out, errOut = run(t, "setup", "jira", "--public-url", "https://kojo.example.com", "--site", "https://acme.atlassian.net")
	assert.Equal(t, cli.ExitOK, code, errOut)
	assert.Contains(t, out, "https://acme.atlassian.net/plugins/servlet/webhooks")
	assert.Contains(t, out, "URL:    https://kojo.example.com/webhooks/jira")
	assert.Contains(t, out, "Events: Issue created, Issue updated, Comment created")
	assert.Contains(t, out, "base_url: https://acme.atlassian.net")
	assert.Contains(t, out, "{ tracker: jira, project: PAY }")

	for _, args := range [][]string{
		{"setup", "linear"},
		{"setup", "linear", "--public-url", "http://kojo.example.com"},
		{"setup", "jira", "--public-url", "https://kojo.example.com", "--site", "acme"},
		{"setup", "asana"},
	} {
		code, _, _ := run(t, args...)
		assert.Equal(t, cli.ExitUsage, code, args)
	}
}

func TestSetupAsanaCreatesWebhooksAndWritesTheirSecrets(t *testing.T) {
	code, out, errOut := run(t, "setup", "asana", "--public-url", "https://kojo.example.com")
	assert.Equal(t, cli.ExitOK, code, errOut)
	assert.Contains(t, out, "kojo setup asana --public-url https://kojo.example.com --project <project ID>")

	var targets []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer asana-pat" || r.URL.Path != "/webhooks" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if body, _ := io.ReadAll(r.Body); strings.Contains(string(body), `"resource":"1400"`) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"errors":[{"message":"The remote server did not respond with the handshake secret."}]}`))
			return
		}
		targets = append(targets, r.URL.Path)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"data":{"gid":"99` + string(rune('0'+len(targets))) + `","resource_type":"webhook"},"X-Hook-Secret":"secret-` + string(rune('0'+len(targets))) + `"}`))
	}))
	t.Cleanup(api.Close)
	dir := t.TempDir()

	t.Setenv("ASANA_TOKEN", "")
	code, _, errOut = run(t, "setup", "asana", "--public-url", "https://kojo.example.com", "--project", "1209", "--api-url", api.URL, "--out", dir)
	assert.Equal(t, cli.ExitUsage, code)
	assert.Contains(t, errOut, "ASANA_TOKEN is not set")

	t.Setenv("ASANA_TOKEN", "asana-pat")
	code, _, _ = run(t, "setup", "asana", "--public-url", "https://kojo.example.com", "--project", "Payments", "--api-url", api.URL, "--out", dir)
	assert.Equal(t, cli.ExitUsage, code, "a project is named by its ID")

	code, out, errOut = run(t, "setup", "asana", "--public-url", "https://kojo.example.com", "--project", "1209", "--project", "1300",
		"--api-url", api.URL, "--out", dir)
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Len(t, targets, 2)
	assert.Contains(t, out, "webhook_secrets: [${ASANA_WEBHOOK_SECRET_1}, ${ASANA_WEBHOOK_SECRET_2}]")
	assert.NotContains(t, out+errOut, "secret-1", "no secret is printed")

	file := filepath.Join(dir, "asana-webhooks.env")
	info, err := os.Stat(file)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	b, err := os.ReadFile(file)
	require.NoError(t, err)
	assert.Equal(t, "# project 1209, webhook 991\nASANA_WEBHOOK_SECRET_1=secret-1\n# project 1300, webhook 992\nASANA_WEBHOOK_SECRET_2=secret-2\n", string(b))

	// Asana refuses the second webhook: the first one's secret is kept,
	// since Asana never shows it again. A file left there before, readable
	// by everyone, is replaced by a private one: writing into it would keep
	// its mode.
	partial := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(partial, "asana-webhooks.env"), []byte("OLD=1\n"), 0o644)) //nolint:gosec // the mode under test
	code, out, errOut = run(t, "setup", "asana", "--public-url", "https://kojo.example.com", "--project", "1500", "--project", "1400",
		"--api-url", api.URL, "--out", partial)
	assert.Equal(t, cli.ExitFailed, code)
	assert.Contains(t, errOut, "create the webhook of project 1400")
	assert.Contains(t, out, "Created 1 webhook(s)")
	b, err = os.ReadFile(filepath.Join(partial, "asana-webhooks.env"))
	require.NoError(t, err)
	assert.Equal(t, "# project 1500, webhook 993\nASANA_WEBHOOK_SECRET_1=secret-3\n", string(b))
	info, err = os.Stat(filepath.Join(partial, "asana-webhooks.env"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "a file that was there is made private")
	left, err := os.ReadDir(partial)
	require.NoError(t, err)
	assert.Len(t, left, 1, "no temporary file is left behind")
}
