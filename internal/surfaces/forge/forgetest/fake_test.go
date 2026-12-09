package forgetest_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/surfaces/forge"
	"github.com/xavidop/kojo/internal/surfaces/forge/forgetest"
	"github.com/xavidop/kojo/internal/surfaces/forgejo"
	"github.com/xavidop/kojo/internal/surfaces/github"
	"github.com/xavidop/kojo/internal/surfaces/gitlab"
)

// Every adapter and the fake implement forge.Forge.
var (
	_ forge.Forge = (*github.Forge)(nil)
	_ forge.Forge = (*gitlab.Forge)(nil)
	_ forge.Forge = (*forgejo.Forge)(nil)
	_ forge.Forge = (*forgetest.Fake)(nil)
)

var seedFiles = map[string]string{
	"README.md":                "# widgets\n",
	"cmd/main.go":              "package main\n",
	".factory/kojo.yaml":       "skills: [fix]\n",
	".factory/skills/fix.yaml": "name: fix\n",
}

// seeded returns a fake with one repository, acme/widgets.
func seeded(t *testing.T) (*forgetest.Fake, forge.Repo) {
	t.Helper()
	f := forgetest.New("github")
	return f, f.AddRepo("acme/widgets", "", seedFiles)
}

func TestFakePassesTheSuite(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"github", "gitlab", "forgejo"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := forgetest.New(name)
			repo := f.AddRepo("acme/widgets", "trunk", seedFiles)
			f.AddRepo("acme/other", "", nil)
			issue := f.AddIssue(repo, forge.Issue{Title: "Crash on start", Body: "It crashes."})
			forgetest.RunSuite(t, forgetest.Suite{Forge: f, Repo: repo, File: "README.md", Issue: issue, Branch: "kojo/suite"})

			var methods []string
			for _, c := range f.Calls() {
				methods = append(methods, c.Method)
			}
			assert.Equal(t, []string{"CreateBranch", "CommitFiles", "CommitFiles", "OpenPR", "UpdatePR", "UpdatePR", "Comment"}, methods,
				"refused writes are not recorded")
		})
	}
}

func TestSeedingAndReads(t *testing.T) {
	t.Parallel()
	f, repo := seeded(t)
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	f.SetClock(func() time.Time { return now })
	ctx := t.Context()

	assert.Equal(t, forge.Repo{Forge: "github", Path: "acme/widgets"}, repo)
	info, err := f.GetRepo(ctx, repo)
	require.NoError(t, err)
	head, ok := f.Branch(repo, "main")
	require.True(t, ok)
	assert.Equal(t, &forge.RepoInfo{
		Repo: repo, DefaultBranch: "main", HeadSHA: head,
		CloneURL: "https://github.test/acme/widgets.git", HTMLURL: "https://github.test/acme/widgets",
	}, info)
	assert.Len(t, head, 40)
	assert.Equal(t, seedFiles, f.Files(repo, ""))
	assert.Equal(t, seedFiles, f.Files(repo, head))
	assert.Nil(t, f.Files(repo, "no-such-ref"))

	f.SetPrivate(repo, true)
	f.AddRepo("acme/another", "trunk", nil)
	repos, err := f.ListRepos(ctx)
	require.NoError(t, err)
	require.Len(t, repos, 2)
	assert.Equal(t, "acme/another", repos[0].Repo.Path, "sorted by path")
	assert.Equal(t, "trunk", repos[0].DefaultBranch)
	assert.True(t, repos[1].Private)
	assert.Empty(t, repos[1].HeadSHA, "like the adapters, the list has no head SHA")

	files, err := f.ListFiles(ctx, repo, "main", ".factory/")
	require.NoError(t, err)
	assert.Equal(t, []string{".factory/kojo.yaml", ".factory/skills/fix.yaml"}, files)
	_, err = f.ListFiles(ctx, repo, "no-such-ref", "")
	require.ErrorIs(t, err, forge.ErrNotFound)
	content, err := f.GetFile(ctx, repo, "refs/heads/main", "/cmd/main.go")
	require.NoError(t, err)
	assert.Equal(t, "package main\n", string(content))

	// Issues, pull requests and comments share one number sequence.
	first := f.AddIssue(repo, forge.Issue{Title: "Crash", Labels: []string{"bug", "kojo"}})
	second := f.AddIssue(repo, forge.Issue{Title: "Typo", Labels: []string{"docs"}, Author: "bob"})
	closed := f.AddIssue(repo, forge.Issue{Title: "Old", State: "closed", Labels: []string{"bug"}, UpdatedAt: now.Add(-48 * time.Hour), CreatedAt: now.Add(-72 * time.Hour)})
	f.SeedCommit(repo, "fix-typo", "docs: typo", []forge.FileChange{{Path: "README.md", Content: []byte("# Widgets\n")}})
	pull := f.AddPR(repo, forge.PullRequest{Title: "Fix typo", Head: "fix-typo"})
	assert.Equal(t, []int{1, 2, 3, 4}, []int{first, second, closed, pull})
	explicit := f.AddIssue(repo, forge.Issue{Number: 40, Title: "Numbered"})
	assert.Equal(t, 40, explicit)
	assert.Equal(t, 41, f.AddIssue(repo, forge.Issue{Title: "Next"}))

	issue, err := f.GetIssue(ctx, repo, first)
	require.NoError(t, err)
	assert.Equal(t, &forge.Issue{
		Number: 1, Title: "Crash", State: "open", Author: "alice", Labels: []string{"bug", "kojo"},
		HTMLURL: "https://github.test/acme/widgets/issues/1", CreatedAt: now, UpdatedAt: now,
	}, issue)
	prIssue, err := f.GetIssue(ctx, repo, pull)
	require.NoError(t, err)
	assert.True(t, prIssue.IsPR)
	assert.Equal(t, "https://github.test/acme/widgets/pull/4", prIssue.HTMLURL)

	list := func(opts forge.ListIssuesOptions) []int {
		t.Helper()
		issues, err := f.ListIssues(ctx, repo, opts)
		require.NoError(t, err)
		var numbers []int
		for _, i := range issues {
			numbers = append(numbers, i.Number)
		}
		return numbers
	}
	assert.Equal(t, []int{41, 40, 2, 1}, list(forge.ListIssuesOptions{}), "open, newest first, no pull requests")
	assert.Equal(t, []int{3}, list(forge.ListIssuesOptions{State: "closed"}))
	assert.Equal(t, []int{41, 40, 3, 2, 1}, list(forge.ListIssuesOptions{State: "all"}))
	assert.Equal(t, []int{3, 1}, list(forge.ListIssuesOptions{State: "all", Labels: []string{"bug"}}))
	assert.Equal(t, []int{1}, list(forge.ListIssuesOptions{Labels: []string{"bug", "kojo"}}))
	assert.Equal(t, []int{41, 40}, list(forge.ListIssuesOptions{Limit: 2}))
	assert.Equal(t, []int{41, 40, 2, 1}, list(forge.ListIssuesOptions{State: "all", Since: now.Add(-time.Hour)}))
	_, err = f.ListIssues(ctx, repo, forge.ListIssuesOptions{State: "merged"})
	require.Error(t, err)

	c := f.AddComment(repo, first, "bob", "same here")
	assert.Equal(t, forge.Comment{ID: "1", Author: "bob", Body: "same here", CreatedAt: now, HTMLURL: "https://github.test/acme/widgets/issues/1#comment-1"}, c)
	comments, err := f.ListComments(ctx, repo, first)
	require.NoError(t, err)
	assert.Equal(t, []forge.Comment{c}, comments)
	_, err = f.ListComments(ctx, repo, 999)
	require.ErrorIs(t, err, forge.ErrNotFound)

	pr, err := f.GetPR(ctx, repo, pull)
	require.NoError(t, err)
	typo, _ := f.Branch(repo, "fix-typo")
	assert.Equal(t, &forge.PullRequest{
		Number: 4, Title: "Fix typo", State: "open", Author: "alice", Head: "fix-typo", HeadSHA: typo, HeadRepo: "acme/widgets", Base: "main", BaseSHA: head,
		HTMLURL: "https://github.test/acme/widgets/pull/4", CreatedAt: now, UpdatedAt: now,
	}, pr)
	_, err = f.GetPR(ctx, repo, first)
	require.ErrorIs(t, err, forge.ErrNotFound, "an issue is not a pull request")

	// A person pushes again: the open pull request follows its branch.
	typo2 := f.SeedCommit(repo, "fix-typo", "docs: more", []forge.FileChange{{Path: "docs/a.md", Content: []byte("a\n")}})
	pr, err = f.GetPR(ctx, repo, pull)
	require.NoError(t, err)
	assert.Equal(t, typo2, pr.HeadSHA)
	assert.Empty(t, f.Calls(), "seeding is not recorded")
}

func TestPermissionProtectionChecks(t *testing.T) {
	t.Parallel()
	f, repo := seeded(t)
	ctx := t.Context()
	head, _ := f.Branch(repo, "main")

	p, err := f.Permission(ctx, repo, "alice")
	require.NoError(t, err)
	assert.Equal(t, forge.PermissionNone, p)
	f.SetPermission(repo, "Alice", forge.PermissionMaintain)
	p, err = f.Permission(ctx, repo, "alice")
	require.NoError(t, err)
	assert.Equal(t, forge.PermissionMaintain, p)
	assert.True(t, p.AtLeast(forge.PermissionWrite))

	prot, err := f.BranchProtection(ctx, repo, "main")
	require.NoError(t, err)
	assert.Equal(t, &forge.Protection{}, prot)
	want := forge.Protection{Protected: true, RequiredChecks: []string{"ci"}, RequiredReviews: 1}
	f.SetProtection(repo, "main", want)
	prot, err = f.BranchProtection(ctx, repo, "main")
	require.NoError(t, err)
	assert.Equal(t, &want, prot)
	prot.RequiredChecks[0] = "changed by the caller"
	again, _ := f.BranchProtection(ctx, repo, "main")
	assert.Equal(t, []string{"ci"}, again.RequiredChecks, "callers get a copy")

	state, err := f.ChecksStatus(ctx, repo, head)
	require.NoError(t, err)
	assert.Equal(t, forge.ChecksNone, state)
	f.SetChecks(repo, head, forge.ChecksFailure)
	state, err = f.ChecksStatus(ctx, repo, head)
	require.NoError(t, err)
	assert.Equal(t, forge.ChecksFailure, state)

	runs, err := f.CheckRuns(ctx, repo, head)
	require.NoError(t, err)
	assert.Equal(t, []forge.CheckRun{{Name: "checks", State: forge.ChecksFailure}}, runs, "a combined state alone is one check")
	f.SetCheckRuns(repo, head, []forge.CheckRun{
		{Name: "unit", State: forge.ChecksSuccess},
		{Name: "e2e", State: forge.ChecksPending},
	})
	state, _ = f.ChecksStatus(ctx, repo, head)
	assert.Equal(t, forge.ChecksPending, state, "the checks set the combined state")
	f.SetCheckRuns(repo, head, []forge.CheckRun{{Name: "unit", State: forge.ChecksFailure, Output: "FAIL: TestAdd"}})
	runs, _ = f.CheckRuns(ctx, repo, head)
	assert.Equal(t, []forge.CheckRun{{Name: "unit", State: forge.ChecksFailure, Output: "FAIL: TestAdd"}}, runs)
	state, _ = f.ChecksStatus(ctx, repo, head)
	assert.Equal(t, forge.ChecksFailure, state)

	missing := forge.Repo{Forge: "github", Path: "acme/nope"}
	_, err = f.Permission(ctx, missing, "alice")
	require.ErrorIs(t, err, forge.ErrNotFound)
	_, err = f.BranchProtection(ctx, missing, "main")
	require.ErrorIs(t, err, forge.ErrNotFound)
	_, err = f.ChecksStatus(ctx, missing, head)
	require.ErrorIs(t, err, forge.ErrNotFound)
	_, err = f.CheckRuns(ctx, missing, head)
	require.ErrorIs(t, err, forge.ErrNotFound)
}

func TestReviewCommentsAndExpectedHead(t *testing.T) {
	t.Parallel()
	f, repo := seeded(t)
	ctx := t.Context()
	head, _ := f.Branch(repo, "main")
	require.NoError(t, f.CreateBranch(ctx, repo, "kojo/x", head))
	pr := f.AddPR(repo, forge.PullRequest{Title: "x", Head: "kojo/x"})

	got, err := f.ListReviewComments(ctx, repo, pr)
	require.NoError(t, err)
	assert.Empty(t, got)
	line := f.AddReviewComment(repo, pr, forge.ReviewComment{Author: "bob", Body: "Name it.", Path: "a.go", Line: 3})
	summary := f.AddReviewComment(repo, pr, forge.ReviewComment{Author: "bob", Body: "Close.", State: forge.ReviewChangesRequested})
	got, err = f.ListReviewComments(ctx, repo, pr)
	require.NoError(t, err)
	assert.Equal(t, []forge.ReviewComment{line, summary}, got)
	assert.NotEmpty(t, line.ID)
	_, err = f.ListReviewComments(ctx, repo, 999)
	require.ErrorIs(t, err, forge.ErrNotFound)

	change := []forge.FileChange{{Path: "b.txt", Content: []byte("b")}}
	_, err = f.CommitFiles(forge.WithExpectedHead(ctx, "0000000000000000000000000000000000000000"), repo, "kojo/x", "stale", change)
	require.ErrorIs(t, err, forge.ErrHeadMoved)
	at, _ := f.Branch(repo, "kojo/x")
	assert.Equal(t, head, at, "nothing was written")
	sha, err := f.CommitFiles(forge.WithExpectedHead(ctx, head), repo, "kojo/x", "on top", change)
	require.NoError(t, err)
	at, _ = f.Branch(repo, "kojo/x")
	assert.Equal(t, sha, at)
}

func TestWritesAreRecorded(t *testing.T) {
	t.Parallel()
	f, repo := seeded(t)
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	f.SetClock(func() time.Time { return now })
	ctx := t.Context()
	head, _ := f.Branch(repo, "main")
	issue := f.AddIssue(repo, forge.Issue{Title: "Crash"})

	// Only kojo/* is written.
	for _, branch := range []string{"main", "fix-12", "kojo", "kojo/", "Kojo/fix", "refs/heads/kojo/fix"} {
		require.ErrorContains(t, f.CreateBranch(ctx, repo, branch, head), "only pushes to kojo/* branches", branch)
		_, err := f.CommitFiles(ctx, repo, branch, "msg", []forge.FileChange{{Path: "a", Content: []byte("x")}})
		require.ErrorContains(t, err, "only pushes to kojo/* branches", branch)
	}
	require.ErrorContains(t, f.CreateBranch(ctx, repo, "kojo/a..b", head), "not a valid branch name")
	require.ErrorIs(t, f.CreateBranch(ctx, repo, "kojo/fix-12", "0000"), forge.ErrNotFound, "the start commit must exist")
	_, err := f.CommitFiles(ctx, repo, "kojo/fix-12", "msg", []forge.FileChange{{Path: "a", Content: []byte("x")}})
	require.ErrorIs(t, err, forge.ErrNotFound, "the branch must exist")

	require.NoError(t, f.CreateBranch(ctx, repo, "kojo/fix-12", head))
	require.ErrorContains(t, f.CreateBranch(ctx, repo, "kojo/fix-12", head), "already exists")

	for want, changes := range map[string][]forge.FileChange{
		"at least one file change": nil,
		"not a clean path":         {{Path: "../x"}},
		"inside .git":              {{Path: ".git/config"}},
		"changed twice":            {{Path: "a"}, {Path: "a"}},
		"only 100644 and 100755":   {{Path: "link", Mode: "120000"}},
		"cannot delete nope":       {{Path: "nope", Delete: true}},
	} {
		_, err := f.CommitFiles(ctx, repo, "kojo/fix-12", "msg", changes)
		require.ErrorContains(t, err, want)
	}
	_, err = f.CommitFiles(ctx, repo, "kojo/fix-12", "  ", []forge.FileChange{{Path: "a", Content: []byte("x")}})
	require.ErrorContains(t, err, "needs a message")

	changes := []forge.FileChange{
		{Path: "cmd/main.go", Content: []byte("package main\n\nfunc main() {}\n")},
		{Path: "run.sh", Content: []byte("#!/bin/sh\n"), Mode: "100755"},
		{Path: "README.md", Delete: true},
	}
	sha, err := f.CommitFiles(ctx, repo, "kojo/fix-12", "fix: do not crash", changes)
	require.NoError(t, err)
	changes[0].Content[0] = 'X' // the fake keeps its own copy
	branchHead, _ := f.Branch(repo, "kojo/fix-12")
	assert.Equal(t, sha, branchHead)
	assert.Equal(t, map[string]string{
		"cmd/main.go": "package main\n\nfunc main() {}\n", "run.sh": "#!/bin/sh\n",
		".factory/kojo.yaml": "skills: [fix]\n", ".factory/skills/fix.yaml": "name: fix\n",
	}, f.Files(repo, "kojo/fix-12"))
	assert.Equal(t, seedFiles, f.Files(repo, "main"), "main is untouched")

	req := forge.PRRequest{Head: "kojo/fix-12", Base: "main", Title: "fix: do not crash", Body: "Fixes #1", Draft: true}
	pr, err := f.OpenPR(ctx, repo, req)
	require.NoError(t, err)
	assert.Equal(t, &forge.PullRequest{
		Number: 2, Title: "fix: do not crash", Body: "Fixes #1", State: "open", Draft: true, Author: "kojo-bot",
		Head: "kojo/fix-12", HeadSHA: sha, HeadRepo: "acme/widgets", Base: "main", BaseSHA: head, HTMLURL: "https://github.test/acme/widgets/pull/2",
		CreatedAt: now, UpdatedAt: now,
	}, pr)
	_, err = f.OpenPR(ctx, repo, req)
	require.ErrorContains(t, err, "already open")
	_, err = f.OpenPR(ctx, repo, forge.PRRequest{Head: "kojo/nope", Base: "main"})
	require.ErrorIs(t, err, forge.ErrNotFound)

	diff, err := f.GetPRDiff(ctx, repo, pr.Number)
	require.NoError(t, err)
	assert.Equal(t, `diff --git a/README.md b/README.md
deleted file mode 100644
--- a/README.md
+++ /dev/null
@@ -1,1 +0,0 @@
-# widgets
diff --git a/cmd/main.go b/cmd/main.go
--- a/cmd/main.go
+++ b/cmd/main.go
@@ -1,1 +1,3 @@
-package main
+package main
+
+func main() {}
diff --git a/run.sh b/run.sh
new file mode 100755
--- /dev/null
+++ b/run.sh
@@ -0,0 +1,1 @@
+#!/bin/sh
`, diff)
	f.SetPRDiff(repo, pr.Number, "a canned diff")
	diff, err = f.GetPRDiff(ctx, repo, pr.Number)
	require.NoError(t, err)
	assert.Equal(t, "a canned diff", diff)

	comment, err := f.Comment(ctx, repo, issue, "Opened #2.")
	require.NoError(t, err)
	assert.Equal(t, "kojo-bot", comment.Author)
	_, err = f.Comment(ctx, repo, 999, "x")
	require.ErrorIs(t, err, forge.ErrNotFound)

	require.NoError(t, f.UpdatePR(ctx, repo, pr.Number, "", "Fixes #1, with links"))
	require.NoError(t, f.UpdatePR(ctx, repo, pr.Number, "", ""), "nothing to change: not recorded")
	require.ErrorIs(t, f.UpdatePR(ctx, repo, 999, "", "x"), forge.ErrNotFound)
	require.ErrorIs(t, f.UpdatePR(ctx, repo, issue, "", "x"), forge.ErrNotFound, "an issue is not a pull request")
	edited, err := f.GetPR(ctx, repo, pr.Number)
	require.NoError(t, err)
	assert.Equal(t, "fix: do not crash", edited.Title, "an empty title leaves the title")
	assert.Equal(t, "Fixes #1, with links", edited.Body)
	assert.True(t, edited.Draft, "the draft state stays")
	editedIssue, err := f.GetIssue(ctx, repo, pr.Number)
	require.NoError(t, err)
	assert.Equal(t, "Fixes #1, with links", editedIssue.Body, "the issue side of the pull request too")

	require.ErrorContains(t, f.MergePR(ctx, repo, pr.Number, "octopus", ""), "not merge, squash or rebase")
	require.ErrorIs(t, f.MergePR(ctx, repo, 999, "", ""), forge.ErrNotFound)
	require.ErrorIs(t, f.MergePR(ctx, repo, pr.Number, "squash", "0ld5ha"), forge.ErrHeadMoved)
	require.NoError(t, f.MergePR(ctx, repo, pr.Number, "squash", pr.HeadSHA))
	require.ErrorContains(t, f.MergePR(ctx, repo, pr.Number, "squash", ""), "is merged, not open")
	merged, err := f.GetPR(ctx, repo, pr.Number)
	require.NoError(t, err)
	assert.Equal(t, "merged", merged.State)
	assert.True(t, merged.Merged)
	assert.Equal(t, now, merged.MergedAt)
	assert.Equal(t, sha, merged.MergeCommitSHA, "the base branch moved to the head")
	assert.Equal(t, head, merged.BaseSHA)
	assert.False(t, merged.Draft)
	mainHead, _ := f.Branch(repo, "main")
	assert.Equal(t, sha, mainHead, "the base branch now has the pull request's commit")
	prIssue, err := f.GetIssue(ctx, repo, pr.Number)
	require.NoError(t, err)
	assert.Equal(t, "closed", prIssue.State)

	assert.Equal(t, []forgetest.Call{
		{Method: "CreateBranch", Repo: repo, Branch: "kojo/fix-12", SHA: head},
		{Method: "CommitFiles", Repo: repo, Branch: "kojo/fix-12", SHA: sha, Text: "fix: do not crash", Changes: []forge.FileChange{
			{Path: "cmd/main.go", Content: []byte("package main\n\nfunc main() {}\n")},
			{Path: "run.sh", Content: []byte("#!/bin/sh\n"), Mode: "100755"},
			{Path: "README.md", Delete: true},
		}},
		{Method: "OpenPR", Repo: repo, Number: 2, Branch: "kojo/fix-12", PR: &req},
		{Method: "Comment", Repo: repo, Number: issue, Text: "Opened #2."},
		{Method: "UpdatePR", Repo: repo, Number: 2, PR: &forge.PRRequest{Body: "Fixes #1, with links"}},
		{Method: "MergePR", Repo: repo, Number: 2, Text: "squash"},
	}, f.Calls())
	f.ResetCalls()
	assert.Empty(t, f.Calls())
	assert.NotNil(t, f.Files(repo, "kojo/fix-12"), "the state stays")
}

func TestListPullRequests(t *testing.T) {
	t.Parallel()
	f, repo := seeded(t)
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	clock := now.Add(-10 * day)
	f.SetClock(func() time.Time { return clock })
	ctx := t.Context()
	base, _ := f.Branch(repo, "main")
	heads := map[string]string{}
	for _, b := range []string{"a", "b", "c", "d"} {
		heads[b] = f.SeedCommit(repo, b, "work on "+b, []forge.FileChange{{Path: b + ".txt", Content: []byte(b)}})
	}

	old := f.AddPR(repo, forge.PullRequest{Title: "Old fix", Body: "Fixes #9", Head: "a", State: "merged", Author: "ana",
		CreatedAt: now.Add(-9 * day), UpdatedAt: now.Add(-8 * day), MergedAt: now.Add(-8 * day)})
	abandoned := f.AddPR(repo, forge.PullRequest{Title: "Abandoned", Head: "b", State: "closed", CreatedAt: now.Add(-7 * day),
		MergedAt: now, MergeCommitSHA: "ignored"})
	waiting := f.AddPR(repo, forge.PullRequest{Title: "Waiting", Head: "c", CreatedAt: now.Add(-3 * day)})
	clock = now.Add(-time.Hour)
	f.AddComment(repo, old, "bob", "This broke the build.")
	clock = now.Add(-2 * time.Hour)
	f.AddComment(repo, old, "carol", "An older comment does not move it back.")
	clock = now
	latest := f.AddPR(repo, forge.PullRequest{Title: "Latest", Head: "d"})
	require.NoError(t, f.MergePR(ctx, repo, latest, "merge", ""))

	numbers := func(opts forge.ListPullRequestsOptions) []int {
		t.Helper()
		prs, err := f.ListPullRequests(ctx, repo, opts)
		require.NoError(t, err)
		out := []int{}
		for _, pr := range prs {
			out = append(out, pr.Number)
		}
		return out
	}
	assert.Equal(t, []int{latest, old, waiting, abandoned}, numbers(forge.ListPullRequestsOptions{State: "all"}), "the most recently updated first")
	assert.Equal(t, []int{waiting}, numbers(forge.ListPullRequestsOptions{}), "open by default")
	assert.Equal(t, []int{abandoned}, numbers(forge.ListPullRequestsOptions{State: "closed"}), "closed without being merged")
	assert.Equal(t, []int{latest, old}, numbers(forge.ListPullRequestsOptions{State: "merged"}))
	assert.Equal(t, []int{latest, old}, numbers(forge.ListPullRequestsOptions{State: "all", Since: now.Add(-2 * day)}))
	assert.Equal(t, []int{latest}, numbers(forge.ListPullRequestsOptions{State: "all", Limit: 1}))

	merged, err := f.ListPullRequests(ctx, repo, forge.ListPullRequestsOptions{State: "merged"})
	require.NoError(t, err)
	assert.Equal(t, forge.PullRequest{
		Number: old, Title: "Old fix", Body: "Fixes #9", State: "merged", Merged: true, Author: "ana",
		Head: "a", HeadSHA: heads["a"], HeadRepo: "acme/widgets", Base: "main", BaseSHA: base, MergeCommitSHA: heads["a"],
		HTMLURL:   fmt.Sprintf("https://github.test/acme/widgets/pull/%d", old),
		CreatedAt: now.Add(-9 * day), UpdatedAt: now.Add(-time.Hour), MergedAt: now.Add(-8 * day),
	}, merged[1])
	assert.Equal(t, heads["d"], merged[0].MergeCommitSHA, "MergePR moved main to the head")
	assert.Equal(t, now, merged[0].MergedAt)

	closed, err := f.GetPR(ctx, repo, abandoned)
	require.NoError(t, err)
	assert.False(t, closed.Merged)
	assert.True(t, closed.MergedAt.IsZero(), "only a merged pull request has a merge")
	assert.Empty(t, closed.MergeCommitSHA)

	_, err = f.ListPullRequests(ctx, repo, forge.ListPullRequestsOptions{State: "draft"})
	require.ErrorContains(t, err, "not open, closed, merged or all")
	_, err = f.ListPullRequests(ctx, forge.Repo{Forge: "github", Path: "acme/nope"}, forge.ListPullRequestsOptions{})
	require.ErrorIs(t, err, forge.ErrNotFound)
	issues, err := f.ListIssues(ctx, repo, forge.ListIssuesOptions{State: "all"})
	require.NoError(t, err)
	assert.Empty(t, issues, "pull requests are still not issues")
}

func TestFakeClosePR(t *testing.T) {
	ctx := t.Context()
	f := forgetest.New("github")
	repo := f.AddRepo("acme/api", "", map[string]string{"README.md": "api"})
	f.SeedCommit(repo, "kojo/x", "work", []forge.FileChange{{Path: "a.txt", Content: []byte("a")}})
	n := f.AddPR(repo, forge.PullRequest{Title: "x", Head: "kojo/x"})

	f.ClosePR(repo, n)
	pr, err := f.GetPR(ctx, repo, n)
	require.NoError(t, err)
	assert.Equal(t, forge.PRClosed, pr.State)
	assert.False(t, pr.Merged)
	open, err := f.ListPullRequests(ctx, repo, forge.ListPullRequestsOptions{})
	require.NoError(t, err)
	assert.Empty(t, open)
	closed, err := f.ListPullRequests(ctx, repo, forge.ListPullRequestsOptions{State: forge.PRClosed})
	require.NoError(t, err)
	require.Len(t, closed, 1)
	assert.Equal(t, n, closed[0].Number)
	_, ok := f.Branch(repo, "kojo/x")
	assert.True(t, ok, "the branch stays")
}

func TestWebhook(t *testing.T) {
	t.Parallel()
	f, repo := seeded(t)
	mention := forge.Event{
		Kind: forge.EventMention, Repo: repo, Actor: "alice", Number: 12, Title: "Crash",
		Text: "@kojo-bot fix this", CommentID: "9001", DeliveryID: "d-1",
	}

	r, body := f.WebhookRequest(mention)
	assert.Equal(t, http.MethodPost, r.Method)
	assert.Equal(t, "/webhooks/github", r.URL.Path)
	got, err := f.ParseWebhook(r, body)
	require.NoError(t, err)
	assert.Equal(t, &mention, got)

	// A hand-made delivery: the forge name and the delivery ID are filled in.
	r = httptest.NewRequest(http.MethodPost, "/webhooks/github", nil)
	r.Header.Set(forgetest.SecretHeader, forgetest.DefaultSecret)
	r.Header.Set(forgetest.DeliveryHeader, "d-2")
	got, err = f.ParseWebhook(r, []byte(`{"kind":"push","repo":{"path":"acme/widgets"},"actor":"alice","ref":"main","sha":"abc"}`))
	require.NoError(t, err)
	assert.Equal(t, &forge.Event{Kind: forge.EventPush, Repo: repo, Actor: "alice", Ref: "main", SHA: "abc", DeliveryID: "d-2"}, got)

	t.Run("signature", func(t *testing.T) {
		for _, secret := range []string{"", "wrong", forgetest.DefaultSecret + "x"} {
			r, body := f.WebhookRequest(mention)
			r.Header.Set(forgetest.SecretHeader, secret)
			_, err := f.ParseWebhook(r, body)
			require.ErrorIs(t, err, forge.ErrBadSignature, secret)
		}
		// Verified first: a body that is not an event is still a bad
		// signature without the secret, and an error with it.
		r := httptest.NewRequest(http.MethodPost, "/webhooks/github", nil)
		_, err := f.ParseWebhook(r, []byte("not json"))
		require.ErrorIs(t, err, forge.ErrBadSignature)
		r.Header.Set(forgetest.SecretHeader, forgetest.DefaultSecret)
		_, err = f.ParseWebhook(r, []byte("not json"))
		require.Error(t, err)
		assert.NotErrorIs(t, err, forge.ErrBadSignature)
		assert.NotErrorIs(t, err, forge.ErrIgnored)

		other := forgetest.New("github")
		other.SetWebhookSecret("")
		r, body := other.WebhookRequest(mention)
		_, err = other.ParseWebhook(r, body)
		require.ErrorIs(t, err, forge.ErrBadSignature, "no secret: every delivery is rejected")
		other.SetWebhookSecret("rotated")
		r, body = other.WebhookRequest(mention)
		_, err = other.ParseWebhook(r, body)
		require.NoError(t, err)
	})

	t.Run("ignored", func(t *testing.T) {
		byBot := func(kind forge.EventKind, ref string) forge.Event {
			return forge.Event{Kind: kind, Repo: repo, Actor: "Kojo-Bot", Ref: ref}
		}
		ignored := []forge.Event{
			{Kind: "", Repo: repo, Actor: "alice"},
			{Kind: "ping", Repo: repo, Actor: "alice"},
			byBot(forge.EventMention, ""),
			byBot(forge.EventIssueOpened, ""),
			byBot(forge.EventPROpened, "kojo/fix-12"),
			byBot(forge.EventPRUpdated, "kojo/fix-12"),
			byBot(forge.EventPush, "kojo/fix-12"),
			byBot(forge.EventPRComment, ""),
			byBot(forge.EventPRReviewComment, ""),
			{Kind: forge.EventPRReview, Repo: repo, Actor: "alice", Text: " "}, // a review without text
		}
		for _, ev := range ignored {
			r, body := f.WebhookRequest(ev)
			_, err := f.ParseWebhook(r, body)
			require.ErrorIs(t, err, forge.ErrIgnored, "%s by %s on %q", ev.Kind, ev.Actor, ev.Ref)
		}
		kept := []forge.Event{
			byBot(forge.EventCheckFailed, "kojo/fix-12"), // CI failed on the bot's own commit
			byBot(forge.EventPush, "main"),               // the bot merged a pull request
			{Kind: forge.EventPush, Repo: repo, Actor: "alice", Ref: "kojo/fix-12"},
			byBot(forge.EventPRClosed, "kojo/fix-12"), // the bot merged its own pull request
			{Kind: forge.EventPRComment, Repo: repo, Actor: "alice", Number: 3, Text: "we wrap errors"},
			{Kind: forge.EventPRReview, Repo: repo, Actor: "alice", Number: 3, Text: "needs a test", ReviewState: forge.ReviewChangesRequested},
			{Kind: forge.EventPRReviewComment, Repo: repo, Actor: "alice", Number: 3, Text: "rename", Path: "a.go", Line: 4, DiffHunk: "@@ -1 +1 @@"},
		}
		for _, ev := range kept {
			r, body := f.WebhookRequest(ev)
			got, err := f.ParseWebhook(r, body)
			require.NoError(t, err, "%s by %s on %q", ev.Kind, ev.Actor, ev.Ref)
			if ev.Kind.IsFeedback() || ev.Kind == forge.EventPRClosed {
				assert.True(t, got.IsPR, "%s is always about a pull request", ev.Kind)
				assert.Equal(t, ev.Path, got.Path)
				assert.Equal(t, ev.ReviewState, got.ReviewState)
			}
		}

		f.SetBotLogin("factory")
		r, body := f.WebhookRequest(byBot(forge.EventMention, ""))
		_, err := f.ParseWebhook(r, body)
		require.NoError(t, err, "kojo-bot is no longer the bot")
		login, err := f.BotLogin(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "factory", login)
	})
}

func TestCloneCredentials(t *testing.T) {
	t.Parallel()
	f := forgetest.New("forgejo")
	repo := f.AddRepo("acme/widgets", "", nil)
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	f.SetClock(func() time.Time { return now })

	creds, err := f.CloneCredentials(t.Context(), repo)
	require.NoError(t, err)
	assert.Equal(t, []sandbox.HostCredential{
		{
			Name: "forgejo", Host: "git.forgejo.test", Header: "Authorization",
			Value:       "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:forgetest-token-1")),
			Placeholder: sandbox.Placeholder("forgejo"), Expires: now.Add(time.Hour),
			ReadOnly: true, GitFetch: true,
		},
		{
			Name: "forgejo", Host: "api.forgejo.test", Header: "Authorization", Value: "Bearer forgetest-token-1",
			Placeholder: sandbox.Placeholder("forgejo"), Expires: now.Add(time.Hour),
			ReadOnly: true,
		},
	}, creds)

	again, err := f.CloneCredentials(t.Context(), repo)
	require.NoError(t, err)
	assert.Equal(t, "Bearer forgetest-token-2", again[1].Value, "a new token every time")

	_, err = f.CloneCredentials(t.Context(), forge.Repo{Forge: "forgejo", Path: "acme/nope"})
	require.ErrorIs(t, err, forge.ErrNotFound)
}

func TestSetError(t *testing.T) {
	t.Parallel()
	f, repo := seeded(t)
	ctx := t.Context()
	head, _ := f.Branch(repo, "main")
	issue := f.AddIssue(repo, forge.Issue{Title: "Crash"})
	require.NoError(t, f.CreateBranch(ctx, repo, "kojo/x", head))
	boom := errors.New("boom")

	calls := map[string]func() error{
		"BotLogin":         func() error { _, err := f.BotLogin(ctx); return err },
		"GetRepo":          func() error { _, err := f.GetRepo(ctx, repo); return err },
		"ListRepos":        func() error { _, err := f.ListRepos(ctx); return err },
		"GetIssue":         func() error { _, err := f.GetIssue(ctx, repo, issue); return err },
		"ListIssues":       func() error { _, err := f.ListIssues(ctx, repo, forge.ListIssuesOptions{}); return err },
		"ListPullRequests": func() error { _, err := f.ListPullRequests(ctx, repo, forge.ListPullRequestsOptions{}); return err },
		"ListComments":     func() error { _, err := f.ListComments(ctx, repo, issue); return err },
		"GetFile":          func() error { _, err := f.GetFile(ctx, repo, "", "README.md"); return err },
		"ListFiles":        func() error { _, err := f.ListFiles(ctx, repo, "", ""); return err },
		"Permission":       func() error { _, err := f.Permission(ctx, repo, "alice"); return err },
		"BranchProtection": func() error { _, err := f.BranchProtection(ctx, repo, "main"); return err },
		"ChecksStatus":     func() error { _, err := f.ChecksStatus(ctx, repo, head); return err },
		"CloneCredentials": func() error { _, err := f.CloneCredentials(ctx, repo); return err },
		"Check":            func() error { return f.Check(ctx) },
		"Comment":          func() error { _, err := f.Comment(ctx, repo, issue, "hi"); return err },
		"CreateBranch":     func() error { return f.CreateBranch(ctx, repo, "kojo/y-"+fmt.Sprint(len(f.Calls())), head) },
		"CommitFiles": func() error {
			_, err := f.CommitFiles(ctx, repo, "kojo/x", "msg", []forge.FileChange{{Path: "a", Content: []byte(fmt.Sprint(len(f.Calls())))}})
			return err
		},
		"OpenPR": func() error {
			_, err := f.OpenPR(ctx, repo, forge.PRRequest{Head: "kojo/x", Base: "main", Title: "x"})
			return err
		},
		"GetPR":     func() error { _, err := f.GetPR(ctx, repo, 2); return err },
		"GetPRDiff": func() error { _, err := f.GetPRDiff(ctx, repo, 2); return err },
		"UpdatePR":  func() error { return f.UpdatePR(ctx, repo, 2, "", "edited") },
		"MergePR":   func() error { return f.MergePR(ctx, repo, 2, "", "") },
		"ParseWebhook": func() error {
			r, body := f.WebhookRequest(forge.Event{Kind: forge.EventPush, Repo: repo, Actor: "alice", Ref: "main"})
			_, err := f.ParseWebhook(r, body)
			return err
		},
	}
	// Failing calls change nothing and are not recorded.
	for method, call := range calls {
		f.SetError(method, boom)
		before := len(f.Calls())
		require.ErrorIs(t, call(), boom, method)
		assert.Len(t, f.Calls(), before, method)
		f.SetError(method, nil)
	}
	// Cleared, they work again, in an order in which each can succeed.
	for _, method := range []string{
		"BotLogin", "GetRepo", "ListRepos", "GetIssue", "ListIssues", "ListPullRequests", "ListComments", "GetFile", "ListFiles",
		"Permission", "BranchProtection", "ChecksStatus", "CloneCredentials", "Check", "Comment", "CreateBranch",
		"CommitFiles", "OpenPR", "GetPR", "GetPRDiff", "UpdatePR", "MergePR", "ParseWebhook",
	} {
		require.NoError(t, calls[method](), method)
	}
}

// Every forge.Forge call is counted, reads and failed calls included, and
// a wrapper that answers a method itself counts it with Tally.
func TestCallCount(t *testing.T) {
	t.Parallel()
	f, repo := seeded(t)
	ctx := t.Context()
	f.ResetCalls()
	assert.Zero(t, f.CallCount(""))
	_, err := f.GetRepo(ctx, repo)
	require.NoError(t, err)
	_, err = f.ListPullRequests(ctx, repo, forge.ListPullRequestsOptions{})
	require.NoError(t, err)
	f.SetError("GetFile", errors.New("boom"))
	_, err = f.GetFile(ctx, repo, "", "README.md")
	require.Error(t, err)
	f.Tally("ListFiles")
	assert.Equal(t, 4, f.CallCount(""))
	assert.Equal(t, 1, f.CallCount("GetFile"))
	assert.Equal(t, 1, f.CallCount("ListFiles"))
	assert.Zero(t, f.CallCount("CommitFiles"))
	assert.Empty(t, f.Calls(), "reads are counted, not recorded")
	f.ResetCalls()
	assert.Zero(t, f.CallCount(""))
}

func TestSeedingAnUnknownRepositoryPanics(t *testing.T) {
	t.Parallel()
	f := forgetest.New("github")
	nowhere := forge.Repo{Forge: "github", Path: "acme/nope"}
	assert.PanicsWithValue(t, `forgetest: no repository "acme/nope": call AddRepo first`, func() {
		f.AddIssue(nowhere, forge.Issue{Title: "x"})
	})
	repo := f.AddRepo("acme/widgets", "", nil)
	assert.Panics(t, func() { f.AddComment(repo, 7, "alice", "no such issue") })
	assert.Panics(t, func() { f.AddPR(repo, forge.PullRequest{Head: "no-such-branch"}) })
	assert.Panics(t, func() { f.SeedCommit(repo, "x", "msg", []forge.FileChange{{Path: "nope", Delete: true}}) })
	_, ok := f.Branch(nowhere, "main")
	assert.False(t, ok)
	assert.Nil(t, f.Files(nowhere, ""))
}

func TestConcurrentUse(t *testing.T) {
	t.Parallel()
	f, repo := seeded(t)
	ctx := t.Context()
	head, _ := f.Branch(repo, "main")
	issue := f.AddIssue(repo, forge.Issue{Title: "Crash"})

	const workers = 16
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			branch := fmt.Sprintf("kojo/worker-%d", i)
			if !assert.NoError(t, f.CreateBranch(ctx, repo, branch, head)) {
				return
			}
			_, err := f.CommitFiles(ctx, repo, branch, "work", []forge.FileChange{{Path: "out.txt", Content: []byte(branch)}})
			assert.NoError(t, err)
			_, err = f.OpenPR(ctx, repo, forge.PRRequest{Head: branch, Base: "main", Title: branch, Draft: true})
			assert.NoError(t, err)
			_, err = f.Comment(ctx, repo, issue, branch)
			assert.NoError(t, err)
			_, err = f.GetRepo(ctx, repo)
			assert.NoError(t, err)
			_, err = f.ListIssues(ctx, repo, forge.ListIssuesOptions{State: "all"})
			assert.NoError(t, err)
			r, body := f.WebhookRequest(forge.Event{Kind: forge.EventPush, Repo: repo, Actor: "alice", Ref: "main"})
			_, err = f.ParseWebhook(r, body)
			assert.NoError(t, err)
			f.SetChecks(repo, head, forge.ChecksSuccess)
			_ = f.Calls()
		})
	}
	wg.Wait()

	assert.Len(t, f.Calls(), workers*4)
	comments, err := f.ListComments(ctx, repo, issue)
	require.NoError(t, err)
	assert.Len(t, comments, workers)
	numbers := map[int]bool{}
	for _, c := range f.Calls() {
		if c.Method == "OpenPR" {
			assert.False(t, numbers[c.Number], "pull request numbers are unique")
			numbers[c.Number] = true
		}
	}
	assert.Len(t, numbers, workers)
}

func TestFakeAddPRFillsHeadRepo(t *testing.T) {
	t.Parallel()
	f, repo := seeded(t)
	ctx := t.Context()
	f.SeedCommit(repo, "feature", "work", []forge.FileChange{{Path: "f.txt", Content: []byte("f")}})

	same := f.AddPR(repo, forge.PullRequest{Title: "same", Head: "feature", Author: "ana"})
	pr, err := f.GetPR(ctx, repo, same)
	require.NoError(t, err)
	assert.Equal(t, "acme/widgets", pr.HeadRepo)
	assert.False(t, pr.Fork)

	fork := f.AddPR(repo, forge.PullRequest{Title: "fork", Head: "feature", Base: "main", Author: "eve", Fork: true, State: forge.PRClosed})
	pr, err = f.GetPR(ctx, repo, fork)
	require.NoError(t, err)
	assert.True(t, pr.Fork)
	assert.Empty(t, pr.HeadRepo, "a fork's head repository is not the base repository")
}

func TestFakeWritesAPersonsBranchOnlyAsItsPullRequestsHead(t *testing.T) {
	t.Parallel()
	f, repo := seeded(t)
	ctx := t.Context()
	head := f.SeedCommit(repo, "feature", "work", []forge.FileChange{{Path: "f.txt", Content: []byte("f")}})
	f.SeedCommit(repo, "other", "other work", []forge.FileChange{{Path: "o.txt", Content: []byte("o")}})
	n := f.AddPR(repo, forge.PullRequest{Title: "feature", Head: "feature", Author: "ana"})
	onOther := f.AddPR(repo, forge.PullRequest{Title: "other", Head: "other", Author: "ana"})
	fromMain := f.AddPR(repo, forge.PullRequest{Title: "release", Head: "main", Base: "other", Author: "ana"})
	change := []forge.FileChange{{Path: "fix.txt", Content: []byte("fixed")}}
	f.ResetCalls()

	refuse := func(name string, ctx context.Context, branch string, wrapped bool) {
		t.Helper()
		before, _ := f.Branch(repo, branch)
		_, err := f.CommitFiles(ctx, repo, branch, "fix", change)
		require.Error(t, err, name)
		if wrapped {
			assert.ErrorIs(t, err, forge.ErrBranchRefused, name)
		}
		after, _ := f.Branch(repo, branch)
		assert.Equal(t, before, after, name)
	}
	refuse("no target pull request", forge.WithExpectedHead(ctx, head), "feature", false)
	refuse("no expected head", forge.WithTargetPullRequest(ctx, n), "feature", false)
	refuse("a pull request whose head is another branch",
		forge.WithExpectedHead(forge.WithTargetPullRequest(ctx, onOther), head), "feature", true)
	mainHead, _ := f.Branch(repo, "main")
	refuse("the default branch",
		forge.WithExpectedHead(forge.WithTargetPullRequest(ctx, fromMain), mainHead), "main", true)

	f.EditPR(repo, n, func(pr *forge.PullRequest) { pr.State = forge.PRClosed })
	refuse("a closed pull request", forge.WithExpectedHead(forge.WithTargetPullRequest(ctx, n), head), "feature", true)
	issue, err := f.GetIssue(ctx, repo, n)
	require.NoError(t, err)
	assert.Equal(t, "closed", issue.State, "the issue side follows the edit")
	f.EditPR(repo, n, func(pr *forge.PullRequest) { pr.State = forge.PROpen; pr.Fork = true })
	refuse("a fork's pull request", forge.WithExpectedHead(forge.WithTargetPullRequest(ctx, n), head), "feature", true)
	f.EditPR(repo, n, func(pr *forge.PullRequest) { pr.Fork = false })
	assert.Empty(t, f.Calls(), "no refused write is recorded")

	target := forge.WithTargetPullRequest(ctx, n)
	_, err = f.CommitFiles(forge.WithExpectedHead(target, mainHead), repo, "feature", "stale", change)
	require.ErrorIs(t, err, forge.ErrHeadMoved)
	sha, err := f.CommitFiles(forge.WithExpectedHead(target, head), repo, "feature", "fix", change)
	require.NoError(t, err)
	at, _ := f.Branch(repo, "feature")
	assert.Equal(t, sha, at)
	pr, err := f.GetPR(ctx, repo, n)
	require.NoError(t, err)
	assert.Equal(t, sha, pr.HeadSHA, "the pull request moved with its branch")
}

func TestFakeLabelAddedBy(t *testing.T) {
	t.Parallel()
	f, repo := seeded(t)
	ctx := t.Context()
	f.SeedCommit(repo, "feature", "work", []forge.FileChange{{Path: "f.txt", Content: []byte("f")}})
	n := f.AddPR(repo, forge.PullRequest{Title: "feature", Head: "feature", Author: "ana"})

	by, err := f.LabelAddedBy(ctx, repo, n, "kojo:commit")
	require.NoError(t, err)
	assert.Empty(t, by, "never added")

	f.AddLabel(repo, n, "kojo:commit", "ana")
	f.RemoveLabel(repo, n, "kojo:commit", "bob")
	f.AddLabel(repo, n, "KOJO:Commit", "carol")
	by, err = f.LabelAddedBy(ctx, repo, n, "kojo:commit")
	require.NoError(t, err)
	assert.Equal(t, "carol", by, "the latest addition of the label that is on now")
	issue, err := f.GetIssue(forge.WithPullRequest(ctx, true), repo, n)
	require.NoError(t, err)
	assert.Len(t, issue.Labels, 1, "the label is on once")

	f.RemoveLabel(repo, n, "kojo:commit", "dan")
	by, err = f.LabelAddedBy(ctx, repo, n, "kojo:commit")
	require.NoError(t, err)
	assert.Empty(t, by, "a label that is off now has no adder")
	issue, err = f.GetIssue(forge.WithPullRequest(ctx, true), repo, n)
	require.NoError(t, err)
	assert.Empty(t, issue.Labels)
}
