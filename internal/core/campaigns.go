package core

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
)

// Bounds of a campaign.
const (
	DefaultCampaignPilot       = 3
	DefaultCampaignMaxParallel = 5
	MaxCampaignParallel        = 50
	MaxCampaignRepos           = 500
	// MaxCampaignTitle is in characters. The title is in every pull
	// request's description, in the part that is never cut.
	MaxCampaignTitle = 200
)

// CampaignSpec is what a person asks a campaign to do: a task, and the
// repositories to do it in, chosen by list, team or pattern.
type CampaignSpec struct {
	Title  string            `json:"title"`
	Task   string            `json:"task"`
	Skill  string            `json:"skill,omitempty"`
	Inputs map[string]string `json:"inputs,omitempty"`
	Repos  []string          `json:"repos,omitempty"`
	Team   string            `json:"team,omitempty"`
	Match  string            `json:"match,omitempty"`
	// MaxParallel and Pilot are DefaultCampaignMaxParallel and
	// DefaultCampaignPilot when nil.
	MaxParallel *int `json:"max_parallel,omitempty"`
	Pilot       *int `json:"pilot,omitempty"`
}

func rejectf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrRejected, fmt.Sprintf(format, args...))
}

// CreateCampaign resolves a campaign's repositories, bounds what it can
// cost, and stores it pending: nothing runs until a person confirms the
// bound (ConfirmCampaign). Errors that wrap ErrRejected are the caller's.
func (e *Engine) CreateCampaign(ctx context.Context, spec CampaignSpec, author store.Actor) (*store.Campaign, error) {
	e.init()
	spec.Task, spec.Skill, spec.Title = strings.TrimSpace(spec.Task), strings.TrimSpace(spec.Skill), strings.TrimSpace(spec.Title)
	if spec.Task == "" && spec.Skill == "" {
		return nil, rejectf("a campaign needs a task or a skill")
	}
	if n := utf8.RuneCountInString(spec.Title); n > MaxCampaignTitle {
		return nil, rejectf("the title has %d characters: a campaign title has at most %d", n, MaxCampaignTitle)
	}
	if strings.ContainsFunc(spec.Title, unicode.IsControl) {
		return nil, rejectf("the title must be one line of text, without line breaks or control characters")
	}
	for k := range spec.Inputs {
		if strings.HasPrefix(k, "KOJO_") {
			return nil, rejectf("inputs starting with KOJO_ are reserved")
		}
	}
	maxParallel, pilot := DefaultCampaignMaxParallel, DefaultCampaignPilot
	if spec.MaxParallel != nil {
		maxParallel = *spec.MaxParallel
	}
	if spec.Pilot != nil {
		pilot = *spec.Pilot
	}
	if maxParallel < 1 || maxParallel > MaxCampaignParallel {
		return nil, rejectf("max_parallel is %d: it must be between 1 and %d", maxParallel, MaxCampaignParallel)
	}
	if pilot < 0 || pilot > MaxCampaignRepos {
		return nil, rejectf("pilot is %d: it must be between 0 (no pilot) and %d", pilot, MaxCampaignRepos)
	}
	snap := e.Config.Snapshot("")
	sel := store.CampaignSelector{Repos: spec.Repos, Team: strings.TrimSpace(spec.Team), Match: strings.TrimSpace(spec.Match)}
	repos, skipped, err := resolveCampaign(sel, spec.Skill, snap)
	if err != nil {
		return nil, err
	}
	switch {
	case len(repos) == 0 && len(skipped) == 0:
		return nil, rejectf("the selection matches no repository")
	case len(repos) == 0:
		why := make([]string, 0, len(skipped))
		for _, s := range skipped {
			why = append(why, s.Repo+": "+s.Reason)
		}
		return nil, rejectf("no repository the selection matches can run the campaign (%s)", strings.Join(why, "; "))
	case len(repos) > MaxCampaignRepos:
		return nil, rejectf("the selection matches %d repositories, more than the %d a campaign may have", len(repos), MaxCampaignRepos)
	}
	title := spec.Title
	if title == "" {
		title = store.SessionTitle(store.Request{Text: spec.Task, Skill: spec.Skill})
	}
	c := &store.Campaign{Title: title, Task: spec.Task, Skill: spec.Skill, Inputs: spec.Inputs, Selector: sel,
		Repos: repos, Skipped: skipped, MaxParallel: maxParallel, Pilot: pilot, Status: store.CampaignPending,
		Estimate: campaignEstimate(snap, len(repos)), Author: author.ID, AuthorEmail: author.Email}
	for _, r := range repos {
		c.Items = append(c.Items, store.CampaignItem{Repo: r, State: store.ItemPending})
	}
	if err := e.Store.CreateCampaign(ctx, c); err != nil {
		return nil, err
	}
	e.auditCampaign(ctx, author.ID, "campaign.create", c.ID, map[string]any{"repos": len(repos), "skipped": len(skipped),
		"skill": c.Skill, "max_cost_usd": c.Estimate.MaxCostUSD})
	return c, nil
}

// resolveCampaign turns a selector into the repositories a campaign runs
// on, sorted, and the ones it matched that cannot run it. A repository the
// list, the team and the pattern all name is there once.
func resolveCampaign(sel store.CampaignSelector, skill string, snap *config.Snapshot) ([]string, []store.CampaignSkip, error) {
	if len(sel.Repos) == 0 && sel.Team == "" && sel.Match == "" {
		return nil, nil, rejectf("choose the repositories: a list, a team or a pattern")
	}
	want := map[string]bool{}
	for _, r := range sel.Repos {
		r = strings.TrimSpace(r)
		if _, err := skills.ParseRepoID(r); err != nil {
			return nil, nil, rejectf("%v", err)
		}
		want[r] = true
	}
	if sel.Team != "" {
		t, ok := snap.RBAC.Teams[sel.Team]
		if !ok {
			return nil, nil, rejectf("rbac defines no team %s", sel.Team)
		}
		for _, r := range t.Repos {
			want[r] = true
		}
	}
	if sel.Match != "" {
		if _, err := path.Match(sel.Match, ""); err != nil {
			return nil, nil, rejectf("the pattern %q is not valid: %v", sel.Match, err)
		}
		for id, entry := range snap.Repos.Repos {
			if ok, _ := path.Match(sel.Match, id); ok && entry.Enabled {
				want[id] = true
			}
		}
	}
	ids := make([]string, 0, len(want))
	for id := range want {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var repos []string
	var skipped []store.CampaignSkip
	for _, id := range ids {
		switch {
		case !snap.RepoEnabled(id):
			skipped = append(skipped, store.CampaignSkip{Repo: id, Reason: "repository is not enabled"})
		case skill != "" && !snap.SkillAllowed(id, skill):
			skipped = append(skipped, store.CampaignSkip{Repo: id, Reason: fmt.Sprintf("the repository's entry does not allow the skill %s", skill)})
		default:
			repos = append(repos, id)
		}
	}
	return repos, skipped, nil
}

// campaignEstimate bounds what n sessions cost: each stops at the
// per-session budget. It cannot be bounded without a per-session budget,
// or when a tier has no price: a campaign's sessions may use any tier (the
// orchestrator, the skills it delegates to, the critic's judge, the risk
// classifier).
func campaignEstimate(snap *config.Snapshot, n int) store.CampaignEstimate {
	per := snap.Models.Budgets.PerSessionUSD
	return store.CampaignEstimate{PerSessionUSD: per, MaxCostUSD: float64(n) * per, Problem: snap.Models.BoundProblem()}
}

// ConfirmCampaign starts a pending campaign. maxCostUSD is the bound the
// person confirming saw: it must cover the estimate as it is now, which is
// worked out again (the budget may have changed since).
func (e *Engine) ConfirmCampaign(ctx context.Context, id string, maxCostUSD float64, by store.Actor) (*store.Campaign, error) {
	e.init()
	snap := e.Config.Snapshot("")
	c, err := e.Store.UpdateCampaign(ctx, id, func(c *store.Campaign) error {
		if c.Status != store.CampaignPending {
			return rejectf("campaign %s is %s: only a pending campaign is confirmed", c.ID, c.Status)
		}
		est := campaignEstimate(snap, len(c.Repos))
		switch {
		case est.Problem != "":
			return rejectf("%s", est.Problem)
		case maxCostUSD+1e-9 < est.MaxCostUSD:
			return rejectf("the campaign costs at most $%.2f, more than the $%.2f confirmed", est.MaxCostUSD, maxCostUSD)
		}
		c.Estimate, c.MaxCostUSD = est, maxCostUSD
		c.Status, c.ConfirmedBy, c.ConfirmedAt = store.CampaignRunning, by.ID, e.now().UTC()
		return nil
	})
	if err != nil {
		return nil, err
	}
	e.auditCampaign(ctx, by.ID, "campaign.confirm", c.ID, map[string]any{"max_cost_usd": maxCostUSD})
	return e.fedCampaign(ctx, c), nil
}

func (e *Engine) auditCampaign(ctx context.Context, actor, action, id string, detail map[string]any) {
	d, _ := json.Marshal(detail)
	if err := e.Store.AppendAudit(context.WithoutCancel(ctx), store.AuditEntry{Actor: actor, Action: action, Target: id, Detail: d}); err != nil {
		e.Log.Error("audit write failed", "action", action, "campaign", id, "err", err)
	}
}
