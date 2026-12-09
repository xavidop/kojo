package dashboard_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/mcp"
)

// bearer adds an API token to every request.
type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

// mcpSession connects an MCP client to the dashboard's API through the MCP
// handler, the way /mcp on the server does, with one API token.
func mcpSession(t *testing.T, e *env, token string) *sdk.ClientSession {
	t.Helper()
	srv := httptest.NewServer(mcp.Handler(e.srv.Config.Handler, "test"))
	t.Cleanup(srv.Close)
	c := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "0"}, nil)
	cs, err := c.Connect(context.Background(), &sdk.StreamableClientTransport{Endpoint: srv.URL, HTTPClient: &http.Client{Transport: bearer{token}}}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

// tool calls a tool and decodes the JSON it answered with. A tool error is
// returned as text, with failed set.
func tool(t *testing.T, cs *sdk.ClientSession, name string, args map[string]any) (out map[string]any, text string, failed bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: name, Arguments: args})
	require.NoError(t, err, name)
	for _, c := range res.Content {
		if tc, ok := c.(*sdk.TextContent); ok {
			text += tc.Text
		}
	}
	if !res.IsError {
		_ = json.Unmarshal([]byte(text), &out)
	}
	return out, text, res.IsError
}

func TestMCPCoversTheAPI(t *testing.T) {
	e := newEnv(t, nil)
	cs := mcpSession(t, e, adminTok)
	ctx := context.Background()

	list, err := cs.ListTools(ctx, nil)
	require.NoError(t, err)
	names := map[string]*sdk.Tool{}
	for _, tl := range list.Tools {
		names[tl.Name] = tl
		assert.NotEmpty(t, tl.Description, tl.Name)
		require.NotNil(t, tl.Annotations, tl.Name)
		assert.NotEmpty(t, tl.Annotations.Title, tl.Name)
	}
	// One tool per operation of the API (the routes of dashboard.Server),
	// besides the sign-in endpoints, the bulk audit export, a session's
	// report page as a file (a download, like the export; the tools make
	// and revoke links to it), approving a skill proposal, and approving
	// and rejecting a curator's proposal to team memory
	// (POST /knowledge/proposals/{id}/approve and /reject): only a person
	// signed in to the dashboard can decide one of those.
	want := []string{
		"kojo_run", "kojo_session", "kojo_sessions", "kojo_session_steps", "kojo_cancel", "kojo_session_messages", "kojo_session_message",
		"kojo_plan_approve", "kojo_plan_decline", "kojo_session_report_link", "kojo_session_report_revoke",
		"kojo_whoami", "kojo_stats", "kojo_limits", "kojo_agents", "kojo_mcp_servers", "kojo_doctor", "kojo_repos", "kojo_repo_factory", "kojo_users",
		"kojo_skills", "kojo_skill", "kojo_skill_validate", "kojo_skill_delete", "kojo_skill_tools", "kojo_schema",
		"kojo_drafts", "kojo_draft", "kojo_draft_create", "kojo_draft_update", "kojo_draft_delete", "kojo_draft_test", "kojo_draft_eval", "kojo_draft_activate",
		"kojo_proposals", "kojo_proposal", "kojo_proposal_start", "kojo_proposal_reject",
		"kojo_config", "kojo_config_get", "kojo_config_put", "kojo_config_export", "kojo_config_apply", "kojo_revisions", "kojo_revision", "kojo_rollback",
		"kojo_schedules", "kojo_schedule_propose",
		"kojo_audit", "kojo_evals", "kojo_eval", "kojo_eval_start", "kojo_eval_history", "kojo_eval_confirm",
		"kojo_memory", "kojo_memory_add", "kojo_memory_delete", "kojo_memory_erase", "kojo_memory_restore",
		"kojo_knowledge_flags", "kojo_knowledge_flag_dismiss", "kojo_knowledge_proposals", "kojo_knowledge_proposal", "kojo_knowledge_curate",
		"kojo_campaigns", "kojo_campaign", "kojo_campaign_create", "kojo_campaign_confirm", "kojo_campaign_continue",
		"kojo_campaign_cancel", "kojo_campaign_retry",
	}
	for _, n := range want {
		assert.Contains(t, names, n)
	}
	assert.Len(t, names, len(want), "a tool was added or removed: update this list and the MCP page of the docs")
	page, err := os.ReadFile("../../site/src/pages/docs/manage/mcp.md")
	require.NoError(t, err)
	for _, n := range want {
		assert.Contains(t, string(page), "`"+n+"`", "the MCP page of the docs does not list %s", n)
	}
	assert.True(t, names["kojo_config_get"].Annotations.ReadOnlyHint)
	assert.False(t, names["kojo_config_put"].Annotations.ReadOnlyHint)
	require.NotNil(t, names["kojo_rollback"].Annotations.DestructiveHint)
	assert.True(t, *names["kojo_rollback"].Annotations.DestructiveHint)
	require.Contains(t, names, "kojo_repo_factory")
	require.NotNil(t, names["kojo_repo_factory"].Annotations.DestructiveHint)
	assert.True(t, *names["kojo_repo_factory"].Annotations.DestructiveHint)

	// Reading.
	me, _, failed := tool(t, cs, "kojo_whoami", nil)
	require.False(t, failed)
	assert.Equal(t, "test", me["version"])
	for _, n := range []string{"kojo_stats", "kojo_limits", "kojo_agents", "kojo_mcp_servers", "kojo_doctor", "kojo_repos", "kojo_users", "kojo_schedules", "kojo_config", "kojo_drafts", "kojo_evals", "kojo_audit", "kojo_config_export", "kojo_skill_tools", "kojo_proposals",
		"kojo_knowledge_flags", "kojo_knowledge_proposals"} {
		_, text, failed := tool(t, cs, n, nil)
		assert.False(t, failed, "%s: %s", n, text)
	}
	sk, text, failed := tool(t, cs, "kojo_skill", map[string]any{"name": "build-feature"})
	require.False(t, failed, text)
	assert.Contains(t, text, "build-feature")
	assert.NotEmpty(t, sk)
	_, text, failed = tool(t, cs, "kojo_schema", map[string]any{"name": "kit"})
	require.False(t, failed, text)

	// Config: read, change, look at the history, roll back.
	before, text, failed := tool(t, cs, "kojo_config_get", map[string]any{"object": "settings/activation"})
	require.False(t, failed, text)
	first := before["revision"].(map[string]any)["id"].(string)
	changed, text, failed := tool(t, cs, "kojo_config_put", map[string]any{"object": "settings/activation",
		"content": map[string]any{"require_eval": false, "min_eval_pass_rate": 0.5}, "message": "from an MCP client"})
	require.False(t, failed, text)
	assert.Equal(t, true, changed["changed"])
	revs, text, failed := tool(t, cs, "kojo_revisions", map[string]any{"object": "settings/activation"})
	require.False(t, failed, text)
	assert.Len(t, revs["revisions"], 2)
	_, text, failed = tool(t, cs, "kojo_revision", map[string]any{"id": first})
	require.False(t, failed, text)
	_, text, failed = tool(t, cs, "kojo_rollback", map[string]any{"id": first})
	require.False(t, failed, text)
	assert.True(t, e.cfg.Snapshot("").Activation.RequireEval, "the rollback took the change back")

	dry, text, failed := tool(t, cs, "kojo_config_apply", map[string]any{"dry_run": true,
		"document": "version: 1\nobjects:\n  - scope: org\n    object: settings/activation\n    content:\n      require_eval: false\n"})
	require.False(t, failed, text)
	assert.Equal(t, true, dry["dry_run"])
	assert.True(t, e.cfg.Snapshot("").Activation.RequireEval, "a dry run writes nothing")

	// Moving a repository's settings to git: the path segments are escaped
	// one by one.
	e.forge.AddRepo("acme/api", "", map[string]string{"README.md": "api"})
	_, err = e.cfg.Put(ctx, "repo:forgejo/acme/api", "settings/merge_policy", map[string]any{"mode": "ask"}, "ana@acme.test", "")
	require.NoError(t, err)
	moved, text, failed := tool(t, cs, "kojo_repo_factory", map[string]any{"repo": "forgejo/acme/api"})
	require.False(t, failed, text)
	assert.Equal(t, []any{".factory/factory.yaml"}, moved["created"])

	// A skill draft: create, read, validate, save, eval, activate.
	created, text, failed := tool(t, cs, "kojo_draft_create", map[string]any{"name": "fix-bug"})
	require.False(t, failed, text)
	draft, _ := created["draft"].(map[string]any)
	if draft == nil {
		draft = created
	}
	id, _ := draft["id"].(string)
	require.NotEmpty(t, id, text)
	got, text, failed := tool(t, cs, "kojo_draft", map[string]any{"id": id})
	require.False(t, failed, text)
	gd, _ := got["draft"].(map[string]any)
	if gd == nil {
		gd = got
	}
	files, _ := gd["files"].(map[string]any)
	require.Contains(t, files, "SKILL.md", text)
	_, text, failed = tool(t, cs, "kojo_skill_validate", map[string]any{"files": files})
	require.False(t, failed, text)
	_, text, failed = tool(t, cs, "kojo_draft_update", map[string]any{"id": id, "files": files, "version": gd["version"]})
	require.False(t, failed, text)
	_, text, failed = tool(t, cs, "kojo_draft_eval", map[string]any{"id": id})
	require.False(t, failed, text)
	_, text, failed = tool(t, cs, "kojo_draft_activate", map[string]any{"id": id, "message": "from an MCP client"})
	require.False(t, failed, text)
	_, text, failed = tool(t, cs, "kojo_skill_delete", map[string]any{"name": "fix-bug"})
	require.False(t, failed, text)

	// Evals and memory.
	started, text, failed := tool(t, cs, "kojo_eval_start", map[string]any{"skill": "fix-bug"})
	require.False(t, failed, text)
	evalID, _ := started["id"].(string)
	require.NotEmpty(t, evalID, text)
	_, text, failed = tool(t, cs, "kojo_eval", map[string]any{"id": evalID})
	require.False(t, failed, text)
	hist, text, failed := tool(t, cs, "kojo_eval_history", map[string]any{"skill": "fix-bug", "repo": "forgejo/acme/api",
		"test_cmd": "go test ./...", "limit": 3, "since": "2026-06-01"})
	require.False(t, failed, text)
	histID, _ := hist["id"].(string)
	require.NotEmpty(t, histID, text)
	_, text, failed = tool(t, cs, "kojo_eval_confirm", map[string]any{"id": histID, "max_cost_usd": 1})
	assert.True(t, failed, "a bound below the run's is refused: %s", text)
	confirmed, text, failed := tool(t, cs, "kojo_eval_confirm", map[string]any{"id": histID, "max_cost_usd": 6})
	require.False(t, failed, text)
	assert.Equal(t, "running", confirmed["status"])
	added, text, failed := tool(t, cs, "kojo_memory_add", map[string]any{"topic": "tests", "content": "run make test before pushing"})
	require.False(t, failed, text)
	found, text, failed := tool(t, cs, "kojo_memory", map[string]any{"query": "make test"})
	require.False(t, failed, text)
	assert.Contains(t, text, "run make test before pushing")
	assert.NotEmpty(t, found)
	memID, _ := added["id"].(string)
	if memID == "" {
		if m, ok := added["memory"].(map[string]any); ok {
			memID, _ = m["id"].(string)
		}
	}
	require.NotEmpty(t, memID, text)
	_, text, failed = tool(t, cs, "kojo_memory_delete", map[string]any{"id": memID})
	require.False(t, failed, text)

	// A personal memory: saved for the token's own person, found with
	// scope mine and never in the team listing, erased by its owner.
	own, text, failed := tool(t, cs, "kojo_memory_add", map[string]any{"topic": "style", "content": "answer in short sentences", "scope": "personal"})
	require.False(t, failed, text)
	person, _ := own["person"].(string)
	require.NotEmpty(t, person, text)
	_, text, failed = tool(t, cs, "kojo_memory", map[string]any{"scope": "mine"})
	require.False(t, failed, text)
	assert.Contains(t, text, "answer in short sentences")
	_, text, failed = tool(t, cs, "kojo_memory", nil)
	require.False(t, failed, text)
	assert.NotContains(t, text, "answer in short sentences")
	erased, text, failed := tool(t, cs, "kojo_memory_erase", map[string]any{"person": person})
	require.False(t, failed, text)
	assert.InDelta(t, 1, erased["deleted"], 0.001, text)
}

// An MCP client can do what its token's role allows, and nothing more: the
// tools go through the API, which decides.
func TestMCPToolsObeyRoles(t *testing.T) {
	e := newEnv(t, nil)
	viewer := mcpSession(t, e, viewerTok)
	_, text, failed := tool(t, viewer, "kojo_config_get", map[string]any{"object": "settings/activation"})
	require.False(t, failed, text)
	for name, args := range map[string]map[string]any{
		"kojo_config_put":      {"object": "settings/activation", "content": map[string]any{"require_eval": false}},
		"kojo_config_export":   nil,
		"kojo_draft_create":    {"name": "fix-bug"},
		"kojo_memory_add":      {"topic": "x", "content": "y"},
		"kojo_run":             {"text": "do something"},
		"kojo_users":           nil,
		"kojo_proposal_start":  {"skill": "triage"},
		"kojo_campaign_create": {"task": "x", "match": "forgejo/acme/*"},
		"kojo_campaign_cancel": {"id": "cmp_x"},
	} {
		_, text, failed := tool(t, viewer, name, args)
		assert.True(t, failed, "%s must be refused for a viewer: %s", name, text)
		assert.Contains(t, text, "403", name)
	}
	assert.True(t, e.cfg.Snapshot("").Activation.RequireEval, "nothing changed")

	// An operator changes repositories but not the activation policy.
	operator := mcpSession(t, e, operatorTok)
	_, text, failed = tool(t, operator, "kojo_config_put", map[string]any{"object": "settings/activation", "content": map[string]any{"require_eval": false}})
	assert.True(t, failed, text)
	assert.Contains(t, text, "admin")
}

// TestMCPRefusesAnUnknownTokenFirst checks that /mcp asks the API about the
// token before it builds a server with every tool for the request. Building
// one costs about 18 ms and 7 MB of allocations, which any request with any
// bearer value used to get, along with the tool list.
func TestMCPRefusesAnUnknownTokenFirst(t *testing.T) {
	e := newEnv(t, nil)
	h := mcp.Handler(e.srv.Config.Handler, "test")
	call := func(token, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}
	list := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	initialize := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`
	for _, body := range []string{list, initialize} {
		rec := call("not-a-token-0123456789", body)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
		assert.Equal(t, `Bearer realm="kojo"`, rec.Header().Get("WWW-Authenticate"))
		assert.NotContains(t, rec.Body.String(), "kojo_run")
	}
	rec := call(viewerTok, initialize)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// In dev mode without OIDC, MCP without a token is the local admin, at
	// a local name only: the tools' calls carry the request's Host.
	dev := newEnv(t, func(b *config.Boot) { b.Dev = true })
	devMCP := mcp.Handler(dev.srv.Config.Handler, "test")
	for host, want := range map[string]int{"localhost:8080": http.StatusOK, "evil.example:8080": http.StatusUnauthorized} {
		r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(initialize))
		r.Host = host
		r.Header.Set("Authorization", "Bearer ")
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		rec := httptest.NewRecorder()
		devMCP.ServeHTTP(rec, r)
		assert.Equal(t, want, rec.Code, "%s: %s", host, rec.Body.String())
	}

	allocs := testing.AllocsPerRun(20, func() { call("not-a-token-0123456789", list) })
	assert.Less(t, allocs, 5000.0, "an unknown token costs no more than the API's own check")
}
