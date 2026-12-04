package store

import "time"

// Campaign statuses.
const (
	// CampaignPending waits for a person to confirm the cost bound.
	CampaignPending = "pending"
	// CampaignRunning starts sessions, a few at a time.
	CampaignRunning = "running"
	// CampaignPaused starts nothing until someone continues it: after its
	// pilot, when it spent what was confirmed, or when its sessions' cost
	// is no longer bounded (Campaign.Paused).
	CampaignPaused    = "paused"
	CampaignDone      = "done"
	CampaignCancelled = "cancelled"
)

// Why a campaign is paused.
const (
	PausedPilot = "pilot"
	PausedCost  = "cost"
	// PausedBound: settings/models no longer bounds what a session costs
	// (Campaign.Problem says why).
	PausedBound = "bound"
)

// Campaign item states.
const (
	// ItemPending has no session yet.
	ItemPending = "pending"
	// ItemStarted has a session that is not over; its own status is read
	// from the session.
	ItemStarted = "started"
	// ItemDone has a session that is over, whatever its outcome.
	ItemDone = "done"
	// ItemFailed could not be submitted (Error says why).
	ItemFailed    = "failed"
	ItemCancelled = "cancelled"
)

// Campaign is one task run as one session per repository: the same change
// across many repositories, at a bounded pace, after a person confirmed
// what it can cost.
type Campaign struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	// Task is the request's text each session gets.
	Task string `json:"task"`
	// Skill runs one skill directly; empty lets the orchestrator choose.
	Skill string `json:"skill,omitempty"`
	// Inputs are handed to each session as POST /sessions inputs are.
	Inputs map[string]string `json:"inputs,omitempty"`
	// Selector is what the person asked for; Repos is what it resolved to
	// when the campaign was created, sorted.
	Selector CampaignSelector `json:"selector"`
	Repos    []string         `json:"repos"`
	// Skipped are the repositories the selector matched that cannot run
	// the campaign, with the reason.
	Skipped []CampaignSkip `json:"skipped,omitempty"`
	// MaxParallel bounds the campaign's open sessions.
	MaxParallel int `json:"max_parallel"`
	// Pilot is how many repositories run first; the campaign then pauses
	// for a person to look at their pull requests. 0 means no pilot.
	Pilot int `json:"pilot"`
	// PilotPassed is set when someone continued the campaign after its
	// pilot.
	PilotPassed bool `json:"pilot_passed,omitempty"`
	// Status is pending, running, paused, done or cancelled; Paused says
	// why a paused campaign is paused (pilot, cost or bound), and Problem
	// what keeps the per-session budget from bounding a session (bound).
	Status  string `json:"status"`
	Paused  string `json:"paused,omitempty"`
	Problem string `json:"problem,omitempty"`
	// Estimate is the most the campaign can cost; MaxCostUSD is the bound
	// the person confirmed (raised when continued after a cost pause).
	Estimate   CampaignEstimate `json:"estimate"`
	MaxCostUSD float64          `json:"max_cost_usd,omitempty"`
	// Items are the repositories' progress, in the order of Repos.
	Items []CampaignItem `json:"items"`
	// Author is who created the campaign (the actor ID their sessions
	// carry), AuthorEmail their email when known.
	Author      string    `json:"author"`
	AuthorEmail string    `json:"author_email,omitempty"`
	ConfirmedBy string    `json:"confirmed_by,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	ConfirmedAt time.Time `json:"confirmed_at,omitzero"`
	UpdatedAt   time.Time `json:"updated_at"`
	EndedAt     time.Time `json:"ended_at,omitzero"`
}

// CampaignSelector chooses repositories: a list, a team's repositories and
// the enabled repositories matching a pattern, together.
type CampaignSelector struct {
	Repos []string `json:"repos,omitempty"`
	Team  string   `json:"team,omitempty"`
	// Match is a path.Match pattern over repository IDs, such as
	// github/acme/svc-*.
	Match string `json:"match,omitempty"`
}

// CampaignSkip is a repository the selector matched that the campaign
// leaves out.
type CampaignSkip struct {
	Repo   string `json:"repo"`
	Reason string `json:"reason"`
}

// CampaignEstimate bounds what a campaign costs: each session stops at the
// per-session budget, so the repositories times that budget.
type CampaignEstimate struct {
	PerSessionUSD float64 `json:"per_session_usd"`
	MaxCostUSD    float64 `json:"max_cost_usd"`
	// Problem says why the cost cannot be bounded (no per-session budget, a
	// tier without a price). The campaign cannot be confirmed while it is
	// set.
	Problem string `json:"problem,omitempty"`
}

// CampaignItem is one repository of a campaign.
type CampaignItem struct {
	Repo string `json:"repo"`
	// Sessions are the item's attempts, oldest first.
	Sessions []string `json:"sessions,omitempty"`
	State    string   `json:"state"`
	Error    string   `json:"error,omitempty"`
	// CostUSD is what the item's sessions that are over cost, added up
	// as each ends: with the open sessions' cost, what the campaign spent.
	CostUSD float64 `json:"cost_usd,omitempty"`
}

// Session is the item's newest session, or "".
func (it *CampaignItem) Session() string {
	if len(it.Sessions) == 0 {
		return ""
	}
	return it.Sessions[len(it.Sessions)-1]
}

// CampaignFilter narrows ListCampaigns.
type CampaignFilter struct {
	Status string
	// Before lists campaigns whose ID sorts before it, for paging.
	Before string
	Limit  int // default 50
}

// CampaignOpen reports whether a campaign may still start sessions.
func CampaignOpen(status string) bool {
	return status == CampaignPending || status == CampaignRunning || status == CampaignPaused
}

// CampaignView is a campaign with where each of its repositories stands,
// read from its sessions and pull requests when asked for, not stored
// twice (core.Engine.CampaignView).
type CampaignView struct {
	Campaign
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
	Outcome string           `json:"outcome,omitempty"`
	PR      *PullRequestLink `json:"pull_request,omitempty"`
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
