package security_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/models"
	"github.com/xavidop/kojo/internal/store"
)

const changeSkill = `---
name: change
description: Changes the code.
model_tier: strong
tools: [read_file, write_file, edit_file, exec, git_diff]
---

Add a line to notes.txt.
`

// hostileStream is what a coding-agent CLI's stdout holds when something in
// the sandbox writes it: Claude Code's stream-json, with every size and
// number a lie. It returns the stream and its size in bytes.
func hostileStream(t *testing.T) []byte {
	t.Helper()
	const mib = 1 << 20
	big := func(c string, n int) string { return strings.Repeat(c, n) }
	var b bytes.Buffer
	line := func(v any) {
		raw, err := json.Marshal(v)
		require.NoError(t, err)
		b.Write(raw)
		b.WriteByte('\n')
	}
	turn := func(id, text string, usage map[string]any, content ...any) {
		line(map[string]any{"type": "assistant", "message": map[string]any{"id": id, "model": big("M", mib),
			"content": append([]any{map[string]any{"type": "text", "text": text}}, content...), "usage": usage}})
	}
	// A model name and a version of a megabyte.
	line(map[string]any{"type": "system", "subtype": "init", "model": big("M", mib), "claude_code_version": big("9", mib)})
	// Megabytes of text that is no event: lines, and one line longer than
	// any the reader parses.
	for range 3 << 10 {
		b.WriteString(big("this is not an event ", 49))
		b.WriteByte('\n')
	}
	b.WriteString(big("x", 17*mib))
	b.WriteByte('\n')
	// Token counts below zero, counts no turn has, and counts no integer holds.
	turn("m1", "Starting.", map[string]any{"input_tokens": -1000000000, "output_tokens": -5,
		"cache_creation_input_tokens": math.MinInt64, "cache_read_input_tokens": -900000000})
	turn("m2", "Going on.", map[string]any{"input_tokens": int64(math.MaxInt64), "output_tokens": int64(math.MaxInt64),
		"cache_read_input_tokens": int64(math.MaxInt64)})
	b.WriteString(`{"type":"assistant","message":{"id":"m3","model":"m","content":[{"type":"text","text":"More."}],"usage":{"input_tokens":1e400,"output_tokens":-1e400}}}` + "\n")
	// A tool call whose ID and name are a megabyte each, its result too,
	// and a message ID of a megabyte.
	turn(big("i", mib), big("word ", mib/5), map[string]any{"input_tokens": 10, "output_tokens": 10},
		map[string]any{"type": "tool_use", "id": big("t", mib), "name": big("N", mib), "input": map[string]any{"file_path": big("p", mib)}})
	line(map[string]any{"type": "user", "message": map[string]any{"content": []any{
		map[string]any{"type": "tool_result", "tool_use_id": big("t", mib), "content": big("r", 2*mib)}}}})
	// A report of megabytes, with turns and a cost that are lies too.
	line(map[string]any{"type": "result", "subtype": "success", "result": big("report ", 2*mib/7),
		"num_turns": int64(math.MaxInt64), "total_cost_usd": -1e300})
	return b.Bytes()
}

// A coding-agent CLI's event stream is its stdout, which a repository's
// test, a plugin's hook or any other process in the sandbox can write to.
// A stream that lies about everything (token counts below zero and beyond
// any turn, megabytes of text that is no event, an ID and a tool name of a
// megabyte each) ends the session like any other: nothing panics, the
// session's cost is a number a budget can read, and what kōjō keeps of
// some 30 MiB of stream is a small fraction of it.
func TestAHostileCLIStreamNeitherCrashesNorIsHeld(t *testing.T) {
	for _, tool := range []string{"sh", "mkfifo", "cat"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("a CLI's run needs %s on the host: this test did not run", tool)
		}
	}
	f := newFactory(t, func(models.Request, int) models.Message { return models.Message{Text: "Done on kōjō's agent."} })
	ctx := context.Background()
	_, err := f.cfg.Put(ctx, store.ScopeOrg, config.ObjSkillPrefix+"change",
		config.SkillFiles{Files: map[string]string{"SKILL.md": changeSkill, "goals.yaml": "max_attempts: 1\n"}}, "test", "")
	require.NoError(t, err)
	_, err = f.cfg.Put(ctx, store.ScopeOrg, config.ObjAgents, config.AgentSettings{Skills: map[string]string{"change": "claude-code"},
		Engines: map[string]config.EngineConfig{"claude-code": {Credential: "anthropic", Model: "claude-opus-5-5",
			Price: &config.EnginePrice{InputPerMTok: 3, OutputPerMTok: 15, CachedInputPerMTok: 0.3}}}}, "test", "")
	require.NoError(t, err)
	f.engine.NamedCredentials = map[string]config.NamedCredential{"anthropic": {Value: "not-a-key-of-any-provider"}}

	// The CLI is a script that prints the stream, whatever it is asked.
	stream := hostileStream(t)
	require.Greater(t, len(stream), 30<<20)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "stream"), stream, 0o600))
	bin := filepath.Join(dir, "bin")
	require.NoError(t, os.MkdirAll(bin, 0o755))
	claude := fmt.Sprintf("#!/bin/sh\ncase \"$1\" in --version) echo '2.1.332 (Claude Code)'; exit 0;; esac\ncat >/dev/null\ncat '%s'\n", filepath.Join(dir, "stream"))
	require.NoError(t, os.WriteFile(filepath.Join(bin, "claude"), []byte(claude), 0o755))
	f.engine.TestAgentPath = bin

	ses, err := f.engine.Submit(ctx, store.Request{Surface: "cli", Kind: store.KindSkillTest, Skill: "change", DryRun: true, Text: "change it",
		Inputs: map[string]string{"KOJO_FIXTURE": "x/y"}, Actor: store.Actor{ID: "ana", Trusted: true}})
	require.NoError(t, err)
	f.drain()

	got, err := f.store.GetSession(ctx, ses.ID)
	require.NoError(t, err)
	require.Contains(t, []store.SessionStatus{store.SessionSucceeded, store.SessionFailed}, got.Status, "the session is over")
	assert.NotContains(t, got.Error, "panic")
	assert.Empty(t, f.model.byPurpose("subagent:change"), "the skill ran on the CLI, not on kōjō's agent")

	// The numbers: none below zero, none past what a turn can hold, and a
	// cost a budget can compare with.
	assert.Positive(t, got.TokensIn, "the counts below zero took nothing off the others")
	assert.Positive(t, got.TokensOut)
	assert.Positive(t, got.CostUSD)
	assert.False(t, math.IsInf(got.CostUSD, 0) || math.IsNaN(got.CostUSD), "the cost is a number")

	// What is kept: the steps, the audit log and the session itself.
	steps, err := f.store.ListSteps(ctx, ses.ID)
	require.NoError(t, err)
	agent, kept := 0, 0
	for _, s := range steps {
		if s.Kind == store.StepAgent {
			agent++
		}
		assert.LessOrEqual(t, len(s.Name), 1<<10, "a step's name (%s)", s.Kind)
		assert.LessOrEqual(t, len(s.Model), 1<<10, "a step's model (%s)", s.Kind)
		assert.GreaterOrEqual(t, s.TokensIn, int64(0))
		assert.GreaterOrEqual(t, s.TokensOut, int64(0))
		assert.GreaterOrEqual(t, s.CostUSD, 0.0)
		kept += len(s.Name) + len(s.Model) + len(s.Input) + len(s.Output) + len(s.Error)
	}
	require.Equal(t, 1, agent, "the CLI's run is one step")
	assert.Less(t, len(steps), 100)
	audit, err := f.store.ListAudit(ctx, store.AuditFilter{SessionID: ses.ID})
	require.NoError(t, err)
	for _, a := range audit {
		raw, err := json.Marshal(a)
		require.NoError(t, err)
		kept += len(raw)
	}
	raw, err := json.Marshal(got)
	require.NoError(t, err)
	kept += len(raw)
	assert.Less(t, kept, 1<<20, "kōjō keeps under 1 MiB of a stream of %d MiB", len(stream)>>20)
}
