package core_test

import (
	"context"
	"io/fs"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
)

// meanFixture is meanFiles as an eval fixture.
func meanFixture() fstest.MapFS {
	out := fstest.MapFS{}
	for name, content := range meanFiles {
		out[name] = &fstest.MapFile{Data: []byte(content), Mode: 0o755}
	}
	return out
}

// evalDraft submits what an eval case of a draft submits (eval.Runner): a
// dry run of the change skill on a fixture, with no repository. scope is
// the draft's; an empty one is an eval of the skill in use.
func (x *cliFixture) evalDraft(scope string) string {
	x.t.Helper()
	id := x.submitEvalDraft(scope)
	x.h.drain()
	return id
}

// submitEvalDraft queues evalDraft's session and runs nothing.
func (x *cliFixture) submitEvalDraft(scope string) string {
	x.t.Helper()
	ctx := context.Background()
	x.h.engine.Fixtures = func(string) (fs.FS, error) { return meanFixture(), nil }
	req := store.Request{Surface: "eval", Kind: store.KindEval, Skill: "change", Text: "Write lib/mean.sh.", DryRun: true,
		Inputs: map[string]string{"KOJO_FIXTURE": "change/case"}, Actor: store.Actor{ID: "ana", Trusted: true}}
	if scope != "" {
		d := &store.SkillDraft{Scope: scope, Name: "change", Author: "ana",
			Files: map[string]string{"SKILL.md": cliChangeSkill, "goals.yaml": cliGoals}}
		require.NoError(x.t, x.h.store.PutDraft(ctx, d))
		req.DraftID = d.ID
	}
	ses, err := x.h.engine.Submit(ctx, req)
	require.NoError(x.t, err)
	return ses.ID
}

// The eval of a repository-scope draft, which is what the activation gate
// and a self-improvement proposal (and its baseline) run, resolves the
// skill's engine as a session of that repository does: from settings/agents
// with the repository's object laid over the org's. Its session has no
// repository, so it used to read the org's object alone, and a draft was
// gated on an engine, or an engine's setup, its sessions would never use.
func TestAnEvalOfARepositorysDraftRunsOnTheRepositorysEngine(t *testing.T) {
	scope := store.RepoScope(fuRepoID)
	dear := claudeEngine()
	dear.Price = &config.EnginePrice{InputPerMTok: 30, OutputPerMTok: 150}
	missing := claudeEngine()
	missing.Credential = "nope"
	org := func(skills map[string]string) *config.AgentSettings {
		return &config.AgentSettings{Skills: skills, Engines: map[string]config.EngineConfig{"claude-code": claudeEngine()}}
	}

	t.Run("the repository's mapping and its engine entry", func(t *testing.T) {
		// The org runs the skill on kōjō's agent; the repository maps it to
		// Claude Code and prices that engine itself.
		x := newCLIFixture(t, cliSetup{agents: org(nil), repoAgents: &config.AgentSettings{
			Skills: map[string]string{"change": "claude-code"}, Engines: map[string]config.EngineConfig{"claude-code": dear}}})
		x.runs(writeMean(meanRight, "Wrote lib/mean.sh."))
		id := x.evalDraft(scope)

		got := x.h.session(id)
		require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
		res := skillResultOf(t, x.h, id, "change")
		assert.Equal(t, "claude-code", res.Engine, "the repository's mapping")
		assert.Empty(t, res.Fallback)
		// writeMean's turns: 1000 in and 200 out, then 1500 in and 100 out.
		assert.InDelta(t, 2500*30/1e6+300*150/1e6, got.CostUSD, 1e-9, "priced by the repository's entry, not the org's")
		assert.Empty(t, got.Request.Engine, "a mapping, not an engine the request names")
		assert.NotEmpty(t, got.Revisions[config.RevisionKey(scope, config.ObjAgents)], "the repository's revision is pinned with the session's")
	})

	t.Run("the repository takes the skill off the org's engine", func(t *testing.T) {
		x := newCLIFixture(t, cliSetup{agents: org(map[string]string{"change": "claude-code"}),
			repoAgents: &config.AgentSettings{Skills: map[string]string{"change": config.EngineKojo}}})
		id := x.evalDraft(scope)

		got := x.h.session(id)
		require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
		res := skillResultOf(t, x.h, id, "change")
		assert.Empty(t, res.Engine, "kōjō's own agent, which a result does not name")
		assert.Empty(t, res.Fallback)
		assert.True(t, res.Passed, "%v", res.Failures)
		assert.Empty(t, x.logText(), "the CLI never started")
	})

	t.Run("an engine the repository set up wrong falls back, as in its sessions", func(t *testing.T) {
		x := newCLIFixture(t, cliSetup{agents: org(nil), repoAgents: &config.AgentSettings{
			Skills: map[string]string{"change": "claude-code"}, Engines: map[string]config.EngineConfig{"claude-code": missing}}})
		id := x.evalDraft(scope)

		got := x.h.session(id)
		require.Equal(t, store.SessionSucceeded, got.Status, "a mapped engine that cannot run falls back; a named one would fail: %s", got.Error)
		res := skillResultOf(t, x.h, id, "change")
		assert.Equal(t, config.EngineKojo, res.Engine)
		assert.Contains(t, res.Fallback, "credential nope does not resolve")
		assert.True(t, res.Passed, "kōjō's agent did the work: %v", res.Failures)
	})

	// What other evals read does not change: the org's object.
	for name, draftScope := range map[string]string{"an org draft reads the org's object": store.ScopeOrg, "an eval of the skill in use reads the org's object": ""} {
		t.Run(name, func(t *testing.T) {
			x := newCLIFixture(t, cliSetup{agents: org(map[string]string{"change": "claude-code"}),
				repoAgents: &config.AgentSettings{Skills: map[string]string{"change": config.EngineKojo}}})
			x.runs(writeMean(meanRight, "Wrote lib/mean.sh."))
			id := x.evalDraft(draftScope)

			got := x.h.session(id)
			require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
			res := skillResultOf(t, x.h, id, "change")
			assert.Equal(t, "claude-code", res.Engine)
			assert.Empty(t, res.Fallback)
			assert.InDelta(t, 2500*3/1e6+300*15/1e6, got.CostUSD, 1e-9)
		})
	}
}

// Such an eval keeps the settings/agents it started with, the repository's
// object included, as every session in flight keeps its revisions: kōjō
// stops in the middle of the CLI's run, an admin takes the skill off the
// engine in the repository's object, and the session that comes back still
// runs the skill on the engine, and at the price, it pinned.
func TestAnInterruptedEvalOfARepositorysDraftKeepsTheEngineItPinned(t *testing.T) {
	ctx := context.Background()
	scope := store.RepoScope(fuRepoID)
	dear := claudeEngine()
	dear.Price = &config.EnginePrice{InputPerMTok: 30, OutputPerMTok: 150}
	x := newCLIFixture(t, cliSetup{
		agents: &config.AgentSettings{Engines: map[string]config.EngineConfig{"claude-code": claudeEngine()}},
		repoAgents: &config.AgentSettings{Skills: map[string]string{"change": "claude-code"},
			Engines: map[string]config.EngineConfig{"claude-code": dear}}})
	crash := &crashBox{ended: make(chan time.Time, 1)}
	x.hooks.exec = crash.exec
	x.runs(
		[]op{claudeInit(), claudeTurn("m1", "Writing half of it.", 10, 10), writeOp("lib/mean.sh", "# half\n"), op{"sleep": "30s"}},
		writeMean(meanRight, "Wrote lib/mean.sh after the restart."),
	)
	id := x.submitEvalDraft(scope)
	crashDuringTheRun(t, x, crash, id)
	key := config.RevisionKey(scope, config.ObjAgents)
	pinned := x.h.session(id).Revisions[key]
	require.NotEmpty(t, pinned, "the repository's revision is pinned with the session's")

	// While kōjō is down, the repository's object takes the skill off the
	// engine: a session that starts now runs it on kōjō's agent.
	rev, err := x.h.cfg.Put(ctx, scope, config.ObjAgents, config.AgentSettings{Skills: map[string]string{"change": config.EngineKojo}}, "test", "")
	require.NoError(t, err)
	require.NotEqual(t, pinned, rev.ID)

	crash.set(false)
	x.h.drain()
	got := x.h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	res := skillResultOf(t, x.h, id, "change")
	assert.Equal(t, "claude-code", res.Engine, "the engine of the revision the session pinned")
	assert.Empty(t, res.Fallback)
	assert.True(t, res.Passed, "%v", res.Failures)
	assert.Equal(t, pinned, got.Revisions[key], "the session still names the revision it started with")
	crash.mu.Lock()
	assert.Equal(t, 2, crash.cli, "the CLI ran again after the restart")
	crash.mu.Unlock()
	// writeMean's turns after the restart: 1000 in and 200 out, then 1500
	// in and 100 out, at the pinned entry's price.
	assert.GreaterOrEqual(t, got.CostUSD, 2500*30/1e6+300*150/1e6, "priced by the entry the session pinned")
}
