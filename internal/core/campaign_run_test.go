package core_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/store"
)

// engine is another replica of the fixture's factory: its own engine on
// the same store, config, models, driver and forge.
func (cf *campaignFixture) engine(st store.Store) *core.Engine {
	e := cf.h.engine
	return &core.Engine{Store: st, Config: e.Config, Skills: e.Skills, Models: e.Models, Driver: e.Driver, Forges: e.Forges,
		DefaultImage: e.DefaultImage, PublicURL: e.PublicURL, Log: e.Log}
}

// confirm creates a campaign over the first n repositories and confirms
// it at its estimate.
func (cf *campaignFixture) confirm(t *testing.T, spec core.CampaignSpec) *store.Campaign {
	t.Helper()
	if spec.Title == "" {
		spec.Title = "Logger v3"
	}
	if spec.Skill == "" {
		spec.Skill = "bump"
	}
	if len(spec.Repos) == 0 && spec.Team == "" && spec.Match == "" {
		spec.Match = "forgejo/acme/r*"
	}
	c := cf.create(t, spec)
	c, err := cf.h.engine.ConfirmCampaign(context.Background(), c.ID, c.Estimate.MaxCostUSD, operator)
	require.NoError(t, err)
	return c
}

// running stores a campaign as confirmed without starting anything, for
// the tests that drive the feeder themselves.
func (cf *campaignFixture) running(t *testing.T, spec core.CampaignSpec) *store.Campaign {
	t.Helper()
	spec.Title, spec.Skill, spec.Match = "Logger v3", "bump", "forgejo/acme/r*"
	c := cf.create(t, spec)
	c, err := cf.h.store.UpdateCampaign(context.Background(), c.ID, func(c *store.Campaign) error {
		c.Status, c.MaxCostUSD, c.ConfirmedBy = store.CampaignRunning, c.Estimate.MaxCostUSD, operator.ID
		return nil
	})
	require.NoError(t, err)
	return c
}

func (cf *campaignFixture) campaign(t *testing.T, id string) *store.Campaign {
	t.Helper()
	c, err := cf.h.store.GetCampaign(context.Background(), id)
	require.NoError(t, err)
	return c
}

func (cf *campaignFixture) sessions(t *testing.T, id string) []store.Session {
	t.Helper()
	list, err := cf.h.store.ListSessions(context.Background(), store.SessionFilter{Campaign: id, Limit: 1000})
	require.NoError(t, err)
	return list
}

func (cf *campaignFixture) open(t *testing.T, id string) int {
	t.Helper()
	list, err := cf.h.store.ListSessions(context.Background(), store.SessionFilter{Campaign: id, Open: true, Limit: 1000})
	require.NoError(t, err)
	return len(list)
}

// settle feeds campaigns and runs their sessions on e until nothing moves,
// calling check after every step.
func (cf *campaignFixture) settle(t *testing.T, e *core.Engine, check func()) {
	t.Helper()
	ctx := context.Background()
	if check == nil {
		check = func() {}
	}
	for i := 0; i < 200; i++ {
		require.NoError(t, e.FeedCampaigns(ctx))
		check()
		ran, err := e.RunOne(ctx)
		require.NoError(t, err)
		check()
		if !ran {
			return
		}
	}
	t.Fatal("the campaign did not settle")
}

func reposOf(list []store.Session) []string {
	out := make([]string, 0, len(list))
	for _, s := range list {
		out = append(out, s.Repo)
	}
	return out
}

func TestCampaignPilotPauses(t *testing.T) {
	cf := newCampaignFixture(t, 7)
	ctx := context.Background()
	c := cf.confirm(t, core.CampaignSpec{})
	assert.Equal(t, 3, cf.open(t, c.ID), "confirming starts the pilot at once")

	cf.settle(t, cf.h.engine, nil)
	c = cf.campaign(t, c.ID)
	assert.Equal(t, store.CampaignPaused, c.Status)
	assert.Equal(t, store.PausedPilot, c.Paused)
	list := cf.sessions(t, c.ID)
	require.Len(t, list, 3, "the pilot is the first three repositories, and nothing else starts")
	assert.ElementsMatch(t, []string{campaignRepo(1), campaignRepo(2), campaignRepo(3)}, reposOf(list))
	for _, s := range list {
		assert.Equal(t, store.SessionSucceeded, s.Status, s.Error)
		assert.Equal(t, store.KindCampaign, s.Trigger)
		assert.Equal(t, "campaign", s.Surface)
		assert.Equal(t, c.ID, s.Request.Campaign)
		assert.Equal(t, "bump", s.Request.Skill)
		assert.Equal(t, "Logger v3", s.Title)
		assert.Equal(t, fmt.Sprintf("campaign:%s:%s:1", c.ID, s.Repo), s.Request.DedupeKey)
		assert.True(t, s.Request.Actor.Trusted)
		assert.Equal(t, "ana@example.com", s.Request.Actor.Email)
		require.NotNil(t, s.Result)
		assert.Equal(t, "draft_pr_opened", s.Result.Outcome)
	}
	for _, it := range c.Items[:3] {
		assert.Equal(t, store.ItemDone, it.State)
	}
	for _, it := range c.Items[3:] {
		assert.Equal(t, store.ItemPending, it.State)
	}

	// Nothing starts while it is paused, whoever feeds it.
	require.NoError(t, cf.h.engine.FeedCampaigns(ctx))
	assert.Len(t, cf.sessions(t, c.ID), 3)

	c, err := cf.h.engine.ContinueCampaign(ctx, c.ID, 0, operator)
	require.NoError(t, err)
	assert.Equal(t, store.CampaignRunning, c.Status)
	assert.True(t, c.PilotPassed)
	assert.Equal(t, 4, cf.open(t, c.ID), "the other four start, within max_parallel 5")
	cf.settle(t, cf.h.engine, nil)

	c = cf.campaign(t, c.ID)
	assert.Equal(t, store.CampaignDone, c.Status)
	assert.False(t, c.EndedAt.IsZero())
	list = cf.sessions(t, c.ID)
	require.Len(t, list, 7, "one session per repository")
	assert.ElementsMatch(t, c.Repos, reposOf(list))
	assert.Equal(t, []string{"campaign.create", "campaign.confirm", "campaign.pause", "campaign.continue", "campaign.done"},
		auditActions(t, cf.h, c.ID))

	_, err = cf.h.engine.ContinueCampaign(ctx, c.ID, 0, operator)
	require.ErrorIs(t, err, core.ErrRejected, "only a paused campaign is continued")
	_, err = cf.h.engine.CancelCampaign(ctx, c.ID, operator)
	require.ErrorIs(t, err, core.ErrRejected, "a campaign that is done is not cancelled")
}

func TestCampaignPilotLargerThanRepos(t *testing.T) {
	cf := newCampaignFixture(t, 2)
	c := cf.confirm(t, core.CampaignSpec{Pilot: intp(10)})
	paused := false
	cf.settle(t, cf.h.engine, func() { paused = paused || cf.campaign(t, c.ID).Status == store.CampaignPaused })
	assert.False(t, paused, "a pilot of every repository never pauses")
	c = cf.campaign(t, c.ID)
	assert.Equal(t, store.CampaignDone, c.Status)
	assert.Len(t, cf.sessions(t, c.ID), 2)
}

func TestCampaignMaxParallel(t *testing.T) {
	cf := newCampaignFixture(t, 4)
	c := cf.confirm(t, core.CampaignSpec{Pilot: intp(0), MaxParallel: intp(2)})
	most := 0
	cf.settle(t, cf.h.engine, func() { most = max(most, cf.open(t, c.ID)) })
	assert.Equal(t, 2, most, "never more than max_parallel sessions open, and as many as it allows")
	assert.Equal(t, store.CampaignDone, cf.campaign(t, c.ID).Status)
	assert.Len(t, cf.sessions(t, c.ID), 4)
}

// Two replicas feed the same campaign at once, and a pass that enqueued a
// session but did not save the campaign (it crashed) left one behind: each
// repository still gets one session.
func TestCampaignTwoEngines(t *testing.T) {
	cf := newCampaignFixture(t, 7)
	ctx := context.Background()
	c := cf.running(t, core.CampaignSpec{Pilot: intp(0), MaxParallel: intp(7)})
	left, err := cf.h.store.Enqueue(ctx, store.Request{Surface: "campaign", Kind: store.KindCampaign, Repo: campaignRepo(3),
		Skill: "bump", Text: c.Task, Campaign: c.ID, DedupeKey: fmt.Sprintf("campaign:%s:%s:1", c.ID, campaignRepo(3)),
		Actor: store.Actor{ID: operator.ID, Trusted: true}})
	require.NoError(t, err)

	engines := []*core.Engine{cf.h.engine, cf.engine(cf.h.store)}
	var wg sync.WaitGroup
	for _, e := range engines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			assert.NoError(t, e.FeedCampaigns(ctx))
		}()
	}
	wg.Wait()
	list := cf.sessions(t, c.ID)
	require.Len(t, list, 7)
	assert.ElementsMatch(t, c.Repos, reposOf(list), "one session per repository")
	got := cf.campaign(t, c.ID)
	assert.Equal(t, []string{left.ID}, got.Items[2].Sessions, "the session left behind is the repository's")

	cf.settle(t, engines[1], nil)
	assert.Equal(t, store.CampaignDone, cf.campaign(t, c.ID).Status)
	assert.Len(t, cf.sessions(t, c.ID), 7)
}

// A new process on the same store carries on where the old one stopped.
func TestCampaignRestart(t *testing.T) {
	cf := newCampaignFixture(t, 4)
	ctx := context.Background()
	c := cf.confirm(t, core.CampaignSpec{Pilot: intp(0), MaxParallel: intp(2)})
	stop := runCampaigns(t, cf.h.engine)
	ran, err := cf.h.engine.RunOne(ctx)
	require.NoError(t, err)
	require.True(t, ran)
	assert.Eventually(t, func() bool { return cf.count(c.ID) == 3 }, 10*time.Second, 10*time.Millisecond,
		"a session that ends starts the next one, before the feeder's next tick")
	stop()

	restarted := cf.engine(cf.h.store)
	cf.settle(t, restarted, nil)
	c = cf.campaign(t, c.ID)
	assert.Equal(t, store.CampaignDone, c.Status)
	list := cf.sessions(t, c.ID)
	require.Len(t, list, 4)
	assert.ElementsMatch(t, c.Repos, reposOf(list))
}

func TestCampaignCostPause(t *testing.T) {
	cf := newCampaignFixture(t, 4)
	ctx := context.Background()
	// A replayed call costs $0.12 and a session makes two: each session
	// goes past the $0.20 it is budgeted, so the campaign spends what was
	// confirmed before every repository has run.
	cf.budget(t, 0.2)
	c := cf.confirm(t, core.CampaignSpec{Pilot: intp(0), MaxParallel: intp(2)})
	assert.InDelta(t, 0.8, c.MaxCostUSD, 1e-9)
	cf.settle(t, cf.h.engine, nil)

	c = cf.campaign(t, c.ID)
	require.Equal(t, store.CampaignPaused, c.Status)
	assert.Equal(t, store.PausedCost, c.Paused)
	list := cf.sessions(t, c.ID)
	assert.Less(t, len(list), 4, "the bound stops the campaign before the last repositories")
	spent := 0.0
	for _, s := range list {
		spent += s.CostUSD
	}
	assert.Greater(t, spent+0.2, c.MaxCostUSD, "no room for one more session")
	assert.LessOrEqual(t, spent, c.MaxCostUSD+0.2, "and no session started past it")

	_, err := cf.h.engine.ContinueCampaign(ctx, c.ID, 0, operator)
	require.ErrorIs(t, err, core.ErrRejected, "continuing after a cost pause needs a higher bound")
	_, err = cf.h.engine.ContinueCampaign(ctx, c.ID, spent, operator)
	require.ErrorIs(t, err, core.ErrRejected, "one that covers what was spent and one more session")
	assert.Contains(t, err.Error(), "at least")
	assert.Equal(t, store.CampaignPaused, cf.campaign(t, c.ID).Status)

	c, err = cf.h.engine.ContinueCampaign(ctx, c.ID, 10, operator)
	require.NoError(t, err)
	assert.InDelta(t, 10, c.MaxCostUSD, 1e-9)
	cf.settle(t, cf.h.engine, nil)
	assert.Equal(t, store.CampaignDone, cf.campaign(t, c.ID).Status)
	assert.Len(t, cf.sessions(t, c.ID), 4)
}

func TestCampaignCancel(t *testing.T) {
	cf := newCampaignFixture(t, 5)
	ctx := context.Background()
	c := cf.confirm(t, core.CampaignSpec{Pilot: intp(0), MaxParallel: intp(2)})
	// One of the two is running on some worker.
	claimed, err := cf.h.store.Claim(ctx, "elsewhere", time.Minute)
	require.NoError(t, err)
	require.Equal(t, c.ID, claimed.Request.Campaign)

	c, err = cf.h.engine.CancelCampaign(ctx, c.ID, operator)
	require.NoError(t, err)
	assert.Equal(t, store.CampaignCancelled, c.Status)
	assert.False(t, c.EndedAt.IsZero())
	var states []string
	for _, it := range c.Items {
		states = append(states, it.State)
	}
	assert.Equal(t, []string{store.ItemStarted, store.ItemStarted, store.ItemCancelled, store.ItemCancelled, store.ItemCancelled}, states)
	for _, s := range cf.sessions(t, c.ID) {
		assert.True(t, s.CancelRequested || s.Status == store.SessionCancelled, "%s: %s", s.ID, s.Status)
	}
	assert.True(t, cf.session(t, claimed.ID).CancelRequested, "the running one is asked to stop")

	require.NoError(t, cf.h.engine.FeedCampaigns(ctx))
	assert.Len(t, cf.sessions(t, c.ID), 2, "nothing starts after a cancel")
	again, err := cf.h.engine.CancelCampaign(ctx, c.ID, operator)
	require.NoError(t, err, "cancelling a cancelled campaign asks its open sessions again")
	assert.Equal(t, store.CampaignCancelled, again.Status)
	assert.Equal(t, c.EndedAt, again.EndedAt, "and changes nothing else")
	assert.Contains(t, auditActions(t, cf.h, c.ID), "campaign.cancel")
}

// The sessions a cancel stopped have ended, so their repositories are
// over, on the campaign's page and in the list, though nothing feeds a
// cancelled campaign any more.
func TestCampaignCancelledSessionsAreOver(t *testing.T) {
	cf := newCampaignFixture(t, 3)
	ctx := context.Background()
	c := cf.confirm(t, core.CampaignSpec{Pilot: intp(0), MaxParallel: intp(2)})
	// One session runs on some worker; the other is still queued.
	claimed, err := cf.h.store.Claim(ctx, "elsewhere", time.Minute)
	require.NoError(t, err)
	require.Equal(t, c.ID, claimed.Request.Campaign)

	_, err = cf.h.engine.CancelCampaign(ctx, c.ID, operator)
	require.NoError(t, err)
	// That worker sees the cancel at its next heartbeat and ends the session.
	require.NoError(t, cf.h.store.Release(ctx, claimed.ID, "elsewhere", store.SessionCancelled, time.Time{}))
	require.NoError(t, cf.h.engine.FeedCampaigns(ctx))
	for _, s := range cf.sessions(t, c.ID) {
		require.Equal(t, store.SessionCancelled, s.Status, s.ID)
	}

	v, err := cf.h.engine.CampaignView(ctx, c.ID)
	require.NoError(t, err)
	assert.Equal(t, map[string]int{"cancelled": 3}, v.Totals.ByStatus)
	assert.Equal(t, 3, v.Totals.Over, "two sessions ended cancelled and one repository never started: all are over")

	list, err := cf.h.engine.Campaigns(ctx, store.CampaignFilter{})
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, 3, list[0].Totals.Over)
	assert.Equal(t, map[string]int{store.ItemDone: 2, store.ItemCancelled: 1}, list[0].Totals.ByStatus)
}

func (cf *campaignFixture) session(t *testing.T, id string) *store.Session {
	t.Helper()
	return cf.h.session(id)
}

// slowEnqueue holds the first Enqueue until released: the feeder is then
// inside the campaign's update, starting a session.
type slowEnqueue struct {
	store.Store
	once             sync.Once
	entered, release chan struct{}
}

func (s *slowEnqueue) Enqueue(ctx context.Context, req store.Request) (*store.Session, error) {
	s.once.Do(func() {
		close(s.entered)
		<-s.release
	})
	return s.Store.Enqueue(ctx, req)
}

// A cancel that comes while a feeder (on another replica) is starting a
// session leaves no session of the campaign open.
func TestCampaignCancelWhileStarting(t *testing.T) {
	cf := newCampaignFixture(t, 4)
	ctx := context.Background()
	c := cf.running(t, core.CampaignSpec{Pilot: intp(0), MaxParallel: intp(2)})
	slow := &slowEnqueue{Store: cf.h.store, entered: make(chan struct{}), release: make(chan struct{})}
	feeder := cf.engine(slow)

	done := make(chan error, 2)
	go func() { done <- feeder.FeedCampaigns(ctx) }()
	<-slow.entered
	go func() {
		_, err := cf.h.engine.CancelCampaign(ctx, c.ID, operator)
		done <- err
	}()
	time.Sleep(50 * time.Millisecond) // the cancel waits for the campaign
	close(slow.release)
	require.NoError(t, <-done)
	require.NoError(t, <-done)

	assert.Equal(t, store.CampaignCancelled, cf.campaign(t, c.ID).Status)
	list := cf.sessions(t, c.ID)
	assert.Len(t, list, 2, "the feeder's starts are kept")
	for _, s := range list {
		assert.Equal(t, store.SessionCancelled, s.Status, "and cancelled")
	}
	assert.Zero(t, cf.open(t, c.ID))
}

func TestCampaignRetry(t *testing.T) {
	cf := newCampaignFixture(t, 3)
	ctx := context.Background()
	c := cf.confirm(t, core.CampaignSpec{Pilot: intp(0)})
	cf.settle(t, cf.h.engine, nil)
	c = cf.campaign(t, c.ID)
	require.Equal(t, store.CampaignDone, c.Status)

	_, err := cf.h.engine.RetryCampaign(ctx, c.ID, operator)
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), "nothing to retry")
	unchanged := cf.campaign(t, c.ID)
	assert.Equal(t, c.UpdatedAt, unchanged.UpdatedAt, "a refused retry changes nothing")
	assert.NotContains(t, auditActions(t, cf.h, c.ID), "campaign.retry")

	// r2's session failed.
	failed := cf.session(t, c.Items[1].Session())
	failed.Status, failed.Error = store.SessionFailed, "the sandbox went away"
	require.NoError(t, cf.h.store.UpdateSession(ctx, failed))

	c, err = cf.h.engine.RetryCampaign(ctx, c.ID, operator)
	require.NoError(t, err)
	assert.Equal(t, store.CampaignRunning, c.Status, "a done campaign runs again")
	require.Len(t, c.Items[1].Sessions, 2, "the retry is the repository's second attempt")
	retried := cf.session(t, c.Items[1].Sessions[1])
	assert.Equal(t, fmt.Sprintf("campaign:%s:%s:2", c.ID, campaignRepo(2)), retried.Request.DedupeKey)
	cf.settle(t, cf.h.engine, nil)
	c = cf.campaign(t, c.ID)
	assert.Equal(t, store.CampaignDone, c.Status)
	assert.Len(t, cf.sessions(t, c.ID), 4)
	assert.Contains(t, auditActions(t, cf.h, c.ID), "campaign.retry")
}

// A repository disabled after the campaign was confirmed fails with the
// reason, and the others go on; retried once it is enabled again, it runs.
func TestCampaignRepoDisabledLater(t *testing.T) {
	cf := newCampaignFixture(t, 4)
	ctx := context.Background()
	c := cf.confirm(t, core.CampaignSpec{Pilot: intp(0), MaxParallel: intp(1)})
	repos := map[string]config.RepoEntry{}
	for i := 1; i <= 4; i++ {
		repos[campaignRepo(i)] = config.RepoEntry{Enabled: i != 3}
	}
	putRepos(t, cf.h, repos)
	cf.settle(t, cf.h.engine, nil)

	c = cf.campaign(t, c.ID)
	assert.Equal(t, store.CampaignDone, c.Status)
	assert.Equal(t, store.ItemFailed, c.Items[2].State)
	assert.Contains(t, c.Items[2].Error, "is not enabled")
	assert.Empty(t, c.Items[2].Sessions)
	for _, i := range []int{0, 1, 3} {
		assert.Equal(t, store.ItemDone, c.Items[i].State)
	}

	repos[campaignRepo(3)] = config.RepoEntry{Enabled: true}
	putRepos(t, cf.h, repos)
	_, err := cf.h.engine.RetryCampaign(ctx, c.ID, operator)
	require.NoError(t, err)
	cf.settle(t, cf.h.engine, nil)
	c = cf.campaign(t, c.ID)
	assert.Equal(t, store.CampaignDone, c.Status)
	assert.Equal(t, store.ItemDone, c.Items[2].State)
	assert.Len(t, cf.sessions(t, c.ID), 4)
}

func TestCampaignPRLine(t *testing.T) {
	cf := newCampaignFixture(t, 1)
	c := cf.confirm(t, core.CampaignSpec{Pilot: intp(0), Title: "Logger v3 [all services]"})
	cf.settle(t, cf.h.engine, nil)
	var bodies []string
	for _, call := range cf.f.Calls() {
		if call.Method == "OpenPR" {
			bodies = append(bodies, call.PR.Body)
		}
	}
	require.Len(t, bodies, 1)
	assert.Contains(t, bodies[0], fmt.Sprintf(`Part of campaign [Logger v3 \[all services\]](https://kojo.test/campaigns/%s).`, c.ID))
}

func TestCampaignView(t *testing.T) {
	cf := newCampaignFixture(t, 3)
	ctx := context.Background()
	c := cf.confirm(t, core.CampaignSpec{Pilot: intp(0)})
	cf.settle(t, cf.h.engine, nil)

	v, err := cf.h.engine.CampaignView(ctx, c.ID)
	require.NoError(t, err)
	require.Len(t, v.Rows, 3)
	first := v.Rows[0]
	require.NotNil(t, first.PR)
	pr, err := cf.h.store.GetPullRequest(ctx, first.PR.Repo, first.PR.Number)
	require.NoError(t, err)
	pr.State = store.PRMerged
	require.NoError(t, cf.h.store.UpdatePullRequest(ctx, pr))

	v, err = cf.h.engine.CampaignView(ctx, c.ID)
	require.NoError(t, err)
	for i, row := range v.Rows {
		assert.Equal(t, campaignRepo(i+1), row.Repo)
		assert.Equal(t, string(store.SessionSucceeded), row.Status)
		assert.Equal(t, "draft_pr_opened", row.Outcome)
		assert.Equal(t, 1, row.Attempts)
		assert.NotEmpty(t, row.SessionID)
		require.NotNil(t, row.PR)
		assert.Equal(t, row.Repo, row.PR.Repo)
		assert.True(t, row.PR.Draft)
		assert.True(t, strings.HasPrefix(row.PR.Branch, "kojo/"), row.PR.Branch)
	}
	assert.Equal(t, store.PRMerged, v.Rows[0].PRState)
	assert.Equal(t, store.PROpen, v.Rows[1].PRState)
	assert.Equal(t, 3, v.Totals.Repos)
	assert.Equal(t, 3, v.Totals.Over)
	assert.Equal(t, 1, v.Totals.Merged)
	assert.Equal(t, 2, v.Totals.Open)
	assert.Equal(t, map[string]int{"succeeded": 3}, v.Totals.ByStatus)

	list, err := cf.h.engine.Campaigns(ctx, store.CampaignFilter{})
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, 3, list[0].Totals.Over)
	assert.Nil(t, list[0].Rows)
	assert.InDelta(t, v.Totals.SpentUSD, list[0].Totals.SpentUSD, 1e-9)

	_, err = cf.h.engine.CampaignView(ctx, "cmp_missing")
	require.ErrorIs(t, err, store.ErrNotFound)
}

// recordListings keeps the filters sessions are listed with.
type recordListings struct {
	store.Store
	mu      sync.Mutex
	filters []store.SessionFilter
}

func (s *recordListings) ListSessions(ctx context.Context, f store.SessionFilter) ([]store.Session, error) {
	s.mu.Lock()
	s.filters = append(s.filters, f)
	s.mu.Unlock()
	return s.Store.ListSessions(ctx, f)
}

// The campaign page, which polls while it is live, reads its sessions
// without their diffs, and still shows what became of each and its cost.
func TestCampaignViewReadsSessionsWithoutTheirDiff(t *testing.T) {
	cf := newCampaignFixture(t, 2)
	ctx := context.Background()
	c := cf.confirm(t, core.CampaignSpec{Pilot: intp(0)})
	cf.settle(t, cf.h.engine, nil)
	for _, it := range cf.campaign(t, c.ID).Items {
		s := cf.session(t, it.Session())
		require.NotNil(t, s.Result)
		s.CostUSD = 0.25
		s.Result.Diff = strings.Repeat("+a line\n", 1000)
		s.Result.Provenance = &store.Provenance{Steps: map[string]store.ProvenanceStep{"stp_1": {Tool: "edit_file"}}}
		require.NoError(t, cf.h.store.UpdateSession(ctx, s))
	}

	rec := &recordListings{Store: cf.h.store}
	e := cf.engine(rec)
	v, err := e.CampaignView(ctx, c.ID)
	require.NoError(t, err)
	require.Len(t, v.Rows, 2)
	for _, row := range v.Rows {
		assert.Equal(t, "draft_pr_opened", row.Outcome)
		require.NotNil(t, row.PR)
		assert.Equal(t, row.Repo, row.PR.Repo)
		assert.InDelta(t, 0.25, row.CostUSD, 1e-9)
	}
	_, err = e.Campaigns(ctx, store.CampaignFilter{})
	require.NoError(t, err)
	require.NotEmpty(t, rec.filters)
	for _, f := range rec.filters {
		assert.True(t, f.WithoutDiff, "listed with its diffs: %+v", f)
	}
}

// runCampaigns runs e's campaign feeder, as kojo serve does, until the
// returned function is called or the test ends.
func runCampaigns(t *testing.T, e *core.Engine) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = e.RunCampaigns(ctx)
	}()
	stop := func() {
		cancel()
		<-done
	}
	t.Cleanup(stop)
	return stop
}

// count reads a campaign's sessions without failing the test, for
// assert.Eventually.
func (cf *campaignFixture) count(id string) int {
	list, _ := cf.h.store.ListSessions(context.Background(), store.SessionFilter{Campaign: id, Limit: 1000})
	return len(list)
}

// A worker that ends a campaign session goes on at once, even while the
// campaign is held (by an operator's action, or a pass on another
// replica); the feeder starts the next repository after.
func TestCampaignWorkerDoesNotWaitForTheFeeder(t *testing.T) {
	cf := newCampaignFixture(t, 2)
	ctx := context.Background()
	c := cf.confirm(t, core.CampaignSpec{Pilot: intp(0), MaxParallel: intp(1)})
	require.Equal(t, 1, cf.count(c.ID))

	inside, release := make(chan struct{}), make(chan struct{})
	held := make(chan error, 1)
	go func() {
		_, err := cf.h.store.UpdateCampaign(ctx, c.ID, func(*store.Campaign) error {
			close(inside)
			<-release
			return nil
		})
		held <- err
	}()
	<-inside
	ran := make(chan error, 1)
	go func() {
		_, err := cf.h.engine.RunOne(ctx)
		ran <- err
	}()
	select {
	case err := <-ran:
		require.NoError(t, err)
	case <-time.After(20 * time.Second):
		t.Fatal("the worker waited for the campaign")
	}
	close(release)
	require.NoError(t, <-held)

	runCampaigns(t, cf.h.engine)
	assert.Eventually(t, func() bool { return cf.count(c.ID) == 2 }, 10*time.Second, 10*time.Millisecond)
}

// The feeder looks at every running and paused campaign, however many, and
// a listing that fails for one status does not stop the other.
func TestCampaignFeedListsEveryCampaign(t *testing.T) {
	cf := newCampaignFixture(t, 1)
	ctx := context.Background()
	// Campaigns with nothing left to run: a pass closes each it reads.
	var running []string
	for i := 0; i < 201; i++ {
		c := &store.Campaign{Title: fmt.Sprintf("c%d", i), Status: store.CampaignRunning}
		require.NoError(t, cf.h.store.CreateCampaign(ctx, c))
		running = append(running, c.ID)
	}
	require.NoError(t, cf.h.engine.FeedCampaigns(ctx))
	for _, id := range running {
		assert.Equal(t, store.CampaignDone, cf.campaign(t, id).Status, id)
	}

	paused := &store.Campaign{Title: "paused", Status: store.CampaignPaused, Paused: store.PausedPilot}
	require.NoError(t, cf.h.store.CreateCampaign(ctx, paused))
	stuck := &store.Campaign{Title: "running", Status: store.CampaignRunning}
	require.NoError(t, cf.h.store.CreateCampaign(ctx, stuck))
	e := cf.engine(&failingList{Store: cf.h.store, status: store.CampaignRunning})
	err := e.FeedCampaigns(ctx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "list running campaigns")
	assert.Equal(t, store.CampaignDone, cf.campaign(t, paused.ID).Status, "the paused campaigns are still fed")
	assert.Equal(t, store.CampaignRunning, cf.campaign(t, stuck.ID).Status)
}

// failingList cannot list the campaigns of one status.
type failingList struct {
	store.Store
	status string
}

func (s *failingList) ListCampaigns(ctx context.Context, f store.CampaignFilter) ([]store.Campaign, error) {
	if f.Status == s.status {
		return nil, fmt.Errorf("listing failed")
	}
	return s.Store.ListCampaigns(ctx, f)
}

// When settings/models stops bounding what a session costs, a running
// campaign pauses with the reason and starts nothing. A session that has
// started keeps the settings it pinned and carries on. One still queued
// would pin the unbounded settings when it starts, so it is cancelled, and
// its repository runs again as its next attempt once the campaign
// continues, which it does once the bound holds again.
func TestCampaignBoundPause(t *testing.T) {
	cf := newCampaignFixture(t, 3)
	ctx := context.Background()
	c := cf.confirm(t, core.CampaignSpec{Pilot: intp(0), MaxParallel: intp(2)})
	require.Equal(t, 2, cf.count(c.ID))
	// r1 has started under the bound; r2 is still queued.
	r1 := cf.session(t, c.Items[0].Session())
	r1.Status, r1.Revisions = store.SessionRunning, cf.h.engine.Config.Snapshot(r1.Repo).Revisions
	require.NoError(t, cf.h.store.UpdateSession(ctx, r1))
	queued := c.Items[1].Session()

	cf.budget(t, 0)
	// The pass that pauses cannot cancel r2; the next one does.
	flaky := &failingCancel{Store: cf.h.store, fail: map[string]bool{queued: true}}
	require.NoError(t, cf.engine(flaky).FeedCampaigns(ctx))
	c = cf.campaign(t, c.ID)
	require.Equal(t, store.CampaignPaused, c.Status)
	assert.Equal(t, store.PausedBound, c.Paused)
	assert.Contains(t, c.Problem, "no per-session budget")
	assert.Equal(t, store.SessionQueued, cf.session(t, queued).Status)
	require.NoError(t, cf.h.engine.FeedCampaigns(ctx))

	c = cf.campaign(t, c.ID)
	assert.Equal(t, store.PausedBound, c.Paused)
	assert.Equal(t, store.SessionRunning, cf.session(t, r1.ID).Status, "the running session carries on")
	assert.Equal(t, store.ItemStarted, c.Items[0].State)
	assert.Equal(t, store.SessionCancelled, cf.session(t, queued).Status, "the queued one never runs without a cap")
	assert.Equal(t, store.ItemPending, c.Items[1].State, "its repository waits for its next attempt")
	assert.Equal(t, []string{queued}, c.Items[1].Sessions)
	assert.Equal(t, 2, cf.count(c.ID), "nothing else started")

	_, err := cf.h.engine.ContinueCampaign(ctx, c.ID, 0, operator)
	require.ErrorIs(t, err, core.ErrRejected, "it does not continue while the problem lasts")
	assert.Contains(t, err.Error(), "no per-session budget")

	r1 = cf.session(t, r1.ID)
	r1.Status = store.SessionSucceeded
	require.NoError(t, cf.h.store.UpdateSession(ctx, r1))
	cf.budget(t, 2)
	c, err = cf.h.engine.ContinueCampaign(ctx, c.ID, 0, operator)
	require.NoError(t, err)
	assert.Empty(t, c.Problem)
	require.Len(t, c.Items[1].Sessions, 2, "r2 starts again")
	assert.Equal(t, fmt.Sprintf("campaign:%s:%s:2", c.ID, campaignRepo(2)), cf.session(t, c.Items[1].Sessions[1]).Request.DedupeKey,
		"as its second attempt")
	cf.settle(t, cf.h.engine, nil)
	assert.Equal(t, store.CampaignDone, cf.campaign(t, c.ID).Status)
	assert.Equal(t, 4, cf.count(c.ID), "r1, r2 cancelled, r2 again, r3")
}

// An open session counts at the budget it started with when that is more
// than today's.
func TestCampaignCountsTheBudgetASessionPinned(t *testing.T) {
	cf := newCampaignFixture(t, 3)
	ctx := context.Background()
	cf.budget(t, 0.5)
	c := cf.confirm(t, core.CampaignSpec{Pilot: intp(0), MaxParallel: intp(2)})
	require.InDelta(t, 1.5, c.MaxCostUSD, 1e-9)
	require.Equal(t, 2, cf.count(c.ID))

	// r1 runs, pinned to the $0.50 budget; r2 ended at $1.00.
	r1 := cf.session(t, c.Items[0].Session())
	r1.Status, r1.Revisions = store.SessionRunning, cf.h.engine.Config.Snapshot(r1.Repo).Revisions
	require.NoError(t, cf.h.store.UpdateSession(ctx, r1))
	r2 := cf.session(t, c.Items[1].Session())
	r2.Status, r2.CostUSD = store.SessionSucceeded, 1.0
	require.NoError(t, cf.h.store.UpdateSession(ctx, r2))

	cf.budget(t, 0.1)
	require.NoError(t, cf.h.engine.FeedCampaigns(ctx))
	assert.Equal(t, 2, cf.count(c.ID), "$1.00 spent, r1 at the $0.50 it may still cost, and $0.10 more is past $1.50")
	assert.Equal(t, store.CampaignRunning, cf.campaign(t, c.ID).Status, "held, not paused: a session is open")

	r1 = cf.session(t, r1.ID)
	r1.Status, r1.CostUSD = store.SessionSucceeded, 0.1
	require.NoError(t, cf.h.store.UpdateSession(ctx, r1))
	require.NoError(t, cf.h.engine.FeedCampaigns(ctx))
	assert.Equal(t, 3, cf.count(c.ID), "r1 cost $0.10: the last one fits")
}

// countRevisions counts the revisions read through it.
type countRevisions struct {
	store.Store
	mu    sync.Mutex
	reads map[string]int
}

func (s *countRevisions) GetRevision(ctx context.Context, id string) (*store.Revision, error) {
	s.mu.Lock()
	s.reads[id]++
	s.mu.Unlock()
	return s.Store.GetRevision(ctx, id)
}

// The budget a session pinned is read from its settings/models revision
// once, not by rebuilding its whole config on every pass.
func TestCampaignReadsAPinnedBudgetOnce(t *testing.T) {
	cf := newCampaignFixture(t, 3)
	ctx := context.Background()
	cf.budget(t, 0.5)
	c := cf.confirm(t, core.CampaignSpec{Pilot: intp(0), MaxParallel: intp(2)})
	r1 := cf.session(t, c.Items[0].Session())
	pinned := cf.h.engine.Config.Snapshot(r1.Repo).Revisions
	r1.Status, r1.Revisions = store.SessionRunning, pinned
	require.NoError(t, cf.h.store.UpdateSession(ctx, r1))
	r2 := cf.session(t, c.Items[1].Session())
	r2.Status, r2.CostUSD = store.SessionSucceeded, 1.0
	require.NoError(t, cf.h.store.UpdateSession(ctx, r2))

	cf.budget(t, 0.1)
	counter := &countRevisions{Store: cf.h.store, reads: map[string]int{}}
	e := cf.engine(counter)
	for range 2 {
		require.NoError(t, e.FeedCampaigns(ctx))
		assert.Equal(t, 2, cf.count(c.ID), "r1 still counts at the $0.50 it pinned")
	}
	models := pinned["org/"+config.ObjModels]
	require.NotEmpty(t, models)
	assert.Equal(t, map[string]int{models: 1}, counter.reads, "only the models revision, once")
}

// failingCancel cannot ask some sessions to stop.
type failingCancel struct {
	store.Store
	mu   sync.Mutex
	fail map[string]bool
}

func (s *failingCancel) RequestCancel(ctx context.Context, id string) error {
	s.mu.Lock()
	fail := s.fail[id]
	s.mu.Unlock()
	if fail {
		return fmt.Errorf("the database went away")
	}
	return s.Store.RequestCancel(ctx, id)
}

// A session that cannot be asked to stop does not keep the others from
// being asked, and cancelling again asks it once more.
func TestCampaignCancelAsksEverySession(t *testing.T) {
	cf := newCampaignFixture(t, 3)
	ctx := context.Background()
	c := cf.confirm(t, core.CampaignSpec{Pilot: intp(0), MaxParallel: intp(2)})
	first, second := c.Items[0].Session(), c.Items[1].Session()
	flaky := &failingCancel{Store: cf.h.store, fail: map[string]bool{first: true}}
	e := cf.engine(flaky)

	_, err := e.CancelCampaign(ctx, c.ID, operator)
	require.Error(t, err)
	assert.NotErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), first)
	assert.Contains(t, err.Error(), "cancel it again")
	assert.Equal(t, store.CampaignCancelled, cf.campaign(t, c.ID).Status)
	stopping := func(id string) bool {
		s := cf.session(t, id)
		return s.CancelRequested || s.Status == store.SessionCancelled
	}
	assert.True(t, stopping(second), "the other session is asked to stop")
	assert.False(t, stopping(first))

	flaky.mu.Lock()
	flaky.fail = nil
	flaky.mu.Unlock()
	again, err := e.CancelCampaign(ctx, c.ID, operator)
	require.NoError(t, err)
	assert.Equal(t, store.CampaignCancelled, again.Status)
	assert.True(t, stopping(first), "cancelling again asks the one left")
	assert.Equal(t, []string{"campaign.create", "campaign.confirm", "campaign.cancel", "campaign.cancel"}, auditActions(t, cf.h, c.ID))
}

// A retry notes the sessions that ended since the last pass, so a failure
// no pass has seen yet is retried.
func TestCampaignRetryNotesEndedSessionsFirst(t *testing.T) {
	cf := newCampaignFixture(t, 2)
	ctx := context.Background()
	c := cf.confirm(t, core.CampaignSpec{Pilot: intp(0), MaxParallel: intp(1)})
	failed := cf.session(t, c.Items[0].Session())
	failed.Status, failed.Error = store.SessionFailed, "the sandbox went away"
	require.NoError(t, cf.h.store.UpdateSession(ctx, failed))

	c, err := cf.h.engine.RetryCampaign(ctx, c.ID, operator)
	require.NoError(t, err)
	require.Len(t, c.Items[0].Sessions, 2, "the failed repository runs its second attempt")
	assert.Equal(t, store.ItemStarted, c.Items[0].State)
}

// A pass that enqueued a session and stopped before it saved the campaign
// left that session behind; the repository has since been disabled. The
// next pass records the session instead of failing the repository.
func TestCampaignRecordsASessionLeftBehind(t *testing.T) {
	cf := newCampaignFixture(t, 2)
	ctx := context.Background()
	c := cf.running(t, core.CampaignSpec{Pilot: intp(0), MaxParallel: intp(2)})
	left, err := cf.h.store.Enqueue(ctx, store.Request{Surface: "campaign", Kind: store.KindCampaign, Repo: campaignRepo(2),
		Skill: "bump", Text: c.Task, Campaign: c.ID, DedupeKey: fmt.Sprintf("campaign:%s:%s:1", c.ID, campaignRepo(2)),
		Actor: store.Actor{ID: operator.ID, Trusted: true}})
	require.NoError(t, err)
	putRepos(t, cf.h, map[string]config.RepoEntry{campaignRepo(1): {Enabled: true}, campaignRepo(2): {Enabled: false}})

	require.NoError(t, cf.h.engine.FeedCampaigns(ctx))
	got := cf.campaign(t, c.ID)
	assert.Equal(t, store.ItemStarted, got.Items[1].State, got.Items[1].Error)
	assert.Equal(t, []string{left.ID}, got.Items[1].Sessions)
	assert.Equal(t, 2, cf.count(c.ID))
}
