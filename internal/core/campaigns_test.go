package core_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
	"github.com/xavidop/kojo/internal/surfaces/forge/forgetest"
)

// campaignRepo is the ID of repository n of the campaign fixture.
func campaignRepo(n int) string { return fmt.Sprintf("forgejo/acme/r%d", n) }

const bumpSkill = `---
name: bump
description: Move to logger v3.
model_tier: fast
tools: [read_file, edit_file]
---

Move the repository to logger v3.
`

const bumpGoals = `max_attempts: 1
constraints:
  max_changed_lines: 5
`

const bumpRecordings = `
- purpose: subagent:bump
  turns:
    - tool_calls:
        - { name: edit_file, input: { path: version.txt, old_string: "logger v2", new_string: "logger v3" } }
    - text: "Moved to logger v3."
`

// campaignFixture is n repositories, forgejo/acme/r1 to rn, on one forge,
// each a git directory to clone from with the same file. All are enabled;
// the team platform owns r1 and r2. A session costs nothing unless a test
// says otherwise, and the per-session budget is $2.
type campaignFixture struct {
	f *refForge
	h *harness
}

func newCampaignFixture(t *testing.T, n int) *campaignFixture {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed: the campaign tests did not run")
	}
	fake := forgetest.New("forgejo")
	cf := &campaignFixture{f: &refForge{Fake: fake, clones: map[string]string{}}}
	files := map[string]string{"version.txt": "logger v2\n"}
	repos := map[string]config.RepoEntry{}
	for i := 1; i <= n; i++ {
		p := fmt.Sprintf("acme/r%d", i)
		r := fake.AddRepo(p, "main", files)
		fake.SetPermission(r, "ana", forge.PermissionWrite)
		dir := t.TempDir()
		writeFiles(t, dir, files)
		git(t, dir, "init", "-q", "-b", "main")
		git(t, dir, "add", "-A")
		git(t, dir, "commit", "-q", "-m", "init")
		cf.f.clones[p] = dir
		repos[campaignRepo(i)] = config.RepoEntry{Enabled: true}
	}
	cf.h = newHarness(t, bumpRecordings, map[string]forge.Forge{"forgejo": cf.f}, nil)
	cf.h.putSkill("bump", map[string]string{"SKILL.md": bumpSkill, "goals.yaml": bumpGoals})
	putRepos(t, cf.h, repos)
	ctx := context.Background()
	_, err := cf.h.cfg.Put(ctx, store.ScopeOrg, config.ObjRBAC, config.RBAC{Users: map[string][]string{"ana@example.com": {"operator"}},
		Teams: map[string]config.Team{"platform": {Members: []string{"ana@example.com"}, Roles: []string{"operator"},
			Repos: []string{campaignRepo(1), campaignRepo(2)}}}}, "test", "")
	require.NoError(t, err)
	cf.budget(t, 2)
	return cf
}

// budget sets the per-session budget; 0 removes it.
func (cf *campaignFixture) budget(t *testing.T, perSession float64) {
	t.Helper()
	_, err := cf.h.cfg.Put(context.Background(), store.ScopeOrg, config.ObjModels,
		config.ModelSettings{Tiers: tiers(), Budgets: config.Budgets{PerSessionUSD: perSession}}, "test", "")
	require.NoError(t, err)
}

var operator = store.Actor{ID: "ana@example.com", Email: "ana@example.com", Trusted: true}

func intp(n int) *int { return &n }

func (cf *campaignFixture) create(t *testing.T, spec core.CampaignSpec) *store.Campaign {
	t.Helper()
	if spec.Task == "" {
		spec.Task = "Move to logger v3."
	}
	c, err := cf.h.engine.CreateCampaign(context.Background(), spec, operator)
	require.NoError(t, err)
	return c
}

func auditActions(t *testing.T, h *harness, target string) []string {
	t.Helper()
	list, err := h.store.ListAudit(context.Background(), store.AuditFilter{Limit: 1000})
	require.NoError(t, err)
	var out []string
	for i := len(list) - 1; i >= 0; i-- {
		if list[i].Target == target {
			out = append(out, list[i].Action)
		}
	}
	return out
}

func TestCampaignChoosesRepositoriesByListTeamAndPattern(t *testing.T) {
	cf := newCampaignFixture(t, 7)
	ctx := context.Background()
	repos := map[string]config.RepoEntry{
		"forgejo/acme/off":    {Enabled: false},
		"forgejo/acme/narrow": {Enabled: true, Skills: []string{"triage"}},
	}
	for i := 1; i <= 7; i++ {
		repos[campaignRepo(i)] = config.RepoEntry{Enabled: true}
	}
	putRepos(t, cf.h, repos)

	// The list, the team and the pattern together; r1 is in all three and
	// r2 in the team and the pattern, and each is there once.
	c := cf.create(t, core.CampaignSpec{Repos: []string{campaignRepo(3), campaignRepo(1), "forgejo/acme/off"},
		Team: "platform", Match: "forgejo/acme/r[1256]"})
	assert.Equal(t, []string{campaignRepo(1), campaignRepo(2), campaignRepo(3), campaignRepo(5), campaignRepo(6)}, c.Repos,
		"each repository once, sorted")
	assert.Equal(t, []store.CampaignSkip{{Repo: "forgejo/acme/off", Reason: "repository is not enabled"}}, c.Skipped)
	require.Len(t, c.Items, 5)
	for _, it := range c.Items {
		assert.Equal(t, store.ItemPending, it.State)
	}
	assert.Equal(t, store.CampaignPending, c.Status)
	assert.Equal(t, core.DefaultCampaignPilot, c.Pilot)
	assert.Equal(t, core.DefaultCampaignMaxParallel, c.MaxParallel)
	assert.Equal(t, "Move to logger v3.", c.Title, "the task's first line when no title is given")
	assert.Equal(t, "ana@example.com", c.Author)

	// A pattern picks enabled repositories only; a skill a repository's
	// entry does not allow skips it with the reason.
	c = cf.create(t, core.CampaignSpec{Match: "forgejo/acme/*", Skill: "bump", Title: "Logger v3"})
	assert.Len(t, c.Repos, 7)
	assert.Equal(t, []store.CampaignSkip{{Repo: "forgejo/acme/narrow", Reason: "the repository's entry does not allow the skill bump"}}, c.Skipped)
	assert.Equal(t, "Logger v3", c.Title)

	got, err := cf.h.store.GetCampaign(ctx, c.ID)
	require.NoError(t, err)
	assert.Equal(t, c.Repos, got.Repos, "the campaign is stored")
	assert.Equal(t, []string{"campaign.create"}, auditActions(t, cf.h, c.ID))
}

func TestCampaignRefusesWhatItCannotRun(t *testing.T) {
	cf := newCampaignFixture(t, 2)
	ctx := context.Background()
	refused := func(spec core.CampaignSpec, msg string) {
		t.Helper()
		if spec.Task == "" {
			spec.Task = "x"
		}
		_, err := cf.h.engine.CreateCampaign(ctx, spec, operator)
		require.ErrorIs(t, err, core.ErrRejected)
		assert.Contains(t, err.Error(), msg)
	}
	refused(core.CampaignSpec{Task: " "}, "needs a task")
	refused(core.CampaignSpec{}, "choose the repositories")
	refused(core.CampaignSpec{Repos: []string{"forgejo/acme/off"}}, "no repository the selection matches can run")
	refused(core.CampaignSpec{Match: "gitlab/*/*"}, "matches no repository")
	refused(core.CampaignSpec{Team: "nobody"}, "rbac defines no team nobody")
	refused(core.CampaignSpec{Match: "forgejo/acme/[r"}, "not valid")
	refused(core.CampaignSpec{Repos: []string{"not a repo"}}, "")
	refused(core.CampaignSpec{Team: "platform", Inputs: map[string]string{"KOJO_FIXTURE": "x"}}, "KOJO_")
	refused(core.CampaignSpec{Team: "platform", MaxParallel: intp(0)}, "max_parallel")
	refused(core.CampaignSpec{Team: "platform", MaxParallel: intp(51)}, "max_parallel")
	refused(core.CampaignSpec{Team: "platform", Pilot: intp(-1)}, "pilot")
	// The title goes into every pull request's description, uncut.
	refused(core.CampaignSpec{Team: "platform", Title: strings.Repeat("é", core.MaxCampaignTitle+1)}, "at most 200")
	refused(core.CampaignSpec{Team: "platform", Title: "Logger v3\n\nFixes #1"}, "one line")
	refused(core.CampaignSpec{Team: "platform", Title: "Logger\tv3"}, "one line")

	// More than 500 repositories.
	many := map[string]config.RepoEntry{}
	for i := 0; i < core.MaxCampaignRepos+1; i++ {
		many[fmt.Sprintf("forgejo/acme/m%03d", i)] = config.RepoEntry{Enabled: true}
	}
	putRepos(t, cf.h, many)
	refused(core.CampaignSpec{Match: "forgejo/acme/m*"}, "more than the 500")

	list, err := cf.h.store.ListCampaigns(ctx, store.CampaignFilter{})
	require.NoError(t, err)
	assert.Empty(t, list, "nothing refused is stored")

	// The bounds themselves are allowed, and a pilot of 0 means none.
	putRepos(t, cf.h, map[string]config.RepoEntry{campaignRepo(1): {Enabled: true}})
	c := cf.create(t, core.CampaignSpec{Repos: []string{campaignRepo(1)}, MaxParallel: intp(50), Pilot: intp(0)})
	assert.Equal(t, 50, c.MaxParallel)
	assert.Equal(t, 0, c.Pilot)
	long := strings.Repeat("é", core.MaxCampaignTitle)
	c = cf.create(t, core.CampaignSpec{Repos: []string{campaignRepo(1)}, Title: "  " + long + " "})
	assert.Equal(t, long, c.Title, "200 characters, trimmed")
}

func TestCampaignCostBoundAndConfirm(t *testing.T) {
	cf := newCampaignFixture(t, 3)
	ctx := context.Background()
	spec := core.CampaignSpec{Match: "forgejo/acme/r*", Pilot: intp(0)}

	// Without a per-session budget nothing bounds the cost.
	cf.budget(t, 0)
	c := cf.create(t, spec)
	assert.Contains(t, c.Estimate.Problem, "no per-session budget")
	_, err := cf.h.engine.ConfirmCampaign(ctx, c.ID, 100, operator)
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), "no per-session budget")

	// A tier without a price is not bounded either.
	_, err = cf.h.cfg.Put(ctx, store.ScopeOrg, config.ObjModels, config.ModelSettings{Tiers: map[string]config.Tier{
		"fast": {Provider: "mock", Model: "replay"}, "strong": tiers()["strong"]}, Budgets: config.Budgets{PerSessionUSD: 2}}, "test", "")
	require.NoError(t, err)
	c = cf.create(t, spec)
	assert.Contains(t, c.Estimate.Problem, "the tier fast has no price")

	// Priced: three repositories at $2 each.
	cf.budget(t, 2)
	c = cf.create(t, spec)
	assert.Empty(t, c.Estimate.Problem)
	assert.InDelta(t, 2, c.Estimate.PerSessionUSD, 1e-9)
	assert.InDelta(t, 6, c.Estimate.MaxCostUSD, 1e-9)

	_, err = cf.h.engine.ConfirmCampaign(ctx, c.ID, 5.99, operator)
	require.ErrorIs(t, err, core.ErrRejected, "the person must have seen the bound")
	assert.Contains(t, err.Error(), "$6.00")
	_, err = cf.h.engine.ConfirmCampaign(ctx, "cmp_missing", 6, operator)
	require.ErrorIs(t, err, store.ErrNotFound)

	bob := store.Actor{ID: "bob@example.com", Email: "bob@example.com", Trusted: true}
	confirmed, err := cf.h.engine.ConfirmCampaign(ctx, c.ID, 6, bob)
	require.NoError(t, err)
	assert.Equal(t, store.CampaignRunning, confirmed.Status)
	assert.Equal(t, "bob@example.com", confirmed.ConfirmedBy)
	assert.False(t, confirmed.ConfirmedAt.IsZero())
	assert.InDelta(t, 6, confirmed.MaxCostUSD, 1e-9)

	_, err = cf.h.engine.ConfirmCampaign(ctx, c.ID, 6, bob)
	require.ErrorIs(t, err, core.ErrRejected, "only a pending campaign is confirmed")
	assert.Contains(t, err.Error(), "only a pending campaign")

	actions := auditActions(t, cf.h, c.ID)
	require.GreaterOrEqual(t, len(actions), 2)
	assert.Equal(t, []string{"campaign.create", "campaign.confirm"}, actions[:2])
	entries, err := cf.h.store.ListAudit(ctx, store.AuditFilter{Action: "campaign.confirm"})
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "bob@example.com", entries[0].Actor)
	var detail map[string]any
	require.NoError(t, json.Unmarshal(entries[0].Detail, &detail))
	assert.InDelta(t, 6, detail["max_cost_usd"], 1e-9)
}

// A pending campaign shows the estimate a confirmation is checked against
// now, not the one of its creation: settings/models may have been fixed or
// changed since, and the dashboard's start button sends the bound it shows.
func TestPendingCampaignShowsTheEstimateOfNow(t *testing.T) {
	cf := newCampaignFixture(t, 3)
	ctx := context.Background()

	cf.budget(t, 0)
	c := cf.create(t, core.CampaignSpec{Match: "forgejo/acme/r*", Pilot: intp(0)})
	require.Contains(t, c.Estimate.Problem, "no per-session budget")

	estimates := func() []store.CampaignEstimate {
		t.Helper()
		v, err := cf.h.engine.CampaignView(ctx, c.ID)
		require.NoError(t, err)
		list, err := cf.h.engine.Campaigns(ctx, store.CampaignFilter{})
		require.NoError(t, err)
		require.Len(t, list, 1)
		return []store.CampaignEstimate{v.Estimate, list[0].Estimate}
	}

	// The budget is set after the campaign was made: it can start now.
	cf.budget(t, 2)
	for _, est := range estimates() {
		assert.Empty(t, est.Problem)
		assert.InDelta(t, 2, est.PerSessionUSD, 1e-9)
		assert.InDelta(t, 6, est.MaxCostUSD, 1e-9)
	}

	// The budget went up: the bound shown is the one confirm asks for.
	cf.budget(t, 3)
	for _, est := range estimates() {
		assert.InDelta(t, 9, est.MaxCostUSD, 1e-9)
	}
	_, err := cf.h.engine.ConfirmCampaign(ctx, c.ID, estimates()[0].MaxCostUSD, operator)
	require.NoError(t, err)

	// Once confirmed, the estimate is the one the person agreed to.
	cf.budget(t, 4)
	for _, est := range estimates() {
		assert.InDelta(t, 9, est.MaxCostUSD, 1e-9)
	}
}
