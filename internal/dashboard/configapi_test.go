package dashboard_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
)

// A write that names the revision it was made from is refused when another
// one was activated since; a write without one goes through, as the
// dashboard's do.
func TestPutConfigWithABaseRevision(t *testing.T) {
	e := newEnv(t, nil)
	const path = "/api/v1/config/object?object=settings/limits"
	var got struct {
		Revision struct {
			ID      string         `json:"id"`
			Content map[string]any `json:"content"`
		} `json:"revision"`
		Changed bool `json:"changed"`
	}
	require.Equal(t, http.StatusOK, e.call(adminTok, "GET", path, nil, &got))
	base := got.Revision.ID
	require.NotEmpty(t, base)

	first := map[string]any{"content": map[string]any{"skills": map[string]any{"fix-bug": map[string]any{"per_day_usd": 4}}},
		"base_revision": base, "message": "first"}
	require.Equal(t, http.StatusOK, e.call(adminTok, "PUT", path, first, &got))
	assert.True(t, got.Changed)

	stale := map[string]any{"content": map[string]any{"skills": map[string]any{"fix-bug": map[string]any{"per_day_usd": 9}}},
		"base_revision": base, "message": "stale"}
	var refused map[string]any
	assert.Equal(t, http.StatusConflict, e.call(adminTok, "PUT", path, stale, &refused))
	assert.Equal(t, "it changed since you loaded it: reload and try again", refused["error"])
	require.Equal(t, http.StatusOK, e.call(adminTok, "GET", path, nil, &got))
	assert.Equal(t, map[string]any{"fix-bug": map[string]any{"per_day_usd": float64(4)}}, got.Revision.Content["skills"],
		"the first change stands")

	plain := map[string]any{"content": map[string]any{"skills": map[string]any{"fix-bug": map[string]any{"per_day_usd": 5}}}}
	require.Equal(t, http.StatusOK, e.call(adminTok, "PUT", path, plain, &got), "without base_revision the last writer wins, as before")
	assert.True(t, got.Changed)
}

// settings/knowledge is checked where its scope is known: flags belong to
// the organization, git to a repository, and a source is a url server the
// scope's sessions see. A PUT, a rollback and an applied document are
// refused alike.
func TestKnowledgeObjectIsGuarded(t *testing.T) {
	e := newEnv(t, nil)
	const api = "github/acme/api"
	put(t, e, store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
		"notion":       {URL: "https://mcp.notion.example/mcp", Tools: []string{"search", "fetch"}},
		"github-tools": {Command: []string{"npx", "-y", "@acme/github-mcp@1.4.2"}, Tools: []string{"*"}},
	}})
	put(t, e, store.RepoScope(api), config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
		"jira": {URL: "https://mcp.jira.example/mcp", Tools: []string{"*"}},
	}})
	source := func(server string) map[string]any {
		return map[string]any{"curate": map[string]any{"sources": []any{map[string]any{"server": server}}}}
	}
	const org, repo = "/api/v1/config/object?object=settings/knowledge", "/api/v1/config/object?object=settings/knowledge&scope=repo:" + api
	var refused struct {
		Error string `json:"error"`
	}
	refuse := func(path string, content map[string]any, reason string) {
		t.Helper()
		refused.Error = ""
		assert.Equal(t, http.StatusBadRequest, e.call(adminTok, "PUT", path, map[string]any{"content": content}, &refused), "%s %v", path, content)
		assert.Contains(t, refused.Error, reason)
	}
	refuse(org, source("github-tools"), "github-tools is a command server: the curator has no sandbox to run it in")
	refuse(org, source("jira"), "jira is not a server of settings/mcp")
	refuse(repo, map[string]any{"flags": false}, "flags is the organization's key")
	refuse(org, map[string]any{"git": "pull_request"}, "git is a repository's key")
	// A refusal for the scope comes with the object's own errors, so one
	// answer names them all.
	refuse(org, map[string]any{"git": "pull_request", "curate": map[string]any{"cooldown": "30m"}}, "git is a repository's key")
	assert.Contains(t, refused.Error, "curate.cooldown: 30m0s is outside 1h0m0s to 168h0m0s")

	var ok map[string]any
	assert.Equal(t, http.StatusOK, e.call(adminTok, "PUT", org, map[string]any{"content": source("notion")}, &ok), "%v", ok)
	assert.Equal(t, http.StatusOK, e.call(adminTok, "PUT", repo, map[string]any{"content": map[string]any{
		"curate": source("jira")["curate"], "git": "pull_request"}}, &ok), "a repository's own server: %v", ok)
	assert.Equal(t, http.StatusOK, e.call(adminTok, "PUT", repo, map[string]any{"content": source("notion")}, &ok),
		"and the organization's, which its sessions see too: %v", ok)

	// A revision written past the API is not rolled back to.
	ctx := context.Background()
	for _, bad := range []struct {
		object config.KnowledgeSettings
		reason string
	}{
		{config.KnowledgeSettings{Curate: config.CurateSettings{Sources: []config.CurateSource{{Server: "github-tools"}}}},
			"settings/knowledge of org: curate.sources[0]: github-tools is a command server"},
		{config.KnowledgeSettings{Git: config.KnowledgeGitPR}, "settings/knowledge of org: git is a repository's key"},
	} {
		rev, err := e.cfg.Put(ctx, store.ScopeOrg, config.ObjKnowledge, bad.object, "test", "")
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, e.call(adminTok, "PUT", org, map[string]any{"content": map[string]any{}}, &ok))
		refused.Error = ""
		assert.Equal(t, http.StatusBadRequest, e.call(adminTok, "POST", "/api/v1/revisions/"+rev.ID+"/activate", nil, &refused))
		assert.Contains(t, refused.Error, bad.reason)
		cur, _ := e.cfg.Active(store.ScopeOrg, config.ObjKnowledge)
		assert.JSONEq(t, `{}`, string(cur.Content), "the rollback changed nothing")
	}

	// A document is checked object by object, against the servers the
	// document itself leaves the scope with.
	apply := func(objects ...map[string]any) (int, string) {
		b, err := json.Marshal(map[string]any{"version": 1, "objects": objects})
		require.NoError(t, err)
		refused.Error = ""
		return e.call(adminTok, "POST", "/api/v1/config/apply", string(b), &refused), refused.Error
	}
	object := func(scope, object string, content any) map[string]any {
		return map[string]any{"scope": scope, "object": object, "content": content}
	}
	code, msg := apply(object("repo:"+api, config.ObjKnowledge, map[string]any{"flags": false}))
	assert.Equal(t, http.StatusBadRequest, code)
	assert.Contains(t, msg, "settings/knowledge of repo:"+api+": flags is the organization's key", "the refusal names the scope")
	code, msg = apply(object("org", config.ObjKnowledge, source("github-tools")))
	assert.Equal(t, http.StatusBadRequest, code)
	assert.Contains(t, msg, "github-tools is a command server")
	confluence := map[string]any{"servers": map[string]any{
		"notion":     map[string]any{"url": "https://mcp.notion.example/mcp", "tools": []string{"search", "fetch"}},
		"confluence": map[string]any{"url": "https://mcp.confluence.example/mcp", "tools": []string{"*"}},
	}}
	code, msg = apply(object("org", config.ObjKnowledge, source("confluence")), object("org", config.ObjMCP, confluence))
	assert.Equal(t, http.StatusOK, code, "a server the same document adds: %s", msg)
	code, msg = apply(object("org", config.ObjKnowledge, source("notion")),
		object("org", config.ObjMCP, map[string]any{"servers": map[string]any{"linear": map[string]any{"url": "https://mcp.linear.example/mcp", "tools": []string{"*"}}}}))
	assert.Equal(t, http.StatusBadRequest, code, "a server the same document removes")
	assert.Contains(t, msg, "notion is not a server of settings/mcp")
}
