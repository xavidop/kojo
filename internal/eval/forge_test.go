package eval_test

import (
	"context"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/eval"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

const seededCase = `number: 7
forge:
  issues:
    - number: 3
      title: Old question
      author: chen
      labels: [question]
      state: closed
      opened: 90d
      body: How do I configure it?
      comments:
        - { author: lpetrov, age: 89d, body: See the README. }
        - { age: 2h, body: Closing, answered. }
    - number: 7
      title: Crash on empty input
      author: bea
      opened: 36h
      body: It crashes when the file is empty.
  pull_requests:
    - number: 9
      title: Handle empty input
      author: nadia
      state: merged
      opened: 30m
      diff: pr.diff
      comments:
        - { author: tomasz, age: 10m, body: Thanks! }
    - number: 10
      title: Try a streaming parser
      draft: true
      base: develop
`

func seededFS(caseYAML string) fstest.MapFS {
	return fstest.MapFS{
		"fixtures/triage/x/case.yaml":  {Data: []byte(caseYAML)},
		"fixtures/triage/x/pr.diff":    {Data: []byte("diff --git a/x b/x\n")},
		"fixtures/triage/x/repo/x.txt": {Data: []byte("x\n")},
	}
}

// A case seeds a forge with issues, pull requests and comments, its times
// counted back from when the forge is built.
func TestFixtureForge(t *testing.T) {
	fsys := seededFS(seededCase)
	cases, err := eval.Cases(fsys, "triage")
	require.NoError(t, err)
	require.Len(t, cases, 1)
	c := cases[0]
	assert.Equal(t, 7, c.Number)
	assert.False(t, c.IsPR())
	assert.Equal(t, "Crash on empty input\n\nIt crashes when the file is empty.", c.Task, "the task is the issue, as an event brings it")

	before := time.Now()
	f, repo, err := eval.FixtureForge(fsys)("triage/x")
	require.NoError(t, err)
	assert.Equal(t, forge.Repo{Forge: "fixture", Path: "triage/x"}, repo)
	ctx := context.Background()

	is, err := f.GetIssue(ctx, repo, 7)
	require.NoError(t, err)
	assert.Equal(t, "bea", is.Author)
	assert.Equal(t, "open", is.State)
	assert.WithinDuration(t, before.Add(-36*time.Hour), is.CreatedAt, time.Minute)
	assert.Equal(t, is.CreatedAt, is.UpdatedAt, "an issue without comments was last updated when it was opened")

	old, err := f.GetIssue(ctx, repo, 3)
	require.NoError(t, err)
	assert.Equal(t, "closed", old.State)
	assert.Equal(t, []string{"question"}, old.Labels)
	assert.WithinDuration(t, before.Add(-90*24*time.Hour), old.CreatedAt, time.Minute)
	assert.WithinDuration(t, before.Add(-2*time.Hour), old.UpdatedAt, time.Minute, "updated by its last comment")
	comments, err := f.ListComments(ctx, repo, 3)
	require.NoError(t, err)
	require.Len(t, comments, 2)
	assert.Equal(t, "lpetrov", comments[0].Author)
	assert.Equal(t, "alice", comments[1].Author, "a comment without an author is alice's")
	assert.WithinDuration(t, before.Add(-89*24*time.Hour), comments[0].CreatedAt, time.Minute)

	recent, err := f.ListIssues(ctx, repo, forge.ListIssuesOptions{State: "all", Since: before.Add(-24 * time.Hour)})
	require.NoError(t, err)
	require.Len(t, recent, 1, "pull requests are not issues, and #7 was opened 36 hours ago")
	assert.Equal(t, 3, recent[0].Number)

	pr, err := f.GetPR(ctx, repo, 9)
	require.NoError(t, err)
	assert.Equal(t, "merged", pr.State)
	assert.Equal(t, "patch-9", pr.Head)
	assert.Equal(t, "main", pr.Base)
	diff, err := f.GetPRDiff(ctx, repo, 9)
	require.NoError(t, err)
	assert.Equal(t, "diff --git a/x b/x\n", diff)
	side, err := f.GetIssue(ctx, repo, 9)
	require.NoError(t, err)
	assert.True(t, side.IsPR)
	assert.WithinDuration(t, before.Add(-30*time.Minute), side.CreatedAt, time.Minute)

	draft, err := f.GetPR(ctx, repo, 10)
	require.NoError(t, err)
	assert.True(t, draft.Draft)
	assert.Equal(t, "open", draft.State)
	assert.Equal(t, "develop", draft.Base)
	diff, err = f.GetPRDiff(ctx, repo, 10)
	require.NoError(t, err)
	assert.Empty(t, diff, "a pull request without a diff file has an empty diff")

	// The request is about a pull request when the number names one.
	prCase, err := eval.Cases(seededFS("number: 9\n"+seededCase[len("number: 7\n"):]), "triage")
	require.NoError(t, err)
	assert.True(t, prCase[0].IsPR())
	assert.Equal(t, "Handle empty input", prCase[0].Task, "a pull request without a body is its title")

	// A forge is built fresh each time: what a session does to it stays
	// with that session.
	again, _, err := eval.FixtureForge(fsys)("triage/x")
	require.NoError(t, err)
	assert.NotSame(t, f, again)
}

// list_pull_requests reads the seeded pull requests as a forge lists them:
// the most recently updated first, a merge or a later comment counting as
// an update, and merged told apart from closed.
func TestFixtureForgeListsPullRequests(t *testing.T) {
	fsys := seededFS(`number: 7
forge:
  issues:
    - { number: 7, title: Crash, opened: 4d }
  pull_requests:
    - number: 11
      title: Fix the crash
      body: "Fixes #7."
      author: nadia
      head: fix-crash
      state: merged
      opened: 3d
      closed: 6h
    - number: 12
      title: Retry uploads
      opened: 3d
      comments:
        - { age: 20h, body: Ping. }
    - number: 13
      title: Abandoned idea
      state: closed
      opened: 10d
      closed: 9d
    - number: 14
      title: Old merge
      state: merged
      opened: 40d
      closed: 30d
      comments:
        - { age: 2h, body: This broke the build. }
`)
	before := time.Now()
	f, repo, err := eval.FixtureForge(fsys)("triage/x")
	require.NoError(t, err)
	ctx := context.Background()
	list := func(opts forge.ListPullRequestsOptions) []forge.PullRequest {
		t.Helper()
		prs, err := f.ListPullRequests(ctx, repo, opts)
		require.NoError(t, err)
		return prs
	}
	numbers := func(prs []forge.PullRequest) []int {
		out := []int{}
		for _, pr := range prs {
			out = append(out, pr.Number)
		}
		return out
	}

	assert.Equal(t, []int{14, 11, 12, 13}, numbers(list(forge.ListPullRequestsOptions{State: "all"})))
	assert.Equal(t, []int{12}, numbers(list(forge.ListPullRequestsOptions{})))
	assert.Equal(t, []int{13}, numbers(list(forge.ListPullRequestsOptions{State: "closed"})))
	day := before.Add(-24 * time.Hour)
	assert.Equal(t, []int{14, 11, 12}, numbers(list(forge.ListPullRequestsOptions{State: "all", Since: day})))

	merged := list(forge.ListPullRequestsOptions{State: "merged", Since: day})
	require.Equal(t, []int{14, 11}, numbers(merged), "#14 was merged long ago but commented on today")
	fix := merged[1]
	assert.True(t, fix.Merged)
	assert.Equal(t, "Fixes #7.", fix.Body)
	assert.Equal(t, "nadia", fix.Author)
	assert.Equal(t, "fix-crash", fix.Head)
	assert.WithinDuration(t, before.Add(-3*24*time.Hour), fix.CreatedAt, time.Minute)
	assert.WithinDuration(t, before.Add(-6*time.Hour), fix.MergedAt, time.Minute)
	assert.Equal(t, fix.MergedAt, fix.UpdatedAt, "nothing happened after the merge")
	mainHead, ok := f.(interface {
		Branch(forge.Repo, string) (string, bool)
	}).Branch(repo, "main")
	require.True(t, ok)
	assert.Equal(t, mainHead, fix.BaseSHA)
	assert.Equal(t, fix.HeadSHA, fix.MergeCommitSHA)
	assert.NotEmpty(t, fix.HeadSHA)
	assert.WithinDuration(t, before.Add(-30*24*time.Hour), merged[0].MergedAt, time.Minute)
	assert.WithinDuration(t, before.Add(-2*time.Hour), merged[0].UpdatedAt, time.Minute)

	abandoned := list(forge.ListPullRequestsOptions{State: "closed"})[0]
	assert.False(t, abandoned.Merged)
	assert.True(t, abandoned.MergedAt.IsZero())
	assert.WithinDuration(t, before.Add(-9*24*time.Hour), abandoned.UpdatedAt, time.Minute)

	issues, err := f.ListIssues(ctx, repo, forge.ListIssuesOptions{State: "all"})
	require.NoError(t, err)
	assert.Equal(t, 7, issues[0].Number)
	assert.Len(t, issues, 1, "pull requests are still not issues")
}

func TestFixtureForgeWithoutSeed(t *testing.T) {
	fsys := fstest.MapFS{
		"fixtures/fix-bug/plain/case.yaml":  {Data: []byte("task: fix it\n")},
		"fixtures/fix-bug/plain/repo/x.txt": {Data: []byte("x\n")},
	}
	_, _, err := eval.FixtureForge(fsys)("fix-bug/plain")
	assert.ErrorIs(t, err, forge.ErrNotFound)
	for _, name := range []string{"fix-bug", "fix-bug/plain/repo", "../fix-bug/plain", "fix-bug/missing"} {
		_, _, err := eval.FixtureForge(fsys)(name)
		assert.Error(t, err, name)
		assert.NotErrorIs(t, err, forge.ErrNotFound, name)
	}
}

func TestForgeSeedErrors(t *testing.T) {
	for name, tc := range map[string]struct{ yaml, want string }{
		"no task and no number": {"forge:\n  issues: [{number: 1, title: a}]\n", "has no task"},
		"number not seeded":     {"task: t\nnumber: 2\nforge:\n  issues: [{number: 1, title: a}]\n", "number 2 is not an issue or pull request"},
		"number without forge":  {"task: t\nnumber: 2\n", "number 2 is not an issue or pull request"},
		"number used twice": {"task: t\nforge:\n  issues: [{number: 1, title: a}]\n  pull_requests: [{number: 1, title: b}]\n",
			"number 1 is used twice"},
		"no number":       {"task: t\nforge:\n  issues: [{title: a}]\n", "needs a number"},
		"no title":        {"task: t\nforge:\n  issues: [{number: 1}]\n", "#1 has no title"},
		"issue state":     {"task: t\nforge:\n  issues: [{number: 1, title: a, state: merged}]\n", "state \"merged\" is not open or closed"},
		"pr state":        {"task: t\nforge:\n  pull_requests: [{number: 1, title: a, state: draft}]\n", "is not open, closed or merged"},
		"head is base":    {"task: t\nforge:\n  pull_requests: [{number: 1, title: a, head: main, base: main}]\n", "head and base are both"},
		"open but closed": {"task: t\nforge:\n  pull_requests: [{number: 1, title: a, opened: 2d, closed: 1d}]\n", "closed is for a closed or merged"},
		"closed too early": {"task: t\nforge:\n  pull_requests: [{number: 1, title: a, state: merged, opened: 2d, closed: 3d}]\n",
			"closed before it was opened"},
		"missing diff":    {"task: t\nforge:\n  pull_requests: [{number: 1, title: a, diff: none.diff}]\n", "diff none.diff"},
		"diff outside":    {"task: t\nforge:\n  pull_requests: [{number: 1, title: a, diff: ../x.diff}]\n", "is not a path in the case directory"},
		"bad age":         {"task: t\nforge:\n  issues: [{number: 1, title: a, opened: 3 weeks}]\n", "neither a duration"},
		"negative days":   {"task: t\nforge:\n  issues: [{number: 1, title: a, opened: -2d}]\n", "not a number of days"},
		"empty comment":   {"task: t\nforge:\n  issues: [{number: 1, title: a, comments: [{age: 1h}]}]\n", "comment 1 has no body"},
		"comment too old": {"task: t\nforge:\n  issues: [{number: 1, title: a, opened: 2h, comments: [{age: 3h, body: b}]}]\n", "comment 1 is older"},
		"comments out of order": {"task: t\nforge:\n  issues: [{number: 1, title: a, opened: 9h, comments: [{age: 1h, body: b}, {age: 2h, body: c}]}]\n",
			"comment 2 is older"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := eval.Cases(seededFS(tc.yaml), "triage")
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.Contains(t, err.Error(), "triage/x", "the error names the fixture")
		})
	}
}
