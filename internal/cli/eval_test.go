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
	"github.com/xavidop/kojo/internal/store"
)

// evalJSON is the document kojo eval --json prints.
type evalJSON struct {
	MinPassRate float64         `json:"min_pass_rate"`
	Passed      bool            `json:"passed"`
	Runs        []store.EvalRun `json:"runs"`
	Error       string          `json:"error"`
}

func TestEvalJSON(t *testing.T) {
	passRate := 1.0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/evals":
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "evl_1"})
		case r.URL.Path == "/api/v1/evals/evl_1":
			_ = json.NewEncoder(w).Encode(store.EvalRun{ID: "evl_1", Skill: "fix-bug", Status: "done", PassRate: passRate, CostUSD: 0.42,
				Cases: []store.EvalCase{{Name: "last-page", Passed: passRate == 1, Attempts: 1, CostUSD: 0.42, Similarity: 1}}})
		case r.URL.Path == "/api/v1/config/object":
			_ = json.NewEncoder(w).Encode(map[string]any{"revision": map[string]any{"content": map[string]any{"min_eval_pass_rate": 0.7}}})
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
		}
	}))
	defer srv.Close()

	code, out, errOut := run(t, "--server", srv.URL, "eval", "fix-bug", "--json")
	require.Equal(t, cli.ExitOK, code, errOut)
	var doc evalJSON
	require.NoError(t, json.Unmarshal([]byte(out), &doc), "stdout is one JSON document: %s", out)
	assert.True(t, doc.Passed)
	assert.InDelta(t, 0.7, doc.MinPassRate, 1e-9, "the server's activation policy is the bar")
	require.Len(t, doc.Runs, 1)
	assert.Equal(t, "fix-bug", doc.Runs[0].Skill)
	assert.InDelta(t, 0.42, doc.Runs[0].CostUSD, 1e-9)
	require.Len(t, doc.Runs[0].Cases, 1)
	assert.Equal(t, "last-page", doc.Runs[0].Cases[0].Name)
	assert.Empty(t, doc.Error)

	// Below the bar: the runs are still printed, with the reason.
	passRate = 0.5
	code, out, _ = run(t, "--server", srv.URL, "eval", "fix-bug", "--json", "--min-pass-rate", "0.9")
	assert.Equal(t, cli.ExitFailed, code)
	doc = evalJSON{}
	require.NoError(t, json.Unmarshal([]byte(out), &doc))
	assert.False(t, doc.Passed)
	assert.InDelta(t, 0.9, doc.MinPassRate, 1e-9)
	assert.Len(t, doc.Runs, 1)
	assert.Contains(t, doc.Error, "below the required pass rate of 90%")
}

func TestEvalFactory(t *testing.T) {
	factory := filepath.Join("..", "..", "testdata", "skills-ci", ".factory")

	code, _, errOut := run(t, "eval", "changelog-entry", "--factory", factory)
	assert.Equal(t, cli.ExitUsage, code)
	assert.Contains(t, errOut, "goes with --local")

	code, _, errOut = run(t, "eval", "changelog-entry", "--local", "--factory", filepath.Join(t.TempDir(), "missing"))
	assert.Equal(t, cli.ExitUsage, code)
	assert.Contains(t, errOut, "--factory")

	code, _, _ = run(t, "eval", "fix-bug", "--history", "github/acme/api", "--test-cmd", "make test", "--limit", "1", "--json")
	assert.Equal(t, cli.ExitUsage, code, "--history prints text")

	// A repository's skill that does not load is not quietly replaced by a
	// built-in one; the eval stops before kōjō is even built.
	code, out, errOut := run(t, "eval", "invalid-example", "--local", "--factory", factory, "--json", "-f", filepath.Join(t.TempDir(), "unused.yaml"))
	assert.Equal(t, cli.ExitFailed, code, errOut)
	var doc evalJSON
	require.NoError(t, json.Unmarshal([]byte(out), &doc), out)
	assert.False(t, doc.Passed)
	assert.Empty(t, doc.Runs)
	assert.Contains(t, doc.Error, "skills/invalid-example does not load: description is required")

	// --all with a .factory that has no cases evaluates nothing, and says so.
	empty := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(empty, "skills", "x"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(empty, "skills", "x", "SKILL.md"),
		[]byte("---\nname: x\ndescription: A skill without cases.\n---\n\nDo x.\n"), 0o644))
	code, _, errOut = run(t, "eval", "--all", "--local", "--factory", empty, "-f", filepath.Join(t.TempDir(), "unused.yaml"))
	assert.Equal(t, cli.ExitFailed, code)
	assert.Contains(t, errOut, "no skill has cases")
}
