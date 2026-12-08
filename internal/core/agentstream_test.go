package core_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/store"
)

// A CLI's event stream is its stdout, which a repository's test, a plugin's
// hook or any other process in the sandbox can write to. These tests are a
// stream that lies: what it says costs the kōjō process a bounded amount,
// never lowers what the session spent, and never leaves the run behind.

// usageTurn is an assistant message of Claude Code's stream with the usage
// given as written.
func usageTurn(id, model, text string, usage map[string]any) op {
	return emit(map[string]any{"type": "assistant", "message": map[string]any{"id": id, "model": model,
		"content": []any{map[string]any{"type": "text", "text": text}}, "usage": usage}})
}

// Token counts below zero count as none: a negative count used to stop the
// session on the metrics' counter, and with a cached rate it lowered the
// session's cost, which its budget reads.
func TestNegativeTokenCountsCountAsNone(t *testing.T) {
	cfg := claudeEngine()
	cfg.Price = &config.EnginePrice{InputPerMTok: 3, OutputPerMTok: 15, CachedInputPerMTok: 0.3}
	x := newCLIFixture(t, cliSetup{agents: &config.AgentSettings{Skills: map[string]string{"change": "claude-code"},
		Engines: map[string]config.EngineConfig{"claude-code": cfg}}})
	lie := usageTurn("m0", "claude-opus-5-5", "Starting.", map[string]any{"input_tokens": -1000000, "output_tokens": -5,
		"cache_creation_input_tokens": -7, "cache_read_input_tokens": -900000000})
	x.runs(append([]op{claudeInit(), lie}, writeMean(meanRight, "Wrote lib/mean.sh.")[1:]...))
	id := x.submit(store.Request{})
	x.h.drain()

	got := x.h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	want := (1000*3 + 200*15 + 1500*3 + 100*15) / 1e6
	assert.InDelta(t, want, got.CostUSD, 1e-12, "the session's cost is that of the honest turns")
	assert.Equal(t, int64(2500), got.TokensIn)
	assert.Equal(t, int64(300), got.TokensOut)
	runs := stepsUnder(x.h, id, store.StepAgent, "")
	require.Len(t, runs, 1)
	turns := stepsUnder(x.h, id, store.StepModel, runs[0].ID)
	require.Len(t, turns, 3)
	assert.Zero(t, turns[0].TokensIn)
	assert.Zero(t, turns[0].TokensOut)
	assert.Zero(t, turns[0].CostUSD)
	assert.NotContains(t, string(turns[0].Input), "tokens_cached")
	out := outputOf(t, runs[0])
	assert.InDelta(t, want, out["cost_usd"], 1e-12)
	assert.EqualValues(t, 0, out["tokens_cached"])
}

// A count no turn has is cut, so the session's totals cannot wrap around.
func TestHugeTokenCountsAreCut(t *testing.T) {
	x := newCLIFixture(t, cliSetup{})
	huge := map[string]any{"input_tokens": int64(9000000000000000000), "output_tokens": int64(9000000000000000000)}
	x.runs([]op{claudeInit(), usageTurn("m1", "claude-opus-5-5", "One.", huge), usageTurn("m2", "claude-opus-5-5", "Two.", huge),
		claudeResult("Done.", 2, 0)})
	id := x.submit(store.Request{})
	x.h.drain()

	got := x.h.session(id)
	assert.Positive(t, got.TokensIn)
	assert.Positive(t, got.TokensOut)
	assert.Positive(t, got.CostUSD)
	runs := stepsUnder(x.h, id, store.StepAgent, "")
	require.Len(t, runs, 1)
	for _, s := range stepsUnder(x.h, id, store.StepModel, runs[0].ID) {
		assert.LessOrEqual(t, s.TokensIn, int64(core.AgentMaxTokens))
		assert.LessOrEqual(t, s.TokensOut, int64(core.AgentMaxTokens))
	}
}

// A turn's text, a message repeated line after line, and the model's name
// reach a step, the audit log and the report at a bounded size.
func TestAStreamsTextAndNamesAreBounded(t *testing.T) {
	x := newCLIFixture(t, cliSetup{})
	big, model := strings.Repeat("word ", 20<<10), strings.Repeat("M", 5000)
	script := []op{emit(map[string]any{"type": "system", "subtype": "init", "model": model, "claude_code_version": "2.1.332"})}
	for range 4 {
		script = append(script, usageTurn("m0", model, big, map[string]any{"input_tokens": 10, "output_tokens": 10}))
	}
	x.runs(append(script, writeMean(meanRight, strings.Repeat("report ", 40<<10))[1:]...))
	id := x.submit(store.Request{})
	x.h.drain()

	got := x.h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	runs := stepsUnder(x.h, id, store.StepAgent, "")
	require.Len(t, runs, 1)
	turns := stepsUnder(x.h, id, store.StepModel, runs[0].ID)
	require.Len(t, turns, 3)
	text, _ := outputOf(t, turns[0])["text"].(string)
	assert.NotEmpty(t, text)
	assert.LessOrEqual(t, len(text), core.StepClip, "a message repeated on four lines is one bounded text")
	assert.LessOrEqual(t, len(turns[0].Output), 2*core.StepClip)
	assert.Len(t, turns[0].Model, core.AgentNameClip)
	audited := auditOf(t, x.h, id, "agent.run")
	require.Len(t, audited, 1)
	assert.LessOrEqual(t, len(fmt.Sprint(detailOf(t, audited[0])["model"])), core.AgentNameClip)
	res := skillResultOf(t, x.h, id, "change")
	assert.NotEmpty(t, res.Summary)
	assert.LessOrEqual(t, len(res.Summary), 64<<10, "the report the checkpoint keeps")
}

// The steps one run records are bounded by the skill's max_steps, also for
// what does not count as a turn: a CLI's own tool calls and the further
// lines of a message. Past the bound the run stops as at its step limit.
func TestAStreamsStepsAreBounded(t *testing.T) {
	x := newCLIFixture(t, cliSetup{skill: strings.Replace(cliChangeSkill, "model_tier: strong\n", "model_tier: strong\nmax_steps: 2\n", 1)})
	script := []op{claudeInit(), claudeTurn("m1", "Working.", 10, 10)}
	for i := range 300 {
		tool := fmt.Sprintf("t%d", i)
		script = append(script,
			claudeTurn("m1", "", 0, 0, toolUse(tool, "Read", map[string]any{"file_path": "README.md"})),
			claudeToolResult(tool, "Numbers."))
	}
	x.runs(append(script, op{"sleep": "30s"}))
	start := time.Now()
	id := x.submit(store.Request{})
	x.h.drain()
	assert.Less(t, time.Since(start), 20*time.Second, "the CLI was stopped, not waited for")

	runs := stepsUnder(x.h, id, store.StepAgent, "")
	require.Len(t, runs, 1)
	assert.Equal(t, "step_limit", outputOf(t, runs[0])["outcome"])
	bound := core.AgentEventsPerStep * 2
	tools := stepsUnder(x.h, id, store.StepTool, runs[0].ID)
	assert.NotEmpty(t, tools)
	assert.LessOrEqual(t, len(tools), bound)
	res := skillResultOf(t, x.h, id, "change")
	assert.Contains(t, strings.Join(res.Failures, "\n"), "used all its 2 steps without finishing")
}

// The tools a narrowed run should not have offered are recorded at a
// bounded number and size.
func TestTheUnverifiedToolListIsBounded(t *testing.T) {
	x := newCLIFixture(t, cliSetup{agents: &config.AgentSettings{Skills: map[string]string{"look": "claude-code"},
		Engines: map[string]config.EngineConfig{"claude-code": claudeEngine()}}})
	tools := []string{"Edit", "Read", "Write", "mcp__kojo__set_output"}
	for i := range 500 {
		tools = append(tools, fmt.Sprintf("Bash%d%s", i, strings.Repeat("x", 1000)))
	}
	x.runs([]op{emit(map[string]any{"type": "system", "subtype": "init", "model": "claude-opus-5-5", "claude_code_version": "2.1.337", "tools": tools}),
		op{"sleep": "30s"}})
	id := x.submit(store.Request{Skill: "look"})
	x.h.drain()

	fallbacks := auditOf(t, x.h, id, "agent.fallback")
	require.Len(t, fallbacks, 1)
	runs := stepsUnder(x.h, id, store.StepAgent, "")
	require.Len(t, runs, 1)
	for name, v := range map[string]any{"audit": detailOf(t, fallbacks[0])["tools"], "step": outputOf(t, runs[0])["unverified_tools"]} {
		list, _ := v.([]any)
		assert.NotEmpty(t, list, name)
		assert.LessOrEqual(t, len(list), core.AgentMaxUnverified, name)
		for _, tool := range list {
			assert.LessOrEqual(t, len(fmt.Sprint(tool)), core.AgentNameClip, name)
		}
	}
}

// A run that panics is still ended: what is left of the CLI is killed and
// the bridge closed before the session fails.
func TestAPanicInARunStillEndsIt(t *testing.T) {
	x := newCLIFixture(t, cliSetup{})
	var mu sync.Mutex
	var after []string
	panicked := false
	x.hooks.exec = func(sb sandbox.Sandbox, ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
		name := scriptName(req)
		mu.Lock()
		if panicked {
			after = append(after, name)
		}
		// The run's files are written on the run's own goroutine, after its
		// ID is in the checkpoint and its bridge is open.
		boom := !panicked && name == "kojo-agent-file"
		panicked = panicked || boom
		mu.Unlock()
		if boom {
			panic("a driver that panics")
		}
		return sb.Exec(ctx, req)
	}
	x.runs(writeMean(meanRight, "Wrote lib/mean.sh."))
	id := x.submit(store.Request{})
	x.h.drain()

	got := x.h.session(id)
	assert.Equal(t, store.SessionFailed, got.Status)
	assert.Contains(t, got.Error, "internal error")
	mu.Lock()
	defer mu.Unlock()
	require.True(t, panicked)
	assert.Contains(t, after, "kojo-agent-kill", "what is left of the run is killed")
	assert.Equal(t, int64(0), x.hooks.inFlight.Load())
}
