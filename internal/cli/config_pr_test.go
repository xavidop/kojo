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

// moveStub answers POST /api/v1/repos/github/acme/api/factory, and records
// the paths asked for.
func moveStub(t *testing.T) ([]string, *[]string) {
	t.Helper()
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.EscapedPath())
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/repos/github/acme/api/factory" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"pull_request": map[string]any{"number": 7, "url": "https://github.test/acme/api/pull/7"},
			"created":      []string{".factory/factory.yaml"},
			"left_alone":   []string{".factory/schedules.yaml"},
		})
	}))
	t.Cleanup(srv.Close)
	return []string{"--server", srv.URL, "--token", "secret-token"}, &paths
}

func TestConfigExportPR(t *testing.T) {
	base, paths := moveStub(t)
	code, out, errOut := run(t, append(base, "config", "export", "--scope", "repo:github/acme/api", "--pr")...)
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Equal(t, []string{"POST /api/v1/repos/github/acme/api/factory"}, *paths)
	assert.Contains(t, out, "opened pull request #7: https://github.test/acme/api/pull/7\n")
	assert.Contains(t, out, "created    .factory/factory.yaml\n")
	assert.Contains(t, out, "left alone .factory/schedules.yaml\n")

	dir := t.TempDir()
	code, out, errOut = run(t, append(base, "config", "export", "--factory", dir, "--scope", "repo:github/acme/api", "--pr")...)
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Contains(t, out, "nothing written to "+dir+": --pr opens a pull request instead\n")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestConfigExportPRRefusals(t *testing.T) {
	base, paths := moveStub(t)
	for _, args := range [][]string{
		{"--pr", "--scope", "org"},
		{"--pr"},
		{"--pr", "--scope", "repo:github/acme/api", "--force"},
		{"--pr", "--scope", "repo:github/acme/api", "-o", "x.yaml"},
		{"--pr", "--scope", "repo:nope"},
	} {
		code, _, errOut := run(t, append(append(base, "config", "export"), args...)...)
		assert.Equal(t, cli.ExitUsage, code, "%v: %s", args, errOut)
	}
	assert.Empty(t, *paths, "nothing is asked of the server")
}
