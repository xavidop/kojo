package doctor

import (
	"fmt"
	"strings"

	"github.com/xavidop/kojo/internal/config"
)

// checkLimits looks at settings/limits for limits that can never hold
// anything back: limits of a team rbac does not define or that owns no
// repository, of a repository that is not enabled, a cap on running
// sessions that is not below this replica's workers, and a limit that a
// tighter one is always reached before (a daily limit not below the monthly
// one, a repository's not below its team's, a daily limit not below the
// install's). It returns the status and the detail of the "limits" check.
func checkLimits(lim config.Limits, rbac config.RBAC, snap *config.Snapshot, workers int) (status, detail string) {
	var found []string
	note := func(format string, a ...any) { found = append(found, fmt.Sprintf(format, a...)) }
	install := snap.Models.Budgets.PerDayUSD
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
	for _, kind := range sortedKeys(lim.Triggers) {
		capAboveWorkers("trigger "+kind, lim.Triggers[kind].MaxRunning)
	}

	switch {
	case len(found) > 0:
		return Warn, strings.Join(found, "; ")
	case teams+repos+len(lim.Triggers) == 0:
		return OK, "no team, repository or trigger limit is set (settings/limits)"
	default:
		return OK, fmt.Sprintf("%d team(s), %d repository(ies) and %d trigger(s) have limits", teams, repos, len(lim.Triggers))
	}
}
