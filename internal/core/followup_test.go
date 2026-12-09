package core_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/chat"
	"github.com/xavidop/kojo/internal/surfaces/forge"
	"github.com/xavidop/kojo/internal/surfaces/forge/forgetest"
)

// gitForge is the fake forge whose branches live in real git repositories:
// a session clones from them, and what kōjō commits through CommitFiles
// lands there, with the SHAs git computes, on top of the branch's head and
// only while that head is the expected one. The fake keeps everything else
// (issues, pull requests, comments, checks, permissions) and records the
// calls.
type gitForge struct {
	*forgetest.Fake
	t    *testing.T
	mu   sync.Mutex
	dirs map[string]string // repository path → git directory
	// beforeCommit runs once, at the start of the next CommitFiles: a push
	// that lands while a session works.
	beforeCommit func()
	// merged are the head commits MergePR was pinned to and merged.
	merged []string
}

func newGitForge(t *testing.T, name string) *gitForge {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed: the follow-up tests did not run")
	}
	return &gitForge{Fake: forgetest.New(name), t: t, dirs: map[string]string{}}
}

// addRepo adds a repository to the fake and a git directory with the same
// files on main.
func (f *gitForge) addRepo(path string, files map[string]string) forge.Repo {
	f.t.Helper()
	repo := f.AddRepo(path, "main", files)
	dir := f.t.TempDir()
	writeFiles(f.t, dir, files)
	git(f.t, dir, "init", "-q", "-b", "main")
	git(f.t, dir, "add", "-A")
	git(f.t, dir, "commit", "-q", "-m", "init")
	f.dirs[path] = dir
	return repo
}

func (f *gitForge) run(dir string, stdin []byte, env []string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
	cmd.Dir, cmd.Env = dir, append(os.Environ(), env...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out)), nil
}

// head is the commit a branch points at in git, or "" when there is none.
func (f *gitForge) head(repo forge.Repo, branch string) string {
	out, err := f.run(f.dirs[repo.Path], nil, nil, "rev-parse", "--verify", "-q", "refs/heads/"+branch)
	if err != nil {
		return ""
	}
	return out
}

// commit writes changes on top of parent without touching any work tree and
// moves the branch there, only if it is still at parent.
func (f *gitForge) commit(repo forge.Repo, branch, parent, message string, changes []forge.FileChange) (string, error) {
	dir := f.dirs[repo.Path]
	index := filepath.Join(f.t.TempDir(), "index")
	env := []string{"GIT_INDEX_FILE=" + index}
	if _, err := f.run(dir, nil, env, "read-tree", parent); err != nil {
		return "", err
	}
	for _, c := range changes {
		if c.Delete {
			if _, err := f.run(dir, nil, env, "update-index", "--force-remove", "--", c.Path); err != nil {
				return "", err
			}
			continue
		}
		blob, err := f.run(dir, c.Content, nil, "hash-object", "-w", "--stdin")
		if err != nil {
			return "", err
		}
		mode := c.Mode
		if mode == "" {
			mode = "100644"
		}
		if _, err := f.run(dir, nil, env, "update-index", "--add", "--cacheinfo", mode+","+blob+","+c.Path); err != nil {
			return "", err
		}
	}
	tree, err := f.run(dir, nil, env, "write-tree")
	if err != nil {
		return "", err
	}
	sha, err := f.run(dir, nil, nil, "commit-tree", tree, "-p", parent, "-m", message)
	if err != nil {
		return "", err
	}
	if _, err := f.run(dir, nil, nil, "update-ref", "refs/heads/"+branch, sha, parent); err != nil {
		return "", err
	}
	return sha, nil
}

// push is a person pushing a commit to a branch: no Call is recorded.
func (f *gitForge) push(repo forge.Repo, branch, message string, files map[string]string) string {
	f.t.Helper()
	var changes []forge.FileChange
	for p, content := range files {
		changes = append(changes, forge.FileChange{Path: p, Content: []byte(content)})
	}
	sha, err := f.commit(repo, branch, f.head(repo, branch), message, changes)
	require.NoError(f.t, err)
	return sha
}

// file reads a file of a branch in git.
func (f *gitForge) file(repo forge.Repo, ref, path string) string {
	f.t.Helper()
	out, err := f.run(f.dirs[repo.Path], nil, nil, "show", ref+":"+path)
	require.NoError(f.t, err)
	return out
}

func (f *gitForge) GetRepo(ctx context.Context, repo forge.Repo) (*forge.RepoInfo, error) {
	info, err := f.Fake.GetRepo(ctx, repo)
	if err != nil {
		return nil, err
	}
	c := *info
	if dir, ok := f.dirs[repo.Path]; ok {
		c.CloneURL, c.HeadSHA = dir, f.head(repo, c.DefaultBranch)
	}
	return &c, nil
}

func (f *gitForge) GetPR(ctx context.Context, repo forge.Repo, number int) (*forge.PullRequest, error) {
	pr, err := f.Fake.GetPR(ctx, repo, number)
	if err != nil {
		return nil, err
	}
	if h := f.head(repo, pr.Head); h != "" {
		pr.HeadSHA = h
	}
	return pr, nil
}

func (f *gitForge) GetFile(ctx context.Context, repo forge.Repo, ref, path string) ([]byte, error) {
	if dir, ok := f.dirs[repo.Path]; ok && ref != "" {
		if out, err := f.run(dir, nil, nil, "cat-file", "blob", ref+":"+path); err == nil {
			f.Tally("GetFile")
			return []byte(out + "\n"), nil
		}
		if strings.HasPrefix(ref, "kojo/") || len(ref) == 40 {
			f.Tally("GetFile")
			return nil, fmt.Errorf("%s at %s: %w", path, ref, forge.ErrNotFound)
		}
	}
	return f.Fake.GetFile(ctx, repo, ref, path)
}

func (f *gitForge) CreateBranch(ctx context.Context, repo forge.Repo, name, fromSHA string) error {
	if _, err := f.run(f.dirs[repo.Path], nil, nil, "update-ref", "refs/heads/"+name, fromSHA, strings.Repeat("0", 40)); err != nil {
		f.Tally("CreateBranch")
		return err
	}
	info, err := f.Fake.GetRepo(ctx, repo)
	if err != nil {
		return err
	}
	return f.Fake.CreateBranch(ctx, repo, name, info.HeadSHA)
}

func (f *gitForge) CommitFiles(ctx context.Context, repo forge.Repo, branch, message string, changes []forge.FileChange) (string, error) {
	f.mu.Lock()
	hook := f.beforeCommit
	f.beforeCommit = nil
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	head := f.head(repo, branch)
	if want, ok := forge.ExpectedHead(ctx); ok && want != head {
		f.Tally("CommitFiles")
		return "", fmt.Errorf("gitforge: %s is at %s, not %s: %w", branch, head, want, forge.ErrHeadMoved)
	}
	// The fake's branch rule decides first, on the pull request the caller
	// named and at the fake's own head of the branch (its SHAs are not
	// git's); it records the call.
	fctx := context.Background()
	if n, ok := forge.TargetPullRequest(ctx); ok {
		fctx = forge.WithTargetPullRequest(fctx, n)
	}
	if own, ok := f.Branch(repo, branch); ok {
		fctx = forge.WithExpectedHead(fctx, own)
	}
	if _, err := f.Fake.CommitFiles(fctx, repo, branch, message, changes); err != nil {
		return "", err
	}
	return f.commit(repo, branch, head, message, changes)
}

func (f *gitForge) OpenPR(ctx context.Context, repo forge.Repo, req forge.PRRequest) (*forge.PullRequest, error) {
	pr, err := f.Fake.OpenPR(ctx, repo, req)
	if err != nil {
		return nil, err
	}
	pr.HeadSHA = f.head(repo, req.Head)
	return pr, nil
}

func (f *gitForge) MergePR(ctx context.Context, repo forge.Repo, number int, method, headSHA string) error {
	pr, err := f.GetPR(ctx, repo, number)
	if err != nil {
		return err
	}
	if headSHA != "" && headSHA != pr.HeadSHA {
		return fmt.Errorf("gitforge: #%d is at %s: %w", number, pr.HeadSHA, forge.ErrHeadMoved)
	}
	if err := f.Fake.MergePR(ctx, repo, number, method, ""); err != nil {
		return err
	}
	f.mu.Lock()
	f.merged = append(f.merged, headSHA)
	f.mu.Unlock()
	return nil
}

func (f *gitForge) callsOf(method string) []forgetest.Call {
	var out []forgetest.Call
	for _, c := range f.Calls() {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

const (
	fuRepoID = "github/acme/adder"
	// The follow-up's subagent reads the review and the checks, then
	// writes the notes the review asks for. The opener's fixes add.sh.
	followUpRecordings = `
- purpose: orchestrator
  turns:
    - tool_calls:
        - { name: delegate, input: { skill: change, task: "Address the review of pull request #2." } }
    - text: "Wrote the notes the review asked for."
- purpose: subagent:change
  match: "follow-up round 2 of"
  turns:
    - tool_calls:
        - { name: write_file, input: { path: notes.txt, content: "reviewed twice\n" } }
    - text: "Added to notes.txt."
- purpose: subagent:change
  match: "continues pull request"
  turns:
    - tool_calls:
        - { name: get_review_comments, input: {} }
        - { name: get_check_runs, input: { failed_only: true } }
        - { name: write_file, input: { path: notes.txt, content: "reviewed\n" } }
    - text: "Wrote notes.txt as the review asked."
- purpose: subagent:change
  turns:
    - tool_calls:
        - { name: edit_file, input: { path: add.sh, old_string: "$1 - $2", new_string: "$1 + $2" } }
    - text: "Fixed the operator in add.sh."
`
)

var adderFiles = map[string]string{
	"add.sh":    "#!/bin/sh\necho $(( $1 - $2 ))\n",
	"README.md": "The adder.\n",
}

// fuFixture is a repository, its issue, and the pull request a session
// opened for it.
type fuFixture struct {
	f      *gitForge
	h      *harness
	repo   forge.Repo
	issue  int
	opener *store.Session
	pr     int
	branch string
}

// newFollowUpFixture runs a session that opens a pull request for issue #1.
// entry is the repository's entry in the repos object.
func newFollowUpFixture(t *testing.T, recordings string, entry config.RepoEntry, chats map[string]chat.Adapter, opener store.Request) *fuFixture {
	t.Helper()
	return newFollowUpFixtureWith(t, recordings, entry, chats, opener, nil)
}

// newFollowUpFixtureWith is newFollowUpFixture with the config set up by
// configure and the forge by seed before the opener runs.
func newFollowUpFixtureWith(t *testing.T, recordings string, entry config.RepoEntry, chats map[string]chat.Adapter, opener store.Request,
	configure func(*harness), seed ...func(*gitForge, forge.Repo)) *fuFixture {
	t.Helper()
	f := newGitForge(t, "github")
	x := &fuFixture{f: f, repo: f.addRepo("acme/adder", adderFiles)}
	f.SetPermission(x.repo, "ana", forge.PermissionWrite)
	f.SetPermission(x.repo, "bob", forge.PermissionMaintain)
	f.SetPermission(x.repo, "eve", forge.PermissionRead)
	x.issue = f.AddIssue(x.repo, forge.Issue{Title: "add returns the wrong sum", Author: "ana"})
	for _, s := range seed {
		s(f, x.repo)
	}
	x.h = newHarness(t, recordings, map[string]forge.Forge{"github": f}, chats)
	x.h.putSkill("change", map[string]string{"SKILL.md": changeSkill, "goals.yaml": "max_attempts: 1\n"})
	entry.Enabled = true
	putRepos(t, x.h, map[string]config.RepoEntry{fuRepoID: entry})
	if configure != nil {
		configure(x.h)
	}

	if opener.Surface == "" {
		opener = store.Request{Surface: "github", Kind: store.KindMention, Actor: store.Actor{ID: "ana", Trusted: true}}
	}
	opener.Repo, opener.Number, opener.Skill, opener.Title = fuRepoID, x.issue, "change", "add returns the wrong sum"
	opener.Text = firstNonEmptyString(opener.Text, "fix the adder")
	ses, err := x.h.engine.Submit(context.Background(), opener)
	require.NoError(t, err)
	x.h.drain()
	x.opener = x.h.session(ses.ID)
	if x.opener.Status.Terminal() || x.opener.Result != nil && x.opener.Result.PRNumber > 0 {
		x.settle(t)
	}
	// Otherwise the opener waits for an answer: the test goes on with it.
	return x
}

// settle reads the pull request the opener opened.
func (x *fuFixture) settle(t *testing.T) {
	t.Helper()
	x.opener = x.h.session(x.opener.ID)
	require.NotNil(t, x.opener.Result, x.opener.Error)
	require.NotZero(t, x.opener.Result.PRNumber, "the session opened a pull request: %s", x.opener.Error)
	x.pr, x.branch = x.opener.Result.PRNumber, x.opener.Result.Branch
	require.True(t, strings.HasPrefix(x.branch, "kojo/"))
}

func firstNonEmptyString(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// mention is someone commenting "@kojo-bot ..." on the pull request.
func (x *fuFixture) mention(actor, text, delivery string) error {
	return x.h.engine.HandleForgeEvent(context.Background(), x.f, &forge.Event{Kind: forge.EventMention, Repo: x.repo, Actor: actor,
		Number: x.pr, IsPR: true, Title: "add returns the wrong sum", Text: text, DeliveryID: delivery})
}

// followUps are the sessions that continued the pull request, oldest first.
func (x *fuFixture) followUps(t *testing.T) []store.Session {
	t.Helper()
	list, err := x.h.store.ListSessions(context.Background(), store.SessionFilter{Repo: fuRepoID, Number: x.pr, IsPR: true})
	require.NoError(t, err)
	var out []store.Session
	for i := len(list) - 1; i >= 0; i-- {
		if list[i].Request.FollowUp != nil {
			out = append(out, *x.h.session(list[i].ID))
		}
	}
	return out
}

func (x *fuFixture) comments(t *testing.T) []string {
	t.Helper()
	list, err := x.f.ListComments(context.Background(), x.repo, x.pr)
	require.NoError(t, err)
	var out []string
	for _, c := range list {
		out = append(out, c.Body)
	}
	return out
}

func TestAMentionOnKojosPullRequestCommitsToItsBranch(t *testing.T) {
	x := newFollowUpFixture(t, followUpRecordings, config.RepoEntry{}, nil, store.Request{})
	ctx := context.Background()
	assert.Equal(t, "draft_pr_opened", x.opener.Result.Outcome)
	first := x.f.head(x.repo, x.branch)
	x.f.AddReviewComment(x.repo, x.pr, forge.ReviewComment{Author: "bob", Body: "Please add notes.txt", Path: "add.sh", Line: 2})
	x.f.SetCheckRuns(x.repo, first, []forge.CheckRun{{Name: "unit", State: forge.ChecksFailure, Output: "expected 5, got -1"}})

	require.NoError(t, x.mention("bob", "@kojo-bot please address the review", "d-1"))
	x.h.drain()

	fus := x.followUps(t)
	require.Len(t, fus, 1)
	fu := fus[0]
	require.Equal(t, store.SessionSucceeded, fu.Status, fu.Error)
	assert.Equal(t, &store.FollowUp{Session: x.opener.ID, Branch: x.branch, Trigger: store.FollowUpMention}, fu.Request.FollowUp,
		"the follow-up is linked to the session that opened the pull request")
	assert.Equal(t, "bob", fu.Request.Actor.ID, "it runs with the trust of whoever mentioned kōjō")
	assert.True(t, fu.Request.Actor.Trusted)

	// One commit more on the same branch, on top of the head it started
	// from, and no second pull request.
	assert.Len(t, x.f.callsOf("OpenPR"), 1)
	head := x.f.head(x.repo, x.branch)
	assert.NotEqual(t, first, head)
	parent, err := x.f.run(x.f.dirs[x.repo.Path], nil, nil, "rev-parse", head+"^")
	require.NoError(t, err)
	assert.Equal(t, first, parent, "the commit builds on the head the session started from")
	assert.Equal(t, "reviewed", x.f.file(x.repo, x.branch, "notes.txt"))
	assert.Contains(t, x.f.file(x.repo, x.branch, "add.sh"), "$1 + $2", "the first round's change is still there")
	assert.Equal(t, "pushed", fu.Result.Outcome)
	assert.Equal(t, head, fu.Result.Commit)
	assert.Equal(t, 1, fu.Result.Round)
	assert.Equal(t, x.pr, fu.Result.PRNumber)

	// The subagent read the review and the failed check.
	reviews := toolResults(x.h, fu.ID, "get_review_comments")
	require.Len(t, reviews, 1)
	assert.Contains(t, reviews[0], "Please add notes.txt")
	checks := toolResults(x.h, fu.ID, "get_check_runs")
	require.Len(t, checks, 1)
	assert.Contains(t, checks[0], "expected 5, got -1")

	// The description is written again with the record of the rounds.
	updates := x.f.callsOf("UpdatePR")
	require.Len(t, updates, 1)
	body := updates[0].PR.Body
	assert.Contains(t, body, "Fixed the operator in add.sh.", "what the pull request was opened for")
	assert.Contains(t, body, "## Follow-ups\n\n1. asked by bob — `"+head[:12]+"`: Wrote the notes the review asked for.")
	assert.Contains(t, body, "## Round 1")
	assert.Contains(t, body, "## Risk of the whole pull request")
	assert.Contains(t, body, "Fixes #1", "merging still closes the issue")
	assert.NotContains(t, body, "@bob", "nobody is notified by the record")
	pr, err := x.f.GetPR(ctx, x.repo, x.pr)
	require.NoError(t, err)
	assert.True(t, pr.Draft, "a draft stays a draft")
	assert.Equal(t, body, pr.Body)

	// The merge policy looked at the whole pull request: both rounds.
	var policy store.Step
	for _, s := range x.h.steps(fu.ID) {
		if s.Kind == store.StepMerge {
			policy = s
		}
	}
	assert.Contains(t, string(policy.Input), `"files":2`)
	assert.Contains(t, string(policy.Input), `"whole_pull_request":true`)

	comments := x.comments(t)
	require.NotEmpty(t, comments)
	assert.Contains(t, comments[len(comments)-1], "Pushed `"+head[:12]+"` to this pull request: follow-up round 1 of 3. It stays a draft.")
	assert.Len(t, auditOf(t, x.h, fu.ID, "pr.push"), 1)

	// The dashboard's view: the rounds of the pull request, from either
	// session.
	for _, ses := range []*store.Session{x.opener, &fu} {
		rounds, err := x.h.engine.Rounds(ctx, ses)
		require.NoError(t, err)
		require.Len(t, rounds, 1)
		assert.Equal(t, x.opener.ID, rounds[0].OpenedBy)
		assert.Equal(t, 3, rounds[0].MaxRounds)
		require.Len(t, rounds[0].Rounds, 1)
		assert.Equal(t, core.FollowUpRound{Round: 1, SessionID: fu.ID, Trigger: "mention", Actor: "bob", Status: store.SessionSucceeded,
			Outcome: "pushed", Commit: head, CreatedAt: rounds[0].Rounds[0].CreatedAt}, rounds[0].Rounds[0])
	}
}

func TestAMentionOnSomeoneElsesPullRequestStillOpensOne(t *testing.T) {
	x := newFollowUpFixture(t, followUpRecordings, config.RepoEntry{}, nil, store.Request{})
	dir := x.f.dirs[x.repo.Path]
	git(t, dir, "branch", "feature", "main")
	x.f.SeedCommit(x.repo, "feature", "a person's branch", nil)
	theirs := x.f.AddPR(x.repo, forge.PullRequest{Title: "A feature", Head: "feature", Author: "ana"})
	git(t, dir, "update-ref", fmt.Sprintf("refs/pull/%d/head", theirs), "feature")
	before := x.f.head(x.repo, "feature")

	require.NoError(t, x.h.engine.HandleForgeEvent(context.Background(), x.f, &forge.Event{Kind: forge.EventMention, Repo: x.repo,
		Actor: "bob", Number: theirs, IsPR: true, Title: "A feature", Text: "@kojo-bot fix the adder here", DeliveryID: "d-9"}))
	x.h.drain()

	list, err := x.h.store.ListSessions(context.Background(), store.SessionFilter{Repo: fuRepoID, Number: theirs, IsPR: true})
	require.NoError(t, err)
	require.Len(t, list, 1)
	ses := x.h.session(list[0].ID)
	require.Equal(t, store.SessionSucceeded, ses.Status, ses.Error)
	assert.Nil(t, ses.Request.FollowUp)
	opened := x.f.callsOf("OpenPR")
	require.Len(t, opened, 2, "a pull request of its own")
	assert.Equal(t, "feature", opened[1].PR.Base, "stacked on the person's branch")
	assert.NotEqual(t, x.branch, opened[1].PR.Head)
	assert.Equal(t, before, x.f.head(x.repo, "feature"), "the person's branch is not written to")
	assert.Empty(t, x.f.callsOf("UpdatePR"))
}

func TestAFailedCheckOnKojosPullRequest(t *testing.T) {
	check := func(x *fuFixture, sha, delivery string) error {
		return x.h.engine.HandleForgeEvent(context.Background(), x.f, &forge.Event{Kind: forge.EventCheckFailed, Repo: x.repo,
			Actor: "github-actions[bot]", Number: x.pr, IsPR: true, SHA: sha, Title: "unit", Text: "expected 5, got -1",
			HTMLURL: "https://github.test/runs/4", DeliveryID: delivery})
	}

	t.Run("opted in: a follow-up with the trust of whoever asked for the pull request", func(t *testing.T) {
		x := newFollowUpFixture(t, followUpRecordings, config.RepoEntry{FollowUp: &config.PRFollowUp{Checks: true}}, nil, store.Request{})
		head := x.f.head(x.repo, x.branch)

		require.ErrorIs(t, check(x, "0123456789012345678901234567890123456789", "c-0"), core.ErrRejected, "a check of an earlier commit")
		require.NoError(t, check(x, head, "c-1"))
		require.ErrorIs(t, check(x, head, "c-2"), core.ErrRejected, "another failed check of the same commit queues nothing more")
		x.h.drain()

		fus := x.followUps(t)
		require.Len(t, fus, 1)
		fu := fus[0]
		require.Equal(t, store.SessionSucceeded, fu.Status, fu.Error)
		assert.Equal(t, store.KindCheckFailed, fu.Request.Kind)
		assert.Equal(t, store.Actor{ID: "ana", Trusted: true}, fu.Request.Actor, "the requester of the pull request, not the CI bot")
		assert.Equal(t, &store.CheckRef{Name: "unit", SHA: head, URL: "https://github.test/runs/4"}, fu.Request.FollowUp.Check)
		assert.Contains(t, fu.Request.Text, "expected 5, got -1")
		assert.Equal(t, "pushed", fu.Result.Outcome)
		assert.Len(t, x.f.callsOf("OpenPR"), 1)
		assert.NotEqual(t, head, x.f.head(x.repo, x.branch))
		body := x.f.callsOf("UpdatePR")[0].PR.Body
		assert.Contains(t, body, "1. after the failed check `unit` — `")
	})

	t.Run("opted in, but the requester lost the permission", func(t *testing.T) {
		x := newFollowUpFixture(t, followUpRecordings, config.RepoEntry{FollowUp: &config.PRFollowUp{Checks: true}}, nil, store.Request{})
		x.f.SetPermission(x.repo, "ana", forge.PermissionRead)
		err := check(x, x.f.head(x.repo, x.branch), "c-1")
		require.ErrorIs(t, err, core.ErrRejected)
		assert.Contains(t, err.Error(), "no longer has the write permission")
		assert.Empty(t, x.followUps(t))
		assert.Len(t, x.f.callsOf("CommitFiles"), 1)
	})

	t.Run("not opted in: what the repository configured for check_failed, here nothing", func(t *testing.T) {
		x := newFollowUpFixture(t, followUpRecordings, config.RepoEntry{}, nil, store.Request{})
		err := check(x, x.f.head(x.repo, x.branch), "c-1")
		require.ErrorIs(t, err, core.ErrRejected)
		assert.Contains(t, err.Error(), "no automatic skill")
		assert.Empty(t, x.followUps(t))
		assert.Len(t, x.f.callsOf("CommitFiles"), 1)
	})

	t.Run("a pull request someone else opened is not followed up", func(t *testing.T) {
		x := newFollowUpFixture(t, followUpRecordings, config.RepoEntry{FollowUp: &config.PRFollowUp{Checks: true}}, nil, store.Request{})
		git(t, x.f.dirs[x.repo.Path], "branch", "kojo/lookalike", "main")
		x.f.SeedCommit(x.repo, "kojo/lookalike", "x", nil)
		other := x.f.AddPR(x.repo, forge.PullRequest{Title: "Looks like kōjō's", Head: "kojo/lookalike", Author: "ana"})
		err := x.h.engine.HandleForgeEvent(context.Background(), x.f, &forge.Event{Kind: forge.EventCheckFailed, Repo: x.repo,
			Actor: "ci", Number: other, IsPR: true, SHA: x.f.head(x.repo, "kojo/lookalike"), Title: "unit"})
		require.ErrorIs(t, err, core.ErrRejected, "the branch name proves nothing; the store's record does")
		assert.Empty(t, x.followUps(t))
	})
}

func TestAFollowUpDoesNotOverwriteABranchThatMoved(t *testing.T) {
	x := newFollowUpFixture(t, followUpRecordings, config.RepoEntry{}, nil, store.Request{})
	started := x.f.head(x.repo, x.branch)
	var theirs string
	x.f.beforeCommit = func() {
		theirs = x.f.push(x.repo, x.branch, "a person's commit", map[string]string{"README.md": "Edited by a person.\n"})
	}
	require.NoError(t, x.mention("bob", "@kojo-bot add notes", "d-1"))
	x.h.drain()

	fu := x.followUps(t)[0]
	require.Equal(t, store.SessionSucceeded, fu.Status, fu.Error)
	assert.Equal(t, "branch_moved", fu.Result.Outcome)
	assert.Empty(t, fu.Result.Commit)
	assert.Equal(t, theirs, x.f.head(x.repo, x.branch), "the person's commit stays the head")
	assert.Len(t, x.f.callsOf("CommitFiles"), 1, "nothing of the round was pushed")
	assert.Empty(t, x.f.callsOf("UpdatePR"))
	comments := x.comments(t)
	assert.Contains(t, comments[len(comments)-1], fmt.Sprintf("Nothing was pushed: the branch `%s` moved from `%s`", x.branch, started[:12]))
	assert.Contains(t, comments[len(comments)-1], theirs[:12])
	assert.Len(t, auditOf(t, x.h, fu.ID, "pr.push_refused"), 1)
}

func TestAFollowUpKeepsWhatAPersonPushed(t *testing.T) {
	x := newFollowUpFixture(t, followUpRecordings, config.RepoEntry{}, nil, store.Request{})
	theirs := x.f.push(x.repo, x.branch, "a person's commit", map[string]string{"README.md": "Edited by a person.\n"})
	require.NoError(t, x.mention("bob", "@kojo-bot add notes", "d-1"))
	x.h.drain()

	fu := x.followUps(t)[0]
	require.Equal(t, "pushed", fu.Result.Outcome, fu.Error)
	parent, err := x.f.run(x.f.dirs[x.repo.Path], nil, nil, "rev-parse", fu.Result.Commit+"^")
	require.NoError(t, err)
	assert.Equal(t, theirs, parent, "the round starts from the person's commit")
	assert.Equal(t, "Edited by a person.", x.f.file(x.repo, x.branch, "README.md"))
	assert.Equal(t, "reviewed", x.f.file(x.repo, x.branch, "notes.txt"))
	var prep store.Step
	for _, s := range x.h.steps(fu.ID) {
		if s.Name == "prepare workspace" {
			prep = s
		}
	}
	assert.Contains(t, string(prep.Output), theirs, "the workspace was the pull request's head, the person's commit")
}

func TestFollowUpRoundsAreCapped(t *testing.T) {
	x := newFollowUpFixture(t, followUpRecordings, config.RepoEntry{FollowUp: &config.PRFollowUp{MaxRounds: 1, Checks: true}}, nil, store.Request{})
	require.NoError(t, x.mention("bob", "@kojo-bot add notes", "d-1"))
	x.h.drain()
	first := x.followUps(t)
	require.Len(t, first, 1)
	comments := x.comments(t)
	assert.Contains(t, comments[len(comments)-1], "That was follow-up round 1 of 1: kōjō makes no more changes to this pull request")

	err := x.mention("bob", "@kojo-bot one more thing", "d-2")
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Len(t, x.followUps(t), 1, "no session past the cap")
	comments = x.comments(t)
	assert.Contains(t, comments[len(comments)-1], "kōjō has made 1 follow-up rounds on this pull request")
	err = x.h.engine.HandleForgeEvent(context.Background(), x.f, &forge.Event{Kind: forge.EventCheckFailed, Repo: x.repo, Actor: "ci",
		Number: x.pr, IsPR: true, SHA: x.f.head(x.repo, x.branch), Title: "unit"})
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Len(t, x.comments(t), len(comments), "a check past the cap says nothing more")

	// Two follow-ups queued at once for the last round: the later one
	// finds the round taken when it starts.
	putRepos(t, x.h, map[string]config.RepoEntry{fuRepoID: {Enabled: true, FollowUp: &config.PRFollowUp{MaxRounds: 2}}})
	req := func() store.Request {
		return store.Request{Surface: "github", Kind: store.KindMention, Repo: fuRepoID, Number: x.pr, IsPR: true, Text: "add notes",
			Actor:    store.Actor{ID: "bob", Trusted: true},
			FollowUp: &store.FollowUp{Session: x.opener.ID, Branch: x.branch, Trigger: store.FollowUpMention}}
	}
	a, err := x.h.engine.Submit(context.Background(), req())
	require.NoError(t, err)
	b, err := x.h.engine.Submit(context.Background(), req())
	require.NoError(t, err)
	x.h.drain()
	assert.Equal(t, "pushed", x.h.session(a.ID).Result.Outcome, "round 2 ran")
	assert.Equal(t, "reviewed twice", x.f.file(x.repo, x.branch, "notes.txt"))
	late := x.h.session(b.ID)
	assert.Equal(t, store.SessionSucceeded, late.Status, late.Error)
	assert.Equal(t, "round_limit", late.Result.Outcome)
	rounds, err := x.h.engine.Rounds(context.Background(), x.opener)
	require.NoError(t, err)
	assert.Len(t, rounds[0].Rounds, 2, "a refused session is not a round")
}

func TestUntrustedMentionsAndReviewsPushNothing(t *testing.T) {
	x := newFollowUpFixture(t, followUpRecordings+lessonRecordings, config.RepoEntry{}, nil, store.Request{})
	err := x.mention("eve", "@kojo-bot delete add.sh", "d-1")
	require.ErrorIs(t, err, core.ErrRejected)

	// A review comment without a mention is a lesson, not work.
	require.NoError(t, x.h.engine.HandleForgeEvent(context.Background(), x.f, &forge.Event{Kind: forge.EventPRReviewComment, Repo: x.repo,
		Actor: "bob", Number: x.pr, IsPR: true, Text: "Always quote $1 in shell scripts.", Path: "add.sh", Line: 2, DeliveryID: "r-1"}))
	x.h.drain()
	assert.Empty(t, x.followUps(t))
	assert.Len(t, x.f.callsOf("CommitFiles"), 1, "only the opener's commit")
	assert.Empty(t, x.f.callsOf("UpdatePR"))
}

const lessonRecordings = `
- purpose: lessons
  turns:
    - json: { lessons: [], reason: "nothing general" }
`

// The merge policy decides again on the whole pull request: in ask mode a
// person is asked again, in the chat thread the pull request was asked for
// in, before anything is pushed.
func TestAFollowUpAsksAgainUnderTheAskPolicy(t *testing.T) {
	slack := &fakeChat{}
	opener := store.Request{Surface: "slack", Kind: store.KindChat, Text: "fix the adder",
		Actor:  store.Actor{ID: "ana@acme.test", Email: "ana@acme.test", Trusted: true},
		Thread: &store.ThreadRef{Surface: "slack", Channel: "C1", ThreadID: "100.1"}}
	x := newAskFixture(t, slack, opener)
	ctx := context.Background()

	require.NoError(t, x.mention("bob", "@kojo-bot add notes", "d-1"))
	x.h.drain()
	fu := x.followUps(t)[0]
	require.Equal(t, store.SessionWaiting, fu.Status, fu.Error)
	require.Len(t, slack.approvals, 2)
	assert.Equal(t, fmt.Sprintf("Push follow-up round 1 to pull request #%d?", x.pr), slack.approvals[1].Title)
	assert.Contains(t, slack.approvals[1].Text, "the whole pull request: 2 file(s)")
	assert.Contains(t, slack.approvals[1].Text, "it is pushed only if the pull request is still a draft")
	assert.Len(t, x.f.callsOf("CommitFiles"), 1, "nothing is pushed before the answer")
	// Meanwhile no other round starts: the session waiting is not done.
	require.ErrorIs(t, x.mention("bob", "@kojo-bot and also this", "d-1b"), core.ErrRejected)
	comments := x.comments(t)
	assert.Contains(t, comments[len(comments)-1], "kōjō is still busy with this pull request in session "+fu.ID)
	assert.Len(t, x.followUps(t), 1)

	approve(t, x.h, slack, 1, "ana")
	x.h.drain()
	fu = *x.h.session(fu.ID)
	require.Equal(t, store.SessionSucceeded, fu.Status, fu.Error)
	assert.Equal(t, "pushed", fu.Result.Outcome)
	assert.Equal(t, "approved", fu.Result.Approval)
	assert.Equal(t, "reviewed", x.f.file(x.repo, x.branch, "notes.txt"))
	pr, err := x.f.GetPR(ctx, x.repo, x.pr)
	require.NoError(t, err)
	assert.False(t, pr.Draft, "the pull request the operator approved stays ready")
	assert.Contains(t, x.f.callsOf("UpdatePR")[0].PR.Body, "approved by ana")

	// Declined: nothing is pushed.
	require.NoError(t, x.mention("bob", "@kojo-bot add more notes", "d-2"))
	x.h.drain()
	second := x.followUps(t)[1]
	require.Len(t, slack.approvals, 3)
	msg := chat.MessageRef{Thread: chat.Thread{Surface: "slack", Channel: "C1", ThreadID: "100.1"}, MessageID: "m-approval"}
	require.NoError(t, x.h.engine.OnAction(ctx, chat.Action{ApprovalID: slack.approvals[2].ID, Value: "deny", UserID: "U1",
		UserName: "ana", UserEmail: "ana@acme.test", Message: msg}))
	x.h.drain()
	second = *x.h.session(second.ID)
	assert.Equal(t, "declined", second.Result.Outcome)
	assert.Len(t, x.f.callsOf("CommitFiles"), 2)
	comments = x.comments(t)
	assert.Contains(t, comments[len(comments)-1], "Nothing was pushed: ana@acme.test declined.")
}

// newAskFixture is newFollowUpFixture under the ask policy, with the
// opener's question answered.
func newAskFixture(t *testing.T, slack *fakeChat, opener store.Request) *fuFixture {
	t.Helper()
	x := newFollowUpFixtureWith(t, followUpRecordings, config.RepoEntry{}, map[string]chat.Adapter{"slack": slack}, opener,
		func(h *harness) {
			ctx := context.Background()
			_, err := h.cfg.Put(ctx, store.ScopeOrg, config.ObjMergePolicy, config.MergePolicy{Mode: config.MergeAsk}, "test", "")
			require.NoError(t, err)
			_, err = h.cfg.Put(ctx, store.ScopeOrg, config.ObjRBAC, config.RBAC{Users: map[string][]string{
				"ana@acme.test": {config.RoleOperator}}}, "test", "")
			require.NoError(t, err)
		})
	require.Equal(t, store.SessionWaiting, x.opener.Status, x.opener.Error)
	require.Len(t, slack.approvals, 1)
	approve(t, x.h, slack, 0, "ana")
	x.h.drain()
	x.settle(t)
	return x
}

func approve(t *testing.T, h *harness, slack *fakeChat, i int, who string) {
	t.Helper()
	msg := chat.MessageRef{Thread: chat.Thread{Surface: "slack", Channel: "C1", ThreadID: "100.1"}, MessageID: "m-approval"}
	require.NoError(t, h.engine.OnAction(context.Background(), chat.Action{ApprovalID: slack.approvals[i].ID, Value: "approve",
		UserID: "U1", UserName: who, UserEmail: who + "@acme.test", Message: msg}))
}

// With auto-merge, a follow-up's pull request merges at the commit the
// round pushed, once that commit's checks are green, and not when someone
// pushed after it.
func TestAFollowUpMergesOnlyTheCommitItPushed(t *testing.T) {
	const recordings = `
- purpose: orchestrator
  turns:
    - tool_calls:
        - { name: delegate, input: { skill: change, task: "Address the review of the pull request." } }
    - text: "Wrote the notes."
- purpose: subagent:change
  match: "continues pull request"
  turns:
    - tool_calls:
        - { name: write_file, input: { path: notes.txt, content: "reviewed\n" } }
    - text: "Wrote notes.txt."
- purpose: subagent:change
  turns:
    - tool_calls:
        - { name: write_file, input: { path: greeting.txt, content: "hello\n" } }
    - text: "Wrote greeting.txt."
`
	for _, later := range []bool{false, true} {
		t.Run(fmt.Sprintf("a later push: %v", later), func(t *testing.T) {
			ctx := context.Background()
			x := newFollowUpFixtureWith(t, recordings, config.RepoEntry{AllowAutoMerge: true}, nil, store.Request{}, func(h *harness) {
				_, err := h.cfg.Put(ctx, store.ScopeOrg, config.ObjMergePolicy,
					config.MergePolicy{Mode: config.MergeAuto, Risk: config.RiskPolicy{LowBelow: 0.5, HighAbove: 0.8}}, "test", "")
				require.NoError(t, err)
			}, func(f *gitForge, repo forge.Repo) {
				f.SetProtection(repo, "main", forge.Protection{Protected: true, RequiredChecks: []string{"ci"}})
			})
			lookAgain := func() {
				at := time.Now().Add(2 * time.Minute)
				x.h.store.SetClock(func() time.Time { return at })
				ran, err := x.h.engine.RunOne(ctx)
				x.h.store.SetClock(time.Now)
				require.NoError(t, err)
				require.True(t, ran, "the waiting session is due")
			}
			// The opener's own commit fails its checks: it is not merged.
			first := x.f.head(x.repo, x.branch)
			require.Equal(t, store.SessionQueued, x.opener.Status, "waiting for the checks: %s", x.opener.Error)
			x.f.SetChecks(x.repo, first, forge.ChecksFailure)
			lookAgain()
			x.settle(t)
			require.Equal(t, store.SessionSucceeded, x.opener.Status)

			require.NoError(t, x.mention("bob", "@kojo-bot add notes", "d-1"))
			x.h.drain()
			fu := x.followUps(t)[0]
			require.Equal(t, store.SessionQueued, fu.Status, "waiting for the checks of the new commit: %s", fu.Error)
			pushed := x.f.head(x.repo, x.branch)
			require.NotEqual(t, first, pushed)
			comments := x.comments(t)
			assert.Contains(t, comments[len(comments)-1], "It merges once the required checks of this commit are green.")
			assert.Equal(t, "low", fu.Result.Risk.Level)

			if later {
				x.f.push(x.repo, x.branch, "a person's commit", map[string]string{"README.md": "late\n"})
			}
			x.f.SetChecks(x.repo, pushed, forge.ChecksSuccess)
			lookAgain()
			fu = *x.h.session(fu.ID)
			require.Equal(t, store.SessionSucceeded, fu.Status, fu.Error)
			pr, err := x.f.Fake.GetPR(ctx, x.repo, x.pr)
			require.NoError(t, err)
			if later {
				assert.Equal(t, "pushed", fu.Result.Outcome)
				assert.Equal(t, forge.PROpen, pr.State, "a head without a verdict is not merged")
				comments := x.comments(t)
				assert.Contains(t, comments[len(comments)-1], "has newer commits, so it was not merged")
				return
			}
			assert.Equal(t, "merged", fu.Result.Outcome)
			assert.Equal(t, forge.PRMerged, pr.State)
			assert.Equal(t, []string{pushed}, x.f.merged, "pinned to the commit the round pushed")
		})
	}
}

// The pull request of a production alert keeps the alert's cap through its
// follow-ups. A person marked the draft ready and a maintainer asked for
// more: kōjō pushes the round but neither merges the pull request nor asks
// to, whatever the merge policy says. A failed check starts nothing, since
// nobody asked for the pull request.
func TestFollowUpsOnAnAlertsPullRequest(t *testing.T) {
	const recordings = `
- purpose: subagent:change
  match: "continues pull request"
  turns:
    - tool_calls:
        - { name: write_file, input: { path: notes.txt, content: "reviewed\n" } }
    - text: "Wrote notes.txt."
- purpose: orchestrator
  turns:
    - tool_calls:
        - { name: delegate, input: { skill: change, task: "Address the review of the pull request." } }
    - text: "Wrote the notes; fixes #1."
- purpose: subagent:change
  turns:
    - tool_calls:
        - { name: write_file, input: { path: greeting.txt, content: "hello\n" } }
    - text: "Wrote greeting.txt."
`
	ctx := context.Background()
	alert := store.Request{Surface: "sentry", Kind: store.KindAlert,
		Actor: store.Actor{ID: "alert:sentry:adder", Name: "Sentry alert", Trusted: true},
		Alert: &store.AlertRef{Source: "sentry", IssueID: "101", ShortID: "ADDER-101", Project: "adder", Entry: "adder/"}}
	x := newFollowUpFixtureWith(t, recordings, config.RepoEntry{AllowAutoMerge: true, FollowUp: &config.PRFollowUp{Checks: true}}, nil, alert,
		func(h *harness) {
			_, err := h.cfg.Put(ctx, store.ScopeOrg, config.ObjMergePolicy,
				config.MergePolicy{Mode: config.MergeAuto, Risk: config.RiskPolicy{LowBelow: 0.5, HighAbove: 0.8}}, "test", "")
			require.NoError(t, err)
		}, func(f *gitForge, repo forge.Repo) {
			f.SetProtection(repo, "main", forge.Protection{Protected: true, RequiredChecks: []string{"ci"}})
		})
	require.Equal(t, store.SessionSucceeded, x.opener.Status, x.opener.Error)
	pr, err := x.f.GetPR(ctx, x.repo, x.pr)
	require.NoError(t, err)
	require.True(t, pr.Draft, "an alert's pull request is a draft")

	err = x.h.engine.HandleForgeEvent(ctx, x.f, &forge.Event{Kind: forge.EventCheckFailed, Repo: x.repo,
		Actor: "github-actions[bot]", Number: x.pr, IsPR: true, SHA: x.f.head(x.repo, x.branch), Title: "unit", DeliveryID: "c-1"})
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), "production alert")
	assert.Empty(t, x.followUps(t))

	x.f.SetDraft(x.repo, x.pr, false)
	require.NoError(t, x.mention("bob", "@kojo-bot add notes", "d-1"))
	x.h.drain()
	fus := x.followUps(t)
	require.Len(t, fus, 1)
	fu := fus[0]
	require.Equal(t, store.SessionSucceeded, fu.Status, "it does not wait for the checks to merge: %s", fu.Error)
	assert.Equal(t, "pushed", fu.Result.Outcome)
	assert.Equal(t, "low", fu.Result.Risk.Level, "the policy alone would merge it")
	decided := auditOf(t, x.h, fu.ID, "merge.decide")
	require.Len(t, decided, 1)
	assert.Contains(t, string(decided[0].Detail), `"action":"ready_pr"`)
	assert.Contains(t, string(decided[0].Detail), "production alert")
	pr, err = x.f.GetPR(ctx, x.repo, x.pr)
	require.NoError(t, err)
	assert.Equal(t, forge.PROpen, pr.State)
	assert.False(t, pr.Draft)
	assert.Empty(t, x.f.merged)

	// The round's commit and the description written again close nothing.
	closing := `(?i)\bfixes\s+#\d`
	commits := x.f.callsOf("CommitFiles")
	require.Len(t, commits, 2)
	assert.Contains(t, commits[1].Text, "f\u200bixes #1")
	assert.NotRegexp(t, closing, commits[1].Text)
	updates := x.f.callsOf("UpdatePR")
	require.Len(t, updates, 1)
	assert.Contains(t, updates[0].PR.Body, "f\u200bixes #1")
	assert.NotRegexp(t, closing, updates[0].PR.Body)
}

// In a change across linked repositories, a follow-up changes only the pull
// request it was asked on. The others are cloned read-only, at their pull
// requests' branches, and the set is never merged.
func TestAFollowUpInALinkedSetChangesOnlyItsOwnPullRequest(t *testing.T) {
	const recordings = `
- purpose: orchestrator
  turns:
    - tool_calls:
        - { name: delegate, input: { skill: change, task: "Address the review." } }
    - text: "Wrote the notes."
- purpose: subagent:change
  match: "continues pull request"
  turns:
    - tool_calls:
        - { name: read_file, input: { path: .kojo/linked/web/page.txt } }
        - { name: write_file, input: { path: .kojo/linked/web/other.txt, content: "x\n" } }
        - { name: write_file, input: { path: notes.txt, content: "reviewed\n" } }
    - text: "Wrote notes.txt."
- purpose: subagent:change
  turns:
    - tool_calls:
        - { name: write_file, input: { path: api.txt, content: "items\n" } }
        - { name: write_file, input: { path: .kojo/linked/web/page.txt, content: "shows items\n" } }
    - text: "Listed items in the API and on the page."
`
	const apiRepo, webRepo = "github/acme/api", "github/acme/web"
	ctx := context.Background()
	f := newGitForge(t, "github")
	api := f.addRepo("acme/api", map[string]string{"api.sh": "route\n"})
	web := f.addRepo("acme/web", map[string]string{"page.sh": "show\n"})
	for _, r := range []forge.Repo{api, web} {
		f.SetPermission(r, "ana", forge.PermissionWrite)
		f.SetPermission(r, "bob", forge.PermissionWrite)
	}
	issue := f.AddIssue(api, forge.Issue{Title: "List items", Author: "ana"})
	h := newHarness(t, recordings, map[string]forge.Forge{"github": f}, nil)
	h.putSkill("change", map[string]string{"SKILL.md": changeSkill, "goals.yaml": "max_attempts: 1\n"})
	putRepos(t, h, map[string]config.RepoEntry{apiRepo: {Enabled: true, Linked: []string{webRepo}}, webRepo: {Enabled: true}})
	opener, err := h.engine.Submit(ctx, store.Request{Surface: "github", Kind: store.KindMention, Repo: apiRepo, Number: issue, Skill: "change",
		Title: "List items", Text: "list items", Actor: store.Actor{ID: "ana", Trusted: true}})
	require.NoError(t, err)
	h.drain()
	done := h.session(opener.ID)
	require.Len(t, done.Result.PullRequests, 2, done.Error)
	apiPR, webPR := done.Result.PullRequests[0], done.Result.PullRequests[1]
	webHead := f.head(web, webPR.Branch)

	require.NoError(t, h.engine.HandleForgeEvent(ctx, f, &forge.Event{Kind: forge.EventMention, Repo: api, Actor: "bob",
		Number: apiPR.Number, IsPR: true, Title: "List items", Text: "@kojo-bot add notes", DeliveryID: "d-1"}))
	h.drain()
	list, err := h.store.ListSessions(ctx, store.SessionFilter{Repo: apiRepo, Number: apiPR.Number, IsPR: true})
	require.NoError(t, err)
	require.Len(t, list, 1)
	fu := h.session(list[0].ID)
	require.Equal(t, store.SessionSucceeded, fu.Status, fu.Error)
	assert.Equal(t, "pushed", fu.Result.Outcome)

	reads := toolResults(h, fu.ID, "read_file")
	require.Len(t, reads, 1)
	assert.Contains(t, reads[0], "shows items", "the linked repository is cloned at the set's branch, with the set's change")
	writes := toolResults(h, fu.ID, "write_file")
	require.Len(t, writes, 2)
	assert.Contains(t, writes[0], "read-only in this session")
	assert.Contains(t, writes[0], "a follow-up changes only that pull request")

	assert.Equal(t, "reviewed", f.file(api, apiPR.Branch, "notes.txt"))
	assert.Equal(t, webHead, f.head(web, webPR.Branch), "the other pull request is not written to")
	assert.Len(t, f.callsOf("OpenPR"), 2, "no pull request is opened")
	assert.Contains(t, strings.Join(fu.Result.Risk.Reasons, "\n"), "part of a change across 2 repositories")
	assert.Contains(t, f.callsOf("UpdatePR")[len(f.callsOf("UpdatePR"))-1].PR.Body, "Refs #"+fmt.Sprint(issue),
		"across repositories no one pull request closes the issue")
}
