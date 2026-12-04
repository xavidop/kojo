package core

import (
	"context"

	"github.com/xavidop/kojo/internal/store"
)

// CampaignView reads a campaign and where each of its repositories stands.
func (e *Engine) CampaignView(ctx context.Context, id string) (*store.CampaignView, error) {
	c, err := e.Store.GetCampaign(ctx, id)
	if err != nil {
		return nil, err
	}
	list, err := e.Store.ListSessions(ctx, store.SessionFilter{Campaign: id, Limit: campaignSessionLimit, WithoutDiff: true})
	if err != nil {
		return nil, err
	}
	byID := make(map[string]*store.Session, len(list))
	cost := map[string]float64{}
	for i := range list {
		byID[list[i].ID] = &list[i]
		cost[list[i].Repo] += list[i].CostUSD
	}
	v := &store.CampaignView{Campaign: *c, Totals: store.CampaignTotals{Repos: len(c.Items), ByStatus: map[string]int{}}}
	e.estimateNow(&v.Campaign)
	for _, it := range c.Items {
		row := store.CampaignRow{Repo: it.Repo, Status: it.State, SessionID: it.Session(), CostUSD: cost[it.Repo],
			Attempts: len(it.Sessions), Error: it.Error}
		s, ok := byID[it.Session()]
		switch {
		case ok && it.State != store.ItemPending && it.State != store.ItemFailed:
			row.Status = string(s.Status)
		case it.State == store.ItemStarted:
			row.Status = string(store.SessionQueued)
		}
		if ok {
			if row.Error == "" {
				row.Error = s.Error
			}
			if s.Result != nil {
				row.Outcome = s.Result.Outcome
				row.PR = primaryPR(s.Result, it.Repo)
			}
		}
		if row.PR != nil {
			if pr, err := e.Store.GetPullRequest(ctx, row.PR.Repo, row.PR.Number); err == nil {
				row.PRState = pr.State
			}
			switch row.PRState {
			case store.PRMerged:
				v.Totals.Merged++
			case store.PROpen:
				v.Totals.Open++
			}
		}
		// A session that ended is over before the feeder notes it, and the
		// feeder never notes it in a cancelled campaign.
		if itemOver(it.State) || (it.State == store.ItemStarted && ok && s.Status.Terminal()) {
			v.Totals.Over++
		}
		v.Totals.ByStatus[row.Status]++
		v.Totals.SpentUSD += row.CostUSD
		v.Rows = append(v.Rows, row)
	}
	return v, nil
}

// estimateNow gives a pending campaign the estimate ConfirmCampaign checks
// a confirmation against, worked out from settings/models as they are now:
// the one stored at creation is out of date once they change, and the
// dashboard offers to start a campaign at the bound it shows.
func (e *Engine) estimateNow(c *store.Campaign) {
	if c.Status == store.CampaignPending {
		c.Estimate = campaignEstimate(e.Config.Snapshot(""), len(c.Repos))
	}
}

// primaryPR is the pull request a session opened on repo.
func primaryPR(res *store.SessionResult, repo string) *store.PullRequestLink {
	for i := range res.PullRequests {
		if res.PullRequests[i].Repo == repo {
			l := res.PullRequests[i]
			return &l
		}
	}
	if res.PRNumber > 0 {
		return &store.PullRequestLink{Repo: repo, Number: res.PRNumber, URL: res.PRURL, Branch: res.Branch}
	}
	return nil
}

// Campaigns lists campaigns with their totals but no rows: how many of
// their repositories are over, and what they spent.
func (e *Engine) Campaigns(ctx context.Context, f store.CampaignFilter) ([]store.CampaignView, error) {
	list, err := e.Store.ListCampaigns(ctx, f)
	if err != nil {
		return nil, err
	}
	out := make([]store.CampaignView, 0, len(list))
	for i := range list {
		c := &list[i]
		v := store.CampaignView{Campaign: *c, Totals: store.CampaignTotals{Repos: len(c.Items), ByStatus: map[string]int{}}}
		e.estimateNow(&v.Campaign)
		for _, it := range c.Items {
			v.Totals.ByStatus[it.State]++
			v.Totals.SpentUSD += it.CostUSD
			if itemOver(it.State) {
				v.Totals.Over++
			}
		}
		if c.Status != store.CampaignDone && c.Status != store.CampaignPending {
			// The items hold what their ended sessions cost once the
			// feeder saw them end; it does not visit a cancelled
			// campaign, so that one's sessions are all read.
			f := store.SessionFilter{Campaign: c.ID, Open: c.Status != store.CampaignCancelled, Limit: campaignSessionLimit, WithoutDiff: true}
			if !f.Open {
				v.Totals.SpentUSD = 0
			}
			list, err := e.Store.ListSessions(ctx, f)
			if err != nil {
				return nil, err
			}
			ended := map[string]bool{}
			for _, s := range list {
				v.Totals.SpentUSD += s.CostUSD
				ended[s.ID] = s.Status.Terminal()
			}
			// For the same reason, a cancelled campaign's items still say
			// started after their sessions ended: those are done.
			for _, it := range c.Items {
				if it.State == store.ItemStarted && ended[it.Session()] {
					v.Totals.ByStatus[store.ItemStarted]--
					v.Totals.ByStatus[store.ItemDone]++
					v.Totals.Over++
				}
			}
			if v.Totals.ByStatus[store.ItemStarted] == 0 {
				delete(v.Totals.ByStatus, store.ItemStarted)
			}
		}
		out = append(out, v)
	}
	return out, nil
}
