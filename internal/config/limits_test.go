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

		"max_running on a skill":      `{"skills":{"fix-bug":{"max_running":1}}}`,
		"not a skill name":            `{"skills":{"Fix Bug":{"per_day_usd":5}}}`,
		"skills.default":              `{"skills":{"default":{"per_day_usd":5}}}`,
		"a negative skill limit":      `{"skills":{"fix-bug":{"per_month_usd":-1}}}`,
		"not a person key":            `{"people":{"alice":{"per_day_usd":5}}}`,
		"a person key in upper case":  `{"people":{"Alice@Example.com":{"per_day_usd":5}}}`,
		"a person key with email:":    `{"people":{"email:alice@example.com":{"per_day_usd":5}}}`,
		"a negative person limit":     `{"people":{"github:bo":{"per_day_usd":-1}}}`,
		"a person cap past the bound": `{"people":{"default":{"max_running":10001}}}`,
		"a negative person cap":       `{"people":{"default":{"max_running":-1}}}`,
	} {
		_, err := config.DecodeObject(config.ObjLimits, []byte(body))
		assert.Error(t, err, name)
	}
	_, err := config.DecodeObject(config.ObjLimits, []byte(`{"skills":{"fix-bug":{"max_running":1}}}`))
	assert.ErrorContains(t, err, "a session's skill is often unknown until the orchestrator delegates")
	_, err = config.DecodeObject(config.ObjLimits, []byte(`{"skills":{"default":{"per_day_usd":5}}}`))
	assert.ErrorContains(t, err, `skills: "default" is reserved`)

	v, err := config.DecodeObject(config.ObjLimits, []byte(`{
		"teams": {"platform": {"per_day_usd": 50, "per_month_usd": 800, "max_running": 3}},
		"repos": {"github/acme/api": {"per_month_usd": 300, "max_running": 2}},
		"skills": {"fix-bug": {"per_day_usd": 5, "per_month_usd": 60}},
		"people": {"default": {"per_day_usd": 10, "max_running": 2}, "alice@example.com": {},
			"github:bo": {"per_month_usd": 40}, "token:ci-nightly": {"per_day_usd": 40, "max_running": 4}},
		"triggers": {"eval": {"max_running": 2}}}`))
	require.NoError(t, err)
	l := v.(config.Limits)
	assert.True(t, l.Spends())
	assert.Equal(t, 3, l.Teams["platform"].MaxRunning)
	assert.Equal(t, config.Limit{PerDayUSD: 5, PerMonthUSD: 60}, l.Skills["fix-bug"])
	alice, ok := l.People["alice@example.com"]
	assert.True(t, ok, "an empty entry is kept: it exempts alice from people.default")
	assert.True(t, alice.Empty())
	assert.True(t, config.Limits{Skills: map[string]config.Limit{"fix-bug": {PerDayUSD: 1}}}.Spends())
	assert.True(t, config.Limits{People: map[string]config.Limit{"default": {PerMonthUSD: 1}}}.Spends())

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

	people := config.Limits{People: map[string]config.Limit{
		"default": {MaxRunning: 2}, "alice@example.com": {}, "github:bo": {MaxRunning: 1}, "cy@example.com": {PerDayUSD: 5}}}.Caps(r)
	assert.Equal(t, 2, people.PersonDefault)
	assert.Equal(t, map[string]int{"alice@example.com": 0, "github:bo": 1, "cy@example.com": 0}, people.People,
		"every entry of its own is listed, 0 included: it replaces the default")
	assert.Zero(t, config.Limits{People: map[string]config.Limit{"github:bo": {MaxRunning: 1}}}.Caps(r).PersonDefault)
}

func TestPeopleKeys(t *testing.T) {
	for _, ok := range []string{"alice@example.com", "github:alice", "token:ci-nightly", "bitbucket:557058:9f1c", "slack:u02abcdef"} {
		assert.NoError(t, config.ValidPersonKey(ok), ok)
	}
	for key, says := range map[string]string{
		"Alice@Example.com":       "lower case",
		"GitHub:alice":            "lower case",
		" alice@example.com":      "lower case",
		"email:alice@example.com": `without "email:"`,
		"alice":                   "an email or <surface>:<id>",
		"github:":                 "an email or <surface>:<id>",
		"git hub:alice":           "an email or <surface>:<id>",
		"a@b@c":                   "an email or <surface>:<id>",
		"@example.com":            "an email or <surface>:<id>",
		"":                        "an email or <surface>:<id>",
	} {
		assert.ErrorContains(t, config.ValidPersonKey(key), says, key)
	}
	assert.Equal(t, "github", config.PersonNamespace("github:alice"))
	assert.Equal(t, "token", config.PersonNamespace("token:ci-nightly"))
	assert.Empty(t, config.PersonNamespace("alice@example.com"))
}

func TestPersonLimit(t *testing.T) {
	l := config.Limits{People: map[string]config.Limit{"default": {PerDayUSD: 5, MaxRunning: 2}, "alice@example.com": {}, "github:bo": {PerMonthUSD: 40}}}
	lim, def, ok := l.PersonLimit("alice@example.com")
	assert.True(t, ok)
	assert.False(t, def)
	assert.True(t, lim.Empty(), "an empty entry exempts")
	lim, def, ok = l.PersonLimit("github:bo")
	assert.True(t, ok)
	assert.False(t, def)
	assert.Equal(t, config.Limit{PerMonthUSD: 40}, lim, "an entry replaces the default as a whole")
	lim, def, ok = l.PersonLimit("cy@example.com")
	assert.True(t, ok)
	assert.True(t, def)
	assert.Equal(t, 2, lim.MaxRunning)
	_, _, ok = config.Limits{}.PersonLimit("cy@example.com")
	assert.False(t, ok, "no entry and no default: nothing applies")
	_, _, ok = l.PersonLimit("")
	assert.False(t, ok, "no person, no limit")
}

func TestModelSettingsMonthlyBudget(t *testing.T) {
	tiers := `"tiers":{"fast":{"provider":"mock","model":"replay"},"strong":{"provider":"mock","model":"replay"}}`
	_, err := config.DecodeObject(config.ObjModels, []byte(`{`+tiers+`,"budgets":{"per_month_usd":-1}}`))
	assert.Error(t, err)
	v, err := config.DecodeObject(config.ObjModels, []byte(`{`+tiers+`,"budgets":{"per_month_usd":3000}}`))
	require.NoError(t, err)
	assert.InDelta(t, 3000, v.(config.ModelSettings).Budgets.PerMonthUSD, 1e-9)

	_, err = config.Parse([]byte(`
server: { auth: { tokens: [{ name: ci, token: 0123456789abcdef0123 }] } }
database: { url: postgres://db/kojo }
models:
  tiers: { fast: { provider: anthropic, model: a }, strong: { provider: anthropic, model: b } }
  budgets: { per_month_usd: -1 }
sandbox: { driver: sbx }
`), func(string) (string, bool) { return "", false })
	assert.ErrorContains(t, err, "models.budgets cannot be negative")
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
