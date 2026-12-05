package main

import (
	"context"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
)

// seedLimits gives the demo two teams that own repositories, limits for the
// team platform and for github/acme/api, for two skills and for people, a
// monthly budget for the install, and three queued sessions the limits hold
// back: the two running sessions of github/acme/api fill both its cap and
// its team's, and ana's running session fills her own cap.
func seedLimits(ctx context.Context, st store.Store, cfg *config.Manager) error {
	models := cfg.Snapshot("").Models
	models.Budgets.PerMonthUSD = 400
	if _, err := cfg.Put(ctx, store.ScopeOrg, config.ObjModels, models, "dev@localhost", "a monthly budget"); err != nil {
		return err
	}
	rbac := cfg.RBAC()
	rbac.Teams = map[string]config.Team{
		"platform": {Members: []string{"ana@acme.test", "bo@acme.test"}, Roles: []string{config.RoleOperator},
			Repos: []string{"github/acme/api", "github/acme/web"}},
		"docs": {Members: []string{"cy@acme.test"}, Roles: []string{config.RoleSkillEdit}, Repos: []string{"github/acme/docs"}},
	}
	if _, err := cfg.Put(ctx, store.ScopeOrg, config.ObjRBAC, rbac, "dev@localhost", "teams own their repositories"); err != nil {
		return err
	}
	if _, err := cfg.Put(ctx, store.ScopeOrg, config.ObjLimits, config.Limits{
		Teams: map[string]config.Limit{
			"platform": {PerDayUSD: 7, PerMonthUSD: 150, MaxRunning: 2},
			"docs":     {PerDayUSD: 5, MaxRunning: 1},
		},
		Repos: map[string]config.Limit{"github/acme/api": {PerMonthUSD: 120, MaxRunning: 2}},
		Skills: map[string]config.Limit{
			"fix-bug":       {PerDayUSD: 4, PerMonthUSD: 60},
			"build-feature": {PerMonthUSD: 80},
		},
		People: map[string]config.Limit{
			config.PeopleDefault: {PerDayUSD: 10, MaxRunning: 2},
			"ana@acme.test":      {PerMonthUSD: 40, MaxRunning: 1},
			"token:ci-nightly":   {PerDayUSD: 25},
		},
		Triggers: map[string]config.TriggerLimit{store.KindEval: {MaxRunning: 2}},
	}, "ana@acme.test", "limits per team"); err != nil {
		return err
	}
	for _, q := range []struct{ repo, title, login, person string }{
		{"github/acme/api", "Rate-limit the export endpoint", "bo", "bo@acme.test"},
		{"github/acme/web", "Show the role filter on the users page", "bo", "bo@acme.test"},
		// Only ana's own cap holds this one: github/acme/docs and its team
		// have nothing running.
		{"github/acme/docs", "Document the export endpoint's rate limit", "ana", "ana@acme.test"},
	} {
		if _, err := st.Enqueue(ctx, store.Request{Surface: "github", Kind: store.KindMention, Repo: q.repo, Title: q.title,
			Text: q.title, Actor: store.Actor{ID: q.login, Trusted: true}, Person: q.person, CreatedAt: time.Now().Add(-time.Minute)}); err != nil {
			return err
		}
	}
	return nil
}
