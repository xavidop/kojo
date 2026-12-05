package core

import (
	"context"
	"encoding/json"
	"strconv"

	"github.com/xavidop/kojo/internal/store"
)

// ReportLinks makes links to shareable session reports (internal/report):
// a read-only, redacted page of a session that anyone with the link can
// open without a dashboard account. A pull request's description links the
// report instead of the dashboard's replay when settings/reports allows.
type ReportLinks interface {
	// For returns the address of a new link to the session's report, or
	// "" when settings/reports or the session do not allow one. public and
	// confidential are what the session knows of itself.
	For(ctx context.Context, ses *store.Session, public, confidential bool) (string, error)
}

// reportLink is the link a run's pull request descriptions use: made once
// per run, kept in memory only, never in the checkpoint (a link opens the
// report to anyone, so kōjō does not store it).
type reportLink struct {
	url string
}

// prepareReport makes the link to the session's report that the pull
// request descriptions this run writes point at, when the session may have
// one. Without it they link the dashboard, as before.
func (r *run) prepareReport(ctx context.Context) {
	if r.shared != nil || r.e.Reports == nil || r.st == nil {
		return
	}
	r.shared = &reportLink{}
	// Without the session's skills it cannot tell; it then asks for no
	// report.
	confidential := r.set == nil || r.confidential()
	u, err := r.e.Reports.For(ctx, r.ses, r.st.public(&r.ses.Request), confidential)
	if err != nil {
		r.log.Warn("could not make a link to the session's report; the description links the dashboard", "err", err)
		return
	}
	r.shared.url = u
}

// reportURL is the link prepareReport made, or "".
func (r *run) reportURL() string {
	if r.shared == nil {
		return ""
	}
	return r.shared.url
}

// reportAnchor is the place of a step on the report page.
func (r *run) reportAnchor(step string) string {
	if step == "" || r.ses.Result == nil || r.ses.Result.Provenance == nil {
		return ""
	}
	if s, ok := r.ses.Result.Provenance.Steps[step]; ok {
		return "#step-" + strconv.Itoa(s.Seq)
	}
	return ""
}

// sessionLinks closes a pull request's description: the session on the
// dashboard, for maintainers, and its report, for everyone else.
func (r *run) sessionLinks() string {
	link := r.sessionLink()
	if u := r.reportURL(); u != "" && link != "" {
		link += " · [Read-only report](" + u + "), no sign-in needed"
	}
	return link
}

// publicFacts is what decides whether a session is public, as its
// checkpoint records it (state).
type publicFacts struct {
	Private    bool           `json:"private,omitempty"`
	CloneURL   string         `json:"clone_url,omitempty"`
	Linked     []publicLinked `json:"linked,omitempty"`
	References []publicRef    `json:"references,omitempty"`
}

type publicLinked struct {
	Private bool   `json:"private,omitempty"`
	Skipped string `json:"skipped,omitempty"`
}

type publicRef struct {
	Repo string `json:"repo,omitempty"`
}

// public reports whether everything the session read was public when it
// ran: its repository (known once the session read it from the forge), the
// linked repositories it cloned, and its references. A session that can
// publish is refused a private reference next to a public repository, but
// a dry run is not, so a dry run with a reference counts as private.
func (st *state) public(req *store.Request) bool {
	f := publicFacts{Private: st.Private, CloneURL: st.CloneURL}
	for _, l := range st.Linked {
		f.Linked = append(f.Linked, publicLinked{Private: l.Private, Skipped: l.Skipped})
	}
	for _, ref := range st.References {
		f.References = append(f.References, publicRef{Repo: ref.Repo})
	}
	return f.public(req)
}

func (f *publicFacts) public(req *store.Request) bool {
	if f.CloneURL == "" || f.Private {
		return false
	}
	if req.Ticket != nil {
		// The request is a ticket's text, from an issue tracker kōjō
		// cannot tell is public (tickets.go).
		return false
	}
	if req.Alert != nil {
		// The request is a production error: its message and stack come
		// from a running application, not from the repository (alerts.go).
		return false
	}
	for _, l := range f.Linked {
		if l.Private && l.Skipped == "" {
			return false
		}
	}
	if req.DryRun {
		for _, ref := range f.References {
			if ref.Repo != "" {
				return false
			}
		}
	}
	return true
}

// PublicSession reports, from a stored session's checkpoint, whether
// everything it read came from repositories anyone could read when it ran.
// A session without a checkpoint, or that never read its repository, is
// not known to be public.
func PublicSession(ses *store.Session) bool {
	var f publicFacts
	if len(ses.Checkpoint) == 0 || json.Unmarshal(ses.Checkpoint, &f) != nil {
		return false
	}
	return f.public(&ses.Request)
}
