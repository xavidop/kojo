package cli_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/xavidop/kojo/internal/cli"
	"github.com/xavidop/kojo/internal/store"
)

// kojo run --plan asks for a plan, stops at it, prints it and says how to
// answer; kojo sessions approve and decline answer it.
func TestPlanCommands(t *testing.T) {
	plan := &store.Plan{Skill: "build-feature", Why: "the request asked for a plan", Approach: "Add a CSV writer next to the JSON one.",
		Files: []string{"export/csv.go"}, Tests: []string{"go test ./export/"}, Status: store.PlanPending, MaxRevisions: 3,
		Estimate: &store.PlanEstimate{TypicalUSD: 2.5, Samples: 4}}
	waiting := store.Session{ID: "ses_3", Status: store.SessionWaiting, Repo: "github/acme/api", Result: &store.SessionResult{Plan: plan}}
	var asked struct {
		Plan bool `json:"plan"`
	}
	var decided []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/v1/sessions":
			_ = json.NewDecoder(r.Body).Decode(&asked)
			_ = json.NewEncoder(w).Encode(store.Session{ID: "ses_3", Status: store.SessionQueued})
		case r.URL.Path == "/api/v1/sessions/ses_3/steps":
			_ = json.NewEncoder(w).Encode(map[string]any{"steps": []store.Step{{Kind: store.StepPlan, Name: "plan for build-feature"}}})
		case r.URL.Path == "/api/v1/sessions/ses_3":
			_ = json.NewEncoder(w).Encode(waiting)
		case r.Method == "POST" && (r.URL.Path == "/api/v1/sessions/ses_3/plan/approve" || r.URL.Path == "/api/v1/sessions/ses_3/plan/decline"):
			decided = append(decided, r.URL.Path)
			if len(decided) > 1 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"request rejected: the plan was already decided (approved by token:operator)"}`))
				return
			}
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(store.Session{ID: "ses_3", Status: store.SessionQueued})
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
		}
	}))
	defer srv.Close()
	base := []string{"--server", srv.URL, "--token", "secret-token"}

	code, out, errOut := run(t, append(base, "run", "--repo", "github/acme/api", "--plan", "add CSV export")...)
	assert.Equal(t, cli.ExitOK, code, errOut)
	assert.True(t, asked.Plan)
	assert.Contains(t, out, "plan for build-feature, pending (the request asked for a plan)")
	assert.Contains(t, out, "Add a CSV writer next to the JSON one.")
	assert.Contains(t, out, "files likely to change:\n  - export/csv.go")
	assert.Contains(t, out, "recent build-feature sessions cost $2.50 (the median of 4)")
	assert.Contains(t, errOut, "waiting for the go-ahead on the plan: kojo sessions approve ses_3, or kojo sessions decline ses_3")

	code, _, errOut = run(t, append(base, "run", "--plan", "--dry-run", "x")...)
	assert.Equal(t, cli.ExitUsage, code)
	assert.Contains(t, errOut, "--plan or --dry-run")

	code, out, errOut = run(t, append(base, "sessions", "approve", "ses_3")...)
	assert.Equal(t, cli.ExitOK, code, errOut)
	assert.Equal(t, "plan approved: the work starts in ses_3\n", out)
	code, _, errOut = run(t, append(base, "sessions", "decline", "ses_3")...)
	assert.Equal(t, cli.ExitFailed, code)
	assert.Contains(t, errOut, "already decided")
	assert.Equal(t, []string{"/api/v1/sessions/ses_3/plan/approve", "/api/v1/sessions/ses_3/plan/decline"}, decided)
}
