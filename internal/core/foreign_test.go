package core_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/models"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/chat"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// newForeignFixture is a repository with a person's pull request: ana's
// branch feature, one commit ahead of main, open against main. Nobody has
// asked kōjō anything yet.
func newForeignFixture(t *testing.T, entry config.RepoEntry) *fuFixture {
	t.Helper()
	return newForeignFixtureWith(t, entry, nil, nil)
}

// foreignRecordings are followUpRecordings with a subagent that knows it
// works on a person's pull request: the notes of a foreign follow-up say so.
const foreignRecordings = `
- purpose: subagent:change
  match: "a person's pull request"
  turns:
    - tool_calls:
        - { name: get_review_comments, input: {} }
        - { name: edit_file, input: { path: add.sh, old_string: "$1 - $2", new_string: "$2 + $1", purpose: "fix the operator" } }
    - text: "Fixed the operator in add.sh on the person's branch."
` + followUpRecordings

// newForeignFixtureWith is newForeignFixture with chat surfaces and the
// config set up by configure.
func newForeignFixtureWith(t *testing.T, entry config.RepoEntry, chats map[string]chat.Adapter, configure func(*harness)) *fuFixture {
	t.Helper()
	f := newGitForge(t, "github")
	x := &fuFixture{f: f, repo: f.addRepo("acme/adder", adderFiles), branch: "feature"}
	for user, p := range map[string]forge.Permission{
		"ana": forge.PermissionWrite, "bob": forge.PermissionMaintain, "carol": forge.PermissionWrite,
		"tri": forge.PermissionTriage, "eve": forge.PermissionRead,
	} {
		f.SetPermission(x.repo, user, p)
	}
	x.addBranch(t, "feature", "main")
	f.push(x.repo, "feature", "a person's commit", map[string]string{"NOTES.md": "ana's notes\n"})
	x.pr = x.addPR(t, forge.PullRequest{Title: "A feature", Head: "feature", Author: "ana"})
	x.h = newHarness(t, foreignRecordings, map[string]forge.Forge{"github": f}, chats)
	x.h.putSkill("change", map[string]string{"SKILL.md": changeSkill, "goals.yaml": "max_attempts: 1\n"})
	entry.Enabled = true
	putRepos(t, x.h, map[string]config.RepoEntry{fuRepoID: entry})
	if configure != nil {
		configure(x.h)
	}
	return x
}

// addBranch makes a branch in git and in the fake, at from's head.
func (x *fuFixture) addBranch(t *testing.T, name, from string) {
	t.Helper()
	git(t, x.f.dirs[x.repo.Path], "branch", name, from)
	x.f.SeedCommit(x.repo, name, "branch "+name, nil)
}

// addPR opens a person's pull request and publishes its head where a forge
// does, under refs/pull/<n>/head.
func (x *fuFixture) addPR(t *testing.T, pr forge.PullRequest) int {
	t.Helper()
	n := x.f.AddPR(x.repo, pr)
	git(t, x.f.dirs[x.repo.Path], "update-ref", fmt.Sprintf("refs/pull/%d/head", n), pr.Head)
	return n
}

// latest is the newest session on the pull request.
func (x *fuFixture) latest(t *testing.T) *store.Session {
	t.Helper()
	list, err := x.h.store.ListSessions(context.Background(), store.SessionFilter{Repo: fuRepoID, Number: x.pr, IsPR: true})
	require.NoError(t, err)
	require.NotEmpty(t, list, "a session was queued")
	return x.h.session(list[0].ID)
}

func (x *fuFixture) routes(t *testing.T) []store.AuditEntry {
	t.Helper()
	list, err := x.h.store.ListAudit(context.Background(), store.AuditFilter{Action: "follow_up.route"})
	require.NoError(t, err)
	return list
}

func foreignFollowUp() *store.FollowUp {
	return &store.FollowUp{Trigger: store.FollowUpMention, Branch: "feature", Foreign: true}
}

func TestTheAuthorsMentionCommitsToTheirBranch(t *testing.T) {
	x := newForeignFixture(t, config.RepoEntry{})
	require.NoError(t, x.mention("ana", "@kojo-bot fix the adder", "d-1"))

	ses := x.latest(t)
	assert.Equal(t, foreignFollowUp(), ses.Request.FollowUp)
	assert.Empty(t, ses.Request.Stacked)
	routes := x.routes(t)
	require.Len(t, routes, 1)
	assert.Equal(t, "ana", routes[0].Actor)
	assert.Contains(t, string(routes[0].Detail), `"asked_by":"author"`)
}

func TestTheAuthorsMentionCommitsWhateverTheCase(t *testing.T) {
	x := newForeignFixture(t, config.RepoEntry{})
	require.NoError(t, x.mention("Ana", "@kojo-bot fix the adder", "d-1"))
	assert.Equal(t, foreignFollowUp(), x.latest(t).Request.FollowUp, "logins are compared without case, as forges do")
}

func TestAMentionByAnotherPersonStacks(t *testing.T) {
	x := newForeignFixture(t, config.RepoEntry{})
	require.NoError(t, x.mention("carol", "@kojo-bot fix the adder", "d-1"))
	ses := x.latest(t)
	assert.Nil(t, ses.Request.FollowUp)
	assert.Empty(t, ses.Request.Stacked, "nobody who could ask for commits asked: nothing to explain")
	assert.Empty(t, x.routes(t))
}

func TestALabelFromSomeoneWithTriggerPermissionCommits(t *testing.T) {
	x := newForeignFixture(t, config.RepoEntry{})
	x.f.AddLabel(x.repo, x.pr, "kojo:commit", "bob")
	require.NoError(t, x.mention("carol", "@kojo-bot fix the adder", "d-1"))

	assert.Equal(t, foreignFollowUp(), x.latest(t).Request.FollowUp)
	routes := x.routes(t)
	require.Len(t, routes, 1)
	assert.Contains(t, string(routes[0].Detail), `"asked_by":"label"`)
	assert.Contains(t, string(routes[0].Detail), `"labeler":"bob"`)
}

func TestALabelFromATriageUserDoesNotCount(t *testing.T) {
	x := newForeignFixture(t, config.RepoEntry{})
	x.f.AddLabel(x.repo, x.pr, "kojo:commit", "tri")
	require.NoError(t, x.mention("carol", "@kojo-bot fix the adder", "d-1"))
	ses := x.latest(t)
	assert.Nil(t, ses.Request.FollowUp, "on GitHub triage access is enough to add a label")
	assert.Empty(t, ses.Request.Stacked)
}

func TestTheLatestLabelAdderCounts(t *testing.T) {
	x := newForeignFixture(t, config.RepoEntry{})
	x.f.AddLabel(x.repo, x.pr, "kojo:commit", "bob")
	x.f.RemoveLabel(x.repo, x.pr, "kojo:commit", "ana")
	x.f.AddLabel(x.repo, x.pr, "kojo:commit", "tri")
	require.NoError(t, x.mention("carol", "@kojo-bot fix the adder", "d-1"))
	assert.Nil(t, x.latest(t).Request.FollowUp, "bob's label was taken off; tri's is the one on now")
	x.h.drain()

	opened := x.f.callsOf("OpenPR")
	require.Len(t, opened, 1)
	require.Equal(t, "feature", opened[0].PR.Base, "the stacked pull request")

	// kōjō's own pull request on top of feature does not make feature a
	// base that kōjō keeps away from.
	x.f.RemoveLabel(x.repo, x.pr, "kojo:commit", "tri")
	x.f.AddLabel(x.repo, x.pr, "KOJO:COMMIT", "bob")
	require.NoError(t, x.mention("carol", "@kojo-bot fix the adder", "d-2"))
	assert.Equal(t, foreignFollowUp(), x.latest(t).Request.FollowUp, "label names are compared without case")
}

func TestACustomLabelName(t *testing.T) {
	x := newForeignFixture(t, config.RepoEntry{FollowUp: &config.PRFollowUp{Label: "fix-here"}})
	x.f.AddLabel(x.repo, x.pr, "kojo:commit", "bob")
	require.NoError(t, x.mention("carol", "@kojo-bot fix the adder", "d-1"))
	assert.Nil(t, x.latest(t).Request.FollowUp, "the default label is not this repository's")
	x.h.drain()

	x.f.AddLabel(x.repo, x.pr, "fix-here", "bob")
	require.NoError(t, x.mention("carol", "@kojo-bot fix the adder", "d-2"))
	assert.Equal(t, foreignFollowUp(), x.latest(t).Request.FollowUp)
}

func TestAnIneligibleBranchStacksAndSaysWhy(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(t *testing.T, x *fuFixture)
		why   string
	}{
		{"a fork", func(t *testing.T, x *fuFixture) {
			x.f.EditPR(x.repo, x.pr, func(pr *forge.PullRequest) { pr.Fork, pr.HeadRepo = true, "ana/adder" })
		}, "it comes from a fork, and kōjō does not push to a fork's branch"},
		{"the default branch", func(t *testing.T, x *fuFixture) {
			x.addBranch(t, "release", "main")
			x.pr = x.addPR(t, forge.PullRequest{Title: "Release", Head: "main", Base: "release", Author: "ana"})
		}, "its branch is the repository's default branch"},
		{"the base of another pull request", func(t *testing.T, x *fuFixture) {
			x.addBranch(t, "develop", "main")
			x.pr = x.addPR(t, forge.PullRequest{Title: "Develop into main", Head: "develop", Author: "ana"})
			x.addPR(t, forge.PullRequest{Title: "A feature for develop", Head: "feature", Base: "develop", Author: "bob"})
		}, "its branch is the base of pull request #"},
		{"a protected branch", func(t *testing.T, x *fuFixture) {
			x.addBranch(t, "develop", "main")
			x.pr = x.addPR(t, forge.PullRequest{Title: "Develop into main", Head: "develop", Author: "ana"})
			x.f.SetProtection(x.repo, "develop", forge.Protection{Protected: true})
		}, "its branch is protected"},
		{"a closed pull request", func(t *testing.T, x *fuFixture) {
			x.f.EditPR(x.repo, x.pr, func(pr *forge.PullRequest) { pr.State = forge.PRClosed })
		}, "the pull request is not open"},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := newForeignFixture(t, config.RepoEntry{})
			c.setup(t, x)
			require.NoError(t, x.mention("ana", "@kojo-bot fix the adder", "d-1"))
			ses := x.latest(t)
			assert.Nil(t, ses.Request.FollowUp)
			assert.Contains(t, ses.Request.Stacked, c.why)
			assert.Empty(t, x.routes(t))
		})
	}
}

// The base reason names the pull request whose base the branch is.
func TestTheBaseReasonNamesThePullRequest(t *testing.T) {
	x := newForeignFixture(t, config.RepoEntry{})
	x.addBranch(t, "develop", "main")
	x.pr = x.addPR(t, forge.PullRequest{Title: "Develop into main", Head: "develop", Author: "ana"})
	other := x.addPR(t, forge.PullRequest{Title: "A feature for develop", Head: "feature", Base: "develop", Author: "bob"})
	require.NoError(t, x.mention("ana", "@kojo-bot fix the adder", "d-1"))
	assert.Equal(t, fmt.Sprintf("its branch is the base of pull request #%d", other), x.latest(t).Request.Stacked)
}

func TestAStackedSessionSaysWhy(t *testing.T) {
	x := newForeignFixture(t, config.RepoEntry{})
	x.f.EditPR(x.repo, x.pr, func(pr *forge.PullRequest) { pr.Fork, pr.HeadRepo = true, "ana/adder" })
	gw := watch(x.h)
	require.NoError(t, x.mention("ana", "@kojo-bot fix the adder", "d-1"))
	ses := x.latest(t)

	// The first worker stops during the orchestrator's first call; another
	// one resumes the session.
	runCtx, stop := context.WithCancel(context.Background())
	gw.before = func(_ int, req models.Request) error {
		if req.Purpose == "orchestrator" {
			stop()
			return context.Canceled
		}
		return nil
	}
	ran, err := x.h.engine.RunOne(runCtx)
	require.NoError(t, err)
	require.True(t, ran)
	gw.before = nil
	x.h.drain()
	require.Equal(t, store.SessionSucceeded, x.h.session(ses.ID).Status, x.h.session(ses.ID).Error)

	said := 0
	for _, c := range x.comments(t) {
		if strings.Contains(c, "kōjō opens a pull request on top of this one instead of committing to its branch: it comes from a fork, and kōjō does not push to a fork's branch.") {
			said++
		}
	}
	assert.Equal(t, 1, said, "said once, also after the restart")
}

func TestAForksPullRequestStacksOnItsBase(t *testing.T) {
	x := newForeignFixture(t, config.RepoEntry{})
	x.f.EditPR(x.repo, x.pr, func(pr *forge.PullRequest) { pr.Fork, pr.HeadRepo = true, "ana/adder" })
	before := x.f.head(x.repo, "feature")
	require.NoError(t, x.mention("ana", "@kojo-bot fix the adder", "d-1"))
	x.h.drain()

	ses := x.latest(t)
	require.Equal(t, store.SessionSucceeded, ses.Status, ses.Error)
	opened := x.f.callsOf("OpenPR")
	require.Len(t, opened, 1)
	assert.Equal(t, "main", opened[0].PR.Base, "a fork's branch name means nothing in the base repository")
	assert.True(t, strings.HasPrefix(opened[0].PR.Head, "kojo/"))
	assert.Equal(t, before, x.f.head(x.repo, "feature"), "the branch of that name here is not written to")
}

// The pull request stacked on a fork's carries the fork's commits, which
// the merge policy's risk does not measure: it stays a draft that kōjō
// never merges, whatever the policy.
func TestAPullRequestOnAForksIsADraftWhateverThePolicy(t *testing.T) {
	ctx := context.Background()
	x := newForeignFixtureWith(t, config.RepoEntry{AllowAutoMerge: true}, nil, func(h *harness) {
		_, err := h.cfg.Put(ctx, store.ScopeOrg, config.ObjMergePolicy,
			config.MergePolicy{Mode: config.MergeAuto, Risk: config.RiskPolicy{LowBelow: 0.5, HighAbove: 0.8}}, "test", "")
		require.NoError(t, err)
	})
	x.f.SetProtection(x.repo, "main", forge.Protection{Protected: true, RequiredChecks: []string{"ci"}})
	x.f.EditPR(x.repo, x.pr, func(pr *forge.PullRequest) { pr.Fork, pr.HeadRepo = true, "ana/adder" })
	require.NoError(t, x.mention("ana", "@kojo-bot fix the adder", "d-1"))
	x.h.drain()

	ses := x.latest(t)
	require.Equal(t, store.SessionSucceeded, ses.Status, ses.Error)
	assert.Equal(t, "draft_pr_opened", ses.Result.Outcome)
	opened := x.f.callsOf("OpenPR")
	require.Len(t, opened, 1)
	assert.True(t, opened[0].PR.Draft)
	assert.Equal(t, "main", opened[0].PR.Base)
	assert.Contains(t, opened[0].PR.Body, "carries that fork's commits", "the description says what the pull request holds")
	assert.Empty(t, x.f.callsOf("MergePR"))
	merges := stepsOfKind(x.h, ses.ID, store.StepMerge)
	require.Len(t, merges, 1)
	assert.Contains(t, string(merges[0].Output), "a fork")
}

// ---- The foreign follow-up session ----

func (x *fuFixture) lastComment(t *testing.T) string {
	t.Helper()
	comments := x.comments(t)
	require.NotEmpty(t, comments)
	return comments[len(comments)-1]
}

func TestTheAuthorsMentionPushesToTheirBranch(t *testing.T) {
	x := newForeignFixture(t, config.RepoEntry{})
	theirs := x.f.head(x.repo, "feature")
	require.NoError(t, x.mention("ana", "@kojo-bot fix the adder", "d-1"))
	x.h.drain()

	ses := x.latest(t)
	require.Equal(t, store.SessionSucceeded, ses.Status, ses.Error)
	assert.Equal(t, "pushed", ses.Result.Outcome)
	head := x.f.head(x.repo, "feature")
	assert.Equal(t, head, ses.Result.Commit)
	assert.Equal(t, 1, ses.Result.Round)
	parent, err := x.f.run(x.f.dirs[x.repo.Path], nil, nil, "rev-parse", head+"^")
	require.NoError(t, err)
	assert.Equal(t, theirs, parent, "the commit builds on the person's head")
	assert.Equal(t, "ana's notes", x.f.file(x.repo, "feature", "NOTES.md"), "the person's work is kept")
	assert.Contains(t, x.f.file(x.repo, "feature", "add.sh"), "$2 + $1", "the subagent knew it worked on a person's pull request")

	for _, m := range []string{"OpenPR", "UpdatePR", "MergePR", "CreateBranch"} {
		assert.Empty(t, x.f.callsOf(m), "kōjō does not %s on a person's pull request", m)
	}
	pr, err := x.f.GetPR(context.Background(), x.repo, x.pr)
	require.NoError(t, err)
	assert.False(t, pr.Draft, "its draft state is the person's")

	last := x.lastComment(t)
	assert.Contains(t, last, "Pushed `"+head[:12]+"` to this pull request: follow-up round 1 of 3.")
	assert.Contains(t, last, "Goal critic: accepted.")
	assert.Contains(t, last, "Risk **")
	assert.Len(t, auditOf(t, x.h, ses.ID, "pr.push"), 1)
	starts := auditOf(t, x.h, ses.ID, "follow_up.start")
	require.Len(t, starts, 1)
	assert.Contains(t, string(starts[0].Detail), `"foreign":true`)

	// The merge policy recorded its view, and decided nothing.
	var policy store.Step
	for _, s := range x.h.steps(ses.ID) {
		if s.Kind == store.StepMerge {
			policy = s
		}
	}
	assert.Contains(t, string(policy.Output), `"action":"none"`)
	assert.Contains(t, string(policy.Output), "never merges or marks ready a person's pull request")

	// The mention's author is the session's person, for personal memory.
	assert.Equal(t, store.KindMention, ses.Request.Kind)
	assert.Equal(t, store.Actor{ID: "ana", Trusted: true}, ses.Request.Actor)
}

func TestARejectedRoundOnAPersonsBranchPushesNothing(t *testing.T) {
	x := newForeignFixture(t, config.RepoEntry{})
	x.h.putSkill("change", map[string]string{"SKILL.md": changeSkill, "goals.yaml": "max_attempts: 1\nchecks:\n  - name: never passes\n    run: \"false\"\n"})
	theirs := x.f.head(x.repo, "feature")
	require.NoError(t, x.mention("ana", "@kojo-bot fix the adder", "d-1"))
	x.h.drain()

	ses := x.latest(t)
	assert.Equal(t, "failed_with_report", ses.Result.Outcome)
	assert.Empty(t, x.f.callsOf("CommitFiles"))
	assert.Equal(t, theirs, x.f.head(x.repo, "feature"))
	last := x.lastComment(t)
	assert.Contains(t, last, "Nothing was pushed: the goal critic did not accept the change")
	assert.Contains(t, last, "Wrote the notes the review asked for.", "what was tried")
}

func TestAnUnverifiedRoundOnAPersonsBranchPushesNothing(t *testing.T) {
	x := newForeignFixture(t, config.RepoEntry{})
	x.h.putSkill("change", map[string]string{"SKILL.md": changeSkill, "goals.yaml": "max_attempts: 1\nchecks:\n  - name: sees the base\n    run: \"true\"\n    on_base: true\n"})
	// A base branch that is gone leaves the on_base check without a merge
	// base, so it cannot be verified.
	x.f.EditPR(x.repo, x.pr, func(pr *forge.PullRequest) { pr.Base, pr.BaseSHA = "gone", "" })
	theirs := x.f.head(x.repo, "feature")
	require.NoError(t, x.mention("ana", "@kojo-bot fix the adder", "d-1"))
	x.h.drain()

	ses := x.latest(t)
	assert.Equal(t, "failed_with_report", ses.Result.Outcome)
	assert.Empty(t, x.f.callsOf("CommitFiles"))
	assert.Equal(t, theirs, x.f.head(x.repo, "feature"))
	last := x.lastComment(t)
	assert.Contains(t, last, "Nothing was pushed: a check of the goal critic could not be verified (check \"sees the base\": unverified:")
}

func TestAPersonsBranchThatMovedIsNotOverwritten(t *testing.T) {
	x := newForeignFixture(t, config.RepoEntry{})
	started := x.f.head(x.repo, "feature")
	var pushed string
	x.f.beforeCommit = func() {
		pushed = x.f.push(x.repo, "feature", "ana pushes again", map[string]string{"README.md": "Edited by ana.\n"})
	}
	require.NoError(t, x.mention("ana", "@kojo-bot fix the adder", "d-1"))
	x.h.drain()

	ses := x.latest(t)
	require.Equal(t, store.SessionSucceeded, ses.Status, ses.Error)
	assert.Equal(t, "branch_moved", ses.Result.Outcome)
	assert.Equal(t, pushed, x.f.head(x.repo, "feature"))
	assert.Empty(t, x.f.callsOf("CommitFiles"))
	last := x.lastComment(t)
	assert.Contains(t, last, started[:12])
	assert.Contains(t, last, pushed[:12])
}

func TestAPullRequestChangedBeforeTheSessionStarted(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(x *fuFixture)
		why    string
	}{
		{"closed", func(x *fuFixture) {
			x.f.EditPR(x.repo, x.pr, func(pr *forge.PullRequest) { pr.State = forge.PRClosed })
		}, "the pull request is not open"},
		{"on another branch", func(x *fuFixture) {
			x.f.EditPR(x.repo, x.pr, func(pr *forge.PullRequest) { pr.Head = "other" })
		}, "is no longer on the branch it was on when kōjō was asked"},
		{"protected", func(x *fuFixture) {
			x.f.SetProtection(x.repo, "feature", forge.Protection{Protected: true})
		}, "its branch is protected"},
		{"a fork", func(x *fuFixture) {
			x.f.EditPR(x.repo, x.pr, func(pr *forge.PullRequest) { pr.Fork, pr.HeadRepo = true, "ana/adder" })
		}, "it comes from a fork"},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := newForeignFixture(t, config.RepoEntry{})
			require.NoError(t, x.mention("ana", "@kojo-bot fix the adder", "d-1"))
			c.change(x)
			x.h.drain()

			ses := x.latest(t)
			assert.Equal(t, store.SessionFailed, ses.Status)
			assert.Contains(t, ses.Error, c.why)
			assert.Empty(t, x.f.callsOf("CommitFiles"))
			last := x.lastComment(t)
			assert.Contains(t, last, "kōjō could not finish this: ")
			assert.Contains(t, last, c.why)
		})
	}
}

func TestTheMergePolicyDoesNotHoldAPersonsRound(t *testing.T) {
	ctx := context.Background()
	t.Run("ask, with a thread to ask in, and a high risk", func(t *testing.T) {
		slack := &fakeChat{}
		x := newForeignFixtureWith(t, config.RepoEntry{}, map[string]chat.Adapter{"slack": slack}, func(h *harness) {
			_, err := h.cfg.Put(ctx, store.ScopeOrg, config.ObjMergePolicy, config.MergePolicy{Mode: config.MergeAsk,
				Risk: config.RiskPolicy{SensitivePaths: []string{"add.sh"}}}, "test", "")
			require.NoError(t, err)
		})
		ses, err := x.h.engine.Submit(ctx, store.Request{Surface: "github", Kind: store.KindMention, Repo: fuRepoID, Number: x.pr, IsPR: true,
			Text: "fix the adder", Actor: store.Actor{ID: "ana", Trusted: true},
			FollowUp: &store.FollowUp{Trigger: store.FollowUpMention, Branch: "feature", Foreign: true,
				Thread: &store.ThreadRef{Surface: "slack", Channel: "C1", ThreadID: "100.1"}}})
		require.NoError(t, err)
		x.h.drain()

		got := x.h.session(ses.ID)
		require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
		assert.Equal(t, "pushed", got.Result.Outcome)
		require.NotNil(t, got.Result.Risk)
		assert.Equal(t, "high", got.Result.Risk.Level)
		assert.Empty(t, slack.approvals, "nobody is asked: the author asked already")
		assert.Contains(t, x.lastComment(t), "Risk **high**")
		assert.Contains(t, x.lastComment(t), "touches sensitive paths: add.sh")
	})
	t.Run("auto_merge allowed, a low risk", func(t *testing.T) {
		x := newForeignFixtureWith(t, config.RepoEntry{AllowAutoMerge: true}, nil, func(h *harness) {
			_, err := h.cfg.Put(ctx, store.ScopeOrg, config.ObjMergePolicy,
				config.MergePolicy{Mode: config.MergeAuto, Risk: config.RiskPolicy{LowBelow: 0.5, HighAbove: 0.8}}, "test", "")
			require.NoError(t, err)
		})
		require.NoError(t, x.mention("ana", "@kojo-bot fix the adder", "d-1"))
		x.h.drain()

		ses := x.latest(t)
		require.Equal(t, store.SessionSucceeded, ses.Status, ses.Error)
		assert.Equal(t, "pushed", ses.Result.Outcome)
		assert.Equal(t, "low", ses.Result.Risk.Level)
		assert.Empty(t, x.f.callsOf("MergePR"))
		assert.NotContains(t, x.lastComment(t), "merges once")
	})
}

func TestRoundsOnAPersonsPullRequestAreCapped(t *testing.T) {
	x := newForeignFixture(t, config.RepoEntry{FollowUp: &config.PRFollowUp{MaxRounds: 1}})
	require.NoError(t, x.mention("ana", "@kojo-bot fix the adder", "d-1"))
	x.h.drain()
	require.Equal(t, "pushed", x.latest(t).Result.Outcome)

	err := x.mention("ana", "@kojo-bot one more thing", "d-2")
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, x.lastComment(t), "kōjō has made 1 follow-up rounds on this pull request")
	assert.Contains(t, x.lastComment(t), "<sub>Posted by kōjō</sub>")
}

func TestForeignRoundsShowOnTheSession(t *testing.T) {
	x := newForeignFixture(t, config.RepoEntry{})
	require.NoError(t, x.mention("ana", "@kojo-bot fix the adder", "d-1"))
	x.h.drain()
	ses := x.latest(t)

	rounds, err := x.h.engine.Rounds(context.Background(), ses)
	require.NoError(t, err)
	require.Len(t, rounds, 1)
	assert.True(t, rounds[0].Foreign)
	assert.Equal(t, x.pr, rounds[0].Number)
	assert.Equal(t, "feature", rounds[0].Branch)
	assert.Empty(t, rounds[0].OpenedBy)
	assert.Equal(t, 3, rounds[0].MaxRounds)
	require.Len(t, rounds[0].Rounds, 1)
	assert.Equal(t, "pushed", rounds[0].Rounds[0].Outcome)
	assert.Equal(t, ses.ID, rounds[0].Rounds[0].SessionID)
}

// ---- Failed checks on a labeled pull request ----

// checkFailed is the CI reporting a failed check on a commit; number is 0
// when the forge's event names the branch only.
func (x *fuFixture) checkFailed(sha string, number int, delivery string) error {
	ev := &forge.Event{Kind: forge.EventCheckFailed, Repo: x.repo, Actor: "github-actions[bot]", SHA: sha, Title: "unit",
		Text: "expected 5, got -1", HTMLURL: "https://github.test/runs/7", DeliveryID: delivery}
	if number > 0 {
		ev.Number, ev.IsPR = number, true
	} else {
		ev.Ref = "refs/heads/feature"
	}
	return x.h.engine.HandleForgeEvent(context.Background(), x.f, ev)
}

func (x *fuFixture) sessionsOnPR(t *testing.T) []store.Session {
	t.Helper()
	list, err := x.h.store.ListSessions(context.Background(), store.SessionFilter{Repo: fuRepoID, Number: x.pr, IsPR: true})
	require.NoError(t, err)
	return list
}

func (x *fuFixture) rejections(t *testing.T) []string {
	t.Helper()
	list, err := x.h.store.ListAudit(context.Background(), store.AuditFilter{Action: "request.reject"})
	require.NoError(t, err)
	var out []string
	for _, a := range list {
		out = append(out, string(a.Detail))
	}
	return out
}

var checkRounds = config.RepoEntry{FollowUp: &config.PRFollowUp{Checks: true}}

func TestAFailedCheckOnALabeledPullRequestStartsARound(t *testing.T) {
	x := newForeignFixture(t, checkRounds)
	x.f.AddLabel(x.repo, x.pr, "kojo:commit", "bob")
	head := x.f.head(x.repo, "feature")
	require.NoError(t, x.checkFailed(head, x.pr, "c-1"))

	ses := x.latest(t)
	assert.Equal(t, store.KindCheckFailed, ses.Request.Kind)
	assert.Equal(t, store.Actor{ID: "bob", Trusted: true}, ses.Request.Actor, "the labeler's trust, read now")
	assert.Equal(t, &store.FollowUp{Branch: "feature", Trigger: store.FollowUpCheckFailed, Foreign: true,
		Check: &store.CheckRef{Name: "unit", SHA: head, URL: "https://github.test/runs/7"}}, ses.Request.FollowUp)
	assert.Contains(t, ses.Request.Text, "expected 5, got -1")
	assert.Empty(t, ses.Request.Skill, "no auto.check_failed: the orchestrator decides")

	require.ErrorIs(t, x.checkFailed(head, x.pr, "c-2"), core.ErrRejected, "one round per commit")
	x.h.drain()
	ses = x.h.session(ses.ID)
	require.Equal(t, store.SessionSucceeded, ses.Status, ses.Error)
	assert.Equal(t, "pushed", ses.Result.Outcome)
	require.ErrorIs(t, x.checkFailed(head, x.pr, "c-3"), core.ErrRejected, "the same commit, after the round")
	assert.Len(t, x.sessionsOnPR(t), 1)
}

func TestAFailedCheckFoundByBranchStartsARound(t *testing.T) {
	x := newForeignFixture(t, checkRounds)
	x.f.AddLabel(x.repo, x.pr, "kojo:commit", "bob")
	require.NoError(t, x.checkFailed(x.f.head(x.repo, "feature"), 0, "c-1"))
	ses := x.latest(t)
	assert.Equal(t, x.pr, ses.Request.Number)
	require.NotNil(t, ses.Request.FollowUp)
	assert.True(t, ses.Request.FollowUp.Foreign)
}

func TestALabelersLostPermissionStopsCheckRounds(t *testing.T) {
	x := newForeignFixture(t, checkRounds)
	x.f.AddLabel(x.repo, x.pr, "kojo:commit", "bob")
	x.f.SetPermission(x.repo, "bob", forge.PermissionRead)
	err := x.checkFailed(x.f.head(x.repo, "feature"), x.pr, "c-1")
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), "the label was not added by someone with the trigger permission")
	assert.Empty(t, x.sessionsOnPR(t))
	require.Len(t, x.rejections(t), 1)
	assert.Contains(t, x.rejections(t)[0], `"number":`)
}

func TestATriageLabelStartsNoCheckRound(t *testing.T) {
	x := newForeignFixture(t, checkRounds)
	x.f.AddLabel(x.repo, x.pr, "kojo:commit", "tri")
	err := x.checkFailed(x.f.head(x.repo, "feature"), x.pr, "c-1")
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), "the label was not added by someone with the trigger permission")
	assert.Empty(t, x.sessionsOnPR(t))
}

func TestAnAuthorsMentionDoesNotTurnOnCheckRounds(t *testing.T) {
	x := newForeignFixture(t, checkRounds)
	require.NoError(t, x.mention("ana", "@kojo-bot fix the adder", "d-1"))
	x.h.drain()
	require.Equal(t, "pushed", x.latest(t).Result.Outcome)

	err := x.checkFailed(x.f.head(x.repo, "feature"), x.pr, "c-1")
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), "no automatic skill", "the way a failed check always went")
	assert.Len(t, x.sessionsOnPR(t), 1)
}

func TestCheckRoundsWaitForAnOpenSessionAndStopAtTheCap(t *testing.T) {
	x := newForeignFixture(t, config.RepoEntry{FollowUp: &config.PRFollowUp{Checks: true, MaxRounds: 1}})
	x.f.AddLabel(x.repo, x.pr, "kojo:commit", "bob")
	head := x.f.head(x.repo, "feature")
	require.NoError(t, x.mention("carol", "@kojo-bot fix the adder", "d-1"))
	err := x.checkFailed(head, x.pr, "c-1")
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), "a session is working on the pull request")
	x.h.drain()

	err = x.checkFailed(x.f.head(x.repo, "feature"), x.pr, "c-2")
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), "the pull request had all its follow-up rounds")
	assert.Len(t, x.sessionsOnPR(t), 1)
}

func TestACheckOnAnEarlierCommitIsNotARound(t *testing.T) {
	x := newForeignFixture(t, checkRounds)
	x.f.AddLabel(x.repo, x.pr, "kojo:commit", "bob")
	earlier := x.f.head(x.repo, "feature")
	x.f.push(x.repo, "feature", "ana pushes again", map[string]string{"README.md": "Edited by ana.\n"})
	err := x.checkFailed(earlier, x.pr, "c-1")
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), "the check ran on an earlier commit of the pull request")
}

func TestACheckOnAPullRequestFromTheDefaultBranchIsNotARound(t *testing.T) {
	x := newForeignFixture(t, checkRounds)
	x.addBranch(t, "release", "main")
	x.pr = x.addPR(t, forge.PullRequest{Title: "Release", Head: "main", Base: "release", Author: "ana"})
	x.f.AddLabel(x.repo, x.pr, "kojo:commit", "bob")
	ev := &forge.Event{Kind: forge.EventCheckFailed, Repo: x.repo, Actor: "github-actions[bot]", Number: x.pr, IsPR: true,
		Ref: "main", SHA: x.f.head(x.repo, "main"), Title: "unit", DeliveryID: "c-1"}
	err := x.h.engine.HandleForgeEvent(context.Background(), x.f, ev)
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), "no automatic skill", "not a round: the way a failed check always went")
	assert.Empty(t, x.sessionsOnPR(t))
}
