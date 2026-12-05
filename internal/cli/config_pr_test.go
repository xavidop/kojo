package cli_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/cli"
)

// applyStub answers POST /api/v1/config/apply as a server with one
// git-managed repository among three.
func applyStub(t *testing.T) []string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/config/apply" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		dry := r.URL.Query().Get("dry_run") != ""
		action := "opened"
		if dry {
			action = "open"
		}
		pr := map[string]any{"scope": "repo:github/acme/c", "object": "schedules", "action": action}
		if !dry {
			pr["number"], pr["url"] = 12, "https://github.test/acme/c/pull/12"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"dry_run": dry,
			"results": []map[string]any{
				{"scope": "repo:github/acme/a", "object": "schedules", "revision": "rev_a", "changed": true},
				{"scope": "repo:github/acme/b", "object": "schedules", "revision": "rev_b", "changed": true},
			},
			"pull_requests": []map[string]any{pr},
		})
	}))
	t.Cleanup(srv.Close)
	return []string{"--server", srv.URL, "--token", "secret-token"}
}

func TestConfigApplyPrintsPullRequests(t *testing.T) {
	base := applyStub(t)
	doc := filepath.Join(t.TempDir(), "export.yaml")
	require.NoError(t, os.WriteFile(doc, []byte("version: 1\nobjects: []\n"), 0o644))

	code, out, errOut := run(t, append(base, "config", "apply", "-i", doc)...)
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Contains(t, out, "changed    repo:github/acme/a/schedules rev_a\n")
	assert.Contains(t, out, "opened     repo:github/acme/c/schedules  #12 https://github.test/acme/c/pull/12\n")
	assert.Contains(t, out, "2 of 2 object(s) applied, 1 pull request(s) opened or updated\n")

	code, out, errOut = run(t, append(base, "config", "apply", "-i", doc, "--dry-run")...)
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Contains(t, out, "would open repo:github/acme/c/schedules\n")
	assert.Contains(t, out, "2 of 2 object(s) would change, 1 pull request(s) would be opened or updated\n")
}
