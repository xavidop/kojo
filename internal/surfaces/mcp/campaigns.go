package mcp

import (
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/xavidop/kojo/internal/client"
)

// CampaignsInput filters the campaign listing.
type CampaignsInput struct {
	Status string `json:"status,omitempty" jsonschema:"pending, running, paused, done or cancelled; empty lists all"`
	Limit  int    `json:"limit,omitempty" jsonschema:"the most campaigns to list, newest first; default 50"`
}

// CampaignCreateInput is a new campaign.
type CampaignCreateInput struct {
	Title       string            `json:"title,omitempty" jsonschema:"a short name, one line of at most 200 characters; default the task's first line, or the skill"`
	Task        string            `json:"task,omitempty" jsonschema:"what each repository's session is asked to do; a campaign needs a task, a skill or both"`
	Skill       string            `json:"skill,omitempty" jsonschema:"run this skill directly; empty lets the orchestrator choose"`
	Inputs      map[string]string `json:"inputs,omitempty" jsonschema:"named values for the skill, as kojo_run takes them"`
	Repos       []string          `json:"repos,omitempty" jsonschema:"repositories as forge/owner/name"`
	Team        string            `json:"team,omitempty" jsonschema:"a team of the rbac object: its repositories"`
	Match       string            `json:"match,omitempty" jsonschema:"a pattern over enabled repositories, such as github/acme/svc-* (* does not cross a /)"`
	MaxParallel *int              `json:"max_parallel,omitempty" jsonschema:"how many of its sessions may be open at once, 1 to 50; default 5"`
	Pilot       *int              `json:"pilot,omitempty" jsonschema:"how many repositories run first before the campaign pauses for a person; default 3, 0 for none"`
}

// CampaignCostInput confirms or continues a campaign with a cost bound.
type CampaignCostInput struct {
	ID         string  `json:"id" jsonschema:"the campaign's ID"`
	MaxCostUSD float64 `json:"max_cost_usd,omitempty" jsonschema:"the cost bound you agree to: to confirm, at least the campaign's estimate.max_cost_usd; to continue after a cost pause, enough for what it spent and one more session; 0 keeps it when continuing after a pilot"`
}

// addCampaignTools registers the tools of campaigns: one task run as one
// session per repository.
func addCampaignTools(s *sdk.Server, c *client.Client) {
	add(s, c, "kojo_campaigns", "List campaigns", "List campaigns, newest first: each with its status, its repositories' progress and what it spent.", reads,
		func(in CampaignsInput) call {
			return call{method: "GET", path: "/campaigns", query: query("status", in.Status, "limit", num(in.Limit))}
		})
	add(s, c, "kojo_campaign", "Show a campaign", "Show a campaign and where each of its repositories stands: the newest session, its status and cost, the pull request it opened and whether that is open, merged or closed.", reads,
		func(in IDInput) call { return call{method: "GET", path: "/campaigns/" + seg(in.ID)} })
	add(s, c, "kojo_campaign_create", "Create a campaign", "Create a campaign: the same task run as one session per repository, chosen by list, team and pattern together. Nothing runs yet: the answer lists the repositories, the ones skipped and why, and the most it can cost (estimate.max_cost_usd), which kojo_campaign_confirm needs. Needs the operator role.", adds,
		func(in CampaignCreateInput) call {
			body := map[string]any{"title": in.Title, "task": in.Task, "skill": in.Skill, "inputs": in.Inputs,
				"repos": in.Repos, "team": in.Team, "match": in.Match}
			if in.MaxParallel != nil {
				body["max_parallel"] = *in.MaxParallel
			}
			if in.Pilot != nil {
				body["pilot"] = *in.Pilot
			}
			return call{method: "POST", path: "/campaigns", body: body}
		})
	add(s, c, "kojo_campaign_confirm", "Confirm a campaign", "Start a pending campaign: its sessions open pull requests. Pass the cost bound its estimate reports; nothing starts if the bound is now higher. Needs the operator role.", launches,
		func(in CampaignCostInput) call {
			return call{method: "POST", path: "/campaigns/" + seg(in.ID) + "/confirm", body: map[string]any{"max_cost_usd": in.MaxCostUSD}}
		})
	add(s, c, "kojo_campaign_continue", "Continue a campaign", "Start a paused campaign again: after its pilot, the rest of its repositories; after it spent what was confirmed, with a higher max_cost_usd. Needs the operator role.", launches,
		func(in CampaignCostInput) call {
			return call{method: "POST", path: "/campaigns/" + seg(in.ID) + "/continue", body: map[string]any{"max_cost_usd": in.MaxCostUSD}}
		})
	add(s, c, "kojo_campaign_cancel", "Cancel a campaign", "Cancel a campaign: nothing more starts, and its open sessions are asked to stop. Pull requests already opened stay. Needs the operator role.", changes,
		func(in IDInput) call { return call{method: "POST", path: "/campaigns/" + seg(in.ID) + "/cancel"} })
	add(s, c, "kojo_campaign_retry", "Retry a campaign's failures", "Run again the repositories of a campaign that failed, each as its next attempt. Needs the operator role.", launches,
		func(in IDInput) call { return call{method: "POST", path: "/campaigns/" + seg(in.ID) + "/retry"} })
}
