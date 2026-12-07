package eval_test

import (
	"context"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/evals"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/eval"
	"github.com/xavidop/kojo/internal/models"
	"github.com/xavidop/kojo/internal/sandbox/fake"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
	builtin "github.com/xavidop/kojo/skills"
)

// Every session of an eval run on an engine carries that engine, and one run
// without an engine carries none.
func TestRunOnPutsTheEngineOnEverySession(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed: the skill evals did not run")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	tiers := map[string]config.Tier{"fast": {Provider: "mock", Model: "replay"}, "strong": {Provider: "mock", Model: "replay"}}
	gw, err := models.New(ctx, models.Options{Config: config.Models{Recordings: "../../testdata/recordings/evals", Tiers: tiers},
		Logger: log, Getenv: func(string) string { return "" }})
	require.NoError(t, err)
	st := memory.New()
	cfg := config.NewManager(st, log)
	require.NoError(t, cfg.Load(ctx))
	boot := &config.Boot{Models: config.Models{Tiers: tiers}}
	boot.ApplyDefaults()
	require.NoError(t, cfg.Seed(ctx, boot, nil))
	resolver, err := skills.NewResolver(builtin.FS, cfg, func(string) (skills.RepoReader, bool) { return nil, false })
	require.NoError(t, err)
	engine := &core.Engine{Store: st, Config: cfg, Skills: resolver, Models: gw, Driver: fake.NewLocal(t.TempDir()),
		DefaultImage: "test:image", Fixtures: eval.Fixture(evals.FS), FixtureForge: eval.FixtureForge(evals.FS), Log: log, Workers: 1}
	done := make(chan struct{})
	go func() { defer close(done); _ = engine.Run(ctx) }()
	runner := &eval.Runner{Engine: engine, Store: st, FS: evals.FS, Log: log, Models: "mock"}

	for engineName, want := range map[string]string{"kojo": "kojo", "": ""} {
		run, err := runner.RunOn(ctx, "fix-bug", "", "test", engineName)
		require.NoError(t, err)
		require.NotEmpty(t, run.Cases)
		for _, c := range run.Cases {
			ses, err := st.GetSession(ctx, c.SessionID)
			require.NoError(t, err)
			assert.Equal(t, want, ses.Request.Engine, c.Name)
		}
	}

	// An eval of a draft is what the activation gate and a proposal run.
	// Its sessions name the draft and no repository, and for a draft of a
	// repository's scope they read that repository's settings/agents
	// (core's load), so the draft is measured on the engine its sessions
	// will use.
	const repo = "github/acme/api"
	_, err = cfg.Put(ctx, store.RepoScope(repo), config.ObjAgents, config.AgentSettings{Skills: map[string]string{"fix-bug": config.EngineKojo}}, "test", "")
	require.NoError(t, err)
	set, err := resolver.Resolve(ctx, "", cfg.Snapshot(""))
	require.NoError(t, err)
	agentsKey := config.RevisionKey(store.RepoScope(repo), config.ObjAgents)
	for scope, reads := range map[string]bool{store.RepoScope(repo): true, store.ScopeOrg: false} {
		d := &store.SkillDraft{Scope: scope, Name: "fix-bug", Author: "test", Files: maps.Clone(set.Skills["fix-bug"].Files)}
		require.NoError(t, st.PutDraft(ctx, d))
		run, err := runner.RunOn(ctx, "fix-bug", d.ID, "test", "")
		require.NoError(t, err)
		require.NotEmpty(t, run.Cases)
		for _, c := range run.Cases {
			ses, err := st.GetSession(ctx, c.SessionID)
			require.NoError(t, err)
			assert.Equal(t, d.ID, ses.Request.DraftID, c.Name)
			assert.Empty(t, ses.Request.Repo, c.Name)
			assert.Empty(t, ses.Request.Engine, "%s: the engine is the mapping's, not one the request names", c.Name)
			assert.Equal(t, reads, ses.Revisions[agentsKey] != "", "%s: a draft of %s", c.Name, scope)
		}
	}
	cancel()
	<-done
}
