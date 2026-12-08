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

// Limits per team, repository, skill, person and trigger (settings/limits),
// next to the install-wide budgets of settings/models.
//
// Spend limits work as the install's daily cap does: a session that has not
// started waits while a budget it counts against is spent, and a running one
// stops at its next model call. Spend is the cost recorded on each model
// step, summed by the repository of the step's session, by the person of
// the step's session, or by the skill the step's call was made for; a
// team's spend is the spend of the repositories rbac says it owns. A skill
// over its limit stops only the subagent working on it (subagent.go). The
// checks go in this order: the install's day and month, the team, the
// repository, the skill, the person. Caps on running sessions are applied
// by the store's claim (store.Caps), so a session over a cap is never
// started and keeps its place in the queue.
//
// Both are read when they are checked, not pinned to a session. A person's
// hold or stop is worded without the person or the amounts, because
// whoever can list sessions reads held reasons, and a stop reason goes into
// the pull request description.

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

// spendReader reads the spend of [from, to) by some key: repository, skill
// or person (Store.SpendByRepo, SpendBySkill, SpendByPerson).
type spendReader func(ctx context.Context, from, to time.Time) (map[string]float64, error)

// spendCache keeps the spend of the month up to an hour or two ago, by one
// key, so a monthly limit costs a reading of the last hours of steps, not
// of the whole month, at every model call.
type spendCache struct {
	mu    sync.Mutex
	start time.Time // the first instant of the month the base covers
	until time.Time // the base covers [start, until)
	base  map[string]float64
}

// monthBase returns the month's spend before until, and until. The map is
// shared: callers do not change it.
func (c *spendCache) monthBase(ctx context.Context, read spendReader, start, now time.Time) (map[string]float64, time.Time, error) {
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
		if base, err = read(ctx, start, until); err != nil {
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
	// SkillDay and SkillMonth are by skill, PersonDay and PersonMonth by
	// person, over the same windows. Nil when not read.
	SkillDay, SkillMonth   map[string]float64
	PersonDay, PersonMonth map[string]float64
}

// monthTotal is the whole install's spend this month: the month by
// repository holds every session, "" for those without one.
func (w *spending) monthTotal() float64 {
	var s float64
	for _, v := range w.Month {
		s += v
	}
	return s
}

// monthStart is the first instant of t's calendar month, in UTC.
func monthStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// need says which spend windows a check reads.
type need struct {
	// day is the install's last 24 hours; byRepo the same by repository;
	// month the calendar month by repository (the install's month is its
	// sum).
	day, byRepo, month     bool
	skillDay, skillMonth   bool
	personDay, personMonth bool
}

func (n need) or(o need) need {
	return need{day: n.day || o.day, byRepo: n.byRepo || o.byRepo, month: n.month || o.month,
		skillDay: n.skillDay || o.skillDay, skillMonth: n.skillMonth || o.skillMonth,
		personDay: n.personDay || o.personDay, personMonth: n.personMonth || o.personMonth}
}

func (n need) none() bool { return n == need{} }

// spend reads the windows asked for. byRepo asks for the last 24 hours by
// repository; without it only the install's total is read, as SpendSince.
func (e *Engine) spend(ctx context.Context, n need) (*spending, error) {
	now := time.Now().UTC()
	dayAgo := now.Add(-24 * time.Hour)
	w := &spending{}
	switch {
	case n.byRepo:
		m, err := e.Store.SpendByRepo(ctx, dayAgo, time.Time{})
		if err != nil {
			return nil, err
		}
		w.Day = m
		for _, v := range m {
			w.DayTotal += v
		}
	case n.day:
		total, err := e.Store.SpendSince(ctx, dayAgo)
		if err != nil {
			return nil, err
		}
		w.DayTotal = total
	}
	var err error
	if n.month {
		if w.Month, err = e.monthSpend(ctx, &e.spent, e.Store.SpendByRepo, now); err != nil {
			return nil, err
		}
	}
	if n.skillDay {
		if w.SkillDay, err = e.Store.SpendBySkill(ctx, dayAgo, time.Time{}); err != nil {
			return nil, err
		}
	}
	if n.skillMonth {
		if w.SkillMonth, err = e.monthSpend(ctx, &e.spentSkills, e.Store.SpendBySkill, now); err != nil {
			return nil, err
		}
	}
	if n.personDay {
		if w.PersonDay, err = e.Store.SpendByPerson(ctx, dayAgo, time.Time{}); err != nil {
			return nil, err
		}
	}
	if n.personMonth {
		if w.PersonMonth, err = e.monthSpend(ctx, &e.spentPeople, e.Store.SpendByPerson, now); err != nil {
			return nil, err
		}
	}
	return w, nil
}

// monthSpend is the calendar month's spend by one key: the cached base,
// plus what was spent since the base ends.
func (e *Engine) monthSpend(ctx context.Context, c *spendCache, read spendReader, now time.Time) (map[string]float64, error) {
	base, until, err := c.monthBase(ctx, read, monthStart(now), now)
	if err != nil {
		return nil, err
	}
	recent, err := read(ctx, until, time.Time{})
	if err != nil {
		return nil, err
	}
	out := map[string]float64{}
	for _, m := range []map[string]float64{base, recent} {
		for k, v := range m {
			out[k] += v
		}
	}
	return out, nil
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
	// Scope is install, team, repo, skill or person; Name is the team, the
	// repository, the skill or the person. Holds shown to people leave a
	// person's name and amounts out (Hold.redacted).
	Scope string `json:"scope"`
	Name  string `json:"name,omitempty"`
	// Window is day (the last 24 hours) or month (the calendar month, UTC).
	Window   string  `json:"window"`
	SpentUSD float64 `json:"spent_usd"`
	LimitUSD float64 `json:"limit_usd"`
}

func (b BudgetHold) String() string {
	switch b.Scope {
	case "install":
		if b.Window == "month" {
			return fmt.Sprintf("$%.2f spent this month, the monthly cap is $%.2f", b.SpentUSD, b.LimitUSD)
		}
		return fmt.Sprintf("$%.2f spent in the last 24h, the daily cap is $%.2f", b.SpentUSD, b.LimitUSD)
	case "person":
		// Neither the person nor the amounts: viewers read held reasons,
		// and a stop reason goes into the pull request description.
		if b.Window == "month" {
			return "its requester's monthly limit was reached"
		}
		return "its requester's daily limit was reached"
	}
	what := map[string]string{"team": "team", "repo": "repository", "skill": "skill"}[b.Scope]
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

// subject is what one check counts against: a session's repository, the
// skill a model call is made for ("" for none, or when the session does not
// count toward skill limits), and the session's person.
type subject struct{ repo, skill, person string }

// countsSkills reports whether a request's sessions count toward skill
// limits and are stopped by them. Dry runs (evals, skill tests, history
// evals) and self-improvement do not, so a skill over its limit can still
// be measured and improved; nor does the curator, which runs no skill.
func countsSkills(req store.Request) bool {
	return !req.DryRun && req.Kind != store.KindImprove && req.Kind != store.KindCurate
}

// sessionSubject is what a session that has not started counts against:
// its repository, the skill it asks for, its person.
func sessionSubject(s *store.Session) subject {
	sub := subject{repo: s.Repo, person: s.Person}
	if countsSkills(s.Request) {
		sub.skill = s.Request.Skill
	}
	return sub
}

// needs says which spend windows a check of s reads.
func (l limitsNow) needs(b config.Budgets, s subject) need {
	_, t, r := l.of(s.repo)
	var n need
	n.byRepo = t.PerDayUSD > 0 || r.PerDayUSD > 0
	n.day = b.PerDayUSD > 0 || n.byRepo
	// The install's month is the sum of the month by repository.
	n.month = b.PerMonthUSD > 0 || t.PerMonthUSD > 0 || r.PerMonthUSD > 0
	if s.skill != "" {
		sk := l.lim.Skills[s.skill]
		n.skillDay, n.skillMonth = sk.PerDayUSD > 0, sk.PerMonthUSD > 0
	}
	if p, _, ok := l.lim.PersonLimit(s.person); ok {
		n.personDay, n.personMonth = p.PerDayUSD > 0, p.PerMonthUSD > 0
	}
	return n
}

// over returns the first budget s counts against that is spent, or nil: the
// install's day and month, then the team's limits, the repository's, the
// skill's and the person's, each day then month.
func (l limitsNow) over(b config.Budgets, s subject, w *spending) *BudgetHold {
	if b.PerDayUSD > 0 && w.DayTotal >= b.PerDayUSD {
		return &BudgetHold{Scope: "install", Window: "day", SpentUSD: w.DayTotal, LimitUSD: b.PerDayUSD}
	}
	if b.PerMonthUSD > 0 {
		if total := w.monthTotal(); total >= b.PerMonthUSD {
			return &BudgetHold{Scope: "install", Window: "month", SpentUSD: total, LimitUSD: b.PerMonthUSD}
		}
	}
	team, teamLim, repoLim := l.of(s.repo)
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
	if s.repo != "" {
		checks = append(checks,
			check{"repo", s.repo, "day", repoLim.PerDayUSD, w.Day[s.repo]},
			check{"repo", s.repo, "month", repoLim.PerMonthUSD, w.Month[s.repo]})
	}
	if s.skill != "" {
		sk := l.lim.Skills[s.skill]
		checks = append(checks,
			check{"skill", s.skill, "day", sk.PerDayUSD, w.SkillDay[s.skill]},
			check{"skill", s.skill, "month", sk.PerMonthUSD, w.SkillMonth[s.skill]})
	}
	if p, _, ok := l.lim.PersonLimit(s.person); ok {
		checks = append(checks,
			check{"person", s.person, "day", p.PerDayUSD, w.PersonDay[s.person]},
			check{"person", s.person, "month", p.PerMonthUSD, w.PersonMonth[s.person]})
	}
	for _, c := range checks {
		if c.limit > 0 && c.spent >= c.limit {
			return &BudgetHold{Scope: c.scope, Name: c.name, Window: c.window, SpentUSD: c.spent, LimitUSD: c.limit}
		}
	}
	return nil
}

// overBudget returns the first budget s counts against that is spent, or
// nil.
func (e *Engine) overBudget(ctx context.Context, b config.Budgets, s subject) (*BudgetHold, error) {
	l := e.limitsNow()
	n := l.needs(b, s)
	if n.none() {
		return nil, nil
	}
	w, err := e.spend(ctx, n)
	if err != nil {
		return nil, err
	}
	return l.over(b, s, w), nil
}

// budgetWait keeps a session that has not started from starting while a
// budget it counts against is spent: it stays queued and is looked at again
// in budgetRetry.
func (r *run) budgetWait(ctx context.Context) error {
	h, err := r.e.overBudget(ctx, r.snap.Models.Budgets, sessionSubject(r.ses))
	if err != nil || h == nil {
		return err
	}
	r.log.Info("a budget is spent: the session waits", "reason", h.String())
	r.e.Metrics.budgetWait(h)
	return &waitError{status: store.SessionQueued, runAfter: time.Now().Add(budgetRetry)}
}

// Hold says why a session does not start: a cap on running sessions (Cap),
// or a spent budget (Budget). Reason says it in words; for a person's limit
// it names neither the person nor the numbers.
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

// redacted is the hold as it is shown with a session: a person's limit
// keeps only its scope and window, not the person or the numbers.
func (h *Hold) redacted() *Hold {
	out := &Hold{Reason: h.Reason}
	if h.Cap != nil {
		c := *h.Cap
		if c.Scope == "person" {
			c.Name, c.Running, c.Max = "", 0, 0
		}
		out.Cap = &c
	}
	if h.Budget != nil {
		b := *h.Budget
		if b.Scope == "person" {
			b.Name, b.SpentUSD, b.LimitUSD = "", 0, 0
		}
		out.Budget = &b
	}
	return out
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

func (e *Engine) newHolder(ctx context.Context, subjects []subject) (*holder, error) {
	h := &holder{l: e.limitsNow()}
	h.caps = h.l.caps()
	running, err := e.Store.ListSessions(ctx, store.SessionFilter{Status: store.SessionRunning, Limit: maxRunningListed})
	if err != nil {
		return nil, err
	}
	h.tally = h.caps.Tally(store.CountRunning(running))
	h.b = e.Config.Snapshot("").Models.Budgets
	var n need
	for _, s := range append(subjects, subject{}) {
		n = n.or(h.l.needs(h.b, s))
	}
	if h.w, err = e.spend(ctx, n); err != nil {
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
		if b := h.l.over(h.b, sessionSubject(s), h.w); b != nil {
			return &Hold{Reason: b.String(), Budget: b}
		}
	}
	return nil
}

// Holds says, for each session of list that is held back now, why: by
// session ID. Sessions that are not held are left out. A person's hold
// names neither the person nor the numbers.
func (e *Engine) Holds(ctx context.Context, list []store.Session) (map[string]*Hold, error) {
	var subjects []subject
	for i := range list {
		if s := &list[i]; s.Status == store.SessionQueued || s.Status == store.SessionWaiting {
			subjects = append(subjects, sessionSubject(s))
		}
	}
	if len(subjects) == 0 {
		return nil, nil
	}
	h, err := e.newHolder(ctx, subjects)
	if err != nil {
		return nil, err
	}
	out := map[string]*Hold{}
	now := time.Now()
	for i := range list {
		if hd := h.hold(&list[i], now); hd != nil {
			out[list[i].ID] = hd.redacted()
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
	Skills   []SkillUsage   `json:"skills"`
	People   []PersonUsage  `json:"people"`
	Triggers []TriggerUsage `json:"triggers"`
	// PeopleDefault is people.default, the limits of everyone without an
	// entry of their own; nil when there is none.
	PeopleDefault *config.Limit `json:"people_default,omitempty"`
	// PeopleHidden says People was left out: it names people's spend,
	// which only operators and admins see.
	PeopleHidden bool `json:"people_hidden,omitempty"`
}

// maxPeopleRows bounds the people a report lists.
const maxPeopleRows = 200

// HidePeople leaves people's rows out of the report, for a reader without
// the operator role.
func (r *LimitsReport) HidePeople() {
	r.People, r.PeopleHidden = []PersonUsage{}, true
}

// InstallUsage is the whole install against the budgets of settings/models.
type InstallUsage struct {
	PerSessionUSD float64 `json:"per_session_usd,omitempty"`
	PerDayUSD     float64 `json:"per_day_usd,omitempty"`
	PerMonthUSD   float64 `json:"per_month_usd,omitempty"`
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

// SkillUsage is one skill against its spend limits: the cost of the model
// calls made for it, outside dry runs and self-improvement.
type SkillUsage struct {
	Name          string  `json:"name"`
	PerDayUSD     float64 `json:"per_day_usd,omitempty"`
	PerMonthUSD   float64 `json:"per_month_usd,omitempty"`
	SpentDayUSD   float64 `json:"spent_day_usd"`
	SpentMonthUSD float64 `json:"spent_month_usd"`
	// Held is how many queued sessions started for the skill its limits
	// hold back now.
	Held int `json:"held"`
}

// PersonUsage is one person against their limits: their own entry, or
// people.default (Default).
type PersonUsage struct {
	Name          string  `json:"name"`
	Default       bool    `json:"default,omitempty"`
	PerDayUSD     float64 `json:"per_day_usd,omitempty"`
	PerMonthUSD   float64 `json:"per_month_usd,omitempty"`
	MaxRunning    int     `json:"max_running,omitempty"`
	SpentDayUSD   float64 `json:"spent_day_usd"`
	SpentMonthUSD float64 `json:"spent_month_usd"`
	Running       int     `json:"running"`
	Queued        int     `json:"queued"`
	Held          int     `json:"held"`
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
// teams that own repositories or have limits; the repositories that are
// enabled, belong to a team, have limits, or spent or ran something; the
// skills with limits or spend; and the people with an entry or spend this
// month, most spent first, at most maxPeopleRows. People are listed for
// whoever asks: the API hides them from viewers (HidePeople).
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
	w, err := e.spend(ctx, need{day: true, byRepo: true, month: true,
		skillDay: true, skillMonth: true, personDay: true, personMonth: true})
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
			PerMonthUSD: snap.Models.Budgets.PerMonthUSD, SpentDayUSD: w.DayTotal, SpentMonthUSD: w.monthTotal(),
			Running: len(running), Queued: len(queued)}}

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
	personRun, personQueued := map[string]int{}, map[string]int{}
	for _, s := range running {
		repoRun[s.Repo]++
		teamRun[teamOf(s.Repo)]++
		trigRun[s.Trigger]++
		personRun[s.Person]++
	}
	held := map[string]int{} // scope + "\x00" + name
	now := time.Now()
	for i := range queued {
		s := &queued[i]
		repoQueued[s.Repo]++
		teamQueued[teamOf(s.Repo)]++
		trigQueued[s.Trigger]++
		personQueued[s.Person]++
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

	skillSet := map[string]bool{}
	for name := range l.lim.Skills {
		skillSet[name] = true
	}
	for _, m := range []map[string]float64{w.SkillDay, w.SkillMonth} {
		for name := range m {
			skillSet[name] = true
		}
	}
	rep.Skills = []SkillUsage{}
	for _, name := range sortedSet(skillSet) {
		lim := l.lim.Skills[name]
		rep.Skills = append(rep.Skills, SkillUsage{Name: name, PerDayUSD: lim.PerDayUSD, PerMonthUSD: lim.PerMonthUSD,
			SpentDayUSD: w.SkillDay[name], SpentMonthUSD: w.SkillMonth[name], Held: held["skill\x00"+name]})
	}

	if def, ok := l.lim.People[config.PeopleDefault]; ok {
		rep.PeopleDefault = &def
	}
	personSet := map[string]bool{}
	for key := range l.lim.People {
		if key != config.PeopleDefault {
			personSet[key] = true
		}
	}
	for key := range w.PersonMonth {
		personSet[key] = true
	}
	delete(personSet, "")
	rep.People = []PersonUsage{}
	for key := range personSet {
		lim, fromDefault, _ := l.lim.PersonLimit(key)
		rep.People = append(rep.People, PersonUsage{Name: key, Default: fromDefault,
			PerDayUSD: lim.PerDayUSD, PerMonthUSD: lim.PerMonthUSD, MaxRunning: lim.MaxRunning,
			SpentDayUSD: w.PersonDay[key], SpentMonthUSD: w.PersonMonth[key],
			Running: personRun[key], Queued: personQueued[key], Held: held["person\x00"+key]})
	}
	sort.Slice(rep.People, func(i, j int) bool {
		a, b := rep.People[i], rep.People[j]
		if a.SpentMonthUSD != b.SpentMonthUSD {
			return a.SpentMonthUSD > b.SpentMonthUSD
		}
		return a.Name < b.Name
	})
	if len(rep.People) > maxPeopleRows {
		rep.People = rep.People[:maxPeopleRows]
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
