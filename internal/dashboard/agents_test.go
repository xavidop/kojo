package dashboard_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
)

const agentsKey = "sk-test-secret-0123456789"

// provider is a model list that accepts agentsKey and counts its requests.
func provider(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		if r.Header.Get("x-api-key") != agentsKey {
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

// mcpUpstream is an in-process MCP server offering one tool.
func mcpUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	s := sdk.NewServer(&sdk.Implementation{Name: "up", Version: "1"}, nil)
	type none struct{}
	sdk.AddTool(s, &sdk.Tool{Name: "search", Description: "Find pages", Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true}},
		func(context.Context, *sdk.CallToolRequest, none) (*sdk.CallToolResult, any, error) {
			return &sdk.CallToolResult{}, nil, nil
		})
	h := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return s }, nil)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func agentsEnv(t *testing.T) *env {
	t.Helper()
	return newEnv(t, func(b *config.Boot) {
		b.Dev = true
		// The test providers listen on loopback, which dev mode alone
		// does not open for doctor's probe.
		b.Sandbox.Proxy.PrivateHosts = []string{"127.0.0.1"}
		b.Credentials = map[string]config.NamedCredential{"anthropic": {Value: agentsKey}, "docs": {Value: "docs-secret-9876543210"}}
	})
}

func put(t *testing.T, e *env, scope, obj string, v any) {
	t.Helper()
	_, err := e.cfg.Put(context.Background(), scope, obj, v, "test", "")
	require.NoError(t, err)
}

type agentRow struct {
	Engine  string   `json:"engine"`
	Model   string   `json:"model"`
	Version string   `json:"version"`
	Skills  []string `json:"skills"`
	Default bool     `json:"default"`
	Doctor  struct {
		Status string `json:"status"`
		Detail string `json:"detail"`
	} `json:"doctor"`
}

func TestAgentsListsEnginesAndCachesVerdicts(t *testing.T) {
	e := agentsEnv(t)
	prov, hits := provider(t)
	price := &config.EnginePrice{InputPerMTok: 5, OutputPerMTok: 25, CachedInputPerMTok: 0.5}
	put(t, e, store.ScopeOrg, config.ObjAgents, config.AgentSettings{
		Default: "claude-code", Skills: map[string]string{"fix-bug": "claude-code", "triage": "kojo"},
		Engines: map[string]config.EngineConfig{"claude-code": {Credential: "anthropic", Model: "claude-opus-5-5", BaseURL: prov.URL, Price: price}}})

	var rows []agentRow
	require.Equal(t, 200, e.call(operatorTok, "GET", "/api/v1/agents", nil, &rows))
	require.Len(t, rows, 2)
	assert.Equal(t, "kojo", rows[0].Engine)
	assert.Equal(t, "ok", rows[0].Doctor.Status)
	assert.Empty(t, rows[0].Model)
	assert.False(t, rows[0].Default)
	assert.Equal(t, []string{"triage"}, rows[0].Skills)
	assert.Equal(t, "claude-code", rows[1].Engine)
	assert.Equal(t, "claude-opus-5-5", rows[1].Model)
	assert.True(t, rows[1].Default)
	assert.Equal(t, []string{"fix-bug"}, rows[1].Skills)
	assert.Equal(t, "ok", rows[1].Doctor.Status, rows[1].Doctor.Detail)
	assert.Equal(t, int32(1), hits.Load())

	// A second call inside the minute does not send the key again.
	require.Equal(t, 200, e.call(operatorTok, "GET", "/api/v1/agents", nil, &rows))
	assert.Equal(t, int32(1), hits.Load())

	// A changed entry is checked again.
	put(t, e, store.ScopeOrg, config.ObjAgents, config.AgentSettings{
		Engines: map[string]config.EngineConfig{"claude-code": {Credential: "anthropic", Model: "claude-opus-5-5", Version: "2.1.0", BaseURL: prov.URL, Price: price}}})
	require.Equal(t, 200, e.call(operatorTok, "GET", "/api/v1/agents", nil, &rows))
	assert.Equal(t, int32(2), hits.Load())
	assert.Equal(t, "2.1.0", rows[1].Version)
	assert.False(t, rows[1].Default)
}

func TestAgentsRepositoryScopeAndRefusedKey(t *testing.T) {
	e := agentsEnv(t)
	prov, _ := provider(t)
	price := &config.EnginePrice{InputPerMTok: 5, OutputPerMTok: 25, CachedInputPerMTok: 0.5}
	put(t, e, store.ScopeOrg, config.ObjAgents, config.AgentSettings{
		Engines: map[string]config.EngineConfig{"claude-code": {Credential: "anthropic", Model: "claude-opus-5-5", BaseURL: prov.URL, Price: price}}})
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("echo " + agentsKey))
	}))
	defer bad.Close()
	put(t, e, "repo:forgejo/acme/api", config.ObjAgents, config.AgentSettings{Default: "codex",
		Engines: map[string]config.EngineConfig{"codex": {Credential: "anthropic", Model: "gpt-6.2-sol", BaseURL: bad.URL, Price: price}}})

	var org, repo []agentRow
	require.Equal(t, 200, e.call(operatorTok, "GET", "/api/v1/agents", nil, &org))
	require.Equal(t, 200, e.call(operatorTok, "GET", "/api/v1/agents?repo=forgejo/acme/api", nil, &repo))
	assert.Len(t, org, 2)
	require.Len(t, repo, 3)
	assert.Equal(t, "codex", repo[2].Engine)
	assert.True(t, repo[2].Default)
	assert.Equal(t, "fail", repo[2].Doctor.Status)
	assert.NotContains(t, repo[2].Doctor.Detail, agentsKey)

	assert.Equal(t, 400, e.call(operatorTok, "GET", "/api/v1/agents?repo=nonsense", nil, nil))
}

func TestAgentsAndServersNeedRoles(t *testing.T) {
	e := agentsEnv(t)
	for _, tok := range []string{viewerTok, editorTok} {
		assert.Equal(t, 403, e.call(tok, "GET", "/api/v1/agents", nil, nil))
		assert.Equal(t, 403, e.call(tok, "GET", "/api/v1/mcp/servers", nil, nil))
	}
	assert.Equal(t, 200, e.call(operatorTok, "GET", "/api/v1/agents", nil, nil))
	assert.Equal(t, 403, e.call(operatorTok, "GET", "/api/v1/mcp/servers", nil, nil))
	assert.Equal(t, 200, e.call(adminTok, "GET", "/api/v1/mcp/servers", nil, nil))
}

func TestMCPServersListsLiveToolsAndFailuresApart(t *testing.T) {
	e := agentsEnv(t)
	up := mcpUpstream(t)
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()
	put(t, e, store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
		"docs":  {URL: up.URL, Credential: "docs", Tools: []string{"*"}, Skills: []string{"fix-bug"}},
		"down":  {URL: deadURL, Tools: []string{"*"}},
		"local": {Command: []string{"npx", "srv"}, Tools: []string{"a"}},
	}})
	put(t, e, "repo:forgejo/acme/api", config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
		"extra": {URL: up.URL, Tools: []string{"search"}},
	}})

	type row struct {
		Name         string   `json:"name"`
		URL          string   `json:"url"`
		Command      []string `json:"command"`
		ToolsAllowed []string `json:"tools_allowed"`
		Skills       []string `json:"skills"`
		Live         []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			ReadOnly    bool   `json:"read_only"`
			Destructive bool   `json:"destructive"`
		} `json:"live"`
		Error string `json:"error"`
	}
	var rows []row
	require.Equal(t, 200, e.call(adminTok, "GET", "/api/v1/mcp/servers", nil, &rows))
	require.Len(t, rows, 3)
	by := map[string]row{}
	for _, r := range rows {
		by[r.Name] = r
	}
	require.Len(t, by["docs"].Live, 1)
	assert.Equal(t, "search", by["docs"].Live[0].Name)
	assert.Equal(t, "Find pages", by["docs"].Live[0].Description)
	assert.True(t, by["docs"].Live[0].ReadOnly)
	assert.Equal(t, []string{"fix-bug"}, by["docs"].Skills)
	assert.Empty(t, by["docs"].Error)

	assert.Nil(t, by["down"].Live)
	assert.Contains(t, by["down"].Error, "cannot connect: ")
	assert.NotContains(t, by["down"].Error, "127.0.0.1")

	assert.Nil(t, by["local"].Live)
	assert.Empty(t, by["local"].Error)
	assert.Equal(t, []string{"npx", "srv"}, by["local"].Command)

	// A repository's scope is the merged list; no credential value shows.
	var raw json.RawMessage
	require.Equal(t, 200, e.call(adminTok, "GET", "/api/v1/mcp/servers?scope=repo:forgejo/acme/api", nil, &raw))
	var merged []row
	require.NoError(t, json.Unmarshal(raw, &merged))
	assert.Len(t, merged, 4)
	assert.NotContains(t, string(raw), "docs-secret")
	// No row has a credential key; "credential" is only how docs signs in.
	assert.False(t, strings.Contains(string(raw), `"credential":`))
	assert.Equal(t, 1, strings.Count(string(raw), `"credential"`))
	assert.Contains(t, string(raw), `"login":{"kind":"credential","status":""}`)

	assert.Equal(t, 400, e.call(adminTok, "GET", "/api/v1/mcp/servers?scope=nonsense", nil, nil))
	assert.Equal(t, 400, e.call(adminTok, "GET", "/api/v1/mcp/servers?scope=repo:x", nil, nil))
}

// An engine's key goes to its base_url, so settings/agents is refused with
// a plain http one outside dev mode, in any scope.
func TestAgentsBaseURLNeedsHTTPSOutsideDev(t *testing.T) {
	body := func(url string) map[string]any {
		return map[string]any{"content": map[string]any{"engines": map[string]any{"claude-code": map[string]any{
			"credential": "anthropic", "model": "claude-opus-5-5", "base_url": url,
			"price": map[string]any{"input_per_mtok": 5, "output_per_mtok": 25, "cached_input_per_mtok": 0.5}}}}}
	}
	e := newEnv(t, func(b *config.Boot) {
		b.Credentials = map[string]config.NamedCredential{"anthropic": {Value: agentsKey}}
	})
	for _, scope := range []string{"", "&scope=repo:forgejo/acme/api"} {
		var refused map[string]any
		assert.Equal(t, http.StatusBadRequest, e.call(adminTok, "PUT", "/api/v1/config/object?object=settings/agents"+scope,
			body("http://gateway.acme.example/v1"), &refused), scope)
		assert.Contains(t, refused["error"], "engines.claude-code: base_url must use https")
		var ok map[string]any
		assert.Equal(t, http.StatusOK, e.call(adminTok, "PUT", "/api/v1/config/object?object=settings/agents"+scope,
			body("https://gateway.acme.example/v1"), &ok), "%s: %v", scope, ok)
	}

	dev := agentsEnv(t)
	var ok map[string]any
	assert.Equal(t, http.StatusOK, dev.call(adminTok, "PUT", "/api/v1/config/object?object=settings/agents",
		body("http://gateway.acme.example/v1"), &ok), "dev mode takes http: %v", ok)
}

// A price with a rate left out is refused by the API with the rate's name;
// a rate of 0 is saved and comes back as 0.
func TestAgentsPriceNeedsEveryRate(t *testing.T) {
	e := agentsEnv(t)
	body := func(price map[string]any) map[string]any {
		return map[string]any{"content": map[string]any{"engines": map[string]any{"codex": map[string]any{
			"credential": "anthropic", "model": "gpt-6.2-sol", "price": price}}}}
	}
	var refused map[string]any
	assert.Equal(t, http.StatusBadRequest, e.call(adminTok, "PUT", "/api/v1/config/object?object=settings/agents",
		body(map[string]any{"input_per_mtok": 2, "output_per_mtok": 10}), &refused))
	assert.Contains(t, refused["error"], "price.cached_input_per_mtok is required")
	assert.Contains(t, refused["error"], "0 is allowed")

	require.Equal(t, http.StatusOK, e.call(adminTok, "PUT", "/api/v1/config/object?object=settings/agents",
		body(map[string]any{"input_per_mtok": 2, "output_per_mtok": 10, "cached_input_per_mtok": 0}), nil))
	var got struct {
		Revision struct {
			Content struct {
				Engines map[string]struct {
					Price map[string]*float64 `json:"price"`
				} `json:"engines"`
			} `json:"content"`
		} `json:"revision"`
	}
	require.Equal(t, http.StatusOK, e.call(adminTok, "GET", "/api/v1/config/object?object=settings/agents", nil, &got))
	cached := got.Revision.Content.Engines["codex"].Price["cached_input_per_mtok"]
	require.NotNil(t, cached, "the 0 is in the stored object")
	assert.Zero(t, *cached)
}

// A verdict is kept for a minute, so it is never one that only says the
// request that asked for it went away: the probe has a time limit of its
// own and does not end with the request. A tab closed while the page
// loaded used to leave "unreachable" on the page for the next minute.
func TestAVerdictIsNotTheRequestsCancellation(t *testing.T) {
	e := agentsEnv(t)
	prov, hits := provider(t)
	price := &config.EnginePrice{InputPerMTok: 5, OutputPerMTok: 25, CachedInputPerMTok: 0.5}
	put(t, e, store.ScopeOrg, config.ObjAgents, config.AgentSettings{
		Engines: map[string]config.EngineConfig{"claude-code": {Credential: "anthropic", Model: "claude-opus-5-5", BaseURL: prov.URL, Price: price}}})

	// A request whose client has already gone.
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest("GET", "/api/v1/agents", nil).WithContext(gone)
	req.Header.Set("Authorization", "Bearer "+operatorTok)
	e.srv.Config.Handler.ServeHTTP(httptest.NewRecorder(), req)

	var rows []agentRow
	require.Equal(t, 200, e.call(operatorTok, "GET", "/api/v1/agents", nil, &rows))
	require.Len(t, rows, 2)
	assert.Equal(t, "ok", rows[1].Doctor.Status, "the next reader gets the engine's verdict: %s", rows[1].Doctor.Detail)
	assert.Equal(t, int32(1), hits.Load(), "from the probe the first request started")
}
