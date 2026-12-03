package doctor_test

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/doctor"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
)

// Doctor warns about limits that can never hold anything back.
func TestDoctorLimits(t *testing.T) {
	ctx := context.Background()
	st := memory.New()
	cfg := config.NewManager(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, cfg.Load(ctx))
	boot := &config.Boot{Models: config.Models{Tiers: map[string]config.Tier{"fast": {Provider: "mock", Model: "replay"}, "strong": {Provider: "mock", Model: "replay"}},
		Budgets: config.Budgets{PerDayUSD: 100}}}
	boot.ApplyDefaults()
	require.NoError(t, cfg.Seed(ctx, boot, nil))
	run := func() *doctor.Report { return doctor.Run(ctx, doctor.Deps{Boot: boot, Config: cfg}) }

	assert.Equal(t, doctor.OK, status(run(), "limits"), "no limits is fine")

	const api, web = "forgejo/acme/api", "forgejo/acme/web"
	_, err := cfg.Put(ctx, store.ScopeOrg, config.ObjRepos, config.Repos{Repos: map[string]config.RepoEntry{api: {Enabled: true}}}, "test", "")
	require.NoError(t, err)
	_, err = cfg.Put(ctx, store.ScopeOrg, config.ObjRBAC, config.RBAC{Teams: map[string]config.Team{
		"platform": {Members: []string{"ana@example.com"}, Roles: []string{"operator"}, Repos: []string{api}},
		"idle":     {Members: []string{"ben@example.com"}, Roles: []string{"viewer"}},
	}}, "test", "")
	require.NoError(t, err)

	_, err = cfg.Put(ctx, store.ScopeOrg, config.ObjLimits, config.Limits{
		Teams: map[string]config.Limit{"platform": {PerDayUSD: 20, PerMonthUSD: 300, MaxRunning: 2}},
		Repos: map[string]config.Limit{api: {PerDayUSD: 10, MaxRunning: 1}},
	}, "test", "")
	require.NoError(t, err)
	r := run()
	assert.Equal(t, doctor.OK, status(r, "limits"), detail(r, "limits"))
	assert.Equal(t, "1 team(s), 1 repository(ies) and 0 trigger(s) have limits", detail(r, "limits"))

	_, err = cfg.Put(ctx, store.ScopeOrg, config.ObjLimits, config.Limits{
		Teams: map[string]config.Limit{
			"platform": {PerDayUSD: 400, PerMonthUSD: 300, MaxRunning: 4},
			"idle":     {MaxRunning: 1},
			"ghosts":   {PerDayUSD: 5},
		},
		Repos:    map[string]config.Limit{api: {MaxRunning: 4, PerMonthUSD: 300}, web: {PerDayUSD: 1}},
		Triggers: map[string]config.TriggerLimit{store.KindEval: {MaxRunning: 6}},
	}, "test", "")
	require.NoError(t, err)
	r = run()
	assert.Equal(t, doctor.Warn, status(r, "limits"))
	d := detail(r, "limits")
	for _, want := range []string{
		"team ghosts has limits, but rbac defines no such team",
		"team idle owns no repository",
		"team platform: max_running 4 is not below the 4 workers of this replica",
		"team platform: the daily limit $400.00 is not below the monthly limit $300.00",
		"team platform: the daily limit $400.00 is not below the install's daily cap $100.00",
		"repository forgejo/acme/web has limits but is not enabled",
		"repository forgejo/acme/api: max_running 4 is not below its team platform's 4",
		"repository forgejo/acme/api: per_month_usd 300 is not below its team platform's 300",
		"trigger eval: max_running 6 is not below the 4 workers",
	} {
		assert.Contains(t, d, want)
	}
}
