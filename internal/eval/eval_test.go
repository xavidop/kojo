package eval_test

import (
	"context"
	"encoding/json"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"strings"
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

func TestFixturesAreWellFormed(t *testing.T) {
	names := eval.Skills(evals.FS)
	require.NotEmpty(t, names)
	open := eval.Fixture(evals.FS)
	openForge := eval.FixtureForge(evals.FS)
	for _, skill := range names {
		cases, err := eval.Cases(evals.FS, skill)
		require.NoError(t, err, skill)
		for _, c := range cases {
			_, err := open(skill + "/" + c.Name)
			assert.NoError(t, err, "%s/%s has a repo", skill, c.Name)
			if c.Forge != nil {
				_, _, err := openForge(skill + "/" + c.Name)
				assert.NoError(t, err, "%s/%s: its forge builds", skill, c.Name)
			}
		}
	}
	_, err := eval.Cases(evals.FS, "no-such-skill")
	assert.Error(t, err)
	_, err = open("../../etc")
	assert.Error(t, err)
}

// Every case on a pull request that seeds the pull request's diff must have
// repo/ as the pull request's head: the engine makes the base commit by
// applying the diff in reverse, and a case whose diff does not apply would
// fail every run.
func TestPullRequestFixturesApplyInReverse(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed: the pull request fixtures were not checked")
	}
	open := eval.Fixture(evals.FS)
	openForge := eval.FixtureForge(evals.FS)
	checked := 0
	for _, skill := range eval.Skills(evals.FS) {
		cases, err := eval.Cases(evals.FS, skill)
		require.NoError(t, err, skill)
		for _, c := range cases {
			name := skill + "/" + c.Name
			if !c.IsPR() {
				continue
			}
			f, repo, err := openForge(name)
			require.NoError(t, err, name)
			diff, err := f.GetPRDiff(context.Background(), repo, c.Number)
			if err != nil || diff == "" {
				continue
			}
			fsys, err := open(name)
			require.NoError(t, err, name)
			dir := t.TempDir()
			require.NoError(t, os.CopyFS(dir, fsys), name)
			git := func(args ...string) {
				t.Helper()
				cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
				cmd.Dir = dir
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, "%s: git %v: %s", name, args, out)
			}
			git("init", "-q")
			git("add", "-A")
			git("commit", "-q", "-m", "head")
			patch := t.TempDir() + "/pr.diff"
			require.NoError(t, os.WriteFile(patch, []byte(diff), 0o600))
			git("apply", "--check", "-R", "--cached", patch)
			checked++
		}
	}
	assert.NotZero(t, checked, "at least one shipped case seeds a pull request's diff")
}

// A fixture may bring reference repositories: the directory references/,
// which the engine opens under its own name.
func TestFixtureReferences(t *testing.T) {
	open := eval.Fixture(evals.FS)
	cases, err := eval.Cases(evals.FS, "port-sdk")
	require.NoError(t, err)
	require.NotEmpty(t, cases)
	for _, c := range cases {
		require.True(t, c.References, "%s is a port: it needs a source", c.Name)
		refs, err := open("port-sdk/" + c.Name + "/references")
		require.NoError(t, err)
		_, err = fs.Stat(refs, "source")
		assert.NoError(t, err, "%s: the reference repository is called source", c.Name)
		_, err = fs.Stat(refs, "source.diff")
		assert.NoError(t, err, "%s: the change comes as a diff", c.Name)
	}

	plain, err := eval.Cases(evals.FS, "fix-bug")
	require.NoError(t, err)
	assert.False(t, plain[0].References)
	_, err = open("fix-bug/" + plain[0].Name + "/references")
	assert.Error(t, err, "a fixture without references has none to open")
	_, err = open("port-sdk/../fix-bug/references")
	assert.Error(t, err)
	_, err = open("port-sdk/references")
	assert.Error(t, err, "references belong to a case")
}

func TestSimilarity(t *testing.T) {
	a := "--- a/x\n+++ b/x\n@@\n-echo $(( total / size ))\n+echo $(( (total + size - 1) / size ))\n"
	assert.InDelta(t, 1.0, eval.Similarity(a, a), 1e-9)
	b := "--- a/x\n+++ b/x\n@@\n-echo $(( total / size ))\n+echo $(( total / size + 1 ))\n"
	assert.InDelta(t, 1.0/3, eval.Similarity(a, b), 1e-9)
	assert.Zero(t, eval.Similarity("", a))
}

// TestBuiltinSkillEvals replays the recorded model responses against every
// fixture: the same run `make eval` does, with no network and no keys. The
// sandbox is the fake driver's local mode, which really runs the commands.
func TestBuiltinSkillEvals(t *testing.T) {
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

	for _, skill := range eval.Skills(evals.FS) {
		t.Run(skill, func(t *testing.T) {
			run, err := runner.Run(ctx, skill, "", "test")
			require.NoError(t, err)
			assert.Equal(t, "done", run.Status)
			for _, c := range run.Cases {
				assert.True(t, c.Passed, "%s/%s: %s", skill, c.Name, c.Detail)
				assert.Equal(t, 1, c.Attempts, "%s/%s", skill, c.Name)
			}
			assert.InDelta(t, 1.0, run.PassRate, 1e-9)
			stored, err := st.GetEvalRun(ctx, run.ID)
			require.NoError(t, err)
			assert.Len(t, stored.Cases, len(run.Cases))
			if skill == "fix-bug" {
				assert.InDelta(t, 1.0, run.Cases[0].Similarity, 1e-9, "the replayed fix is the reference fix")
			}
			if skill == "write-tests" {
				// The new tests of a change in behaviour fail on the code
				// from before the pull request; a refactor has none.
				seen := map[string]core.CheckResult{}
				for _, c := range run.Cases {
					seen[c.Name] = criticCheck(t, st, c.SessionID, "new tests see the change")
				}
				unique := seen["unique-flag"]
				assert.True(t, unique.OnBase)
				assert.False(t, unique.Skipped)
				assert.True(t, unique.Passed, unique.Output)
				assert.NotZero(t, unique.ExitCode, "the new tests fail without the change")
				assert.True(t, seen["refactor"].Skipped, "a refactor records no NEW_TESTS_CMD")
			}
			if skill == "docs-sync" {
				// Only the docs the rename made untrue change; a change
				// that keeps them true changes nothing, and the operator's
				// docs check runs on both.
				diffs := map[string]string{}
				for _, c := range run.Cases {
					ses, err := st.GetSession(ctx, c.SessionID)
					require.NoError(t, err)
					require.NotNil(t, ses.Result, c.Name)
					diffs[c.Name] = ses.Result.Diff
					check := criticCheck(t, st, c.SessionID, "docs check")
					assert.False(t, check.Skipped, c.Name)
					assert.True(t, check.Passed, "%s: %s", c.Name, check.Output)
				}
				assert.Empty(t, diffs["nothing-to-update"])
				assert.Equal(t, []string{"README.md", "docs/usage.md"}, changedFiles(diffs["renamed-flag"]))
			}
			if skill == "daily-digest" {
				// The digest finds its pull requests by listing them.
				steps, err := st.ListSteps(ctx, run.Cases[0].SessionID)
				require.NoError(t, err)
				var listed string
				for _, s := range steps {
					if s.Kind != store.StepTool {
						continue
					}
					assert.Empty(t, s.Error, s.Name)
					if s.Name == "list_pull_requests" {
						listed += string(s.Output)
					}
				}
				assert.Contains(t, listed, `"number":57`, "merged in the last day")
				assert.Contains(t, listed, `"number":58`, "open")
			}
		})
	}
	cancel()
	<-done
	_ = store.ErrNotFound
}

// criticCheck is the named check of the last goal critic of a session.
func criticCheck(t *testing.T, st store.Store, sessionID, name string) core.CheckResult {
	t.Helper()
	steps, err := st.ListSteps(context.Background(), sessionID)
	require.NoError(t, err)
	var found *core.CheckResult
	for _, s := range steps {
		if s.Kind != store.StepCritic {
			continue
		}
		var v struct {
			Checks []core.CheckResult `json:"checks"`
		}
		require.NoError(t, json.Unmarshal(s.Output, &v))
		for i := range v.Checks {
			if v.Checks[i].Name == name {
				found = &v.Checks[i]
			}
		}
	}
	require.NotNil(t, found, "session %s has no check %q", sessionID, name)
	return *found
}

// changedFiles lists the files of a unified diff, in its order.
func changedFiles(diff string) []string {
	var out []string
	for _, line := range strings.Split(diff, "\n") {
		if rest, ok := strings.CutPrefix(line, "+++ b/"); ok {
			out = append(out, rest)
		}
	}
	return out
}
