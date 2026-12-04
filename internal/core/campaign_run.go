package core

import (
	"context"
	"errors"
	"fmt"
	"net/url"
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

// campaignSessionLimit is more sessions than a campaign can have.
const campaignSessionLimit = 100000

// feedCampaigns moves every running campaign on: it notes the sessions
// that ended, pauses a campaign at its pilot or its cost bound, starts the
// next repositories up to the campaign's parallelism, and closes a
// campaign whose repositories are all over. It also closes a paused
// campaign whose last sessions ended. Every replica calls it on the
// scheduler's tick; the campaign's row lock and each start's dedupe key
// make that safe.
func (e *Engine) feedCampaigns(ctx context.Context) error {
	e.init()
	var errs []error
	for _, status := range []string{store.CampaignRunning, store.CampaignPaused} {
		list, err := e.Store.ListCampaigns(ctx, store.CampaignFilter{Status: status, Limit: 1000})
		if err != nil {
			return err
		}
		for _, c := range list {
			if err := e.feedCampaign(ctx, c.ID); err != nil {
				errs = append(errs, fmt.Errorf("campaign %s: %w", c.ID, err))
			}
		}
	}
	return errors.Join(errs...)
}

// feedCampaign is one pass over one campaign. All of it happens inside
// the campaign's update, after reading its status again, so a cancel or a
// pause another replica wrote in the meantime is seen before anything
// starts. A process feeds one campaign at a time.
func (e *Engine) feedCampaign(ctx context.Context, id string) error {
	e.init()
	e.feeding.Lock()
	defer e.feeding.Unlock()
	ctx, cancel := context.WithTimeout(ctx, feedTimeout)
	defer cancel()
	var events []campaignEvent
	_, err := e.Store.UpdateCampaign(ctx, id, func(c *store.Campaign) error {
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
	if errors.Is(err, errUnchanged) {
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
	pending := 0
	for _, it := range c.Items {
		if it.State == store.ItemPending {
			pending++
		}
	}
	if pending == 0 {
		if st.open == 0 {
			c.Status, c.Paused, c.EndedAt = store.CampaignDone, "", e.now().UTC()
			*events = append(*events, campaignEvent{"campaign.done", map[string]any{"spent_usd": st.spent}})
			return true, nil
		}
		return changed, nil
	}
	if c.Status != store.CampaignRunning {
		return changed, nil
	}
	pause := func(why string) (bool, error) {
		c.Status, c.Paused = store.CampaignPaused, why
		*events = append(*events, campaignEvent{"campaign.pause", map[string]any{"reason": why, "spent_usd": st.spent}})
		return true, nil
	}
	if st.spent+1e-9 >= c.MaxCostUSD {
		return pause(store.PausedCost)
	}
	limit := len(c.Items)
	if c.Pilot > 0 && !c.PilotPassed && c.Pilot < len(c.Items) {
		limit = c.Pilot
		over := true
		for _, it := range c.Items[:limit] {
			over = over && itemOver(it.State)
		}
		if over {
			return pause(store.PausedPilot)
		}
	}
	snap := e.Config.Snapshot("")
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
			st.committed += per
			changed = true
		}
	}
	if held && st.open == 0 {
		return pause(store.PausedCost)
	}
	return changed, nil
}

// refreshItems marks done the items whose session ended, adding what the
// session cost to the item, and works out the campaign's open sessions and
// spend. A started item whose session it cannot see yet counts as open.
func (e *Engine) refreshItems(ctx context.Context, c *store.Campaign, per float64) (campaignState, bool, error) {
	var st campaignState
	open, err := e.Store.ListSessions(ctx, store.SessionFilter{Campaign: c.ID, Open: true, Limit: campaignSessionLimit})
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
				st.open++
				st.spent += s.CostUSD
				st.committed += max(s.CostUSD, per)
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

func itemOver(state string) bool {
	return state == store.ItemDone || state == store.ItemFailed || state == store.ItemCancelled
}

// startItem submits one repository's session. A start another pass made
// already (its dedupe key was enqueued, but the campaign was not saved
// after) is found and returned instead.
func (e *Engine) startItem(ctx context.Context, c *store.Campaign, it *store.CampaignItem, snap *config.Snapshot) (*store.Session, error) {
	if c.Skill != "" && !snap.SkillAllowed(it.Repo, c.Skill) {
		return nil, rejectf("the repository's entry no longer allows the skill %s", c.Skill)
	}
	key := fmt.Sprintf("campaign:%s:%s:%d", c.ID, it.Repo, len(it.Sessions)+1)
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
	list, err := e.Store.ListSessions(ctx, store.SessionFilter{Campaign: c.ID, Repo: it.Repo, Limit: campaignSessionLimit})
	if err != nil {
		return nil, err
	}
	for i := range list {
		if list[i].Request.DedupeKey == key {
			return &list[i], nil
		}
	}
	return nil, fmt.Errorf("the session %s was enqueued but is not listed", key)
}

// campaignSessionEnded moves a campaign on as soon as one of its sessions
// ends, instead of at the scheduler's next tick.
func (e *Engine) campaignSessionEnded(ctx context.Context, ses *store.Session) {
	if ses.Request.Campaign == "" {
		return
	}
	if err := e.feedCampaign(ctx, ses.Request.Campaign); err != nil && !errors.Is(err, store.ErrNotFound) {
		e.Log.Warn("campaign: feed after a session ended", "campaign", ses.Request.Campaign, "err", err)
	}
}

// ContinueCampaign starts a paused campaign again. After its pilot that
// marks the pilot passed. After it spent what was confirmed, maxCostUSD
// must raise the bound by enough for one more session; it may raise the
// bound after a pilot too. 0 keeps the bound.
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
		c.Status, c.Paused = store.CampaignRunning, ""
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
		c.Status, c.Paused, c.EndedAt = store.CampaignCancelled, "", e.now().UTC()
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
	open, err := e.Store.ListSessions(ctx, store.SessionFilter{Campaign: id, Open: true, Limit: campaignSessionLimit})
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
		failed, err := e.Store.ListSessions(ctx, store.SessionFilter{Campaign: id, Status: store.SessionFailed, Limit: campaignSessionLimit})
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
// campaign as it is then (c when it cannot be read).
func (e *Engine) fedCampaign(ctx context.Context, c *store.Campaign) *store.Campaign {
	if c.Status != store.CampaignRunning {
		return c
	}
	if err := e.feedCampaign(ctx, c.ID); err != nil {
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
