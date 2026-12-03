package core_test

import (
	"context"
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
	"github.com/xavidop/kojo/internal/surfaces/chat"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// frozen is the time of the store and the engine in a test: it moves only
// when the test moves it.
type frozen struct {
	mu sync.Mutex
	t  time.Time
}

func (c *frozen) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *frozen) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

// freeze stops the clocks of the harness's store and engine at a whole
// second and returns that time.
func freeze(h *harness) (*frozen, time.Time) {
	t0 := time.Now().UTC().Truncate(time.Second)
	c := &frozen{t: t0}
	h.store.SetClock(c.now)
	h.engine.SetClock(c.now)
	return c, t0
}

var (
	anaThread  = chat.Thread{Surface: "slack", Channel: "C1"}
	anaMessage = chat.MessageRef{Thread: chat.Thread{Surface: "slack", Channel: "C1", ThreadID: "100.1"}, MessageID: "m-approval"}
)

// chatHarness is the adder repository with a chat surface, under policy,
// where ana is an operator.
func chatHarness(t *testing.T, policy config.MergePolicy, entry config.RepoEntry) (*harness, *localForge, forge.Repo, *fakeChat) {
	t.Helper()
	f, repo := newForge(t)
	slack := &fakeChat{}
	h := newHarness(t, flowRecordings, map[string]forge.Forge{"forgejo": f}, map[string]chat.Adapter{"slack": slack})
	enableRepo(t, h, entry)
	ctx := context.Background()
	_, err := h.cfg.Put(ctx, store.ScopeOrg, config.ObjMergePolicy, policy, "test", "")
	require.NoError(t, err)
	_, err = h.cfg.Put(ctx, store.ScopeOrg, config.ObjRBAC, config.RBAC{Users: map[string][]string{"ana@acme.test": {config.RoleOperator}}}, "test", "")
	require.NoError(t, err)
	return h, f, repo, slack
}

// askInChat is ana asking for the fix in Slack; it runs the session to its
// first stop.
func askInChat(t *testing.T, h *harness) *store.Session {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, h.engine.OnMessage(ctx, chat.Incoming{Thread: anaThread, MessageID: "100.1", UserID: "U1", UserName: "Ana",
		UserEmail: "ana@acme.test", Text: "the adder returns the wrong sum, please fix it"}))
	h.drain()
	list, err := h.store.ListSessions(ctx, store.SessionFilter{})
	require.NoError(t, err)
	require.Len(t, list, 1)
	return h.session(list[0].ID)
}

func anaClicks(t *testing.T, h *harness, approvalID, value string) {
	t.Helper()
	require.NoError(t, h.engine.OnAction(context.Background(), chat.Action{ApprovalID: approvalID, Value: value, UserID: "U1", UserName: "Ana",
		UserEmail: "ana@acme.test", Message: anaMessage}))
}

func lastPost(c *fakeChat) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.posts) == 0 {
		return ""
	}
	return c.posts[len(c.posts)-1]
}

func at(t time.Time) string { return t.UTC().Format("15:04 UTC on Jan 2") }

// Nobody answers "Open a pull request?": at the deadline the change is
// published as draft_only would publish it, and a click that comes later
// changes nothing.
func TestAnUnansweredQuestionPublishesADraft(t *testing.T) {
	h, f, _, slack := chatHarness(t, config.MergePolicy{Mode: config.MergeAsk, ApprovalTimeout: config.Duration(time.Hour)}, config.RepoEntry{})
	clock, t0 := freeze(h)
	ctx := context.Background()
	deadline := t0.Add(time.Hour)

	ses := askInChat(t, h)
	require.Equal(t, store.SessionWaiting, ses.Status, ses.Error)
	require.Len(t, slack.approvals, 1)
	assert.Contains(t, slack.approvals[0].Text, "Without an answer by "+at(deadline)+", it is opened as a draft pull request.")
	ap, err := h.store.GetApproval(ctx, slack.approvals[0].ID)
	require.NoError(t, err)
	assert.True(t, deadline.Equal(ap.Deadline), "deadline %s", ap.Deadline)
	assert.True(t, deadline.Equal(ses.RunAfter), "the session wakes at the deadline: %s", ses.RunAfter)
	asked := auditOf(t, h, ses.ID, "approval.ask")
	require.Len(t, asked, 1)
	assert.Contains(t, string(asked[0].Detail), `"deadline"`)

	// A minute before the deadline nothing is due.
	clock.set(deadline.Add(-time.Minute))
	ran, err := h.engine.RunOne(ctx)
	require.NoError(t, err)
	assert.False(t, ran)

	clock.set(deadline)
	h.drain()
	done := h.session(ses.ID)
	require.Equal(t, store.SessionSucceeded, done.Status, done.Error)
	assert.Equal(t, "draft_pr_opened", done.Result.Outcome)
	assert.Equal(t, "expired", done.Result.Approval)
	prs := calls(f, "OpenPR")
	require.Len(t, prs, 1)
	assert.True(t, prs[0].PR.Draft, "published the way draft_only would")
	assert.Contains(t, prs[0].PR.Body, "no one answered the question in chat within 1h, so it is published as a draft")
	assert.Equal(t, []string{"No answer by " + at(deadline)}, slack.resolved, "the buttons go")
	assert.Contains(t, lastPost(slack), "No one answered within 1h, so the change was opened as a draft pull request.")
	assert.Contains(t, lastPost(slack), "Draft pull request: "+done.Result.PRURL)
	expired := auditOf(t, h, ses.ID, "approval.expire")
	require.Len(t, expired, 1)
	assert.Equal(t, "kojo", expired[0].Actor)
	assert.Empty(t, done.Sandboxes)

	// Ana clicks Approve after all: nothing changes, and she is told.
	anaClicks(t, h, ap.ID, "approve")
	h.drain()
	assert.Len(t, calls(f, "OpenPR"), 1)
	assert.Equal(t, "Too late, Ana: this question closed at "+at(deadline)+
		" without an answer, and the change is published as a draft pull request instead. The click changed nothing.", lastPost(slack))
	late := auditOf(t, h, ses.ID, "approval.late")
	require.Len(t, late, 1)
	assert.Equal(t, "ana@acme.test", late[0].Actor)
	assert.Empty(t, auditOf(t, h, ses.ID, "approval.decide"))
	ap, err = h.store.GetApproval(ctx, ap.ID)
	require.NoError(t, err)
	assert.Equal(t, "expired", ap.Status)
	assert.Equal(t, "kojo", ap.DecidedBy)
	assert.Equal(t, store.SessionSucceeded, h.session(ses.ID).Status)
}

// A click after the deadline that comes before any worker looked at the
// session closes the question itself: it does not approve.
func TestAClickAfterTheDeadlineDoesNotApprove(t *testing.T) {
	h, f, _, slack := chatHarness(t, config.MergePolicy{Mode: config.MergeAsk, ApprovalTimeout: config.Duration(time.Hour)}, config.RepoEntry{})
	clock, t0 := freeze(h)
	ses := askInChat(t, h)
	require.Equal(t, store.SessionWaiting, ses.Status, ses.Error)

	clock.set(t0.Add(time.Hour + time.Second))
	anaClicks(t, h, slack.approvals[0].ID, "approve")
	assert.Contains(t, lastPost(slack), "Too late, Ana")
	assert.Equal(t, []string{"No answer by " + at(t0.Add(time.Hour))}, slack.resolved)
	assert.Equal(t, store.SessionQueued, h.session(ses.ID).Status, "the session is due at once")
	assert.Empty(t, calls(f, "OpenPR"))

	h.drain()
	done := h.session(ses.ID)
	require.Equal(t, store.SessionSucceeded, done.Status, done.Error)
	assert.Equal(t, "expired", done.Result.Approval)
	prs := calls(f, "OpenPR")
	require.Len(t, prs, 1)
	assert.True(t, prs[0].PR.Draft)
	assert.Len(t, auditOf(t, h, ses.ID, "approval.expire"), 1)
	assert.Len(t, slack.resolved, 1, "the buttons are replaced once")
}

// The change waits in the session's sandbox, so the question closes before
// the sandbox expires, whatever approval_timeout says. When the sandbox
// leaves too little time, nobody is asked.
func TestTheQuestionClosesBeforeTheSandboxExpires(t *testing.T) {
	t.Run("capped", func(t *testing.T) {
		h, f, _, slack := chatHarness(t, config.MergePolicy{Mode: config.MergeAsk}, config.RepoEntry{})
		h.engine.SandboxTTL = time.Hour
		clock, t0 := freeze(h)
		ctx := context.Background()
		deadline := t0.Add(time.Hour - core.SandboxMargin)

		ses := askInChat(t, h)
		require.Equal(t, store.SessionWaiting, ses.Status, ses.Error)
		require.Len(t, slack.approvals, 1)
		ap, err := h.store.GetApproval(ctx, slack.approvals[0].ID)
		require.NoError(t, err)
		assert.True(t, deadline.Equal(ap.Deadline), "the default 2h is cut to the sandbox's hour minus the margin: %s", ap.Deadline)
		assert.Contains(t, ap.Text, "Without an answer by "+at(deadline))

		clock.set(deadline)
		h.drain()
		done := h.session(ses.ID)
		require.Equal(t, store.SessionSucceeded, done.Status, done.Error)
		assert.Equal(t, "expired", done.Result.Approval)
		prs := calls(f, "OpenPR")
		require.Len(t, prs, 1)
		assert.True(t, prs[0].PR.Draft)
		assert.Contains(t, lastPost(slack), "No one answered within 30m")
	})

	t.Run("no time to ask", func(t *testing.T) {
		h, f, _, slack := chatHarness(t, config.MergePolicy{Mode: config.MergeAsk}, config.RepoEntry{})
		h.engine.SandboxTTL = 35 * time.Minute
		freeze(h)

		ses := askInChat(t, h)
		require.Equal(t, store.SessionSucceeded, ses.Status, ses.Error)
		assert.Empty(t, slack.approvals, "a question that could stay open 5 minutes is not asked")
		assert.Equal(t, "draft_pr_opened", ses.Result.Outcome)
		prs := calls(f, "OpenPR")
		require.Len(t, prs, 1)
		assert.True(t, prs[0].PR.Draft)
		decided := auditOf(t, h, ses.ID, "merge.decide")
		require.Len(t, decided, 1)
		assert.Contains(t, string(decided[0].Detail), "the session's sandbox expires before an answer could come")
	})
}

// kōjō restarts while a session waits. The deadline is in the database, so
// the new replicas act on it, and only one of them does.
func TestADeadlineHoldsAcrossARestart(t *testing.T) {
	h, f, _, slack := chatHarness(t, config.MergePolicy{Mode: config.MergeAsk, ApprovalTimeout: config.Duration(time.Hour)}, config.RepoEntry{})
	clock, t0 := freeze(h)
	ctx := context.Background()
	ses := askInChat(t, h)
	require.Equal(t, store.SessionWaiting, ses.Status, ses.Error)

	// Two replicas start over the same database, sandboxes and chat.
	replica := func() *core.Engine {
		e := &core.Engine{Store: h.store, Config: h.cfg, Skills: h.engine.Skills, Models: h.engine.Models, Driver: h.driver,
			Forges: h.engine.Forges, Chats: h.engine.Chats, DefaultImage: h.engine.DefaultImage, PublicURL: h.engine.PublicURL, Log: h.engine.Log}
		e.SetClock(clock.now)
		return e
	}
	replicas := []*core.Engine{replica(), replica()}
	ran, err := replicas[0].RunOne(ctx)
	require.NoError(t, err)
	assert.False(t, ran, "nothing is due before the deadline")

	clock.set(t0.Add(time.Hour))
	var wg sync.WaitGroup
	var runs atomic.Int32
	for _, e := range replicas {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ran, err := e.RunOne(ctx)
			assert.NoError(t, err)
			if ran {
				runs.Add(1)
			}
		}()
	}
	wg.Wait()
	assert.Equal(t, int32(1), runs.Load(), "one replica acts on the deadline")

	done := h.session(ses.ID)
	require.Equal(t, store.SessionSucceeded, done.Status, done.Error)
	assert.Equal(t, "expired", done.Result.Approval)
	prs := calls(f, "OpenPR")
	require.Len(t, prs, 1)
	assert.True(t, prs[0].PR.Draft)
	assert.Len(t, auditOf(t, h, ses.ID, "approval.expire"), 1)
	assert.Len(t, slack.resolved, 1)
}

// A merge question nobody answers leaves the pull request open. The
// sandbox goes before the wait, since nothing after it needs the sandbox.
func TestAnUnansweredMergeQuestionLeavesThePullRequestOpen(t *testing.T) {
	h, f, repo, slack := chatHarness(t, config.MergePolicy{Mode: config.MergeAuto, ApprovalTimeout: config.Duration(3 * time.Hour)},
		config.RepoEntry{AllowAutoMerge: true})
	f.SetProtection(repo, "main", forge.Protection{Protected: true, RequiredChecks: []string{"ci"}})
	clock, t0 := freeze(h)

	ses := askInChat(t, h)
	require.Equal(t, store.SessionWaiting, ses.Status, ses.Error)
	require.Len(t, slack.approvals, 1)
	assert.Equal(t, "Merge this pull request?", slack.approvals[0].Title)
	assert.Contains(t, slack.approvals[0].Text, "Without an answer by "+at(t0.Add(3*time.Hour))+", it is not merged and stays open for review.")
	prs := calls(f, "OpenPR")
	require.Len(t, prs, 1)
	assert.False(t, prs[0].PR.Draft)
	assert.Empty(t, ses.Sandboxes, "the sandbox is destroyed before the wait")
	assert.NotEmpty(t, auditOf(t, h, ses.ID, "sandbox.destroy"))

	clock.set(t0.Add(3 * time.Hour))
	h.drain()
	done := h.session(ses.ID)
	require.Equal(t, store.SessionSucceeded, done.Status, done.Error)
	assert.Equal(t, "pr_opened", done.Result.Outcome)
	assert.Equal(t, "expired", done.Result.Approval)
	assert.Empty(t, calls(f, "MergePR"))
	assert.Equal(t, "No one answered within 3h whether to merge "+done.Result.PRURL+", so it was not merged. It stays open for review.", lastPost(slack))
}

// A change across linked repositories waits on one question; without an
// answer, every pull request of it is opened as a draft.
func TestAnUnansweredQuestionAcrossRepositoriesOpensDrafts(t *testing.T) {
	lf := newLinkedFixture(t)
	slack := &fakeChat{}
	h := newHarness(t, spanRecordings, map[string]forge.Forge{"forgejo": lf.f}, map[string]chat.Adapter{"slack": slack})
	h.putSkill("change", map[string]string{"SKILL.md": changeSkill, "goals.yaml": spanGoals})
	putRepos(t, h, map[string]config.RepoEntry{apiID: {Enabled: true, Linked: []string{webID}}, webID: {Enabled: true}})
	ctx := context.Background()
	_, err := h.cfg.Put(ctx, store.ScopeOrg, config.ObjMergePolicy, config.MergePolicy{Mode: config.MergeAsk, ApprovalTimeout: config.Duration(time.Hour)}, "test", "")
	require.NoError(t, err)
	clock, t0 := freeze(h)

	ses, err := h.engine.Submit(ctx, store.Request{Surface: "slack", Kind: store.KindChat, Repo: apiID, Skill: "change",
		Text: "list new items in the API and on the page", Actor: store.Actor{ID: "ana@acme.test", Trusted: true},
		Thread: &store.ThreadRef{Surface: "slack", Channel: "C1", ThreadID: "100.1"}})
	require.NoError(t, err)
	h.drain()
	waiting := h.session(ses.ID)
	require.Equal(t, store.SessionWaiting, waiting.Status, waiting.Error)
	require.Len(t, slack.approvals, 1)
	assert.Equal(t, "Open pull requests in 2 repositories?", slack.approvals[0].Title)
	assert.Contains(t, slack.approvals[0].Text, "Without an answer by "+at(t0.Add(time.Hour)))
	assert.Empty(t, calls2(lf.f, "OpenPR"))

	clock.set(t0.Add(time.Hour))
	h.drain()
	done := h.session(ses.ID)
	require.Equal(t, store.SessionSucceeded, done.Status, done.Error)
	assert.Equal(t, "draft_pr_opened", done.Result.Outcome)
	assert.Equal(t, "expired", done.Result.Approval)
	require.Len(t, done.Result.PullRequests, 2)
	for _, p := range done.Result.PullRequests {
		assert.True(t, p.Draft, p.Repo)
	}
	for _, r := range []forge.Repo{lf.api, lf.web} {
		opened := forgeCalls(lf.f, "OpenPR", r)
		require.Len(t, opened, 1, r.Path)
		assert.True(t, opened[0].PR.Draft, r.Path)
	}
	assert.Contains(t, lastPost(slack), "No one answered within 1h")
	assert.Contains(t, lastPost(slack), "Draft pull requests:")
	assert.True(t, strings.Contains(lastPost(slack), apiID) && strings.Contains(lastPost(slack), webID))
}
