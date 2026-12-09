package config_test

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
)

// A scope's own MCP servers are those of its own settings/mcp: none for a
// scope without the object, or whose object does not decode, and none for
// a repository that is not in repos, whose settings/mcp may still be
// active. A disabled repository is still configured and keeps them. The
// dashboard and doctor both ask this.
func TestAScopesOwnMCPServers(t *testing.T) {
	ctx := context.Background()
	st := memory.New()
	m := config.NewManager(st, nil)
	require.NoError(t, m.Load(ctx))
	put := func(scope, object string, v any) {
		t.Helper()
		_, err := m.Put(ctx, scope, object, v, "admin", "")
		require.NoError(t, err)
	}
	servers := func(name string) config.MCPSettings {
		return config.MCPSettings{Servers: map[string]config.MCPServer{name: {URL: "https://" + name + ".example.com/mcp", Tools: []string{"*"}}}}
	}

	_, ok := m.OwnMCPServers(store.ScopeOrg)
	assert.False(t, ok, "no object")

	put(store.ScopeOrg, config.ObjRepos, config.Repos{Repos: map[string]config.RepoEntry{
		"github/acme/api": {Enabled: true}, "github/acme/off": {Enabled: false},
	}})
	put(store.ScopeOrg, config.ObjMCP, servers("tracker"))
	put("repo:github/acme/api", config.ObjMCP, servers("wiki"))
	put("repo:github/acme/off", config.ObjMCP, servers("crm"))
	put("repo:github/acme/gone", config.ObjMCP, servers("notes"))

	got, ok := m.OwnMCPServers(store.ScopeOrg)
	require.True(t, ok)
	assert.Equal(t, []string{"tracker"}, slices.Sorted(maps.Keys(got)), "the org's own, not a repository's")
	got, ok = m.OwnMCPServers("repo:github/acme/api")
	require.True(t, ok)
	assert.Equal(t, []string{"wiki"}, slices.Sorted(maps.Keys(got)), "a repository's own, not the org's it inherits")
	got, ok = m.OwnMCPServers("repo:github/acme/off")
	require.True(t, ok, "a disabled repository is configured")
	assert.Equal(t, []string{"crm"}, slices.Sorted(maps.Keys(got)))
	_, ok = m.OwnMCPServers("repo:github/acme/gone")
	assert.False(t, ok, "a repository that is not in repos has no servers of its own")
	_, ok = m.OwnMCPServers("repo:github/acme/web")
	assert.False(t, ok, "a repository with no object")

	assert.True(t, m.ConfiguredRepo("github/acme/api"))
	assert.True(t, m.ConfiguredRepo("github/acme/off"))
	assert.False(t, m.ConfiguredRepo("github/acme/gone"))

	// An object that does not decode, written past the manager's checks.
	_, err := st.PutRevision(ctx, store.Revision{Scope: "repo:github/acme/api", Object: config.ObjMCP,
		Content: json.RawMessage(`{"servers":3}`), Author: "admin"}, true)
	require.NoError(t, err)
	require.NoError(t, m.Load(ctx))
	_, ok = m.OwnMCPServers("repo:github/acme/api")
	assert.False(t, ok, "an object that does not decode")
}
