package dashboard

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
)

// HistoryEvaluator runs evals from a repository's own history: merged pull
// requests that fixed an issue, replayed at the commit before the fix and
// judged by the fix's tests. internal/eval implements it.
type HistoryEvaluator interface {
	// StartHistory mines and validates the cases in the background and
	// returns the run's ID at once. No model runs before ConfirmHistory.
	StartHistory(ctx context.Context, skill string, spec store.HistoryRun, author string) (string, error)
	// ConfirmHistory starts the model runs of a validated run, unless its
	// cost bound is now above maxCostUSD.
	ConfirmHistory(ctx context.Context, id string, maxCostUSD float64, author string) (*store.EvalRun, error)
}

func (s *Server) startHistoryEval(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Skill   string `json:"skill"`
		Repo    string `json:"repo"`
		TestCmd string `json:"test_cmd"`
		Limit   int    `json:"limit"`
		Since   string `json:"since"`
		Engine  string `json:"engine"`
	}
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	if err := config.CheckEngineChoice(in.Engine); err != nil {
		s.fail(w, r, bad(err.Error()))
		return
	}
	if s.d.History == nil {
		s.fail(w, r, bad("evals from a repository's history are not available in this process"))
		return
	}
	spec := store.HistoryRun{Repo: in.Repo, TestCmd: in.TestCmd, Limit: in.Limit, Engine: in.Engine}
	if since := strings.TrimSpace(in.Since); since != "" {
		t, err := parseSince(since)
		if err != nil {
			s.fail(w, r, bad("since: "+err.Error()))
			return
		}
		spec.Since = t
	}
	id, err := s.d.History.StartHistory(r.Context(), in.Skill, spec, identity(r).Actor())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.audit(r, "eval.history.start", in.Skill, map[string]any{"run": id, "repo": in.Repo, "limit": in.Limit})
	writeJSON(w, http.StatusAccepted, map[string]string{"id": id})
}

// parseSince reads a date (2026-06-01) or an RFC 3339 time.
func parseSince(s string) (time.Time, error) {
	if t, err := time.Parse(time.DateOnly, s); err == nil {
		return t.UTC(), nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, bad("give a date (2026-06-01) or an RFC 3339 time")
	}
	return t.UTC(), nil
}

func (s *Server) confirmHistoryEval(w http.ResponseWriter, r *http.Request) {
	var in struct {
		MaxCostUSD float64 `json:"max_cost_usd"`
	}
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	if in.MaxCostUSD <= 0 {
		s.fail(w, r, bad("max_cost_usd is required: the cost bound you agree to, as the run's estimate reports it"))
		return
	}
	if s.d.History == nil {
		s.fail(w, r, bad("evals from a repository's history are not available in this process"))
		return
	}
	run, err := s.d.History.ConfirmHistory(r.Context(), r.PathValue("id"), in.MaxCostUSD, identity(r).Actor())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.audit(r, "eval.history.confirm", run.Skill, map[string]any{"run": run.ID, "repo": run.History.Repo,
		"cases": run.History.Estimate.Cases, "max_cost_usd": run.History.Estimate.MaxCostUSD})
	writeJSON(w, http.StatusAccepted, run)
}
