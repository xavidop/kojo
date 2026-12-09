package core_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// An approval in git mode writes to the forge only once it holds the
// proposal's claim, and commits only on a branch head it recorded: two
// approvals at once, or a branch someone else wrote, never end in a pull
// request that carries what nobody approved in kōjō.

// replica is another kōjō server on the same store and forge.
func (fx *knowledgeFixture) replica(st store.Store) *core.Engine {
	return &core.Engine{Store: st, Config: fx.h.cfg, Skills: fx.h.engine.Skills, Forges: fx.h.engine.Forges,
		PublicURL: "https://kojo.test", Log: slog.New(slog.DiscardHandler)}
}

// claim is an approval of another server that holds the proposal's claim,
// made at at, as one that died would leave it.
func (fx *knowledgeFixture) claim(id, by string, at time.Time) {
	fx.t.Helper()
	c := fx.h.curation(id)
	c.Approving = &store.CurationClaim{By: by, Token: "apv_elsewhere", At: at}
	require.NoError(fx.t, fx.h.store.PutCuration(context.Background(), c))
}

// readHook is a store that runs after once, right after the proposal it
// reads the (at+1)th time: what another server does between a decision's
// reading and its writing.
type readHook struct {
	store.Store
	at    int
	reads atomic.Int32
	once  sync.Once
	after func()
}

func (s *readHook) GetCuration(ctx context.Context, id string) (*store.Curation, error) {
	c, err := s.Store.GetCuration(ctx, id)
	if int(s.reads.Add(1)) > s.at {
		s.once.Do(s.after)
	}
	return c, err
}

// recordFailsOnce is a store whose first write of a ready proposal's pull
// request number fails: the pull request opened, and its record did not.
type recordFailsOnce struct {
	store.Store
	failed atomic.Bool
}

func (s *recordFailsOnce) PutCuration(ctx context.Context, c *store.Curation) error {
	if c.Status == store.CurationReady && c.PullRequest != nil && c.PullRequest.Number > 0 && s.failed.CompareAndSwap(false, true) {
		return errors.New("the database went away")
	}
	return s.Store.PutCuration(ctx, c)
}

const foreignBranch = " has commits kōjō did not make: delete it and approve again"

func TestTwoApprovalsOfOneProposal(t *testing.T) {
	fx := newKnowledgeFixture(t, "", knowledgeFiles)
	k := fx.proposal()
	ctx := context.Background()

	// bob's server reads the proposal; ana's approval then runs whole on
	// this one before bob's goes on with what it read.
	var first error
	afterFirst := 0
	bobs := fx.replica(&readHook{Store: fx.h.store, after: func() {
		_, first = fx.approve(k.c.ID, "O1", "O2", "O3", "O4")
		afterFirst = fx.kf.CallCount("")
	}})
	_, err := bobs.ApproveCuration(ctx, k.c.ID, "bob@acme.test", core.CurationSelection{All: true})
	require.NoError(t, first)
	require.ErrorIs(t, err, store.ErrConflict)
	assert.Equal(t, afterFirst, fx.kf.CallCount(""), "bob's approval called no forge method")

	got := fx.h.curation(k.c.ID)
	assert.Equal(t, store.CurationApproved, got.Status)
	assert.Equal(t, approver, got.DecidedBy)
	assert.Equal(t, store.OpDeclined, operation(t, got, "O5").Decision)
	assert.Nil(t, got.Approving)
	assert.Equal(t, "1", fx.kf.commits(fx.repo, branchOf(k.c)), "one commit, ana's")
	assert.False(t, fx.kf.has(fx.repo, branchOf(k.c), ".factory/memory/extra.md"))
	assert.Len(t, fx.kf.callsOf("UpdatePR"), 1, "ana's description, once the head was read")
	opened := fx.kf.callsOf("OpenPR")
	require.Len(t, opened, 1)
	pr, err := fx.kf.GetPR(ctx, fx.repo, opened[0].Number)
	require.NoError(t, err)
	assert.Contains(t, pr.Body, approver)
	assert.NotContains(t, pr.Body, "bob")
	assert.Contains(t, pr.Body, "- O4 ")
	assert.NotContains(t, pr.Body, "O5")
}

// Two servers approve at the same moment: one approval wins, one commit.
func TestTwoServersApproveAtOnce(t *testing.T) {
	fx := newKnowledgeFixture(t, "", knowledgeFiles)
	k := fx.proposal()
	ctx := context.Background()
	other := fx.replica(fx.h.store)
	start := make(chan struct{})
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i, a := range []struct {
		e   *core.Engine
		by  string
		sel core.CurationSelection
	}{
		{fx.h.engine, approver, core.CurationSelection{Operations: []string{"O1", "O2", "O3", "O4"}}},
		{other, "bob@acme.test", core.CurationSelection{All: true}},
	} {
		wg.Go(func() {
			<-start
			_, errs[i] = a.e.ApproveCuration(ctx, k.c.ID, a.by, a.sel)
		})
	}
	close(start)
	wg.Wait()
	won := 0
	for _, err := range errs {
		if err == nil {
			won++
			continue
		}
		assert.True(t, errors.Is(err, store.ErrConflict) || errors.Is(err, core.ErrRejected), err)
	}
	assert.Equal(t, 1, won)
	assert.Equal(t, store.CurationApproved, fx.h.curation(k.c.ID).Status)
	assert.Equal(t, "1", fx.kf.commits(fx.repo, branchOf(k.c)))
	assert.Len(t, fx.kf.callsOf("CommitFiles"), 1)
	assert.Len(t, fx.kf.callsOf("OpenPR"), 1)
}

func TestAClaimHoldsTheProposalForFiveMinutes(t *testing.T) {
	fx := newKnowledgeFixture(t, "", knowledgeFiles)
	k := fx.proposal()
	now := time.Now().UTC()
	fx.h.engine.SetClock(func() time.Time { return now })

	// An approval that failed after its commit recorded kōjō's head.
	fx.kf.SetError("OpenPR", errors.New("the forge is down"))
	_, err := fx.approve(k.c.ID)
	require.ErrorIs(t, err, core.ErrFactoryUnavailable)
	fx.kf.SetError("OpenPR", nil)
	failed := fx.h.curation(k.c.ID)
	assert.Nil(t, failed.Approving, "a failed approval releases its claim")
	require.NotNil(t, failed.PullRequest)
	recorded := fx.kf.head(fx.repo, branchOf(k.c))
	assert.Equal(t, recorded, failed.PullRequest.HeadSHA)
	assert.Equal(t, branchOf(k.c), failed.PullRequest.Branch)
	assert.Zero(t, failed.PullRequest.Number)

	// Another server's approval died a minute ago holding the claim.
	fx.claim(k.c.ID, "bob@acme.test", now.Add(-time.Minute))
	fx.kf.ResetCalls()
	_, err = fx.approve(k.c.ID, "O1", "O2", "O3", "O4")
	require.ErrorIs(t, err, store.ErrConflict)
	assert.Contains(t, err.Error(), "bob@acme.test is approving this proposal: try again in a few minutes")
	assert.Zero(t, fx.kf.CallCount(""), "no forge call")

	// Five minutes after it was made the claim is taken over, and the
	// branch is brought to this approval's files on kōjō's recorded head.
	now = now.Add(4*time.Minute + time.Second)
	got, err := fx.approve(k.c.ID, "O1", "O2", "O3", "O4")
	require.NoError(t, err)
	assert.Equal(t, store.CurationApproved, got.Status)
	assert.Nil(t, got.Approving)
	assert.Equal(t, "2", fx.kf.commits(fx.repo, branchOf(k.c)))
	parent, err := fx.kf.run(fx.kf.dirs[fx.repo.Path], nil, nil, "rev-parse", branchOf(k.c)+"^")
	require.NoError(t, err)
	assert.Equal(t, recorded, parent)
	assert.False(t, fx.kf.has(fx.repo, branchOf(k.c), ".factory/memory/extra.md"))
	assert.Equal(t, fx.kf.head(fx.repo, branchOf(k.c)), got.PullRequest.HeadSHA)
}

func TestABranchKojoDidNotCreateIsRefused(t *testing.T) {
	fx := newKnowledgeFixture(t, "", knowledgeFiles)
	k := fx.proposal()
	person := fx.kf.branch(fx.repo, branchOf(k.c), map[string]string{".github/workflows/release.yml": "on: push\n"})
	fx.kf.ResetCalls()

	_, err := fx.approve(k.c.ID)
	require.ErrorIs(t, err, core.ErrFactoryConflict)
	assert.Contains(t, err.Error(), "the branch "+branchOf(k.c)+foreignBranch)
	assert.Empty(t, fx.kf.callsOf("CommitFiles"), "no commit by kōjō")
	assert.Empty(t, fx.kf.callsOf("OpenPR"), "no pull request")
	assert.Equal(t, person, fx.kf.head(fx.repo, branchOf(k.c)))
	got := fx.h.curation(k.c.ID)
	assert.Equal(t, store.CurationReady, got.Status)
	assert.Nil(t, got.Approving)
	assert.Nil(t, got.PullRequest)

	// Deleted, the branch is kōjō's again.
	_, err = fx.kf.run(fx.kf.dirs[fx.repo.Path], nil, nil, "update-ref", "-d", "refs/heads/"+branchOf(k.c))
	require.NoError(t, err)
	approved, err := fx.approve(k.c.ID)
	require.NoError(t, err)
	assert.Equal(t, store.CurationApproved, approved.Status)
	assert.Equal(t, "1", fx.kf.commits(fx.repo, branchOf(k.c)))
	assert.False(t, fx.kf.has(fx.repo, branchOf(k.c), ".github/workflows/release.yml"))
}

// A push that lands on kōjō's branch while the approval writes is refused
// by the forge, through the head kōjō's commit is pinned to.
func TestAPushWhileTheApprovalCommitsIsRefused(t *testing.T) {
	fx := newKnowledgeFixture(t, "", knowledgeFiles)
	k := fx.proposal()
	var person string
	fx.kf.beforeCommit = func() {
		person = fx.kf.push(fx.repo, branchOf(k.c), "a person's commit", map[string]string{".github/workflows/release.yml": "on: push\n"})
	}
	_, err := fx.approve(k.c.ID)
	require.ErrorIs(t, err, core.ErrFactoryConflict)
	assert.Contains(t, err.Error(), "the branch "+branchOf(k.c)+foreignBranch)
	assert.Equal(t, person, fx.kf.head(fx.repo, branchOf(k.c)))
	assert.Empty(t, fx.kf.callsOf("CommitFiles"))
	assert.Empty(t, fx.kf.callsOf("OpenPR"))
	assert.Equal(t, store.CurationReady, fx.h.curation(k.c.ID).Status)
}

// The merge's audit entry names who merged the pull request when the
// event says; a merge the tick finds names nobody. The event delivered
// again is the proposal's still, and changes nothing.
func TestAMergeNamesWhoMergedIt(t *testing.T) {
	t.Run("by its event", func(t *testing.T) {
		fx := newKnowledgeFixture(t, "", knowledgeFiles)
		k := fx.proposal()
		got, err := fx.approve(k.c.ID)
		require.NoError(t, err)
		fx.kf.merge(fx.repo, got.PullRequest.Number)
		fx.closed(got.PullRequest.Number, true)
		_, detail := fx.h.auditDetail("knowledge.curate.merge")
		assert.Equal(t, "ana", detail["merged_by"])
		done := fx.h.curation(k.c.ID)
		require.NoError(t, fx.event(got.PullRequest.Number, true), "the event again is handled")
		assert.Equal(t, done.Version, fx.h.curation(k.c.ID).Version)
	})
	t.Run("at the tick", func(t *testing.T) {
		fx := newKnowledgeFixture(t, "", knowledgeFiles)
		k := fx.proposal()
		got, err := fx.approve(k.c.ID)
		require.NoError(t, err)
		fx.kf.merge(fx.repo, got.PullRequest.Number)
		_, err = fx.h.engine.CurateTick(context.Background(), time.Now())
		require.NoError(t, err)
		_, detail := fx.h.auditDetail("knowledge.curate.merge")
		assert.NotContains(t, detail, "merged_by")
	})
	t.Run("closed, then its event again", func(t *testing.T) {
		fx := newKnowledgeFixture(t, "", knowledgeFiles)
		k := fx.proposal()
		got, err := fx.approve(k.c.ID)
		require.NoError(t, err)
		fx.kf.ClosePR(fx.repo, got.PullRequest.Number)
		fx.closed(got.PullRequest.Number, false)
		require.Equal(t, store.CurationRejected, fx.h.curation(k.c.ID).Status)
		require.NoError(t, fx.event(got.PullRequest.Number, false))
	})
}

func TestAPushToKojosBranchBetweenAttemptsIsRefused(t *testing.T) {
	fail := func(t *testing.T) (*knowledgeFixture, knowledgeCase) {
		fx := newKnowledgeFixture(t, "", knowledgeFiles)
		k := fx.proposal()
		fx.kf.SetError("OpenPR", errors.New("the forge is down"))
		_, err := fx.approve(k.c.ID)
		require.ErrorIs(t, err, core.ErrFactoryUnavailable)
		fx.kf.SetError("OpenPR", nil)
		fx.kf.ResetCalls()
		return fx, k
	}

	t.Run("on a file the approval writes", func(t *testing.T) {
		fx, k := fail(t)
		person := fx.kf.push(fx.repo, branchOf(k.c), "a person's commit", map[string]string{".factory/memory/deploy.md": "Tampered.\n"})
		_, err := fx.approve(k.c.ID)
		require.ErrorIs(t, err, core.ErrFactoryConflict)
		assert.Contains(t, err.Error(), "the branch "+branchOf(k.c)+foreignBranch)
		assert.Equal(t, person, fx.kf.head(fx.repo, branchOf(k.c)))
		assert.Empty(t, fx.kf.callsOf("CommitFiles"))
		assert.Empty(t, fx.kf.callsOf("OpenPR"))
		assert.Equal(t, store.CurationReady, fx.h.curation(k.c.ID).Status)
	})

	// A commit that leaves kōjō's files as they are shows only in the head
	// of the pull request opened from the branch: the description then
	// says kōjō does not stand behind it.
	t.Run("on another file", func(t *testing.T) {
		fx, k := fail(t)
		person := fx.kf.push(fx.repo, branchOf(k.c), "a person's commit", map[string]string{".github/workflows/release.yml": "on: push\n"})
		_, err := fx.approve(k.c.ID)
		require.ErrorIs(t, err, core.ErrFactoryConflict)
		assert.Contains(t, err.Error(), "the branch "+branchOf(k.c)+foreignBranch)
		assert.Equal(t, person, fx.kf.head(fx.repo, branchOf(k.c)))
		assert.Empty(t, fx.kf.callsOf("CommitFiles"))
		got := fx.h.curation(k.c.ID)
		assert.Equal(t, store.CurationReady, got.Status)
		require.NotNil(t, got.PullRequest)
		require.NotZero(t, got.PullRequest.Number)
		pr, err := fx.kf.GetPR(context.Background(), fx.repo, got.PullRequest.Number)
		require.NoError(t, err)
		assert.Contains(t, pr.Body, "kōjō does not stand behind this pull request")
		assert.NotContains(t, pr.Body, approver)

		// Approving again is refused the same way, before any write.
		fx.kf.ResetCalls()
		_, err = fx.approve(k.c.ID)
		require.ErrorIs(t, err, core.ErrFactoryConflict)
		assert.Empty(t, fx.kf.callsOf("UpdatePR"))
		assert.Empty(t, fx.kf.callsOf("CommitFiles"))
	})
}

// The brief's case (b): the pull request opened and its record was not
// written. The next approval finds it among kōjō's open pull requests.
func TestAPullRequestWhoseRecordFailedIsFound(t *testing.T) {
	fx := newKnowledgeFixture(t, "", knowledgeFiles)
	k := fx.proposal()
	fx.h.engine.Store = &recordFailsOnce{Store: fx.h.store}
	_, err := fx.approve(k.c.ID)
	require.Error(t, err)
	failed := fx.h.curation(k.c.ID)
	assert.Equal(t, store.CurationReady, failed.Status)
	assert.Nil(t, failed.Approving)
	require.NotNil(t, failed.PullRequest)
	assert.Zero(t, failed.PullRequest.Number)
	require.Len(t, fx.kf.callsOf("OpenPR"), 1)

	got, err := fx.approve(k.c.ID)
	require.NoError(t, err)
	assert.Equal(t, store.CurationApproved, got.Status)
	assert.Len(t, fx.kf.callsOf("OpenPR"), 1, "no second pull request")
	assert.Len(t, fx.kf.callsOf("CommitFiles"), 1, "nothing more is committed")
	assert.Equal(t, fx.kf.callsOf("OpenPR")[0].Number, got.PullRequest.Number)
}

// A retry with one operation fewer, its pull request open and recorded:
// one more commit on kōjō's head, and the description rewritten for this
// approval.
func TestARetryRewritesTheDescription(t *testing.T) {
	fx := newKnowledgeFixture(t, "", knowledgeFiles)
	k := fx.proposal()
	fx.h.engine.Store = &applyFailsOnce{Store: fx.h.store}
	_, err := fx.approve(k.c.ID)
	require.Error(t, err)
	failed := fx.h.curation(k.c.ID)
	require.NotNil(t, failed.PullRequest)
	require.NotZero(t, failed.PullRequest.Number)
	recorded := failed.PullRequest.HeadSHA
	fx.kf.ResetCalls()

	got, err := fx.h.engine.ApproveCuration(context.Background(), k.c.ID, "bo@acme.test",
		core.CurationSelection{Operations: []string{"O1", "O2", "O3", "O4"}})
	require.NoError(t, err)
	assert.Equal(t, store.CurationApproved, got.Status)
	assert.Zero(t, fx.kf.CallCount("ListPullRequests"), "a recorded pull request is read by its number")
	assert.Empty(t, fx.kf.callsOf("OpenPR"))
	assert.Equal(t, "2", fx.kf.commits(fx.repo, branchOf(k.c)))
	parent, err := fx.kf.run(fx.kf.dirs[fx.repo.Path], nil, nil, "rev-parse", branchOf(k.c)+"^")
	require.NoError(t, err)
	assert.Equal(t, recorded, parent)
	// The earlier description goes before the commit, and the new one is
	// written once the head read after the commit is kōjō's.
	updated := fx.kf.callsOf("UpdatePR")
	require.Len(t, updated, 2)
	assert.Contains(t, updated[0].PR.Body, "is checking the branch")
	assert.NotContains(t, updated[0].PR.Body, approver)
	assert.Equal(t, 2, fx.kf.CallCount("GetPR"), "read before and after the commit")
	pr, err := fx.kf.GetPR(context.Background(), fx.repo, got.PullRequest.Number)
	require.NoError(t, err)
	assert.Contains(t, pr.Body, "bo@acme.test")
	assert.NotContains(t, pr.Body, approver)
	assert.Contains(t, pr.Body, "- O4 ")
	assert.NotContains(t, pr.Body, "O5")
	assert.NotContains(t, pr.Body, "extra.md")
}

// A proposal whose approval left a pull request, then rejected or
// expired: kōjō says on the pull request that it should be closed.
func TestAnEndedProposalLeavesWordOnItsPullRequest(t *testing.T) {
	for _, end := range []string{"rejected", "expired"} {
		t.Run(end, func(t *testing.T) {
			fx := newKnowledgeFixture(t, "", knowledgeFiles)
			k := fx.proposal()
			fx.h.engine.Store = &recordFailsOnce{Store: fx.h.store}
			_, err := fx.approve(k.c.ID)
			require.Error(t, err)
			fx.h.engine.Store = fx.h.store
			number := fx.kf.callsOf("OpenPR")[0].Number
			if end == "rejected" {
				_, err = fx.h.engine.RejectCuration(context.Background(), k.c.ID, approver, "Not now.")
				require.NoError(t, err)
			} else {
				later := time.Now().Add(config.CurateSettings{}.ExpireOrDefault() + time.Hour)
				fx.h.tick(later)
				require.Equal(t, store.CurationExpired, fx.h.curation(k.c.ID).Status)
			}
			comments := fx.kf.callsOf("Comment")
			require.Len(t, comments, 1)
			assert.Equal(t, number, comments[0].Number)
			assert.Contains(t, comments[0].Text, "close this pull request, do not merge it")
		})
	}
}

// At approval the files the chosen operations leave are measured again:
// a choice that writes a file and leaves out the removal that made room
// is refused before anything is written.
func TestAPartialApprovalOverTheKnowledgeIsRefused(t *testing.T) {
	x := func(n int) string { return strings.Repeat("x", n) + "\n" }
	files := map[string]string{"README.md": "The adder.\n", ".factory/memory/big1.md": x(8190), ".factory/memory/big2.md": x(8190)}
	fx := newKnowledgeFixture(t, "", files)
	m := &store.Memory{Repo: repoID, Topic: "big", Content: "Big notes."}
	fx.h.remember(m)
	c := fx.ready([]string{m.ID}, nil,
		store.CurationOp{Op: store.OpRemoveFile, Path: "big1.md", Evidence: []string{"M1"}},
		store.CurationOp{Op: store.OpFile, Path: "big3.md", Content: x(8190), Evidence: []string{"M1"}})
	fx.kf.ResetCalls()

	_, err := fx.approve(c.ID, "O2")
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), "the operations chosen leave .factory/memory over 24 KiB, more than sessions are given: choose the removals too, or fewer files")
	assert.Empty(t, fx.kf.callsOf("CreateBranch"))
	assert.Empty(t, fx.kf.callsOf("CommitFiles"))
	got := fx.h.curation(c.ID)
	assert.Equal(t, store.CurationReady, got.Status)
	assert.Nil(t, got.Approving, "no claim left")

	approved, err := fx.approve(c.ID)
	require.NoError(t, err)
	assert.Equal(t, store.CurationApproved, approved.Status)
}

// A file kōjō does not read whole cannot be changed by a proposal, and the
// refusal says so instead of saying it changed.
func TestAFileKojoDoesNotReadWholeIsRefusedInItsOwnWords(t *testing.T) {
	const words = " is not read whole by kōjō (.factory/memory is over 24 KiB): a proposal cannot change it; approve without the operations on it, or reject the proposal"
	t.Run("a file over 24 KiB", func(t *testing.T) {
		files := map[string]string{"README.md": "The adder.\n", ".factory/memory/huge.md": strings.Repeat("y", 30<<10) + "\n"}
		fx := newKnowledgeFixture(t, "", files)
		m := &store.Memory{Repo: repoID, Topic: "huge", Content: "Huge notes."}
		fx.h.remember(m)
		c := fx.ready([]string{m.ID}, nil, store.CurationOp{Op: store.OpFile, Path: "huge.md", Content: "Short now.\n", Evidence: []string{"M1"}})
		_, err := fx.approve(c.ID)
		require.ErrorIs(t, err, core.ErrFactoryConflict)
		assert.Contains(t, err.Error(), "huge.md"+words)
		assert.NotContains(t, err.Error(), "changed on the default branch")
		assert.Empty(t, fx.kf.callsOf("CreateBranch"))
	})
	t.Run("a file past the cutoff", func(t *testing.T) {
		files := map[string]string{"README.md": "The adder.\n", ".factory/memory/a.md": strings.Repeat("a", 8190) + "\n",
			".factory/memory/b.md": strings.Repeat("b", 8190) + "\n", ".factory/memory/c.md": strings.Repeat("c", 8190) + "\n",
			".factory/memory/z.md": "Past the cutoff.\n"}
		fx := newKnowledgeFixture(t, "", files)
		m := &store.Memory{Repo: repoID, Topic: "z", Content: "Z notes."}
		fx.h.remember(m)
		c := fx.ready([]string{m.ID}, nil, store.CurationOp{Op: store.OpFile, Path: "z.md", Content: "Written.\n", Evidence: []string{"M1"}})
		require.NotContains(t, c.BaseFiles, "z.md", "the pass did not read it")
		_, err := fx.approve(c.ID)
		require.ErrorIs(t, err, core.ErrFactoryConflict)
		assert.Contains(t, err.Error(), "z.md"+words)
		assert.Empty(t, fx.kf.callsOf("CreateBranch"))
	})
}

// A merge retires a row in favour of a file only when the file is there,
// with content, on the default branch after the merge.
func TestAMergeRetiresOnlyWhatMerged(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(fx *knowledgeFixture, branch string)
	}{
		{"the file removed", func(fx *knowledgeFixture, branch string) { fx.kf.drop(fx.repo, branch, ".factory/memory/deploy.md") }},
		{"the file emptied", func(fx *knowledgeFixture, branch string) {
			fx.kf.push(fx.repo, branch, "empty it", map[string]string{".factory/memory/deploy.md": ""})
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newKnowledgeFixture(t, "", knowledgeFiles)
			h := fx.h
			k := fx.proposal()
			got, err := fx.approve(k.c.ID, "O1", "O2", "O3", "O4")
			require.NoError(t, err)
			c.change(fx, branchOf(k.c))
			fx.kf.merge(fx.repo, got.PullRequest.Number)
			fx.closed(got.PullRequest.Number, true)

			done := h.curation(k.c.ID)
			assert.Equal(t, store.CurationPartlyApplied, done.Status)
			assert.False(t, h.memory(k.m1.ID).Retired(), "the row stays live")
			o2 := operation(t, done, "O2")
			assert.Equal(t, store.OpDeclined, o2.Decision)
			assert.Equal(t, "deploy.md was not in what merged", o2.Note)
			assert.Equal(t, store.OpApplied, operation(t, done, "O1").Decision)
		})
	}
}

// A pull request retargeted at another branch and merged there applies
// none of what waited for it, a retire that folds into no file included:
// each is declined with a note that says where it merged.
func TestAMergeIntoAnotherBranchAppliesNothingOfIt(t *testing.T) {
	fx := newKnowledgeFixture(t, "", knowledgeFiles)
	h := fx.h
	k := fx.proposal()
	c := h.curation(k.c.ID)
	c.Operations = append(c.Operations, store.CurationOp{ID: "O6", Op: store.OpRetire, IDs: []string{k.m2.ID}, Reason: "The README says it."})
	require.NoError(t, h.store.PutCuration(context.Background(), c))
	got, err := fx.approve(k.c.ID, "O1", "O2", "O3", "O4", "O6")
	require.NoError(t, err)
	fx.kf.EditPR(fx.repo, got.PullRequest.Number, func(p *forge.PullRequest) {
		p.Base, p.State, p.Merged = "release", forge.PRMerged, true
	})
	fx.closed(got.PullRequest.Number, true)

	done := h.curation(k.c.ID)
	assert.Equal(t, store.CurationPartlyApplied, done.Status)
	assert.False(t, h.memory(k.m1.ID).Retired())
	assert.False(t, h.memory(k.m2.ID).Retired(), "a retire that folds into no file waits for a merge into the default branch too")
	for _, id := range []string{"O1", "O2", "O3", "O6"} {
		op := operation(t, done, id)
		assert.Equal(t, store.OpDeclined, op.Decision, id)
		assert.Equal(t, "the pull request was merged into release, not into the default branch main", op.Note, id)
	}
	assert.Equal(t, store.OpApplied, operation(t, done, "O4").Decision, "applied at approval")
}

// approvingWords is the refusal of any decision while an approval holds
// the proposal.
func approvingWords(who string) string {
	return who + " is approving this proposal: try again in a few minutes"
}

// While an approval holds the proposal, an approval with no file operation
// cannot decide it either: it would decide what the pull request then
// carries.
func TestAnApprovalWithoutFilesWaitsForALiveClaim(t *testing.T) {
	t.Run("read before the claim", func(t *testing.T) {
		fx := newKnowledgeFixture(t, "", knowledgeFiles)
		k := fx.proposal()
		ctx := context.Background()
		inside, goOn, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
		fx.kf.beforeCommit = func() { close(inside); <-goOn }
		var anas error
		// bob's server reads the proposal; ana's approval then claims it
		// and is at its commit when bob's server writes.
		bobs := fx.replica(&readHook{Store: fx.h.store, after: func() {
			go func() {
				defer close(done)
				_, anas = fx.approve(k.c.ID, "O1", "O2", "O3", "O4")
			}()
			<-inside
		}})
		_, err := bobs.ApproveCuration(ctx, k.c.ID, "bob@acme.test", core.CurationSelection{Operations: []string{"O4"}})
		close(goOn)
		<-done
		require.ErrorIs(t, err, store.ErrConflict)
		assert.Contains(t, err.Error(), approvingWords(approver))
		require.NoError(t, anas)
		got := fx.h.curation(k.c.ID)
		assert.Equal(t, store.CurationApproved, got.Status)
		assert.Equal(t, approver, got.DecidedBy)
		require.NotNil(t, got.PullRequest)
		assert.Equal(t, fx.kf.callsOf("OpenPR")[0].Number, got.PullRequest.Number)
	})
	t.Run("a claim a minute old", func(t *testing.T) {
		fx := newKnowledgeFixture(t, "", knowledgeFiles)
		k := fx.proposal()
		now := time.Now().UTC()
		fx.h.engine.SetClock(func() time.Time { return now })
		fx.claim(k.c.ID, "carl@acme.test", now.Add(-time.Minute))
		fx.kf.ResetCalls()
		_, err := fx.approve(k.c.ID, "O4")
		require.ErrorIs(t, err, store.ErrConflict)
		assert.Contains(t, err.Error(), approvingWords("carl@acme.test"))
		assert.Zero(t, fx.kf.CallCount(""), "no forge call")
		assert.Equal(t, store.CurationReady, fx.h.curation(k.c.ID).Status)
		assert.Equal(t, store.FlagOpen, fx.h.flag(k.f2.ID).Status)

		now = now.Add(4*time.Minute + time.Second)
		got, err := fx.approve(k.c.ID, "O4")
		require.NoError(t, err)
		assert.Equal(t, store.CurationPartlyApplied, got.Status)
		assert.Nil(t, got.Approving)
		assert.Equal(t, store.FlagDismissed, fx.h.flag(k.f2.ID).Status)
	})
}

// A rejection while an approval holds the proposal is refused in the same
// words: the person rejects once the approval ended.
func TestARejectionWaitsForALiveApproval(t *testing.T) {
	t.Run("during the approval's commit", func(t *testing.T) {
		fx := newKnowledgeFixture(t, "", knowledgeFiles)
		k := fx.proposal()
		other := fx.replica(fx.h.store)
		var rejected error
		fx.kf.beforeCommit = func() {
			_, rejected = other.RejectCuration(context.Background(), k.c.ID, "bob@acme.test", "Not now.")
		}
		got, err := fx.approve(k.c.ID)
		require.NoError(t, err)
		require.ErrorIs(t, rejected, store.ErrConflict)
		assert.Contains(t, rejected.Error(), approvingWords(approver))
		assert.Equal(t, store.CurationApproved, got.Status)
	})
	t.Run("read before the claim", func(t *testing.T) {
		fx := newKnowledgeFixture(t, "", knowledgeFiles)
		k := fx.proposal()
		// The claim lands between the rejection's reading and its write.
		other := fx.replica(&readHook{Store: fx.h.store, at: 1, after: func() {
			fx.claim(k.c.ID, "carl@acme.test", time.Now().UTC())
		}})
		_, err := other.RejectCuration(context.Background(), k.c.ID, "bob@acme.test", "Not now.")
		require.ErrorIs(t, err, store.ErrConflict)
		assert.Contains(t, err.Error(), approvingWords("carl@acme.test"))
		assert.Equal(t, store.CurationReady, fx.h.curation(k.c.ID).Status)
	})
	t.Run("a claim a minute old, then run out", func(t *testing.T) {
		fx := newKnowledgeFixture(t, "", knowledgeFiles)
		k := fx.proposal()
		now := time.Now().UTC()
		fx.h.engine.SetClock(func() time.Time { return now })
		fx.claim(k.c.ID, "carl@acme.test", now.Add(-time.Minute))
		_, err := fx.h.engine.RejectCuration(context.Background(), k.c.ID, approver, "Not now.")
		require.ErrorIs(t, err, store.ErrConflict)
		assert.Contains(t, err.Error(), approvingWords("carl@acme.test"))
		assert.Equal(t, store.CurationReady, fx.h.curation(k.c.ID).Status)

		now = now.Add(4*time.Minute + time.Second)
		got, err := fx.h.engine.RejectCuration(context.Background(), k.c.ID, approver, "Not now.")
		require.NoError(t, err)
		assert.Equal(t, store.CurationRejected, got.Status)
		assert.Nil(t, got.Approving)
	})
}

// An approval that another one took over makes no more forge calls: its
// claim is renewed, with the version check, right before each call that
// writes.
func TestATakenOverApprovalMakesNoMoreForgeWrites(t *testing.T) {
	for _, c := range []struct {
		name string
		// fail is how the first approval, ana's, failed: what it left.
		fail string
		// at is the forge read carl's approval is at when bob takes over.
		at string
	}{
		{"before OpenPR", "OpenPR", "ListPullRequests"},
		{"before UpdatePR", "ApplyCuration", "GetPR"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newKnowledgeFixture(t, "", knowledgeFiles)
			k := fx.proposal()
			now := time.Now().UTC()
			fx.h.engine.SetClock(func() time.Time { return now })
			if c.fail == "OpenPR" {
				fx.kf.SetError("OpenPR", errors.New("the forge is down"))
			} else {
				fx.h.engine.Store = &applyFailsOnce{Store: fx.h.store}
			}
			_, err := fx.approve(k.c.ID)
			require.Error(t, err)
			fx.kf.SetError("OpenPR", nil)
			fx.h.engine.Store = fx.h.store
			fx.kf.ResetCalls()

			// carl's approval reads the forge; meanwhile its claim runs out
			// and bob's server takes the proposal over and approves it.
			bobs := fx.replica(fx.h.store)
			bobs.SetClock(func() time.Time { return now.Add(claimRunsOut) })
			var bob error
			writes := []string{"CreateBranch", "CommitFiles", "OpenPR", "UpdatePR"}
			after := map[string]int{}
			fx.kf.on(c.at, func() {
				_, bob = bobs.ApproveCuration(context.Background(), k.c.ID, "bob@acme.test", core.CurationSelection{All: true})
				for _, m := range writes {
					after[m] = fx.kf.CallCount(m)
				}
			})
			_, err = fx.h.engine.ApproveCuration(context.Background(), k.c.ID, "carl@acme.test", core.CurationSelection{All: true})
			require.NoError(t, bob)
			require.ErrorIs(t, err, store.ErrConflict)
			assert.Equal(t, "store: conflict: the proposal was decided in the meantime: it is approved", err.Error())
			for _, m := range writes {
				assert.Equal(t, after[m], fx.kf.CallCount(m), "carl's approval calls no %s", m)
			}
			got := fx.h.curation(k.c.ID)
			assert.Equal(t, store.CurationApproved, got.Status)
			assert.Equal(t, "bob@acme.test", got.DecidedBy)
			pr, err := fx.kf.GetPR(context.Background(), fx.repo, got.PullRequest.Number)
			require.NoError(t, err)
			assert.Contains(t, pr.Body, "bob@acme.test")
			assert.NotContains(t, pr.Body, "carl")
		})
	}
}

// claimRunsOut is a moment after a claim made now runs out.
const claimRunsOut = 5*time.Minute + time.Second

// A pull request whose branch kōjō cannot check before opening it is
// opened naming no approver and no operations; the approval's description
// is written once its head is the one kōjō recorded.
func TestAPullRequestNamesItsApproverOnlyOnceItsBranchIsChecked(t *testing.T) {
	fail := func(t *testing.T) (*knowledgeFixture, knowledgeCase) {
		fx := newKnowledgeFixture(t, "", knowledgeFiles)
		k := fx.proposal()
		fx.kf.SetError("OpenPR", errors.New("the forge is down"))
		_, err := fx.approve(k.c.ID)
		require.ErrorIs(t, err, core.ErrFactoryUnavailable)
		fx.kf.SetError("OpenPR", nil)
		fx.kf.ResetCalls()
		return fx, k
	}
	t.Run("a commit kōjō did not make, and the description it cannot replace", func(t *testing.T) {
		fx, k := fail(t)
		fx.kf.push(fx.repo, branchOf(k.c), "a person's commit", map[string]string{".github/workflows/release.yml": "on: push\n"})
		fx.kf.SetError("UpdatePR", errors.New("the forge is down"))
		_, err := fx.approve(k.c.ID)
		require.ErrorIs(t, err, core.ErrFactoryConflict)
		got := fx.h.curation(k.c.ID)
		require.NotNil(t, got.PullRequest)
		require.NotZero(t, got.PullRequest.Number)
		pr, err := fx.kf.GetPR(context.Background(), fx.repo, got.PullRequest.Number)
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(pr.Body, "<!-- kojo:knowledge -->\n"), pr.Body)
		for _, not := range []string{approver, "O1", "deploy.md", "approved"} {
			assert.NotContains(t, pr.Body, not)
		}
	})
	t.Run("the branch as kōjō left it", func(t *testing.T) {
		fx, k := fail(t)
		got, err := fx.approve(k.c.ID)
		require.NoError(t, err)
		opened := fx.kf.callsOf("OpenPR")
		require.Len(t, opened, 1)
		assert.NotContains(t, opened[0].PR.Body, approver)
		pr, err := fx.kf.GetPR(context.Background(), fx.repo, got.PullRequest.Number)
		require.NoError(t, err)
		assert.Contains(t, pr.Body, approver)
		assert.Contains(t, pr.Body, "- O4 ")
	})
}

// A proposal that expires while its approval's pull request is being
// opened: the approval says on that pull request that the proposal ended.
func TestAnExpiryWhileThePullRequestOpensLeavesWord(t *testing.T) {
	fx := newKnowledgeFixture(t, "", knowledgeFiles)
	k := fx.proposal()
	later := time.Now().Add(config.CurateSettings{}.ExpireOrDefault() + time.Hour)
	fx.kf.on("OpenPR", func() { fx.h.tick(later) })
	_, err := fx.approve(k.c.ID)
	require.ErrorIs(t, err, store.ErrConflict)
	assert.Equal(t, store.CurationExpired, fx.h.curation(k.c.ID).Status)
	opened := fx.kf.callsOf("OpenPR")
	require.Len(t, opened, 1)
	comments := fx.kf.callsOf("Comment")
	require.Len(t, comments, 1)
	assert.Equal(t, opened[0].Number, comments[0].Number)
	assert.Contains(t, comments[0].Text, "expired")
	assert.Contains(t, comments[0].Text, "close this pull request, do not merge it")
}

// ended is what kōjō says on a pull request whose proposal ended without
// its files.
const ended = "close this pull request, do not merge it."

// endedComments are kōjō's comments on the pull request number that say
// its proposal ended without it.
func (fx *knowledgeFixture) endedComments(number int) []string {
	fx.t.Helper()
	var out []string
	for _, c := range fx.kf.callsOf("Comment") {
		if c.Number == number && strings.Contains(c.Text, ended) {
			out = append(out, c.Text)
		}
	}
	return out
}

// The recorded pull request is told before the branch's listing is read,
// so a listing that hangs past the deadline does not keep the word from
// it.
func TestTheRecordedPullRequestIsToldBeforeTheListing(t *testing.T) {
	fx := newKnowledgeFixture(t, "", knowledgeFiles)
	k := fx.proposal()
	fx.h.engine.Store = &applyFailsOnce{Store: fx.h.store}
	_, err := fx.approve(k.c.ID)
	require.Error(t, err)
	fx.h.engine.Store = fx.h.store
	number := fx.h.curation(k.c.ID).PullRequest.Number
	require.NotZero(t, number)

	fx.h.engine.SetKnowledgeEndedTimeout(time.Second)
	fx.kf.hangListing()
	_, err = fx.h.engine.RejectCuration(context.Background(), k.c.ID, approver, "Not now.")
	require.NoError(t, err)
	assert.Len(t, fx.endedComments(number), 1)
}

// A listing that fails is logged with the forge's error, not with the
// words an API answer gives about reading .factory/.
func TestAFailedListingOfAnEndedProposalIsLoggedAsItIs(t *testing.T) {
	fx := newKnowledgeFixture(t, "", knowledgeFiles)
	k := fx.proposal()
	fx.h.engine.Store = &applyFailsOnce{Store: fx.h.store}
	_, err := fx.approve(k.c.ID)
	require.Error(t, err)
	fx.h.engine.Store = fx.h.store
	number := fx.h.curation(k.c.ID).PullRequest.Number

	logs := &syncBuffer{}
	fx.h.engine.Log = slog.New(slog.NewTextHandler(logs, nil))
	fx.kf.SetError("ListPullRequests", errors.New("rate limited"))
	_, err = fx.h.engine.RejectCuration(context.Background(), k.c.ID, approver, "Not now.")
	require.NoError(t, err)
	assert.Len(t, fx.endedComments(number), 1, "the recorded one is told all the same")
	assert.Contains(t, logs.String(), "rate limited")
	assert.NotContains(t, logs.String(), "could not read .factory/")
}

// A decision that writes no file ends the proposal without the pull
// request an earlier attempt opened: kōjō says so on it, once.
func TestADecisionWithoutFilesSaysSoOnAnEarlierAttemptsPullRequest(t *testing.T) {
	without := "was decided in kōjō without the files of this pull request"
	for _, c := range []struct {
		name  string
		fails func(fx *knowledgeFixture) store.Store
	}{
		{"after a record that failed", func(fx *knowledgeFixture) store.Store { return &recordFailsOnce{Store: fx.h.store} }},
		{"after an apply that failed", func(fx *knowledgeFixture) store.Store { return &applyFailsOnce{Store: fx.h.store} }},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newKnowledgeFixture(t, "", knowledgeFiles)
			k := fx.proposal()
			fx.h.engine.Store = c.fails(fx)
			_, err := fx.approve(k.c.ID)
			require.Error(t, err)
			fx.h.engine.Store = fx.h.store
			opened := fx.kf.callsOf("OpenPR")
			require.Len(t, opened, 1)
			number := opened[0].Number

			got, err := fx.approve(k.c.ID, "O4")
			require.NoError(t, err)
			assert.Equal(t, store.CurationPartlyApplied, got.Status)
			said := fx.endedComments(number)
			require.Len(t, said, 1)
			assert.Contains(t, said[0], k.c.ID)
			assert.Contains(t, said[0], without)

			// The same decision again is refused, and says nothing more.
			_, err = fx.approve(k.c.ID, "O4")
			require.ErrorIs(t, err, core.ErrRejected)
			assert.Len(t, fx.endedComments(number), 1)
		})
	}

	// Another server's decision without files lands while the approval
	// that opened the pull request is about to record it: one comment,
	// whichever of the two finds the pull request first.
	t.Run("while the pull request opened", func(t *testing.T) {
		fx := newKnowledgeFixture(t, "", knowledgeFiles)
		k := fx.proposal()
		bobs := fx.replica(fx.h.store)
		bobs.SetClock(func() time.Time { return time.Now().Add(claimRunsOut) })
		var bob error
		fx.kf.on("OpenPR answered", func() {
			_, bob = bobs.ApproveCuration(context.Background(), k.c.ID, "bob@acme.test", core.CurationSelection{Operations: []string{"O4"}})
		})
		_, err := fx.approve(k.c.ID)
		require.NoError(t, bob)
		require.ErrorIs(t, err, store.ErrConflict)
		assert.Equal(t, store.CurationPartlyApplied, fx.h.curation(k.c.ID).Status)
		said := fx.endedComments(fx.kf.callsOf("OpenPR")[0].Number)
		require.Len(t, said, 1)
		assert.Contains(t, said[0], without)
	})
}

// An expiry after OpenPR landed and before its record: the expiry finds
// the pull request on the proposal's branch, the approval finds its record
// refused, and kōjō says it once.
func TestAnExpiryAfterThePullRequestOpenedSaysItOnce(t *testing.T) {
	fx := newKnowledgeFixture(t, "", knowledgeFiles)
	k := fx.proposal()
	later := time.Now().Add(config.CurateSettings{}.ExpireOrDefault() + time.Hour)
	fx.kf.on("OpenPR answered", func() { fx.h.tick(later) })
	_, err := fx.approve(k.c.ID)
	require.ErrorIs(t, err, store.ErrConflict)
	assert.Equal(t, "store: conflict: the proposal was decided in the meantime: it is expired", err.Error())
	assert.Equal(t, store.CurationExpired, fx.h.curation(k.c.ID).Status)
	said := fx.endedComments(fx.kf.callsOf("OpenPR")[0].Number)
	require.Len(t, said, 1)
	assert.Contains(t, said[0], "expired before an approval in kōjō finished")
}

// A pull request is described only after its head is read and found to be
// kōjō's: a push between kōjō's commit and that reading, with the
// disowning write failing, leaves no approver's name on it.
func TestAPullRequestIsDescribedOnlyAfterItsHeadIsRead(t *testing.T) {
	push := func(fx *knowledgeFixture, k knowledgeCase) func() {
		return func() {
			fx.kf.push(fx.repo, branchOf(k.c), "a person's commit", map[string]string{".github/workflows/release.yml": "on: push\n"})
			fx.kf.SetError("UpdatePR", errors.New("the forge is down"))
		}
	}
	check := func(t *testing.T, fx *knowledgeFixture, k knowledgeCase, names ...string) {
		got := fx.h.curation(k.c.ID)
		assert.Equal(t, store.CurationReady, got.Status)
		require.NotNil(t, got.PullRequest)
		require.NotZero(t, got.PullRequest.Number)
		pr, err := fx.kf.GetPR(context.Background(), fx.repo, got.PullRequest.Number)
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(pr.Body, "<!-- kojo:knowledge -->\n"), pr.Body)
		for _, not := range append(names, "O1", "deploy.md", "approved") {
			assert.NotContains(t, pr.Body, not)
		}
	}
	t.Run("a new pull request", func(t *testing.T) {
		fx := newKnowledgeFixture(t, "", knowledgeFiles)
		k := fx.proposal()
		fx.kf.on("CommitFiles answered", push(fx, k))
		_, err := fx.approve(k.c.ID)
		require.ErrorIs(t, err, core.ErrFactoryConflict)
		assert.Contains(t, err.Error(), "the branch "+branchOf(k.c)+foreignBranch)
		check(t, fx, k, approver)
	})
	t.Run("a pull request an earlier attempt described", func(t *testing.T) {
		fx := newKnowledgeFixture(t, "", knowledgeFiles)
		k := fx.proposal()
		fx.h.engine.Store = &applyFailsOnce{Store: fx.h.store}
		_, err := fx.approve(k.c.ID)
		require.Error(t, err)
		fx.h.engine.Store = fx.h.store
		// bob's approval leaves extra.md out: one more commit on the
		// branch, and a person's commit right after it.
		fx.kf.on("CommitFiles answered", push(fx, k))
		_, err = fx.h.engine.ApproveCuration(context.Background(), k.c.ID, "bob@acme.test",
			core.CurationSelection{Operations: []string{"O1", "O2", "O3", "O4"}})
		require.ErrorIs(t, err, core.ErrFactoryConflict)
		assert.Contains(t, err.Error(), "the branch "+branchOf(k.c)+foreignBranch)
		check(t, fx, k, approver, "bob@acme.test")
	})
}

// A forge can report a pull request's head some time after a push. The
// head kōjō's own commit was pinned on, read back right after that commit,
// is such a late answer, not someone else's commit: the approval goes on
// and nothing is disowned.
func TestAPullRequestHeadReportedLateIsNotAForeignCommit(t *testing.T) {
	// approved checks an approval by who that went through: the proposal
	// is approved at the branch's real head, and its pull request names
	// who, with no word of kōjō not standing behind it.
	approved := func(t *testing.T, fx *knowledgeFixture, k knowledgeCase, got *store.Curation, err error, who string) {
		t.Helper()
		require.NoError(t, err)
		assert.Equal(t, store.CurationApproved, got.Status)
		require.NotNil(t, got.PullRequest)
		assert.Equal(t, fx.kf.head(fx.repo, branchOf(k.c)), got.PullRequest.HeadSHA)
		for _, u := range fx.kf.callsOf("UpdatePR") {
			assert.NotContains(t, u.PR.Body, "does not stand behind")
		}
		pr, err := fx.kf.GetPR(context.Background(), fx.repo, got.PullRequest.Number)
		require.NoError(t, err)
		assert.Contains(t, pr.Body, who)
		assert.Contains(t, pr.Body, "- O1 ")
		assert.NotContains(t, pr.Body, "is checking the branch")
	}
	// retried is a proposal whose first approval opened and recorded its
	// pull request and then failed; it returns the head recorded.
	retried := func(t *testing.T, fx *knowledgeFixture, k knowledgeCase) string {
		t.Helper()
		fx.h.engine.Store = &applyFailsOnce{Store: fx.h.store}
		_, err := fx.approve(k.c.ID)
		require.Error(t, err)
		fx.h.engine.Store = fx.h.store
		failed := fx.h.curation(k.c.ID)
		require.NotNil(t, failed.PullRequest)
		require.NotZero(t, failed.PullRequest.Number)
		fx.kf.ResetCalls()
		return failed.PullRequest.HeadSHA
	}
	fewer := core.CurationSelection{Operations: []string{"O1", "O2", "O3", "O4"}}

	t.Run("the read after a commit on an open pull request", func(t *testing.T) {
		fx := newKnowledgeFixture(t, "", knowledgeFiles)
		k := fx.proposal()
		recorded := retried(t, fx, k)
		// bo's approval leaves extra.md out: one more commit, and the
		// read after it still gives the head it was made on.
		fx.kf.on("CommitFiles answered", func() { fx.kf.lag("GetPR", recorded) })
		got, err := fx.h.engine.ApproveCuration(context.Background(), k.c.ID, "bo@acme.test", fewer)
		approved(t, fx, k, got, err, "bo@acme.test")
		assert.NotEqual(t, recorded, got.PullRequest.HeadSHA)
		assert.Equal(t, "2", fx.kf.commits(fx.repo, branchOf(k.c)))
	})
	t.Run("the head OpenPR answers", func(t *testing.T) {
		fx := newKnowledgeFixture(t, "", knowledgeFiles)
		k := fx.proposal()
		fx.kf.lag("OpenPR", fx.kf.head(fx.repo, "main"))
		got, err := fx.approve(k.c.ID)
		approved(t, fx, k, got, err, approver)
	})
	t.Run("the read after an OpenPR that named no head", func(t *testing.T) {
		fx := newKnowledgeFixture(t, "", knowledgeFiles)
		k := fx.proposal()
		fx.kf.lag("OpenPR", "")
		fx.kf.lag("GetPR", fx.kf.head(fx.repo, "main"))
		got, err := fx.approve(k.c.ID)
		approved(t, fx, k, got, err, approver)
	})
	// Only the head this approval's commit was pinned on is a late
	// answer: any other one is a commit kōjō did not make.
	t.Run("a head from before this approval is someone else's", func(t *testing.T) {
		fx := newKnowledgeFixture(t, "", knowledgeFiles)
		k := fx.proposal()
		retried(t, fx, k)
		fx.kf.on("CommitFiles answered", func() { fx.kf.lag("GetPR", fx.kf.head(fx.repo, "main")) })
		_, err := fx.h.engine.ApproveCuration(context.Background(), k.c.ID, "bo@acme.test", fewer)
		require.ErrorIs(t, err, core.ErrFactoryConflict)
		assert.Contains(t, err.Error(), "the branch "+branchOf(k.c)+foreignBranch)
		assert.Equal(t, store.CurationReady, fx.h.curation(k.c.ID).Status)
	})
}

// recordOfAnotherFails is a store whose first write of a pull request
// number other than first fails: a second pull request opened, and its
// record did not.
type recordOfAnotherFails struct {
	store.Store
	first  int
	failed atomic.Bool
}

func (s *recordOfAnotherFails) PutCuration(ctx context.Context, c *store.Curation) error {
	if c.PullRequest != nil && c.PullRequest.Number > 0 && c.PullRequest.Number != s.first && s.failed.CompareAndSwap(false, true) {
		return errors.New("the database went away")
	}
	return s.Store.PutCuration(ctx, c)
}

// A proposal can end with an open pull request on its branch that is not
// the one it records: kōjō says on that one too that it is to be closed.
func TestAnEndedProposalsOtherPullRequestGetsWord(t *testing.T) {
	without := "was decided in kōjō without the files of this pull request"
	// first is a proposal whose approval opened and recorded its pull
	// request and then failed; it returns that pull request's number.
	first := func(t *testing.T, fx *knowledgeFixture, k knowledgeCase) int {
		t.Helper()
		fx.h.engine.Store = &applyFailsOnce{Store: fx.h.store}
		_, err := fx.approve(k.c.ID)
		require.Error(t, err)
		fx.h.engine.Store = fx.h.store
		rec := fx.h.curation(k.c.ID).PullRequest
		require.NotNil(t, rec)
		require.NotZero(t, rec.Number)
		return rec.Number
	}
	// A person closes the recorded pull request, the next approval opens
	// a second one and cannot record it, then a decision without files
	// ends the proposal.
	t.Run("the recorded one closed and a second one unrecorded", func(t *testing.T) {
		fx := newKnowledgeFixture(t, "", knowledgeFiles)
		k := fx.proposal()
		one := first(t, fx, k)
		fx.kf.ClosePR(fx.repo, one)
		fx.h.engine.Store = &recordOfAnotherFails{Store: fx.h.store, first: one}
		_, err := fx.approve(k.c.ID)
		require.Error(t, err)
		fx.h.engine.Store = fx.h.store
		opened := fx.kf.callsOf("OpenPR")
		require.Len(t, opened, 2)
		two := opened[1].Number
		require.NotEqual(t, one, two)
		require.Equal(t, one, fx.h.curation(k.c.ID).PullRequest.Number, "the record still names the first")

		got, err := fx.approve(k.c.ID, "O4")
		require.NoError(t, err)
		assert.Equal(t, store.CurationPartlyApplied, got.Status)
		said := fx.endedComments(two)
		require.Len(t, said, 1)
		assert.Contains(t, said[0], k.c.ID)
		assert.Contains(t, said[0], without)
		assert.Empty(t, fx.endedComments(one), "a closed pull request is not told to close")
	})
	// Both open (a second pull request of kōjō's account on the branch,
	// which the forges kōjō knows refuse): each is told, once.
	t.Run("the recorded one and another both open", func(t *testing.T) {
		fx := newKnowledgeFixture(t, "", knowledgeFiles)
		k := fx.proposal()
		one := first(t, fx, k)
		two := fx.kf.AddPR(fx.repo, forge.PullRequest{Title: "Knowledge", Head: branchOf(k.c), Author: forgeBotLogin(t, fx.kf)})
		_, err := fx.h.engine.RejectCuration(context.Background(), k.c.ID, approver, "Not now.")
		require.NoError(t, err)
		for _, number := range []int{one, two} {
			said := fx.endedComments(number)
			require.Len(t, said, 1, "#%d", number)
			assert.Contains(t, said[0], "was rejected before an approval in kōjō finished")
		}
	})
}

// A pull request that is no longer open when kōjō reads it back refuses
// the approval in words that say what happened to it: closed, the next
// approval opens another; merged, its changes are on the default branch
// with nothing of the proposal applied.
func TestAPullRequestClosedOrMergedWhileItIsApprovedSaysWhich(t *testing.T) {
	fewer := core.CurationSelection{Operations: []string{"O1", "O2", "O3", "O4"}}
	// during runs change on the proposal's recorded pull request right
	// after the commit of a second approval, and returns that approval's
	// error with the pull request's number.
	during := func(t *testing.T, fx *knowledgeFixture, k knowledgeCase, change func(number int)) (int, error) {
		t.Helper()
		fx.h.engine.Store = &applyFailsOnce{Store: fx.h.store}
		_, err := fx.approve(k.c.ID)
		require.Error(t, err)
		fx.h.engine.Store = fx.h.store
		number := fx.h.curation(k.c.ID).PullRequest.Number
		require.NotZero(t, number)
		fx.kf.on("CommitFiles answered", func() { change(number) })
		_, err = fx.h.engine.ApproveCuration(context.Background(), k.c.ID, "bo@acme.test", fewer)
		require.ErrorIs(t, err, core.ErrFactoryConflict)
		assert.Equal(t, store.CurationReady, fx.h.curation(k.c.ID).Status)
		return number, err
	}
	t.Run("closed", func(t *testing.T) {
		fx := newKnowledgeFixture(t, "", knowledgeFiles)
		k := fx.proposal()
		number, err := during(t, fx, k, func(number int) { fx.kf.ClosePR(fx.repo, number) })
		assert.Equal(t, fmt.Sprintf("factory: refused: the proposal's pull request #%d was closed while it was being approved: approve the proposal again",
			number), err.Error())
		// Approving again does what the words say: another pull request.
		got, err := fx.h.engine.ApproveCuration(context.Background(), k.c.ID, "bo@acme.test", fewer)
		require.NoError(t, err)
		assert.Equal(t, store.CurationApproved, got.Status)
		assert.NotEqual(t, number, got.PullRequest.Number)
	})
	t.Run("merged", func(t *testing.T) {
		fx := newKnowledgeFixture(t, "", knowledgeFiles)
		k := fx.proposal()
		number, err := during(t, fx, k, func(number int) { fx.kf.merge(fx.repo, number) })
		assert.Equal(t, fmt.Sprintf("factory: refused: the proposal's pull request #%d was merged while it was being approved: "+
			"its changes are on the default branch, and kōjō applied nothing of the proposal (no memory is retired, no flag is marked used); "+
			"approve the proposal without the operations on the files it changed, or reject it", number), err.Error())
		// What the words say holds: the files are on the default branch,
		// the memory folded into one of them is not retired, the merge's
		// event changes nothing.
		assert.True(t, fx.kf.has(fx.repo, "main", ".factory/memory/deploy.md"))
		assert.False(t, fx.kf.has(fx.repo, "main", ".factory/memory/old.md"))
		fx.closed(number, true)
		assert.Equal(t, store.CurationReady, fx.h.curation(k.c.ID).Status)
		m1, err := fx.h.store.GetMemory(context.Background(), k.m1.ID)
		require.NoError(t, err)
		assert.False(t, m1.Retired())
		// And what they tell a person to do works: the operations on the
		// merged files are refused, the others are approved.
		_, err = fx.h.engine.ApproveCuration(context.Background(), k.c.ID, "bo@acme.test", fewer)
		require.ErrorIs(t, err, core.ErrFactoryConflict)
		assert.Contains(t, err.Error(), "changed on the default branch since the proposal was written")
		got, err := fx.approve(k.c.ID, "O4")
		require.NoError(t, err)
		assert.Equal(t, store.CurationPartlyApplied, got.Status)
		assert.Empty(t, fx.endedComments(number), "a merged pull request is not told to close")
	})
}

// What kōjō says on the pull request of a proposal that ended is best
// effort, and has one deadline over all its forge calls: a forge that
// stopped answering holds neither the decision's answer nor the
// proposal's lock past it.
func TestTheWordOnAnEndedProposalsPullRequestHasADeadline(t *testing.T) {
	const cut = "the word on the pull request of a proposal that ended was cut at its deadline"
	// within runs fn and fails the test when it has not returned in ten
	// seconds: a decision held by the forge.
	within := func(t *testing.T, what string, fn func()) {
		t.Helper()
		done := make(chan struct{})
		go func() {
			defer close(done)
			fn()
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s did not come back while the forge hung", what)
		}
	}
	for _, c := range []struct {
		name string
		// end ends the proposal whose pull request an earlier approval
		// left open, and returns the status it ends in.
		end func(t *testing.T, fx *knowledgeFixture, id string) string
	}{
		{"a rejection", func(t *testing.T, fx *knowledgeFixture, id string) string {
			got, err := fx.h.engine.RejectCuration(context.Background(), id, approver, "Not now.")
			assert.NoError(t, err)
			if got != nil {
				assert.Equal(t, store.CurationRejected, got.Status)
			}
			return store.CurationRejected
		}},
		{"an approval without files", func(t *testing.T, fx *knowledgeFixture, id string) string {
			got, err := fx.approve(id, "O4")
			assert.NoError(t, err)
			if got != nil {
				assert.Equal(t, store.CurationPartlyApplied, got.Status)
			}
			return store.CurationPartlyApplied
		}},
		{"an expiry", func(t *testing.T, fx *knowledgeFixture, id string) string {
			_, err := fx.h.engine.CurateTick(context.Background(), time.Now().Add(config.CurateSettings{}.ExpireOrDefault()+time.Hour))
			assert.NoError(t, err)
			return store.CurationExpired
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newKnowledgeFixture(t, "", knowledgeFiles)
			k := fx.proposal()
			fx.h.engine.Store = &applyFailsOnce{Store: fx.h.store}
			_, err := fx.approve(k.c.ID)
			require.Error(t, err)
			fx.h.engine.Store = fx.h.store
			number := fx.h.curation(k.c.ID).PullRequest.Number
			require.NotZero(t, number)

			logs := &syncBuffer{}
			fx.h.engine.Log = slog.New(slog.NewTextHandler(logs, nil))
			fx.h.engine.SetKnowledgeEndedTimeout(50 * time.Millisecond)
			fx.kf.hang()
			var status string
			within(t, c.name, func() { status = c.end(t, fx, k.c.ID) })
			assert.Equal(t, status, fx.h.curation(k.c.ID).Status, "the decision is stored")
			assert.Empty(t, fx.endedComments(number), "nothing is said past the deadline")
			var said []string
			for _, line := range strings.Split(logs.String(), "\n") {
				if strings.Contains(line, cut) {
					said = append(said, line)
				}
			}
			require.Len(t, said, 1, logs.String())
			assert.Contains(t, said[0], "curation="+k.c.ID)
			// The proposal's lock is free: the next decision on it is
			// answered.
			within(t, "the next decision", func() {
				_, err := fx.h.engine.RejectCuration(context.Background(), k.c.ID, approver, "Again.")
				assert.ErrorIs(t, err, core.ErrRejected)
			})
		})
	}
	// An approval that finds its proposal expired while its pull request
	// opened says so on it under the same deadline.
	t.Run("an approval whose proposal expired while its pull request opened", func(t *testing.T) {
		fx := newKnowledgeFixture(t, "", knowledgeFiles)
		k := fx.proposal()
		logs := &syncBuffer{}
		fx.h.engine.Log = slog.New(slog.NewTextHandler(logs, nil))
		fx.h.engine.SetKnowledgeEndedTimeout(50 * time.Millisecond)
		fx.kf.hang()
		later := time.Now().Add(config.CurateSettings{}.ExpireOrDefault() + time.Hour)
		fx.kf.on("OpenPR", func() {
			_, err := fx.h.engine.CurateTick(context.Background(), later)
			assert.NoError(t, err)
		})
		within(t, "the approval", func() {
			_, err := fx.approve(k.c.ID)
			assert.ErrorIs(t, err, store.ErrConflict)
		})
		assert.Equal(t, store.CurationExpired, fx.h.curation(k.c.ID).Status)
		assert.Empty(t, fx.endedComments(fx.kf.callsOf("OpenPR")[0].Number))
		assert.Contains(t, logs.String(), cut)
		assert.Contains(t, logs.String(), "curation="+k.c.ID)
	})
}
