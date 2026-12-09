package core_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/models"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/chat"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// planRecordings add the planner to the adder's flow: it reads add.sh and
// hands in a plan; asked for a revision, it hands in another.
const planRecordings = flowRecordings + `
- purpose: plan:fix-add
  turns:
    - tool_calls:
        - { name: read_file, input: { path: add.sh } }
    - tool_calls:
        - name: submit_plan
          input:
            approach: "add.sh subtracts its second argument instead of adding it. Change the operator to +."
            files: [add.sh]
            risks: ["A caller that relied on the subtraction would break."]
            tests: ["Run sh test.sh."]
            not_doing: ["No new options or files."]
- purpose: plan:fix-add
  match: "Your previous plan"
  turns:
    - tool_calls:
        - name: submit_plan
          input:
            approach: "Change the operator to + and leave the shebang line as it is."
            files: [add.sh]
            risks: []
            tests: ["Run sh test.sh."]
            not_doing: ["The shebang line stays."]
`

// planForge is the adder repository with one issue, for mentions.
type planForge struct {
	t     *testing.T
	h     *harness
	f     *localForge
	repo  forge.Repo
	issue int
}

func newPlanForge(t *testing.T, labels ...string) *planForge {
	t.Helper()
	f, repo := newForge(t)
	issue := f.AddIssue(repo, forge.Issue{Title: "add returns the wrong sum", Body: "2 + 3 gives -1", Author: "ana", Labels: labels})
	h := newHarness(t, planRecordings, map[string]forge.Forge{"forgejo": f}, nil)
	enableRepo(t, h, config.RepoEntry{})
	return &planForge{t: t, h: h, f: f, repo: repo, issue: issue}
}

func (p *planForge) mention(actor, text, delivery string) error {
	return p.h.engine.HandleForgeEvent(context.Background(), p.f, &forge.Event{Kind: forge.EventMention, Repo: p.repo, Actor: actor,
		Number: p.issue, Title: "add returns the wrong sum", Text: text, DeliveryID: delivery, CommentID: delivery})
}

// planChat is chatHarness with the planner's recordings: the adder
// repository and Slack, where ana is an operator.
func planChat(t *testing.T, policy config.MergePolicy) (*harness, *localForge, *fakeChat) {
	t.Helper()
	f, _ := newForge(t)
	slack := &fakeChat{}
	h := newHarness(t, planRecordings, map[string]forge.Forge{"forgejo": f}, map[string]chat.Adapter{"slack": slack})
	enableRepo(t, h, config.RepoEntry{})
	ctx := context.Background()
	_, err := h.cfg.Put(ctx, store.ScopeOrg, config.ObjMergePolicy, policy, "test", "")
	require.NoError(t, err)
	_, err = h.cfg.Put(ctx, store.ScopeOrg, config.ObjRBAC, config.RBAC{Users: map[string][]string{"ana@acme.test": {config.RoleOperator}}}, "test", "")
	require.NoError(t, err)
	return h, f, slack
}

func planSettings(t *testing.T, h *harness, s config.PlanSettings) {
	t.Helper()
	_, err := h.cfg.Put(context.Background(), store.ScopeOrg, config.ObjPlan, s, "test", "")
	require.NoError(t, err)
}

func toolNames(req models.Request) []string {
	var out []string
	for _, d := range req.Tools {
		out = append(out, d.Name)
	}
	return out
}

func commentsWith(f *localForge, text string) []string {
	var out []string
	for _, c := range calls(f, "Comment") {
		if strings.Contains(c.Text, text) {
			out = append(out, c.Text)
		}
	}
	return out
}

// The issue has the label kojo:plan: the session writes a plan, posts it
// on the issue and waits, holding no sandbox. A maintainer's "@kojo go"
// starts the work, which follows the plan, and the pull request carries it.
func TestPlanThenGoThenPullRequest(t *testing.T) {
	p := newPlanForge(t, "kojo:plan")
	h, f := p.h, p.f
	gw := watch(h)

	require.NoError(t, p.mention("ana", "@kojo-bot fix this", "d-1"))
	h.drain()
	ses := onlySession(t, h)
	require.Equal(t, store.SessionWaiting, ses.Status, ses.Error)
	plan := ses.Result.Plan
	require.NotNil(t, plan)
	assert.Equal(t, store.PlanPending, plan.Status)
	assert.Equal(t, "fix-add", plan.Skill)
	assert.Equal(t, "the issue has the label kojo:plan", plan.Why)
	assert.Contains(t, plan.Approach, "Change the operator to +")
	assert.Equal(t, []string{"add.sh"}, plan.Files)
	assert.Equal(t, []string{"Run sh test.sh."}, plan.Tests)
	assert.Equal(t, 3, plan.MaxRevisions)
	assert.Greater(t, plan.CostUSD, 0.0, "the plan's model calls are part of the session's cost")
	assert.LessOrEqual(t, plan.CostUSD, ses.CostUSD)
	assert.Empty(t, ses.Result.Outcome, "the session is not over")

	// Nothing changed and nothing waits in a sandbox.
	assert.Empty(t, gw.requests("subagent:fix-add"))
	assert.Empty(t, calls(f, "OpenPR"))
	assert.Empty(t, ses.Sandboxes, "the sandbox the plan was read in is released while the session waits")
	planReqs := gw.requests("plan:fix-add")
	require.Len(t, planReqs, 2, "one read, then the plan")
	assert.ElementsMatch(t, []string{"read_file", "list_files", "search", "memory_search", "get_issue", "flag_knowledge", "submit_plan"}, toolNames(planReqs[0]),
		"the planner only reads")
	assert.Contains(t, userText(planReqs[0]), "<request-", "the request reaches the planner inside the fence")

	posted := commentsWith(f, "kōjō wrote a plan before changing any code")
	require.Len(t, posted, 1)
	assert.Contains(t, posted[0], "because the issue has the label kojo:plan")
	assert.Contains(t, posted[0], "- `add.sh`")
	assert.Contains(t, posted[0], "mention kōjō in a comment that says only `go`")
	assert.Contains(t, posted[0], "(3 left)")
	assert.Contains(t, posted[0], "nothing is changed and the session ends")
	assert.Len(t, auditOf(t, h, ses.ID, "plan.ask"), 1)

	// The go-ahead.
	require.NoError(t, p.mention("ana", "@kojo-bot go", "d-2"))
	h.drain()
	done := h.session(ses.ID)
	require.Equal(t, store.SessionSucceeded, done.Status, done.Error)
	assert.Equal(t, "draft_pr_opened", done.Result.Outcome)
	require.NotNil(t, done.Result.Plan, "the plan stays in the result")
	assert.Equal(t, store.PlanApproved, done.Result.Plan.Status)
	assert.Equal(t, "ana", done.Result.Plan.DecidedBy)
	assert.Len(t, commentsWith(f, "ana approved the plan, so the work starts now."), 1)
	assert.Empty(t, messagesOf(t, h, ses.ID), "go is a command, not a message")
	assert.Greater(t, done.CostUSD, done.Result.Plan.CostUSD)

	// The work follows the plan.
	sub := gw.requests("subagent:fix-add")
	require.NotEmpty(t, sub)
	assert.Contains(t, userText(sub[0]), "<approved-plan-")
	assert.Contains(t, userText(sub[0]), "Change the operator to +")

	// The pull request carries the plan.
	prs := calls(f, "OpenPR")
	require.Len(t, prs, 1)
	assert.Contains(t, prs[0].PR.Body, "## Plan")
	assert.Contains(t, prs[0].PR.Body, "Approved by ana before any code changed.")
	assert.Contains(t, prs[0].PR.Body, "Change the operator to +")
	decided := auditOf(t, h, ses.ID, "plan.decide")
	require.Len(t, decided, 1)
	assert.Equal(t, "ana", decided[0].Actor)
	assert.Len(t, stepsOfKind(h, ses.ID, store.StepPlan), 1)
}

// settings/plan names the skill. A maintainer's reply asks for a revised
// plan, which answers it; the revision goes to the work too, and go then
// starts it. A redelivered webhook revises nothing.
func TestPlanReviseThenGo(t *testing.T) {
	p := newPlanForge(t)
	h, f := p.h, p.f
	planSettings(t, h, config.PlanSettings{Mode: config.PlanSkills, Skills: []string{"fix-add"}, MaxRevisions: 2})
	gw := watch(h)

	require.NoError(t, p.mention("ana", "@kojo-bot fix this", "d-1"))
	h.drain()
	ses := onlySession(t, h)
	require.Equal(t, store.SessionWaiting, ses.Status, ses.Error)
	assert.Equal(t, "settings/plan asks for a plan before fix-add", ses.Result.Plan.Why)

	require.NoError(t, p.mention("ana", "@kojo-bot keep the shebang line as it is", "d-2"))
	acks := commentsWith(f, "it writes a revised plan (revision 1 of at most 2)")
	require.Len(t, acks, 1)
	h.drain()

	ses = h.session(ses.ID)
	require.Equal(t, store.SessionWaiting, ses.Status, ses.Error)
	plan := ses.Result.Plan
	require.NotNil(t, plan)
	assert.Equal(t, 1, plan.Revision)
	assert.Equal(t, store.PlanPending, plan.Status)
	assert.Contains(t, plan.Approach, "leave the shebang line as it is")
	revised := commentsWith(f, "Revised plan (revision 1 of at most 2)")
	require.Len(t, revised, 1)
	assert.Contains(t, revised[0], "(1 left)")

	planReqs := gw.requests("plan:fix-add")
	require.Len(t, planReqs, 3)
	asked := userText(planReqs[2])
	assert.Contains(t, asked, "Your previous plan")
	assert.Contains(t, asked, "<message-")
	assert.Equal(t, 1, strings.Count(asked, "keep the shebang line as it is"))
	for _, r := range planReqs {
		assert.NotContains(t, r.System, "keep the shebang line", "a message is never part of the instructions")
	}
	msgs := messagesOf(t, h, ses.ID)
	require.Len(t, msgs, 1)
	assert.Equal(t, store.MessageDelivered, msgs[0].Status)
	assert.Equal(t, "planner", msgs[0].DeliveredTo)

	// The same webhook delivered again asks for nothing more.
	err := p.mention("ana", "@kojo-bot keep the shebang line as it is", "d-2")
	require.ErrorIs(t, err, core.ErrRejected)
	h.drain()
	assert.Len(t, gw.requests("plan:fix-add"), 3)

	require.NoError(t, p.mention("ana", "@kojo-bot GO!", "d-3"))
	h.drain()
	done := h.session(ses.ID)
	require.Equal(t, store.SessionSucceeded, done.Status, done.Error)
	assert.Equal(t, store.PlanApproved, done.Result.Plan.Status)
	assert.Equal(t, 1, done.Result.Plan.Revision)
	sub := gw.requests("subagent:fix-add")
	require.NotEmpty(t, sub)
	assert.Contains(t, userText(sub[0]), "keep the shebang line as it is", "what the plan answered is guidance for the work")
	assert.Contains(t, userText(sub[0]), "the planner already read it")
	prs := calls(f, "OpenPR")
	require.Len(t, prs, 1)
	assert.Contains(t, prs[0].PR.Body, "after 1 revision(s)")
}

// The revisions run out: one more request declines the plan, in kōjō's
// name, and nothing changes.
func TestPlanRevisionsRunOut(t *testing.T) {
	p := newPlanForge(t, "kojo:plan")
	h, f := p.h, p.f
	planSettings(t, h, config.PlanSettings{Mode: config.PlanOff, MaxRevisions: 1})
	gw := watch(h)

	require.NoError(t, p.mention("ana", "@kojo-bot fix this", "d-1"))
	h.drain()
	require.NoError(t, p.mention("ana", "@kojo-bot keep the shebang", "d-2"))
	h.drain()
	ses := onlySession(t, h)
	require.Equal(t, store.SessionWaiting, ses.Status, ses.Error)
	require.Equal(t, 1, ses.Result.Plan.Revision)
	assert.Contains(t, commentsWith(f, "Revised plan")[0], "Any other comment that mentions kōjō declines the plan")

	require.NoError(t, p.mention("ana", "@kojo-bot and use bash", "d-3"))
	h.drain()
	done := h.session(ses.ID)
	require.Equal(t, store.SessionSucceeded, done.Status, done.Error)
	assert.Equal(t, "plan_declined", done.Result.Outcome)
	assert.Equal(t, store.PlanDeclined, done.Result.Plan.Status)
	assert.Equal(t, "kojo", done.Result.Plan.DecidedBy)
	assert.Contains(t, done.Result.Plan.Reason, "revised 1 time(s)")
	assert.Len(t, commentsWith(f, "so it is declined and nothing was changed"), 1)
	assert.Empty(t, gw.requests("subagent:fix-add"))
	assert.Empty(t, calls(f, "OpenPR"))

	// A go after that is answered, and is no request of its own.
	require.NoError(t, p.mention("ana", "@kojo-bot go", "d-4"))
	assert.Len(t, commentsWith(f, "no longer waits for a go-ahead: its plan was declined"), 1)
	h.drain()
	assert.Len(t, allSessions(t, h), 1)
}

// A request from the API asks for a plan: nothing is posted anywhere, the
// plan is in the result, and an operator declines it through the API. The
// session ends having changed nothing.
func TestPlanDeclinedThroughTheAPI(t *testing.T) {
	f, _ := newForge(t)
	h := newHarness(t, planRecordings, map[string]forge.Forge{"forgejo": f}, nil)
	enableRepo(t, h, config.RepoEntry{})
	gw := watch(h)
	ctx := context.Background()

	ses, err := h.engine.Submit(ctx, store.Request{Surface: "cli", Kind: store.KindManual, Repo: repoID, Text: "fix the adder",
		Plan: true, Actor: store.Actor{ID: "token:operator", Trusted: true}})
	require.NoError(t, err)
	h.drain()
	waiting := h.session(ses.ID)
	require.Equal(t, store.SessionWaiting, waiting.Status, waiting.Error)
	require.NotNil(t, waiting.Result.Plan)
	assert.Equal(t, "the request asked for a plan", waiting.Result.Plan.Why)
	assert.Empty(t, waiting.Result.Plan.URL, "an API request reads its plan in the dashboard")
	assert.Empty(t, calls(f, "Comment"))

	require.NoError(t, h.engine.DecidePlan(ctx, ses.ID, false, "ana@acme.test", "cli"))
	err = h.engine.DecidePlan(ctx, ses.ID, true, "bo@acme.test", "cli")
	require.ErrorIs(t, err, core.ErrRejected, "the first decision stands")
	h.drain()

	done := h.session(ses.ID)
	require.Equal(t, store.SessionSucceeded, done.Status, done.Error)
	assert.Equal(t, "plan_declined", done.Result.Outcome)
	assert.Equal(t, store.PlanDeclined, done.Result.Plan.Status)
	assert.Equal(t, "ana@acme.test", done.Result.Plan.DecidedBy)
	assert.Empty(t, gw.requests("subagent:fix-add"))
	assert.Empty(t, calls(f, "OpenPR"))
	assert.Empty(t, done.Sandboxes)
	require.ErrorIs(t, h.engine.DecidePlan(ctx, ses.ID, true, "ana@acme.test", "cli"), core.ErrRejected, "the session is over")
	decided := auditOf(t, h, ses.ID, "plan.decide")
	require.Len(t, decided, 1)
	assert.Contains(t, string(decided[0].Detail), `"surface":"cli"`)
}

// A plan asked in chat gets buttons. Nobody answers: at the deadline the
// session ends having changed nothing, says so, and a later click changes
// nothing either.
func TestAnUnansweredPlanChangesNothing(t *testing.T) {
	h, f, slack := planChat(t, config.MergePolicy{Mode: config.MergeDraftOnly, ApprovalTimeout: config.Duration(time.Hour)})
	planSettings(t, h, config.PlanSettings{Mode: config.PlanAlways})
	clock, t0 := freeze(h)
	ctx := context.Background()
	deadline := t0.Add(time.Hour)

	ses := askInChat(t, h)
	require.Equal(t, store.SessionWaiting, ses.Status, ses.Error)
	require.Len(t, slack.approvals, 1)
	q := slack.approvals[0]
	assert.Equal(t, "Go ahead with this plan?", q.Title)
	assert.Contains(t, q.Text, "Change the operator to +")
	assert.Contains(t, q.Text, "A reply in this thread asks for a revised plan (3 left).")
	assert.Contains(t, q.Text, "Without an answer by "+at(deadline)+", nothing is changed and the session ends.")
	assert.True(t, deadline.Equal(ses.Result.Plan.Deadline), "the sandbox was released, so it does not cap the deadline: %s", ses.Result.Plan.Deadline)
	assert.True(t, deadline.Equal(ses.RunAfter))

	clock.set(deadline.Add(-time.Minute))
	ran, err := h.engine.RunOne(ctx)
	require.NoError(t, err)
	assert.False(t, ran)

	clock.set(deadline)
	h.drain()
	done := h.session(ses.ID)
	require.Equal(t, store.SessionSucceeded, done.Status, done.Error)
	assert.Equal(t, "plan_expired", done.Result.Outcome)
	assert.Equal(t, store.PlanExpired, done.Result.Plan.Status)
	assert.Contains(t, lastPost(slack), "No one approved the plan within 1h, so nothing was changed.")
	assert.Equal(t, []string{"No answer by " + at(deadline)}, slack.resolved)
	assert.Empty(t, calls(f, "OpenPR"))
	assert.Len(t, auditOf(t, h, ses.ID, "approval.expire"), 1)

	anaClicks(t, h, q.ID, "approve")
	assert.Contains(t, lastPost(slack), "Too late, Ana")
	assert.Contains(t, lastPost(slack), "the session ended without changing anything")
	// Typed in the thread, go is answered too, and starts nothing.
	require.NoError(t, h.engine.OnMessage(ctx, chat.Incoming{Thread: chat.Thread{Surface: "slack", Channel: "C1", ThreadID: "100.1"},
		MessageID: "100.7", UserID: "U1", UserName: "Ana", UserEmail: "ana@acme.test", Text: "go"}))
	assert.Contains(t, lastPost(slack), "no longer waits for a go-ahead: its plan closed without an answer")
	h.drain()
	assert.Len(t, allSessions(t, h), 1)
	assert.Empty(t, calls(f, "OpenPR"))
}

func allSessions(t *testing.T, h *harness) []store.Session {
	t.Helper()
	list, err := h.store.ListSessions(context.Background(), store.SessionFilter{})
	require.NoError(t, err)
	return list
}

// An operator approves a plan with the button in chat, and the work runs.
// Someone without the operator role cannot.
func TestPlanApprovedInChat(t *testing.T) {
	h, f, slack := planChat(t, config.MergePolicy{Mode: config.MergeDraftOnly})
	planSettings(t, h, config.PlanSettings{Mode: config.PlanAlways})
	ctx := context.Background()

	ses := askInChat(t, h)
	require.Equal(t, store.SessionWaiting, ses.Status, ses.Error)
	require.Len(t, slack.approvals, 1)
	id := slack.approvals[0].ID

	// A click from someone who is not an operator changes nothing.
	require.NoError(t, h.engine.OnAction(ctx, chat.Action{ApprovalID: id, Value: "approve", UserID: "U9", UserName: "Bo",
		UserEmail: "bo@acme.test", Message: anaMessage}))
	assert.Contains(t, lastPost(slack), "Bo cannot decide this")
	h.drain()
	require.Equal(t, store.SessionWaiting, h.session(ses.ID).Status)

	anaClicks(t, h, id, "approve")
	assert.Equal(t, []string{"Approved by Ana"}, slack.resolved)
	h.drain()
	done := h.session(ses.ID)
	require.Equal(t, store.SessionSucceeded, done.Status, done.Error)
	assert.Equal(t, store.PlanApproved, done.Result.Plan.Status)
	assert.Equal(t, "ana@acme.test", done.Result.Plan.DecidedBy)
	require.Len(t, calls(f, "OpenPR"), 1)
	assert.Contains(t, calls(f, "OpenPR")[0].PR.Body, "## Plan")
	assert.Equal(t, "slack:C1", done.Result.Plan.URL)
}

// Someone without the trigger permission cannot approve a plan: their
// mention is rejected as any mention of theirs is. A request from someone
// who may not change code runs only read-only skills, so it never waits on
// a plan, whatever settings/plan says.
func TestAnUntrustedApproverIsIgnored(t *testing.T) {
	p := newPlanForge(t)
	h := p.h
	planSettings(t, h, config.PlanSettings{Mode: config.PlanAlways})

	require.NoError(t, p.mention("ana", "@kojo-bot fix this", "d-1"))
	h.drain()
	ses := onlySession(t, h)
	require.Equal(t, store.SessionWaiting, ses.Status, ses.Error)

	err := p.mention("mallory", "@kojo-bot go", "d-2")
	require.ErrorIs(t, err, core.ErrRejected)
	h.drain()
	still := h.session(ses.ID)
	assert.Equal(t, store.SessionWaiting, still.Status)
	assert.Equal(t, store.PlanPending, still.Result.Plan.Status)
	ap, err := h.store.GetApproval(context.Background(), still.Result.Plan.ApprovalID)
	require.NoError(t, err)
	assert.Equal(t, "pending", ap.Status)
	assert.Empty(t, auditOf(t, h, ses.ID, "plan.decide"))
	assert.NotEmpty(t, audits(t, h, "request.reject"))
	assert.Empty(t, calls(p.f, "OpenPR"))

	// A viewer's request in chat: read-only, so no plan and no wait.
	ch, _, _, slack := chatHarness(t, config.MergePolicy{Mode: config.MergeDraftOnly}, config.RepoEntry{})
	planSettings(t, ch, config.PlanSettings{Mode: config.PlanAlways})
	gw := watch(ch)
	require.NoError(t, ch.engine.OnMessage(context.Background(), chat.Incoming{Thread: anaThread, MessageID: "200.1", UserID: "U9",
		UserName: "Bo", UserEmail: "bo@acme.test", Text: "the adder returns the wrong sum, please fix it"}))
	ch.drain()
	list, err := ch.store.ListSessions(context.Background(), store.SessionFilter{})
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, store.SessionSucceeded, list[0].Status)
	assert.Empty(t, slack.approvals, "nothing to approve: the request cannot change code")
	assert.Empty(t, gw.requests("plan:fix-add"))
}

// kōjō restarts while a plan waits. The approval and its deadline are in
// the database: a new replica does nothing before an answer, and goes on
// with the work once an operator approves through the API.
func TestAPlanWaitsAcrossARestart(t *testing.T) {
	p := newPlanForge(t, "kojo:plan")
	h, f := p.h, p.f
	ctx := context.Background()
	require.NoError(t, p.mention("ana", "@kojo-bot fix this", "d-1"))
	h.drain()
	ses := onlySession(t, h)
	require.Equal(t, store.SessionWaiting, ses.Status, ses.Error)

	replica := &core.Engine{Store: h.store, Config: h.cfg, Skills: h.engine.Skills, Models: h.engine.Models, Driver: h.driver,
		Forges: h.engine.Forges, Chats: h.engine.Chats, DefaultImage: h.engine.DefaultImage, PublicURL: h.engine.PublicURL, Log: h.engine.Log}
	ran, err := replica.RunOne(ctx)
	require.NoError(t, err)
	assert.False(t, ran, "nothing is due before an answer or the deadline")

	require.NoError(t, replica.DecidePlan(ctx, ses.ID, true, "ana@acme.test", "dashboard"))
	for i := 0; i < 10; i++ {
		if ran, err = replica.RunOne(ctx); err != nil || !ran {
			break
		}
	}
	require.NoError(t, err)
	done := h.session(ses.ID)
	require.Equal(t, store.SessionSucceeded, done.Status, done.Error)
	assert.Equal(t, store.PlanApproved, done.Result.Plan.Status)
	require.Len(t, calls(f, "OpenPR"), 1)
	// The @ of a name is defused in what kōjō posts.
	assert.Contains(t, calls(f, "OpenPR")[0].PR.Body, "Approved by ana@\u200bacme.test")
}

// What a message must be to approve a plan: the word go, alone besides
// mentions.
func TestIsGo(t *testing.T) {
	for _, text := range []string{"go", "@kojo go", "@kojo-bot GO!", "go @kojo[bot]", "<@U123> go.", "<at>kōjō bot</at> Go", "  go\n"} {
		assert.True(t, core.IsGo(text), "%q", text)
	}
	for _, text := range []string{"", "@kojo", "go ahead", "@kojo go, but keep the header", "please go", "no go", "go@kojo", "**go**", "gogo", "don't go"} {
		assert.False(t, core.IsGo(text), "%q", text)
	}
}
