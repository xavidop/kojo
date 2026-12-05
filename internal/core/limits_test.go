package core_test

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// Three repositories: adder and web (webID, linked_test.go) belong to the
// team platform, docs to the team docs.
const docsID = "forgejo/acme/docs"

func newLimitsHarness(t *testing.T, limits config.Limits) *harness {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed: the limits tests did not run")
	}
	f, _ := newForge(t)
	for _, name := range []string{"acme/web", "acme/docs"} {
		r := f.AddRepo(name, "main", repoFiles)
		f.SetPermission(r, "ana", forge.PermissionWrite)
	}
	h := newHarness(t, flowRecordings, map[string]forge.Forge{"forgejo": f}, nil)
	ctx := context.Background()
	repos := config.Repos{Repos: map[string]config.RepoEntry{}}
	for _, id := range []string{repoID, webID, docsID} {
		repos.Repos[id] = config.RepoEntry{Enabled: true}
	}
	_, err := h.cfg.Put(ctx, store.ScopeOrg, config.ObjRepos, repos, "test", "")
	require.NoError(t, err)
	_, err = h.cfg.Put(ctx, store.ScopeOrg, config.ObjRBAC, config.RBAC{Users: map[string][]string{"ana@example.com": {"admin"}},
		Teams: map[string]config.Team{
			"platform": {Members: []string{"ana@example.com"}, Roles: []string{"operator"}, Repos: []string{repoID, webID}},
			"docs":     {Members: []string{"ben@example.com"}, Roles: []string{"operator"}, Repos: []string{docsID}},
		}}, "test", "")
	require.NoError(t, err)
	if _, err = h.cfg.Put(ctx, store.ScopeOrg, config.ObjLimits, limits, "test", ""); !errors.Is(err, config.ErrUnchanged) {
		require.NoError(t, err)
	}
	return h
}

func submitTo(t *testing.T, h *harness, repo string) *store.Session {
	t.Helper()
	ses, err := h.engine.Submit(context.Background(), store.Request{Surface: "cli", Kind: store.KindManual, Repo: repo,
		Text: "fix the adder", DryRun: true, Actor: store.Actor{ID: "ana", Trusted: true}})
	require.NoError(t, err)
	return ses
}

// spent records a model call of cost USD by an earlier session of repo.
func spent(t *testing.T, h *harness, repo string, cost float64) {
	t.Helper()
	spentBy(t, h, store.Request{Surface: "cli", Kind: store.KindManual, Repo: repo, Text: "earlier"}, "x", cost)
}

// spentBy records a model call of cost USD, named stepName, by an earlier
// session of req (which may name a person, or be a dry run).
func spentBy(t *testing.T, h *harness, req store.Request, stepName string, cost float64) {
	t.Helper()
	ctx := context.Background()
	earlier, err := h.store.Enqueue(ctx, req)
	require.NoError(t, err)
	claimed, err := h.store.Claim(ctx, "w0", time.Minute)
	require.NoError(t, err)
	require.Equal(t, earlier.ID, claimed.ID)
	require.NoError(t, h.store.AppendStep(ctx, &store.Step{SessionID: earlier.ID, Kind: store.StepModel, Name: stepName, CostUSD: cost}))
	require.NoError(t, h.store.Release(ctx, earlier.ID, "w0", store.SessionSucceeded, time.Time{}))
}

// submitAs submits a manual request on repo as actor id from the CLI (its
// person is "cli:<id>"); dry says whether it is a dry run, skill names the
// skill it asks for ("" lets the orchestrator choose).
func submitAs(t *testing.T, h *harness, repo, id string, dry bool, skill string) *store.Session {
	t.Helper()
	ses, err := h.engine.Submit(context.Background(), store.Request{Surface: "cli", Kind: store.KindManual, Repo: repo,
		Text: "fix the adder", DryRun: dry, Skill: skill, Actor: store.Actor{ID: id, Trusted: true}})
	require.NoError(t, err)
	return ses
}

// earlierBy is an earlier request of person on repo, as spentBy records it.
func earlierBy(repo, person string) store.Request {
	return store.Request{Surface: "cli", Kind: store.KindManual, Repo: repo, Text: "earlier", Person: person}
}

// The install's monthly cap stops a running session at its next model call.
func TestTheInstallsMonthlyCapStopsASession(t *testing.T) {
	h := newLimitsHarness(t, config.Limits{})
	_, err := h.cfg.Put(context.Background(), store.ScopeOrg, config.ObjModels,
		config.ModelSettings{Tiers: tiers(), Budgets: config.Budgets{PerMonthUSD: 0.2}}, "test", "")
	require.NoError(t, err)
	ses := submitTo(t, h, repoID)
	h.drain()

	got := h.session(ses.ID)
	assert.Equal(t, store.SessionFailed, got.Status)
	assert.InDelta(t, 0.24, got.CostUSD, 1e-9, "two calls, then it stops")
	assert.Contains(t, got.Error, "budget reached: $0.24 spent this month, the monthly cap is $0.20")
}

// A person's spent daily limit stops their session, in words that name
// neither the person nor the amounts: the error reaches viewers and pull
// request descriptions.
func TestAPersonsDailyLimitStopsTheirSessionWithoutNamingThem(t *testing.T) {
	h := newLimitsHarness(t, config.Limits{People: map[string]config.Limit{"cli:ana": {PerDayUSD: 0.2}}})
	ses := submitTo(t, h, repoID)
	h.drain()

	got := h.session(ses.ID)
	assert.Equal(t, store.SessionFailed, got.Status)
	assert.Equal(t, "budget reached: its requester's daily limit was reached", got.Error)
	assert.NotContains(t, got.Error, "$")
	assert.NotContains(t, got.Error, "cli:ana")
}

// people.default applies to everyone without an entry of their own; an
// empty entry of one's own exempts that person.
func TestPeopleDefaultAppliesToEveryoneWithoutAnEntry(t *testing.T) {
	h := newLimitsHarness(t, config.Limits{People: map[string]config.Limit{"default": {PerDayUSD: 0.5}}})
	ctx := context.Background()
	spentBy(t, h, earlierBy(repoID, "cli:ana"), "orchestrator", 1)

	held := submitTo(t, h, repoID)
	ben := submitAs(t, h, repoID, "ben", true, "")
	h.drain()
	got := h.session(held.ID)
	assert.Equal(t, store.SessionQueued, got.Status, "ana spent the default's daily limit: her session waits")
	assert.True(t, got.RunAfter.After(time.Now().Add(5*time.Minute)))
	assert.Empty(t, h.steps(held.ID))
	assert.Equal(t, store.SessionSucceeded, h.session(ben.ID).Status, "ben has spent nothing")

	holds, err := h.engine.Holds(ctx, []store.Session{*got})
	require.NoError(t, err)
	require.Contains(t, holds, held.ID)
	hd := holds[held.ID]
	assert.Equal(t, "its requester's daily limit was reached", hd.Reason)
	require.NotNil(t, hd.Budget)
	assert.Equal(t, "person", hd.Budget.Scope)
	assert.Empty(t, hd.Budget.Name, "the person is not named")
	assert.Zero(t, hd.Budget.SpentUSD)
	assert.Zero(t, hd.Budget.LimitUSD)

	_, err = h.cfg.Put(ctx, store.ScopeOrg, config.ObjLimits, config.Limits{People: map[string]config.Limit{
		"default": {PerDayUSD: 0.5}, "cli:ana": {}}}, "test", "")
	require.NoError(t, err)
	again := submitAs(t, h, repoID, "ana", true, "")
	h.drain()
	assert.Equal(t, store.SessionSucceeded, h.session(again.ID).Status, "her empty entry exempts her")
	assert.Equal(t, store.SessionQueued, h.session(held.ID).Status, "the first waits for its time to come")
}

// A person capped at one running session runs one at a time; other people's
// sessions are claimed meanwhile, and the hold does not name the person.
func TestAPersonCappedAtOneRunsOneSessionAtATime(t *testing.T) {
	h := newLimitsHarness(t, config.Limits{People: map[string]config.Limit{"cli:ana": {MaxRunning: 1}}})
	ctx := context.Background()
	first := submitAs(t, h, repoID, "ana", true, "")
	second := submitAs(t, h, webID, "ana", true, "")
	ben := submitAs(t, h, repoID, "ben", true, "")

	elsewhere, err := h.store.Claim(ctx, "elsewhere", time.Minute)
	require.NoError(t, err)
	require.Equal(t, first.ID, elsewhere.ID)

	ran, err := h.engine.RunOne(ctx)
	require.NoError(t, err)
	require.True(t, ran)
	assert.Equal(t, store.SessionSucceeded, h.session(ben.ID).Status, "another person's session is not held")
	held := h.session(second.ID)
	assert.Equal(t, store.SessionQueued, held.Status)
	assert.Zero(t, held.Attempts, "it was never claimed")

	holds, err := h.engine.Holds(ctx, []store.Session{*held})
	require.NoError(t, err)
	require.Contains(t, holds, second.ID)
	hd := holds[second.ID]
	assert.Equal(t, "its requester's running-session limit", hd.Reason)
	require.NotNil(t, hd.Cap)
	assert.Equal(t, "person", hd.Cap.Scope)
	assert.Empty(t, hd.Cap.Name)
	assert.Zero(t, hd.Cap.Max)
	assert.Zero(t, hd.Cap.Running)

	ran, err = h.engine.RunOne(ctx)
	require.NoError(t, err)
	assert.False(t, ran, "ana is at her cap")

	require.NoError(t, h.store.Release(ctx, first.ID, "elsewhere", store.SessionSucceeded, time.Time{}))
	h.drain()
	got := h.session(second.ID)
	assert.Equal(t, store.SessionSucceeded, got.Status, "it runs once the first is over: %s", got.Error)
}

// A session started for a skill waits while the skill's limit is spent; a
// dry run of the skill is not held by it.
func TestASessionStartedForASkillWaitsWhileTheSkillIsSpent(t *testing.T) {
	h := newLimitsHarness(t, config.Limits{Skills: map[string]config.Limit{"fix-add": {PerDayUSD: 0.5}}})
	ctx := context.Background()
	spentBy(t, h, earlierBy(repoID, ""), "subagent:fix-add", 1)

	held := submitAs(t, h, repoID, "ana", false, "fix-add")
	dry := submitAs(t, h, repoID, "ana", true, "fix-add")
	h.drain()
	got := h.session(held.ID)
	assert.Equal(t, store.SessionQueued, got.Status)
	assert.Empty(t, h.steps(held.ID))
	holds, err := h.engine.Holds(ctx, []store.Session{*got})
	require.NoError(t, err)
	require.Contains(t, holds, held.ID)
	assert.Equal(t, "skill fix-add spent $1.00 in the last 24h, its daily limit is $0.50", holds[held.ID].Reason)
	assert.Equal(t, "skill", holds[held.ID].Budget.Scope)
	assert.Equal(t, store.SessionSucceeded, h.session(dry.ID).Status, "a dry run is not held by a skill's limit: %s", h.session(dry.ID).Error)
}

// Submit works out who a session counts against itself: a person a caller
// put on the request is replaced, and an event nobody asked for has none.
func TestSubmitRecordsTheRequester(t *testing.T) {
	h := newLimitsHarness(t, config.Limits{})
	ctx := context.Background()
	ses, err := h.engine.Submit(ctx, store.Request{Surface: "cli", Kind: store.KindManual, Repo: repoID, Text: "fix the adder",
		DryRun: true, Actor: store.Actor{ID: "ana", Trusted: true}, Person: "someone-else@acme.test"})
	require.NoError(t, err)
	got := h.session(ses.ID)
	assert.Equal(t, "cli:ana", got.Person, "a supplied person is replaced")
	assert.Equal(t, "cli:ana", got.Request.Person)

	ev, err := h.engine.Submit(ctx, store.Request{Surface: "forgejo", Kind: store.KindIssueOpened, Repo: repoID, Text: "an issue",
		Actor: store.Actor{ID: "ana"}, Person: "x@acme.test"})
	require.NoError(t, err)
	assert.Empty(t, h.session(ev.ID).Person, "a session from an issue_opened event counts against no person")
}

// A team's daily budget, spent by one of its repositories, holds a new
// session of its other repository in the queue; another team's session runs.
func TestNewSessionsWaitWhileTheTeamBudgetIsSpent(t *testing.T) {
	h := newLimitsHarness(t, config.Limits{Teams: map[string]config.Limit{
		"platform": {PerDayUSD: 5}, "docs": {PerDayUSD: 5},
	}})
	ctx := context.Background()
	spent(t, h, webID, 6)

	held := submitTo(t, h, repoID)
	other := submitTo(t, h, docsID)
	h.drain()

	got := h.session(held.ID)
	assert.Equal(t, store.SessionQueued, got.Status, "it waits instead of starting and failing")
	assert.True(t, got.RunAfter.After(time.Now().Add(5*time.Minute)), "and looks again later")
	assert.Empty(t, h.steps(held.ID), "no model was called and no sandbox was created")

	ran := h.session(other.ID)
	assert.Equal(t, store.SessionSucceeded, ran.Status, "another team's budget is not spent: %s", ran.Error)

	holds, err := h.engine.Holds(ctx, []store.Session{*got, *ran})
	require.NoError(t, err)
	require.Contains(t, holds, held.ID)
	assert.NotContains(t, holds, other.ID)
	require.NotNil(t, holds[held.ID].Budget)
	assert.Equal(t, "team", holds[held.ID].Budget.Scope)
	assert.Equal(t, "team platform spent $6.00 in the last 24h, its daily limit is $5.00", holds[held.ID].Reason)

	rep, err := h.engine.LimitsReport(ctx)
	require.NoError(t, err)
	require.Len(t, rep.Teams, 2)
	assert.Equal(t, "docs", rep.Teams[0].Name)
	platform := rep.Teams[1]
	assert.Equal(t, "platform", platform.Name)
	assert.InDelta(t, 6, platform.SpentDayUSD, 1e-9)
	assert.InDelta(t, 6, platform.SpentMonthUSD, 1e-9)
	assert.InDelta(t, 5, platform.PerDayUSD, 1e-9)
	assert.Equal(t, 1, platform.Queued)
	assert.Equal(t, 1, platform.Held)
	assert.Equal(t, 1, rep.Install.Held)
}

// A running session stops at its next model call once its team has spent
// its monthly limit, and delivers what it has with the budget message.
func TestARunningSessionStopsAtItsTeamsMonthlyLimit(t *testing.T) {
	// One replayed call costs $0.12: the third call is refused.
	h := newLimitsHarness(t, config.Limits{Teams: map[string]config.Limit{"platform": {PerMonthUSD: 0.2}}})
	ses := submitTo(t, h, repoID)
	h.drain()

	got := h.session(ses.ID)
	assert.Equal(t, store.SessionFailed, got.Status)
	assert.Contains(t, got.Error, "budget reached")
	assert.Contains(t, got.Error, "team platform spent $0.24 this month, its monthly limit is $0.20")
	assert.InDelta(t, 0.24, got.CostUSD, 1e-9, "two calls, then it stops")
}

// A repository with a cap of 1 runs one session at a time: the second one
// stays queued while the first runs, then runs; a session of another team
// is not held meanwhile.
func TestACappedRepositoryRunsOneSessionAtATime(t *testing.T) {
	h := newLimitsHarness(t, config.Limits{Repos: map[string]config.Limit{repoID: {MaxRunning: 1}}})
	ctx := context.Background()
	first := submitTo(t, h, repoID)
	second := submitTo(t, h, repoID)
	other := submitTo(t, h, docsID)

	// Another worker is running the first session.
	elsewhere, err := h.store.Claim(ctx, "elsewhere", time.Minute)
	require.NoError(t, err)
	require.Equal(t, first.ID, elsewhere.ID)

	ran, err := h.engine.RunOne(ctx)
	require.NoError(t, err)
	require.True(t, ran)
	assert.Equal(t, store.SessionSucceeded, h.session(other.ID).Status, "another team's session is not held")
	held := h.session(second.ID)
	assert.Equal(t, store.SessionQueued, held.Status)
	assert.Zero(t, held.Attempts, "it was never claimed")

	holds, err := h.engine.Holds(ctx, []store.Session{*held})
	require.NoError(t, err)
	require.Contains(t, holds, second.ID)
	assert.Equal(t, "repository forgejo/acme/adder has 1 of its 1 running sessions", holds[second.ID].Reason)
	rep, err := h.engine.LimitsReport(ctx)
	require.NoError(t, err)
	for _, r := range rep.Repos {
		if r.Name == repoID {
			assert.Equal(t, 1, r.Running)
			assert.Equal(t, 1, r.MaxRunning)
			assert.Equal(t, 1, r.Held)
			assert.Equal(t, "platform", r.Team)
		}
	}

	ran, err = h.engine.RunOne(ctx)
	require.NoError(t, err)
	assert.False(t, ran, "the repository is at its cap")

	require.NoError(t, h.store.Release(ctx, first.ID, "elsewhere", store.SessionSucceeded, time.Time{}))
	h.drain()
	got := h.session(second.ID)
	assert.Equal(t, store.SessionSucceeded, got.Status, "it runs once the first is over: %s", got.Error)
	holds, err = h.engine.Holds(ctx, []store.Session{*got})
	require.NoError(t, err)
	assert.Empty(t, holds)
}

// A trigger cap keeps evals from taking every worker; a team cap holds the
// team's sessions whatever their repository.
func TestTeamAndTriggerCapsHoldSessions(t *testing.T) {
	h := newLimitsHarness(t, config.Limits{
		Teams:    map[string]config.Limit{"platform": {MaxRunning: 1}},
		Triggers: map[string]config.TriggerLimit{store.KindManual: {MaxRunning: 2}},
	})
	ctx := context.Background()
	a := submitTo(t, h, repoID)
	w := submitTo(t, h, webID)
	d := submitTo(t, h, docsID)
	d2 := submitTo(t, h, docsID)
	caps := h.cfg.Limits().Caps(h.cfg.RBAC())

	// Another worker runs a, of the team platform.
	got, err := h.store.ClaimWithin(ctx, "elsewhere", time.Minute, caps)
	require.NoError(t, err)
	require.Equal(t, a.ID, got.ID)
	holds, err := h.engine.Holds(ctx, []store.Session{*h.session(w.ID), *h.session(d.ID), *h.session(d2.ID)})
	require.NoError(t, err)
	require.Contains(t, holds, w.ID)
	assert.Equal(t, "team platform has 1 of its 1 running sessions", holds[w.ID].Reason, "web is held by its team's cap")
	assert.NotContains(t, holds, d.ID, "docs is another team, and one manual session runs of two allowed")

	// A second worker passes over web and runs d: two manual sessions run.
	got, err = h.store.ClaimWithin(ctx, "elsewhere-2", time.Minute, caps)
	require.NoError(t, err)
	require.Equal(t, d.ID, got.ID)
	holds, err = h.engine.Holds(ctx, []store.Session{*h.session(w.ID), *h.session(d2.ID)})
	require.NoError(t, err)
	require.Contains(t, holds, d2.ID)
	assert.Equal(t, "trigger manual has 2 of its 2 running sessions", holds[d2.ID].Reason)
	ran, err := h.engine.RunOne(ctx)
	require.NoError(t, err)
	assert.False(t, ran, "everything left is held")

	// a ends: web may start, and then d2 once web is over.
	require.NoError(t, h.store.Release(ctx, a.ID, "elsewhere", store.SessionSucceeded, time.Time{}))
	h.drain()
	for _, id := range []string{w.ID, d2.ID} {
		s := h.session(id)
		assert.Equal(t, store.SessionSucceeded, s.Status, "%s: %s", id, s.Error)
	}
	assert.Equal(t, store.SessionRunning, h.session(d.ID).Status, "d still runs elsewhere")
}

// stepNamesOf are the names of a session's steps of the kinds given; a
// model call's step is named by its purpose.
func stepNamesOf(h *harness, id string, kinds ...store.StepKind) []string {
	var out []string
	for _, st := range h.steps(id) {
		if slices.Contains(kinds, st.Kind) {
			out = append(out, st.Name)
		}
	}
	return out
}

// modelCalls are the purposes of a session's model calls, in order.
func modelCalls(h *harness, id string) []string {
	return stepNamesOf(h, id, store.StepOrchestrator, store.StepModel)
}

// A skill over its limit stops only its own subagent, before it starts: the
// orchestrator hears why and goes on, the skill's result counts as failed
// (the session ends failed with the stop as its reason, as a rejected result
// does), and the stop is audited as skill.stop, not as a critic verdict.
func TestASkillOverItsLimitStopsOnlyItsSubagent(t *testing.T) {
	h := newLimitsHarness(t, config.Limits{Skills: map[string]config.Limit{"fix-add": {PerDayUSD: 0.5}}})
	ctx := context.Background()
	spentBy(t, h, earlierBy(repoID, ""), "subagent:fix-add", 1)

	ses := submitAs(t, h, repoID, "ana", false, "")
	h.drain()
	got := h.session(ses.ID)
	assert.Equal(t, store.SessionFailed, got.Status, "a stopped skill counts as failed")
	assert.Equal(t, "budget reached: skill fix-add spent $1.00 in the last 24h, its daily limit is $0.50", got.Error)
	models := modelCalls(h, ses.ID)
	assert.Equal(t, []string{"orchestrator", "orchestrator"}, models,
		"the orchestrator went on after the stop; skill limits do not apply to its calls")
	require.NotNil(t, got.Result)
	assert.False(t, got.Result.Passed)
	assert.Contains(t, got.Result.Report, "stopped: budget reached: skill fix-add spent $1.00 in the last 24h, its daily limit is $0.50")

	stops, err := h.store.ListAudit(ctx, store.AuditFilter{SessionID: ses.ID, Action: "skill.stop"})
	require.NoError(t, err)
	require.Len(t, stops, 1)
	assert.Equal(t, "fix-add", stops[0].Target)
	runs, err := h.store.ListAudit(ctx, store.AuditFilter{SessionID: ses.ID, Action: "skill.run"})
	require.NoError(t, err)
	assert.Empty(t, runs, "a stopped skill is not a critic verdict")
}

// A skill that reaches its limit while it works stops at its next model
// call; its change is delivered, as a draft.
func TestASkillReachingItsLimitMidRunStopsAndItsChangeGoesOutAsADraft(t *testing.T) {
	h := newLimitsHarness(t, config.Limits{Skills: map[string]config.Limit{"fix-add": {PerDayUSD: 0.1}}})
	ses := submitAs(t, h, repoID, "ana", false, "")
	h.drain()
	got := h.session(ses.ID)
	assert.Equal(t, store.SessionFailed, got.Status)
	assert.Contains(t, got.Error, "budget reached: skill fix-add")
	assert.Equal(t, []string{"orchestrator", "subagent:fix-add", "orchestrator"}, modelCalls(h, ses.ID),
		"one subagent call, then the stop; no judge call")
	require.NotNil(t, got.Result)
	assert.False(t, got.Result.Passed)
	assert.Equal(t, "failed_with_report", got.Result.Outcome, "published as a draft with its report, as a rejected result is")
	assert.NotEmpty(t, got.Result.PRURL)
	assert.Contains(t, got.Result.Diff, "$1 + $2", "the change the subagent made is delivered")
	assert.Contains(t, got.Result.Report, "stopped: budget reached: skill fix-add spent $0.12 in the last 24h, its daily limit is $0.10")
	// The stopped run's change is part of its result, so the report counts
	// it and a later plan keeps the sandbox that holds it (workspaceChanged).
	assert.Contains(t, got.Result.Report, "1 file(s) changed", "the stopped skill's result carries its change")
}

// Dry runs neither count toward a skill's limit nor are stopped by it.
func TestDryRunsIgnoreSkillLimits(t *testing.T) {
	h := newLimitsHarness(t, config.Limits{Skills: map[string]config.Limit{"fix-add": {PerDayUSD: 0.5}}})
	ctx := context.Background()
	spentBy(t, h, earlierBy(repoID, ""), "subagent:fix-add", 1)

	ses := submitTo(t, h, repoID)
	h.drain()
	got := h.session(ses.ID)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	assert.Contains(t, modelCalls(h, ses.ID), "subagent:fix-add")
	assert.True(t, got.Result.Passed)
	spent, err := h.store.SpendBySkill(ctx, time.Now().Add(-24*time.Hour), time.Time{})
	require.NoError(t, err)
	assert.InDelta(t, 1, spent["fix-add"], 1e-9, "the dry run's calls did not count")
}

// A writing skill over its limit is not planned: the plan would be wasted,
// and the delegate that follows stops it without running.
func TestASkillOverItsLimitIsNotPlanned(t *testing.T) {
	h := newLimitsHarness(t, config.Limits{Skills: map[string]config.Limit{"fix-add": {PerDayUSD: 0.5}}})
	planSettings(t, h, config.PlanSettings{Mode: config.PlanAlways})
	spentBy(t, h, earlierBy(repoID, ""), "subagent:fix-add", 1)

	ses := submitAs(t, h, repoID, "ana", false, "")
	h.drain()
	got := h.session(ses.ID)
	assert.NotEqual(t, store.SessionWaiting, got.Status, "it does not wait on a plan")
	assert.Contains(t, got.Error, "budget reached: skill fix-add", "it did not fail on a missing plan:fix-add recording")
	assert.Empty(t, stepNamesOf(h, ses.ID, store.StepPlan), "no plan was written")
	require.NotNil(t, got.Result)
	assert.Nil(t, got.Result.Plan)
	assert.Contains(t, got.Result.Report, "stopped: budget reached: skill fix-add")
}

// The report shows the install's month, every skill with a limit or spend,
// and people: everyone with an entry or spend this month, most spent first,
// at most 200 of them.
func TestLimitsReportShowsSkillsAndPeople(t *testing.T) {
	h := newLimitsHarness(t, config.Limits{
		Skills: map[string]config.Limit{"fix-add": {PerDayUSD: 4, PerMonthUSD: 60}},
		People: map[string]config.Limit{"default": {PerDayUSD: 5, MaxRunning: 2}, "cli:bo": {PerMonthUSD: 40}},
	})
	ctx := context.Background()
	_, err := h.cfg.Put(ctx, store.ScopeOrg, config.ObjModels,
		config.ModelSettings{Tiers: tiers(), Budgets: config.Budgets{PerMonthUSD: 300}}, "test", "")
	require.NoError(t, err)
	spentBy(t, h, earlierBy(repoID, "cli:ana"), "subagent:fix-add", 3)
	spentBy(t, h, earlierBy(repoID, "cli:bo"), "orchestrator", 1)

	rep, err := h.engine.LimitsReport(ctx)
	require.NoError(t, err)
	assert.InDelta(t, 300, rep.Install.PerMonthUSD, 1e-9)
	assert.InDelta(t, 4, rep.Install.SpentMonthUSD, 1e-9)
	assert.Equal(t, []core.SkillUsage{{Name: "fix-add", PerDayUSD: 4, PerMonthUSD: 60, SpentDayUSD: 3, SpentMonthUSD: 3}}, rep.Skills)
	require.Len(t, rep.People, 2)
	assert.Equal(t, core.PersonUsage{Name: "cli:ana", Default: true, PerDayUSD: 5, MaxRunning: 2, SpentDayUSD: 3, SpentMonthUSD: 3}, rep.People[0])
	assert.Equal(t, core.PersonUsage{Name: "cli:bo", PerMonthUSD: 40, SpentDayUSD: 1, SpentMonthUSD: 1}, rep.People[1])
	require.NotNil(t, rep.PeopleDefault)
	assert.Equal(t, 2, rep.PeopleDefault.MaxRunning)
	assert.False(t, rep.PeopleHidden)

	for i := 0; i < 201; i++ {
		spentBy(t, h, earlierBy(repoID, fmt.Sprintf("cli:p%03d", i)), "orchestrator", 0.01)
	}
	rep, err = h.engine.LimitsReport(ctx)
	require.NoError(t, err)
	assert.Len(t, rep.People, 200, "at most 200 people")
	assert.Equal(t, "cli:ana", rep.People[0].Name, "the most spent first")
	assert.Equal(t, "cli:p000", rep.People[2].Name, "then by name")

	rep.HidePeople()
	assert.Empty(t, rep.People)
	assert.NotNil(t, rep.People)
	assert.True(t, rep.PeopleHidden)
}
