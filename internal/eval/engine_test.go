package eval_test

import (
	"context"
	"log/slog"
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
	cancel()
	<-done
}
