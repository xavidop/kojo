package core

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
)

// Limits per team, per repository and per trigger (settings/limits), next to
// the install-wide budgets of settings/models.
//
// Spend limits work as the install's daily cap does: a session that has not
// started waits while a budget it counts against is spent, and a running one
// stops at its next model call. Spend is the cost recorded on each model
// step, summed by the repository of the step's session; a team's spend is
// the spend of the repositories rbac says it owns. Caps on running sessions
// are applied by the store's claim (store.Caps), so a session over a cap is
// never started and keeps its place in the queue.
//
// Both are read when they are checked, not pinned to a session.

// budgetRetry is how long a session that waits on a spent budget stays
// queued before it is looked at again.
const budgetRetry = 10 * time.Minute

const (
	// spendSettle: a step's cost is recorded when its model call ends. A
	// call that started this long before a reading has ended by then.
	spendSettle = time.Hour
	// spendRefresh is how often the month's older spend is read again.
	spendRefresh = time.Hour
)

// spendCache keeps the spend of the month up to an hour or two ago, by
// repository, so a monthly limit costs a reading of the last hours of steps,
// not of the whole month, at every model call.
type spendCache struct {
	mu    sync.Mutex
	start time.Time // the first instant of the month the base covers
	until time.Time // the base covers [start, until)
	base  map[string]float64
}

// monthBase returns the month's spend by repository before until, and until.
// The map is shared: callers do not change it.
func (c *spendCache) monthBase(ctx context.Context, st store.Store, start, now time.Time) (map[string]float64, time.Time, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.base != nil && c.start.Equal(start) && now.Sub(c.until) <= spendSettle+spendRefresh {
		return c.base, c.until, nil
	}
	until := now.Add(-spendSettle)
	if until.Before(start) {
		until = start
	}
	base := map[string]float64{}
	if until.After(start) {
		var err error
		if base, err = st.SpendByRepo(ctx, start, until); err != nil {
			return nil, time.Time{}, err
		}
	}
	c.start, c.until, c.base = start, until, base
	return base, until, nil
}

// spending is what was spent over the windows limits are measured on.
type spending struct {
	// DayTotal is the whole install's spend over the last 24 hours.
	DayTotal float64
	// Day and Month are by repository: the last 24 hours, and the calendar
	// month (UTC). Nil when not read.
	Day   map[string]float64
	Month map[string]float64
}

// monthStart is the first instant of t's calendar month, in UTC.
func monthStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// spend reads the windows asked for. byRepo asks for the last 24 hours by
// repository; without it only the install's total is read, as SpendSince.
func (e *Engine) spend(ctx context.Context, day, byRepo, month bool) (*spending, error) {
	now := time.Now().UTC()
	w := &spending{}
	switch {
	case byRepo:
		m, err := e.Store.SpendByRepo(ctx, now.Add(-24*time.Hour), time.Time{})
		if err != nil {
			return nil, err
		}
		w.Day = m
		for _, v := range m {
			w.DayTotal += v
		}
	case day:
		total, err := e.Store.SpendSince(ctx, now.Add(-24*time.Hour))
		if err != nil {
			return nil, err
		}
		w.DayTotal = total
	}
	if month {
		base, until, err := e.spent.monthBase(ctx, e.Store, monthStart(now), now)
		if err != nil {
			return nil, err
		}
		recent, err := e.Store.SpendByRepo(ctx, until, time.Time{})
		if err != nil {
			return nil, err
		}
		w.Month = map[string]float64{}
		for _, m := range []map[string]float64{base, recent} {
			for repo, v := range m {
				w.Month[repo] += v
			}
		}
	}
	return w, nil
}

func sumRepos(m map[string]float64, repos []string) float64 {
	var s float64
	for _, r := range repos {
		s += m[r]
	}
	return s
}

// BudgetHold is a budget that is spent.
type BudgetHold struct {
	// Scope is install, team or repo; Name is the team or the repository.
	Scope string `json:"scope"`
	Name  string `json:"name,omitempty"`
	// Window is day (the last 24 hours) or month (the calendar month, UTC).
	Window   string  `json:"window"`
	SpentUSD float64 `json:"spent_usd"`
	LimitUSD float64 `json:"limit_usd"`
}

func (b BudgetHold) String() string {
	if b.Scope == "install" {
		return fmt.Sprintf("$%.2f spent in the last 24h, the daily cap is $%.2f", b.SpentUSD, b.LimitUSD)
	}
	what := map[string]string{"team": "team", "repo": "repository"}[b.Scope]
	if b.Window == "month" {
		return fmt.Sprintf("%s %s spent $%.2f this month, its monthly limit is $%.2f", what, b.Name, b.SpentUSD, b.LimitUSD)
	}
	return fmt.Sprintf("%s %s spent $%.2f in the last 24h, its daily limit is $%.2f", what, b.Name, b.SpentUSD, b.LimitUSD)
}

// limitsNow is the limits in force now, with the teams of rbac.
type limitsNow struct {
	lim  config.Limits
	rbac config.RBAC
}

func (e *Engine) limitsNow() limitsNow {
	if e.Config == nil {
		return limitsNow{}
	}
	return limitsNow{lim: e.Config.Limits(), rbac: e.Config.RBAC()}
}

// caps are the caps the claim applies.
func (l limitsNow) caps() store.Caps { return l.lim.Caps(l.rbac) }

// of returns the limits of a repository's team, and of the repository.
func (l limitsNow) of(repo string) (team string, teamLim, repoLim config.Limit) {
	if repo == "" {
		return "", config.Limit{}, config.Limit{}
	}
	team = l.rbac.TeamOf(repo)
	if team != "" {
		teamLim = l.lim.Teams[team]
	}
	return team, teamLim, l.lim.Repos[repo]
}

// windows says which spend windows a session of repo is measured on.
func (l limitsNow) windows(b config.Budgets, repo string) (day, byRepo, month bool) {
	_, t, r := l.of(repo)
	byRepo = t.PerDayUSD > 0 || r.PerDayUSD > 0
	return b.PerDayUSD > 0 || byRepo, byRepo, t.PerMonthUSD > 0 || r.PerMonthUSD > 0
}

// over returns the first budget of a session of repo that is spent, or nil:
// the install's daily cap, then the team's limits, then the repository's.
func (l limitsNow) over(b config.Budgets, repo string, w *spending) *BudgetHold {
	if b.PerDayUSD > 0 && w.DayTotal >= b.PerDayUSD {
		return &BudgetHold{Scope: "install", Window: "day", SpentUSD: w.DayTotal, LimitUSD: b.PerDayUSD}
	}
	team, teamLim, repoLim := l.of(repo)
	type check struct {
		scope, name, window string
		limit, spent        float64
	}
	var checks []check
	if team != "" {
		repos := l.rbac.Teams[team].Repos
		checks = append(checks,
			check{"team", team, "day", teamLim.PerDayUSD, sumRepos(w.Day, repos)},
			check{"team", team, "month", teamLim.PerMonthUSD, sumRepos(w.Month, repos)})
	}
	if repo != "" {
		checks = append(checks,
			check{"repo", repo, "day", repoLim.PerDayUSD, w.Day[repo]},
			check{"repo", repo, "month", repoLim.PerMonthUSD, w.Month[repo]})
	}
	for _, c := range checks {
		if c.limit > 0 && c.spent >= c.limit {
			return &BudgetHold{Scope: c.scope, Name: c.name, Window: c.window, SpentUSD: c.spent, LimitUSD: c.limit}
		}
	}
	return nil
}

// overBudget returns the first budget a session of repo counts against that
// is spent, or nil.
func (e *Engine) overBudget(ctx context.Context, b config.Budgets, repo string) (*BudgetHold, error) {
	l := e.limitsNow()
	day, byRepo, month := l.windows(b, repo)
	if !day && !month {
		return nil, nil
	}
	w, err := e.spend(ctx, day, byRepo, month)
	if err != nil {
		return nil, err
	}
	return l.over(b, repo, w), nil
}

// budgetWait keeps a session that has not started from starting while a
// budget it counts against is spent: it stays queued and is looked at again
// in budgetRetry.
func (r *run) budgetWait(ctx context.Context) error {
	h, err := r.e.overBudget(ctx, r.snap.Models.Budgets, r.ses.Repo)
	if err != nil || h == nil {
		return err
	}
	r.log.Info("a budget is spent: the session waits", "reason", h.String())
	r.e.Metrics.budgetWait(h)
	return &waitError{status: store.SessionQueued, runAfter: time.Now().Add(budgetRetry)}
}

// Hold says why a session does not start: a cap on running sessions (Cap),
// or a spent budget (Budget). Reason says it in words.
type Hold struct {
	Reason string         `json:"reason"`
	Cap    *store.CapHold `json:"cap,omitempty"`
	Budget *BudgetHold    `json:"budget,omitempty"`
}

// scope and name of the limit that holds.
func (h *Hold) limit() (scope, name string) {
	if h.Cap != nil {
		return h.Cap.Scope, h.Cap.Name
	}
	return h.Budget.Scope, h.Budget.Name
}

// maxRunningListed bounds the running and queued sessions read to count them.
const maxRunningListed = 5000

// holder works out holds for many sessions with one reading of the running
// sessions and of the spend.
type holder struct {
	l     limitsNow
	caps  store.Caps
	tally store.Running
	b     config.Budgets
	w     *spending
}

func (e *Engine) newHolder(ctx context.Context, repos []string) (*holder, error) {
	h := &holder{l: e.limitsNow()}
	h.caps = h.l.caps()
	running, err := e.Store.ListSessions(ctx, store.SessionFilter{Status: store.SessionRunning, Limit: maxRunningListed})
	if err != nil {
		return nil, err
	}
	h.tally = h.caps.Tally(store.CountRunning(running))
	h.b = e.Config.Snapshot("").Models.Budgets
	var day, byRepo, month bool
	for _, repo := range append(repos, "") {
		d, br, m := h.l.windows(h.b, repo)
		day, byRepo, month = day || d, byRepo || br, month || m
	}
	if h.w, err = e.spend(ctx, day, byRepo, month); err != nil {
		return nil, err
	}
	return h, nil
}

// hold is what keeps a session from starting now, or nil. Only a session
// that waits to be claimed has one: a queued session, or a waiting one whose
// time came. A cap holds either; a spent budget holds a queued one.
func (h *holder) hold(s *store.Session, now time.Time) *Hold {
	queued := s.Status == store.SessionQueued
	due := s.Status == store.SessionWaiting && !s.RunAfter.After(now)
	if (!queued && !due) || s.CancelRequested {
		return nil
	}
	if c := h.caps.Hold(s.Repo, s.Trigger, s.Person, h.tally); c != nil {
		return &Hold{Reason: c.String(), Cap: c}
	}
	if queued {
		if b := h.l.over(h.b, s.Repo, h.w); b != nil {
			return &Hold{Reason: b.String(), Budget: b}
		}
	}
	return nil
}

// Holds says, for each session of list that is held back now, why: by
// session ID. Sessions that are not held are left out.
func (e *Engine) Holds(ctx context.Context, list []store.Session) (map[string]*Hold, error) {
	var repos []string
	for _, s := range list {
		if s.Status == store.SessionQueued || s.Status == store.SessionWaiting {
			repos = append(repos, s.Repo)
		}
	}
	if len(repos) == 0 {
		return nil, nil
	}
	h, err := e.newHolder(ctx, repos)
	if err != nil {
		return nil, err
	}
	out := map[string]*Hold{}
	now := time.Now()
	for i := range list {
		if hd := h.hold(&list[i], now); hd != nil {
			out[list[i].ID] = hd
		}
	}
	return out, nil
}

// LimitsReport is every limit with what counts against it now: spend over
// the last 24 hours and this calendar month, running sessions, and the
// queued sessions it holds back.
type LimitsReport struct {
	At time.Time `json:"at"`
	// Workers is how many sessions this replica runs at once. Every replica
	// has its own workers.
	Workers  int            `json:"workers"`
	Install  InstallUsage   `json:"install"`
	Teams    []LimitUsage   `json:"teams"`
	Repos    []LimitUsage   `json:"repos"`
	Triggers []TriggerUsage `json:"triggers"`
}

// InstallUsage is the whole install against the budgets of settings/models.
type InstallUsage struct {
	PerSessionUSD float64 `json:"per_session_usd,omitempty"`
	PerDayUSD     float64 `json:"per_day_usd,omitempty"`
	SpentDayUSD   float64 `json:"spent_day_usd"`
	SpentMonthUSD float64 `json:"spent_month_usd"`
	Running       int     `json:"running"`
	Queued        int     `json:"queued"`
	Held          int     `json:"held"`
}

// LimitUsage is one team or repository against its limits. A limit of 0 is
// no limit.
type LimitUsage struct {
	Name string `json:"name"`
	// Team is a repository's team; Repos are a team's repositories.
	Team          string   `json:"team,omitempty"`
	Repos         []string `json:"repos,omitempty"`
	PerDayUSD     float64  `json:"per_day_usd,omitempty"`
	PerMonthUSD   float64  `json:"per_month_usd,omitempty"`
	MaxRunning    int      `json:"max_running,omitempty"`
	SpentDayUSD   float64  `json:"spent_day_usd"`
	SpentMonthUSD float64  `json:"spent_month_usd"`
	Running       int      `json:"running"`
	Queued        int      `json:"queued"`
	// Held is how many queued sessions this limit holds back now.
	Held int `json:"held"`
}

// TriggerUsage is one trigger against its cap.
type TriggerUsage struct {
	Name       string `json:"name"`
	MaxRunning int    `json:"max_running"`
	Running    int    `json:"running"`
	Queued     int    `json:"queued"`
	Held       int    `json:"held"`
}

// LimitsReport reads every limit and what counts against it. It lists the
// teams that own repositories or have limits, and the repositories that are
// enabled, belong to a team, have limits, or spent or ran something.
func (e *Engine) LimitsReport(ctx context.Context) (*LimitsReport, error) {
	e.init()
	l := e.limitsNow()
	caps := l.caps()
	running, err := e.Store.ListSessions(ctx, store.SessionFilter{Status: store.SessionRunning, Limit: maxRunningListed})
	if err != nil {
		return nil, err
	}
	queued, err := e.Store.ListSessions(ctx, store.SessionFilter{Status: store.SessionQueued, Limit: maxRunningListed})
	if err != nil {
		return nil, err
	}
	w, err := e.spend(ctx, true, true, true)
	if err != nil {
		return nil, err
	}
	snap := e.Config.Snapshot("")
	h := &holder{l: l, caps: caps, b: snap.Models.Budgets, w: w}
	h.tally = caps.Tally(store.CountRunning(running))
	// The tally counts teams only for teams with a cap; the report counts
	// every team.
	teamOf := func(repo string) string { return l.rbac.TeamOf(repo) }

	rep := &LimitsReport{At: time.Now().UTC(), Workers: e.Workers,
		Install: InstallUsage{PerSessionUSD: snap.Models.Budgets.PerSessionUSD, PerDayUSD: snap.Models.Budgets.PerDayUSD,
			SpentDayUSD: w.DayTotal, Running: len(running), Queued: len(queued)}}
	for _, v := range w.Month {
		rep.Install.SpentMonthUSD += v
	}

	repoSet := map[string]bool{}
	for id, entry := range snap.Repos.Repos {
		if entry.Enabled {
			repoSet[id] = true
		}
	}
	teamSet := map[string]bool{}
	for name, t := range l.rbac.Teams {
		if len(t.Repos) > 0 {
			teamSet[name] = true
		}
		for _, r := range t.Repos {
			repoSet[r] = true
		}
	}
	for name := range l.lim.Teams {
		teamSet[name] = true
	}
	for id := range l.lim.Repos {
		repoSet[id] = true
	}
	for _, m := range []map[string]float64{w.Day, w.Month} {
		for id := range m {
			repoSet[id] = true
		}
	}
	for _, s := range append(append([]store.Session{}, running...), queued...) {
		repoSet[s.Repo] = true
	}
	delete(repoSet, "")

	repoRun, repoQueued, teamRun, teamQueued := map[string]int{}, map[string]int{}, map[string]int{}, map[string]int{}
	trigRun, trigQueued := map[string]int{}, map[string]int{}
	for _, s := range running {
		repoRun[s.Repo]++
		teamRun[teamOf(s.Repo)]++
		trigRun[s.Trigger]++
	}
	held := map[string]int{} // scope + "\x00" + name
	now := time.Now()
	for i := range queued {
		s := &queued[i]
		repoQueued[s.Repo]++
		teamQueued[teamOf(s.Repo)]++
		trigQueued[s.Trigger]++
		if hd := h.hold(s, now); hd != nil {
			scope, name := hd.limit()
			held[scope+"\x00"+name]++
			rep.Install.Held++
		}
	}

	for _, name := range sortedSet(teamSet) {
		lim := l.lim.Teams[name]
		repos := l.rbac.Teams[name].Repos
		rep.Teams = append(rep.Teams, LimitUsage{Name: name, Repos: repos,
			PerDayUSD: lim.PerDayUSD, PerMonthUSD: lim.PerMonthUSD, MaxRunning: lim.MaxRunning,
			SpentDayUSD: sumRepos(w.Day, repos), SpentMonthUSD: sumRepos(w.Month, repos),
			Running: teamRun[name], Queued: teamQueued[name], Held: held["team\x00"+name]})
	}
	for _, id := range sortedSet(repoSet) {
		lim := l.lim.Repos[id]
		rep.Repos = append(rep.Repos, LimitUsage{Name: id, Team: teamOf(id),
			PerDayUSD: lim.PerDayUSD, PerMonthUSD: lim.PerMonthUSD, MaxRunning: lim.MaxRunning,
			SpentDayUSD: w.Day[id], SpentMonthUSD: w.Month[id],
			Running: repoRun[id], Queued: repoQueued[id], Held: held["repo\x00"+id]})
	}
	for _, kind := range sortedSet(l.lim.Triggers) {
		rep.Triggers = append(rep.Triggers, TriggerUsage{Name: kind, MaxRunning: l.lim.Triggers[kind].MaxRunning,
			Running: trigRun[kind], Queued: trigQueued[kind], Held: held["trigger\x00"+kind]})
	}
	if rep.Teams == nil {
		rep.Teams = []LimitUsage{}
	}
	if rep.Repos == nil {
		rep.Repos = []LimitUsage{}
	}
	if rep.Triggers == nil {
		rep.Triggers = []TriggerUsage{}
	}
	return rep, nil
}

func sortedSet[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
