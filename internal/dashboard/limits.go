package dashboard

import (
	"context"
	"net/http"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/store"
)

// limits is GET /api/v1/limits: every team, repository, skill, person and
// trigger with its limits (settings/limits) and what counts against them
// now, and the install against the budgets of settings/models. People are
// listed for operators and admins only: the rows name people's spend.
func (s *Server) limits(w http.ResponseWriter, r *http.Request) {
	if s.d.Engine == nil {
		writeError(w, http.StatusServiceUnavailable, "no engine: limits are not available")
		return
	}
	rep, err := s.d.Engine.LimitsReport(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if !identity(r).Can(config.RoleOperator) {
		rep.HidePeople()
	}
	writeJSON(w, http.StatusOK, rep)
}

// listedSession is a session as GET /sessions lists it: with the limit that
// keeps it from starting, when one does.
type listedSession struct {
	store.Session
	Held *core.Hold `json:"held,omitempty"`
}

func (s *Server) withHolds(ctx context.Context, list []store.Session) ([]listedSession, error) {
	out := make([]listedSession, len(list))
	for i := range list {
		out[i].Session = list[i]
	}
	if s.d.Engine == nil {
		return out, nil
	}
	holds, err := s.d.Engine.Holds(ctx, list)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].Held = holds[out[i].ID]
	}
	return out, nil
}
