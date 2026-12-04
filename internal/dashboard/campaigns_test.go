package dashboard_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
)

// campaignEnv is the test API with three enabled repositories and priced
// models at $2 a session.
func campaignEnv(t *testing.T) *env {
	t.Helper()
	e := newEnv(t, nil)
	ctx := context.Background()
	repos := map[string]config.RepoEntry{}
	for _, id := range []string{"forgejo/acme/svc-a", "forgejo/acme/svc-b", "forgejo/acme/web"} {
		repos[id] = config.RepoEntry{Enabled: true}
	}
	_, err := e.cfg.Put(ctx, store.ScopeOrg, config.ObjRepos, config.Repos{Repos: repos}, "test", "")
	require.NoError(t, err)
	price := &config.Price{InputPerMTok: 3, OutputPerMTok: 15}
	_, err = e.cfg.Put(ctx, store.ScopeOrg, config.ObjModels, config.ModelSettings{Tiers: map[string]config.Tier{
		"fast": {Provider: "mock", Model: "replay", Price: price}, "strong": {Provider: "mock", Model: "replay", Price: price}},
		Budgets: config.Budgets{PerSessionUSD: 2}}, "test", "")
	require.NoError(t, err)
	return e
}

type apiError struct {
	Error string `json:"error"`
}

func TestCampaignsThroughTheAPI(t *testing.T) {
	e := campaignEnv(t)
	ctx := context.Background()
	body := map[string]any{"title": "Logger v3", "task": "Move to logger v3.", "match": "forgejo/acme/svc-*", "repos": []string{"forgejo/acme/svc-a"}, "pilot": 0}

	var refused apiError
	assert.Equal(t, http.StatusForbidden, e.call(viewerTok, "POST", "/api/v1/campaigns", body, &refused), "a viewer cannot create one")
	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", "/api/v1/campaigns",
		map[string]any{"task": "x", "match": "forgejo/acme/*", "inputs": map[string]string{"KOJO_FIXTURE": "x"}}, &refused))
	assert.Contains(t, refused.Error, "KOJO_")
	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", "/api/v1/campaigns", map[string]any{"task": "x", "match": "gitlab/*/*"}, &refused))
	assert.Contains(t, refused.Error, "matches no repository")
	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", "/api/v1/campaigns", map[string]any{"task": "x", "teem": "y"}, &refused),
		"unknown fields are refused")
	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", "/api/v1/campaigns",
		map[string]any{"task": "x", "match": "forgejo/acme/*", "title": strings.Repeat("x", 201)}, &refused))
	assert.Contains(t, refused.Error, "a campaign title has at most 200")
	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", "/api/v1/campaigns",
		map[string]any{"task": "x", "match": "forgejo/acme/*", "title": "Logger v3\nCloses #1"}, &refused))
	assert.Contains(t, refused.Error, "one line")

	var c store.Campaign
	require.Equal(t, http.StatusCreated, e.call(operatorTok, "POST", "/api/v1/campaigns", body, &c))
	assert.Equal(t, store.CampaignPending, c.Status)
	assert.Equal(t, []string{"forgejo/acme/svc-a", "forgejo/acme/svc-b"}, c.Repos)
	assert.InDelta(t, 4, c.Estimate.MaxCostUSD, 1e-9)
	assert.Equal(t, 0, c.Pilot)
	assert.Equal(t, "token:operator", c.Author)

	var list struct {
		Campaigns []store.CampaignView `json:"campaigns"`
	}
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/campaigns", nil, &list))
	require.Len(t, list.Campaigns, 1)
	assert.Equal(t, c.ID, list.Campaigns[0].ID)
	assert.Equal(t, 2, list.Campaigns[0].Totals.Repos)
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/campaigns?status=running", nil, &list))
	assert.Empty(t, list.Campaigns)

	var view store.CampaignView
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/campaigns/"+c.ID, nil, &view))
	require.Len(t, view.Rows, 2)
	assert.Equal(t, store.ItemPending, view.Rows[0].Status)
	assert.Equal(t, http.StatusNotFound, e.call(viewerTok, "GET", "/api/v1/campaigns/cmp_missing", nil, nil))

	// Confirming needs the bound, at least the estimate, and an operator.
	path := "/api/v1/campaigns/" + c.ID
	assert.Equal(t, http.StatusForbidden, e.call(viewerTok, "POST", path+"/confirm", map[string]any{"max_cost_usd": 4}, nil))
	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", path+"/confirm", map[string]any{}, &refused))
	assert.Contains(t, refused.Error, "max_cost_usd is required")
	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", path+"/confirm", map[string]any{"max_cost_usd": 3}, &refused))
	assert.Contains(t, refused.Error, "$4.00")
	assert.Equal(t, http.StatusNotFound, e.call(operatorTok, "POST", "/api/v1/campaigns/cmp_missing/confirm", map[string]any{"max_cost_usd": 4}, nil))
	require.Equal(t, http.StatusOK, e.call(operatorTok, "POST", path+"/confirm", map[string]any{"max_cost_usd": 4}, &c))
	assert.Equal(t, store.CampaignRunning, c.Status)
	assert.Equal(t, "token:operator", c.ConfirmedBy)
	sessions, err := e.store.ListSessions(ctx, store.SessionFilter{Campaign: c.ID})
	require.NoError(t, err)
	assert.Len(t, sessions, 2, "confirming starts the sessions")

	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", path+"/continue", nil, &refused))
	assert.Contains(t, refused.Error, "only a paused campaign")
	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", path+"/retry", nil, &refused))
	assert.Contains(t, refused.Error, "nothing to retry")
	assert.Equal(t, http.StatusForbidden, e.call(viewerTok, "POST", path+"/cancel", nil, nil))

	require.Equal(t, http.StatusOK, e.call(operatorTok, "POST", path+"/cancel", nil, &c))
	assert.Equal(t, store.CampaignCancelled, c.Status)
	sessions, err = e.store.ListSessions(ctx, store.SessionFilter{Campaign: c.ID, Open: true})
	require.NoError(t, err)
	assert.Empty(t, sessions, "its queued sessions are cancelled")
	require.Equal(t, http.StatusOK, e.call(operatorTok, "POST", path+"/cancel", nil, &c), "cancelling again asks its open sessions again")
	assert.Equal(t, store.CampaignCancelled, c.Status)

	entries, err := e.store.ListAudit(ctx, store.AuditFilter{Action: "campaign."})
	require.NoError(t, err)
	var actions []string
	for _, en := range entries {
		if en.Target == c.ID {
			actions = append(actions, en.Action)
			assert.Equal(t, "token:operator", en.Actor)
		}
	}
	assert.ElementsMatch(t, []string{"campaign.create", "campaign.confirm", "campaign.cancel", "campaign.cancel"}, actions)
}

func TestCampaignsThroughMCP(t *testing.T) {
	e := campaignEnv(t)
	cs := mcpSession(t, e, operatorTok)
	list, err := cs.ListTools(context.Background(), nil)
	require.NoError(t, err)
	for _, tl := range list.Tools {
		if tl.Name == "kojo_campaign_create" {
			schema, err := json.Marshal(tl.InputSchema)
			require.NoError(t, err)
			assert.NotContains(t, string(schema), `"required"`, "a campaign may name a skill instead of a task: %s", schema)
		}
	}
	created, text, failed := tool(t, cs, "kojo_campaign_create", map[string]any{"title": "Logger v3", "task": "Move to logger v3.",
		"team": "", "match": "forgejo/acme/*", "pilot": 1, "max_parallel": 2})
	require.False(t, failed, text)
	id, _ := created["id"].(string)
	require.NotEmpty(t, id, text)
	assert.InDelta(t, 1, created["pilot"], 1e-9)
	est := created["estimate"].(map[string]any)
	assert.InDelta(t, 6, est["max_cost_usd"], 1e-9)

	_, text, failed = tool(t, cs, "kojo_campaign_confirm", map[string]any{"id": id, "max_cost_usd": 6})
	require.False(t, failed, text)
	shown, text, failed := tool(t, cs, "kojo_campaign", map[string]any{"id": id})
	require.False(t, failed, text)
	assert.Equal(t, store.CampaignRunning, shown["status"])
	assert.Len(t, shown["rows"], 3)
	listed, text, failed := tool(t, cs, "kojo_campaigns", map[string]any{"status": "running"})
	require.False(t, failed, text)
	assert.Len(t, listed["campaigns"], 1)
	_, text, failed = tool(t, cs, "kojo_campaign_continue", map[string]any{"id": id})
	assert.True(t, failed, "a running campaign is not continued: %s", text)
	_, text, failed = tool(t, cs, "kojo_campaign_retry", map[string]any{"id": id})
	assert.True(t, failed, text)
	cancelled, text, failed := tool(t, cs, "kojo_campaign_cancel", map[string]any{"id": id})
	require.False(t, failed, text)
	assert.Equal(t, store.CampaignCancelled, cancelled["status"])
}
