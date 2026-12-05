package store

import (
	"fmt"
	"sort"
)

// Caps bound how many sessions run at once (settings/limits). A queued or
// waiting session is not claimed while its repository, its repository's
// team, its trigger or the person it counts against already has as many
// running sessions as its cap allows; it keeps its place in the queue. A
// missing entry, or a cap of 0, means no cap, except that a person's own
// entry of 0 overrides PersonDefault: it exempts that person.
type Caps struct {
	// Repos caps each repository, by forge/owner/name.
	Repos map[string]int `json:"repos,omitempty"`
	// Teams caps each team, by name; TeamOf names the team of each
	// repository that belongs to one.
	Teams  map[string]int    `json:"teams,omitempty"`
	TeamOf map[string]string `json:"team_of,omitempty"`
	// Triggers caps each trigger: the kind of request that started the
	// session (eval, schedule, ...).
	Triggers map[string]int `json:"triggers,omitempty"`
	// People caps every person with an entry of their own, by the key
	// Session.Person holds. An entry of 0 is no cap, and PersonDefault
	// does not apply to that person either.
	People map[string]int `json:"people,omitempty"`
	// PersonDefault caps everyone without an entry in People. Sessions
	// without a person are never held by it.
	PersonDefault int `json:"person_default,omitempty"`
}

// None reports whether nothing is capped.
func (c Caps) None() bool {
	if c.PersonDefault > 0 {
		return false
	}
	for _, m := range []map[string]int{c.Repos, c.Teams, c.Triggers, c.People} {
		for _, n := range m {
			if n > 0 {
				return false
			}
		}
	}
	return true
}

// personCap is the cap of a person: their own entry, else the default; 0
// (no cap) for no person.
func (c Caps) personCap(person string) int {
	if person == "" {
		return 0
	}
	if n, ok := c.People[person]; ok {
		return n
	}
	return c.PersonDefault
}

// RunningCount is how many sessions of one repository, one trigger and one
// person are running.
type RunningCount struct {
	Repo    string `json:"repo"`
	Trigger string `json:"trigger"`
	Person  string `json:"person,omitempty"`
	N       int    `json:"n"`
}

// CountRunning counts running sessions by repository, trigger and person.
func CountRunning(sessions []Session) []RunningCount {
	type key struct{ repo, trigger, person string }
	n := map[key]int{}
	for _, s := range sessions {
		if s.Status == SessionRunning {
			n[key{s.Repo, s.Trigger, s.Person}]++
		}
	}
	out := make([]RunningCount, 0, len(n))
	for k, v := range n {
		out = append(out, RunningCount{Repo: k.repo, Trigger: k.trigger, Person: k.person, N: v})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Repo != out[j].Repo {
			return out[i].Repo < out[j].Repo
		}
		if out[i].Trigger != out[j].Trigger {
			return out[i].Trigger < out[j].Trigger
		}
		return out[i].Person < out[j].Person
	})
	return out
}

// Running is the running sessions, totalled per repository, team, trigger
// and person.
type Running struct {
	Total    int
	Repos    map[string]int
	Teams    map[string]int
	Triggers map[string]int
	// People leaves out sessions without a person.
	People map[string]int
}

// Tally totals running counts with the caps' teams.
func (c Caps) Tally(counts []RunningCount) Running {
	r := Running{Repos: map[string]int{}, Teams: map[string]int{}, Triggers: map[string]int{}, People: map[string]int{}}
	for _, rc := range counts {
		r.Total += rc.N
		r.Repos[rc.Repo] += rc.N
		r.Triggers[rc.Trigger] += rc.N
		if team := c.TeamOf[rc.Repo]; team != "" {
			r.Teams[team] += rc.N
		}
		if rc.Person != "" {
			r.People[rc.Person] += rc.N
		}
	}
	return r
}

// CapHold says which cap holds a session back.
type CapHold struct {
	// Scope is repo, team, trigger or person; Name is the repository, the
	// team, the trigger or the person.
	Scope   string `json:"scope"`
	Name    string `json:"name"`
	Running int    `json:"running"`
	Max     int    `json:"max_running"`
}

func (h CapHold) String() string {
	if h.Scope == "person" {
		// Worded without the person or the numbers: whoever can list
		// sessions reads held reasons.
		return "its requester's running-session limit"
	}
	what := map[string]string{"repo": "repository", "team": "team", "trigger": "trigger"}[h.Scope]
	return fmt.Sprintf("%s %s has %d of its %d running sessions", what, h.Name, h.Running, h.Max)
}

// Hold returns the cap that keeps a session of this repository, trigger and
// person from starting now, or nil. The repository's cap is looked at
// first, then its team's, then the trigger's, then the person's.
func (c Caps) Hold(repo, trigger, person string, r Running) *CapHold {
	if n := c.Repos[repo]; n > 0 && repo != "" && r.Repos[repo] >= n {
		return &CapHold{Scope: "repo", Name: repo, Running: r.Repos[repo], Max: n}
	}
	if team := c.TeamOf[repo]; team != "" && repo != "" {
		if n := c.Teams[team]; n > 0 && r.Teams[team] >= n {
			return &CapHold{Scope: "team", Name: team, Running: r.Teams[team], Max: n}
		}
	}
	if n := c.Triggers[trigger]; n > 0 && r.Triggers[trigger] >= n {
		return &CapHold{Scope: "trigger", Name: trigger, Running: r.Triggers[trigger], Max: n}
	}
	if n := c.personCap(person); n > 0 && r.People[person] >= n {
		return &CapHold{Scope: "person", Name: person, Running: r.People[person], Max: n}
	}
	return nil
}

// Blocked returns the repositories, the triggers and the people whose
// queued and waiting sessions may not start now: a store's claim skips
// them. It says the same as Hold, in a form a query can use. No slice is
// nil, and "" is never in people.
func (c Caps) Blocked(counts []RunningCount) (repos, triggers, people []string) {
	r := c.Tally(counts)
	repos, triggers, people = []string{}, []string{}, []string{}
	seen := map[string]bool{}
	block := func(repo string) {
		if repo != "" && !seen[repo] {
			seen[repo] = true
			repos = append(repos, repo)
		}
	}
	for repo, n := range c.Repos {
		if n > 0 && r.Repos[repo] >= n {
			block(repo)
		}
	}
	for repo, team := range c.TeamOf {
		if n := c.Teams[team]; n > 0 && r.Teams[team] >= n {
			block(repo)
		}
	}
	for trigger, n := range c.Triggers {
		if n > 0 && r.Triggers[trigger] >= n {
			triggers = append(triggers, trigger)
		}
	}
	// Only a person with a running session can be at a cap.
	for person, running := range r.People {
		if n := c.personCap(person); n > 0 && running >= n {
			people = append(people, person)
		}
	}
	sort.Strings(repos)
	sort.Strings(triggers)
	sort.Strings(people)
	return repos, triggers, people
}
