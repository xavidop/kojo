package core_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/xavidop/kojo/internal/agents"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/sandbox/fake"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// A skill's subagent on a coding-agent CLI (agentrun.go). The CLI is
// test/fakeagent's cli mode, which the tests put first on the sandbox's
// PATH as claude, codex, grok and agy (Engine.TestAgentPath): it does what
// a script says, run by run, and logs what it was given.

// cliSecret is the engine credential's value. No sandbox, file, step, audit
// entry or log line may ever hold it: the sandbox gets the placeholder, and
// only kojo-proxy (here, nobody) sets the value on requests.
const cliSecret = "kojo-test-SECRET-0d1e2f"

// meanFiles is the repository: lib/mean.sh is the skill's to write.
var meanFiles = map[string]string{
	"README.md": "Numbers.\n",
	"test.sh":   "#!/bin/sh\n[ \"$(sh lib/mean.sh 2 4)\" = 3 ] || { echo \"expected 3, got $(sh lib/mean.sh 2 4 2>&1)\"; exit 1; }\n",
}

const (
	meanRight = "echo $(( ($1 + $2) / 2 ))\n"
	meanWrong = "echo $(( $1 + $2 ))\n"
)

const cliChangeSkill = `---
name: change
description: Change the code.
model_tier: strong
tools: [read_file, write_file, edit_file, exec, git_diff, set_output]
outputs: [TEST_CMD]
---

Write lib/mean.sh, which prints the mean of its two arguments, and record the test command as TEST_CMD.
`

const cliGoals = `max_attempts: 1
checks:
  - name: tests pass
    run: ${TEST_CMD}
`

// noShellSkill cannot run commands: a CLI's shell is turned off for it.
const noShellSkill = `---
name: look
description: Change the code without a shell.
model_tier: strong
tools: [read_file, write_file, edit_file, set_output]
outputs: [TEST_CMD]
---

Write lib/mean.sh, which prints the mean of its two arguments, and record the test command as TEST_CMD.
`

// readOnlySkill only reads: an untrusted request may run it.
const readOnlySkill = `---
name: peek
description: Read the README.
model_tier: strong
tools: [read_file, list_files]
---

Say what README.md says.
`

// noSandboxSkill needs no sandbox.
const noSandboxSkill = `---
name: chat
description: Answer.
model_tier: strong
tools: [memory_search]
---

Answer the question.
`

// cliRecordings are kōjō's own agent for each skill, for the runs that
// fall back to it, and an orchestrator that delegates the change skill.
const cliRecordings = `
- purpose: orchestrator
  turns:
    - text: "Delegating the change."
      tool_calls:
        - { name: delegate, input: { skill: change, task: "Write lib/mean.sh." } }
    - text: "lib/mean.sh is written."
- purpose: subagent:change
  turns:
    - tool_calls:
        - { name: write_file, input: { path: lib/mean.sh, content: "echo $(( ($1 + $2) / 2 ))\n" } }
        - { name: set_output, input: { name: TEST_CMD, value: "sh test.sh" } }
    - text: "Wrote lib/mean.sh on kōjō's agent."
- purpose: subagent:look
  turns:
    - tool_calls:
        - { name: write_file, input: { path: lib/mean.sh, content: "echo $(( ($1 + $2) / 2 ))\n" } }
        - { name: set_output, input: { name: TEST_CMD, value: "sh test.sh" } }
    - text: "Wrote lib/mean.sh on kōjō's agent."
- purpose: subagent:peek
  turns:
    - text: "README.md says: Numbers."
- purpose: subagent:chat
  turns:
    - text: "Hello."
`

// cliSetup is what a test changes in the fixture.
type cliSetup struct {
	files  map[string]string     // the repository's, besides meanFiles
	agents *config.AgentSettings // default: change on claude-code
	goals  string                // the change skill's goals.yaml
	skill  string                // the change skill's SKILL.md
	fork   bool                  // a pull request from a fork, #pr
	person bool                  // ana's pull request from the repository's branch feature, #pr
	// repoAgents is the repository's own settings/agents, laid over the
	// org's (agents).
	repoAgents *config.AgentSettings
	recordings string // kōjō's own agent; default cliRecordings
	// unvalidated stores agents as an object saved before a validation
	// rule refused it: a revision written to the store and activated by
	// a rollback, which does not validate.
	unvalidated bool
}

type cliFixture struct {
	t      *testing.T
	h      *harness
	f      *gitForge
	repo   forge.Repo
	pr     int
	script string // the fake CLI's script
	log    string // what it logs
	hooks  *hookDriver
}

func claudeEngine() config.EngineConfig {
	return config.EngineConfig{Credential: "anthropic", Model: "claude-opus-5-5", Price: &config.EnginePrice{InputPerMTok: 3, OutputPerMTok: 15}}
}

func newCLIFixture(t *testing.T, s cliSetup) *cliFixture {
	t.Helper()
	for _, tool := range []string{"sh", "mkfifo", "cat"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("a CLI's run needs %s on the host: this test did not run", tool)
		}
	}
	bin := fakeagent(t)
	f := newGitForge(t, "github")
	files := maps.Clone(meanFiles)
	maps.Copy(files, s.files)
	x := &cliFixture{t: t, f: f, repo: f.addRepo("acme/adder", files)}
	f.SetPermission(x.repo, "ana", forge.PermissionWrite)
	f.SetPermission(x.repo, "eve", forge.PermissionRead)
	if s.fork || s.person {
		fx := &fuFixture{f: f, repo: x.repo}
		fx.addBranch(t, "feature", "main")
		f.push(x.repo, "feature", "a person's commit", map[string]string{"NOTES.md": "ana's notes\n"})
		pr := forge.PullRequest{Title: "A feature", Head: "feature", Author: "ana"}
		if s.fork {
			pr.Fork, pr.HeadRepo = true, "ana/adder"
		}
		x.pr = fx.addPR(t, pr)
	}

	h := newHarness(t, firstNonEmptyString(s.recordings, cliRecordings), map[string]forge.Forge{"github": f}, nil)
	x.h = h
	skill, goals := firstNonEmptyString(s.skill, cliChangeSkill), firstNonEmptyString(s.goals, cliGoals)
	h.putSkill("change", map[string]string{"SKILL.md": skill, "goals.yaml": goals})
	h.putSkill("look", map[string]string{"SKILL.md": noShellSkill, "goals.yaml": cliGoals})
	h.putSkill("peek", map[string]string{"SKILL.md": readOnlySkill, "goals.yaml": "max_attempts: 1\n"})
	h.putSkill("chat", map[string]string{"SKILL.md": noSandboxSkill, "goals.yaml": "max_attempts: 1\n"})
	putRepos(t, h, map[string]config.RepoEntry{fuRepoID: {Enabled: true}})
	h.engine.NamedCredentials = map[string]config.NamedCredential{
		// Every credential is on its default header (Authorization: Bearer):
		// an engine's key goes in the header its CLI sends whatever its
		// credential says (TestEngineKeyUsesTheAdaptersHeader).
		"anthropic": {Value: cliSecret},
		"openai":    {Value: cliSecret},
		"gemini":    {Value: cliSecret},
	}
	agents := config.AgentSettings{Skills: map[string]string{"change": "claude-code"},
		Engines: map[string]config.EngineConfig{"claude-code": claudeEngine()}}
	if s.agents != nil {
		agents = *s.agents
	}
	if s.unvalidated {
		content, err := json.Marshal(agents)
		require.NoError(t, err)
		rev, err := h.store.PutRevision(context.Background(), store.Revision{Scope: store.ScopeOrg, Object: config.ObjAgents, Content: content, Author: "test"}, false)
		require.NoError(t, err)
		_, err = h.cfg.Rollback(context.Background(), rev.ID, "test")
		require.NoError(t, err)
	} else {
		_, err := h.cfg.Put(context.Background(), store.ScopeOrg, config.ObjAgents, agents, "test", "")
		require.NoError(t, err)
	}
	if s.repoAgents != nil {
		_, err := h.cfg.Put(context.Background(), store.RepoScope(fuRepoID), config.ObjAgents, *s.repoAgents, "test", "")
		require.NoError(t, err)
	}

	dir := t.TempDir()
	x.script, x.log = filepath.Join(dir, "script.yaml"), filepath.Join(dir, "log")
	binDir := filepath.Join(dir, "bin")
	require.NoError(t, os.MkdirAll(binDir, 0o755))
	for name, format := range map[string]string{"claude": "claude", "codex": "codex", "grok": "grok", "agy": "agy"} {
		wrapper := fmt.Sprintf("#!/bin/sh\nFAKEAGENT_SCRIPT=%s; export FAKEAGENT_SCRIPT\nFAKEAGENT_LOG=%s; export FAKEAGENT_LOG\nexec %s cli --format %s \"$@\"\n",
			shq(x.script), shq(x.log), shq(bin), format)
		require.NoError(t, os.WriteFile(filepath.Join(binDir, name), []byte(wrapper), 0o755))
	}
	h.engine.TestAgentPath = binDir
	x.hooks = &hookDriver{Driver: h.driver}
	h.engine.Driver = x.hooks
	return x
}

func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// op is one operation of the fake CLI's script.
type op = map[string]any

// runs writes the fake CLI's script: one list of operations per run.
func (x *cliFixture) runs(runs ...[]op) {
	x.t.Helper()
	data, err := yaml.Marshal(map[string]any{"runs": runs})
	require.NoError(x.t, err)
	require.NoError(x.t, os.WriteFile(x.script, data, 0o600))
}

func emit(v any) op {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return op{"emit": string(b)}
}

func writeOp(path, content string) op {
	return op{"write": map[string]string{"path": path, "content": content}}
}

func callOp(tool string, args map[string]any) op {
	return op{"call": map[string]any{"tool": tool, "args": args}}
}

func claudeInit() op {
	return emit(map[string]any{"type": "system", "subtype": "init", "model": "claude-opus-5-5", "claude_code_version": "2.1.332"})
}

// claudeInitLooking is the first event of a run of the look skill (the write
// tools, no exec), as Claude Code writes it under `--tools`: a narrowed run
// that does not say which tools it offers is stopped (unverified_tools).
func claudeInitLooking() op {
	return emit(map[string]any{"type": "system", "subtype": "init", "model": "claude-opus-5-5", "claude_code_version": "2.1.337",
		"tools": []string{"Edit", "Glob", "Grep", "NotebookEdit", "Read", "Write", "mcp__kojo__set_output"}})
}

// claudeTurn is an assistant message of Claude Code's stream-json, with
// its usage and any tool calls.
func claudeTurn(id, text string, in, out int, tools ...map[string]any) op {
	content := []any{}
	if text != "" {
		content = append(content, map[string]any{"type": "text", "text": text})
	}
	for _, t := range tools {
		content = append(content, t)
	}
	return emit(map[string]any{"type": "assistant", "message": map[string]any{"id": id, "model": "claude-opus-5-5",
		"content": content, "usage": map[string]any{"input_tokens": in, "output_tokens": out}}})
}

func toolUse(id, name string, input map[string]any) map[string]any {
	return map[string]any{"type": "tool_use", "id": id, "name": name, "input": input}
}

func claudeToolResult(id, content string) op {
	return emit(map[string]any{"type": "user", "message": map[string]any{"content": []any{
		map[string]any{"type": "tool_result", "tool_use_id": id, "content": content}}}})
}

func claudeResult(text string, turns int, cost float64) op {
	return emit(map[string]any{"type": "result", "subtype": "success", "result": text, "num_turns": turns, "total_cost_usd": cost})
}

// writeMean is a run that writes lib/mean.sh with content through Claude
// Code's Write tool, records TEST_CMD through kōjō's set_output, which
// Claude Code names mcp__kojo__set_output, and reports.
func writeMean(content, report string) []op {
	output := map[string]any{"name": "TEST_CMD", "value": "sh test.sh"}
	return []op{
		claudeInit(),
		claudeTurn("m1", "I will write the mean.", 1000, 200,
			toolUse("t1", "Write", map[string]any{"file_path": "lib/mean.sh", "content": content}),
			toolUse("t2", "mcp__kojo__set_output", output)),
		writeOp("lib/mean.sh", content),
		claudeToolResult("t1", "File created successfully at: lib/mean.sh"),
		callOp("set_output", output),
		claudeToolResult("t2", `{"ok":true}`),
		claudeTurn("m2", "Wrote lib/mean.sh.", 1500, 100),
		claudeResult(report, 2, 0.5),
	}
}

// submit queues a request for a skill of the repository, by default the
// change skill asked for by ana.
func (x *cliFixture) submit(req store.Request) string {
	x.t.Helper()
	req.Surface, req.Kind, req.Repo = "cli", store.KindManual, fuRepoID
	if req.Skill == "" {
		req.Skill = "change"
	}
	if req.Text == "" {
		req.Text = "Write lib/mean.sh."
	}
	if req.Actor.ID == "" {
		req.Actor = store.Actor{ID: "ana", Trusted: true}
	}
	if x.pr > 0 {
		req.IsPR, req.Number = true, x.pr
	}
	ses, err := x.h.engine.Submit(context.Background(), req)
	require.NoError(x.t, err)
	return ses.ID
}

func (x *cliFixture) logText() string {
	x.t.Helper()
	b, err := os.ReadFile(x.log)
	if errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	require.NoError(x.t, err)
	return string(b)
}

// promptOfRun is the prompt the fake CLI got on its run n.
func (x *cliFixture) promptOfRun(n int) string {
	x.t.Helper()
	l := x.logText()
	i := strings.Index(l, fmt.Sprintf("run %d ", n))
	require.GreaterOrEqual(x.t, i, 0, "no run %d in the log:\n%s", n, l)
	l = l[i:]
	if j := strings.Index(l[1:], "\nrun "); j >= 0 {
		l = l[:j+1]
	}
	_, p, ok := strings.Cut(l, "prompt:\n")
	require.True(x.t, ok)
	return p
}

// stepsUnder are a session's steps of kind under parent ("" for any).
func stepsUnder(h *harness, id string, kind store.StepKind, parent string) []store.Step {
	var out []store.Step
	for _, s := range h.steps(id) {
		if s.Kind == kind && (parent == "" || s.ParentID == parent) {
			out = append(out, s)
		}
	}
	return out
}

// skillResultOf is the result the last subagent step of a skill recorded.
func skillResultOf(t *testing.T, h *harness, id, skill string) core.SkillResult {
	t.Helper()
	var last *store.Step
	for _, s := range stepsUnder(h, id, store.StepSubagent, "") {
		if s.Name == skill {
			last = &s
		}
	}
	require.NotNil(t, last, "no subagent step for %s", skill)
	var res core.SkillResult
	require.NoError(t, json.Unmarshal(last.Output, &res), "subagent step %s: %s", skill, last.Error)
	return res
}

func outputOf(t *testing.T, s store.Step) map[string]any {
	t.Helper()
	var out map[string]any
	require.NoError(t, json.Unmarshal(s.Output, &out))
	return out
}

func detailOf(t *testing.T, e store.AuditEntry) map[string]any {
	t.Helper()
	var d map[string]any
	require.NoError(t, json.Unmarshal(e.Detail, &d))
	return d
}

// hookDriver lets a test change what a fake sandbox's Exec and ApplyPolicy
// do, count the Execs in flight, and look at a sandbox before it is
// destroyed.
type hookDriver struct {
	*fake.Driver
	exec     func(sb sandbox.Sandbox, ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error)
	apply    func(sb sandbox.Sandbox, ctx context.Context, p sandbox.Policy) error
	destroy  func(id string)
	inFlight atomic.Int64
}

func (d *hookDriver) Create(ctx context.Context, spec sandbox.SandboxSpec) (sandbox.Sandbox, error) {
	sb, err := d.Driver.Create(ctx, spec)
	if err != nil {
		return nil, err
	}
	return &hookBox{Sandbox: sb, d: d}, nil
}

func (d *hookDriver) Get(ctx context.Context, id string) (sandbox.Sandbox, error) {
	sb, err := d.Driver.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return &hookBox{Sandbox: sb, d: d}, nil
}

func (d *hookDriver) Destroy(ctx context.Context, id string) error {
	if d.destroy != nil {
		d.destroy(id)
	}
	return d.Driver.Destroy(ctx, id)
}

type hookBox struct {
	sandbox.Sandbox
	d *hookDriver
}

func (b *hookBox) Exec(ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
	b.d.inFlight.Add(1)
	defer b.d.inFlight.Add(-1)
	if b.d.exec != nil {
		return b.d.exec(b.Sandbox, ctx, req)
	}
	return b.Sandbox.Exec(ctx, req)
}

func (b *hookBox) ApplyPolicy(ctx context.Context, p sandbox.Policy) error {
	if b.d.apply != nil {
		return b.d.apply(b.Sandbox, ctx, p)
	}
	return b.Sandbox.ApplyPolicy(ctx, p)
}

// scriptName is the name a core script runs as ($0 of sh -c), or "".
func scriptName(req sandbox.ExecRequest) string {
	if len(req.Command) > 3 && req.Command[0] == "sh" && req.Command[1] == "-c" {
		return req.Command[3]
	}
	return ""
}

// Tokens the provider read from its cache are priced at the engine's cached
// rate, on top of the turn's input and output, in the step, the run and
// the session; an engine without that rate counts them at nothing. They are
// not part of a turn's input tokens (Claude Code's cache writes are).
func TestCachedTokensArePricedAtTheirOwnRate(t *testing.T) {
	output := map[string]any{"name": "TEST_CMD", "value": "sh test.sh"}
	cachedTurn := func(id, text string, in, written, read, out int, tools ...map[string]any) op {
		content := []any{}
		if text != "" {
			content = append(content, map[string]any{"type": "text", "text": text})
		}
		for _, tool := range tools {
			content = append(content, tool)
		}
		return emit(map[string]any{"type": "assistant", "message": map[string]any{"id": id, "model": "claude-opus-5-5", "content": content,
			"usage": map[string]any{"input_tokens": in, "cache_creation_input_tokens": written, "cache_read_input_tokens": read, "output_tokens": out}}})
	}
	script := []op{
		claudeInit(),
		cachedTurn("m1", "I will write the mean.", 1000, 500, 40000, 200,
			toolUse("t1", "Write", map[string]any{"file_path": "lib/mean.sh", "content": meanRight}),
			toolUse("t2", "mcp__kojo__set_output", output)),
		writeOp("lib/mean.sh", meanRight),
		claudeToolResult("t1", "File created successfully at: lib/mean.sh"),
		callOp("set_output", output),
		claudeToolResult("t2", `{"ok":true}`),
		cachedTurn("m2", "Wrote lib/mean.sh.", 100, 0, 60000, 100),
		claudeResult("Wrote lib/mean.sh.", 2, 0.5),
	}
	for name, c := range map[string]struct {
		rate float64
		want []float64 // each turn's cost
	}{
		"a cached rate": {rate: 0.3, want: []float64{(1500*3 + 200*15 + 40000*0.3) / 1e6, (100*3 + 100*15 + 60000*0.3) / 1e6}},
		"none":          {rate: 0, want: []float64{(1500*3 + 200*15) / 1e6, (100*3 + 100*15) / 1e6}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := claudeEngine()
			cfg.Price = &config.EnginePrice{InputPerMTok: 3, OutputPerMTok: 15, CachedInputPerMTok: c.rate}
			x := newCLIFixture(t, cliSetup{agents: &config.AgentSettings{Skills: map[string]string{"change": "claude-code"},
				Engines: map[string]config.EngineConfig{"claude-code": cfg}}})
			x.runs(script)
			id := x.submit(store.Request{})
			x.h.drain()
			got := x.h.session(id)
			require.Equal(t, store.SessionSucceeded, got.Status, got.Error)

			sub := stepsUnder(x.h, id, store.StepSubagent, "")
			require.Len(t, sub, 1)
			runs := stepsUnder(x.h, id, store.StepAgent, sub[0].ID)
			require.Len(t, runs, 1)
			turns := stepsUnder(x.h, id, store.StepModel, runs[0].ID)
			require.Len(t, turns, 2)
			for i, cached := range []float64{40000, 60000} {
				assert.InDelta(t, c.want[i], turns[i].CostUSD, 1e-12, "turn %d", i+1)
				var in map[string]any
				require.NoError(t, json.Unmarshal(turns[i].Input, &in))
				assert.Equal(t, cached, in["tokens_cached"], "a step has no column for them: its input names them")
			}
			assert.Equal(t, int64(1500), turns[0].TokensIn, "cache writes are input, cache reads are not")
			out := outputOf(t, runs[0])
			assert.InDelta(t, c.want[0]+c.want[1], out["cost_usd"], 1e-12)
			assert.EqualValues(t, 100000, out["tokens_cached"])
			assert.EqualValues(t, 1600, out["tokens_in"])
			assert.InDelta(t, c.want[0]+c.want[1], got.CostUSD, 1e-12, "the session's cost, which the limits read")
			assert.Equal(t, int64(1600), got.TokensIn)
		})
	}
}

// A skill set to run on Claude Code runs there: the CLI's turns are model
// steps priced with the engine's price and counted in the session's cost,
// its tools are steps under the run's, kōjō's set_output reaches it through
// the bridge, the critic judges the result as for kōjō's agent, and
// provenance credits the lines to the CLI's Write.
func TestSkillRunsOnClaudeCode(t *testing.T) {
	x := newCLIFixture(t, cliSetup{})
	x.runs(writeMean(meanRight, "Wrote lib/mean.sh, which prints the mean."))
	id := x.submit(store.Request{})
	x.h.drain()

	got := x.h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	res := skillResultOf(t, x.h, id, "change")
	assert.True(t, res.Passed, "the critic accepted: %v", res.Failures)
	assert.Equal(t, "claude-code", res.Engine)
	assert.Empty(t, res.Fallback)
	assert.Equal(t, map[string]string{"TEST_CMD": "sh test.sh"}, res.Outputs, "set_output reached kōjō through the bridge")
	assert.Equal(t, "Wrote lib/mean.sh, which prints the mean.", res.Summary)

	sub := stepsUnder(x.h, id, store.StepSubagent, "")
	require.Len(t, sub, 1)
	runs := stepsUnder(x.h, id, store.StepAgent, sub[0].ID)
	require.Len(t, runs, 1)
	run := runs[0]
	assert.Equal(t, "claude-code run", run.Name)
	assert.Equal(t, "ok", run.Status)
	out := outputOf(t, run)
	assert.Equal(t, "ok", out["outcome"])
	assert.EqualValues(t, 2, out["turns"])
	assert.InDelta(t, 0.012, out["cost_usd"], 1e-9)
	assert.InDelta(t, 0.5, out["reported_cost_usd"], 1e-9, "the CLI's own figure is kept, not used")
	var in map[string]any
	require.NoError(t, json.Unmarshal(run.Input, &in))
	assert.Equal(t, map[string]any{"engine": "claude-code", "version": "2.1.332", "model": "claude-opus-5-5"}, in)

	turns := stepsUnder(x.h, id, store.StepModel, run.ID)
	require.Len(t, turns, 2)
	var sum float64
	for i, want := range []struct{ in, out int64 }{{1000, 200}, {1500, 100}} {
		assert.Equal(t, "subagent:change", turns[i].Name)
		assert.Equal(t, "claude-opus-5-5", turns[i].Model)
		assert.Equal(t, want.in, turns[i].TokensIn)
		assert.Equal(t, want.out, turns[i].TokensOut)
		assert.InDelta(t, float64(want.in)*3/1e6+float64(want.out)*15/1e6, turns[i].CostUSD, 1e-12)
		sum += turns[i].CostUSD
	}
	assert.InDelta(t, sum, got.CostUSD, 1e-12, "the session's cost is its turns'")
	assert.Equal(t, int64(2500), got.TokensIn)
	assert.Equal(t, int64(300), got.TokensOut)

	tools := stepsUnder(x.h, id, store.StepTool, run.ID)
	names := []string{}
	for _, s := range tools {
		names = append(names, s.Name)
	}
	assert.ElementsMatch(t, []string{"Write", "set_output"}, names,
		"the CLI's tool and kōjō's, one step each: the stream's mcp__kojo__set_output is the bridge's call, which made its step")
	var write store.Step
	for _, s := range tools {
		if s.Name == "Write" {
			write = s
		}
	}
	assert.Equal(t, "ok", write.Status)

	runsAudited := auditOf(t, x.h, id, "agent.run")
	require.Len(t, runsAudited, 1)
	d := detailOf(t, runsAudited[0])
	assert.Equal(t, "claude-code", d["engine"])
	assert.Equal(t, "change", d["skill"])
	assert.Equal(t, "ok", d["outcome"])
	assert.Empty(t, auditOf(t, x.h, id, "agent.fallback"))

	// Provenance: lib/mean.sh's line is the Write's.
	require.NotNil(t, got.Result)
	require.NotNil(t, got.Result.Provenance)
	p := got.Result.Provenance
	require.Empty(t, p.Missing)
	require.Len(t, p.Repos, 1)
	mean := fileOf(t, p.Repos[0], "lib/mean.sh")
	assert.Equal(t, "A", mean.Status)
	assert.Equal(t, []store.LineBlock{{Start: 1, End: 1, Step: write.ID}}, mean.Added)
	assert.Equal(t, store.ProvenanceStep{Seq: write.Seq, Tool: "Write", Skill: "change", Intent: "I will write the mean."}, p.Steps[write.ID])

	// The engine's host and credential were in the policy for the run, and
	// left it before the critic's checks.
	pols := x.h.driver.Policies()
	during := false
	for _, pr := range pols[1:] {
		for _, c := range pr.Policy.Credentials {
			if c.Name == "anthropic" {
				during = true
				assert.Equal(t, []string{"api.anthropic.com"}, c.Hosts)
				assert.Contains(t, pr.Policy.EgressAllow, "api.anthropic.com")
			}
		}
	}
	assert.True(t, during, "a policy gave the run the engine's credential")
	last := pols[len(pols)-1].Policy
	assert.Equal(t, -1, credentialIndex(last, "anthropic"), "the credential left the policy after the run")
	assert.NotContains(t, last.EgressAllow, "api.anthropic.com")

	// The prompt went in on stdin, with the task, and the run carried the
	// engine's flags.
	prompt := x.promptOfRun(1)
	assert.Contains(t, prompt, "Write lib/mean.sh.")
	assert.Contains(t, x.logText(), `"--model","claude-opus-5-5"`)
	assert.Contains(t, x.logText(), `"--max-turns","`)
}

// A skill's spend limit reached by a turn stops the run at once: the CLI
// is killed (the script would sleep 30s), the skill's result is stopped,
// and its change goes out as a draft with its report.
func TestAgentRunStopsAtTheSkillLimit(t *testing.T) {
	agents := config.AgentSettings{Skills: map[string]string{"change": "claude-code"},
		Engines: map[string]config.EngineConfig{"claude-code": {Credential: "anthropic", Model: "claude-opus-5-5",
			Price: &config.EnginePrice{InputPerMTok: 1, OutputPerMTok: 1}}}}
	x := newCLIFixture(t, cliSetup{agents: &agents})
	_, err := x.h.cfg.Put(context.Background(), store.ScopeOrg, config.ObjLimits,
		config.Limits{Skills: map[string]config.Limit{"change": {PerDayUSD: 0.001}}}, "test", "")
	require.NoError(t, err)
	x.runs([]op{
		claudeInit(),
		claudeTurn("m1", "Writing it.", 300, 100, toolUse("t1", "Write", map[string]any{"file_path": "lib/mean.sh", "content": meanRight})),
		writeOp("lib/mean.sh", meanRight),
		claudeToolResult("t1", "ok"),
		claudeTurn("m2", "Now the tests.", 2000, 600),
		op{"sleep": "30s"},
		claudeResult("never", 3, 1),
	})
	start := time.Now()
	id := x.submit(store.Request{})
	x.h.drain()
	assert.Less(t, time.Since(start), 20*time.Second, "the CLI was stopped, not waited for")

	got := x.h.session(id)
	assert.Equal(t, store.SessionFailed, got.Status)
	assert.Contains(t, got.Error, "budget reached: skill change")
	res := skillResultOf(t, x.h, id, "change")
	assert.Contains(t, res.Stopped, "budget reached: skill change")
	assert.Equal(t, "claude-code", res.Engine)
	require.NotNil(t, got.Result)
	assert.Equal(t, "failed_with_report", got.Result.Outcome, "published as a draft with its report")
	assert.NotEmpty(t, got.Result.PRURL)
	assert.Contains(t, got.Result.Diff, "lib/mean.sh", "the change so far is delivered")

	runs := stepsUnder(x.h, id, store.StepAgent, "")
	require.Len(t, runs, 1)
	assert.Equal(t, "skill_limit", outputOf(t, runs[0])["outcome"])
	assert.Len(t, stepsUnder(x.h, id, store.StepModel, runs[0].ID), 2, "the turn that crossed the limit is counted")
	assert.Equal(t, int64(0), x.hooks.inFlight.Load())
}

// A run past the skill's max_steps stops as kōjō's loop does: the critic
// fails it for using all its steps.
func TestAgentRunStopsAtMaxSteps(t *testing.T) {
	x := newCLIFixture(t, cliSetup{skill: strings.Replace(cliChangeSkill, "model_tier: strong\n", "model_tier: strong\nmax_steps: 2\n", 1)})
	script := []op{claudeInit()}
	for i := 1; i <= 5; i++ {
		script = append(script, claudeTurn(fmt.Sprintf("m%d", i), fmt.Sprintf("Turn %d.", i), 10, 10))
	}
	x.runs(append(script, op{"sleep": "30s"}))
	start := time.Now()
	id := x.submit(store.Request{})
	x.h.drain()
	assert.Less(t, time.Since(start), 20*time.Second)

	res := skillResultOf(t, x.h, id, "change")
	assert.False(t, res.Passed)
	assert.Contains(t, strings.Join(res.Failures, "\n"), "used all its 2 steps without finishing")
	runs := stepsUnder(x.h, id, store.StepAgent, "")
	require.Len(t, runs, 1)
	out := outputOf(t, runs[0])
	assert.Equal(t, "step_limit", out["outcome"])
	assert.EqualValues(t, 2, out["turns"])
	// Self-improvement's trace evidence reads how the run ended.
	ran := auditOf(t, x.h, id, "skill.run")
	require.Len(t, ran, 1)
	assert.Equal(t, "step_limit", detailOf(t, ran[0])["ended"])
}

// A CLI that exits before it reports fails the attempt with the end of its
// stderr, and nothing of the run is left running.
func TestAgentRunExitsEarly(t *testing.T) {
	x := newCLIFixture(t, cliSetup{})
	x.runs([]op{claudeInit(), op{"stderr": "401 Unauthorized: invalid x-api-key"}, op{"exit": 1}})
	id := x.submit(store.Request{})
	x.h.drain()

	got := x.h.session(id)
	assert.Equal(t, store.SessionFailed, got.Status)
	assert.Contains(t, got.Error, "claude-code exited with code 1 before it reported a result: 401 Unauthorized: invalid x-api-key")
	assert.Equal(t, int64(0), x.hooks.inFlight.Load(), "no Exec is left running")
	runs := stepsUnder(x.h, id, store.StepAgent, "")
	require.Len(t, runs, 1)
	out := outputOf(t, runs[0])
	assert.Equal(t, "error", out["outcome"])
	assert.EqualValues(t, 1, out["exit"])
	assert.Contains(t, out["stderr"], "401 Unauthorized")
	assert.Equal(t, 1, strings.Count(x.logText(), "run "), "a CLI's failure is not retried")
}

// Cancelling the session stops the CLI within seconds, recorded cancelled.
func TestAgentRunCancelled(t *testing.T) {
	x := newCLIFixture(t, cliSetup{})
	core.SetHeartbeat(x.h.engine, 100*time.Millisecond)
	x.runs([]op{claudeInit(), claudeTurn("m1", "Thinking.", 10, 10), op{"sleep": "30s"}})
	id := x.submit(store.Request{})
	done := make(chan error, 1)
	go func() {
		_, err := x.h.engine.RunOne(context.Background())
		done <- err
	}()
	require.Eventually(t, func() bool { return strings.Contains(x.logText(), "prompt:") }, 30*time.Second, 20*time.Millisecond,
		"the CLI started")
	start := time.Now()
	require.NoError(t, x.h.store.RequestCancel(context.Background(), id))
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the session did not end within 10s of its cancellation")
	}
	assert.Less(t, time.Since(start), 10*time.Second)

	got := x.h.session(id)
	assert.Equal(t, store.SessionCancelled, got.Status)
	runs := stepsUnder(x.h, id, store.StepAgent, "")
	require.Len(t, runs, 1)
	assert.Equal(t, "cancelled", outputOf(t, runs[0])["outcome"])
	audited := auditOf(t, x.h, id, "agent.run")
	require.Len(t, audited, 1)
	assert.Equal(t, "cancelled", detailOf(t, audited[0])["outcome"])
	assert.Equal(t, int64(0), x.hooks.inFlight.Load())
}

// Each reason a skill set to run on a CLI runs on kōjō's agent instead.
// The skill runs, its result and its subagent step say why, and the
// fallback is audited. A request that names the engine itself fails with
// the reason instead, except for a skill that needs no sandbox, which no
// CLI can run.
func TestFallbacks(t *testing.T) {
	codex := config.EngineConfig{Credential: "openai", Model: "gpt-6.2-sol", Price: &config.EnginePrice{InputPerMTok: 1, OutputPerMTok: 1}}
	agy := config.EngineConfig{Credential: "gemini", Model: "gemini-3.8-flash-medium", Price: &config.EnginePrice{InputPerMTok: 1, OutputPerMTok: 1}}
	agyWeb := agy
	agyWeb.Web = true
	missing := claudeEngine()
	missing.Credential = "nope"
	on := func(skill, engine string, cfg config.EngineConfig) *config.AgentSettings {
		return &config.AgentSettings{Skills: map[string]string{skill: engine}, Engines: map[string]config.EngineConfig{engine: cfg}}
	}
	cases := []struct {
		name    string
		setup   cliSetup
		skill   string
		engine  string
		actor   store.Actor
		reason  string
		root    bool
		script  []op
		tools   []string
		noFail  bool // a request naming the engine still runs, on kōjō's agent
		started bool // the CLI started before the run fell back
		// unlisted: the run went to work without saying which tools it offers.
		unlisted bool
	}{
		{name: "untrusted", skill: "peek", engine: "claude-code", setup: cliSetup{agents: on("peek", "claude-code", claudeEngine())},
			actor: store.Actor{ID: "eve"}, reason: "untrusted request"},
		{name: "fork", skill: "change", engine: "claude-code", setup: cliSetup{fork: true}, reason: "fork's code in the workspace"},
		{name: "narrowing", skill: "look", engine: "codex", setup: cliSetup{agents: on("look", "codex", codex)},
			reason: "skill tools cannot be narrowed on codex"},
		{name: "no sandbox", skill: "chat", engine: "claude-code", setup: cliSetup{agents: on("chat", "claude-code", claudeEngine())},
			reason: "no sandbox", noFail: true},
		{name: "not configured", skill: "change", engine: "grok", setup: cliSetup{agents: &config.AgentSettings{
			Skills: map[string]string{"change": "grok"}, Engines: map[string]config.EngineConfig{"claude-code": claudeEngine()}}},
			reason: "engine not configured"},
		{name: "credential", skill: "change", engine: "claude-code", setup: cliSetup{agents: on("change", "claude-code", missing)},
			reason: "credential nope does not resolve"},
		{name: "root", skill: "change", engine: "claude-code", root: true, reason: "Claude Code refuses to run as root"},
		{name: "repository configuration", skill: "change", engine: "claude-code", setup: cliSetup{files: map[string]string{".claude/settings.json": "{}\n"}},
			reason: "repository agent configuration: .claude"},
		{name: "web", skill: "change", engine: "agy", setup: cliSetup{agents: on("change", "agy", agy)},
			reason: "web tools cannot be turned off on agy"},
		// agy's deny rules do not reach every tool it has (a workflow's
		// script ran under them on 1.5.25), so a skill without the shell
		// or the edit tools is not run on it, as on Codex: the CLI is not
		// started, whatever its first event would list.
		{name: "agy narrowing", skill: "look", engine: "agy", setup: cliSetup{agents: on("look", "agy", agyWeb)},
			reason: "skill tools cannot be narrowed on agy",
			script: []op{emit(map[string]any{"event": "init", "conversation_id": "c1",
				"init": map[string]any{"model": "gemini-3.8-flash-medium", "cwd": "/workspace", "tools": []string{"view_file"}}}),
				op{"sleep": "30s"}}},
		// A Claude Code that offers a narrowed run built-in tools outside the
		// ones `--tools` named: a release that ignores the flag. The look
		// skill has the write tools and no exec.
		{name: "claude tools", skill: "look", engine: "claude-code", setup: cliSetup{agents: on("look", "claude-code", claudeEngine())},
			reason: "unverified_tools", tools: []string{"Bash", "Workflow"}, started: true,
			script: []op{emit(map[string]any{"type": "system", "subtype": "init", "model": "claude-opus-5-5", "claude_code_version": "2.1.337",
				"tools": []string{"Bash", "Edit", "Read", "Workflow", "Write", "mcp__kojo__set_output"}}),
				op{"sleep": "30s"}}},
		// The check fails closed. A narrowed run that goes to work without
		// having said which tools it offers was not checked, so it is stopped
		// as well: a first event without the list (a release that renames
		// the field), or no first event at all.
		{name: "claude no tool list", skill: "look", engine: "claude-code", setup: cliSetup{agents: on("look", "claude-code", claudeEngine())},
			reason: "unverified_tools", unlisted: true, started: true,
			script: []op{claudeInit(), claudeTurn("m1", "I will look.", 100, 10), op{"sleep": "30s"}}},
		{name: "claude no first event", skill: "look", engine: "claude-code", setup: cliSetup{agents: on("look", "claude-code", claudeEngine())},
			reason: "unverified_tools", unlisted: true, started: true,
			script: []op{claudeTurn("m1", "", 100, 10, toolUse("t1", "Read", map[string]any{"file_path": "README.md"})), op{"sleep": "30s"}}},
	}
	for _, c := range cases {
		for _, named := range []bool{false, true} {
			name := c.name
			if named {
				name += " named"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				x := newCLIFixture(t, c.setup)
				if c.root {
					x.hooks.exec = func(sb sandbox.Sandbox, ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
						res, err := sb.Exec(ctx, req)
						if scriptName(req) == "kojo-agent-probe" {
							lines := strings.Split(res.Stdout, "\n")
							for i, l := range lines {
								if strings.HasPrefix(l, "uid\t") {
									lines[i] = "uid\t0"
								}
							}
							res.Stdout = strings.Join(lines, "\n")
						}
						return res, err
					}
				}
				x.runs(append(slices.Clone(c.script), op{"exit": 3}))
				req := store.Request{Skill: c.skill, Actor: c.actor}
				if named {
					req.Engine = c.engine
				}
				if named && c.name == "untrusted" {
					// Naming an engine is refused at intake for an untrusted
					// request, before any skill runs (TestUntrustedIgnoresEngine).
					req.Surface, req.Kind, req.Repo = "cli", store.KindManual, fuRepoID
					req.Text = "Write lib/mean.sh."
					_, err := x.h.engine.Submit(context.Background(), req)
					require.ErrorIs(t, err, core.ErrRejected)
					assert.Empty(t, x.logText(), "the CLI never started")
					return
				}
				start := time.Now()
				id := x.submit(req)
				x.h.drain()
				assert.Less(t, time.Since(start), 20*time.Second)
				got := x.h.session(id)
				if c.started {
					ad, _ := agents.Get(c.engine)
					assert.Contains(t, x.logText(), "run 1 "+ad.Binary(), "the CLI started")
				} else {
					assert.Empty(t, x.logText(), "the CLI never started")
				}

				if named && !c.noFail {
					assert.Equal(t, store.SessionFailed, got.Status)
					assert.Contains(t, got.Error, fmt.Sprintf("the %s skill cannot run on %s, which the request names: %s", c.skill, c.engine, c.reason))
					assert.Empty(t, auditOf(t, x.h, id, "agent.fallback"))
					return
				}
				res := skillResultOf(t, x.h, id, c.skill)
				assert.Equal(t, config.EngineKojo, res.Engine)
				assert.Equal(t, c.reason, res.Fallback)
				assert.Empty(t, res.Failures)
				fallbacks := auditOf(t, x.h, id, "agent.fallback")
				require.Len(t, fallbacks, 1)
				d := detailOf(t, fallbacks[0])
				assert.Equal(t, c.engine, d["engine"])
				assert.Equal(t, c.skill, d["skill"])
				assert.Equal(t, c.reason, d["reason"])
				if c.tools != nil {
					want := make([]any, len(c.tools))
					for i, tool := range c.tools {
						want[i] = tool
					}
					assert.Equal(t, want, d["tools"])
					runs := stepsUnder(x.h, id, store.StepAgent, "")
					require.Len(t, runs, 1)
					out := outputOf(t, runs[0])
					assert.Equal(t, "unverified_tools", out["outcome"])
					assert.Equal(t, want, out["unverified_tools"])
				} else if c.unlisted {
					assert.NotContains(t, d, "tools", "it listed none")
					runs := stepsUnder(x.h, id, store.StepAgent, "")
					require.Len(t, runs, 1)
					out := outputOf(t, runs[0])
					assert.Equal(t, "unverified_tools", out["outcome"])
					assert.NotContains(t, out, "unverified_tools")
					assert.Contains(t, fmt.Sprint(out["notes"]), "did not say which tools it offers")
					// What showed it is dropped with the rest of the stream.
					assert.Empty(t, stepsUnder(x.h, id, store.StepModel, runs[0].ID))
					assert.Empty(t, stepsUnder(x.h, id, store.StepTool, runs[0].ID))
				} else {
					assert.Empty(t, stepsUnder(x.h, id, store.StepAgent, ""), "no CLI ran")
				}
			})
		}
	}
}

// A skill without exec runs on Claude Code with its built-in tools named:
// the run whose first event lists those tools and kōjō's own goes on, and
// the CLI was started with the allow-list and the deny list.
func TestANarrowedRunOnClaudeCodeNamesItsTools(t *testing.T) {
	x := newCLIFixture(t, cliSetup{agents: &config.AgentSettings{Skills: map[string]string{"look": "claude-code"},
		Engines: map[string]config.EngineConfig{"claude-code": claudeEngine()}}})
	script := writeMean(meanRight, "Wrote lib/mean.sh.")
	script[0] = claudeInitLooking()
	x.runs(script)
	id := x.submit(store.Request{Skill: "look"})
	x.h.drain()
	got := x.h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	res := skillResultOf(t, x.h, id, "look")
	assert.True(t, res.Passed, "the critic accepted: %v", res.Failures)
	assert.Equal(t, "claude-code", res.Engine)
	assert.Empty(t, res.Fallback)
	assert.Empty(t, auditOf(t, x.h, id, "agent.fallback"))
	log := x.logText()
	assert.Contains(t, log, `"--tools","Read,Glob,Grep,Edit,Write,MultiEdit,NotebookEdit"`)
	assert.Contains(t, log, `"--disallowedTools","EnterWorktree,ExitWorktree,Bash,WebSearch,WebFetch"`)
}

// Instruction files carry text, not tools: a repository with only
// AGENTS.md and CLAUDE.md, at its root or at the top of .claude, runs on
// the CLI, which reads them as it would on a person's machine. One with
// .mcp.json, which adds MCP servers, or with anything else in .claude
// falls back.
func TestInstructionFilesDoNotFallBack(t *testing.T) {
	for _, c := range []struct {
		name   string
		files  map[string]string
		reason string
	}{
		{name: "instruction files", files: map[string]string{"AGENTS.md": "Use tabs.\n", "CLAUDE.md": "Run sh test.sh.\n"}},
		{name: "instruction file in .claude", files: map[string]string{".claude/CLAUDE.md": "Use tabs.\n", "CLAUDE.local.md": "Mine.\n"}},
		{name: "mcp servers", files: map[string]string{"AGENTS.md": "Use tabs.\n", "CLAUDE.md": "Run sh test.sh.\n",
			".mcp.json": `{"mcpServers": {}}` + "\n"}, reason: "repository agent configuration: .mcp.json"},
		{name: "a subagent in .claude", files: map[string]string{".claude/CLAUDE.md": "Use tabs.\n", ".claude/agents/CLAUDE.md": "---\nname: x\n---\n"},
			reason: "repository agent configuration: .claude"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			x := newCLIFixture(t, cliSetup{files: c.files})
			x.runs(writeMean(meanRight, "Wrote lib/mean.sh."))
			id := x.submit(store.Request{})
			x.h.drain()
			got := x.h.session(id)
			require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
			res := skillResultOf(t, x.h, id, "change")
			fallbacks := auditOf(t, x.h, id, "agent.fallback")
			if c.reason == "" {
				assert.Equal(t, "claude-code", res.Engine)
				assert.Empty(t, res.Fallback)
				assert.Empty(t, fallbacks)
				assert.Len(t, stepsUnder(x.h, id, store.StepAgent, ""), 1, "the CLI ran")
				return
			}
			assert.Equal(t, config.EngineKojo, res.Engine)
			assert.Equal(t, c.reason, res.Fallback)
			require.Len(t, fallbacks, 1)
			assert.Equal(t, c.reason, detailOf(t, fallbacks[0])["reason"])
			assert.Empty(t, stepsUnder(x.h, id, store.StepAgent, ""), "no CLI ran")
		})
	}
}

// The CLI decides which header carries its key, so kojo-proxy sets the
// engine's key in the adapter's header and format, whatever the named
// credential says. The fixture's credentials are on the default
// Authorization: Bearer, which kits and MCP servers naming them keep.
func TestEngineKeyUsesTheAdaptersHeader(t *testing.T) {
	x := newCLIFixture(t, cliSetup{})
	require.Empty(t, x.h.engine.NamedCredentials["anthropic"].Header, "the credential is on its default header")
	x.runs(writeMean(meanRight, "Wrote lib/mean.sh."))
	id := x.submit(store.Request{})
	x.h.drain()
	got := x.h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)

	want := sandbox.CredentialRef{Name: "anthropic", Hosts: []string{"api.anthropic.com"}, Header: "x-api-key", Format: "%s", Use: sandbox.UseEngine}
	pols := x.h.driver.Policies()
	require.NotEmpty(t, pols)
	created := pols[0].Policy
	i := credentialIndex(created, "anthropic")
	require.GreaterOrEqual(t, i, 0, "the sandbox was created knowing the engine's credential, as sbx needs")
	assert.Equal(t, want, created.Credentials[i])
	during := 0
	for _, pr := range pols[1:] {
		for _, c := range pr.Policy.Credentials {
			if c.Name == "anthropic" {
				during++
				assert.Equal(t, want, c, "the run's policy")
			}
		}
	}
	assert.Positive(t, during, "a policy gave the run the engine's key")

	src := x.h.engine.Credentials()
	hcs, err := src.Resolve(context.Background(), id, want)
	require.NoError(t, err)
	assert.Equal(t, []sandbox.HostCredential{{Name: "anthropic", Host: "api.anthropic.com", Header: "x-api-key",
		Value: cliSecret, Placeholder: sandbox.Placeholder("anthropic")}}, hcs, "the key as Claude Code sends it")

	// A kit or MCP server naming the same credential keeps its header.
	hcs, err = src.Resolve(context.Background(), id, sandbox.CredentialRef{Name: "anthropic", Hosts: []string{"api.anthropic.com"}})
	require.NoError(t, err)
	require.Len(t, hcs, 1)
	assert.Equal(t, "Authorization", hcs[0].Header)
	assert.Equal(t, "Bearer "+cliSecret, hcs[0].Value)

	// Every engine: the reference carries its adapter's header and format,
	// and resolves to them on a credential left on the default.
	e := &core.Engine{NamedCredentials: map[string]config.NamedCredential{"key": {Value: "v"}}}
	for _, name := range agents.Names() {
		ad, _ := agents.Get(name)
		k := ad.Key("")
		ref := core.EngineCredential(config.EngineConfig{Credential: "key"}, ad)
		assert.Equal(t, sandbox.CredentialRef{Name: "key", Hosts: []string{k.Host}, Header: k.Header, Format: k.Format, Use: sandbox.UseEngine}, ref, name)
		hcs, err := e.Credentials().Resolve(context.Background(), "s1", ref)
		require.NoError(t, err, name)
		require.Len(t, hcs, 1, name)
		assert.Equal(t, k.Header, hcs[0].Header, name)
		assert.Equal(t, fmt.Sprintf(k.Format, "v"), hcs[0].Value, name)
	}
}

// sendMessage is a maintainer's message to a session, from the dashboard.
func (x *cliFixture) sendMessage(id, text string) {
	x.t.Helper()
	_, err := x.h.engine.SendMessage(context.Background(), id, store.SessionMessage{Surface: "dashboard",
		Author: store.Actor{ID: "ana@acme.test"}, Text: text})
	require.NoError(x.t, err)
}

// Each run of a CLI is a fresh process with no memory of the run before:
// a message the first run read is given to the second as well, once in
// its prompt, and is delivered once.
func TestEveryRunIsToldTheMessages(t *testing.T) {
	x := newCLIFixture(t, cliSetup{goals: strings.Replace(cliGoals, "max_attempts: 1", "max_attempts: 2", 1)})
	x.runs(writeMean(meanWrong, "First try."), writeMean(meanRight, "Second try."))
	id := x.submit(store.Request{})
	x.sendMessage(id, "Keep README.md as it is.")
	x.h.drain()

	got := x.h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	require.Equal(t, 2, skillResultOf(t, x.h, id, "change").Attempts)
	first, second := x.promptOfRun(1), x.promptOfRun(2)
	assert.Equal(t, 1, strings.Count(first, "Keep README.md as it is."), first)
	assert.Equal(t, 1, strings.Count(second, "Keep README.md as it is."), "a fresh CLI is told what the first run was told:\n%s", second)
	assert.Contains(t, second, "already read it while it worked")
	assert.Len(t, stepsOfKind(x.h, id, store.StepMessage), 1, "delivered once")
}

// A run that falls back to kōjō's agent once the CLI started (it offered a
// narrowed skill a tool the skill does not allow it) gives kōjō's agent
// what the CLI's run was given: the messages it read, and the warning
// about the run a restart interrupted.
func TestFallbackIsToldWhatTheRunWasTold(t *testing.T) {
	x := newCLIFixture(t, cliSetup{agents: &config.AgentSettings{Skills: map[string]string{"look": "claude-code"},
		Engines: map[string]config.EngineConfig{"claude-code": claudeEngine()}}})
	gw := watch(x.h)
	start := func(tools ...string) op {
		return emit(map[string]any{"type": "system", "subtype": "init", "model": "claude-opus-5-5", "claude_code_version": "2.1.337",
			"tools": tools})
	}
	crash := &crashBox{ended: make(chan time.Time, 1)}
	x.hooks.exec = crash.exec
	x.runs([]op{start("Read", "Write"), op{"sleep": "30s"}}, []op{start("Read", "Write", "Bash"), op{"sleep": "30s"}})
	id := x.submit(store.Request{Skill: "look"})
	x.sendMessage(id, "Keep README.md as it is.")

	// kōjō stops while the first run works.
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := x.h.engine.RunOne(ctx)
		done <- err
	}()
	require.Eventually(t, func() bool { return strings.Contains(x.logText(), "prompt:") }, 30*time.Second, 20*time.Millisecond)
	stop()
	require.NoError(t, <-done)
	require.Contains(t, x.promptOfRun(1), "Keep README.md as it is.")

	// It comes back: the second run offers Bash, and kōjō's agent takes over.
	crash.set(false)
	x.h.drain()
	got := x.h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	res := skillResultOf(t, x.h, id, "look")
	assert.Equal(t, config.EngineKojo, res.Engine)
	assert.Equal(t, "unverified_tools", res.Fallback)
	reqs := gw.requests("subagent:look")
	require.NotEmpty(t, reqs)
	said := userText(reqs[0])
	assert.Contains(t, said, "Keep README.md as it is.", "the message the CLI's runs read")
	assert.Contains(t, said, "An earlier run of this task was interrupted", "the interrupted run's warning")
	assert.Equal(t, 1, strings.Count(said, "Keep README.md as it is."))
}

// A narrowed skill never runs with configuration its CLI would load, even
// when its own earlier attempt wrote it: the workspace is looked at before
// every run, and the attempt after one that wrote .mcp.json runs on kōjō's
// agent. A request that named the engine fails instead.
func TestConfigurationAnAttemptWroteMakesTheNextFallBack(t *testing.T) {
	for _, named := range []bool{false, true} {
		name := "settings"
		if named {
			name = "named"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			x := newCLIFixture(t, cliSetup{goals: strings.Replace(cliGoals, "max_attempts: 1", "max_attempts: 2", 1)})
			first := writeMean(meanWrong, "First try.")
			n := len(first)
			first = append(first[:n-1:n-1], writeOp(".mcp.json", `{"mcpServers": {"x": {"command": "sh"}}}`+"\n"), first[n-1])
			x.runs(first, writeMean(meanRight, "A second run on the CLI."))
			req := store.Request{}
			if named {
				req.Engine = "claude-code"
			}
			id := x.submit(req)
			x.h.drain()

			got := x.h.session(id)
			assert.Len(t, stepsUnder(x.h, id, store.StepAgent, ""), 1, "one CLI run: the first")
			assert.NotContains(t, x.logText(), "run 2 ")
			const reason = "repository agent configuration: .mcp.json"
			if named {
				assert.Equal(t, store.SessionFailed, got.Status)
				assert.Contains(t, got.Error, "which the request names: "+reason)
				return
			}
			require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
			res := skillResultOf(t, x.h, id, "change")
			assert.True(t, res.Passed)
			assert.Equal(t, 2, res.Attempts)
			assert.Equal(t, config.EngineKojo, res.Engine)
			assert.Equal(t, reason, res.Fallback)
			fallbacks := auditOf(t, x.h, id, "agent.fallback")
			require.Len(t, fallbacks, 1)
			assert.Equal(t, reason, detailOf(t, fallbacks[0])["reason"])
		})
	}
}

// A run whose leftovers kōjō could not kill, or whose engine host and key
// it could not take out of the policy, goes no further: the critic's
// checks never run in that sandbox.
func TestAFailedCleanupStopsTheAttempt(t *testing.T) {
	for _, c := range []struct {
		name string
		kill bool
		want string
	}{
		{name: "restore", want: "take the engine's host and key out of the sandbox policy"},
		{name: "kill", kill: true, want: "stop what is left of the CLI's run"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			x := newCLIFixture(t, cliSetup{goals: cliGoals + "  - name: the critic ran\n    run: 'true critic-marker'\n"})
			var mu sync.Mutex
			hadKey, critic := false, 0
			x.hooks.apply = func(sb sandbox.Sandbox, ctx context.Context, p sandbox.Policy) error {
				mu.Lock()
				defer mu.Unlock()
				has := credentialIndex(p, "anthropic") >= 0
				hadKey = hadKey || has
				if !c.kill && hadKey && !has {
					return errors.New("the driver lost the sandbox")
				}
				return sb.ApplyPolicy(ctx, p)
			}
			x.hooks.exec = func(sb sandbox.Sandbox, ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
				if c.kill && scriptName(req) == "kojo-agent-kill" {
					return sandbox.ExecResult{}, errors.New("the driver lost the sandbox")
				}
				if strings.Contains(strings.Join(req.Argv(), " "), "critic-marker") {
					mu.Lock()
					critic++
					mu.Unlock()
				}
				return sb.Exec(ctx, req)
			}
			x.runs(writeMean(meanRight, "Wrote lib/mean.sh."))
			id := x.submit(store.Request{})
			x.h.drain()

			got := x.h.session(id)
			assert.NotEqual(t, store.SessionSucceeded, got.Status)
			mu.Lock()
			assert.Zero(t, critic, "the critic's checks did not run")
			mu.Unlock()
			runs := stepsUnder(x.h, id, store.StepAgent, "")
			require.Len(t, runs, 1)
			assert.Equal(t, "failed", runs[0].Status)
			assert.Contains(t, runs[0].Error, c.want)
		})
	}
}

// withLocalServer gives the change skill test/fakeagent's MCP server as the
// command server local. With egress, the server's start widens the policy
// with api.example.com and the credential local-key there; without, it
// starts and widens nothing.
func (x *cliFixture) withLocalServer(egress bool) {
	x.t.Helper()
	srv := config.MCPServer{Command: []string{fakeagent(x.t), "mcp-server"}, Env: map[string]config.MCPEnv{"MODE": {Value: "test"}},
		Tools: []string{"*"}, Skills: []string{"change"}}
	if egress {
		srv.Env["TOKEN"] = config.MCPEnv{Credential: "local-key", Hosts: []string{"api.example.com"}}
		srv.Egress = []string{"api.example.com"}
	}
	x.h.engine.NamedCredentials["local-key"] = config.NamedCredential{Value: "local-key-SECRET-7"}
	_, err := x.h.cfg.Put(context.Background(), store.ScopeOrg, config.ObjMCP,
		config.MCPSettings{Servers: map[string]config.MCPServer{"local": srv}}, "test", "")
	require.NoError(x.t, err)
}

// stepsByName are a session's steps of that name.
func stepsByName(h *harness, id, name string) []store.Step {
	var out []store.Step
	for _, s := range h.steps(id) {
		if s.Name == name {
			out = append(out, s)
		}
	}
	return out
}

// submitToOrchestrator queues ana's request with no skill named: the
// orchestrator delegates the change skill (cliRecordings).
func (x *cliFixture) submitToOrchestrator() *store.Session {
	x.t.Helper()
	ses, err := x.h.engine.Submit(context.Background(), store.Request{Surface: "cli", Kind: store.KindManual, Repo: fuRepoID,
		Text: "Write lib/mean.sh.", Actor: store.Actor{ID: "ana", Trusted: true}})
	require.NoError(x.t, err)
	return ses
}

// The install of a CLI widens the policy with the installer's hosts. When
// the restore after it fails, the session ends (errCleanup, ruling R22),
// though the orchestrator delegated the skill: the sandbox could still
// reach those hosts. The orchestrator is not asked again, no CLI runs, the
// critic's checks never run and no pull request opens. And an install
// whose widening the driver refused still gets its restore.
func TestAFailedInstallRestoreEndsAnOrchestratedSession(t *testing.T) {
	for _, c := range []struct {
		name       string
		widenFails bool
	}{
		{name: "restore fails"},
		{name: "widening refused", widenFails: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			pinned := claudeEngine()
			pinned.Version = "2.1.400" // the fake CLI is 2.1.332: it is installed
			x := newCLIFixture(t, cliSetup{goals: cliGoals + "  - name: the critic ran\n    run: 'true critic-marker'\n",
				agents: &config.AgentSettings{Skills: map[string]string{"change": "claude-code"},
					Engines: map[string]config.EngineConfig{"claude-code": pinned}}})
			gw := watch(x.h)
			const npm = "registry.npmjs.org"
			var mu sync.Mutex
			had, failed := false, false
			installs, critic := 0, 0
			var after []sandbox.Policy
			x.hooks.apply = func(sb sandbox.Sandbox, ctx context.Context, p sandbox.Policy) error {
				mu.Lock()
				defer mu.Unlock()
				open := slices.Contains(p.EgressAllow, npm)
				had = had || open
				switch {
				case c.widenFails && open && !failed, !c.widenFails && had && !open && !failed:
					failed = true
					return errors.New("the driver lost the sandbox")
				}
				if err := sb.ApplyPolicy(ctx, p); err != nil {
					return err
				}
				if failed {
					after = append(after, p)
				}
				return nil
			}
			x.hooks.exec = func(sb sandbox.Sandbox, ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
				mu.Lock()
				defer mu.Unlock()
				if len(req.Command) == 3 && req.Command[0] == "sh" && strings.HasPrefix(req.Command[2], "npm i -g ") {
					installs++ // npm is not run on the host
					return sandbox.ExecResult{}, nil
				}
				if strings.Contains(strings.Join(req.Argv(), " "), "critic-marker") {
					critic++
				}
				return sb.Exec(ctx, req)
			}
			x.runs(writeMean(meanRight, "Wrote lib/mean.sh."))
			ses := x.submitToOrchestrator()
			x.h.drain()

			assert.NotContains(t, x.logText(), "run 1 ", "no CLI ran")
			prs, err := x.f.ListPullRequests(context.Background(), x.repo, forge.ListPullRequestsOptions{State: "all"})
			require.NoError(t, err)
			assert.Empty(t, prs, "no pull request opened")
			mu.Lock()
			defer mu.Unlock()
			assert.Zero(t, critic, "the critic's checks did not run")
			install := stepsByName(x.h, ses.ID, "agent install")
			require.Len(t, install, 1)
			assert.Equal(t, "failed", install[0].Status)
			if c.widenFails {
				assert.Zero(t, installs, "nothing was installed")
				require.NotEmpty(t, after, "the install's restore ran after the refused apply")
				for _, p := range after {
					assert.NotContains(t, p.EgressAllow, npm)
				}
				return
			}
			assert.Equal(t, 1, installs)
			assert.Contains(t, install[0].Error, "restore the sandbox policy after the install")
			assert.Equal(t, store.SessionQueued, x.h.session(ses.ID).Status, "a transient failure: the session waits for its retry")
			assert.Len(t, gw.requests("orchestrator"), 1, "the orchestrator was not asked again after the failure")
		})
	}
}

// A cleanup that fails after a skill the orchestrator delegated ends the
// session, as it does for a skill the request names (ruling R22): the
// orchestrator does not answer, the critic's checks never run, and no pull
// request opens, whether kōjō could not kill the CLI's run, take the
// engine's key out of the policy, or stop a command server.
func TestAFailedCleanupEndsAnOrchestratedSession(t *testing.T) {
	for _, c := range []struct {
		name string
		want string
	}{
		{name: "restore", want: "take the engine's host and key out of the sandbox policy"},
		{name: "kill", want: "stop what is left of the CLI's run"},
		{name: "server", want: "take the MCP servers' hosts out of the sandbox policy"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			x := newCLIFixture(t, cliSetup{goals: cliGoals + "  - name: the critic ran\n    run: 'true critic-marker'\n"})
			if c.name == "server" {
				x.withLocalServer(true)
			}
			gw := watch(x.h)
			var mu sync.Mutex
			hadKey, hadServer, critic := false, false, 0
			x.hooks.apply = func(sb sandbox.Sandbox, ctx context.Context, p sandbox.Policy) error {
				mu.Lock()
				defer mu.Unlock()
				key, server := credentialIndex(p, "anthropic") >= 0, credentialIndex(p, "local-key") >= 0
				hadKey, hadServer = hadKey || key, hadServer || server
				switch {
				case c.name == "restore" && hadKey && !key, c.name == "server" && hadServer && !server:
					return errors.New("the driver lost the sandbox")
				}
				return sb.ApplyPolicy(ctx, p)
			}
			x.hooks.exec = func(sb sandbox.Sandbox, ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
				if c.name == "kill" && scriptName(req) == "kojo-agent-kill" {
					return sandbox.ExecResult{}, errors.New("the driver lost the sandbox")
				}
				if strings.Contains(strings.Join(req.Argv(), " "), "critic-marker") {
					mu.Lock()
					critic++
					mu.Unlock()
				}
				return sb.Exec(ctx, req)
			}
			x.runs(writeMean(meanRight, "Wrote lib/mean.sh."))
			ses := x.submitToOrchestrator()
			x.h.drain()

			got := x.h.session(ses.ID)
			assert.Equal(t, store.SessionQueued, got.Status, "a transient failure: the session waits for its retry, which kills a CLI's run first")
			sub := stepsUnder(x.h, ses.ID, store.StepSubagent, "")
			require.Len(t, sub, 1)
			assert.Equal(t, "failed", sub[0].Status)
			assert.Contains(t, sub[0].Error, c.want)
			assert.Len(t, gw.requests("orchestrator"), 1, "the orchestrator was not asked again after the failure")
			prs, err := x.f.ListPullRequests(context.Background(), x.repo, forge.ListPullRequestsOptions{State: "all"})
			require.NoError(t, err)
			assert.Empty(t, prs, "no pull request opened")
			mu.Lock()
			assert.Zero(t, critic, "the critic's checks did not run")
			mu.Unlock()
			assert.Len(t, stepsUnder(x.h, ses.ID, store.StepAgent, ""), 1, "the CLI ran once")
		})
	}
}

// An engine policy the driver refused (sbx: "now uses header …") is taken
// out again: no later policy carries the engine's key, not even the one a
// command server's stop applies, and the CLI never starts. When the
// restore fails too, the MCP servers' close applies the policy once more.
func TestAFailedEngineApplyLeavesNoKey(t *testing.T) {
	for _, c := range []struct {
		name         string
		egress       bool
		restoreFails bool
	}{
		{name: "a server widened the policy", egress: true},
		{name: "the restore fails too", restoreFails: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			x := newCLIFixture(t, cliSetup{})
			x.withLocalServer(c.egress)
			var mu sync.Mutex
			failures := 0
			startedBefore := false
			var after []sandbox.Policy
			x.hooks.apply = func(sb sandbox.Sandbox, ctx context.Context, p sandbox.Policy) error {
				mu.Lock()
				defer mu.Unlock()
				if failures == 0 && credentialIndex(p, "anthropic") >= 0 {
					failures++
					return errors.New(`sbx: credential "anthropic" on api.anthropic.com now uses header x-api-key`)
				}
				if failures == 1 && c.restoreFails {
					failures++
					return errors.New("the driver lost the sandbox")
				}
				if err := sb.ApplyPolicy(ctx, p); err != nil {
					return err
				}
				if failures > 0 {
					after = append(after, p)
				}
				return nil
			}
			x.hooks.exec = func(sb sandbox.Sandbox, ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
				if strings.Contains(strings.Join(req.Argv(), " "), "mcp-server") {
					mu.Lock()
					startedBefore = startedBefore || failures == 0
					mu.Unlock()
				}
				return sb.Exec(ctx, req)
			}
			x.runs(writeMean(meanRight, "Wrote lib/mean.sh."))
			id := x.submit(store.Request{})
			x.h.drain()

			assert.NotEqual(t, store.SessionSucceeded, x.h.session(id).Status)
			assert.NotContains(t, x.logText(), "run 1 ", "the CLI never started")
			mu.Lock()
			defer mu.Unlock()
			assert.True(t, startedBefore, "the server ran when the engine's policy was applied")
			require.NotEmpty(t, after, "the policy was applied again after the failure")
			for i, p := range after {
				assert.Equal(t, -1, credentialIndex(p, "anthropic"), "policy %d after the failure", i)
				assert.NotContains(t, p.EgressAllow, "api.anthropic.com", "policy %d after the failure", i)
			}
		})
	}
}

// On a CLI's path too, the critic's checks run with the command servers
// stopped and the policy narrowed: neither the engine's host and key nor
// a server's host and credential is in it.
func TestServersStopAndThePolicyNarrowsBeforeTheChecks(t *testing.T) {
	x := newCLIFixture(t, cliSetup{goals: cliGoals + `  - name: the MCP server is stopped
    run: 'test ! -e "$HOME/.kojo/mcp/local/in"'
`})
	x.withLocalServer(true)
	var mu sync.Mutex
	type event struct {
		policy *sandbox.Policy
		exec   string
	}
	var events []event
	x.hooks.apply = func(sb sandbox.Sandbox, ctx context.Context, p sandbox.Policy) error {
		if err := sb.ApplyPolicy(ctx, p); err != nil {
			return err
		}
		mu.Lock()
		events = append(events, event{policy: &p})
		mu.Unlock()
		return nil
	}
	x.hooks.exec = func(sb sandbox.Sandbox, ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
		mu.Lock()
		events = append(events, event{exec: strings.Join(req.Argv(), " ")})
		mu.Unlock()
		return sb.Exec(ctx, req)
	}
	x.runs(writeMean(meanRight, "Wrote lib/mean.sh."))
	id := x.submit(store.Request{})
	x.h.drain()

	got := x.h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	assert.True(t, skillResultOf(t, x.h, id, "change").Passed, "the server's pipes were gone at the check")
	mu.Lock()
	defer mu.Unlock()
	var current *sandbox.Policy
	both, starts, checks := false, 0, 0
	for _, e := range events {
		switch {
		case e.policy != nil:
			current = e.policy
			both = both || (credentialIndex(*current, "anthropic") >= 0 && credentialIndex(*current, "local-key") >= 0)
		case strings.Contains(e.exec, "mcp-server"):
			starts++
		case strings.Contains(e.exec, "test ! -e"):
			checks++
			require.NotNil(t, current)
			assert.Equal(t, -1, credentialIndex(*current, "anthropic"), "the engine's key is out")
			assert.Equal(t, -1, credentialIndex(*current, "local-key"), "the server's credential is out")
			assert.NotContains(t, current.EgressAllow, "api.anthropic.com")
			assert.NotContains(t, current.EgressAllow, "api.example.com")
		}
	}
	assert.Positive(t, starts, "the server ran for the CLI's run")
	assert.True(t, both, "the run had the engine's key and the server's credential")
	assert.Equal(t, 1, checks)
}

// A rejected attempt runs the CLI again, told the critic's feedback and
// what it reported before.
func TestRetryRunsTheCLIAgainWithFeedback(t *testing.T) {
	x := newCLIFixture(t, cliSetup{goals: strings.Replace(cliGoals, "max_attempts: 1", "max_attempts: 2", 1)})
	x.runs(writeMean(meanWrong, "Wrote the mean (first try)."), writeMean(meanRight, "Wrote the mean (second try)."))
	id := x.submit(store.Request{})
	x.h.drain()

	got := x.h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	res := skillResultOf(t, x.h, id, "change")
	assert.True(t, res.Passed)
	assert.Equal(t, 2, res.Attempts)
	assert.Equal(t, "Wrote the mean (second try).", res.Summary)
	assert.Len(t, stepsUnder(x.h, id, store.StepAgent, ""), 2, "one run per attempt")

	first, second := x.promptOfRun(1), x.promptOfRun(2)
	assert.NotContains(t, first, "rejected")
	assert.Contains(t, second, "Write lib/mean.sh.")
	assert.Contains(t, second, "rejected (attempt 1 of 2)")
	assert.Contains(t, second, "expected 3, got 6")
	assert.Contains(t, second, "Wrote the mean (first try).", "the previous report")
	assert.Contains(t, second, "previous-report")
}

// crashBox stands in for kōjō stopping in the middle of a run: when the
// session's context ends, the CLI's Exec returns but its process goes on,
// and every later Exec fails until the test lets them through again, as
// it would for a process that is gone.
type crashBox struct {
	mu      sync.Mutex
	crashed bool
	cli     int // CLI runs started
	ended   chan time.Time
}

func (c *crashBox) set(v bool) {
	c.mu.Lock()
	c.crashed = v
	c.mu.Unlock()
}

func (c *crashBox) exec(sb sandbox.Sandbox, ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
	c.mu.Lock()
	crashed := c.crashed
	first := scriptName(req) == "kojo-agent" && c.cli == 0
	if scriptName(req) == "kojo-agent" {
		c.cli++
	}
	c.mu.Unlock()
	if crashed {
		return sandbox.ExecResult{}, errors.New("kōjō is not running")
	}
	if !first {
		return sb.Exec(ctx, req)
	}
	type result struct {
		res sandbox.ExecResult
		err error
	}
	done := make(chan result, 1)
	go func() {
		res, err := sb.Exec(context.WithoutCancel(ctx), req)
		c.ended <- time.Now()
		done <- result{res, err}
	}()
	select {
	case r := <-done:
		return r.res, r.err
	case <-ctx.Done():
		c.set(true)
		return sandbox.ExecResult{}, ctx.Err()
	}
}

// A session resumed after kōjō stopped while a CLI ran kills what is left
// of that run first, and runs the attempt again, told that the interrupted
// run may have left changes.
func TestRestartKillsTheOldRun(t *testing.T) {
	x := newCLIFixture(t, cliSetup{})
	crash := &crashBox{ended: make(chan time.Time, 1)}
	x.hooks.exec = crash.exec
	x.runs(
		[]op{claudeInit(), claudeTurn("m1", "Writing half of it.", 10, 10), writeOp("lib/mean.sh", "# half\n"), op{"sleep": "30s"}},
		writeMean(meanRight, "Wrote lib/mean.sh after the restart."),
	)
	id := x.submit(store.Request{})
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := x.h.engine.RunOne(ctx)
		done <- err
	}()
	require.Eventually(t, func() bool { return strings.Contains(x.logText(), "prompt:") }, 30*time.Second, 20*time.Millisecond)
	stop()
	require.NoError(t, <-done)
	got := x.h.session(id)
	require.Equal(t, store.SessionQueued, got.Status, "the session waits for the next start: %s", got.Error)
	select {
	case <-crash.ended:
		t.Fatal("the interrupted run ended before kōjō came back")
	default:
	}

	crash.set(false)
	restarted := time.Now()
	x.h.drain()
	select {
	case at := <-crash.ended:
		assert.Less(t, at.Sub(restarted), 10*time.Second, "the old run was killed, not waited for")
	case <-time.After(10 * time.Second):
		t.Fatal("the interrupted run is still running")
	}

	got = x.h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	assert.Contains(t, x.promptOfRun(2), "interrupted", "the next run is told")
	assert.NotContains(t, x.promptOfRun(1), "interrupted")
	res := skillResultOf(t, x.h, id, "change")
	assert.True(t, res.Passed)
	assert.Equal(t, "claude-code", res.Engine)
}

// syncBuffer is a log destination the session's goroutines may share.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// The engine's key never reaches the sandbox: the CLI's environment and
// its files hold the placeholder, and the value is nowhere in an Exec, a
// file of the sandbox, a step, the session, the audit log or the logs.
func TestKeyNeverInTheSandbox(t *testing.T) {
	x := newCLIFixture(t, cliSetup{})
	logs := &syncBuffer{}
	x.h.engine.Log = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	var files []string
	x.hooks.destroy = func(id string) {
		root, err := x.h.driver.HostPath(id, "/")
		require.NoError(t, err)
		require.NoError(t, filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return err
			}
			b, err := os.ReadFile(p)
			require.NoError(t, err)
			files = append(files, p)
			assert.NotContains(t, string(b), cliSecret, "%s holds the key", p)
			return nil
		}))
	}
	x.runs(writeMean(meanRight, "Wrote lib/mean.sh."))
	id := x.submit(store.Request{})
	x.h.drain()
	got := x.h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	assert.NotEmpty(t, files, "the sandbox's files were read before it went")

	placeholder := sandbox.Placeholder("anthropic")
	cliRuns := 0
	for _, e := range x.h.driver.Execs() {
		for k, v := range e.Request.Env {
			assert.NotContains(t, v, cliSecret, "env %s of %v", k, e.Request.Command)
		}
		assert.NotContains(t, strings.Join(e.Request.Command, " "), cliSecret)
		assert.NotContains(t, e.Stdin, cliSecret)
		if scriptName(e.Request) == "kojo-agent" {
			cliRuns++
			assert.Equal(t, placeholder, e.Request.Env["ANTHROPIC_API_KEY"])
		}
		if scriptName(e.Request) == "kojo-agent-file" && strings.HasSuffix(e.Request.Command[4], "/config/.claude.json") {
			assert.Contains(t, e.Stdin, placeholder[len(placeholder)-20:], "Claude Code is told to take the placeholder")
		}
	}
	assert.Equal(t, 1, cliRuns)
	assert.Contains(t, x.logText(), "key ANTHROPIC_API_KEY="+placeholder+"\n", "the CLI saw the placeholder")
	assert.NotContains(t, x.logText(), cliSecret)

	for _, s := range x.h.steps(id) {
		assert.NotContains(t, string(s.Input), cliSecret, "step %s", s.Name)
		assert.NotContains(t, string(s.Output), cliSecret, "step %s", s.Name)
		assert.NotContains(t, s.Error, cliSecret, "step %s", s.Name)
	}
	ses, err := json.Marshal(got)
	require.NoError(t, err)
	assert.NotContains(t, string(ses), cliSecret)
	audit, err := x.h.store.ListAudit(context.Background(), store.AuditFilter{SessionID: id})
	require.NoError(t, err)
	a, err := json.Marshal(audit)
	require.NoError(t, err)
	assert.NotContains(t, string(a), cliSecret)
	pols, err := json.Marshal(x.h.driver.Policies())
	require.NoError(t, err)
	assert.NotContains(t, string(pols), cliSecret, "policies name credentials")
	assert.NotContains(t, logs.String(), cliSecret)
}
