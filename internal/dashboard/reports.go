package dashboard

import (
	"errors"
	"net/http"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/report"
)

// newReports builds the report service from the dashboard's own deps, for a
// server whose deps bring none.
func newReports(d Deps) *report.Service {
	o := report.Options{PublicURL: d.Boot.Server.PublicURL, Secret: d.Boot.Server.Auth.SessionSecret, Store: d.Store,
		Config: d.Config, Public: core.PublicSession, Log: d.Log}
	if d.Skills != nil {
		o.ConfidentialSkill = d.Skills.BuiltinConfidential
	}
	return report.New(o)
}

// reportError maps the report service's errors to answers: a refusal
// with its reason, and a server that cannot make links.
func (s *Server) reportError(w http.ResponseWriter, r *http.Request, err error) {
	var refused *report.Refused
	switch {
	case errors.As(err, &refused):
		writeError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, report.ErrUnavailable):
		writeError(w, http.StatusServiceUnavailable, err.Error())
	default:
		s.fail(w, r, err)
	}
}

// shareReport makes a link to a session's report: POST
// /sessions/{id}/report, with an optional "ttl" no longer than
// settings/reports allows.
func (s *Server) shareReport(w http.ResponseWriter, r *http.Request) {
	var in struct {
		TTL config.Duration `json:"ttl"`
	}
	if r.ContentLength != 0 {
		if err := decode(r, &in); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	l, err := s.reports.Share(r.Context(), r.PathValue("id"), time.Duration(in.TTL), identity(r).Actor())
	if err != nil {
		s.reportError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, l)
}

// revokeReport ends every link to a session's report made so far: DELETE
// /sessions/{id}/report. Admins only.
func (s *Server) revokeReport(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	n, err := s.reports.Revoke(r.Context(), id, identity(r).Actor())
	if err != nil {
		s.reportError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"session": id, "revoked": true, "revocations": n})
}

// sessionReport is the report page of a session as a file: GET
// /sessions/{id}/report, under the same rules as a link (kojo sessions
// report --html).
func (s *Server) sessionReport(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	page, err := s.reports.HTML(r.Context(), id)
	if err != nil {
		s.reportError(w, r, err)
		return
	}
	s.audit(r, "report.export", id, nil)
	report.SetHeaders(w.Header())
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(page)
}
