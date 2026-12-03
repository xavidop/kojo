package eval_test

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	"github.com/xavidop/kojo/internal/surfaces/forge"
	"github.com/xavidop/kojo/internal/surfaces/forge/forgetest"
	builtin "github.com/xavidop/kojo/skills"
)

// gitForge is the fake forge whose repository is a git directory the
// sandbox fetches from, through a file:// URL with a host.
type gitForge struct {
	*forgetest.Fake
	dir string
}

func (f *gitForge) GetRepo(ctx context.Context, repo forge.Repo) (*forge.RepoInfo, error) {
	info, err := f.Fake.GetRepo(ctx, repo)
	if err != nil {
		return nil, err
	}
	c := *info
	c.CloneURL = "file://forge.test" + f.dir
	return &c, nil
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %s: %s", strings.Join(args, " "), out)
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		p := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	}
}

const (
	calc0 = "add() { echo $(( $1 - $2 )); }\nmul() { echo $(( $1 + $2 )); }\nneg() { echo $(( 0 - $1 )); }\n"
	runSh = "#!/bin/sh\nstatus=0\nfor t in tests/test_*.sh; do sh \"$t\" || status=1; done\nexit $status\n"
)

func check(fn, args, want string) string {
	return ". ./calc.sh\n[ \"$(" + fn + " " + args + ")\" = " + want + " ] || { echo \"" + fn + " " + args + " is $(" + fn + " " + args + ")\"; exit 1; }\n"
}

// history is a repository with four fixes on main: #2 (issue #1, merged
// with a merge commit), #4 (issue #3, squashed), #12 (issue #11, whose test
// passes without it) and #14 (issue #13, whose test fails with it), and
// pull requests mining leaves out.
type history struct {
	f    *gitForge
	repo forge.Repo
	dir  string
	// commit of each fix as merged, and the commit before it
	merged, before map[int]string
}

func newHistory(t *testing.T) *history {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed: the history eval tests did not run")
	}
	h := &history{dir: t.TempDir(), merged: map[int]string{}, before: map[int]string{}}
	d := h.dir
	write(t, d, map[string]string{"calc.sh": calc0, "tests/run.sh": runSh, "tests/test_neg.sh": check("neg", "2", "-2")})
	gitIn(t, d, "init", "-q", "-b", "main")
	gitIn(t, d, "add", "-A")
	gitIn(t, d, "commit", "-q", "-m", "calc")

	// #2 fixes add on a branch, merged with a merge commit.
	h.before[2] = gitIn(t, d, "rev-parse", "HEAD")
	gitIn(t, d, "checkout", "-q", "-b", "fix-add")
	write(t, d, map[string]string{"calc.sh": strings.Replace(calc0, "$1 - $2", "$1 + $2", 1), "tests/test_add.sh": check("add", "3 2", "5")})
	gitIn(t, d, "add", "-A")
	gitIn(t, d, "commit", "-q", "-m", "fix add")
	gitIn(t, d, "checkout", "-q", "main")
	gitIn(t, d, "merge", "-q", "--no-ff", "-m", "Merge #2", "fix-add")
	h.merged[2] = gitIn(t, d, "rev-parse", "HEAD")

	squash := func(n int, files map[string]string) {
		h.before[n] = gitIn(t, d, "rev-parse", "HEAD")
		write(t, d, files)
		gitIn(t, d, "add", "-A")
		gitIn(t, d, "commit", "-q", "-m", "squashed")
		h.merged[n] = gitIn(t, d, "rev-parse", "HEAD")
	}
	calc := func() string { b, _ := os.ReadFile(filepath.Join(d, "calc.sh")); return string(b) }
	squash(4, map[string]string{"calc.sh": strings.Replace(calc(), "mul() { echo $(( $1 + $2 )); }", "mul() { echo $(( $1 * $2 )); }", 1),
		"tests/test_mul.sh": check("mul", "3 4", "12")})
	squash(12, map[string]string{"calc.sh": calc() + "# neg of zero is zero\n", "tests/test_neg_zero.sh": check("neg", "0", "0")})
	squash(14, map[string]string{"calc.sh": calc() + "div() { echo 0; }\n", "tests/test_div.sh": check("div", "6 3", "2")})

	fk := forgetest.New("forgejo")
	h.repo = fk.AddRepo("acme/calc", "main", nil)
	h.f = &gitForge{Fake: fk, dir: d}
	t0 := time.Now().Add(-30 * 24 * time.Hour)
	issue := func(n int, title, body string) {
		fk.AddIssue(h.repo, forge.Issue{Number: n, Title: title, Body: body, State: "closed", CreatedAt: t0, UpdatedAt: t0.Add(time.Duration(n) * time.Hour)})
	}
	pr := func(n int, title, body string, merged time.Duration, diff string) {
		branch := "pr-" + title
		fk.SeedCommit(h.repo, branch, "seed", nil)
		fk.AddPR(h.repo, forge.PullRequest{Number: n, Title: title, Body: body, Head: branch, State: forge.PRMerged,
			CreatedAt: t0.Add(merged - time.Hour), UpdatedAt: t0.Add(merged), MergedAt: t0.Add(merged),
			MergeCommitSHA: firstNonEmpty(h.merged[n], h.merged[2]), BaseSHA: firstNonEmpty(h.before[n], h.before[2])})
		fk.SetPRDiff(h.repo, n, diff)
	}
	diff := func(n int) string { return gitIn(t, d, "diff", h.before[n], h.merged[n]) + "\n" }
	issue(1, "add subtracts", "add 3 2 prints 1")
	issue(3, "mul adds", "mul 3 4 prints 7")
	issue(7, "typo", "README typo")
	issue(9, "flaky", "a test is flaky")
	issue(11, "neg of zero", "is neg 0 zero?")
	issue(13, "no div", "there is no div")
	pr(2, "Fix add", "This fixes the sign.\n\nFixes #1", 2*time.Hour, diff(2))
	pr(4, "Fix mul", "Closes: #3", 4*time.Hour, diff(4))
	pr(5, "Refactor", "No issue here.", 5*time.Hour, diff(2))
	pr(6, "Fix both", "Fixes #1, fixes #3", 6*time.Hour, diff(2))
	pr(8, "Typo", "fixes #7", 8*time.Hour, "diff --git a/README.md b/README.md\n--- a/README.md\n+++ b/README.md\n@@ -1 +1 @@\n-teh\n+the\n")
	pr(10, "Deflake", "Resolves #9", 10*time.Hour, "diff --git a/tests/test_neg.sh b/tests/test_neg.sh\n--- a/tests/test_neg.sh\n+++ b/tests/test_neg.sh\n@@ -1 +1 @@\n-x\n+y\n")
	pr(12, "Neg of zero", "Fixes #11", 12*time.Hour, diff(12))
	pr(14, "Add div", "Fixes acme/calc#13", 14*time.Hour, diff(14))
	return h
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// The subagent fixes add as the fix did, and gets mul wrong in a way the
// existing tests do not notice.
const historyRecordings = `
- purpose: subagent:fix-bug
  match: add subtracts
  turns:
    - tool_calls:
        - { name: get_issue, input: { number: 1 } }
        - { name: edit_file, input: { path: calc.sh, old_string: "$1 - $2", new_string: "$1 + $2" } }
        - { name: set_output, input: { name: TEST_CMD, value: "sh tests/run.sh" } }
    - text: "Fixed add."
- purpose: subagent:fix-bug
  match: mul adds
  turns:
    - tool_calls:
        - { name: edit_file, input: { path: calc.sh, old_string: "mul() { echo $(( $1 + $2 )); }", new_string: "mul() { echo $(( $2 + $1 )); }" } }
        - { name: set_output, input: { name: TEST_CMD, value: "sh tests/run.sh" } }
    - text: "Fixed mul."
- purpose: judge:fix-bug
  repeat_last: true
  turns:
    - json: { pass: true, unmet: [], feedback: "" }
`

const testCmd = `sh tests/run.sh; status=$?; for f in $KOJO_HIDDEN_TESTS; do echo "hidden: $f"; done; exit $status`

type historyEnv struct {
	h      *history
	st     *memory.Store
	cfg    *config.Manager
	runner *eval.Runner
	engine *core.Engine
}

func newHistoryEnv(t *testing.T, budgets config.Budgets, workers int) *historyEnv {
	t.Helper()
	h := newHistory(t)
	ctx, cancel := context.WithCancel(context.Background())
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "rec.yaml"), []byte(historyRecordings), 0o644))
	price := &config.Price{InputPerMTok: 1000, OutputPerMTok: 1000}
	tiers := map[string]config.Tier{"fast": {Provider: "mock", Model: "replay", Price: price}, "strong": {Provider: "mock", Model: "replay", Price: price}}
	gw, err := models.New(ctx, models.Options{Config: config.Models{Recordings: dir, Tiers: tiers}, Logger: log, Getenv: func(string) string { return "" }})
	require.NoError(t, err)
	st := memory.New()
	cfg := config.NewManager(st, log)
	require.NoError(t, cfg.Load(ctx))
	boot := &config.Boot{Models: config.Models{Tiers: tiers}}
	boot.ApplyDefaults()
	require.NoError(t, cfg.Seed(ctx, boot, nil))
	if _, err = cfg.Put(ctx, store.ScopeOrg, config.ObjModels, config.ModelSettings{Tiers: tiers, Budgets: budgets}, "test", ""); !errors.Is(err, config.ErrUnchanged) {
		require.NoError(t, err)
	}
	_, err = cfg.Put(ctx, store.ScopeOrg, config.ObjRepos, config.Repos{Repos: map[string]config.RepoEntry{"forgejo/acme/calc": {Enabled: true}}}, "test", "")
	require.NoError(t, err)
	forges := map[string]forge.Forge{"forgejo": h.f}
	resolver, err := skills.NewResolver(builtin.FS, cfg, func(name string) (skills.RepoReader, bool) {
		f, ok := forges[name]
		return f, ok
	})
	require.NoError(t, err)
	engine := &core.Engine{Store: st, Config: cfg, Skills: resolver, Models: gw, Driver: fake.NewLocal(t.TempDir()), Forges: forges,
		DefaultImage: "test:image", Log: log, Workers: workers}
	done := make(chan struct{})
	go func() { defer close(done); _ = engine.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	runner := &eval.Runner{Engine: engine, Store: st, FS: evals.FS, Log: log, Models: "mock", Poll: 20 * time.Millisecond}
	return &historyEnv{h: h, st: st, cfg: cfg, runner: runner, engine: engine}
}

func (e *historyEnv) wait(t *testing.T, id, while string) *store.EvalRun {
	t.Helper()
	var run *store.EvalRun
	require.Eventually(t, func() bool {
		var err error
		run, err = e.st.GetEvalRun(context.Background(), id)
		require.NoError(t, err)
		return run.Status != while
	}, 2*time.Minute, 50*time.Millisecond)
	return run
}

func byIssue(run *store.EvalRun) map[int]store.EvalCase {
	out := map[int]store.EvalCase{}
	for _, c := range run.Cases {
		out[c.History.Issue] = c
	}
	return out
}

func TestHistoryEval(t *testing.T) {
	e := newHistoryEnv(t, config.Budgets{PerSessionUSD: 2, PerDayUSD: 100}, 2)
	ctx := context.Background()
	h := e.h

	id, err := e.runner.StartHistory(ctx, "fix-bug", store.HistoryRun{Repo: "forgejo/acme/calc", TestCmd: testCmd, Limit: 10,
		Since: time.Now().Add(-60 * 24 * time.Hour)}, "ana")
	require.NoError(t, err)
	run := e.wait(t, id, store.EvalValidating)
	require.Equal(t, store.EvalValidated, run.Status, run.History.Error)

	// Mining: four cases, and the pull requests left out with the reason.
	skipped := map[int]string{}
	for _, s := range run.History.Skipped {
		skipped[s.PR] = s.Reason
	}
	assert.Equal(t, map[int]string{5: "its description closes no issue", 6: "its description closes 2 issues",
		8: "it changes no test file", 10: "it changes only tests"}, skipped)
	assert.Equal(t, 8, run.History.Scanned)
	cases := byIssue(run)
	require.Len(t, cases, 4)
	assert.Equal(t, []string{"tests/test_add.sh"}, cases[1].History.Tests)
	assert.Equal(t, []string{"calc.sh"}, cases[1].History.Code)
	assert.Equal(t, 2, cases[1].History.PR)

	// Validation, without a model: the commit before each fix, and whether
	// its tests fail without it and pass with it.
	assert.Equal(t, store.CaseValid, cases[1].History.State, cases[1].History.Reason)
	assert.Equal(t, h.before[2], cases[1].History.BaseSHA, "a merge commit's first parent")
	assert.Equal(t, store.CaseValid, cases[3].History.State, cases[3].History.Reason)
	assert.Equal(t, h.before[4], cases[3].History.BaseSHA, "a squash commit's parent")
	assert.Equal(t, store.CaseInvalid, cases[11].History.State)
	assert.Equal(t, "the fix's tests pass without the fix", cases[11].History.Reason)
	assert.Equal(t, store.CaseInvalid, cases[13].History.State)
	assert.Contains(t, cases[13].History.Reason, "the fix's tests do not pass with the whole fix")
	assert.NotEmpty(t, cases[13].History.CheckSessionID)
	assert.Contains(t, cases[13].History.TestRun.Output, "div 6 3 is 0")
	spent, err := e.st.SpendSince(ctx, time.Time{})
	require.NoError(t, err)
	assert.Zero(t, spent, "validation calls no model")

	est := run.History.Estimate
	require.NotNil(t, est)
	assert.Empty(t, est.Problem)
	assert.Equal(t, 2, est.Cases)
	assert.InDelta(t, 4.0, est.MaxCostUSD, 1e-9, "two cases at the $2 per-session budget")
	assert.InDelta(t, 100.0, est.DailyCapUSD, 1e-9)

	// The confirmation carries the bound the person saw.
	_, err = e.runner.ConfirmHistory(ctx, id, 3, "ana")
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), "at most $4.00")
	confirmed, err := e.runner.ConfirmHistory(ctx, id, est.MaxCostUSD, "ana")
	require.NoError(t, err)
	assert.Equal(t, store.EvalRunning, confirmed.Status)
	_, err = e.runner.ConfirmHistory(ctx, id, est.MaxCostUSD, "ana")
	require.ErrorIs(t, err, core.ErrRejected, "a run is confirmed once")

	run = e.wait(t, id, store.EvalRunning)
	require.Equal(t, store.EvalDone, run.Status)
	assert.Equal(t, "ana", run.History.ConfirmedBy)
	cases = byIssue(run)

	add := cases[1]
	assert.Equal(t, store.CasePass, add.History.State, add.History.Reason)
	assert.True(t, add.Passed)
	require.NotNil(t, add.History.CriticPassed)
	assert.True(t, *add.History.CriticPassed)
	assert.InDelta(t, 1.0, add.Similarity, 1e-9, "the same change as the fix's")
	assert.Positive(t, add.CostUSD)
	assert.NotEmpty(t, add.SessionID)
	assert.NotEmpty(t, add.History.ScoreSessionID)
	assert.Contains(t, add.History.TestRun.Output, "hidden: tests/test_add.sh", "the fix's test files are offered to the command")

	mul := cases[3]
	assert.Equal(t, store.CaseFail, mul.History.State)
	assert.False(t, mul.Passed)
	require.NotNil(t, mul.History.CriticPassed)
	assert.True(t, *mul.History.CriticPassed, "the critic accepted it: only the fix's tests tell")
	assert.Contains(t, mul.History.Reason, "the fix's tests fail on the result")
	assert.Contains(t, mul.History.TestRun.Output, "mul 3 4 is 7", "the fix's test ran on the skill's result")
	assert.Less(t, mul.Similarity, 1.0)

	assert.InDelta(t, 0.5, run.PassRate, 1e-9, "invalid cases do not count")
	assert.InDelta(t, add.CostUSD+mul.CostUSD, run.CostUSD, 1e-9)
	assert.LessOrEqual(t, run.CostUSD, est.MaxCostUSD)

	// The skill's session never saw the fix: its workspace started at the
	// commit before it, and nothing was published.
	ses, err := e.st.GetSession(ctx, add.SessionID)
	require.NoError(t, err)
	assert.True(t, ses.Request.DryRun)
	assert.Equal(t, h.before[2], ses.Request.History.BaseSHA)
	assert.Equal(t, "add subtracts", ses.Request.Title)
	for _, c := range h.f.Calls() {
		t.Errorf("the forge was written to: %s", c.Method)
	}
}

func TestHistoryEvalLimitsAndConfirmation(t *testing.T) {
	e := newHistoryEnv(t, config.Budgets{}, 2)
	ctx := context.Background()
	spec := func(change func(*store.HistoryRun)) store.HistoryRun {
		s := store.HistoryRun{Repo: "forgejo/acme/calc", TestCmd: testCmd, Limit: 1, Since: time.Now().Add(-60 * 24 * time.Hour)}
		change(&s)
		return s
	}
	for name, s := range map[string]store.HistoryRun{
		"no limit":         spec(func(s *store.HistoryRun) { s.Limit = 0 }),
		"over the maximum": spec(func(s *store.HistoryRun) { s.Limit = eval.MaxHistoryCases + 1 }),
		"no test command":  spec(func(s *store.HistoryRun) { s.TestCmd = " " }),
		"not enabled":      spec(func(s *store.HistoryRun) { s.Repo = "forgejo/acme/other" }),
		"no forge":         spec(func(s *store.HistoryRun) { s.Repo = "gitlab/acme/calc" }),
		"not a repository": spec(func(s *store.HistoryRun) { s.Repo = "calc" }),
	} {
		_, err := e.runner.StartHistory(ctx, "fix-bug", s, "ana")
		assert.ErrorIs(t, err, core.ErrRejected, name)
	}
	_, err := e.runner.StartHistory(ctx, "no-such-skill", spec(func(*store.HistoryRun) {}), "ana")
	assert.ErrorIs(t, err, core.ErrRejected)
	_, err = e.runner.StartHistory(ctx, "triage", spec(func(*store.HistoryRun) {}), "ana")
	assert.ErrorIs(t, err, core.ErrRejected, "a skill that changes no code has nothing for the tests to judge")

	// The limit stops mining: the newest fix that can be a case.
	id, err := e.runner.StartHistory(ctx, "fix-bug", spec(func(*store.HistoryRun) {}), "ana")
	require.NoError(t, err)
	run := e.wait(t, id, store.EvalValidating)
	require.Len(t, run.Cases, 1)
	assert.Equal(t, 13, run.Cases[0].History.Issue)
	assert.Equal(t, store.CaseInvalid, run.Cases[0].History.State)
	assert.Contains(t, run.History.Estimate.Problem, "per-session budget", "without a budget nothing bounds the cost")
	_, err = e.runner.ConfirmHistory(ctx, id, 100, "ana")
	assert.ErrorIs(t, err, core.ErrRejected)

	// A tier without a price cannot be bounded either; nor can a run whose
	// cases are all invalid start.
	_, err = e.cfg.Put(ctx, store.ScopeOrg, config.ObjModels, config.ModelSettings{Budgets: config.Budgets{PerSessionUSD: 1},
		Tiers: map[string]config.Tier{"fast": {Provider: "mock", Model: "replay"}, "strong": {Provider: "mock", Model: "replay"}}}, "test", "")
	require.NoError(t, err)
	_, err = e.runner.ConfirmHistory(ctx, id, 100, "ana")
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), "no price")

	_, err = e.runner.ConfirmHistory(ctx, "evl_nope", 1, "ana")
	assert.ErrorIs(t, err, store.ErrNotFound)
}

// When the daily budget is spent, no further case starts, and a run cannot
// be confirmed.
func TestHistoryEvalRespectsTheDailyBudget(t *testing.T) {
	// One replayed call costs $0.12: the first case's session spends the
	// day's $0.20.
	e := newHistoryEnv(t, config.Budgets{PerSessionUSD: 1, PerDayUSD: 0.2}, 1)
	ctx := context.Background()
	start := func() string {
		id, err := e.runner.StartHistory(ctx, "fix-bug", store.HistoryRun{Repo: "forgejo/acme/calc", TestCmd: testCmd, Limit: 4,
			Since: time.Now().Add(-60 * 24 * time.Hour)}, "ana")
		require.NoError(t, err)
		run := e.wait(t, id, store.EvalValidating)
		require.Equal(t, 2, run.History.Estimate.Cases)
		return id
	}
	id := start()
	_, err := e.runner.ConfirmHistory(ctx, id, 2, "ana")
	require.NoError(t, err)
	run := e.wait(t, id, store.EvalRunning)
	require.Equal(t, store.EvalDone, run.Status)
	cases := byIssue(run)
	assert.NotEqual(t, store.CaseSkipped, cases[3].History.State, "the first case ran")
	assert.Equal(t, store.CaseSkipped, cases[1].History.State)
	assert.Contains(t, cases[1].History.Reason, "daily budget")
	assert.Empty(t, cases[1].SessionID, "no session was started for it")

	again := start()
	_, err = e.runner.ConfirmHistory(ctx, again, 2, "ana")
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), "daily budget")
}
