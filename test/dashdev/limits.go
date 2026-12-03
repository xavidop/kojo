package main

import (
	"context"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
)

// seedLimits gives the demo two teams that own repositories, limits for the
// team platform and for github/acme/api, and two queued sessions the limits
// hold back: the two running sessions of github/acme/api fill both its cap
// and its team's.
func seedLimits(ctx context.Context, st store.Store, cfg *config.Manager) error {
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
		Repos:    map[string]config.Limit{"github/acme/api": {PerMonthUSD: 120, MaxRunning: 2}},
		Triggers: map[string]config.TriggerLimit{store.KindEval: {MaxRunning: 2}},
	}, "ana@acme.test", "limits per team"); err != nil {
		return err
	}
	for _, q := range []struct{ repo, title string }{
		{"github/acme/api", "Rate-limit the export endpoint"},
		{"github/acme/web", "Show the role filter on the users page"},
	} {
		if _, err := st.Enqueue(ctx, store.Request{Surface: "github", Kind: store.KindMention, Repo: q.repo, Title: q.title,
			Text: q.title, Actor: store.Actor{ID: "bo", Trusted: true}, CreatedAt: time.Now().Add(-time.Minute)}); err != nil {
			return err
		}
	}
	return nil
}
