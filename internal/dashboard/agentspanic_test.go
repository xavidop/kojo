package dashboard_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/dashboard"
	"github.com/xavidop/kojo/internal/doctor"
	"github.com/xavidop/kojo/internal/mcpclient"
	"github.com/xavidop/kojo/internal/store"
)

// The checks behind GET /agents and GET /mcp/servers run in goroutines of
// their own, where net/http does not catch a panic: one check that
// panicked used to end the process. It fails its own row in fixed words,
// the other rows are answered, and nothing of the panic is in the answer.
func TestACheckThatPanicsFailsItsRowOnly(t *testing.T) {
	e := agentsEnv(t)
	price := &config.EnginePrice{InputPerMTok: 1, OutputPerMTok: 1}
	put(t, e, store.ScopeOrg, config.ObjAgents, config.AgentSettings{Engines: map[string]config.EngineConfig{
		"claude-code": {Credential: "anthropic", Model: "claude-opus-5-5", Price: price},
		"codex":       {Credential: "anthropic", Model: "gpt-6.2-sol", Price: price},
	}})
	put(t, e, store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
		"docs": {URL: "https://docs.example.test/mcp", Tools: []string{"*"}},
		"wiki": {URL: "https://wiki.example.test/mcp", Tools: []string{"*"}},
	}})
	const secret = "boom: sk-in-the-panic-0123456789"
	t.Cleanup(dashboard.SetProbes(
		func(_ context.Context, _ *config.Boot, name string, _ config.EngineConfig) (string, string) {
			if name == "codex" {
				panic(secret)
			}
			return doctor.OK, "ready"
		},
		func(_ context.Context, _ doctor.MCPProbe, name string, _ config.MCPServer) ([]mcpclient.Tool, string) {
			if name == "wiki" {
				panic(secret)
			}
			return []mcpclient.Tool{{Name: "search"}}, ""
		}))

	var engines []agentRow
	for range 2 {
		// Twice: a check that panicked keeps no verdict, and the next
		// request is answered the same way.
		engines = nil
		require.Equal(t, http.StatusOK, e.call(adminTok, "GET", "/api/v1/agents", nil, &engines))
		require.Len(t, engines, 3)
		assert.Equal(t, "claude-code", engines[1].Engine)
		assert.Equal(t, doctor.OK, engines[1].Doctor.Status)
		assert.Equal(t, "codex", engines[2].Engine)
		assert.Equal(t, "gpt-6.2-sol", engines[2].Model, "the row keeps what the settings say")
		assert.Equal(t, doctor.Fail, engines[2].Doctor.Status)
		assert.Equal(t, "the check failed unexpectedly: see the server log", engines[2].Doctor.Detail)
	}

	var servers []struct {
		Name  string `json:"name"`
		URL   string `json:"url"`
		Live  []any  `json:"live"`
		Error string `json:"error"`
	}
	require.Equal(t, http.StatusOK, e.call(adminTok, "GET", "/api/v1/mcp/servers", nil, &servers))
	require.Len(t, servers, 2)
	assert.Equal(t, "docs", servers[0].Name)
	assert.Empty(t, servers[0].Error)
	assert.Len(t, servers[0].Live, 1)
	assert.Equal(t, "wiki", servers[1].Name)
	assert.Equal(t, "https://wiki.example.test/mcp", servers[1].URL)
	assert.Nil(t, servers[1].Live)
	assert.Equal(t, "the check failed unexpectedly: see the server log", servers[1].Error)
}
