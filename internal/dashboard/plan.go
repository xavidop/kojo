package dashboard

import (
	"net/http"
)

// approvePlan gives the go-ahead on the plan a session waits on: the work
// starts. Only operators reach it, as only they may start work here.
func (s *Server) approvePlan(w http.ResponseWriter, r *http.Request) { s.decidePlan(w, r, true) }

// declinePlan declines the plan a session waits on: the session ends
// without changing anything.
func (s *Server) declinePlan(w http.ResponseWriter, r *http.Request) { s.decidePlan(w, r, false) }

func (s *Server) decidePlan(w http.ResponseWriter, r *http.Request, approve bool) {
	id := identity(r)
	surface := "dashboard"
	if id.Token {
		surface = "cli"
	}
	if v := r.Header.Get("X-Kojo-Surface"); v == "mcp" || v == "cli" {
		surface = v
	}
	if err := s.d.Engine.DecidePlan(r.Context(), r.PathValue("id"), approve, id.Actor(), surface); err != nil {
		s.fail(w, r, err)
		return
	}
	ses, err := s.d.Store.GetSession(r.Context(), r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	ses.Checkpoint = nil // internal state, and large
	writeJSON(w, http.StatusAccepted, ses)
}
