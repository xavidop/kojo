package cli_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/cli"
	"github.com/xavidop/kojo/internal/store"
)

func TestEvalHistory(t *testing.T) {
	var mu sync.Mutex
	var started map[string]any
	var confirmed []float64
	status := store.EvalValidating
	polls := 0
	pass := true
	current := func() store.EvalRun {
		passed, failed := store.CasePass, store.CaseFail
		accepted := true
		r := store.EvalRun{ID: "evl_h", Skill: "fix-bug", Status: status, History: &store.HistoryRun{Repo: "github/acme/api", Scanned: 5, Limit: 3,
			Skipped:  []store.HistorySkip{{PR: 9, Reason: "it changes no test file"}},
			Estimate: &store.HistoryEstimate{Cases: 2, PerSessionUSD: 3, MaxCostUSD: 6}},
			Cases: []store.EvalCase{
				{Name: "#1", Similarity: -1, History: &store.HistoryCase{State: store.CaseValid, Issue: 1, PR: 2}},
				{Name: "#3", Similarity: -1, History: &store.HistoryCase{State: store.CaseValid, Issue: 3, PR: 4}},
				{Name: "#5", Similarity: -1, History: &store.HistoryCase{State: store.CaseInvalid, Issue: 5, PR: 6, Reason: "the fix's tests pass without the fix"}},
			}}
		if status == store.EvalDone {
			r.Cases[0].History.State, r.Cases[0].Passed, r.Cases[0].CostUSD, r.Cases[0].Similarity = passed, true, 1.2, 0.8
			r.Cases[0].SessionID, r.Cases[0].History.CriticPassed = "ses_1", &accepted
			r.Cases[1].History.State, r.Cases[1].CostUSD, r.Cases[1].SessionID = failed, 2.5, "ses_2"
			r.Cases[1].History.Reason = "the fix's tests fail on the result (exit 1)"
			r.PassRate, r.CostUSD = 0.5, 3.7
			if pass {
				r.PassRate = 1
			}
		}
		return r
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/v1/evals/history":
			started = map[string]any{}
			_ = json.NewDecoder(r.Body).Decode(&started)
			status, polls = store.EvalValidating, 0
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "evl_h"})
		case r.Method == "POST" && r.URL.Path == "/api/v1/evals/evl_h/confirm":
			var in map[string]float64
			_ = json.NewDecoder(r.Body).Decode(&in)
			confirmed = append(confirmed, in["max_cost_usd"])
			status = store.EvalRunning
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(current())
		case r.URL.Path == "/api/v1/evals/evl_h":
			// Each state is seen once before the next.
			if polls++; polls > 1 {
				switch status {
				case store.EvalValidating:
					status = store.EvalValidated
				case store.EvalRunning:
					status = store.EvalDone
				}
			}
			_ = json.NewEncoder(w).Encode(current())
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
		}
	}))
	defer srv.Close()
	base := []string{"--server", srv.URL, "--token", "t", "eval", "fix-bug", "--history", "github/acme/api", "--test-cmd", "go test ./..."}
	with := func(args ...string) []string { return append(append([]string{}, base...), args...) }

	// Validation only: the cases, the skipped pull requests and the bound;
	// nothing is confirmed.
	code, out, errOut := run(t, with("--limit", "3", "--validate-only", "--since", "30d")...)
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Contains(t, out, "5 merged pull request(s) looked at, 3 case(s), 1 skipped")
	assert.Contains(t, out, "it changes no test file")
	assert.Contains(t, out, "the fix's tests pass without the fix")
	assert.Contains(t, out, "2 valid case(s); at most $6.00")
	assert.Empty(t, confirmed)
	assert.Equal(t, "github/acme/api", started["repo"])
	assert.Equal(t, "go test ./...", started["test_cmd"])
	assert.InDelta(t, 3, started["limit"], 0)
	assert.Equal(t, time.Now().UTC().AddDate(0, 0, -30).Format(time.DateOnly), started["since"])
	assert.NotContains(t, started, "engine", "no engine was named, so settings/agents decides")

	// --engine goes with the run: its cases' sessions run on that engine.
	code, _, errOut = run(t, with("--limit", "3", "--validate-only", "--engine", "codex")...)
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Equal(t, "codex", started["engine"])

	// A name that is no engine is refused before anything is started.
	started = nil
	code, _, errOut = run(t, with("--limit", "3", "--validate-only", "--engine", "nope")...)
	assert.Equal(t, cli.ExitUsage, code)
	assert.Contains(t, errOut, "--engine")
	assert.Nil(t, started)

	// Without --yes and without an answer, nothing runs.
	code, _, errOut = run(t, with("--limit", "3")...)
	assert.Equal(t, cli.ExitUsage, code)
	assert.Contains(t, errOut, "--yes")
	assert.Empty(t, confirmed)

	// --yes confirms the bound the run reported, then follows the run.
	code, out, errOut = run(t, with("--limit", "3", "--yes")...)
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Equal(t, []float64{6}, confirmed)
	assert.Contains(t, out, "100% passed the fix's tests")
	assert.Contains(t, out, "PASS")

	// An explicit bar applies.
	pass = false
	code, _, errOut = run(t, with("--limit", "3", "--yes", "--min-pass-rate", "0.9")...)
	assert.Equal(t, cli.ExitFailed, code)
	assert.Contains(t, errOut, "50% passed")

	for name, args := range map[string][]string{
		"no limit":            with(),
		"a limit over 50":     with("--limit", "51"),
		"local":               with("--limit", "3", "--local"),
		"a since that is bad": with("--limit", "3", "--since", "yesterday"),
	} {
		code, _, _ := run(t, args...)
		assert.Equal(t, cli.ExitUsage, code, name)
	}
	code, _, _ = run(t, "--server", srv.URL, "eval", "fix-bug", "--history", "github/acme/api", "--limit", "3")
	assert.Equal(t, cli.ExitUsage, code, "the test command is required")
	code, _, _ = run(t, "--server", srv.URL, "eval", "fix-bug", "--test-cmd", "make test")
	assert.Equal(t, cli.ExitUsage, code, "--test-cmd goes with --history")
}
