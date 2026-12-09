package report

import (
	"encoding/json"
	"fmt"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
)

// Facts are what decides, besides settings/reports, whether a session may
// have a report.
type Facts struct {
	// Repo is the session's repository, forge/owner/name; empty for a
	// session about none.
	Repo string
	// Public is true only when the session's repository was public when
	// the session ran, and so was everything it read beside it (linked and
	// reference repositories). Unknown counts as private.
	Public bool
	// Confidential is set when the request was confidential or the session
	// ran a skill marked confidential.
	Confidential bool
	// Kind is the request's kind.
	Kind string
}

// Refused says why a session may not have a report. Its text is shown to
// the operator who asked for one.
type Refused struct{ Reason string }

func (r *Refused) Error() string { return "no report for this session: " + r.Reason }

func refuse(format string, a ...any) error { return &Refused{Reason: fmt.Sprintf(format, a...)} }

// Decide applies settings/reports to a session. A confidential session never
// has a report, whatever the settings say.
func Decide(set config.ReportSettings, f Facts) error {
	switch {
	case f.Confidential:
		return refuse("it is confidential: it ran a skill marked confidential (such as security-audit), or its request was confidential")
	case f.Kind == store.KindImprove:
		return refuse("it is a self-improvement session, whose evidence and proposal stay in the dashboard")
	case f.Kind == store.KindCurate:
		return refuse("it is a curator session, whose evidence and proposal stay in the dashboard")
	case f.Repo == "":
		return refuse("it is about no repository")
	}
	switch set.ModeOrDefault() {
	case config.ReportsOff:
		return refuse("settings/reports is off for %s", f.Repo)
	case config.ReportsPublicRepos:
		if !f.Public {
			return refuse("settings/reports allows public repositories only, and %s was private, or not known to be public, when the session ran (or the session read a private repository)", f.Repo)
		}
	case config.ReportsAll:
	default:
		return refuse("settings/reports has an unknown mode")
	}
	return nil
}

// confidential reports whether a stored session is confidential: its
// request says so, a subagent step recorded that its skill is (the core
// records it before the skill runs), or the request or a subagent step
// names a skill isConfidential knows as confidential (the built-in
// security-audit, for sessions recorded before the flag was).
func confidential(ses *store.Session, steps []store.Step, isConfidential func(string) bool) bool {
	if ses.Request.Confidential {
		return true
	}
	known := func(name string) bool { return name != "" && isConfidential != nil && isConfidential(name) }
	if known(ses.Request.Skill) {
		return true
	}
	for i := range steps {
		st := &steps[i]
		if st.Kind != store.StepSubagent {
			continue
		}
		if known(st.Name) {
			return true
		}
		var in struct {
			Confidential bool `json:"confidential"`
		}
		if len(st.Input) > 0 && json.Unmarshal(st.Input, &in) == nil && in.Confidential {
			return true
		}
	}
	return false
}
