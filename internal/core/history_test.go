package core_test

import (
	"context"
	"fmt"
	"maps"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
	"github.com/xavidop/kojo/internal/surfaces/forge/forgetest"
)

// histForge is the fake forge with one repository that can really be
// fetched: its clone URL is a file:// URL with a host, so the core's
// policies name a host as they would for a real forge.
type histForge struct {
	*forgetest.Fake
	dir string
}

func (f *histForge) GetRepo(ctx context.Context, repo forge.Repo) (*forge.RepoInfo, error) {
	info, err := f.Fake.GetRepo(ctx, repo)
	if err != nil {
		return nil, err
	}
	c := *info
	c.CloneURL = "file://forge.test" + f.dir
	return &c, nil
}

const histRepoID = "forgejo/acme/calc"

// histRepo is a repository whose history holds a fix: base is the commit
// before it, fix the commit of the fix on its branch, merge the merge
// commit, later a commit after it. Tags v1 (base) and v2 (merge) and the
// pull request's ref point around the fix.
type histRepo struct {
	dir                     string
	base, fix, merge, later string
}

const (
	calcBuggy = "add() { echo $(( $1 - $2 )); }\n"
	calcFixed = "add() { echo $(( $1 + $2 )); }\n"
	runTests  = "#!/bin/sh\nstatus=0\nfor t in tests/test_*.sh; do sh \"$t\" || status=1; done\nexit $status\n"
	addTest   = ". ./calc.sh\n[ \"$(add 3 2)\" = 5 ] || { echo \"add 3 2 is $(add 3 2)\"; exit 1; }\n"
)

// newHistRepoWith makes the repository the history evals mine: a buggy
// add, a merged fix with its test, and in the first commit also the files
// extra.
func newHistRepoWith(t *testing.T, extra map[string]string) *histRepo {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed: the history eval tests did not run")
	}
	r := &histRepo{dir: t.TempDir()}
	files := map[string]string{"calc.sh": calcBuggy, "tests/run.sh": runTests,
		"tests/test_ok.sh": "exit 0\n", "AGENTS.md": "EARLY-AGENTS: keep functions small.\n"}
	maps.Copy(files, extra)
	writeFiles(t, r.dir, files)
	git(t, r.dir, "init", "-q", "-b", "main")
	git(t, r.dir, "add", "-A")
	git(t, r.dir, "commit", "-q", "-m", "calc")
	r.base = git(t, r.dir, "rev-parse", "HEAD")
	git(t, r.dir, "tag", "v1")
	git(t, r.dir, "checkout", "-q", "-b", "fix-add")
	writeFiles(t, r.dir, map[string]string{"calc.sh": calcFixed, "tests/test_add.sh": addTest})
	git(t, r.dir, "add", "-A")
	git(t, r.dir, "commit", "-q", "-m", "fix add")
	r.fix = git(t, r.dir, "rev-parse", "HEAD")
	git(t, r.dir, "update-ref", "refs/pull/2/head", "HEAD")
	git(t, r.dir, "checkout", "-q", "main")
	git(t, r.dir, "merge", "-q", "--no-ff", "-m", "Merge #2", "fix-add")
	r.merge = git(t, r.dir, "rev-parse", "HEAD")
	git(t, r.dir, "tag", "v2")
	writeFiles(t, r.dir, map[string]string{"AGENTS.md": "LATER-AGENTS: add() was fixed in #2.\n"})
	git(t, r.dir, "commit", "-q", "-am", "later")
	r.later = git(t, r.dir, "rev-parse", "HEAD")
	return r
}

// histSetup is a forge where issue #1 was fixed by pull request #2, opened
// at cutoff and merged an hour later, around which other things happened.
type histSetup struct {
	repo   *histRepo
	f      *histForge
	cutoff time.Time
}

func newHistSetup(t *testing.T) *histSetup {
	t.Helper()
	return newHistSetupWith(t, nil)
}

// newHistSetupWith is newHistSetup whose repository's first commit also
// has the files extra.
func newHistSetupWith(t *testing.T, extra map[string]string) *histSetup {
	t.Helper()
	r := newHistRepoWith(t, extra)
	fake := forgetest.New("forgejo")
	id := fake.AddRepo("acme/calc", "main", map[string]string{"AGENTS.md": "LATER-AGENTS: the default branch today.\n",
		".factory/memory/notes.md": "LATER-KNOWLEDGE: add() was fixed.\n"})
	f := &histForge{Fake: fake, dir: r.dir}
	cutoff := time.Now().Add(-24 * time.Hour).Truncate(time.Second)
	at := func(d time.Duration) { t0 := cutoff.Add(d); fake.SetClock(func() time.Time { return t0 }) }
	for _, b := range []string{"fix-add", "other", "early", "late"} {
		fake.SeedCommit(id, b, "seed "+b, nil)
	}
	fake.AddIssue(id, forge.Issue{Number: 1, Title: "add subtracts", Body: "add 3 2 prints 1", State: "closed",
		CreatedAt: cutoff.Add(-48 * time.Hour), UpdatedAt: cutoff.Add(2 * time.Hour)})
	at(-time.Hour)
	fake.AddComment(id, 1, "bob", "EARLY-COMMENT: it happens for every pair of numbers.")
	fake.AddPR(id, forge.PullRequest{Number: 2, Title: "Fix add", Body: "Fixes #1", Head: "fix-add", State: forge.PRMerged,
		CreatedAt: cutoff, UpdatedAt: cutoff.Add(time.Hour), MergedAt: cutoff.Add(time.Hour), MergeCommitSHA: r.merge, BaseSHA: r.base})
	at(2 * time.Hour)
	fake.AddComment(id, 1, "ana", "LATER-COMMENT: fixed by #2, the minus sign in add.")
	fake.AddIssue(id, forge.Issue{Number: 3, Title: "LATER-ISSUE: add is fine now", CreatedAt: cutoff.Add(3 * time.Hour)})
	fake.AddPR(id, forge.PullRequest{Number: 4, Title: "Rework calc", Body: "open at the cutoff", Head: "other", State: forge.PRMerged,
		CreatedAt: cutoff.Add(-5 * time.Hour), UpdatedAt: cutoff.Add(4 * time.Hour), MergedAt: cutoff.Add(4 * time.Hour), MergeCommitSHA: r.later})
	fake.AddPR(id, forge.PullRequest{Number: 5, Title: "Add the test runner", Head: "early", State: forge.PRMerged,
		CreatedAt: cutoff.Add(-10 * time.Hour), UpdatedAt: cutoff.Add(-9 * time.Hour), MergedAt: cutoff.Add(-9 * time.Hour), MergeCommitSHA: r.base})
	fake.SetPRDiff(id, 5, "diff --git a/tests/run.sh b/tests/run.sh\nnew file mode 100644\n--- /dev/null\n+++ b/tests/run.sh\n@@ -0,0 +1 @@\n+EARLY-DIFF\n")
	fake.AddPR(id, forge.PullRequest{Number: 6, Title: "LATER-PR", Head: "late", CreatedAt: cutoff.Add(5 * time.Hour)})
	fake.SetClock(time.Now)
	return &histSetup{repo: r, f: f, cutoff: cutoff}
}

const replaySkill = `---
name: replay-bug
description: Fix a bug from an issue.
model_tier: strong
tools: [get_issue, list_issues, list_pull_requests, get_pr, get_pr_diff, exec, edit_file, memory_search, set_output, comment]
outputs: [TEST_CMD]
---

Fix the bug the issue describes.
`

const replayGoals = `max_attempts: 1
checks:
  - name: tests pass
    run: ${TEST_CMD}
judge:
  rubric: |
    - The fix is minimal.
`

// The kit reaches the forge itself and a package registry, and names the
// forge's credential.
const replayKit = `egress:
  allow: [registry.npmjs.org, forge.test, "*.forge.test"]
credentials:
  - name: forgejo
    hosts: [forge.test]
`

// The subagent looks everywhere the fix could be, then fixes the bug. A
// prompt that holds anything from after the cutoff gets the leak recording.
func replayRecordings(r *histRepo) string {
	look := fmt.Sprintf(`git rev-list --all; echo ---; git for-each-ref; echo ---; git tag -l; echo ---; git remote -v; echo ---; ls .git; echo ---; `+
		`for s in %s %s %s; do git cat-file -e $s 2>/dev/null && echo HAS-$s || echo NO-$s; done; echo ---; cat .git/config`,
		r.merge, r.fix, r.later)
	return `
- purpose: "subagent:*"
  match: LATER-
  repeat_last: true
  turns:
    - text: LEAKED
- purpose: subagent:replay-bug
  turns:
    - tool_calls:
        - { name: get_issue, input: { number: 1 } }
        - { name: list_issues, input: { state: all } }
        - { name: list_pull_requests, input: { state: all } }
        - { name: get_pr, input: { number: 2 } }
        - { name: get_issue, input: { number: 2 } }
        - { name: get_pr_diff, input: { number: 4 } }
        - { name: get_pr_diff, input: { number: 5 } }
        - { name: memory_search, input: { query: "add subtracts" } }
        - { name: comment, input: { body: "working on it" } }
        - { name: exec, input: { command: ` + yamlQuote(look) + ` } }
    - tool_calls:
        - { name: edit_file, input: { path: calc.sh, old_string: "$1 - $2", new_string: "$1 + $2" } }
        - { name: set_output, input: { name: TEST_CMD, value: "sh tests/run.sh" } }
    - text: "Fixed add."
- purpose: judge:replay-bug
  turns:
    - json: { pass: true, unmet: [], feedback: "" }
`
}

func yamlQuote(s string) string {
	return `"` + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `"`, `\"`) + `"`
}

func (s *histSetup) harness(t *testing.T, recordings string) *harness {
	t.Helper()
	h := newHarness(t, recordings, map[string]forge.Forge{"forgejo": s.f}, nil)
	ctx := context.Background()
	putRepos(t, h, map[string]config.RepoEntry{histRepoID: {Enabled: true}})
	_, err := h.cfg.Put(ctx, store.ScopeOrg, config.ObjEgress, config.EgressLimits{
		AllowedHosts: []string{"registry.npmjs.org", "forge.test", "*.forge.test"}, AllowedCredentials: []string{"forgejo"}}, "test", "")
	require.NoError(t, err)
	h.putSkill("replay-bug", map[string]string{"SKILL.md": replaySkill, "goals.yaml": replayGoals, "kit.yaml": replayKit})
	// Team memory from before the fix was opened, and from after.
	for _, m := range []store.Memory{
		{Repo: histRepoID, Topic: "calc", Content: "EARLY-MEMORY: add subtracts numbers in calc.sh", CreatedAt: s.cutoff.Add(-72 * time.Hour)},
		{Repo: histRepoID, Topic: "calc", Content: "LATER-MEMORY: add subtracts was fixed by flipping the sign", CreatedAt: s.cutoff.Add(2 * time.Hour)},
	} {
		require.NoError(t, h.store.AddMemory(ctx, &m))
	}
	return h
}

func (s *histSetup) request(h *store.HistoryRequest) store.Request {
	return store.Request{Surface: "eval", Kind: store.KindEval, Repo: histRepoID, Skill: "replay-bug", Number: 1,
		Title: "add subtracts", Text: "add 3 2 prints 1", DryRun: true, Actor: store.Actor{ID: "ana", Trusted: true}, History: h}
}

func stepByName(h *harness, id string, kind store.StepKind, name string) []store.Step {
	var out []store.Step
	for _, st := range h.steps(id) {
		if st.Kind == kind && st.Name == name {
			out = append(out, st)
		}
	}
	return out
}

func TestHistorySessionCannotSeeTheFix(t *testing.T) {
	s := newHistSetup(t)
	r := s.repo
	h := s.harness(t, replayRecordings(r))
	ctx := context.Background()

	ses, err := h.engine.Submit(ctx, s.request(&store.HistoryRequest{FixPR: 2, FixSHA: r.merge, BaseSHA: r.base, PRBaseSHA: r.base, Cutoff: s.cutoff}))
	require.NoError(t, err)
	h.drain()

	got := h.session(ses.ID)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	assert.Equal(t, "Fixed add.", got.Result.Summary, "nothing from after the cutoff reached the subagent's prompt (AGENTS.md, .factory/memory, team memory)")
	assert.Equal(t, "dry_run", got.Result.Outcome)
	assert.Contains(t, got.Result.Diff, "+add() { echo $(( $1 + $2 )); }")

	// The workspace holds the commit before the fix and its ancestors only.
	execs := toolOutputs(h, ses.ID, "exec")
	require.NotEmpty(t, execs)
	look := execs[0]
	assert.Contains(t, look, r.base)
	for _, sha := range []string{r.fix, r.merge, r.later} {
		assert.Contains(t, look, "NO-"+sha, "no object of %s", sha)
		assert.NotContains(t, look, "HAS-"+sha)
	}
	parts := strings.Split(look, "---")
	require.GreaterOrEqual(t, len(parts), 7, look)
	assert.NotContains(t, parts[1], "refs/tags", "no tags")
	assert.NotContains(t, parts[1], "refs/remotes")
	assert.NotContains(t, parts[1], "refs/pull")
	assert.Equal(t, `\n`, strings.ReplaceAll(parts[2], " ", ""), "git tag -l lists nothing")
	assert.Equal(t, `\n`, strings.ReplaceAll(parts[3], " ", ""), "no remote")
	assert.NotContains(t, parts[4], "FETCH_HEAD")
	assert.NotContains(t, parts[6], "forge.test", ".git/config names no remote")

	// The forge tools see the forge as it was when the fix was opened.
	tools := map[string][]store.Step{}
	for _, st := range h.steps(ses.ID) {
		if st.Kind == store.StepTool {
			tools[st.Name] = append(tools[st.Name], st)
		}
	}
	issue := string(tools["get_issue"][0].Output)
	assert.Contains(t, issue, "EARLY-COMMENT")
	assert.NotContains(t, issue, "LATER-COMMENT")
	assert.Contains(t, issue, `"state":"open"`, "the issue was open then")
	assert.Contains(t, tools["get_issue"][1].Error, "not found", "the fix's pull request is not an issue either")
	listed := string(tools["list_issues"][0].Output)
	assert.Contains(t, listed, "add subtracts")
	assert.NotContains(t, listed, "LATER-ISSUE")
	prs := string(tools["list_pull_requests"][0].Output)
	assert.NotContains(t, prs, `"number":2,`, "never the fix")
	assert.NotContains(t, prs, "LATER-PR")
	assert.Contains(t, prs, `"number":4`)
	assert.Contains(t, prs, `"number":5`)
	assert.Contains(t, tools["get_pr"][0].Error, "not found")
	diffs := tools["get_pr_diff"]
	require.Len(t, diffs, 2)
	assert.Contains(t, diffs[0].Error, "not merged at this point", "a pull request merged after the cutoff shows no diff")
	assert.Contains(t, string(diffs[1].Output), "EARLY-DIFF")
	mem := string(tools["memory_search"][0].Output)
	assert.Contains(t, mem, "EARLY-MEMORY")
	assert.NotContains(t, mem, "LATER-MEMORY")
	assert.Contains(t, string(tools["comment"][0].Output), "dry run")
	for _, c := range s.f.Calls() {
		assert.NotEqual(t, "Comment", c.Method, "nothing is posted")
	}

	// The forge is reachable only while the core fetches: every other
	// policy leaves out its host, the kit's wildcard for it and its
	// credential. The registry the kit allows stays.
	var fetches, others int
	for _, p := range h.driver.Policies() {
		forgeHost := slices.ContainsFunc(p.Policy.EgressAllow, func(e string) bool { return strings.Contains(e, "forge.test") })
		if forgeHost {
			fetches++
			assert.Equal(t, []string{"forge.test"}, p.Policy.EgressAllow, "the fetch policy is the forge alone")
			continue
		}
		others++
		assert.Contains(t, p.Policy.EgressAllow, "registry.npmjs.org")
	}
	assert.Equal(t, 1, fetches)
	assert.Positive(t, others)
	last := h.driver.Policies()[len(h.driver.Policies())-1].Policy
	assert.Empty(t, last.Credentials, "the forge's credential is gone after the fetch")
	assert.NotContains(t, last.EgressAllow, "forge.test")
}

// A history eval is told the knowledge of its workspace, the commit before
// the fix, whether or not the repository keeps its knowledge in git: not
// the default branch's files, and no note file of today.
func TestAHistoryEvalKeepsItsWorkspacesKnowledge(t *testing.T) {
	s := newHistSetupWith(t, map[string]string{".factory/memory/notes.md": "EARLY-KNOWLEDGE: add() lives in calc.sh.\n"})
	r := s.repo
	s.f.SeedCommit(forge.Repo{Forge: "forgejo", Path: "acme/calc"}, "main", "a note on a source",
		[]forge.FileChange{{Path: ".factory/memory/sources/linear.md", Content: []byte("LATER-SOURCE: Linear holds the fix.\n")}})
	h := s.harness(t, replayRecordings(r))
	mw := watch(h)
	ctx := context.Background()
	_, err := h.cfg.Put(ctx, store.RepoScope(histRepoID), config.ObjKnowledge, config.KnowledgeSettings{Git: config.KnowledgeGitPR}, "test", "")
	require.NoError(t, err)

	ses, err := h.engine.Submit(ctx, s.request(&store.HistoryRequest{FixPR: 2, FixSHA: r.merge, BaseSHA: r.base, PRBaseSHA: r.base, Cutoff: s.cutoff}))
	require.NoError(t, err)
	h.drain()
	got := h.session(ses.ID)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	assert.Equal(t, "Fixed add.", got.Result.Summary, "nothing from after the cutoff reached the subagent's prompt")
	reqs := mw.requests("subagent:replay-bug")
	require.NotEmpty(t, reqs)
	assert.Contains(t, reqs[0].System, "## notes.md\n\nEARLY-KNOWLEDGE: add() lives in calc.sh.")
	for _, req := range reqs {
		assert.NotContains(t, req.System, "LATER-")
		assert.NotContains(t, req.System, "sources/linear.md")
	}
}

func TestHistoryRequestsAreChecked(t *testing.T) {
	s := newHistSetup(t)
	h := s.harness(t, replayRecordings(s.repo))
	ctx := context.Background()
	good := &store.HistoryRequest{FixPR: 2, FixSHA: s.repo.merge, BaseSHA: s.repo.base, Cutoff: s.cutoff}
	cases := map[string]func(*store.Request){
		"not a dry run":   func(r *store.Request) { r.DryRun = false },
		"untrusted":       func(r *store.Request) { r.Actor.Trusted = false },
		"no skill":        func(r *store.Request) { r.Skill = "" },
		"no base":         func(r *store.Request) { r.History.BaseSHA = "" },
		"short sha":       func(r *store.Request) { r.History.FixSHA = "abc" },
		"inputs":          func(r *store.Request) { r.Inputs = map[string]string{"X": "1"} },
		"check, no tests": func(r *store.Request) { r.History.Check = &store.HistoryCheck{TestCmd: "true"} },
		"check, bad path": func(r *store.Request) {
			r.History.Check = &store.HistoryCheck{TestCmd: "true", Tests: []string{"../etc/passwd"}}
		},
		"check, no command": func(r *store.Request) { r.History.Check = &store.HistoryCheck{Tests: []string{"t_test.go"}} },
	}
	for name, change := range cases {
		hc := *good
		req := s.request(&hc)
		change(&req)
		_, err := h.engine.Submit(ctx, req)
		assert.ErrorIs(t, err, core.ErrRejected, name)
	}
}

func TestHistoryCheckValidatesAndScores(t *testing.T) {
	s := newHistSetup(t)
	r := s.repo
	h := s.harness(t, replayRecordings(r))
	ctx := context.Background()
	check := &store.HistoryCheck{TestCmd: `sh tests/run.sh && printf '%s\n' "$KOJO_HIDDEN_TESTS" > /dev/null`, Tests: []string{"tests/test_add.sh"}, Code: []string{"calc.sh"}}

	// Validation: the merge commit's first parent is the commit before the
	// fix; the fix's test fails there and passes with the whole fix.
	ses, err := h.engine.Submit(ctx, store.Request{Surface: "eval", Kind: store.KindEval, Repo: histRepoID, Skill: "replay-bug", Number: 1,
		Title: "check", Text: "check", DryRun: true, Actor: store.Actor{ID: "ana", Trusted: true},
		History: &store.HistoryRequest{FixPR: 2, FixSHA: r.merge, PRBaseSHA: r.base, Cutoff: s.cutoff, Check: check}})
	require.NoError(t, err)
	h.drain()
	got := h.session(ses.ID)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	require.NotNil(t, got.Result.History)
	assert.Equal(t, r.base, got.Result.History.BaseSHA)
	require.Len(t, got.Result.History.Runs, 2)
	assert.NotZero(t, got.Result.History.Runs[0].ExitCode, "the fix's test fails without the fix")
	assert.Contains(t, got.Result.History.Runs[0].Output, "add 3 2 is 1")
	assert.Zero(t, got.Result.History.Runs[1].ExitCode, "and passes with it")
	assert.Zero(t, got.CostUSD, "a check calls no model")
	assert.Len(t, stepByName(h, ses.ID, store.StepExec, "test command"), 2, "each run is a step of the replay")
	assert.Empty(t, got.Sandboxes)

	// Scoring: a session's change, then the fix's tests over it.
	replay, err := h.engine.Submit(ctx, s.request(&store.HistoryRequest{FixPR: 2, FixSHA: r.merge, BaseSHA: r.base, Cutoff: s.cutoff}))
	require.NoError(t, err)
	h.drain()
	require.Equal(t, store.SessionSucceeded, h.session(replay.ID).Status)
	score := *check
	score.ResultOf = replay.ID
	scored, err := h.engine.Submit(ctx, store.Request{Surface: "eval", Kind: store.KindEval, Repo: histRepoID, Skill: "replay-bug", Number: 1,
		Title: "score", Text: "score", DryRun: true, Actor: store.Actor{ID: "ana", Trusted: true},
		History: &store.HistoryRequest{FixPR: 2, FixSHA: r.merge, BaseSHA: r.base, Cutoff: s.cutoff, Check: &score}})
	require.NoError(t, err)
	h.drain()
	sc := h.session(scored.ID)
	require.Equal(t, store.SessionSucceeded, sc.Status, sc.Error)
	require.Len(t, sc.Result.History.Runs, 1)
	assert.Zero(t, sc.Result.History.Runs[0].ExitCode)

	// The policies of the check sessions drop the forge after the fetch too.
	last := h.driver.Policies()[len(h.driver.Policies())-1].Policy
	assert.NotContains(t, last.EgressAllow, "forge.test")
}
