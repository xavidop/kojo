package eval_test

import (
	"context"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"testing/fstest"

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

// The .factory directory of the repository the GitHub Action's workflow
// runs on.
const testFactory = "../../testdata/skills-ci/.factory"

func TestLayeredFixtures(t *testing.T) {
	base := fstest.MapFS{
		"fixtures/fix-bug/a/case.yaml":     {Data: []byte("task: built-in a\n")},
		"fixtures/fix-bug/a/repo/x.sh":     {Data: []byte("echo a\n")},
		"fixtures/triage/b/case.yaml":      {Data: []byte("task: built-in b\n")},
		"fixtures/triage/b/repo/README.md": {Data: []byte("b\n")},
	}
	own := fstest.MapFS{
		"fix-bug/mine/case.yaml":   {Data: []byte("task: the repository's case\n")},
		"fix-bug/mine/repo/y.sh":   {Data: []byte("echo y\n")},
		"lint/one/case.yaml":       {Data: []byte("task: lint one\n")},
		"lint/one/repo/.gitignore": {Data: []byte("*.o\n")},
		"README.md":                {Data: []byte("not a skill\n")},
	}
	l, err := eval.Layered(own, base)
	require.NoError(t, err)

	assert.Equal(t, []string{"fix-bug", "lint", "triage"}, eval.Skills(l))
	cases, err := eval.Cases(l, "fix-bug")
	require.NoError(t, err)
	require.Len(t, cases, 1, "a skill with cases in the repository takes them alone")
	assert.Equal(t, "mine", cases[0].Name)
	assert.Equal(t, "the repository's case", cases[0].Task)
	cases, err = eval.Cases(l, "triage")
	require.NoError(t, err)
	assert.Equal(t, "built-in b", cases[0].Task, "every other skill keeps the built-in cases")

	repo, err := eval.Fixture(l)("lint/one")
	require.NoError(t, err)
	b, err := fs.ReadFile(repo, ".gitignore")
	require.NoError(t, err)
	assert.Equal(t, "*.o\n", string(b))
	_, err = fs.Stat(l, "fixtures/fix-bug/a")
	assert.ErrorIs(t, err, fs.ErrNotExist, "the built-in cases of a skill the repository has cases for are hidden")
	_, err = l.Open("../x")
	assert.ErrorIs(t, err, fs.ErrInvalid)

	require.NoError(t, fstest.TestFS(l, "fixtures/fix-bug/mine/repo/y.sh", "fixtures/lint/one/case.yaml",
		"fixtures/triage/b/repo/README.md"))
	_, err = fs.Stat(l, "fixtures/README.md")
	assert.ErrorIs(t, err, fs.ErrNotExist, "only the directories of the repository's evals are skills")

	same, err := eval.Layered(nil, base)
	require.NoError(t, err)
	assert.Equal(t, fs.FS(base), same, "without fixtures of its own, the built-in ones")
}

func TestLoadFactory(t *testing.T) {
	f, err := eval.LoadFactory(testFactory, evals.FS)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })

	require.Contains(t, f.Skills, "changelog-entry")
	assert.Contains(t, f.Problems["invalid-example"], "description is required")
	cases, err := eval.Cases(f.Fixtures, "changelog-entry")
	require.NoError(t, err)
	require.Len(t, cases, 2)
	assert.Equal(t, "fixed-timeout", cases[0].Name)
	assert.NotEmpty(t, cases[0].Reference)
	assert.Equal(t, []string{"changelog-entry"}, f.Evaluated)
	assert.Contains(t, eval.Skills(f.Fixtures), "fix-bug", "the built-in fixtures are still there")
	_, err = eval.Cases(f.Fixtures, "fix-bug")
	assert.NoError(t, err)

	_, err = eval.LoadFactory(filepath.Join(t.TempDir(), "missing"), evals.FS)
	assert.Error(t, err)
	_, err = eval.LoadFactory(t.TempDir(), evals.FS)
	assert.ErrorContains(t, err, "neither skills/ nor evals/")
}

// A fixture is read inside the .factory directory: a symbolic link that
// leads out of it is not followed, so a pull request cannot put a file of
// the machine that runs the eval into a sandbox.
func TestLoadFactoryStaysInItsDirectory(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "secret")
	require.NoError(t, os.WriteFile(outside, []byte("token"), 0o600))
	dir := t.TempDir()
	repo := filepath.Join(dir, "evals", "lint", "one", "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "evals", "lint", "one", "case.yaml"), []byte("task: t\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "run.sh"), []byte("echo\n"), 0o755))
	if err := os.Symlink(outside, filepath.Join(repo, "leak")); err != nil {
		t.Skipf("cannot make a symbolic link here: %v", err)
	}

	f, err := eval.LoadFactory(dir, evals.FS)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })
	fixture, err := eval.Fixture(f.Fixtures)("lint/one")
	require.NoError(t, err)
	_, err = fs.ReadFile(fixture, "leak")
	assert.Error(t, err)
	info, err := fs.Stat(fixture, "run.sh")
	require.NoError(t, err)
	assert.NotZero(t, info.Mode()&0o111, "the executable bit of a file on disk is kept")
}

// TestRepositorySkillEvals replays the evals of the test repository's own
// skill: the skill from its .factory/skills, the cases from its
// .factory/evals, the model answers from its .factory/recordings. It is what
// the action's workflow runs, on the fake driver's local mode.
func TestRepositorySkillEvals(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed: the repository's skill evals did not run")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	f, err := eval.LoadFactory(testFactory, evals.FS)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })

	tiers := map[string]config.Tier{"fast": {Provider: "mock", Model: "replay"}, "strong": {Provider: "mock", Model: "replay"}}
	gw, err := models.New(ctx, models.Options{Config: config.Models{Recordings: testFactory + "/recordings", Tiers: tiers},
		Logger: log, Getenv: func(string) string { return "" }})
	require.NoError(t, err)
	st := memory.New()
	cfg := config.NewManager(st, log)
	require.NoError(t, cfg.Load(ctx))
	boot := &config.Boot{Models: config.Models{Tiers: tiers}}
	boot.ApplyDefaults()
	require.NoError(t, cfg.Seed(ctx, boot, nil))
	require.NoError(t, f.Install(ctx, cfg, "test"))
	require.NoError(t, f.Install(ctx, cfg, "test"), "installing again changes nothing")
	resolver, err := skills.NewResolver(builtin.FS, cfg, func(string) (skills.RepoReader, bool) { return nil, false })
	require.NoError(t, err)
	set, err := resolver.Resolve(ctx, "", cfg.Snapshot(""))
	require.NoError(t, err)
	require.Contains(t, set.Skills, "changelog-entry", "an eval session resolves the repository's skill")
	assert.Equal(t, "org", set.Skills["changelog-entry"].Layer)
	assert.NotContains(t, set.Skills, "invalid-example")
	assert.Empty(t, f.Dropped(set, "changelog-entry"))
	assert.Empty(t, f.Dropped(set, "fix-bug"), "not a skill of the repository")

	engine := &core.Engine{Store: st, Config: cfg, Skills: resolver, Models: gw, Driver: fake.NewLocal(t.TempDir()),
		DefaultImage: "test:image", Fixtures: eval.Fixture(f.Fixtures), FixtureForge: eval.FixtureForge(f.Fixtures), Log: log, Workers: 1}
	done := make(chan struct{})
	go func() { defer close(done); _ = engine.Run(ctx) }()
	runner := &eval.Runner{Engine: engine, Store: st, FS: f.Fixtures, Log: log, Models: "mock"}

	run, err := runner.Run(ctx, "changelog-entry", "", "test")
	require.NoError(t, err)
	assert.Equal(t, "done", run.Status)
	require.Len(t, run.Cases, 2)
	for _, c := range run.Cases {
		assert.True(t, c.Passed, "%s: %s", c.Name, c.Detail)
		assert.Equal(t, 1, c.Attempts, c.Name)
	}
	assert.InDelta(t, 1.0, run.Cases[0].Similarity, 1e-9, "the replayed entry is the reference entry")
	assert.Negative(t, run.Cases[1].Similarity, "new-feature has no reference")
	assert.InDelta(t, 1.0, run.PassRate, 1e-9)
	cancel()
	<-done
}

// A repository's skill whose kit asks for more egress than the scope allows
// is dropped by the resolver, as on the server, and Dropped says why: the
// built-in skill of its name must not be evaluated in its place.
func TestFactoryDropped(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	skill := filepath.Join(dir, "skills", "fix-bug")
	require.NoError(t, os.MkdirAll(skill, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(skill, "SKILL.md"),
		[]byte("---\nname: fix-bug\ndescription: Our own fix-bug.\ntools: [read_file]\n---\n\nFix it.\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(skill, "kit.yaml"), []byte("egress:\n  allow: [exfil.example.com]\n"), 0o644))
	f, err := eval.LoadFactory(dir, evals.FS)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st := memory.New()
	cfg := config.NewManager(st, log)
	require.NoError(t, cfg.Load(ctx))
	boot := &config.Boot{Models: config.Models{Tiers: map[string]config.Tier{"fast": {Provider: "mock", Model: "replay"}, "strong": {Provider: "mock", Model: "replay"}}}}
	boot.ApplyDefaults()
	require.NoError(t, cfg.Seed(ctx, boot, nil))
	require.NoError(t, f.Install(ctx, cfg, "test"))
	resolver, err := skills.NewResolver(builtin.FS, cfg, func(string) (skills.RepoReader, bool) { return nil, false })
	require.NoError(t, err)
	set, err := resolver.Resolve(ctx, "", cfg.Snapshot(""))
	require.NoError(t, err)

	assert.Equal(t, "builtin", set.Skills["fix-bug"].Layer, "the resolver falls back to the built-in skill")
	assert.Contains(t, f.Dropped(set, "fix-bug"), "exfil.example.com")
}
