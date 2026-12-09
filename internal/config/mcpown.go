package config

import (
	"encoding/json"
	"strings"
)

// OwnMCPServers is the servers of scope's own settings/mcp as it is now,
// not those it inherits, and false when the scope has none: no such
// object, one that does not decode, or a repository that is not in repos
// (ConfiguredRepo), whose settings/mcp may still be active but which has no
// servers of its own. A disabled repository is still configured and keeps
// them. It is the one rule of which servers an MCP login can be stored
// for: the dashboard's logins API and doctor ask it, so every login stored
// under a scope without servers of its own is one without a server.
func (m *Manager) OwnMCPServers(scope string) (map[string]MCPServer, bool) {
	if repo, ok := strings.CutPrefix(scope, "repo:"); ok && !m.ConfiguredRepo(repo) {
		return nil, false
	}
	rev, ok := m.Active(scope, ObjMCP)
	if !ok {
		return nil, false
	}
	var v MCPSettings
	if json.Unmarshal(rev.Content, &v) != nil {
		return nil, false
	}
	return v.Servers, true
}

// ConfiguredRepo reports whether repo is in the org's repos object, enabled
// or not.
func (m *Manager) ConfiguredRepo(repo string) bool {
	_, ok := m.Snapshot("").Repos.Repos[repo]
	return ok
}
