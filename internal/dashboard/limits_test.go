package dashboard_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
)

// Only an admin changes settings/limits; anyone signed in reads the limits
// and what counts against them, and sees why a queued session is held.
func TestLimitsAPI(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	const api, web = "forgejo/acme/api", "forgejo/acme/web"

	limits := map[string]any{"content": map[string]any{
		"teams":    map[string]any{"platform": map[string]any{"per_day_usd": 50, "per_month_usd": 800, "max_running": 1}},
		"repos":    map[string]any{api: map[string]any{"per_day_usd": 20}},
		"skills":   map[string]any{"fix-bug": map[string]any{"per_day_usd": 4, "per_month_usd": 60}},
		"triggers": map[string]any{"eval": map[string]any{"max_running": 2}},
	}, "message": "limits for platform"}
	assert.Equal(t, http.StatusForbidden, e.call(operatorTok, "PUT", "/api/v1/config/object?object=settings/limits", limits, nil),
		"an operator cannot change the limits that bind them")
	require.Equal(t, http.StatusOK, e.call(adminTok, "PUT", "/api/v1/config/object?object=settings/limits", limits, nil))
	bad := map[string]any{"content": map[string]any{"triggers": map[string]any{"nightly": map[string]any{"max_running": 1}}}}
	var refused map[string]any
	assert.Equal(t, http.StatusBadRequest, e.call(adminTok, "PUT", "/api/v1/config/object?object=settings/limits", bad, &refused))
	assert.Contains(t, refused["error"], `"nightly" is not a trigger`)

	_, err := e.cfg.Put(ctx, store.ScopeOrg, config.ObjRBAC, config.RBAC{
		Users: map[string][]string{"ana@example.com": {config.RoleAdmin}},
		Teams: map[string]config.Team{"platform": {Members: []string{"ben@example.com"}, Roles: []string{config.RoleOperator}, Repos: []string{api, web}}},
	}, "test", "")
	require.NoError(t, err)

	// One platform session runs; the next one is held by the team's cap.
	first, err := e.store.Enqueue(ctx, store.Request{Surface: "cli", Kind: store.KindManual, Repo: api, Text: "one"})
	require.NoError(t, err)
	held, err := e.store.Enqueue(ctx, store.Request{Surface: "cli", Kind: store.KindManual, Repo: web, Text: "two"})
	require.NoError(t, err)
	got, err := e.store.Claim(ctx, "w1", time.Minute)
	require.NoError(t, err)
	require.Equal(t, first.ID, got.ID)

	var rep struct {
		Workers int `json:"workers"`
		Install struct {
			PerDayUSD float64 `json:"per_day_usd"`
			Running   int     `json:"running"`
			Held      int     `json:"held"`
		} `json:"install"`
		Teams []struct {
			Name       string   `json:"name"`
			Repos      []string `json:"repos"`
			MaxRunning int      `json:"max_running"`
			Running    int      `json:"running"`
			Held       int      `json:"held"`
		} `json:"teams"`
		Repos []struct {
			Name      string  `json:"name"`
			Team      string  `json:"team"`
			PerDayUSD float64 `json:"per_day_usd"`
		} `json:"repos"`
		Triggers []struct {
			Name       string `json:"name"`
			MaxRunning int    `json:"max_running"`
		} `json:"triggers"`
		Skills []struct {
			Name        string  `json:"name"`
			PerDayUSD   float64 `json:"per_day_usd"`
			PerMonthUSD float64 `json:"per_month_usd"`
		} `json:"skills"`
	}
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/limits", nil, &rep))
	assert.InDelta(t, 200, rep.Install.PerDayUSD, 1e-9)
	assert.Equal(t, 1, rep.Install.Running)
	assert.Equal(t, 1, rep.Install.Held)
	require.Len(t, rep.Teams, 1)
	assert.Equal(t, "platform", rep.Teams[0].Name)
	assert.Equal(t, []string{api, web}, rep.Teams[0].Repos)
	assert.Equal(t, 1, rep.Teams[0].MaxRunning)
	assert.Equal(t, 1, rep.Teams[0].Running)
	assert.Equal(t, 1, rep.Teams[0].Held)
	require.Len(t, rep.Repos, 2)
	assert.Equal(t, api, rep.Repos[0].Name)
	assert.Equal(t, "platform", rep.Repos[0].Team)
	assert.InDelta(t, 20, rep.Repos[0].PerDayUSD, 1e-9)
	require.Len(t, rep.Triggers, 1)
	assert.Equal(t, "eval", rep.Triggers[0].Name)
	assert.Equal(t, 2, rep.Triggers[0].MaxRunning)
	require.Len(t, rep.Skills, 1)
	assert.Equal(t, "fix-bug", rep.Skills[0].Name)
	assert.InDelta(t, 4, rep.Skills[0].PerDayUSD, 1e-9)
	assert.InDelta(t, 60, rep.Skills[0].PerMonthUSD, 1e-9)

	type heldView struct {
		ID   string `json:"id"`
		Held *struct {
			Reason string `json:"reason"`
			Cap    *struct {
				Scope string `json:"scope"`
			} `json:"cap"`
		} `json:"held"`
	}
	var list struct {
		Sessions []heldView `json:"sessions"`
	}
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/sessions", nil, &list))
	reasons := map[string]string{}
	for _, s := range list.Sessions {
		if s.Held != nil {
			reasons[s.ID] = s.Held.Reason
		}
	}
	assert.Equal(t, map[string]string{held.ID: "team platform has 1 of its 1 running sessions"}, reasons,
		"only the queued session over a cap says so")

	var one heldView
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/sessions/"+held.ID, nil, &one))
	require.NotNil(t, one.Held)
	require.NotNil(t, one.Held.Cap)
	assert.Equal(t, "team", one.Held.Cap.Scope)

	// Once the first one is over, nothing holds the second.
	require.NoError(t, e.store.Release(ctx, first.ID, "w1", store.SessionSucceeded, time.Time{}))
	one = heldView{}
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/sessions/"+held.ID, nil, &one))
	assert.Nil(t, one.Held)
}

// People's spend is for operators and admins: a viewer reads the limits
// without the people rows, and is told they are hidden.
func TestLimitsAPIHidesPeopleFromViewers(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	limits := map[string]any{"content": map[string]any{
		"people": map[string]any{"default": map[string]any{"per_day_usd": 5}, "bo@example.com": map[string]any{"max_running": 1}},
	}}
	require.Equal(t, http.StatusOK, e.call(adminTok, "PUT", "/api/v1/config/object?object=settings/limits", limits, nil))
	ses, err := e.store.Enqueue(ctx, store.Request{Surface: "cli", Kind: store.KindManual, Repo: "forgejo/acme/api", Text: "one",
		Person: "ana@example.com"})
	require.NoError(t, err)
	require.NoError(t, e.store.AppendStep(ctx, &store.Step{SessionID: ses.ID, Kind: store.StepModel, Name: "orchestrator", CostUSD: 0.5}))

	type report struct {
		People []struct {
			Name          string  `json:"name"`
			Default       bool    `json:"default"`
			SpentMonthUSD float64 `json:"spent_month_usd"`
		} `json:"people"`
		PeopleHidden  bool `json:"people_hidden"`
		PeopleDefault *struct {
			PerDayUSD float64 `json:"per_day_usd"`
		} `json:"people_default"`
	}
	var viewer report
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/limits", nil, &viewer))
	assert.Empty(t, viewer.People, "a viewer sees no person's spend")
	assert.True(t, viewer.PeopleHidden)

	var operator report
	require.Equal(t, http.StatusOK, e.call(operatorTok, "GET", "/api/v1/limits", nil, &operator))
	assert.False(t, operator.PeopleHidden)
	require.Len(t, operator.People, 2)
	assert.Equal(t, "ana@example.com", operator.People[0].Name, "the most spent first")
	assert.True(t, operator.People[0].Default)
	assert.InDelta(t, 0.5, operator.People[0].SpentMonthUSD, 1e-9)
	assert.Equal(t, "bo@example.com", operator.People[1].Name)
	assert.False(t, operator.People[1].Default)
	require.NotNil(t, operator.PeopleDefault)
	assert.InDelta(t, 5, operator.PeopleDefault.PerDayUSD, 1e-9)
}
