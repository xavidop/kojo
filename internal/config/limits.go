package config

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/xavidop/kojo/internal/store"
)

// ObjLimits is Limits: spend limits and caps on running sessions per team,
// per repository and per trigger. It is read from the org's scope only, and
// only an admin changes it.
const ObjLimits = "settings/limits"

// Limits bound what each team and each repository may spend and how many of
// their sessions run at once, next to the install-wide budgets of
// settings/models. A repository belongs to the team whose rbac entry lists
// it (RBAC.TeamOf); a session counts against its repository, that
// repository's team, and the install. A session with no repository counts
// against the install only.
//
// Limits are read when they are checked, not pinned to a session: a lower
// limit stops a running session at its next model call.
type Limits struct {
	// Teams are limits per team, by the team's name in rbac.
	Teams map[string]Limit `json:"teams,omitempty" yaml:"teams,omitempty"`
	// Repos are limits per repository, by forge/owner/name.
	Repos map[string]Limit `json:"repos,omitempty" yaml:"repos,omitempty"`
	// Triggers cap the running sessions of one trigger (the kind of request
	// that started them: eval, schedule, mention, ...), so that, for
	// example, an eval run cannot take every worker.
	Triggers map[string]TriggerLimit `json:"triggers,omitempty" yaml:"triggers,omitempty"`
}

// Limit is the limits of one team or one repository. Zero means no limit.
type Limit struct {
	// PerDayUSD caps the cost of the model calls started in the last 24
	// hours, a rolling window like the install's per_day_usd.
	PerDayUSD float64 `json:"per_day_usd,omitempty" yaml:"per_day_usd,omitempty"`
	// PerMonthUSD caps the cost of the model calls started since the first
	// of the calendar month, 00:00 UTC.
	PerMonthUSD float64 `json:"per_month_usd,omitempty" yaml:"per_month_usd,omitempty"`
	// MaxRunning caps the sessions running at once. A queued session over
	// the cap stays queued, in its place, until one of them ends or waits.
	MaxRunning int `json:"max_running,omitempty" yaml:"max_running,omitempty"`
}

// TriggerLimit caps the running sessions of one trigger.
type TriggerLimit struct {
	MaxRunning int `json:"max_running" yaml:"max_running"`
}

// TriggerKinds are the triggers a limit can name: the kinds of request.
var TriggerKinds = []string{
	store.KindMention, store.KindIssueOpened, store.KindPROpened, store.KindPRUpdated, store.KindCheckFailed,
	store.KindSchedule, store.KindManual, store.KindChat, store.KindSkillTest, store.KindEval,
	store.KindFeedback, store.KindImprove, store.KindAlert, store.KindCampaign,
	store.KindBranchRed,
}

// MaxRunningLimit bounds max_running: more than this many sessions at once is
// no limit at all.
const MaxRunningLimit = 10000

// Empty reports whether the limit limits nothing.
func (l Limit) Empty() bool { return l.PerDayUSD == 0 && l.PerMonthUSD == 0 && l.MaxRunning == 0 }

// Spends reports whether the limit has a spend limit.
func (l Limit) Spends() bool { return l.PerDayUSD > 0 || l.PerMonthUSD > 0 }

// Validate checks the names and the numbers.
func (l Limits) Validate() error {
	var errs []error
	check := func(where string, v Limit) {
		if v.PerDayUSD < 0 || v.PerMonthUSD < 0 {
			errs = append(errs, fmt.Errorf("%s: limits cannot be negative", where))
		}
		if v.MaxRunning < 0 || v.MaxRunning > MaxRunningLimit {
			errs = append(errs, fmt.Errorf("%s: max_running is %d; it is 1 to %d, or 0 for no cap", where, v.MaxRunning, MaxRunningLimit))
		}
	}
	for _, name := range sortedNames(l.Teams) {
		if !validTeamName(name) {
			errs = append(errs, fmt.Errorf("teams: %q is not a team name", name))
		}
		check("team "+name, l.Teams[name])
	}
	for _, id := range sortedNames(l.Repos) {
		if !ValidLinkedRepo(id) {
			errs = append(errs, fmt.Errorf("repos: %q is not forge/owner/name", id))
		}
		check("repository "+id, l.Repos[id])
	}
	for _, kind := range sortedNames(l.Triggers) {
		if !slices.Contains(TriggerKinds, kind) {
			errs = append(errs, fmt.Errorf("triggers: %q is not a trigger (one of %s)", kind, strings.Join(TriggerKinds, ", ")))
		}
		if m := l.Triggers[kind].MaxRunning; m < 1 || m > MaxRunningLimit {
			errs = append(errs, fmt.Errorf("trigger %s: max_running is %d; it is 1 to %d", kind, m, MaxRunningLimit))
		}
	}
	return errors.Join(errs...)
}

// Caps are the caps on running sessions, in the form the store's claim
// applies them: each repository's team comes from rbac.
func (l Limits) Caps(r RBAC) store.Caps {
	var c store.Caps
	for id, v := range l.Repos {
		if v.MaxRunning > 0 {
			if c.Repos == nil {
				c.Repos = map[string]int{}
			}
			c.Repos[id] = v.MaxRunning
		}
	}
	for name, v := range l.Teams {
		t, ok := r.Teams[name]
		if v.MaxRunning <= 0 || !ok || len(t.Repos) == 0 {
			continue
		}
		if c.Teams == nil {
			c.Teams, c.TeamOf = map[string]int{}, map[string]string{}
		}
		c.Teams[name] = v.MaxRunning
		for _, repo := range t.Repos {
			c.TeamOf[repo] = name
		}
	}
	for kind, v := range l.Triggers {
		if v.MaxRunning > 0 {
			if c.Triggers == nil {
				c.Triggers = map[string]int{}
			}
			c.Triggers[kind] = v.MaxRunning
		}
	}
	return c
}

// Spends reports whether any team or repository has a spend limit.
func (l Limits) Spends() bool {
	for _, v := range l.Teams {
		if v.Spends() {
			return true
		}
	}
	for _, v := range l.Repos {
		if v.Spends() {
			return true
		}
	}
	return false
}

// TeamOf returns the team that owns a repository, or "" when none does.
func (r RBAC) TeamOf(repo string) string {
	if repo == "" {
		return ""
	}
	for name, t := range r.Teams {
		if slices.Contains(t.Repos, repo) {
			return name
		}
	}
	return ""
}

// validateTeamRepos checks the repositories teams own: well-formed, and each
// owned by one team at most, so its sessions count against one team.
func (r RBAC) validateTeamRepos() error {
	var errs []error
	owner := map[string]string{}
	for _, name := range sortedNames(r.Teams) {
		for _, repo := range r.Teams[name].Repos {
			if !ValidLinkedRepo(repo) {
				errs = append(errs, fmt.Errorf("team %s: repository %q is not forge/owner/name", name, repo))
				continue
			}
			if prev, dup := owner[repo]; dup {
				if prev == name {
					errs = append(errs, fmt.Errorf("team %s: %s is listed twice", name, repo))
				} else {
					errs = append(errs, fmt.Errorf("repository %s belongs to both team %s and team %s: a repository belongs to one team", repo, prev, name))
				}
				continue
			}
			owner[repo] = name
		}
	}
	return errors.Join(errs...)
}

// validTeamName accepts what the dashboard's access screen lets you type: a
// name with no blanks around it.
func validTeamName(name string) bool {
	return name != "" && strings.TrimSpace(name) == name
}

// Limits returns the org's settings/limits: the limits in force now.
func (m *Manager) Limits() Limits {
	var v Limits
	m.get(store.ScopeOrg, ObjLimits, &v)
	return v
}

// RBAC returns the org's rbac object as it is now.
func (m *Manager) RBAC() RBAC {
	var v RBAC
	m.get(store.ScopeOrg, ObjRBAC, &v)
	return v
}

func sortedNames[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
