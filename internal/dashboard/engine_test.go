package dashboard_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/store"
)

// A run names the engine its skills use: kojo or a coding-agent CLI. Whether
// the engine is configured is decided when the skill runs.
func TestRunTakesAnEngine(t *testing.T) {
	e := newEnv(t, nil)
	var ses store.Session
	require.Equal(t, http.StatusAccepted, e.call(operatorTok, "POST", "/api/v1/sessions", map[string]any{"text": "fix it", "engine": "codex"}, &ses))
	assert.Equal(t, "codex", ses.Request.Engine)

	var plain store.Session
	require.Equal(t, http.StatusAccepted, e.call(operatorTok, "POST", "/api/v1/sessions", map[string]any{"text": "fix it"}, &plain))
	assert.Empty(t, plain.Request.Engine)

	var errOut map[string]string
	require.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", "/api/v1/sessions", map[string]any{"text": "fix it", "engine": "nope"}, &errOut))
	assert.Contains(t, errOut["error"], `engine "nope"`)

	var kojo store.Session
	require.Equal(t, http.StatusAccepted, e.call(operatorTok, "POST", "/api/v1/sessions", map[string]any{"text": "fix it", "engine": "kojo"}, &kojo))
	assert.Equal(t, "kojo", kojo.Request.Engine)
}

func TestEvalTakesAnEngine(t *testing.T) {
	e := newEnv(t, nil)
	var out map[string]string
	require.Equal(t, http.StatusAccepted, e.call(operatorTok, "POST", "/api/v1/evals", map[string]any{"skill": "fix-bug", "engine": "claude-code"}, &out))
	assert.Equal(t, []string{"claude-code"}, e.evals.engines)
	require.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", "/api/v1/evals", map[string]any{"skill": "fix-bug", "engine": "nope"}, &out))
	assert.Equal(t, []string{"claude-code"}, e.evals.engines, "a bad engine starts nothing")
}

// An editor may start an eval, but naming an engine needs the operator role.
func TestEditorCannotNameAnEngineForAnEval(t *testing.T) {
	e := newEnv(t, nil)
	var out map[string]string
	require.Equal(t, http.StatusForbidden, e.call(editorTok, "POST", "/api/v1/evals", map[string]any{"skill": "fix-bug", "engine": "codex"}, &out))
	assert.Empty(t, e.evals.engines, "nothing started")
	require.Equal(t, http.StatusAccepted, e.call(editorTok, "POST", "/api/v1/evals", map[string]any{"skill": "fix-bug"}, &out))
	assert.NotEmpty(t, out["id"])
}
