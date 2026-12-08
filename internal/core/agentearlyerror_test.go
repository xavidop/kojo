package core_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
)

// A narrowed run is stopped when it goes to work before it said which
// tools it offers. A CLI that could not start says so in an error result
// and nothing before it (a refused key): that is not work, and its words
// are the failure, not a fallback for an unverified tool list that would
// hide them and run the skill on kōjō's agent.
func TestAnErrorBeforeTheToolListKeepsItsText(t *testing.T) {
	x := newCLIFixture(t, cliSetup{agents: &config.AgentSettings{Skills: map[string]string{"look": "claude-code"},
		Engines: map[string]config.EngineConfig{"claude-code": claudeEngine()}}})
	x.runs([]op{
		emit(map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true,
			"result": "Invalid API key · Fix external API key", "num_turns": 0, "total_cost_usd": 0}),
		op{"exit": 1},
	})
	id := x.submit(store.Request{Skill: "look"})
	x.h.drain()

	got := x.h.session(id)
	assert.Equal(t, store.SessionFailed, got.Status)
	assert.Contains(t, got.Error, "the claude-code run ended with an error: Invalid API key · Fix external API key")
	assert.Empty(t, auditOf(t, x.h, id, "agent.fallback"), "the skill did not fall back to kōjō's agent")
	runs := stepsUnder(x.h, id, store.StepAgent, "")
	require.Len(t, runs, 1)
	out := outputOf(t, runs[0])
	assert.Equal(t, "error", out["outcome"])
	assert.NotContains(t, out, "unverified_tools")
	assert.Equal(t, 1, strings.Count(x.logText(), "run "), "the CLI's own failure is not retried")
}

// The check stays closed for everything else: a result that is not an
// error, or work after an error result, still stops a narrowed run that
// listed no tools.
func TestOnlyAnErrorResultPassesBeforeTheToolList(t *testing.T) {
	for name, script := range map[string][]op{
		"a result that is not an error": {claudeResult("Looked.", 1, 0.1)},
		"work after the error": {
			emit(map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true, "result": "Invalid API key"}),
			claudeTurn("m1", "", 100, 10, toolUse("t1", "Read", map[string]any{"file_path": "README.md"})),
			op{"sleep": "30s"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			x := newCLIFixture(t, cliSetup{agents: &config.AgentSettings{Skills: map[string]string{"look": "claude-code"},
				Engines: map[string]config.EngineConfig{"claude-code": claudeEngine()}}})
			x.runs(script)
			id := x.submit(store.Request{Skill: "look"})
			x.h.drain()
			res := skillResultOf(t, x.h, id, "look")
			assert.Equal(t, "unverified_tools", res.Fallback)
			assert.Equal(t, config.EngineKojo, res.Engine)
		})
	}
}
