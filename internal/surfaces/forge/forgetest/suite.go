package forgetest

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// Suite is a forge prepared for RunSuite.
type Suite struct {
	Forge forge.Forge
	// Repo is a repository the forge can write to. Its default branch has
	// at least one commit.
	Repo forge.Repo
	// File is a path that exists on the default branch.
	File string
	// Issue is the number of an open issue.
	Issue int
	// NoIssues marks a forge without issues (Bitbucket Cloud): the suite
	// then expects ListIssues to fail and a number marked as an issue to
	// be ErrNotFound, and comments on the pull request it opens instead of
	// on Issue.
	NoIssues bool
	// Branch is the kojo/* branch the suite creates. It must not exist.
	// Empty means a name made from the current time.
	Branch string
}

// RunSuite checks the behaviour the core relies on from any forge.Forge:
// reads and their not-found errors, the kojo/* rule, and the whole write
// path from CreateBranch over CommitFiles (with and without an expected
// head) to a draft pull request, its review and checks, an edit of it and a
// comment. The Fake passes it; an adapter can be run through it against a
// live forge and a throwaway repository.
//
// It writes: it leaves a branch, a draft pull request and a comment behind.
func RunSuite(t *testing.T, s Suite) {
	t.Helper()
	ctx := t.Context()
	f := s.Forge
	branch := s.Branch
	if branch == "" {
		branch = fmt.Sprintf("kojo/suite-%d", time.Now().UnixNano())
	}
	missing := forge.Repo{Forge: s.Repo.Forge, Path: s.Repo.Path + "-does-not-exist"}

	require.NotEmpty(t, f.Name())
	bot, err := f.BotLogin(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, bot)

	// Reads.
	info, err := f.GetRepo(ctx, s.Repo)
	require.NoError(t, err)
	assert.Equal(t, s.Repo, info.Repo)
	require.NotEmpty(t, info.DefaultBranch)
	require.NotEmpty(t, info.HeadSHA, "GetRepo fills the head of the default branch")
	_, err = f.GetRepo(ctx, missing)
	require.ErrorIs(t, err, forge.ErrNotFound)

	repos, err := f.ListRepos(ctx)
	require.NoError(t, err)
	assert.True(t, slices.ContainsFunc(repos, func(r forge.RepoInfo) bool { return r.Repo == s.Repo }), "ListRepos includes %s", s.Repo)

	original, err := f.GetFile(ctx, s.Repo, info.DefaultBranch, s.File)
	require.NoError(t, err)
	bySHA, err := f.GetFile(ctx, s.Repo, info.HeadSHA, s.File)
	require.NoError(t, err, "a ref can be a commit SHA")
	assert.Equal(t, original, bySHA)
	_, err = f.GetFile(ctx, s.Repo, info.DefaultBranch, "does/not/exist.txt")
	require.ErrorIs(t, err, forge.ErrNotFound)

	files, err := f.ListFiles(ctx, s.Repo, info.DefaultBranch, "")
	require.NoError(t, err)
	assert.Contains(t, files, s.File)
	assert.True(t, slices.IsSorted(files), "ListFiles is sorted")
	none, err := f.ListFiles(ctx, s.Repo, info.DefaultBranch, "does/not/exist")
	require.NoError(t, err, "a missing directory is an empty list")
	assert.Empty(t, none)

	if s.NoIssues {
		_, err = f.ListIssues(ctx, s.Repo, forge.ListIssuesOptions{})
		require.Error(t, err, "a forge without issues lists none")
		_, err = f.GetIssue(forge.WithPullRequest(ctx, false), s.Repo, 1)
		require.ErrorIs(t, err, forge.ErrNotFound, "a forge without issues has no issue #1")
	} else {
		issue, err := f.GetIssue(ctx, s.Repo, s.Issue)
		require.NoError(t, err)
		assert.Equal(t, s.Issue, issue.Number)
		assert.False(t, issue.IsPR)
		_, err = f.GetIssue(ctx, s.Repo, 1<<30)
		require.ErrorIs(t, err, forge.ErrNotFound)
		open, err := f.ListIssues(ctx, s.Repo, forge.ListIssuesOptions{})
		require.NoError(t, err)
		assert.True(t, slices.ContainsFunc(open, func(i forge.Issue) bool { return i.Number == s.Issue }), "ListIssues includes #%d", s.Issue)
	}

	prot, err := f.BranchProtection(ctx, s.Repo, info.DefaultBranch)
	require.NoError(t, err)
	require.NotNil(t, prot)
	perm, err := f.Permission(ctx, s.Repo, "no-such-user-kojo-suite")
	require.NoError(t, err, "an unknown user has a permission, not an error")
	assert.False(t, perm.AtLeast(forge.PermissionWrite))

	// The kojo/* rule: nothing but kojo/* is ever written.
	change := []forge.FileChange{{Path: "kojo-suite.txt", Content: []byte("written by the suite\n")}}
	for _, refused := range []string{info.DefaultBranch, "feature/kojo-suite", "kojo", "kojo/"} {
		require.Error(t, f.CreateBranch(ctx, s.Repo, refused, info.HeadSHA), "CreateBranch(%q)", refused)
		_, err := f.CommitFiles(ctx, s.Repo, refused, "must not land", change)
		require.Error(t, err, "CommitFiles(%q)", refused)
	}
	after, err := f.GetRepo(ctx, s.Repo)
	require.NoError(t, err)
	assert.Equal(t, info.HeadSHA, after.HeadSHA, "the default branch did not move")

	// CreateBranch → CommitFiles → OpenPR.
	require.NoError(t, f.CreateBranch(ctx, s.Repo, branch, info.HeadSHA))
	require.Error(t, f.CreateBranch(ctx, s.Repo, branch, info.HeadSHA), "a branch is created once")

	_, err = f.CommitFiles(ctx, s.Repo, branch, "must not land", []forge.FileChange{{Path: ".git/config", Content: []byte("x")}})
	require.Error(t, err, "no write inside .git")
	_, err = f.CommitFiles(ctx, s.Repo, branch, "must not land", nil)
	require.Error(t, err, "no empty commit")

	updated := append(slices.Clone(original), []byte("\nchanged by the suite\n")...)
	sha, err := f.CommitFiles(ctx, s.Repo, branch, "test: kojo forge suite", []forge.FileChange{
		{Path: "kojo-suite/new.txt", Content: []byte("written by the suite\n")},
		{Path: s.File, Content: updated},
	})
	require.NoError(t, err)
	require.NotEmpty(t, sha)
	assert.NotEqual(t, info.HeadSHA, sha)

	got, err := f.GetFile(ctx, s.Repo, branch, "kojo-suite/new.txt")
	require.NoError(t, err)
	assert.Equal(t, "written by the suite\n", string(got))
	got, err = f.GetFile(ctx, s.Repo, sha, s.File)
	require.NoError(t, err)
	assert.Equal(t, updated, got)
	_, err = f.GetFile(ctx, s.Repo, info.DefaultBranch, "kojo-suite/new.txt")
	require.ErrorIs(t, err, forge.ErrNotFound, "the default branch is untouched")
	onBranch, err := f.ListFiles(ctx, s.Repo, branch, "kojo-suite")
	require.NoError(t, err)
	assert.Equal(t, []string{"kojo-suite/new.txt"}, onBranch)

	// A commit pinned to a head the branch is not at writes nothing; one
	// pinned to its head builds on it.
	_, err = f.CommitFiles(forge.WithExpectedHead(ctx, info.HeadSHA), s.Repo, branch, "must not land", []forge.FileChange{
		{Path: "kojo-suite/stale.txt", Content: []byte("x")},
	})
	require.ErrorIs(t, err, forge.ErrHeadMoved, "the branch is not at the expected head")
	_, err = f.GetFile(ctx, s.Repo, branch, "kojo-suite/stale.txt")
	require.ErrorIs(t, err, forge.ErrNotFound, "nothing was written")
	sha2, err := f.CommitFiles(forge.WithExpectedHead(ctx, sha), s.Repo, branch, "test: remove the suite's file", []forge.FileChange{
		{Path: "kojo-suite/new.txt", Delete: true},
		{Path: "kojo-suite/kept.txt", Content: []byte("kept\n")},
	})
	require.NoError(t, err)
	assert.NotEqual(t, sha, sha2)
	_, err = f.GetFile(ctx, s.Repo, branch, "kojo-suite/new.txt")
	require.ErrorIs(t, err, forge.ErrNotFound, "a deleted file is gone")

	pr, err := f.OpenPR(ctx, s.Repo, forge.PRRequest{
		Head: branch, Base: info.DefaultBranch, Title: "kojo forge suite", Body: "Opened by forgetest.RunSuite.", Draft: true,
	})
	require.NoError(t, err)
	require.NotZero(t, pr.Number)

	// A branch outside kojo/* is written only as the head of the pull
	// request the write names: naming kōjō's own pull request does not open
	// the default branch or another branch, and without an expected head
	// nothing outside kojo/* is written at all. (The suite cannot open a
	// person's pull request through the interface; each adapter's tests
	// cover the write that is allowed.)
	target := forge.WithTargetPullRequest(ctx, pr.Number)
	for _, refused := range []string{info.DefaultBranch, "feature/kojo-suite"} {
		_, err := f.CommitFiles(forge.WithExpectedHead(target, info.HeadSHA), s.Repo, refused, "must not land", change)
		require.Error(t, err, "CommitFiles(%q) naming pull request #%d", refused, pr.Number)
		_, err = f.CommitFiles(target, s.Repo, refused, "must not land", change)
		require.Error(t, err, "CommitFiles(%q) without an expected head", refused)
	}
	after, err = f.GetRepo(ctx, s.Repo)
	require.NoError(t, err)
	assert.Equal(t, info.HeadSHA, after.HeadSHA, "the default branch did not move")
	assert.True(t, pr.Draft, "a draft was asked for")
	assert.Equal(t, "open", pr.State)
	assert.Equal(t, branch, pr.Head)
	assert.Equal(t, info.DefaultBranch, pr.Base)
	assert.Equal(t, sha2, pr.HeadSHA)
	assert.True(t, strings.EqualFold(bot, pr.Author), "the bot (%s) is the author, got %s", bot, pr.Author)

	again, err := f.GetPR(ctx, s.Repo, pr.Number)
	require.NoError(t, err)
	assert.Equal(t, pr.Number, again.Number)
	assert.Equal(t, sha2, again.HeadSHA)
	review, err := f.ListReviewComments(ctx, s.Repo, pr.Number)
	require.NoError(t, err)
	assert.Empty(t, review, "nobody reviewed the new pull request")
	_, err = f.CheckRuns(ctx, s.Repo, sha2)
	require.NoError(t, err, "a commit's checks are readable, whatever they are")
	_, err = f.GetPR(ctx, s.Repo, 1<<30)
	require.ErrorIs(t, err, forge.ErrNotFound)

	// Edits: what is left empty stays as it is, and so does the draft
	// state.
	require.NoError(t, f.UpdatePR(ctx, s.Repo, pr.Number, "", "Edited by forgetest.RunSuite."))
	edited, err := f.GetPR(ctx, s.Repo, pr.Number)
	require.NoError(t, err)
	assert.Equal(t, "Edited by forgetest.RunSuite.", edited.Body)
	assert.Equal(t, pr.Title, edited.Title, "an empty title leaves the title")
	assert.True(t, edited.Draft, "a new description leaves the draft state")
	require.NoError(t, f.UpdatePR(ctx, s.Repo, pr.Number, "kojo forge suite, edited", ""))
	edited, err = f.GetPR(ctx, s.Repo, pr.Number)
	require.NoError(t, err)
	assert.Contains(t, edited.Title, "kojo forge suite, edited")
	assert.Equal(t, "Edited by forgetest.RunSuite.", edited.Body, "an empty body leaves the description")
	assert.True(t, edited.Draft, "a new title leaves the draft state")
	require.ErrorIs(t, f.UpdatePR(ctx, s.Repo, 1<<30, "", "nowhere"), forge.ErrNotFound)

	// The list of pull requests: the draft is open, not merged, with its
	// body and head, and the list is the most recently updated first.
	listed, err := f.ListPullRequests(ctx, s.Repo, forge.ListPullRequestsOptions{})
	require.NoError(t, err)
	at := slices.IndexFunc(listed, func(p forge.PullRequest) bool { return p.Number == pr.Number })
	require.GreaterOrEqual(t, at, 0, "ListPullRequests lists the open #%d", pr.Number)
	mine := listed[at]
	assert.Equal(t, forge.PROpen, mine.State)
	assert.Equal(t, "Edited by forgetest.RunSuite.", mine.Body)
	assert.Equal(t, sha2, mine.HeadSHA)
	assert.Equal(t, branch, mine.Head)
	assert.Equal(t, info.DefaultBranch, mine.Base)
	assert.False(t, mine.Merged)
	assert.Empty(t, mine.MergeCommitSHA, "only a merged pull request has a merge commit")
	assert.True(t, mine.MergedAt.IsZero())
	assert.False(t, mine.CreatedAt.IsZero())
	assert.False(t, mine.UpdatedAt.Before(mine.CreatedAt))
	assert.True(t, slices.IsSortedFunc(listed, func(a, b forge.PullRequest) int { return b.UpdatedAt.Compare(a.UpdatedAt) }),
		"the most recently updated first")
	recent, err := f.ListPullRequests(ctx, s.Repo, forge.ListPullRequestsOptions{State: forge.PRAll, Since: mine.UpdatedAt.Add(-time.Second)})
	require.NoError(t, err)
	assert.True(t, slices.ContainsFunc(recent, func(p forge.PullRequest) bool { return p.Number == pr.Number }), "updated since")
	later, err := f.ListPullRequests(ctx, s.Repo, forge.ListPullRequestsOptions{State: forge.PRAll, Since: mine.UpdatedAt.Add(time.Hour)})
	require.NoError(t, err)
	assert.False(t, slices.ContainsFunc(later, func(p forge.PullRequest) bool { return p.Number == pr.Number }), "not updated since")
	for _, state := range []string{forge.PRClosed, forge.PRMerged} {
		other, err := f.ListPullRequests(ctx, s.Repo, forge.ListPullRequestsOptions{State: state, Limit: 5})
		require.NoError(t, err, state)
		assert.LessOrEqual(t, len(other), 5, state)
		for _, p := range other {
			assert.NotEqual(t, pr.Number, p.Number, state)
			assert.Equal(t, state, p.State, "#%d", p.Number)
			assert.Equal(t, state == forge.PRMerged, p.Merged, "#%d", p.Number)
		}
	}
	_, err = f.ListPullRequests(ctx, s.Repo, forge.ListPullRequestsOptions{State: "draft"})
	require.Error(t, err, "an unknown state")

	diff, err := f.GetPRDiff(ctx, s.Repo, pr.Number)
	require.NoError(t, err)
	assert.Contains(t, diff, "kojo-suite/kept.txt")
	assert.Contains(t, diff, "+changed by the suite")

	state, err := f.ChecksStatus(ctx, s.Repo, sha2)
	require.NoError(t, err)
	assert.Contains(t, []forge.ChecksState{forge.ChecksNone, forge.ChecksPending, forge.ChecksSuccess, forge.ChecksFailure}, state)

	// Comments: on the issue, or on the pull request of a forge without
	// issues.
	thread := s.Issue
	if s.NoIssues {
		thread = pr.Number
	}
	body := fmt.Sprintf("Opened #%d (forgetest.RunSuite).", pr.Number)
	comment, err := f.Comment(ctx, s.Repo, thread, body)
	require.NoError(t, err)
	require.NotEmpty(t, comment.ID)
	assert.Equal(t, body, comment.Body)
	assert.True(t, strings.EqualFold(bot, comment.Author), "the bot (%s) is the author, got %s", bot, comment.Author)
	comments, err := f.ListComments(ctx, s.Repo, thread)
	require.NoError(t, err)
	assert.True(t, slices.ContainsFunc(comments, func(c forge.Comment) bool { return c.ID == comment.ID && c.Body == body }),
		"ListComments includes the new comment")
	_, err = f.Comment(ctx, s.Repo, 1<<30, "nowhere")
	require.ErrorIs(t, err, forge.ErrNotFound)

	// Credentials for the proxy.
	creds, err := f.CloneCredentials(ctx, s.Repo)
	require.NoError(t, err)
	require.NotEmpty(t, creds)
	for _, c := range creds {
		assert.Equal(t, f.Name(), c.Name)
		assert.Equal(t, sandbox.Placeholder(f.Name()), c.Placeholder)
		assert.NotEmpty(t, c.Host)
		assert.NotEmpty(t, c.Header)
		assert.NotEmpty(t, c.Value)
		assert.NotContains(t, c.Value, c.Placeholder)
	}
}
