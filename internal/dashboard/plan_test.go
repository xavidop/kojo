package dashboard_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/store"
)

// waitingOnPlan stores a session that wrote a plan and waits for the
// go-ahead, as the core leaves one: its checkpoint in the plan phase and a
// pending approval of kind plan.
func waitingOnPlan(t *testing.T, e *env) *store.Session {
	t.Helper()
	ctx := context.Background()
	ses, err := e.store.Enqueue(ctx, store.Request{Surface: "cli", Kind: store.KindManual, Text: "add CSV export", Plan: true,
		Actor: store.Actor{ID: "token:operator", Trusted: true}})
	require.NoError(t, err)
	plan := &store.Plan{Skill: "build-feature", Why: "the request asked for a plan", Approach: "Add an exporter.", Status: store.PlanPending,
		MaxRevisions: 3, Deadline: time.Now().Add(time.Hour)}
	ap := &store.Approval{SessionID: ses.ID, Kind: "plan", Title: "Go ahead with this plan?", Deadline: plan.Deadline}
	require.NoError(t, e.store.PutApproval(ctx, ap))
	plan.ApprovalID = ap.ID
	ses.Status, ses.Result = store.SessionWaiting, &store.SessionResult{Plan: plan}
	ses.Checkpoint, err = json.Marshal(map[string]any{"phase": "plan", "plan": map[string]any{"current": plan}})
	require.NoError(t, err)
	require.NoError(t, e.store.UpdateSession(ctx, ses))
	return ses
}

// An operator approves a session's plan through the API and MCP; a viewer
// cannot, and a decided plan is not decided twice.
func TestPlanDecisionsOverTheAPIAndMCP(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()

	ses := waitingOnPlan(t, e)
	path := "/api/v1/sessions/" + ses.ID + "/plan/"
	assert.Equal(t, http.StatusForbidden, e.call(viewerTok, "POST", path+"approve", nil, nil), "deciding needs the operator role")

	var got store.Session
	require.Equal(t, http.StatusAccepted, e.call(operatorTok, "POST", path+"approve", nil, &got))
	assert.Equal(t, store.SessionQueued, got.Status, "the decision makes the session runnable")
	assert.Empty(t, got.Checkpoint, "the checkpoint is not part of the answer")
	ap, err := e.store.GetApproval(ctx, ses.Result.Plan.ApprovalID)
	require.NoError(t, err)
	assert.Equal(t, "approved", ap.Status)
	assert.Equal(t, "token:operator", ap.DecidedBy)

	var errOut map[string]string
	require.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", path+"decline", nil, &errOut))
	assert.Contains(t, errOut["error"], "already decided")
	assert.Equal(t, http.StatusNotFound, e.call(operatorTok, "POST", "/api/v1/sessions/ses_missing/plan/approve", nil, nil))

	// A session that waits on no plan.
	var plain store.Session
	require.Equal(t, http.StatusAccepted, e.call(operatorTok, "POST", "/api/v1/sessions", map[string]any{"text": "build the export"}, &plain))
	require.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", "/api/v1/sessions/"+plain.ID+"/plan/approve", nil, &errOut))
	assert.Contains(t, errOut["error"], "not waiting for the go-ahead on a plan")

	// MCP: one tool declines, through the same endpoint.
	other := waitingOnPlan(t, e)
	cs := mcpSession(t, e, operatorTok)
	out, text, failed := tool(t, cs, "kojo_plan_decline", map[string]any{"id": other.ID})
	require.False(t, failed, text)
	assert.Equal(t, other.ID, out["id"])
	ap, err = e.store.GetApproval(ctx, other.Result.Plan.ApprovalID)
	require.NoError(t, err)
	assert.Equal(t, "denied", ap.Status)
	_, text, failed = tool(t, mcpSession(t, e, viewerTok), "kojo_plan_approve", map[string]any{"id": other.ID})
	assert.True(t, failed)
	assert.Contains(t, text, "403")

	decided, err := e.store.ListAudit(ctx, store.AuditFilter{Action: "plan.decide"})
	require.NoError(t, err)
	require.Len(t, decided, 2)
	surfaces := map[string]bool{}
	for _, d := range decided {
		var detail struct {
			Surface string `json:"surface"`
		}
		require.NoError(t, json.Unmarshal(d.Detail, &detail))
		surfaces[detail.Surface] = true
	}
	assert.Equal(t, map[string]bool{"cli": true, "mcp": true}, surfaces)
}

// A request asks for a plan with plan: true; a dry run cannot.
func TestCreateSessionWithAPlan(t *testing.T) {
	e := newEnv(t, nil)
	var ses store.Session
	require.Equal(t, http.StatusAccepted, e.call(operatorTok, "POST", "/api/v1/sessions", map[string]any{"text": "build the export", "plan": true}, &ses))
	assert.True(t, ses.Request.Plan)
	var errOut map[string]string
	require.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", "/api/v1/sessions",
		map[string]any{"text": "build the export", "plan": true, "dry_run": true}, &errOut))
	assert.Contains(t, errOut["error"], "does not wait for a plan")
}
