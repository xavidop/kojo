package doctor

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/skills"
)

// limitsEnv is what checkLimits reads.
type limitsEnv struct {
	lim     config.Limits
	rbac    config.RBAC
	snap    *config.Snapshot
	workers int
	// skillKnown reports whether a skill of that name resolves for the org
	// or an enabled repository; nil leaves skill names unchecked.
	skillKnown func(string) bool
	// surfaces are the namespaces a person key can have on this install:
	// the forges, chats and trackers, and token. Empty leaves namespaces
	// unchecked.
	surfaces []string
}

// checkLimits looks at settings/limits for limits that can never hold
// anything back: limits of a team rbac does not define or that owns no
// repository, of a repository that is not enabled, of a skill no scope
// resolves, of a person key no session is recorded under (a namespace that
// is not a surface here, a login identities link to an email), a cap on
// running sessions that is not below this replica's workers, and a limit
// that a tighter one is always reached before (a daily limit not below the
// monthly one, a repository's not below its team's, a daily limit not below
// the install's). It also notes a person allowed more than people.default,
// which is allowed but worth seeing. It returns the status and the detail of
// the "limits" check.
func checkLimits(env limitsEnv) (status, detail string) {
	lim, rbac, snap, workers := env.lim, env.rbac, env.snap, env.workers
	var found []string
	note := func(format string, a ...any) { found = append(found, fmt.Sprintf(format, a...)) }
	install := snap.Models.Budgets.PerDayUSD
	if month := snap.Models.Budgets.PerMonthUSD; install > 0 && month > 0 && install >= month {
		note("install: the daily cap $%.2f is not below the monthly cap $%.2f, so the monthly one is always reached first", install, month)
	}
	capAboveWorkers := func(where string, n int) {
		if workers > 0 && n >= workers {
			note("%s: max_running %d is not below the %d workers of this replica, so with one replica it holds nothing back", where, n, workers)
		}
	}
	dayMonth := func(where string, l config.Limit) {
		if l.PerDayUSD > 0 && l.PerMonthUSD > 0 && l.PerDayUSD >= l.PerMonthUSD {
			note("%s: the daily limit $%.2f is not below the monthly limit $%.2f, so the monthly one is always reached first", where, l.PerDayUSD, l.PerMonthUSD)
		}
		if l.PerDayUSD > 0 && install > 0 && l.PerDayUSD >= install {
			note("%s: the daily limit $%.2f is not below the install's daily cap $%.2f, which is always reached first", where, l.PerDayUSD, install)
		}
	}

	teams, repos, enabled := 0, 0, 0
	for _, name := range sortedKeys(lim.Teams) {
		l := lim.Teams[name]
		if l.Empty() {
			continue
		}
		teams++
		where := "team " + name
		t, ok := rbac.Teams[name]
		switch {
		case !ok:
			note("%s has limits, but rbac defines no such team: they apply to nothing", where)
		case len(t.Repos) == 0:
			note("%s owns no repository (rbac teams.%s.repos), so its limits apply to nothing", where, name)
		}
		capAboveWorkers(where, l.MaxRunning)
		dayMonth(where, l)
	}
	for _, id := range sortedKeys(lim.Repos) {
		l := lim.Repos[id]
		if l.Empty() {
			continue
		}
		repos++
		where := "repository " + id
		if !snap.RepoEnabled(id) {
			note("%s has limits but is not enabled", where)
		} else {
			enabled++
		}
		capAboveWorkers(where, l.MaxRunning)
		dayMonth(where, l)
		team := rbac.TeamOf(id)
		tl, ok := lim.Teams[team]
		if team == "" || !ok {
			continue
		}
		for _, c := range []struct {
			what       string
			repo, team float64
		}{
			{"max_running", float64(l.MaxRunning), float64(tl.MaxRunning)},
			{"per_day_usd", l.PerDayUSD, tl.PerDayUSD},
			{"per_month_usd", l.PerMonthUSD, tl.PerMonthUSD},
		} {
			if c.repo > 0 && c.team > 0 && c.repo >= c.team {
				note("%s: %s %g is not below its team %s's %g, which is always reached first", where, c.what, c.repo, team, c.team)
			}
		}
	}
	skillsSet := 0
	for _, name := range sortedKeys(lim.Skills) {
		l := lim.Skills[name]
		if l.Empty() {
			continue
		}
		skillsSet++
		where := "skill " + name
		if env.skillKnown != nil && !env.skillKnown(name) {
			note("%s has limits, but no skill of that name resolves for the org or an enabled repository: they apply to nothing", where)
		}
		dayMonth(where, l)
	}
	checkPeople(env, note, capAboveWorkers, dayMonth)
	for _, kind := range sortedKeys(lim.Triggers) {
		capAboveWorkers("trigger "+kind, lim.Triggers[kind].MaxRunning)
	}

	switch {
	case len(found) > 0:
		return Warn, strings.Join(found, "; ")
	case teams+repos+skillsSet+len(lim.People)+len(lim.Triggers) == 0:
		return OK, "no team, repository, skill, person or trigger limit is set (settings/limits)"
	default:
		return OK, fmt.Sprintf("%d team(s), %d repository(ies), %d skill(s), %d people entries and %d trigger(s) have limits",
			teams, repos, skillsSet, len(lim.People), len(lim.Triggers))
	}
}

// checkPeople is checkLimits for settings/limits people: a key whose
// namespace is not a surface of this install, a login that identities link
// to an email (its sessions are recorded under the email), and a person
// allowed more than people.default.
func checkPeople(env limitsEnv, note func(string, ...any), capAboveWorkers func(string, int), dayMonth func(string, config.Limit)) {
	lim := env.lim
	def, hasDefault := lim.People[config.PeopleDefault]
	for _, key := range sortedKeys(lim.People) {
		l := lim.People[key]
		where := "people." + key
		capAboveWorkers(where, l.MaxRunning)
		dayMonth(where, l)
		if key == config.PeopleDefault {
			continue
		}
		if ns := config.PersonNamespace(key); ns != "" {
			if len(env.surfaces) > 0 && !slices.Contains(env.surfaces, ns) {
				note("%s: %s is not a surface of this install (%s) or token, so no session counts against it",
					where, ns, strings.Join(slices.DeleteFunc(slices.Clone(env.surfaces), func(s string) bool { return s == "token" }), ", "))
			}
			if email := env.snap.Memory.EmailOf(key); email != "" {
				note("%s: identities link %s to %s, so its sessions count under %s and this entry applies to nothing", where, key, email, email)
			}
		}
		if !hasDefault {
			continue
		}
		for _, c := range []struct {
			what         string
			person, dflt float64
		}{
			{"per_day_usd", l.PerDayUSD, def.PerDayUSD},
			{"per_month_usd", l.PerMonthUSD, def.PerMonthUSD},
			{"max_running", float64(l.MaxRunning), float64(def.MaxRunning)},
		} {
			if c.person > 0 && c.dflt > 0 && c.person > c.dflt {
				note("%s: %s %g is above people.default's %g (allowed: this person may use more than everyone else)", where, c.what, c.person, c.dflt)
			}
		}
	}
}

// skillKnown returns a function that reports whether a skill of that name
// resolves for the org, or else for an enabled repository (each resolved at
// most once). A scope that does not resolve counts as having the skill, so
// a failing resolver never makes a limit look dead. Nil without a resolver.
func skillKnown(ctx context.Context, d Deps, org *config.Snapshot) func(string) bool {
	if d.Skills == nil || d.Config == nil {
		return nil
	}
	sets := map[string]*skills.Set{}
	failed := false
	resolve := func(repo string, snap *config.Snapshot) *skills.Set {
		if set, ok := sets[repo]; ok {
			return set
		}
		set, err := d.Skills.Resolve(ctx, repo, snap)
		if err != nil {
			failed = true
			set = nil
		}
		sets[repo] = set
		return set
	}
	has := func(set *skills.Set, name string) bool {
		return set != nil && set.Skills[name] != nil
	}
	return func(name string) bool {
		if has(resolve("", org), name) {
			return true
		}
		for _, id := range sortedKeys(org.Repos.Repos) {
			if org.RepoEnabled(id) && has(resolve(id, d.Config.Snapshot(id)), name) {
				return true
			}
		}
		return failed
	}
}

// surfaces are the namespaces a person key can have on this install: the
// names of its forges, chats and trackers, and token (an API token).
func surfaces(d Deps) []string {
	out := []string{"token"}
	out = append(out, sortedKeys(d.Forges)...)
	out = append(out, sortedKeys(d.Chats)...)
	out = append(out, sortedKeys(d.Trackers)...)
	return out
}
