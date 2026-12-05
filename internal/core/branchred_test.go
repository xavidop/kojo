package core_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// redFixture is a repository whose default branch's head has a failing
// check with output.
type redFixture struct {
	*fuFixture
	head string
}

var redOn = config.RepoEntry{FollowUp: &config.PRFollowUp{DefaultBranch: true}}

func newRedFixture(t *testing.T, entry config.RepoEntry) *redFixture {
	t.Helper()
	f := newGitForge(t, "github")
	x := &fuFixture{f: f, repo: f.addRepo("acme/adder", adderFiles)}
	f.SetPermission(x.repo, "ana", forge.PermissionWrite)
	f.SetPermission(x.repo, "bob", forge.PermissionMaintain)
	f.SetPermission(x.repo, "tri", forge.PermissionTriage)
	x.h = newHarness(t, followUpRecordings, map[string]forge.Forge{"github": f}, nil)
	x.h.putSkill("change", map[string]string{"SKILL.md": changeSkill, "goals.yaml": "max_attempts: 1\n"})
	entry.Enabled = true
	putRepos(t, x.h, map[string]config.RepoEntry{fuRepoID: entry})
	r := &redFixture{fuFixture: x, head: x.f.head(x.repo, "main")}
	f.SetCheckRuns(x.repo, r.head, []forge.CheckRun{
		{Name: "lint", State: forge.ChecksSuccess},
		{Name: "unit", State: forge.ChecksFailure, Output: "add_test.sh: expected 5, got -1", URL: "https://github.test/runs/11"},
	})
	return r
}

// red is the CI reporting a failed check on a commit of ref.
func (x *redFixture) red(ref, sha, delivery string) error {
	return x.h.engine.HandleForgeEvent(context.Background(), x.f, &forge.Event{Kind: forge.EventCheckFailed, Repo: x.repo,
		Actor: "github-actions[bot]", Ref: "refs/heads/" + ref, SHA: sha, Title: "unit", Text: "see the run",
		HTMLURL: "https://github.test/runs/11", DeliveryID: delivery})
}

func (x *redFixture) redSessions(t *testing.T) []store.Session {
	t.Helper()
	list, err := x.h.store.ListSessions(context.Background(), store.SessionFilter{Repo: fuRepoID, Triggers: []string{store.KindBranchRed}})
	require.NoError(t, err)
	return list
}

func (x *redFixture) rejected(t *testing.T, reason string) []store.AuditEntry {
	t.Helper()
	list, err := x.h.store.ListAudit(context.Background(), store.AuditFilter{Action: "request.reject"})
	require.NoError(t, err)
	var out []store.AuditEntry
	for _, a := range list {
		if strings.Contains(string(a.Detail), `"reason":"`+reason+`"`) {
			out = append(out, a)
		}
	}
	return out
}

// seed is an earlier branch_red session of the repository, over with
// result, or still queued when result is nil.
func (x *redFixture) seed(t *testing.T, result *store.SessionResult) *store.Session {
	t.Helper()
	ctx := context.Background()
	ses, err := x.h.store.Enqueue(ctx, store.Request{Surface: "github", Kind: store.KindBranchRed, Repo: fuRepoID, Ref: "main",
		Actor: store.Actor{ID: "ci:main", Trusted: true}, DedupeKey: "seed:" + store.NewID("s")})
	require.NoError(t, err)
	if result != nil {
		ses.Status, ses.Result = store.SessionSucceeded, result
		require.NoError(t, x.h.store.UpdateSession(ctx, ses))
	}
	return ses
}

// fixPR records a pull request a branch_red session opened, in state.
func (x *redFixture) fixPR(t *testing.T, number int, state string, closedAt time.Time) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, x.h.store.RecordPullRequest(ctx, store.PullRequest{Repo: fuRepoID, Number: number, Branch: fmt.Sprintf("kojo/red-%d", number),
		State: store.PROpen, OpenedAt: closedAt.Add(-time.Hour)}))
	if state != store.PROpen {
		pr, err := x.h.store.GetPullRequest(ctx, fuRepoID, number)
		require.NoError(t, err)
		pr.State, pr.ClosedAt = state, closedAt
		require.NoError(t, x.h.store.UpdatePullRequest(ctx, pr))
	}
}

func TestARedDefaultBranchStartsOneDraftFixRequest(t *testing.T) {
	x := newRedFixture(t, redOn)
	require.NoError(t, x.red("main", x.head, "check_run-1"))
	err := x.red("main", x.head, "check_suite-1")
	require.ErrorIs(t, err, core.ErrRejected, "the same red commit, reported again")

	list := x.redSessions(t)
	require.Len(t, list, 1)
	req := list[0].Request
	assert.Equal(t, store.KindBranchRed, req.Kind)
	assert.Equal(t, store.Actor{ID: "ci:main", Trusted: true}, req.Actor)
	assert.Equal(t, "main", req.Ref)
	assert.Equal(t, x.head, req.SHA)
	assert.Zero(t, req.Number)
	assert.Equal(t, "branch_red:"+fuRepoID+"@"+x.head, req.DedupeKey)
	assert.Equal(t, &store.CheckRef{Name: "unit", URL: "https://github.test/runs/11", SHA: x.head}, req.Check)
	assert.Equal(t, "Fix failing checks on main", req.Title)
	assert.Contains(t, req.Text, "Check failed: unit")
	assert.Contains(t, req.Text, "add_test.sh: expected 5, got -1")
	assert.NotContains(t, req.Text, "lint", "only the failing runs")
	assert.Empty(t, x.rejected(t, "red_open"), "a duplicate is not a second fix")
}

func TestARedBranchWithTheSettingOffIsUnchanged(t *testing.T) {
	x := newRedFixture(t, config.RepoEntry{Auto: map[string]string{"check_failed": "change"}})
	require.NoError(t, x.h.engine.HandleForgeEvent(context.Background(), x.f, &forge.Event{Kind: forge.EventCheckFailed, Repo: x.repo,
		Actor: "ana", Ref: "refs/heads/main", SHA: x.head, Title: "unit", DeliveryID: "c-1"}))
	assert.Empty(t, x.redSessions(t))
	list, err := x.h.store.ListSessions(context.Background(), store.SessionFilter{Repo: fuRepoID})
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, store.KindCheckFailed, list[0].Request.Kind)
	assert.Equal(t, store.Actor{ID: "ana", Trusted: true}, list[0].Request.Actor)
	assert.Equal(t, "change", list[0].Request.Skill)
}

func TestAStaleRedCommitIsRejected(t *testing.T) {
	x := newRedFixture(t, redOn)
	x.f.push(x.repo, "main", "a later commit", map[string]string{"README.md": "Later.\n"})
	err := x.red("main", x.head, "c-1")
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Empty(t, x.redSessions(t))
	assert.Len(t, x.rejected(t, "red_stale"), 1)
}

func TestASecondRedCommitWhileAFixIsOpen(t *testing.T) {
	t.Run("a session at work", func(t *testing.T) {
		x := newRedFixture(t, redOn)
		x.seed(t, nil)
		require.ErrorIs(t, x.red("main", x.head, "c-1"), core.ErrRejected)
		assert.Len(t, x.rejected(t, "red_open"), 1)
		assert.Len(t, x.redSessions(t), 1)
	})
	t.Run("its pull request still open", func(t *testing.T) {
		x := newRedFixture(t, redOn)
		x.seed(t, &store.SessionResult{Outcome: "draft_pr_opened", PRNumber: 5})
		x.fixPR(t, 5, store.PROpen, time.Now())
		require.ErrorIs(t, x.red("main", x.head, "c-1"), core.ErrRejected)
		assert.Len(t, x.rejected(t, "red_open"), 1)
	})
}

func TestARedCommitAfterADeclinedFix(t *testing.T) {
	now := time.Now().UTC()
	for _, c := range []struct {
		name     string
		state    string
		closedAt time.Time
		green    bool
		starts   bool
	}{
		{"closed unmerged two hours ago", store.PRClosed, now.Add(-2 * time.Hour), false, false},
		{"closed, then the branch went green by itself", store.PRClosed, now.Add(-2 * time.Hour), true, true},
		{"closed 25 hours ago", store.PRClosed, now.Add(-25 * time.Hour), false, true},
		{"merged", store.PRMerged, now.Add(-2 * time.Hour), false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := newRedFixture(t, redOn)
			x.h.engine.SetClock(func() time.Time { return now })
			x.seed(t, &store.SessionResult{Outcome: "draft_pr_opened", PRNumber: 5})
			x.fixPR(t, 5, c.state, c.closedAt)
			if c.green {
				x.seed(t, &store.SessionResult{Outcome: "already_green", Passed: true})
			}
			err := x.red("main", x.head, "c-1")
			if c.starts {
				require.NoError(t, err)
				assert.Empty(t, x.rejected(t, "red_declined"))
				return
			}
			require.ErrorIs(t, err, core.ErrRejected)
			declined := x.rejected(t, "red_declined")
			require.Len(t, declined, 1)
			assert.Contains(t, string(declined[0].Detail), `"pull_request":5`)
		})
	}
}

func TestACheckOnAnotherBranchIsNotRed(t *testing.T) {
	x := newRedFixture(t, redOn)
	git(t, x.f.dirs[x.repo.Path], "branch", "feature", "main")
	x.f.SeedCommit(x.repo, "feature", "branch feature", nil)
	err := x.red("feature", x.f.head(x.repo, "feature"), "c-1")
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), "no automatic skill", "the way a failed check always went")
	assert.Empty(t, x.redSessions(t))
}

func TestAPullRequestFromTheDefaultBranchStillGoesRed(t *testing.T) {
	x := newRedFixture(t, config.RepoEntry{FollowUp: &config.PRFollowUp{DefaultBranch: true, Checks: true}})
	git(t, x.f.dirs[x.repo.Path], "branch", "release", "main")
	x.f.SeedCommit(x.repo, "release", "branch release", nil)
	n := x.f.AddPR(x.repo, forge.PullRequest{Title: "Release", Head: "main", Base: "release", Author: "ana"})
	x.f.AddLabel(x.repo, n, "kojo:commit", "bob")
	require.NoError(t, x.h.engine.HandleForgeEvent(context.Background(), x.f, &forge.Event{Kind: forge.EventCheckFailed, Repo: x.repo,
		Actor: "github-actions[bot]", Number: n, IsPR: true, Ref: "main", SHA: x.head, Title: "unit", DeliveryID: "c-1"}))
	list := x.redSessions(t)
	require.Len(t, list, 1, "the default branch is red, whatever pull request it heads")
	assert.Nil(t, list[0].Request.FollowUp)
}
