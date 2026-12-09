package core_test

import (
	"context"
	"errors"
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

// readHook is a store that runs after once, right after the first proposal
// it reads: what another server does between an approval's reading and its
// writing.
type readHook struct {
	store.Store
	once  sync.Once
	after func()
}

func (s *readHook) GetCuration(ctx context.Context, id string) (*store.Curation, error) {
	c, err := s.Store.GetCuration(ctx, id)
	s.once.Do(s.after)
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
	assert.Empty(t, fx.kf.callsOf("UpdatePR"))
	opened := fx.kf.callsOf("OpenPR")
	require.Len(t, opened, 1)
	assert.Contains(t, opened[0].PR.Body, approver)
	assert.NotContains(t, opened[0].PR.Body, "bob")
	assert.Contains(t, opened[0].PR.Body, "- O4 ")
	assert.NotContains(t, opened[0].PR.Body, "O5")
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
	updated := fx.kf.callsOf("UpdatePR")
	require.Len(t, updated, 1)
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
