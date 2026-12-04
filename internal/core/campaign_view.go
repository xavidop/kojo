package core

import (
	"context"

	"github.com/xavidop/kojo/internal/store"
)

// CampaignView is a campaign with where each of its repositories stands,
// read from its sessions and pull requests when asked for, not stored
// twice.
type CampaignView struct {
	*store.Campaign
	Rows   []CampaignRow  `json:"rows,omitempty"`
	Totals CampaignTotals `json:"totals"`
}

// CampaignRow is one repository of a campaign.
type CampaignRow struct {
	Repo string `json:"repo"`
	// Status is the newest session's status (queued, running, waiting,
	// succeeded, failed, cancelled), or the item's state when that has no
	// session (pending, failed, cancelled).
	Status    string  `json:"status"`
	SessionID string  `json:"session_id,omitempty"`
	CostUSD   float64 `json:"cost_usd"`
	// Outcome is the newest session's outcome (draft_pr_opened,
	// no_change, ...).
	Outcome string                 `json:"outcome,omitempty"`
	PR      *store.PullRequestLink `json:"pull_request,omitempty"`
	// PRState is open, merged or closed, as the forge's events last said.
	PRState  string `json:"pr_state,omitempty"`
	Attempts int    `json:"attempts"`
	Error    string `json:"error,omitempty"`
}

// CampaignTotals add up a campaign's repositories.
type CampaignTotals struct {
	Repos int `json:"repos"`
	// ByStatus counts the rows by Status (in a listing, the items by
	// state).
	ByStatus map[string]int `json:"by_status"`
	// Over is how many repositories are done, failed or cancelled.
	Over     int     `json:"over"`
	SpentUSD float64 `json:"spent_usd"`
	// Merged and Open count the campaign's pull requests by state.
	Merged int `json:"merged"`
	Open   int `json:"open"`
}

// CampaignView reads a campaign and where each of its repositories stands.
func (e *Engine) CampaignView(ctx context.Context, id string) (*CampaignView, error) {
	c, err := e.Store.GetCampaign(ctx, id)
	if err != nil {
		return nil, err
	}
	list, err := e.Store.ListSessions(ctx, store.SessionFilter{Campaign: id, Limit: campaignSessionLimit})
	if err != nil {
		return nil, err
	}
	byID := make(map[string]*store.Session, len(list))
	cost := map[string]float64{}
	for i := range list {
		byID[list[i].ID] = &list[i]
		cost[list[i].Repo] += list[i].CostUSD
	}
	v := &CampaignView{Campaign: c, Totals: CampaignTotals{Repos: len(c.Items), ByStatus: map[string]int{}}}
	for _, it := range c.Items {
		row := CampaignRow{Repo: it.Repo, Status: it.State, SessionID: it.Session(), CostUSD: cost[it.Repo],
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
		if itemOver(it.State) {
			v.Totals.Over++
		}
		v.Totals.ByStatus[row.Status]++
		v.Totals.SpentUSD += row.CostUSD
		v.Rows = append(v.Rows, row)
	}
	return v, nil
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
func (e *Engine) Campaigns(ctx context.Context, f store.CampaignFilter) ([]CampaignView, error) {
	list, err := e.Store.ListCampaigns(ctx, f)
	if err != nil {
		return nil, err
	}
	out := make([]CampaignView, 0, len(list))
	for i := range list {
		c := &list[i]
		v := CampaignView{Campaign: c, Totals: CampaignTotals{Repos: len(c.Items), ByStatus: map[string]int{}}}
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
			f := store.SessionFilter{Campaign: c.ID, Open: c.Status != store.CampaignCancelled, Limit: campaignSessionLimit}
			if !f.Open {
				v.Totals.SpentUSD = 0
			}
			list, err := e.Store.ListSessions(ctx, f)
			if err != nil {
				return nil, err
			}
			for _, s := range list {
				v.Totals.SpentUSD += s.CostUSD
			}
		}
		out = append(out, v)
	}
	return out, nil
}
