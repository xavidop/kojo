package core_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/models"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// newForeignFixture is a repository with a person's pull request: ana's
// branch feature, one commit ahead of main, open against main. Nobody has
// asked kōjō anything yet.
func newForeignFixture(t *testing.T, entry config.RepoEntry) *fuFixture {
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
	x.h = newHarness(t, followUpRecordings, map[string]forge.Forge{"github": f}, nil)
	x.h.putSkill("change", map[string]string{"SKILL.md": changeSkill, "goals.yaml": "max_attempts: 1\n"})
	entry.Enabled = true
	putRepos(t, x.h, map[string]config.RepoEntry{fuRepoID: entry})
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
