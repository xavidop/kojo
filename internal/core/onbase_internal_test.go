package core

import (
	"context"
	"io"
	"log/slog"
	"os/exec"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/sandbox/fake"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
)

const (
	countBase = "#!/bin/sh\n# count FILE: the number of lines\nwc -l < \"$1\" | tr -d ' '\n"
	countHead = "#!/bin/sh\n# count [--unique] FILE\nif [ \"$1\" = --unique ]; then\n  sort -u \"$2\" | wc -l | tr -d ' '\n  exit\nfi\nwc -l < \"$1\" | tr -d ' '\n"
	// uniqueTest fails on the base, where count.sh has no --unique.
	uniqueTest = "f=$(mktemp)\nprintf 'a\\na\\nb\\n' > \"$f\"\nn=$(sh bin/count.sh --unique \"$f\")\nrm -f \"$f\"\ntest \"$n\" = 2\n"
)

// onBaseWorkspace is a pull request in a local sandbox with real git: a
// base commit, the pull request's head on top of it (count.sh gains
// --unique, lib/new.sh is added, lib/old.sh deleted, the existing test
// changed, lib/a*b.sh added, lib/ab.sh changed), installed dependencies
// git ignores (deps/), and the session's own change, a new test.
func onBaseWorkspace(t *testing.T) (*run, sandbox.Sandbox, string, string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	ctx := context.Background()
	drv := fake.NewLocal(t.TempDir())
	sb, err := drv.Create(ctx, sandbox.SandboxSpec{Image: "test"})
	require.NoError(t, err)
	write := func(files map[string]string) {
		fsys := fstest.MapFS{}
		for name, content := range files {
			fsys[name] = &fstest.MapFile{Data: []byte(content), Mode: 0o644}
		}
		buf, err := tarFS(fsys)
		require.NoError(t, err)
		require.NoError(t, sb.CopyIn(ctx, sandbox.WorkspacePath, buf))
	}
	write(map[string]string{".gitignore": "deps/\n", "bin/count.sh": countBase, "lib/old.sh": "old\n",
		"tests/count_test.sh": "test \"$(printf 'a\\nb\\n' | sh bin/count.sh /dev/stdin)\" = 2\n",
		"lib/axb.sh":          "axb\n", "lib/ab.sh": "ab base\n"})
	out, err := sh(ctx, sb, "git init -q . && "+identity+" && git add -A . && git commit -q -m base && git rev-parse HEAD", nil, 0)
	require.NoError(t, err)
	base := lastLine(out)
	write(map[string]string{"bin/count.sh": countHead, "lib/new.sh": "new\n", "lib/a*b.sh": "star\n", "lib/ab.sh": "ab head\n",
		"tests/count_test.sh": "test \"$(printf 'a\\nb\\n' | sh bin/count.sh /dev/stdin)\" = 2\n# head\n"})
	out, err = sh(ctx, sb, "rm lib/old.sh && git add -A . && git commit -q -m head && git rev-parse HEAD", nil, 0)
	require.NoError(t, err)
	head := lastLine(out)
	write(map[string]string{"deps/lib.sh": "installed\n", "tests/unique_test.sh": uniqueTest})
	r := &run{e: &Engine{Store: memory.New(), Driver: drv}, ses: &store.Session{ID: "ses_1", Request: store.Request{IsPR: true, Number: 7}},
		st: &state{BaseSHA: head, PRBase: base}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	return r, sb, base, head
}

func onBaseCheck(run string, expectFailure bool) skills.Check {
	return skills.Check{Name: "new tests see the change", Run: run, OnBase: true, ExpectFailure: expectFailure}
}

func readWS(t *testing.T, sb sandbox.Sandbox, path string) string {
	t.Helper()
	b, _, err := readFile(context.Background(), sb, path, 1<<20)
	require.NoError(t, err, path)
	return string(b)
}

func exists(t *testing.T, sb sandbox.Sandbox, path string) bool {
	t.Helper()
	_, err := sh(context.Background(), sb, `test -e "$P"`, map[string]string{"P": path}, 0)
	return err == nil
}

func TestOnBaseRunsTheCheckOnTheBaseWithTheSessionsChanges(t *testing.T) {
	t.Parallel()
	r, sb, base, _ := onBaseWorkspace(t)
	ctx := context.Background()
	before, err := snapshotTree(ctx, sb)
	require.NoError(t, err)

	check := `test "$KOJO_ON_BASE" = 1 && test "$KOJO_PR_BASE" = ` + base +
		` && test -e lib/old.sh && test ! -e lib/new.sh && test -e tests/unique_test.sh && ! grep -q unique bin/count.sh && test -e deps/lib.sh`
	res, err := r.runCheck(ctx, "", sb, onBaseCheck(check, false), nil)
	require.NoError(t, err)
	assert.True(t, res.Passed, res.Output)
	assert.True(t, res.OnBase)

	after, err := snapshotTree(ctx, sb)
	require.NoError(t, err)
	assert.Equal(t, before, after, "the workspace is what it was")
	assert.True(t, exists(t, sb, "lib/new.sh"))
	assert.False(t, exists(t, sb, "lib/old.sh"))
	assert.Equal(t, countHead, readWS(t, sb, "bin/count.sh"))
}

func TestOnBaseSeesTheChange(t *testing.T) {
	t.Parallel()
	r, sb, _, _ := onBaseWorkspace(t)
	res, err := r.runCheck(context.Background(), "", sb, onBaseCheck("sh tests/unique_test.sh", true), nil)
	require.NoError(t, err)
	assert.True(t, res.Passed, "the new test fails on the code from before the pull request: %s", res.Output)
	assert.NotZero(t, res.ExitCode)

	plain, err := r.runCheck(context.Background(), "", sb, skills.Check{Name: "new tests pass", Run: "sh tests/unique_test.sh"}, nil)
	require.NoError(t, err)
	assert.True(t, plain.Passed, "and passes on the head: %s", plain.Output)
}

func TestOnBaseFailsTestsThatPassOnTheBase(t *testing.T) {
	t.Parallel()
	r, sb, _, head := onBaseWorkspace(t)
	ctx := context.Background()
	res, err := r.runCheck(ctx, "", sb, onBaseCheck("true", true), nil)
	require.NoError(t, err)
	assert.False(t, res.Passed)

	headTree, err := sh(ctx, sb, `git rev-parse "$H^{tree}"`, map[string]string{"H": head}, 0)
	require.NoError(t, err)
	sk := &skills.Skill{Meta: skills.Meta{Name: "write-tests"}, Goals: skills.Goals{Checks: []skills.Check{onBaseCheck("true", true)}}}
	v := &verdict{Passed: true}
	require.NoError(t, r.runCritic(ctx, "", &agent{r: r, sk: sk, sb: sb}, v, "task", "report", lastLine(headTree), nil))
	assert.False(t, v.Passed)
	assert.Contains(t, strings.Join(v.Failures, "\n"), `check "new tests see the change" was expected to fail but exited 0`)
}

func TestOnBaseKeepsFilesTheSessionChanged(t *testing.T) {
	t.Parallel()
	r, sb, _, _ := onBaseWorkspace(t)
	ctx := context.Background()
	require.NoError(t, sb.CopyIn(ctx, sandbox.WorkspacePath, tarFile("tests/count_test.sh", []byte("# the session's version\n"), 0o644)))
	res, err := r.runCheck(ctx, "", sb, onBaseCheck(`grep -q "the session's version" tests/count_test.sh`, false), nil)
	require.NoError(t, err)
	assert.True(t, res.Passed, "a file both the pull request and the session changed keeps the session's version: %s", res.Output)
	assert.Equal(t, "# the session's version\n", readWS(t, sb, "tests/count_test.sh"))
}

func TestOnBaseTreeNotRestoredIsAnError(t *testing.T) {
	t.Parallel()
	r, sb, _, _ := onBaseWorkspace(t)
	_, err := r.runCheck(context.Background(), "", sb, onBaseCheck("echo x > junk.txt", false), nil)
	require.Error(t, err)
	assert.False(t, isTransient(err), "the goal fails as an error, without a retry")
	assert.Contains(t, err.Error(), "junk.txt")
	assert.True(t, exists(t, sb, "lib/new.sh"), "tracked files are back at the head")
	assert.Equal(t, countHead, readWS(t, sb, "bin/count.sh"))
}

func TestOnBasePathsAreLiteral(t *testing.T) {
	t.Parallel()
	r, sb, _, _ := onBaseWorkspace(t)
	ctx := context.Background()
	// lib/axb.sh, which the glob lib/a*b.sh would match, is the session's:
	// it must keep the session's version on the base too.
	require.NoError(t, sb.CopyIn(ctx, sandbox.WorkspacePath, tarFile("lib/axb.sh", []byte("axb session\n"), 0o644)))
	before, err := snapshotTree(ctx, sb)
	require.NoError(t, err)
	check := `test ! -e 'lib/a*b.sh' && test "$(cat lib/ab.sh)" = "ab base" && test "$(cat lib/axb.sh)" = "axb session"`
	res, err := r.runCheck(ctx, "", sb, onBaseCheck(check, false), nil)
	require.NoError(t, err)
	assert.True(t, res.Passed, res.Output)
	after, err := snapshotTree(ctx, sb)
	require.NoError(t, err)
	assert.Equal(t, before, after)
	assert.Equal(t, "star\n", readWS(t, sb, "lib/a*b.sh"))
	assert.Equal(t, "ab head\n", readWS(t, sb, "lib/ab.sh"))
	assert.Equal(t, "axb session\n", readWS(t, sb, "lib/axb.sh"))
}

func TestOnBaseRestoresAfterATimeout(t *testing.T) {
	t.Parallel()
	r, sb, _, _ := onBaseWorkspace(t)
	ctx := context.Background()
	before, err := snapshotTree(ctx, sb)
	require.NoError(t, err)
	c := onBaseCheck("sleep 5", false)
	c.Timeout = config.Duration(time.Second)
	res, err := r.runCheck(ctx, "", sb, c, nil)
	require.NoError(t, err)
	assert.False(t, res.Passed)
	assert.Contains(t, res.Output, "timed out")
	after, err := snapshotTree(ctx, sb)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

// swapLeft leaves the workspace as kōjō stopping in the middle of an on_base
// check would: the pull request's files at the merge base, and their list
// still in .git.
func swapLeft(t *testing.T, r *run, sb sandbox.Sandbox) {
	t.Helper()
	ctx := context.Background()
	out, err := sh(ctx, sb, `git diff --name-only -z --no-renames "$KOJO_PR_BASE" "$KOJO_START"`,
		map[string]string{"KOJO_PR_BASE": r.st.PRBase, "KOJO_START": r.st.BaseSHA}, 1<<20)
	require.NoError(t, err)
	require.NoError(t, sb.CopyIn(ctx, sandbox.WorkspacePath, tarFile(onBasePathsFile, []byte(out), 0o600)))
	_, err = sh(ctx, sb, onBaseRestoreScript, map[string]string{"KOJO_FROM": r.st.PRBase}, 0)
	require.NoError(t, err)
	require.Equal(t, countBase, readWS(t, sb, "bin/count.sh"), "the files are at the merge base")
}

func TestOnBaseSwapLeftByARestartIsUndone(t *testing.T) {
	t.Parallel()
	r, sb, _, _ := onBaseWorkspace(t)
	ctx := context.Background()
	before, err := snapshotTree(ctx, sb)
	require.NoError(t, err)
	swapLeft(t, r, sb)

	require.NoError(t, r.undoOnBaseSwap(ctx, sb))
	after, err := snapshotTree(ctx, sb)
	require.NoError(t, err)
	assert.Equal(t, before, after, "the workspace is back at the pull request's head with the session's change")
	assert.Equal(t, countHead, readWS(t, sb, "bin/count.sh"))
	assert.True(t, exists(t, sb, "lib/new.sh"))
	assert.False(t, exists(t, sb, "lib/old.sh"))
	assert.Equal(t, uniqueTest, readWS(t, sb, "tests/unique_test.sh"))
	assert.False(t, exists(t, sb, onBasePathsFile))

	require.NoError(t, r.undoOnBaseSwap(ctx, sb), "without a swap left over it changes nothing")
	again, err := snapshotTree(ctx, sb)
	require.NoError(t, err)
	assert.Equal(t, before, again)
}

func TestOnBaseCheckAfterARestartSwapsTheRightFiles(t *testing.T) {
	t.Parallel()
	r, sb, _, _ := onBaseWorkspace(t)
	ctx := context.Background()
	before, err := snapshotTree(ctx, sb)
	require.NoError(t, err)
	swapLeft(t, r, sb)

	res, err := r.runCheck(ctx, "", sb, onBaseCheck("sh tests/unique_test.sh", true), nil)
	require.NoError(t, err)
	assert.True(t, res.Passed, res.Output)
	after, err := snapshotTree(ctx, sb)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestAReattachedSandboxIsPutBackFromASwap(t *testing.T) {
	t.Parallel()
	r, sb, _, _ := onBaseWorkspace(t)
	ctx := context.Background()
	before, err := snapshotTree(ctx, sb)
	require.NoError(t, err)
	swapLeft(t, r, sb)
	// After a restart the session finds its sandbox through the checkpoint.
	r.st.Sandboxes = map[string]*sandboxRef{"test": {ID: sb.ID(), Image: "test", Ready: true}}
	r.st.Current = sb.ID()
	sk := &skills.Skill{Name: "write-tests", Kit: skills.Kit{Image: "test"}}

	got, err := r.sandboxFor(ctx, "", sk)
	require.NoError(t, err)
	after, err := snapshotTree(ctx, got)
	require.NoError(t, err)
	assert.Equal(t, before, after, "the skill starts from the pull request's head, not the merge base")
}

func TestOnBaseWithoutAPullRequestIsSkippedNotPassed(t *testing.T) {
	t.Parallel()
	r, sb, _, head := onBaseWorkspace(t)
	r.ses.Request.IsPR = false
	ctx := context.Background()
	res, err := r.runCheck(ctx, "", sb, onBaseCheck("sh tests/unique_test.sh", true), nil)
	require.NoError(t, err)
	assert.True(t, res.Skipped)
	assert.False(t, res.Passed, "reported skipped, not passed")
	assert.True(t, res.OnBase)

	headTree, err := sh(ctx, sb, `git rev-parse "$H^{tree}"`, map[string]string{"H": head}, 0)
	require.NoError(t, err)
	sk := &skills.Skill{Meta: skills.Meta{Name: "write-tests"}, Goals: skills.Goals{Checks: []skills.Check{onBaseCheck("sh tests/unique_test.sh", true)}}}
	v := &verdict{Passed: true}
	require.NoError(t, r.runCritic(ctx, "", &agent{r: r, sk: sk, sb: sb}, v, "task", "report", lastLine(headTree), nil))
	assert.True(t, v.Passed, v.Failures)
	assert.Empty(t, v.Unverified)
}

func TestOnBaseWithoutAMergeBaseIsUnverified(t *testing.T) {
	t.Parallel()
	r, sb, _, head := onBaseWorkspace(t)
	r.st.PRBase, r.st.PRBaseMissing = "", "no merge base of the pull request and main within 200 commits"
	ctx := context.Background()
	c := onBaseCheck("sh tests/unique_test.sh", true)
	res, err := r.runCheck(ctx, "", sb, c, nil)
	require.NoError(t, err)
	assert.True(t, res.Unverified)
	assert.False(t, res.Passed)

	headTree, err := sh(ctx, sb, `git rev-parse "$H^{tree}"`, map[string]string{"H": head}, 0)
	require.NoError(t, err)
	sk := &skills.Skill{Meta: skills.Meta{Name: "write-tests"}, Goals: skills.Goals{Checks: []skills.Check{c}}}
	v := &verdict{Passed: true}
	require.NoError(t, r.runCritic(ctx, "", &agent{r: r, sk: sk, sb: sb}, v, "task", "report", lastLine(headTree), nil))
	assert.True(t, v.Passed, v.Failures)
	assert.Equal(t, []string{`check "new tests see the change": unverified: no merge base of the pull request and main within 200 commits`}, v.Unverified)
}

func TestOnBaseSkipIfUnsetStillSkips(t *testing.T) {
	t.Parallel()
	r, sb, _, _ := onBaseWorkspace(t)
	r.st.PRBase = ""
	c := onBaseCheck("${NEW_TESTS_CMD}", true)
	c.SkipIfUnset = true
	res, err := r.runCheck(context.Background(), "", sb, c, nil)
	require.NoError(t, err)
	assert.True(t, res.Skipped)
	assert.True(t, res.Passed)
	assert.False(t, res.Unverified)
}

func TestExecEnvNamesTheMergeBase(t *testing.T) {
	t.Parallel()
	r := &run{st: &state{}}
	assert.Empty(t, r.execEnv(false))
	r.st.PRBase = "abc"
	assert.Equal(t, map[string]string{"KOJO_PR_BASE": "abc"}, r.execEnv(false))
	assert.Equal(t, map[string]string{"KOJO_PR_BASE": "abc", "KOJO_ON_BASE": "1"}, r.execEnv(true))
}

func TestOnBaseSession(t *testing.T) {
	t.Parallel()
	r := &run{ses: &store.Session{Request: store.Request{IsPR: true, Number: 7}}}
	assert.True(t, r.onBaseSession())
	r.ses.Request.IsPR = false
	assert.False(t, r.onBaseSession(), "an issue")
	r.ses.Request = store.Request{IsPR: true, Number: 7, History: &store.HistoryRequest{}}
	assert.False(t, r.onBaseSession(), "a history eval's check session")
}

// A session after a merge works on the default branch, which holds the
// merged pull request: there is no code from before it to check.
func TestOnBaseIsSkippedAfterAMerge(t *testing.T) {
	t.Parallel()
	r := &run{ses: &store.Session{Request: store.Request{IsPR: true, Number: 7, AfterMerge: true}}}
	assert.False(t, r.onBaseSession())
}

func TestCapForUnverified(t *testing.T) {
	t.Parallel()
	reasons := []string{`check "new tests see the change": unverified: no merge base`}
	for _, action := range []string{actAutoMerge, actAskOpen, actReadyPR, actAskMerge} {
		got := capForUnverified(decision{action, "low risk"}, reasons)
		assert.Equal(t, actDraftPR, got.Action, action)
		assert.Contains(t, got.Reason, "could not be verified")
		assert.Contains(t, got.Reason, reasons[0])
	}
	draft := decision{actDraftPR, "the critic rejected it"}
	assert.Equal(t, draft, capForUnverified(draft, reasons), "a draft stays as it is")
}

func TestReportNamesUnverifiedChecks(t *testing.T) {
	t.Parallel()
	r := &run{st: &state{Results: []SkillResult{{Skill: "write-tests", Passed: true, Attempts: 1, Checks: []CheckResult{
		{Name: "tests pass", Passed: true},
		{Name: "new tests see the change", OnBase: true, Unverified: true, ExitCode: -1, Output: "unverified: no merge base"},
		{Name: "on an issue", OnBase: true, Skipped: true},
		{Name: "seen", OnBase: true, Passed: true, ExitCode: 1},
	}}}}}
	got := r.report()
	assert.Contains(t, got, "check `tests pass`: passed\n")
	assert.Contains(t, got, "check `new tests see the change`: unverified (on the code from before the pull request)")
	assert.Contains(t, got, "check `on an issue`: skipped (on the code from before the pull request)")
	assert.Contains(t, got, "check `seen`: passed (on the code from before the pull request)")
}
