package core_test

import (
	"context"
	"errors"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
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
	ctx := context.Background()
	earlier, err := h.store.Enqueue(ctx, store.Request{Surface: "cli", Kind: store.KindManual, Repo: repo, Text: "earlier"})
	require.NoError(t, err)
	claimed, err := h.store.Claim(ctx, "w0", time.Minute)
	require.NoError(t, err)
	require.Equal(t, earlier.ID, claimed.ID)
	require.NoError(t, h.store.AppendStep(ctx, &store.Step{SessionID: earlier.ID, Kind: store.StepModel, Name: "x", CostUSD: cost}))
	require.NoError(t, h.store.Release(ctx, earlier.ID, "w0", store.SessionSucceeded, time.Time{}))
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
