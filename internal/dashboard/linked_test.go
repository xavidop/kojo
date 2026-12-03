package dashboard_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// Linked repositories: an operator sets them in the repos object, and a
// request names more as linked.<name> inputs.
func TestLinkedRepositoriesThroughTheAPI(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	path := "/api/v1/config/object?scope=org&object=" + config.ObjRepos
	for _, p := range []string{"acme/api", "acme/web"} {
		repo := e.forge.AddRepo(p, "main", map[string]string{"README.md": p})
		e.forge.SetProtection(repo, "main", forge.Protection{Protected: true})
	}
	var refused struct {
		Error string `json:"error"`
	}
	content := func(linked ...string) map[string]any {
		return map[string]any{"content": config.Repos{Repos: map[string]config.RepoEntry{
			"forgejo/acme/api": {Enabled: true, Linked: linked}, "forgejo/acme/web": {Enabled: true}}}}
	}
	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "PUT", path, content("forgejo/acme/api"), &refused))
	assert.Contains(t, refused.Error, "cannot be linked to itself")
	assert.Equal(t, http.StatusOK, e.call(operatorTok, "PUT", path, content("forgejo/acme/web"), nil), "an operator links repositories")
	assert.Equal(t, []string{"forgejo/acme/web"}, e.cfg.Snapshot("forgejo/acme/api").Repos.Repos["forgejo/acme/api"].Linked)

	run := func(inputs map[string]string) (int, string) {
		var out struct {
			ID    string `json:"id"`
			Error string `json:"error"`
		}
		code := e.call(operatorTok, "POST", "/api/v1/sessions", map[string]any{"repo": "forgejo/acme/api", "text": "x", "inputs": inputs}, &out)
		return code, out.ID + out.Error
	}
	code, id := run(map[string]string{"linked.web": "forgejo/acme/web"})
	require.Equal(t, http.StatusAccepted, code, id)
	ses, err := e.store.GetSession(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "forgejo/acme/web", ses.Request.Inputs["linked.web"], "the input travels with the request")

	for _, c := range []struct{ name, repo, want string }{
		{"linked.sdk", "forgejo/acme/sdk", "it is not enabled"},
		{"linked.web", "forgejo/acme/web2", "write it as linked.web2"},
	} {
		code, msg := run(map[string]string{c.name: c.repo})
		assert.Equal(t, http.StatusBadRequest, code, c.repo)
		assert.Contains(t, msg, c.want)
	}

	list, err := e.store.ListSessions(ctx, store.SessionFilter{})
	require.NoError(t, err)
	assert.Len(t, list, 1, "a refused request queues nothing")
}
