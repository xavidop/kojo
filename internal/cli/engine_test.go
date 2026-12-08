package cli_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/cli"
	"github.com/xavidop/kojo/internal/store"
)

// engineServer records the JSON bodies of the session and eval requests.
func engineServer(t *testing.T) (*httptest.Server, func() []map[string]any) {
	t.Helper()
	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && (r.URL.Path == "/api/v1/sessions" || r.URL.Path == "/api/v1/evals" || r.URL.Path == "/api/v1/evals/history"):
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			mu.Lock()
			bodies = append(bodies, body)
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "ses_1"})
		case r.URL.Path == "/api/v1/evals/ses_1":
			_ = json.NewEncoder(w).Encode(store.EvalRun{ID: "ses_1", Skill: "fix-bug", Status: "done", PassRate: 1})
		case r.URL.Path == "/api/v1/config/object":
			_ = json.NewEncoder(w).Encode(map[string]any{"revision": map[string]any{"content": map[string]any{"min_eval_pass_rate": 0.7}}})
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() []map[string]any { mu.Lock(); defer mu.Unlock(); return append([]map[string]any(nil), bodies...) }
}

func TestRunEngineFlag(t *testing.T) {
	srv, bodies := engineServer(t)
	code, _, errOut := run(t, "--server", srv.URL, "run", "--detach", "--engine", "codex", "fix it")
	require.Equal(t, cli.ExitOK, code, errOut)
	require.Len(t, bodies(), 1)
	assert.Equal(t, "codex", bodies()[0]["engine"])

	code, _, errOut = run(t, "--server", srv.URL, "run", "--detach", "--engine", "nope", "fix it")
	assert.Equal(t, cli.ExitUsage, code)
	assert.Contains(t, errOut, "--engine")
	assert.Len(t, bodies(), 1, "nothing was sent")
}

func TestEvalEngineFlag(t *testing.T) {
	srv, bodies := engineServer(t)
	code, _, errOut := run(t, "--server", srv.URL, "eval", "fix-bug", "--engine", "claude-code")
	require.Equal(t, cli.ExitOK, code, errOut)
	require.Len(t, bodies(), 1)
	assert.Equal(t, "claude-code", bodies()[0]["engine"])

	code, _, errOut = run(t, "--server", srv.URL, "eval", "fix-bug", "--engine", "nope")
	assert.Equal(t, cli.ExitUsage, code)
	assert.Contains(t, errOut, "--engine")
}
