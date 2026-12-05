package config_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
)

func TestLimitsValidate(t *testing.T) {
	for name, body := range map[string]string{
		"a negative budget":       `{"teams":{"platform":{"per_day_usd":-1}}}`,
		"a negative cap":          `{"repos":{"github/acme/api":{"max_running":-1}}}`,
		"a cap past the bound":    `{"repos":{"github/acme/api":{"max_running":10001}}}`,
		"not a repository":        `{"repos":{"acme/api":{"per_day_usd":5}}}`,
		"an unknown trigger":      `{"triggers":{"nightly":{"max_running":1}}}`,
		"a trigger without a cap": `{"triggers":{"eval":{"max_running":0}}}`,
		"a blank team name":       `{"teams":{" platform":{"max_running":1}}}`,
		"an unknown key":          `{"teams":{"platform":{"per_week_usd":5}}}`,
	} {
		_, err := config.DecodeObject(config.ObjLimits, []byte(body))
		assert.Error(t, err, name)
	}
	v, err := config.DecodeObject(config.ObjLimits, []byte(`{
		"teams": {"platform": {"per_day_usd": 50, "per_month_usd": 800, "max_running": 3}},
		"repos": {"github/acme/api": {"per_month_usd": 300, "max_running": 2}},
		"triggers": {"eval": {"max_running": 2}}}`))
	require.NoError(t, err)
	l := v.(config.Limits)
	assert.True(t, l.Spends())
	assert.Equal(t, 3, l.Teams["platform"].MaxRunning)

	_, err = config.DecodeObject(config.ObjLimits, []byte(`{}`))
	assert.NoError(t, err, "no limits at all is valid")

	_, err = config.DecodeObject(config.ObjLimits, []byte(`{"triggers":{"branch_red":{"max_running":1}}}`))
	assert.NoError(t, err, "a red default branch's fixes can be capped")
}

func TestTeamsOwnRepositories(t *testing.T) {
	r := config.RBAC{Teams: map[string]config.Team{
		"platform": {Members: []string{"ana@example.com"}, Roles: []string{"operator"}, Repos: []string{"github/acme/api", "github/acme/web"}},
		"docs":     {Members: []string{"ben@example.com"}, Roles: []string{"viewer"}, Repos: []string{"github/acme/docs"}},
	}}
	require.NoError(t, r.Validate())
	assert.Equal(t, "platform", r.TeamOf("github/acme/web"))
	assert.Equal(t, "docs", r.TeamOf("github/acme/docs"))
	assert.Empty(t, r.TeamOf("github/acme/other"))
	assert.Empty(t, r.TeamOf(""))

	twice := r
	twice.Teams = map[string]config.Team{"platform": r.Teams["platform"], "docs": {Repos: []string{"github/acme/api"}}}
	assert.ErrorContains(t, twice.Validate(), "github/acme/api belongs to both team docs and team platform")
	bad := config.RBAC{Teams: map[string]config.Team{"x": {Repos: []string{"acme/api"}}}}
	assert.ErrorContains(t, bad.Validate(), `repository "acme/api" is not forge/owner/name`)
	// A team name with a space stays valid: the access screen allows one.
	spaced := config.RBAC{Teams: map[string]config.Team{"skill authors": {Roles: []string{"skill:edit"}}}}
	assert.NoError(t, spaced.Validate())
}

func TestLimitsCaps(t *testing.T) {
	r := config.RBAC{Teams: map[string]config.Team{
		"platform": {Repos: []string{"github/acme/api", "github/acme/web"}},
		"empty":    {},
	}}
	l := config.Limits{
		Teams:    map[string]config.Limit{"platform": {MaxRunning: 2}, "empty": {MaxRunning: 1}, "ghosts": {MaxRunning: 1}, "spender": {PerDayUSD: 5}},
		Repos:    map[string]config.Limit{"github/acme/api": {MaxRunning: 1}, "github/acme/docs": {PerDayUSD: 5}},
		Triggers: map[string]config.TriggerLimit{store.KindEval: {MaxRunning: 1}},
	}
	c := l.Caps(r)
	assert.Equal(t, map[string]int{"github/acme/api": 1}, c.Repos)
	assert.Equal(t, map[string]int{"platform": 2}, c.Teams, "a team that owns no repository, or that rbac lacks, caps nothing")
	assert.Equal(t, map[string]string{"github/acme/api": "platform", "github/acme/web": "platform"}, c.TeamOf)
	assert.Equal(t, map[string]int{store.KindEval: 1}, c.Triggers)
	assert.True(t, config.Limits{}.Caps(r).None())
}

// settings/limits is seeded empty and read from the org's scope.
func TestLimitsAreSeededEmpty(t *testing.T) {
	ctx := context.Background()
	m := config.NewManager(memory.New(), nil)
	require.NoError(t, m.Load(ctx))
	tiers := map[string]config.Tier{"fast": {Provider: "mock", Model: "replay"}, "strong": {Provider: "mock", Model: "replay"}}
	boot := &config.Boot{Models: config.Models{Tiers: tiers}}
	boot.ApplyDefaults()
	require.NoError(t, m.Seed(ctx, boot, nil))
	_, ok := m.Active(store.ScopeOrg, config.ObjLimits)
	require.True(t, ok)
	assert.Equal(t, config.Limits{}, m.Limits())

	_, err := m.Put(ctx, store.ScopeOrg, config.ObjLimits, config.Limits{Repos: map[string]config.Limit{"github/acme/api": {MaxRunning: 1}}}, "admin", "")
	require.NoError(t, err)
	assert.Equal(t, 1, m.Limits().Repos["github/acme/api"].MaxRunning)
}
