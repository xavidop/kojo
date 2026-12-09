package core_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/chat"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// A repository can keep its curated knowledge in git (docs/design.md
// §17.11, 6): the curator proposes files under .factory/memory, and an
// approval opens one pull request, applied when it merges.

// knowledgeForge is the fake forge whose branches are real git
// repositories (gitForge), listing files from git too, so the resolver
// reads .factory/memory at the default branch's real head.
type knowledgeForge struct {
	*gitForge
	hookMu sync.Mutex
	hooks  map[string]func()
	// late is the head the next answer of a method carries (lag).
	late map[string]string
	// hung, when set, is what ListComments waits on (hang); hungList what
	// ListPullRequests waits on (hangListing).
	hung, hungList chan struct{}
}

// on runs fn once at the next event: "OpenPR" before an OpenPR lands;
// "OpenPR answered", "CommitFiles answered", "GetPR" and "ListPullRequests"
// after the call answered. It is what another server, or a person, does
// while an approval is at that call.
func (f *knowledgeForge) on(method string, fn func()) {
	f.hookMu.Lock()
	defer f.hookMu.Unlock()
	if f.hooks == nil {
		f.hooks = map[string]func(){}
	}
	f.hooks[method] = fn
}

func (f *knowledgeForge) fire(method string) {
	f.hookMu.Lock()
	fn := f.hooks[method]
	delete(f.hooks, method)
	f.hookMu.Unlock()
	if fn != nil {
		fn()
	}
}

// lag makes the next answer of method ("GetPR" or "OpenPR") give head as
// the pull request's head, whatever the branch has: a forge that moves a
// pull request's head some time after a push. An empty head is a forge
// that names none.
func (f *knowledgeForge) lag(method, head string) {
	f.hookMu.Lock()
	defer f.hookMu.Unlock()
	if f.late == nil {
		f.late = map[string]string{}
	}
	f.late[method] = head
}

// lagging gives pr the head lag set for method, once.
func (f *knowledgeForge) lagging(method string, pr *forge.PullRequest) {
	f.hookMu.Lock()
	defer f.hookMu.Unlock()
	if head, ok := f.late[method]; ok && pr != nil {
		delete(f.late, method)
		pr.HeadSHA = head
	}
}

// hang makes every ListComments wait until its context ends, as a forge
// that stopped answering would; the test's end lets them go.
func (f *knowledgeForge) hang() {
	hung := make(chan struct{})
	f.hookMu.Lock()
	f.hung = hung
	f.hookMu.Unlock()
	f.t.Cleanup(func() { close(hung) })
}

// hangListing makes every ListPullRequests wait until its context ends.
func (f *knowledgeForge) hangListing() {
	hung := make(chan struct{})
	f.hookMu.Lock()
	f.hungList = hung
	f.hookMu.Unlock()
	f.t.Cleanup(func() { close(hung) })
}

func (f *knowledgeForge) ListComments(ctx context.Context, repo forge.Repo, number int) ([]forge.Comment, error) {
	f.hookMu.Lock()
	hung := f.hung
	f.hookMu.Unlock()
	if hung != nil {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-hung:
		}
	}
	return f.gitForge.ListComments(ctx, repo, number)
}

func (f *knowledgeForge) GetPR(ctx context.Context, repo forge.Repo, number int) (*forge.PullRequest, error) {
	pr, err := f.gitForge.GetPR(ctx, repo, number)
	f.lagging("GetPR", pr)
	f.fire("GetPR")
	return pr, err
}

func (f *knowledgeForge) OpenPR(ctx context.Context, repo forge.Repo, req forge.PRRequest) (*forge.PullRequest, error) {
	f.fire("OpenPR")
	pr, err := f.gitForge.OpenPR(ctx, repo, req)
	f.lagging("OpenPR", pr)
	f.fire("OpenPR answered")
	return pr, err
}

func (f *knowledgeForge) CommitFiles(ctx context.Context, repo forge.Repo, branch, message string, changes []forge.FileChange) (string, error) {
	sha, err := f.gitForge.CommitFiles(ctx, repo, branch, message, changes)
	f.fire("CommitFiles answered")
	return sha, err
}

func (f *knowledgeForge) ListFiles(ctx context.Context, repo forge.Repo, ref, dir string) ([]string, error) {
	d, ok := f.dirs[repo.Path]
	if !ok {
		return f.Fake.ListFiles(ctx, repo, ref, dir)
	}
	f.Tally("ListFiles")
	out, err := f.run(d, nil, nil, "ls-tree", "-r", "--name-only", ref, "--", dir)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", ref, forge.ErrNotFound)
	}
	if out == "" {
		return nil, nil
	}
	return strings.Split(out, "\n"), nil
}

// ListPullRequests gives each pull request the head its branch has in git,
// as GetPR does.
func (f *knowledgeForge) ListPullRequests(ctx context.Context, repo forge.Repo, opts forge.ListPullRequestsOptions) ([]forge.PullRequest, error) {
	f.hookMu.Lock()
	hung := f.hungList
	f.hookMu.Unlock()
	if hung != nil {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-hung:
		}
	}
	prs, err := f.Fake.ListPullRequests(ctx, repo, opts)
	if err != nil {
		return nil, err
	}
	for i := range prs {
		if h := f.head(repo, prs[i].Head); h != "" {
			prs[i].HeadSHA = h
		}
	}
	f.fire("ListPullRequests")
	return prs, nil
}

// branch is a person creating the branch name at the default branch's head
// and pushing a commit of files there, in git alone, as a push would.
func (f *knowledgeForge) branch(repo forge.Repo, name string, files map[string]string) string {
	f.t.Helper()
	_, err := f.run(f.dirs[repo.Path], nil, nil, "update-ref", "refs/heads/"+name, f.head(repo, "main"))
	require.NoError(f.t, err)
	return f.push(repo, name, "a person's commit", files)
}

// drop is a person removing a file from a branch.
func (f *knowledgeForge) drop(repo forge.Repo, branch, path string) string {
	f.t.Helper()
	sha, err := f.commit(repo, branch, f.head(repo, branch), "remove "+path, []forge.FileChange{{Path: path, Delete: true}})
	require.NoError(f.t, err)
	return sha
}

// merge is a person merging kōjō's pull request: its branch is on top of
// the default branch, which moves there. No event is sent.
func (f *knowledgeForge) merge(repo forge.Repo, number int) {
	f.t.Helper()
	pr, err := f.Fake.GetPR(context.Background(), repo, number)
	require.NoError(f.t, err)
	_, err = f.run(f.dirs[repo.Path], nil, nil, "update-ref", "refs/heads/main", f.head(repo, pr.Head))
	require.NoError(f.t, err)
	f.EditPR(repo, number, func(p *forge.PullRequest) { p.State, p.Merged = forge.PRMerged, true })
}

// commits counts the commits of branch that the default branch does not
// have.
func (f *knowledgeForge) commits(repo forge.Repo, branch string) string {
	f.t.Helper()
	out, err := f.run(f.dirs[repo.Path], nil, nil, "rev-list", "--count", "main.."+branch)
	require.NoError(f.t, err)
	return out
}

// has says whether a file exists on a ref in git.
func (f *knowledgeForge) has(repo forge.Repo, ref, path string) bool {
	_, err := f.run(f.dirs[repo.Path], nil, nil, "cat-file", "-e", ref+":"+path)
	return err == nil
}

// knowledgeFiles are the repository's files: two memory files and a note
// on the source linear. Each content ends in one line break, as the git
// forge's GetFile gives it back.
var knowledgeFiles = map[string]string{
	"README.md":                         "The adder.\n",
	".factory/memory/conventions.md":    "Wrap errors with %w.\n",
	".factory/memory/old.md":            "Deploys use make deploy.\n",
	".factory/memory/sources/linear.md": "The file says: project Adder, team ENG.\n",
}

// knowSkill answers from the repository's knowledge; its run shows what a
// session is told.
const knowSkill = `---
name: know
description: Answer from the repository's knowledge.
tools: [set_output]
---

Say what the repository's knowledge holds.
`

const knowRecordings = `
- purpose: subagent:know
  turns:
    - text: "Done."
`

type knowledgeFixture struct {
	t    *testing.T
	h    *harness
	kf   *knowledgeForge
	repo forge.Repo
	reg  *prometheus.Registry
	mw   *watchedModels
}

// newKnowledgeFixture is a factory whose repository forgejo/acme/adder
// lives in git with files, the curator on, the skill know, and the
// repository in git mode.
func newKnowledgeFixture(t *testing.T, recordings string, files map[string]string) *knowledgeFixture {
	t.Helper()
	kf := &knowledgeForge{gitForge: newGitForge(t, "forgejo")}
	repo := kf.addRepo("acme/adder", files)
	kf.SetPermission(repo, "ana", forge.PermissionWrite)
	h := newHarness(t, knowRecordings+recordings, map[string]forge.Forge{"forgejo": kf}, map[string]chat.Adapter{"slack": &fakeChat{}})
	reg := prometheus.NewRegistry()
	h.engine.Metrics = core.NewMetrics(reg)
	mw := watch(h)
	h.curateOn(store.ScopeOrg, config.CurateSettings{Notify: "C42"})
	enableRepo(t, h, config.RepoEntry{})
	h.putSkill("know", map[string]string{"SKILL.md": knowSkill, "goals.yaml": "max_attempts: 1\n"})
	fx := &knowledgeFixture{t: t, h: h, kf: kf, repo: repo, reg: reg, mw: mw}
	fx.gitMode(true)
	return fx
}

// gitMode turns the repository's knowledge in git on or off.
func (fx *knowledgeFixture) gitMode(on bool) {
	fx.t.Helper()
	git := config.KnowledgeGitOff
	if on {
		git = config.KnowledgeGitPR
	}
	_, err := fx.h.cfg.Put(context.Background(), curateScope, config.ObjKnowledge, config.KnowledgeSettings{Git: git}, "test", "")
	require.NoError(fx.t, err)
}

// ready stores a ready proposal in git mode written against the default
// branch as it is now, as a pass leaves one.
func (fx *knowledgeFixture) ready(memories, flags []string, ops ...store.CurationOp) *store.Curation {
	fx.t.Helper()
	layer, err := fx.h.engine.Skills.ReadRepo(context.Background(), repoID)
	require.NoError(fx.t, err)
	var ev []store.Evidence
	for i, id := range flags {
		ev = append(ev, store.Evidence{Ref: fmt.Sprintf("F%d", i+1), Kind: store.EvidenceFlag, FlagID: id})
	}
	for i, id := range memories {
		ev = append(ev, store.Evidence{Ref: fmt.Sprintf("M%d", i+1), Kind: store.EvidenceMemory, MemoryID: id})
	}
	for i := range ops {
		ops[i].ID = fmt.Sprintf("O%d", i+1)
	}
	c := &store.Curation{Scope: curateScope, Status: store.CurationReady, Trigger: core.TriggerManual, Why: "manual", Git: true,
		WorkingSet: memories, Flags: flags, Evidence: ev, Operations: ops, ReadyAt: time.Now().UTC(),
		BaseSHA: layer.SHA, BaseFiles: maps.Clone(layer.MemoryFiles)}
	require.NoError(fx.t, fx.h.store.PutCuration(context.Background(), c))
	return c
}

// knowledgeCase is the proposal most tests decide: a file that folds in
// the memory m1, the retire of m1 naming it, the removal of old.md, the
// dismissal of f2, and a file nobody chooses in some tests.
type knowledgeCase struct {
	m1, m2 *store.Memory
	f1, f2 *store.Flag
	c      *store.Curation
}

const deployFile = "Deploys go through ops/deploy.sh, with the staging key.\n"

func (fx *knowledgeFixture) proposal() knowledgeCase {
	fx.t.Helper()
	h := fx.h
	k := knowledgeCase{
		m1: &store.Memory{Repo: repoID, Topic: "deploys", Content: "Deploys go through ops/deploy.sh.", Source: "operator:ana"},
		m2: &store.Memory{Repo: repoID, Topic: "tests", Content: "Run sh test.sh.", Source: "operator:ana"},
	}
	h.remember(k.m1, k.m2)
	now := time.Now()
	k.f1 = h.teamFlag("flag_1", store.FlagAboutRepository, "README.md", now.Add(-2*time.Hour))
	k.f2 = h.teamFlag("flag_2", store.FlagAboutRepository, "README.md", now.Add(-time.Hour))
	k.c = fx.ready([]string{k.m1.ID, k.m2.ID}, []string{k.f1.ID, k.f2.ID},
		store.CurationOp{Op: store.OpFile, Path: "deploy.md", Content: deployFile, Evidence: []string{"M1", "F1"}},
		store.CurationOp{Op: store.OpRetire, IDs: []string{k.m1.ID}, Path: "deploy.md", Reason: "Folded into deploy.md.", Evidence: []string{"M1"}},
		store.CurationOp{Op: store.OpRemoveFile, Path: "old.md", Evidence: []string{"F1"}},
		store.CurationOp{Op: store.OpDismiss, Flag: k.f2.ID, Reason: "The README covers it.", Evidence: []string{"F2"}},
		store.CurationOp{Op: store.OpFile, Path: "extra.md", Content: "Not chosen.\n", Evidence: []string{"M2"}},
	)
	return k
}

func (fx *knowledgeFixture) approve(id string, ops ...string) (*store.Curation, error) {
	sel := core.CurationSelection{All: len(ops) == 0, Operations: ops}
	return fx.h.engine.ApproveCuration(context.Background(), id, approver, sel)
}

// closed sends the forge's event for kōjō's pull request closing.
func (fx *knowledgeFixture) closed(number int, merged bool) {
	fx.t.Helper()
	require.NoError(fx.t, fx.event(number, merged))
}

func (fx *knowledgeFixture) event(number int, merged bool) error {
	return fx.h.engine.HandleForgeEvent(context.Background(), fx.kf, &forge.Event{Kind: forge.EventPRClosed, Repo: fx.repo,
		Number: number, Merged: merged, Actor: "ana"})
}

// know runs the skill know on the repository and returns its system text.
func (fx *knowledgeFixture) know() string {
	fx.t.Helper()
	ses, err := fx.h.engine.Submit(context.Background(), store.Request{Surface: "cli", Kind: store.KindManual, Repo: repoID,
		Skill: "know", Text: "What do we know?", Actor: store.Actor{ID: "ana", Trusted: true}})
	require.NoError(fx.t, err)
	fx.h.drain()
	got := fx.h.session(ses.ID)
	require.Equal(fx.t, store.SessionSucceeded, got.Status, got.Error)
	reqs := fx.mw.requests("subagent:know")
	require.NotEmpty(fx.t, reqs)
	return reqs[len(reqs)-1].System
}

func branchOf(c *store.Curation) string { return "kojo/knowledge-" + c.ID }

func TestKnowledgePullRequest(t *testing.T) {
	fx := newKnowledgeFixture(t, "", knowledgeFiles)
	h, kf := fx.h, fx.kf
	k := fx.proposal()
	base := kf.head(fx.repo, "main")
	require.Equal(t, base, k.c.BaseSHA)

	got, err := fx.approve(k.c.ID, "O1", "O2", "O3", "O4")
	require.NoError(t, err)
	assert.Equal(t, store.CurationApproved, got.Status)
	require.NotNil(t, got.PullRequest)
	assert.Equal(t, branchOf(k.c), got.PullRequest.Branch)

	// One pull request by the bot, from a branch of one commit on the
	// default branch's head, with the files as proposed.
	opened := kf.callsOf("OpenPR")
	require.Len(t, opened, 1)
	req := opened[0].PR
	assert.Equal(t, branchOf(k.c), req.Head)
	assert.Equal(t, "main", req.Base)
	assert.False(t, req.Draft)
	assert.Equal(t, "Update .factory/memory (kōjō curation)", req.Title)
	pr, err := kf.GetPR(context.Background(), fx.repo, got.PullRequest.Number)
	require.NoError(t, err)
	assert.Equal(t, forgeBotLogin(t, kf), pr.Author)
	assert.Equal(t, "1", kf.commits(fx.repo, branchOf(k.c)))
	parent, err := kf.run(kf.dirs[fx.repo.Path], nil, nil, "rev-parse", branchOf(k.c)+"^")
	require.NoError(t, err)
	assert.Equal(t, base, parent)
	assert.Equal(t, strings.TrimSpace(deployFile), kf.file(fx.repo, branchOf(k.c), ".factory/memory/deploy.md"))
	assert.False(t, kf.has(fx.repo, branchOf(k.c), ".factory/memory/old.md"), "the removed file is gone on the branch")
	assert.False(t, kf.has(fx.repo, branchOf(k.c), ".factory/memory/extra.md"), "a file not chosen is not in the commit")
	assert.Equal(t, base, kf.head(fx.repo, "main"), "nothing is written to the default branch")
	commit := kf.callsOf("CommitFiles")
	require.Len(t, commit, 1)
	assert.True(t, strings.HasPrefix(commit[0].Text, "chore(knowledge): update .factory/memory"), commit[0].Text)

	// The pull request opens naming nobody; once its head is kōjō's, the
	// description: the operations, the evidence by kind, who approved and
	// the proposal's link; no flag's, memory's or file's text.
	assert.NotContains(t, req.Body, approver)
	assert.NotContains(t, req.Body, "O1")
	require.Len(t, kf.callsOf("UpdatePR"), 1)
	body := pr.Body
	assert.True(t, strings.HasPrefix(body, "<!-- kojo:knowledge -->\n"), body)
	for _, want := range []string{"`deploy.md`", "`old.md`", "O1", "O2", "O3", "O4", "2 flags, 1 memory", approver,
		"https://kojo.test/memory/proposals/" + k.c.ID} {
		assert.Contains(t, body, want)
	}
	for _, not := range []string{k.f1.What, k.f2.What, k.m1.Content, "staging key", "extra.md", "O5", "close"} {
		assert.NotContains(t, body, not)
	}

	// Nothing is retired before the merge; the dismissal took effect.
	assert.False(t, h.memory(k.m1.ID).Retired())
	assert.Equal(t, store.FlagDismissed, h.flag(k.f2.ID).Status)
	assert.Equal(t, store.FlagOpen, h.flag(k.f1.ID).Status)
	assert.Equal(t, store.OpApproved, operation(t, got, "O1").Decision)
	assert.Equal(t, store.OpApproved, operation(t, got, "O2").Decision)
	assert.Equal(t, store.OpApproved, operation(t, got, "O3").Decision)
	assert.Equal(t, store.OpApplied, operation(t, got, "O4").Decision)
	assert.Equal(t, store.OpDeclined, operation(t, got, "O5").Decision)

	// No second approval, and nothing more on the branch.
	_, err = fx.approve(k.c.ID)
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), "approved")
	assert.Equal(t, "1", kf.commits(fx.repo, branchOf(k.c)))
	assert.Len(t, kf.callsOf("OpenPR"), 1)

	// Nor a rejection: the pull request is where it is decided.
	_, err = h.engine.RejectCuration(context.Background(), k.c.ID, approver, "Not now.")
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), "close its pull request")
	assert.Equal(t, store.CurationApproved, h.curation(k.c.ID).Status)
}

// forgeBotLogin is the fake's account kōjō acts as.
func forgeBotLogin(t *testing.T, f forge.Forge) string {
	t.Helper()
	bot, err := f.BotLogin(context.Background())
	require.NoError(t, err)
	return bot
}

func TestKnowledgePullRequestMerged(t *testing.T) {
	for _, c := range []struct {
		name   string
		ops    []string
		status string
	}{
		{"every operation", nil, store.CurationApplied},
		{"one declined at approval", []string{"O1", "O2", "O3", "O4"}, store.CurationPartlyApplied},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newKnowledgeFixture(t, "", knowledgeFiles)
			h := fx.h
			k := fx.proposal()
			got, err := fx.approve(k.c.ID, c.ops...)
			require.NoError(t, err)
			fx.kf.merge(fx.repo, got.PullRequest.Number)
			fx.closed(got.PullRequest.Number, true)

			done := h.curation(k.c.ID)
			assert.Equal(t, c.status, done.Status)
			assert.False(t, done.ClosedAt.IsZero())
			m1 := h.memory(k.m1.ID)
			assert.True(t, m1.Retired(), "the row folded into the file is retired")
			assert.Equal(t, store.SupersededGit+"deploy.md", m1.SupersededBy)
			assert.Equal(t, store.FlagUsed, h.flag(k.f1.ID).Status, "a flag cited by a committed operation is used")
			assert.Equal(t, store.FlagDismissed, h.flag(k.f2.ID).Status)
			assert.False(t, h.memory(k.m2.ID).Retired())
			assert.False(t, h.memory(k.m2.ID).ReviewedAt.IsZero(), "the working set is reviewed")
			for _, id := range []string{"O1", "O2", "O3"} {
				assert.Equal(t, store.OpApplied, operation(t, done, id).Decision, id)
			}

			// The event again changes nothing.
			_ = fx.event(got.PullRequest.Number, true)
			assert.Equal(t, done.Version, h.curation(k.c.ID).Version)

			// What skills are told is the files on the default branch now.
			system := fx.know()
			assert.Contains(t, system, "## deploy.md\n\n"+strings.TrimSpace(deployFile))
			assert.NotContains(t, system, "make deploy")
		})
	}
}

func TestKnowledgePullRequestClosed(t *testing.T) {
	fx := newKnowledgeFixture(t, "", knowledgeFiles)
	h := fx.h
	k := fx.proposal()
	got, err := fx.approve(k.c.ID)
	require.NoError(t, err)
	fx.kf.ClosePR(fx.repo, got.PullRequest.Number)
	fx.closed(got.PullRequest.Number, false)

	done := h.curation(k.c.ID)
	assert.Equal(t, store.CurationRejected, done.Status)
	assert.Equal(t, "its pull request was closed without merging", done.Reason)
	assert.False(t, h.memory(k.m1.ID).Retired())
	assert.True(t, h.memory(k.m2.ID).ReviewedAt.IsZero())
	assert.Equal(t, store.FlagOpen, h.flag(k.f1.ID).Status)
	assert.Equal(t, store.FlagDismissed, h.flag(k.f2.ID).Status, "a dismissal took effect at approval")
	assert.Contains(t, fx.know(), "make deploy", "the default branch is as it was")
}

// applyFailsOnce is a store whose first ApplyCuration fails.
type applyFailsOnce struct {
	store.Store
	failed atomic.Bool
}

func (s *applyFailsOnce) ApplyCuration(ctx context.Context, a store.CurationApply) (*store.Curation, error) {
	if s.failed.CompareAndSwap(false, true) {
		return nil, errors.New("the database went away")
	}
	return s.Store.ApplyCuration(ctx, a)
}

func TestKnowledgePRIsReusedAfterAFailure(t *testing.T) {
	t.Run("the pull request could not be opened", func(t *testing.T) {
		fx := newKnowledgeFixture(t, "", knowledgeFiles)
		k := fx.proposal()
		fx.kf.SetError("OpenPR", errors.New("the forge is down"))
		_, err := fx.approve(k.c.ID)
		require.ErrorIs(t, err, core.ErrFactoryUnavailable)
		assert.NotContains(t, err.Error(), "the forge is down", "the forge's words go to the log")
		assert.Equal(t, store.CurationReady, fx.h.curation(k.c.ID).Status)
		assert.Equal(t, "1", fx.kf.commits(fx.repo, branchOf(k.c)))
		assert.Equal(t, store.FlagOpen, fx.h.flag(k.f2.ID).Status, "nothing took effect")

		fx.kf.SetError("OpenPR", nil)
		got, err := fx.approve(k.c.ID)
		require.NoError(t, err)
		assert.Equal(t, store.CurationApproved, got.Status)
		assert.Len(t, fx.kf.callsOf("OpenPR"), 1)
		assert.Equal(t, "1", fx.kf.commits(fx.repo, branchOf(k.c)), "the branch is reused as it is")
		assert.Equal(t, branchOf(k.c), fx.kf.callsOf("OpenPR")[0].PR.Head)
	})

	t.Run("the proposal could not be stored", func(t *testing.T) {
		fx := newKnowledgeFixture(t, "", knowledgeFiles)
		k := fx.proposal()
		fx.h.engine.Store = &applyFailsOnce{Store: fx.h.store}
		_, err := fx.approve(k.c.ID)
		require.Error(t, err)
		assert.Equal(t, store.CurationReady, fx.h.curation(k.c.ID).Status)
		require.Len(t, fx.kf.callsOf("OpenPR"), 1)

		got, err := fx.approve(k.c.ID)
		require.NoError(t, err)
		assert.Equal(t, store.CurationApproved, got.Status)
		assert.Len(t, fx.kf.callsOf("OpenPR"), 1, "no second pull request")
		assert.Len(t, fx.kf.callsOf("CommitFiles"), 1, "nothing more is committed")
		opened, err := fx.kf.GetPR(context.Background(), fx.repo, got.PullRequest.Number)
		require.NoError(t, err)
		assert.Equal(t, branchOf(k.c), opened.Head)
	})

	t.Run("a smaller selection after a failure", func(t *testing.T) {
		fx := newKnowledgeFixture(t, "", knowledgeFiles)
		k := fx.proposal()
		fx.kf.SetError("OpenPR", errors.New("the forge is down"))
		_, err := fx.approve(k.c.ID)
		require.ErrorIs(t, err, core.ErrFactoryUnavailable)
		require.True(t, fx.kf.has(fx.repo, branchOf(k.c), ".factory/memory/extra.md"))

		fx.kf.SetError("OpenPR", nil)
		got, err := fx.approve(k.c.ID, "O1", "O2", "O3", "O4")
		require.NoError(t, err)
		assert.Equal(t, store.CurationApproved, got.Status)
		assert.Equal(t, "2", fx.kf.commits(fx.repo, branchOf(k.c)), "one more commit brings the branch to this selection")
		assert.False(t, fx.kf.has(fx.repo, branchOf(k.c), ".factory/memory/extra.md"), "the file not chosen is as it was")
		assert.Equal(t, strings.TrimSpace(deployFile), fx.kf.file(fx.repo, branchOf(k.c), ".factory/memory/deploy.md"))
		opened := fx.kf.callsOf("OpenPR")
		require.Len(t, opened, 1)
		pr, err := fx.kf.GetPR(context.Background(), fx.repo, opened[0].Number)
		require.NoError(t, err)
		assert.Contains(t, pr.Body, "O4")
		assert.NotContains(t, pr.Body, "O5")
		assert.NotContains(t, pr.Body, "extra.md")
	})
}

func TestKnowledgePRRefusedWhenAFileMoved(t *testing.T) {
	fx := newKnowledgeFixture(t, "", knowledgeFiles)
	k := fx.proposal()
	fx.kf.push(fx.repo, "main", "a person's edit", map[string]string{".factory/memory/old.md": "Deploys use make release.\n"})

	_, err := fx.approve(k.c.ID)
	require.ErrorIs(t, err, core.ErrFactoryConflict)
	assert.Contains(t, err.Error(), "old.md changed on the default branch since the proposal was written")
	assert.NotContains(t, err.Error(), "close")
	assert.Empty(t, fx.kf.head(fx.repo, branchOf(k.c)), "no branch")
	assert.Empty(t, fx.kf.callsOf("CommitFiles"))
	assert.Equal(t, store.CurationReady, fx.h.curation(k.c.ID).Status)

	// A commit to a file the chosen operations do not touch refuses
	// nothing.
	fx.kf.push(fx.repo, "main", "another edit", map[string]string{"README.md": "The adder, documented.\n"})
	got, err := fx.approve(k.c.ID, "O1", "O2")
	require.NoError(t, err)
	assert.Equal(t, store.CurationApproved, got.Status)
	assert.Equal(t, "Deploys use make release.", fx.kf.file(fx.repo, branchOf(k.c), ".factory/memory/old.md"))
}

func TestAnApprovedProposalBlocksTheNextPass(t *testing.T) {
	fx := newKnowledgeFixture(t, "", knowledgeFiles)
	h := fx.h
	k := fx.proposal()
	_, err := fx.approve(k.c.ID)
	require.NoError(t, err)
	h.repoFlag("flag_9", "Nothing says how releases are cut.", time.Now())

	assert.Equal(t, 0, h.tick(time.Now()), "the open pull request holds the scope")
	later := time.Now().Add(config.CurateSettings{}.ExpireOrDefault() + time.Hour)
	assert.Equal(t, 0, h.tick(later))
	assert.Equal(t, store.CurationApproved, h.curation(k.c.ID).Status, "an approved proposal does not expire")
}

// An approved proposal whose repository's forge is no longer configured
// is ended at the tick, with a reason: nothing can read or close its pull
// request, and it would hold the scope for good. Its operations that
// waited are declined with the reason as their note, which is not a
// person's no, so later passes may propose them again.
func TestAnApprovedProposalWhoseForgeLeftEnds(t *testing.T) {
	fx := newKnowledgeFixture(t, "", knowledgeFiles)
	h := fx.h
	k := fx.proposal()
	_, err := fx.approve(k.c.ID, "O1", "O2", "O3", "O4")
	require.NoError(t, err)
	delete(h.engine.Forges, "forgejo")

	_, err = h.engine.CurateTick(context.Background(), time.Now())
	require.NoError(t, err)
	done := h.curation(k.c.ID)
	require.Equal(t, store.CurationRejected, done.Status)
	why := "its repository's forge forgejo is no longer configured: nothing can read or close its pull request"
	assert.Equal(t, why, done.Reason)
	for _, id := range []string{"O1", "O2", "O3"} {
		op := operation(t, done, id)
		assert.Equal(t, store.OpDeclined, op.Decision, id)
		assert.Equal(t, why, op.Note, id)
	}
	assert.Equal(t, store.OpApplied, operation(t, done, "O4").Decision)
	assert.False(t, h.memory(k.m1.ID).Retired())
	rejected := audits(t, h, "knowledge.curate.reject")
	require.Len(t, rejected, 1)
	assert.Equal(t, store.ProposalAuthor, rejected[0].Actor)
	assert.Contains(t, string(rejected[0].Detail), why)
}

func TestALostWebhookIsCaughtAtTheTick(t *testing.T) {
	t.Run("merged", func(t *testing.T) {
		fx := newKnowledgeFixture(t, "", knowledgeFiles)
		k := fx.proposal()
		got, err := fx.approve(k.c.ID)
		require.NoError(t, err)
		fx.kf.merge(fx.repo, got.PullRequest.Number)
		_, err = fx.h.engine.CurateTick(context.Background(), time.Now())
		require.NoError(t, err)
		assert.Equal(t, store.CurationApplied, fx.h.curation(k.c.ID).Status)
		assert.Equal(t, store.SupersededGit+"deploy.md", fx.h.memory(k.m1.ID).SupersededBy)
	})
	t.Run("closed", func(t *testing.T) {
		fx := newKnowledgeFixture(t, "", knowledgeFiles)
		k := fx.proposal()
		got, err := fx.approve(k.c.ID)
		require.NoError(t, err)
		fx.kf.ClosePR(fx.repo, got.PullRequest.Number)
		_, err = fx.h.engine.CurateTick(context.Background(), time.Now())
		require.NoError(t, err)
		assert.Equal(t, store.CurationRejected, fx.h.curation(k.c.ID).Status)
		assert.False(t, fx.h.memory(k.m1.ID).Retired())
	})
}

func TestTheForgeDownLeavesTheProposalReady(t *testing.T) {
	fx := newKnowledgeFixture(t, "", knowledgeFiles)
	k := fx.proposal()
	fx.kf.ResetCalls()
	fx.kf.SetError("GetRepo", errors.New("the forge is down"))
	_, err := fx.approve(k.c.ID)
	require.ErrorIs(t, err, core.ErrFactoryUnavailable)
	assert.Equal(t, store.CurationReady, fx.h.curation(k.c.ID).Status)
	assert.Empty(t, fx.kf.callsOf("CreateBranch"))
	assert.Equal(t, store.FlagOpen, fx.h.flag(k.f2.ID).Status)
}

// In git mode the general knowledge block leaves sources/ out: a server's
// file is given with its tools, and only then. Without git mode the
// prompt is as it was.
func TestKnowledgeBlockLeavesSourceNotesOutInGitMode(t *testing.T) {
	fx := newKnowledgeFixture(t, "", knowledgeFiles)
	system := fx.know()
	assert.Contains(t, system, "## conventions.md\n\nWrap errors with %w.")
	assert.NotContains(t, system, "sources/linear.md")
	assert.NotContains(t, system, "The file says")

	fx.gitMode(false)
	system = fx.know()
	assert.Contains(t, system, "## conventions.md\n\nWrap errors with %w.")
	assert.Contains(t, system, "## sources/linear.md\n\nThe file says: project Adder, team ENG.")
	layer, err := fx.h.engine.Skills.ReadRepo(context.Background(), repoID)
	require.NoError(t, err)
	assert.Contains(t, system, "Repository knowledge (.factory/memory):\n\n"+strings.TrimSpace(layer.Knowledge)+"\n", "the prompt is as it was")
	assert.Equal(t, layer.Knowledge, skills.KnowledgeText(layer.MemoryFiles, ""))
}

// curateFileRecordings hand in a file, which a pass without git mode
// drops, and a dismissal of the first flag.
const curateFileRecordings = `
- purpose: curate
  turns:
    - tool_calls:
        - name: submit_curation
          input:
            summary: "Write the deploy file and dismiss the flag."
            operations:
              - { op: file, path: deploy.md, content: "Deploys go through ops/deploy.sh.\n", evidence: [F1] }
              - { op: dismiss, flag: F1, reason: "The README covers it.", evidence: [F1] }
`

// Without git mode a repository's pass is shown its files as context, and
// no operation changes them; the organization's pass has none.
func TestARowModePassIsShownItsMemoryFiles(t *testing.T) {
	fx := newKnowledgeFixture(t, curateFileRecordings, knowledgeFiles)
	fx.gitMode(false)
	h := fx.h
	now := time.Now()
	h.repoFlag("flag_1", "Nothing says how deploys work.", now.Add(-time.Hour))
	require.NoError(t, h.store.AddFlag(context.Background(), &store.Flag{ID: "flag_org", Scope: store.ScopeOrg, Kind: "missing",
		About: store.FlagAboutOther, What: "Nothing says who is on call.", RequestKind: store.KindMention, Engine: "kojo",
		CreatedAt: now.Add(-time.Hour)}))
	require.Equal(t, 2, h.tick(now))
	h.drain()

	var repoPrompt, orgPrompt string
	for _, req := range fx.mw.requests(core.CuratePurpose) {
		text := userText(req)
		if strings.Contains(text, "repository "+repoID) {
			repoPrompt = text
		} else {
			orgPrompt = text
		}
	}
	require.NotEmpty(t, repoPrompt)
	require.NotEmpty(t, orgPrompt)
	inside, _ := splitFence(t, repoPrompt, "memory-files")
	assert.Contains(t, inside, "conventions.md:")
	assert.Contains(t, inside, "Wrap errors with %w.")
	assert.Contains(t, inside, "sources/linear.md:")
	assert.NotContains(t, orgPrompt, "memory-files")
	assert.Equal(t, core.CurateSystem(false, false), fx.mw.requests(core.CuratePurpose)[0].System)

	repo := h.curations(curateScope)[0]
	assert.Equal(t, store.CurationReady, repo.Status)
	assert.False(t, repo.Git)
	assert.Empty(t, repo.BaseSHA)
	assert.Nil(t, repo.BaseFiles)
	require.Len(t, repo.Operations, 1)
	assert.Equal(t, store.OpDismiss, repo.Operations[0].Op)
	assert.Contains(t, repo.Note, "operation 1 (file): only a repository whose knowledge is in git writes files")
}

// curateGitRecordings is a pass in git mode: a file, a note (which is the
// file sources/linear.md), the retire of the memory folded into the file,
// and a merge, which git mode does not take.
const curateGitRecordings = `
- purpose: curate
  turns:
    - tool_calls:
        - name: submit_curation
          input:
            summary: "Fold the deploy memory into a file and file the note on linear."
            operations:
              - { op: file, path: deploy.md, content: "Deploys go through ops/deploy.sh.\n", evidence: [F1, M1] }
              - { op: note, server: linear, topic: linear, content: "Linear's project Adder holds our issues.", evidence: [N1] }
              - { op: retire, id: M1, path: deploy.md, reason: "Folded into deploy.md.", evidence: [M1] }
              - { op: merge, ids: [M1], content: "x", evidence: [M1] }
`

// A pass in git mode is shown the files, keeps them with the commit it
// read, and proposes files: a note is the file sources/<server>.md, and
// the repository's row note on that server is retired in its favour. The
// approval's pull request carries the note, and its merge retires the
// rows with the files' paths.
func TestAGitModePassProposesFiles(t *testing.T) {
	files := map[string]string{"README.md": "The adder.\n", ".factory/memory/conventions.md": "Wrap errors with %w.\n"}
	fx := newKnowledgeFixture(t, curateGitRecordings, files)
	h := fx.h
	ctx := context.Background()
	_, err := h.cfg.Put(ctx, store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
		"linear": {URL: "https://mcp.linear.test/mcp", Tools: []string{"get_issue"}}}}, "test", "")
	require.NoError(t, err)
	deploys := &store.Memory{Repo: repoID, Topic: "deploys", Content: "Deploys go through ops/deploy.sh.", Source: "operator:ana"}
	h.remember(deploys)
	row := addNote(t, h, repoID, "linear", repoNote)
	f1 := h.repoFlag("flag_1", "Nothing says how deploys work.", time.Now().Add(-time.Hour))
	require.Equal(t, 1, h.tick(time.Now()))
	h.drain()

	reqs := fx.mw.requests(core.CuratePurpose)
	require.Len(t, reqs, 1)
	assert.Equal(t, core.CurateSystem(true, false), reqs[0].System)
	inside, _ := splitFence(t, userText(reqs[0]), "memory-files")
	assert.Contains(t, inside, "Wrap errors with %w.")

	c := h.curations(curateScope)[0]
	require.Equal(t, store.CurationReady, c.Status, c.Note)
	assert.True(t, c.Git)
	assert.Equal(t, fx.kf.head(fx.repo, "main"), c.BaseSHA)
	assert.Equal(t, map[string]string{"conventions.md": "Wrap errors with %w.\n"}, c.BaseFiles)
	require.Len(t, c.Operations, 4, c.Note)
	file, note, folded, retire := c.Operations[0], c.Operations[1], c.Operations[2], c.Operations[3]
	assert.Equal(t, store.CurationOp{ID: "O1", Op: store.OpFile, Path: "deploy.md", Content: "Deploys go through ops/deploy.sh.\n",
		Evidence: []string{"F1", "M1"}}, file)
	assert.Equal(t, store.CurationOp{ID: "O2", Op: store.OpFile, Path: "sources/linear.md", Content: "Linear's project Adder holds our issues.\n",
		Server: "linear", Kind: store.MemorySource, Evidence: []string{"N1"}}, note)
	assert.Equal(t, store.OpRetire, folded.Op)
	assert.Equal(t, []string{row.ID}, folded.IDs)
	assert.Equal(t, "sources/linear.md", folded.Path)
	assert.Equal(t, "O3", folded.ID)
	assert.Equal(t, store.CurationOp{ID: "O4", Op: store.OpRetire, IDs: []string{deploys.ID}, Path: "deploy.md",
		Reason: "Folded into deploy.md.", Evidence: []string{"M1"}}, retire)
	assert.Contains(t, c.Note, "operation 4 (merge): a repository whose knowledge is in git changes it with file operations")

	got, err := fx.approve(c.ID)
	require.NoError(t, err)
	assert.Equal(t, "Linear's project Adder holds our issues.", fx.kf.file(fx.repo, branchOf(&c), ".factory/memory/sources/linear.md"))
	fx.kf.merge(fx.repo, got.PullRequest.Number)
	fx.closed(got.PullRequest.Number, true)
	assert.Equal(t, store.CurationApplied, h.curation(c.ID).Status)
	assert.Equal(t, store.SupersededGit+"sources/linear.md", h.memory(row.ID).SupersededBy)
	assert.Equal(t, store.SupersededGit+"deploy.md", h.memory(deploys.ID).SupersededBy)
	assert.Equal(t, store.FlagUsed, h.flag(f1.ID).Status)
	path, ok, err := h.engine.SourceNoteFile(ctx, repoID, "linear")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, ".factory/memory/sources/linear.md", path)
}

// The checks on file operations, one row per rule; dropped lines name the
// operation by its ID.
func TestCheckFiles(t *testing.T) {
	file := func(id, path, content string) store.CurationOp {
		return store.CurationOp{ID: id, Op: store.OpFile, Path: path, Content: content}
	}
	remove := func(id, path string) store.CurationOp {
		return store.CurationOp{ID: id, Op: store.OpRemoveFile, Path: path}
	}
	retire := func(id, path string) store.CurationOp {
		return store.CurationOp{ID: id, Op: store.OpRetire, IDs: []string{"mem_1"}, Path: path, Reason: "Folded."}
	}
	const badPath = "its path is not a file under .factory/memory: a clean relative path of letters, digits, '.', '_' and '-' that ends in .md"
	const (
		fileInPath  = "a file of .factory/memory or of another operation is in its path, so a forge cannot write it (removing that file in the same proposal does not make room)"
		isDirectory = "it names a directory of .factory/memory or of another operation, so a forge cannot write it (removing a file there in the same proposal does not make room)"
		otherCase   = "another file of .factory/memory or of another operation has the same name in another case"
	)
	base := map[string]string{"old.md": "Old.\n", "deploy/staging.md": "Staging.\n"}
	x := func(n int) string { return strings.Repeat("x", n) + "\n" }
	var eleven []store.CurationOp
	for i := range 11 {
		eleven = append(eleven, file(fmt.Sprintf("O%d", i+1), fmt.Sprintf("f%02d.md", i), "One.\n"))
	}
	for _, c := range []struct {
		name    string
		base    map[string]string
		ops     []store.CurationOp
		kept    []string
		dropped []string
	}{
		{name: "files that pass", base: base,
			ops:  []store.CurationOp{file("O1", "deploy/prod.md", "Prod.\n"), remove("O2", "old.md"), file("O3", "a_b-c.1.md", "x")},
			kept: []string{"O1", "O2", "O3"}},
		{name: "a path out of the directory", ops: []store.CurationOp{file("O1", "../x.md", "x")},
			dropped: []string{"O1: " + badPath}},
		{name: "an absolute path", ops: []store.CurationOp{file("O1", "/x.md", "x")}, dropped: []string{"O1: " + badPath}},
		{name: "an empty segment", ops: []store.CurationOp{file("O1", "a//b.md", "x")}, dropped: []string{"O1: " + badPath}},
		{name: "not markdown", ops: []store.CurationOp{file("O1", "notes.txt", "x")}, dropped: []string{"O1: " + badPath}},
		{name: "a hidden file", ops: []store.CurationOp{file("O1", ".hidden.md", "x")}, dropped: []string{"O1: " + badPath}},
		{name: "a space", ops: []store.CurationOp{file("O1", "my notes.md", "x")}, dropped: []string{"O1: " + badPath}},
		{name: "a file over 8 KiB", ops: []store.CurationOp{file("O1", "big.md", strings.Repeat("x", 8193)), file("O2", "ok.md", x(8191))},
			kept: []string{"O2"}, dropped: []string{"O1: its content is not 1 byte to 8 KiB"}},
		{name: "an empty file", ops: []store.CurationOp{file("O1", "empty.md", "")}, dropped: []string{"O1: its content is not 1 byte to 8 KiB"}},
		{name: "the 11th file", ops: eleven, kept: []string{"O1", "O2", "O3", "O4", "O5", "O6", "O7", "O8", "O9", "O10"},
			dropped: []string{"O11: a proposal changes at most 10 files"}},
		{name: "a removed file the directory does not have", base: base, ops: []store.CurationOp{remove("O1", "gone.md")},
			dropped: []string{"O1: it removes a file the directory does not have"}},
		{name: "two operations on one path", base: base,
			ops:  []store.CurationOp{file("O1", "old.md", "New.\n"), remove("O2", "old.md"), file("O3", "old.md", "Newer.\n")},
			kept: []string{"O1"}, dropped: []string{"O2: another operation of the proposal changes the same file",
				"O3: another operation of the proposal changes the same file"}},
		{name: "a file left as it is", base: base, ops: []store.CurationOp{file("O1", "old.md", "Old.\n")},
			dropped: []string{"O1: it leaves the file as it is"}},
		// 8182, 8181 and 8181 bytes of text under three headers of 9 bytes
		// and their line breaks: 24,577 bytes of knowledge, one over, from
		// 24,547 bytes of files.
		{name: "a directory one byte over the knowledge", ops: []store.CurationOp{file("O1", "a.md", x(8182)), file("O2", "b.md", x(8181)),
			file("O3", "c.md", x(8181))}, kept: []string{"O1", "O2"},
			dropped: []string{"O3: the directory would pass the 24 KiB of knowledge a session is given"}},
		{name: "a directory that just fits", ops: []store.CurationOp{file("O1", "a.md", x(8182)), file("O2", "b.md", x(8181)),
			file("O3", "c.md", x(8180))}, kept: []string{"O1", "O2", "O3"}},
		// A forge cannot hold a file and a directory of one name, nor
		// two names that differ only in case on a checkout that does not
		// tell them apart; removing the file in the way in the same
		// proposal does not make room.
		{name: "a file of the directory in its path", base: base, ops: []store.CurationOp{file("O1", "old.md/x.md", "X.\n")},
			dropped: []string{"O1: " + fileInPath}},
		{name: "a file removed in the same proposal in its path", base: base,
			ops:  []store.CurationOp{remove("O1", "old.md"), file("O2", "old.md/x.md", "X.\n")},
			kept: []string{"O1"}, dropped: []string{"O2: " + fileInPath}},
		{name: "another operation's file in its path", ops: []store.CurationOp{file("O1", "n.md", "N.\n"), file("O2", "n.md/x.md", "X.\n")},
			kept: []string{"O1"}, dropped: []string{"O2: " + fileInPath}},
		{name: "a directory of the directory", base: map[string]string{"notes.md/a.md": "A.\n"},
			ops: []store.CurationOp{file("O1", "notes.md", "N.\n")}, dropped: []string{"O1: " + isDirectory}},
		{name: "another operation's directory", ops: []store.CurationOp{file("O1", "n.md/x.md", "X.\n"), file("O2", "n.md", "N.\n")},
			kept: []string{"O1"}, dropped: []string{"O2: " + isDirectory}},
		{name: "a file of the directory in another case", base: base,
			ops:  []store.CurationOp{file("O1", "Old.md", "New.\n"), file("O2", "DEPLOY/staging.md", "S.\n"), file("O3", "old.md", "Newer.\n")},
			kept: []string{"O3"}, dropped: []string{"O1: " + otherCase, "O2: " + otherCase}},
		{name: "another operation's file in another case", ops: []store.CurationOp{file("O1", "a.md", "A.\n"), file("O2", "A.md", "B.\n")},
			kept: []string{"O1"}, dropped: []string{"O2: " + otherCase}},
		{name: "a retire names a file of the directory after the proposal", base: base,
			ops:  []store.CurationOp{file("O1", "new.md", "New.\n"), retire("O2", "new.md"), retire("O3", "deploy/staging.md"), remove("O4", "old.md"), retire("O5", "old.md"), retire("O6", "nowhere.md"), retire("O7", "../x.md"), retire("O8", "")},
			kept: []string{"O1", "O2", "O3", "O4", "O8"},
			dropped: []string{"O5: its path names no file the directory has after the proposal",
				"O6: its path names no file the directory has after the proposal", "O7: " + badPath}},
	} {
		t.Run(c.name, func(t *testing.T) {
			kept, dropped := core.CheckFiles(c.base, c.ops)
			var ids []string
			for _, op := range kept {
				ids = append(ids, op.ID)
			}
			assert.Equal(t, c.kept, ids)
			assert.Equal(t, c.dropped, dropped)
		})
	}

	// The limit is the knowledge's text, headers included: one byte over,
	// from files whose bytes alone are under it.
	files := map[string]string{"a.md": x(8182), "b.md": x(8181), "c.md": x(8181)}
	text, bytes := 0, 0
	for p, s := range files {
		text += len("## " + p + "\n\n" + strings.TrimSpace(s) + "\n\n")
		bytes += len(s)
	}
	assert.Equal(t, skills.MaxKnowledge+1, text)
	assert.Greater(t, len(skills.KnowledgeText(files, "")), skills.MaxKnowledge)
	assert.Less(t, bytes, skills.MaxKnowledge)
}
