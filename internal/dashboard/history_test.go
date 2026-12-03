package dashboard_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/store"
)

// StartHistory records a validated run whose bound is $2 a case, a case
// per unit of the limit.
func (f *fakeEval) StartHistory(ctx context.Context, skill string, spec store.HistoryRun, author string) (string, error) {
	if spec.Limit <= 0 {
		return "", fmt.Errorf("%w: the case limit is required", core.ErrRejected)
	}
	spec.Estimate = &store.HistoryEstimate{Cases: spec.Limit, PerSessionUSD: 2, MaxCostUSD: 2 * float64(spec.Limit)}
	run := &store.EvalRun{Skill: skill, Author: author, Status: store.EvalValidated, History: &spec}
	if err := f.st.PutEvalRun(ctx, run); err != nil {
		return "", err
	}
	return run.ID, nil
}

func (f *fakeEval) ConfirmHistory(ctx context.Context, id string, maxCostUSD float64, author string) (*store.EvalRun, error) {
	run, err := f.st.GetEvalRun(ctx, id)
	if err != nil {
		return nil, err
	}
	if maxCostUSD < run.History.Estimate.MaxCostUSD {
		return nil, fmt.Errorf("%w: the run costs at most $%.2f now", core.ErrRejected, run.History.Estimate.MaxCostUSD)
	}
	run.Status, run.History.ConfirmedBy = store.EvalRunning, author
	return run, f.st.PutEvalRun(ctx, run)
}

func TestHistoryEvalAPI(t *testing.T) {
	e := newEnv(t, nil)
	body := map[string]any{"skill": "fix-bug", "repo": "forgejo/acme/api", "test_cmd": "go test ./...", "limit": 2, "since": "2026-06-01"}

	assert.Equal(t, http.StatusForbidden, e.call(editorTok, "POST", "/api/v1/evals/history", body, nil), "live models: operators only")
	var started struct {
		ID string `json:"id"`
	}
	require.Equal(t, http.StatusAccepted, e.call(operatorTok, "POST", "/api/v1/evals/history", body, &started))
	require.NotEmpty(t, started.ID)

	var run store.EvalRun
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/evals/"+started.ID, nil, &run))
	require.NotNil(t, run.History)
	assert.Equal(t, "forgejo/acme/api", run.History.Repo)
	assert.Equal(t, "go test ./...", run.History.TestCmd)
	assert.Equal(t, 2, run.History.Limit)
	assert.Equal(t, time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC), run.History.Since)
	assert.Equal(t, "token:operator", run.Author)

	for name, bad := range map[string]any{
		"a since that is not a date": map[string]any{"skill": "fix-bug", "repo": "forgejo/acme/api", "test_cmd": "x", "limit": 2, "since": "last week"},
		"the runner refuses it":      map[string]any{"skill": "fix-bug", "repo": "forgejo/acme/api", "test_cmd": "x"},
		"an unknown field":           `{"skill":"fix-bug","limit":2,"validate_only":true}`,
	} {
		assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", "/api/v1/evals/history", bad, nil), name)
	}

	confirm := "/api/v1/evals/" + started.ID + "/confirm"
	assert.Equal(t, http.StatusForbidden, e.call(editorTok, "POST", confirm, map[string]any{"max_cost_usd": 4}, nil))
	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", confirm, map[string]any{}, nil), "the bound is required")
	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", confirm, map[string]any{"max_cost_usd": 3}, nil), "below the run's bound")
	require.Equal(t, http.StatusAccepted, e.call(operatorTok, "POST", confirm, map[string]any{"max_cost_usd": 4}, &run))
	assert.Equal(t, store.EvalRunning, run.Status)
	assert.Equal(t, http.StatusNotFound, e.call(operatorTok, "POST", "/api/v1/evals/evl_missing/confirm", map[string]any{"max_cost_usd": 4}, nil))

	audit, err := e.store.ListAudit(context.Background(), store.AuditFilter{})
	require.NoError(t, err)
	actions := map[string]bool{}
	for _, a := range audit {
		actions[a.Action] = true
	}
	assert.True(t, actions["eval.history.start"])
	assert.True(t, actions["eval.history.confirm"])
}
