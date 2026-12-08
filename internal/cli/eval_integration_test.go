//go:build integration

package cli_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/cli"
	"github.com/xavidop/kojo/test/conformance"
)

// `kojo eval --local --engine` puts the engine on every case's session.
// The eval config sets up no coding-agent CLI, so a case named for codex
// fails with the reason and never runs on kōjō's agent instead, and the
// same case named for kojo runs and passes. It runs the fix-bug fixture
// on the docker driver with the recorded models, as `make eval` does.
func TestIntegrationLocalEvalOnAnEngine(t *testing.T) {
	conformance.RequireDocker(t)
	root, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)
	raw, err := os.ReadFile(filepath.Join(root, "evals", "kojo.eval.yaml"))
	require.NoError(t, err)
	// The config names its recordings from the repository's root.
	const rel = "recordings: testdata/recordings/evals"
	require.Contains(t, string(raw), rel)
	cfg := filepath.Join(t.TempDir(), "kojo.yaml")
	require.NoError(t, os.WriteFile(cfg, []byte(strings.Replace(string(raw), rel,
		"recordings: "+filepath.Join(root, "testdata", "recordings", "evals"), 1)), 0o600))

	eval := func(engine string) (int, evalJSON) {
		code, out, errOut := run(t, "eval", "fix-bug", "--local", "--engine", engine, "--json", "-f", cfg)
		var doc evalJSON
		require.NoError(t, json.Unmarshal([]byte(out), &doc), "stdout is one JSON document: %s\n%s", out, errOut)
		require.Len(t, doc.Runs, 1, doc.Error)
		require.NotEmpty(t, doc.Runs[0].Cases)
		return code, doc
	}

	code, doc := eval("codex")
	assert.Equal(t, cli.ExitFailed, code)
	assert.False(t, doc.Passed)
	for _, c := range doc.Runs[0].Cases {
		assert.False(t, c.Passed, c.Name)
		assert.Contains(t, c.Detail, "the fix-bug skill cannot run on codex, which the request names", c.Name)
	}

	code, doc = eval("kojo")
	assert.Equal(t, cli.ExitOK, code, doc.Error)
	assert.True(t, doc.Passed)
	for _, c := range doc.Runs[0].Cases {
		assert.True(t, c.Passed, "%s: %s", c.Name, c.Detail)
	}
}
