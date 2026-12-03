package core_test

import (
	"context"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/models"
	"github.com/xavidop/kojo/internal/sandbox/fake"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
	"github.com/xavidop/kojo/internal/surfaces/chat"
	"github.com/xavidop/kojo/internal/surfaces/forge"
	builtin "github.com/xavidop/kojo/skills"
)

// harness is a whole factory in one process: memory store, replayed models
// and a fake sandbox driver that really runs commands in temp directories.
type harness struct {
	t      *testing.T
	store  *memory.Store
	cfg    *config.Manager
	engine *core.Engine
	driver *fake.Driver
}

func tiers() map[string]config.Tier {
	price := &config.Price{InputPerMTok: 1000, OutputPerMTok: 1000}
	return map[string]config.Tier{
		"fast":   {Provider: "mock", Model: "replay", Price: price},
		"strong": {Provider: "mock", Model: "replay", Price: price},
	}
}

func newHarness(t *testing.T, recordings string, forges map[string]forge.Forge, chats map[string]chat.Adapter) *harness {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed: the core's end-to-end tests did not run")
	}
	ctx := context.Background()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "rec.yaml"), []byte(recordings), 0o644))
	gw, err := models.New(ctx, models.Options{Config: config.Models{Recordings: dir, Tiers: tiers()}, Getenv: func(string) string { return "" }})
	require.NoError(t, err)

	st := memory.New()
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	cfg := config.NewManager(st, log)
	require.NoError(t, cfg.Load(ctx))
	boot := &config.Boot{Models: config.Models{Tiers: tiers()}}
	boot.ApplyDefaults()
	require.NoError(t, cfg.Seed(ctx, boot, nil))

	resolver, err := skills.NewResolver(builtin.FS, cfg, func(name string) (skills.RepoReader, bool) {
		f, ok := forges[name]
		return f, ok
	})
	require.NoError(t, err)
	drv := fake.NewLocal(t.TempDir())
	e := &core.Engine{Store: st, Config: cfg, Skills: resolver, Models: gw, Driver: drv, Forges: forges, Chats: chats,
		DefaultImage: "test:image", PublicURL: "https://kojo.test", Log: log}
	return &harness{t: t, store: st, cfg: cfg, engine: e, driver: drv}
}

// putSkill stores a skill in the org scope, as the dashboard would.
func (h *harness) putSkill(name string, files map[string]string) {
	h.t.Helper()
	_, err := h.cfg.Put(context.Background(), store.ScopeOrg, config.ObjSkillPrefix+name, config.SkillFiles{Files: files}, "test", "")
	require.NoError(h.t, err)
}

// drain runs sessions until the queue is empty.
func (h *harness) drain() {
	h.t.Helper()
	for i := 0; i < 50; i++ {
		ran, err := h.engine.RunOne(context.Background())
		require.NoError(h.t, err)
		if !ran {
			return
		}
	}
	h.t.Fatal("the queue did not drain")
}

func (h *harness) session(id string) *store.Session {
	h.t.Helper()
	s, err := h.store.GetSession(context.Background(), id)
	require.NoError(h.t, err)
	return s
}

func (h *harness) steps(id string) []store.Step {
	h.t.Helper()
	s, err := h.store.ListSteps(context.Background(), id)
	require.NoError(h.t, err)
	return s
}

var adderFixture = fstest.MapFS{
	"add.sh":  {Data: []byte("#!/bin/sh\necho $(( $1 - $2 ))\n"), Mode: 0o755},
	"test.sh": {Data: []byte("#!/bin/sh\n[ \"$(sh add.sh 2 3)\" = 5 ] || { echo \"expected 5, got $(sh add.sh 2 3)\"; exit 1; }\n"), Mode: 0o755},
}

const fixAddSkill = `---
name: fix-add
description: Fix the adder.
model_tier: strong
tools: [read_file, edit_file, exec, git_diff, set_output]
outputs: [TEST_CMD]
---

Fix add.sh so the test passes.
`

const fixAddGoals = `max_attempts: 3
checks:
  - name: tests pass
    run: ${TEST_CMD}
constraints:
  max_changed_lines: 10
  forbidden_paths: ["test.sh"]
judge:
  rubric: |
    - The fix is minimal.
`

// The subagent first applies a wrong fix; the critic's check fails and the
// second attempt gets it right.
const fixAddRecordings = `
- purpose: subagent:fix-add
  turns:
    - tool_calls:
        - { name: read_file, input: { path: add.sh } }
    - tool_calls:
        - { name: edit_file, input: { path: add.sh, old_string: "$1 - $2", new_string: "$1 * $2" } }
        - { name: set_output, input: { name: TEST_CMD, value: "sh test.sh" } }
    - text: "Fixed the operator."
    - tool_calls:
        - { name: edit_file, input: { path: add.sh, old_string: "$1 * $2", new_string: "$1 + $2" } }
        - { name: exec, input: { command: "sh test.sh && echo ok" } }
    - text: "The adder subtracted; it now adds. Tests pass."
- purpose: judge:fix-add
  turns:
    - json: { pass: true, unmet: [], feedback: "" }
`

func TestDryRunSkillWithCriticRetry(t *testing.T) {
	h := newHarness(t, fixAddRecordings, nil, nil)
	h.putSkill("fix-add", map[string]string{"SKILL.md": fixAddSkill, "goals.yaml": fixAddGoals,
		"kit.yaml": "resources: { cpu: \"1\" }\n"})
	h.engine.Fixtures = func(name string) (fs.FS, error) {
		require.Equal(t, "adder", name)
		return adderFixture, nil
	}
	ctx := context.Background()

	ses, err := h.engine.Submit(ctx, store.Request{Surface: "cli", Kind: store.KindSkillTest, Skill: "fix-add", DryRun: true,
		Text: "add.sh returns the wrong sum", Inputs: map[string]string{"KOJO_FIXTURE": "adder"},
		Actor: store.Actor{ID: "ana", Trusted: true}})
	require.NoError(t, err)
	h.drain()

	got := h.session(ses.ID)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	require.NotNil(t, got.Result)
	assert.Equal(t, "dry_run", got.Result.Outcome)
	assert.True(t, got.Result.Passed)
	assert.Equal(t, "The adder subtracted; it now adds. Tests pass.", got.Result.Summary)
	assert.Contains(t, got.Result.Diff, "+echo $(( $1 + $2 ))")
	assert.NotContains(t, got.Result.Diff, "test.sh")
	assert.Equal(t, "sh test.sh", got.Result.Outputs["TEST_CMD"])
	assert.Contains(t, got.Result.Report, "fix-add** — 2 attempt(s)")
	assert.Positive(t, got.CostUSD, "model calls are priced into the session")
	assert.NotEmpty(t, got.Revisions, "the session records the config revisions it ran with")
	assert.NotEmpty(t, got.SkillSHAs["fix-add"], "and the skill revision")
	assert.Empty(t, got.Sandboxes, "sandboxes are destroyed at the end")

	kinds := map[store.StepKind]int{}
	for _, s := range h.steps(ses.ID) {
		kinds[s.Kind]++
		assert.NotEqual(t, "running", s.Status, "every step is closed: %s %s", s.Kind, s.Name)
	}
	assert.Equal(t, 1, kinds[store.StepSubagent])
	assert.Equal(t, 2, kinds[store.StepCritic], "one verdict per attempt")
	assert.GreaterOrEqual(t, kinds[store.StepExec], 3, "the model's exec and the critic's checks are recorded")
	assert.GreaterOrEqual(t, kinds[store.StepTool], 4)
	assert.Equal(t, 2, kinds[store.StepSandbox], "create and prepare")

	audit, err := h.store.ListAudit(ctx, store.AuditFilter{SessionID: ses.ID})
	require.NoError(t, err)
	actions := map[string]bool{}
	for _, a := range audit {
		actions[a.Action] = true
	}
	for _, want := range []string{"session.start", "sandbox.create", "skill.run", "sandbox.destroy", "session.end"} {
		assert.True(t, actions[want], "audit has %s", want)
	}
}

func TestDraftsNeverRunInRealSessions(t *testing.T) {
	h := newHarness(t, "- purpose: orchestrator\n  turns:\n    - text: hi\n", nil, nil)
	_, err := h.engine.Submit(context.Background(), store.Request{Surface: "dashboard", Kind: store.KindManual, Text: "x", DraftID: "drf_1"})
	require.ErrorIs(t, err, core.ErrRejected)
}

func TestBudgetStopsASession(t *testing.T) {
	h := newHarness(t, fixAddRecordings, nil, nil)
	h.putSkill("fix-add", map[string]string{"SKILL.md": fixAddSkill, "goals.yaml": fixAddGoals})
	h.engine.Fixtures = func(string) (fs.FS, error) { return adderFixture, nil }
	ctx := context.Background()
	// One replayed call costs (100+20) tokens at $1000/MTok = $0.12.
	_, err := h.cfg.Put(ctx, store.ScopeOrg, config.ObjModels, config.ModelSettings{Tiers: tiers(), Budgets: config.Budgets{PerSessionUSD: 0.2}}, "test", "")
	require.NoError(t, err)

	ses, err := h.engine.Submit(ctx, store.Request{Surface: "cli", Kind: store.KindSkillTest, Skill: "fix-add", DryRun: true,
		Text: "x", Inputs: map[string]string{"KOJO_FIXTURE": "adder"}, Actor: store.Actor{ID: "ana", Trusted: true}})
	require.NoError(t, err)
	h.drain()

	got := h.session(ses.ID)
	assert.Equal(t, store.SessionFailed, got.Status)
	assert.Contains(t, got.Error, "budget reached")
	assert.LessOrEqual(t, got.CostUSD, 0.25, "the session stops at its cap")
}
