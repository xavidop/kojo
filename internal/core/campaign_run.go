package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
)

// errUnchanged ends a campaign update that changed nothing: nothing is
// written.
var errUnchanged = errors.New("campaign unchanged")

// feedTimeout bounds one pass over one campaign.
const feedTimeout = time.Minute

// campaignTick is how often RunCampaigns looks at every open campaign.
const campaignTick = 30 * time.Second

// campaignPage is how many campaigns a pass lists at a time.
const campaignPage = 200

// campaignSessionLimit is more sessions than a campaign can have.
const campaignSessionLimit = 100000

// RunCampaigns moves campaigns on until ctx ends: every open campaign at
// start and at each tick, and a campaign one of whose sessions ended as
// soon as the worker that ran it says so (campaignSessionEnded). Every
// replica runs this loop; the campaign's row lock and each start's dedupe
// key make that safe.
func (e *Engine) RunCampaigns(ctx context.Context) error {
	e.init()
	t := time.NewTicker(campaignTick)
	defer t.Stop()
	for {
		if err := e.feedCampaigns(ctx); err != nil && ctx.Err() == nil {
			e.Log.Error("campaigns", "err", err)
		}
		for ticked := false; !ticked; {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				ticked = true
			case <-e.campaignKick:
				e.feedKicked(ctx)
			}
		}
	}
}

// campaignSessionEnded asks RunCampaigns to move a campaign on as soon as
// one of its sessions ends, instead of at its next tick. It does not wait
// for the feeder: the worker goes on to its next session.
func (e *Engine) campaignSessionEnded(ses *store.Session) {
	if ses.Request.Campaign == "" {
		return
	}
	e.init()
	e.kickMu.Lock()
	if e.kicked == nil {
		e.kicked = map[string]bool{}
	}
	e.kicked[ses.Request.Campaign] = true
	e.kickMu.Unlock()
	select {
	case e.campaignKick <- struct{}{}:
	default:
	}
}

// feedKicked feeds the campaigns campaignSessionEnded named.
func (e *Engine) feedKicked(ctx context.Context) {
	e.kickMu.Lock()
	ids := make([]string, 0, len(e.kicked))
	for id := range e.kicked {
		ids = append(ids, id)
	}
	e.kicked = nil
	e.kickMu.Unlock()
	sort.Strings(ids)
	for _, id := range ids {
		if err := e.feedCampaign(ctx, id, false); err != nil && ctx.Err() == nil && !errors.Is(err, store.ErrNotFound) {
			e.Log.Warn("campaign: feed after a session ended", "campaign", id, "err", err)
		}
	}
}

// feedCampaigns moves every running campaign on: it notes the sessions
// that ended, pauses a campaign at its pilot or its cost bound, starts the
// next repositories up to the campaign's parallelism, and closes a
// campaign whose repositories are all over. It also closes a paused
// campaign whose last sessions ended. A campaign another pass holds is
// skipped: that pass moves it on, and the next tick looks again.
func (e *Engine) feedCampaigns(ctx context.Context) error {
	e.init()
	var errs []error
	for _, status := range []string{store.CampaignRunning, store.CampaignPaused} {
		for before := ""; ; {
			list, err := e.Store.ListCampaigns(ctx, store.CampaignFilter{Status: status, Before: before, Limit: campaignPage})
			if err != nil {
				// The campaigns of the other status are still fed.
				errs = append(errs, fmt.Errorf("list %s campaigns: %w", status, err))
				break
			}
			for _, c := range list {
				if err := e.feedCampaign(ctx, c.ID, false); err != nil {
					errs = append(errs, fmt.Errorf("campaign %s: %w", c.ID, err))
				}
			}
			if len(list) < campaignPage || ctx.Err() != nil {
				break
			}
			before = list[len(list)-1].ID
		}
	}
	return errors.Join(errs...)
}

// feedCampaign is one pass over one campaign. All of it happens inside
// the campaign's update, after reading its status again, so a cancel or a
// pause another replica wrote in the meantime is seen before anything
// starts. Without wait, a campaign another update holds is skipped (on
// this replica or another): the feeder never queues behind a pass or an
// operator's action. An operator's action waits.
func (e *Engine) feedCampaign(ctx context.Context, id string, wait bool) error {
	e.init()
	ctx, cancel := context.WithTimeout(ctx, feedTimeout)
	defer cancel()
	update := e.Store.TryUpdateCampaign
	if wait {
		update = e.Store.UpdateCampaign
	}
	var events []campaignEvent
	_, err := update(ctx, id, func(c *store.Campaign) error {
		events = nil
		changed, err := e.advance(ctx, c, &events)
		switch {
		case err != nil && !changed:
			return err
		case !changed:
			return errUnchanged
		case err != nil:
			// Keep what was started; the next pass tries the rest.
			e.Log.Warn("campaign: start a session", "campaign", c.ID, "err", err)
		}
		return nil
	})
	if errors.Is(err, errUnchanged) || errors.Is(err, store.ErrLocked) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, ev := range events {
		e.auditCampaign(ctx, "kojo", ev.action, id, ev.detail)
	}
	return nil
}

type campaignEvent struct {
	action string
	detail map[string]any
}

// campaignState is what a pass knows of a campaign's sessions.
type campaignState struct {
	open      int     // items with a session not over
	spent     float64 // what the campaign's sessions cost so far
	committed float64 // spent, with each open session counted at its budget at least
}

// perSession is the per-session budget each of a campaign's sessions
// stops at: settings/models' now, else the one the campaign was confirmed
// with.
func (e *Engine) perSession(c *store.Campaign) float64 {
	if per := e.Config.Snapshot("").Models.Budgets.PerSessionUSD; per > 0 {
		return per
	}
	return c.Estimate.PerSessionUSD
}

// maxBudgets bounds the engine's cache of pinned budgets.
const maxBudgets = 256

// pinnedPerSession is the per-session budget a session that has started
// stops at: the one of the settings/models revision it pinned, which may
// be higher than today's. It reads that one revision, not the session's
// whole config, and keeps what it read. 0 for a session that has not
// started, or that started with no settings/models.
func (e *Engine) pinnedPerSession(ctx context.Context, s *store.Session) (float64, error) {
	id := s.Revisions[config.RevisionKey(store.ScopeOrg, config.ObjModels)]
	if id == "" {
		return 0, nil
	}
	e.budgetMu.Lock()
	per, ok := e.budgets[id]
	e.budgetMu.Unlock()
	if ok {
		return per, nil
	}
	rev, err := e.Store.GetRevision(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		// Gone: the session runs with today's settings, which the
		// caller counts already.
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("campaign: read the settings/models a session pinned: %w", err)
	}
	var m config.ModelSettings
	if err := json.Unmarshal(rev.Content, &m); err != nil {
		e.Log.Warn("campaign: a session's settings/models revision does not decode", "session", s.ID, "revision", id, "err", err)
	}
	per = m.Budgets.PerSessionUSD
	e.budgetMu.Lock()
	if e.budgets == nil || len(e.budgets) >= maxBudgets {
		e.budgets = map[string]float64{}
	}
	e.budgets[id] = per
	e.budgetMu.Unlock()
	return per, nil
}

// advance is the feeder's pass, under the campaign's lock. It reports
// whether it changed the campaign.
func (e *Engine) advance(ctx context.Context, c *store.Campaign, events *[]campaignEvent) (bool, error) {
	if c.Status != store.CampaignRunning && c.Status != store.CampaignPaused {
		return false, nil
	}
	per := e.perSession(c)
	st, changed, err := e.refreshItems(ctx, c, per)
	if err != nil {
		return false, err
	}
	if c.Status == store.CampaignPaused && c.Paused == store.PausedBound && len(e.stopQueued(ctx, c)) > 0 {
		// What the pass that paused it could not stop.
		changed = true
	}
	pending := 0
	for _, it := range c.Items {
		if it.State == store.ItemPending {
			pending++
		}
	}
	if pending == 0 {
		if st.open == 0 {
			c.Status, c.Paused, c.Problem, c.EndedAt = store.CampaignDone, "", "", e.now().UTC()
			*events = append(*events, campaignEvent{"campaign.done", map[string]any{"spent_usd": st.spent}})
			return true, nil
		}
		return changed, nil
	}
	if c.Status != store.CampaignRunning {
		return changed, nil
	}
	pause := func(why string, detail map[string]any) (bool, error) {
		c.Status, c.Paused = store.CampaignPaused, why
		d := map[string]any{"reason": why, "spent_usd": st.spent}
		for k, v := range detail {
			d[k] = v
		}
		*events = append(*events, campaignEvent{"campaign.pause", d})
		return true, nil
	}
	if st.spent+1e-9 >= c.MaxCostUSD {
		return pause(store.PausedCost, nil)
	}
	limit := len(c.Items)
	if c.Pilot > 0 && !c.PilotPassed && c.Pilot < len(c.Items) {
		limit = c.Pilot
		over := true
		for _, it := range c.Items[:limit] {
			over = over && itemOver(it.State)
		}
		if over {
			return pause(store.PausedPilot, nil)
		}
	}
	snap := e.Config.Snapshot("")
	// The bound counts each session at its budget: when settings/models
	// no longer bounds what a session costs (no budget, a tier without a
	// price), nothing more starts until a person has looked.
	if problem := snap.Models.BoundProblem(); problem != "" {
		c.Problem = problem
		detail := map[string]any{"problem": problem}
		if stopped := e.stopQueued(ctx, c); len(stopped) > 0 {
			detail["stopped"] = stopped
		}
		return pause(store.PausedBound, detail)
	}
	held := false // by the cost bound
	for i := 0; i < limit && st.open < c.MaxParallel; i++ {
		it := &c.Items[i]
		if it.State != store.ItemPending {
			continue
		}
		// Each open session may still cost up to its budget: start one
		// more only when the bound covers it too.
		if st.committed+per > c.MaxCostUSD+1e-9 {
			held = true
			break
		}
		ses, err := e.startItem(ctx, c, it, snap)
		switch {
		case errors.Is(err, ErrRejected):
			it.State, it.Error = store.ItemFailed, strings.TrimPrefix(err.Error(), ErrRejected.Error()+": ")
			changed = true
		case err != nil:
			return changed, err
		default:
			it.Sessions, it.State, it.Error = append(it.Sessions, ses.ID), store.ItemStarted, ""
			st.open++
			pinned, err := e.pinnedPerSession(ctx, ses)
			if err != nil {
				// The next pass counts it; start nothing more now.
				e.Log.Warn("campaign: count a session it started", "campaign", c.ID, "session", ses.ID, "err", err)
				return true, nil
			}
			st.committed += max(ses.CostUSD, per, pinned)
			changed = true
		}
	}
	if held && st.open == 0 {
		return pause(store.PausedCost, nil)
	}
	return changed, nil
}

// refreshItems marks done the items whose session ended, adding what the
// session cost to the item, and works out the campaign's open sessions and
// spend. A started item whose session it cannot see yet counts as open.
// An open session counts at the most it can still cost: its cost so far,
// today's per-session budget, or the budget it pinned when it started.
func (e *Engine) refreshItems(ctx context.Context, c *store.Campaign, per float64) (campaignState, bool, error) {
	var st campaignState
	open, err := e.Store.ListSessions(ctx, store.SessionFilter{Campaign: c.ID, Open: true, Limit: campaignSessionLimit, WithoutDiff: true})
	if err != nil {
		return st, false, err
	}
	byID := make(map[string]*store.Session, len(open))
	for i := range open {
		byID[open[i].ID] = &open[i]
	}
	changed := false
	for i := range c.Items {
		it := &c.Items[i]
		if it.State == store.ItemStarted {
			s, ok := byID[it.Session()]
			if !ok {
				s, err = e.Store.GetSession(ctx, it.Session())
				switch {
				case errors.Is(err, store.ErrNotFound):
					s = &store.Session{Status: store.SessionQueued}
				case err != nil:
					return st, false, err
				}
			}
			if !s.Status.Terminal() {
				pinned, err := e.pinnedPerSession(ctx, s)
				if err != nil {
					return st, false, err
				}
				st.open++
				st.spent += s.CostUSD
				st.committed += max(s.CostUSD, per, pinned)
				continue
			}
			it.State, it.CostUSD = store.ItemDone, it.CostUSD+s.CostUSD
			changed = true
		}
		st.spent += it.CostUSD
		st.committed += it.CostUSD
	}
	return st, changed, nil
}

// stopQueued cancels the campaign's sessions that are queued and have not
// run yet, and puts their repositories back to pending, for their next
// attempt. A session pins settings/models when it first runs, so while
// they do not bound what a session costs, such a session would run with no
// cap. One that ran before (queued again for a retry) keeps the settings
// it pinned and is left alone. A cancel that fails is logged and tried
// again by the next pass. It returns the sessions it cancelled.
func (e *Engine) stopQueued(ctx context.Context, c *store.Campaign) []string {
	queued, err := e.Store.ListSessions(ctx, store.SessionFilter{Campaign: c.ID, Status: store.SessionQueued, Limit: campaignSessionLimit, WithoutDiff: true})
	if err != nil {
		e.Log.Warn("campaign: list its queued sessions", "campaign", c.ID, "err", err)
		return nil
	}
	unstarted := map[string]bool{}
	for _, s := range queued {
		if len(s.Revisions) == 0 {
			unstarted[s.ID] = true
		}
	}
	var stopped []string
	for i := range c.Items {
		it := &c.Items[i]
		if it.State != store.ItemStarted || !unstarted[it.Session()] {
			continue
		}
		// A worker that claims it in the meantime finds it asked to stop.
		if err := e.Store.RequestCancel(ctx, it.Session()); err != nil {
			e.Log.Warn("campaign: cancel a session that has not started", "campaign", c.ID, "session", it.Session(), "err", err)
			continue
		}
		e.CancelledNow(ctx, it.Session())
		stopped = append(stopped, it.Session())
		it.State, it.Error = store.ItemPending, ""
	}
	return stopped
}

func itemOver(state string) bool {
	return state == store.ItemDone || state == store.ItemFailed || state == store.ItemCancelled
}

// startItem submits one repository's session. A session another pass
// enqueued for this attempt (with its dedupe key) but did not record,
// because it stopped before it saved the campaign, is that attempt: it is
// looked up first, so the item records it even when the repository could
// no longer start one (disabled, or no longer allowing the skill).
func (e *Engine) startItem(ctx context.Context, c *store.Campaign, it *store.CampaignItem, snap *config.Snapshot) (*store.Session, error) {
	key := fmt.Sprintf("campaign:%s:%s:%d", c.ID, it.Repo, len(it.Sessions)+1)
	if ses, err := e.attemptSession(ctx, c.ID, it.Repo, key); ses != nil || err != nil {
		return ses, err
	}
	if c.Skill != "" && !snap.SkillAllowed(it.Repo, c.Skill) {
		return nil, rejectf("the repository's entry no longer allows the skill %s", c.Skill)
	}
	inputs := make(map[string]string, len(c.Inputs))
	for k, v := range c.Inputs {
		inputs[k] = v
	}
	ses, err := e.Submit(ctx, store.Request{Surface: "campaign", Kind: store.KindCampaign, Repo: it.Repo, Skill: c.Skill,
		Inputs: inputs, Title: c.Title, Text: c.Task, Campaign: c.ID, DedupeKey: key,
		// An operator created the campaign and one confirmed it, as with
		// POST /sessions, so its sessions may write.
		Actor: store.Actor{ID: c.Author, Email: c.AuthorEmail, Trusted: true}})
	if !errors.Is(err, store.ErrDuplicate) {
		return ses, err
	}
	// Enqueued between the lookup and the submit.
	ses, err = e.attemptSession(ctx, c.ID, it.Repo, key)
	if ses == nil && err == nil {
		err = fmt.Errorf("the session %s was enqueued but is not listed", key)
	}
	return ses, err
}

// attemptSession finds the session of a campaign's repository that has the
// dedupe key of one attempt, or nil.
func (e *Engine) attemptSession(ctx context.Context, id, repo, key string) (*store.Session, error) {
	list, err := e.Store.ListSessions(ctx, store.SessionFilter{Campaign: id, Repo: repo, Limit: campaignSessionLimit, WithoutDiff: true})
	if err != nil {
		return nil, err
	}
	for i := range list {
		if list[i].Request.DedupeKey == key {
			return &list[i], nil
		}
	}
	return nil, nil
}

// ContinueCampaign starts a paused campaign again. After its pilot that
// marks the pilot passed. After it spent what was confirmed, maxCostUSD
// must raise the bound by enough for one more session; it may raise the
// bound after a pilot too. 0 keeps the bound. While settings/models does
// not bound what a session costs, no campaign continues.
func (e *Engine) ContinueCampaign(ctx context.Context, id string, maxCostUSD float64, by store.Actor) (*store.Campaign, error) {
	e.init()
	if maxCostUSD < 0 {
		return nil, rejectf("max_cost_usd cannot be negative")
	}
	var after string
	c, err := e.Store.UpdateCampaign(ctx, id, func(c *store.Campaign) error {
		if c.Status != store.CampaignPaused {
			return rejectf("campaign %s is %s: only a paused campaign is continued", c.ID, c.Status)
		}
		if problem := e.Config.Snapshot("").Models.BoundProblem(); problem != "" {
			return rejectf("%s: the campaign continues once settings/models bounds what a session costs", problem)
		}
		per := e.perSession(c)
		st, _, err := e.refreshItems(ctx, c, per)
		if err != nil {
			return err
		}
		after = c.Paused
		if after == store.PausedCost || maxCostUSD > 0 {
			if need := st.spent + per; maxCostUSD+1e-9 < need {
				return rejectf("the campaign spent $%.2f of the $%.2f confirmed: continue with a max_cost_usd of at least $%.2f, enough for one more session",
					st.spent, c.MaxCostUSD, need)
			}
			c.MaxCostUSD = maxCostUSD
		}
		if after == store.PausedPilot {
			c.PilotPassed = true
		}
		c.Status, c.Paused, c.Problem = store.CampaignRunning, "", ""
		return nil
	})
	if err != nil {
		return nil, err
	}
	e.auditCampaign(ctx, by.ID, "campaign.continue", id, map[string]any{"after": after, "max_cost_usd": c.MaxCostUSD})
	return e.fedCampaign(ctx, c), nil
}

// CancelCampaign stops a campaign: nothing more starts, the repositories
// not started are cancelled, and every open session of the campaign is
// asked to stop. A session that could not be asked does not stop the
// others: the errors are returned together, and cancelling the cancelled
// campaign again asks its open sessions once more.
func (e *Engine) CancelCampaign(ctx context.Context, id string, by store.Actor) (*store.Campaign, error) {
	e.init()
	again := false
	c, err := e.Store.UpdateCampaign(ctx, id, func(c *store.Campaign) error {
		if c.Status == store.CampaignCancelled {
			again = true
			return errUnchanged
		}
		if !store.CampaignOpen(c.Status) {
			return rejectf("campaign %s is %s already", c.ID, c.Status)
		}
		for i := range c.Items {
			if c.Items[i].State == store.ItemPending {
				c.Items[i].State = store.ItemCancelled
			}
		}
		c.Status, c.Paused, c.Problem, c.EndedAt = store.CampaignCancelled, "", "", e.now().UTC()
		return nil
	})
	if errors.Is(err, errUnchanged) {
		c, err = e.Store.GetCampaign(ctx, id)
	}
	if err != nil {
		return nil, err
	}
	// The sessions are listed after the campaign is cancelled: a feeder
	// (on any replica) that started one saved it before it let go of the
	// campaign, and starts nothing after.
	open, err := e.Store.ListSessions(ctx, store.SessionFilter{Campaign: id, Open: true, Limit: campaignSessionLimit, WithoutDiff: true})
	if err != nil {
		return nil, err
	}
	stopped := []string{}
	var errs []error
	for _, s := range open {
		if err := e.Store.RequestCancel(ctx, s.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
			errs = append(errs, fmt.Errorf("ask session %s to stop: %w", s.ID, err))
			continue
		}
		e.CancelledNow(ctx, s.ID)
		stopped = append(stopped, s.ID)
	}
	detail := map[string]any{"sessions": stopped}
	if again {
		detail["again"] = true
	}
	if len(errs) > 0 {
		detail["failed"] = len(errs)
	}
	e.auditCampaign(ctx, by.ID, "campaign.cancel", id, detail)
	if len(errs) > 0 {
		return nil, fmt.Errorf("campaign %s is cancelled, but %d of its sessions could not be asked to stop (cancel it again to retry): %w",
			id, len(errs), errors.Join(errs...))
	}
	return c, nil
}

// RetryCampaign runs again the repositories whose item failed and those
// whose newest session failed, each as its next attempt. The sessions that
// ended since the last pass are noted first, as a pass would. A campaign
// that was done runs again, as does one paused after its pilot (so a
// failed pilot is tried again before the rest); one paused at its cost
// bound stays paused until it is continued.
func (e *Engine) RetryCampaign(ctx context.Context, id string, by store.Actor) (*store.Campaign, error) {
	e.init()
	var repos []string
	c, err := e.Store.UpdateCampaign(ctx, id, func(c *store.Campaign) error {
		repos = nil
		if c.Status == store.CampaignPending || c.Status == store.CampaignCancelled {
			return rejectf("campaign %s is %s: there is nothing to retry", c.ID, c.Status)
		}
		if _, _, err := e.refreshItems(ctx, c, e.perSession(c)); err != nil {
			return err
		}
		failed, err := e.Store.ListSessions(ctx, store.SessionFilter{Campaign: id, Status: store.SessionFailed, Limit: campaignSessionLimit, WithoutDiff: true})
		if err != nil {
			return err
		}
		failedIDs := map[string]bool{}
		for _, s := range failed {
			failedIDs[s.ID] = true
		}
		for i := range c.Items {
			it := &c.Items[i]
			if it.State == store.ItemFailed || (it.State == store.ItemDone && failedIDs[it.Session()]) {
				it.State, it.Error = store.ItemPending, ""
				repos = append(repos, it.Repo)
			}
		}
		if len(repos) == 0 {
			return rejectf("no repository of campaign %s failed: there is nothing to retry", c.ID)
		}
		if c.Status == store.CampaignDone || (c.Status == store.CampaignPaused && c.Paused == store.PausedPilot) {
			c.Status, c.Paused, c.EndedAt = store.CampaignRunning, "", time.Time{}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	e.auditCampaign(ctx, by.ID, "campaign.retry", id, map[string]any{"repos": repos})
	return e.fedCampaign(ctx, c), nil
}

// fedCampaign starts what a running campaign can start now, so whoever
// confirmed or continued it sees its first sessions, and returns the
// campaign as it is then (c when it cannot be read). It waits for a pass
// that holds the campaign.
func (e *Engine) fedCampaign(ctx context.Context, c *store.Campaign) *store.Campaign {
	if c.Status != store.CampaignRunning {
		return c
	}
	if err := e.feedCampaign(ctx, c.ID, true); err != nil {
		e.Log.Warn("campaign: start sessions", "campaign", c.ID, "err", err)
		return c
	}
	if cur, err := e.Store.GetCampaign(ctx, c.ID); err == nil {
		return cur
	}
	return c
}

// campaignLine names the campaign a pull request is part of, with a link
// to its page, in the pull request's description.
func (r *run) campaignLine() string {
	req := r.ses.Request
	if req.Campaign == "" {
		return ""
	}
	title := mdText(firstNonEmpty(req.Title, req.Campaign))
	if r.e.PublicURL == "" {
		return fmt.Sprintf("Part of campaign %s (%s).\n\n", title, req.Campaign)
	}
	u := strings.TrimSuffix(r.e.PublicURL, "/") + "/campaigns/" + url.PathEscape(req.Campaign)
	return fmt.Sprintf("Part of campaign [%s](%s).\n\n", title, u)
}
