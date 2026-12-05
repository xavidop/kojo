package dashboard_test

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
)

const (
	factoryRepo  = "forgejo/acme/api"
	factoryScope = "repo:" + factoryRepo
	factoryYAML  = "# How far kōjō goes on its own in the API.\nmerge_policy:\n  mode: ask\n"
	schedulesA   = "schedules:\n  - name: A\n    cron: \"0 3 * * *\"\n    skill: daily-digest\n"
)

func objectPath(scope, object string) string {
	return "/api/v1/config/object?scope=" + url.QueryEscape(scope) + "&object=" + url.QueryEscape(object)
}

// proposalAnswer is the 202 body of an edit that became a pull request.
type proposalAnswer struct {
	PullRequest struct {
		Number int    `json:"number"`
		URL    string `json:"url"`
	} `json:"pull_request"`
	Updated    bool     `json:"updated"`
	Notes      []string `json:"notes"`
	Changed    *bool    `json:"changed"`
	GitManaged bool     `json:"git_managed"`
	Revision   *struct {
		ID string `json:"id"`
	} `json:"revision"`
	Error string `json:"error"`
}

func (e *env) revisions(scope, object string) int {
	e.t.Helper()
	list, err := e.store.ListRevisions(context.Background(), scope, object, 100)
	require.NoError(e.t, err)
	return len(list)
}

func (e *env) writeCalls() int {
	n := 0
	for _, c := range e.forge.Calls() {
		switch c.Method {
		case "CreateBranch", "CommitFiles", "OpenPR", "UpdatePR", "Comment":
			n++
		}
	}
	return n
}

func policy(mode, timeout string) map[string]any {
	return map[string]any{"content": map[string]any{"mode": mode, "approval_timeout": timeout}, "message": "from the form"}
}

func TestPutConfigOpensAPullRequestForAGitManagedObject(t *testing.T) {
	e := newEnv(t, nil)
	e.forge.AddRepo("acme/api", "", map[string]string{".factory/factory.yaml": factoryYAML})
	before := e.revisions(factoryScope, config.ObjMergePolicy)

	var out proposalAnswer
	require.Equal(t, http.StatusAccepted, e.call(adminTok, "PUT", objectPath(factoryScope, config.ObjMergePolicy), policy("ask", "45m"), &out))
	assert.Positive(t, out.PullRequest.Number)
	assert.NotEmpty(t, out.PullRequest.URL)
	assert.False(t, out.Updated)
	assert.Nil(t, out.Revision)

	var second proposalAnswer
	require.Equal(t, http.StatusAccepted, e.call(adminTok, "PUT", objectPath(factoryScope, config.ObjMergePolicy), policy("ask", "30m"), &second))
	assert.True(t, second.Updated)
	assert.Equal(t, out.PullRequest.Number, second.PullRequest.Number)
	assert.Equal(t, before, e.revisions(factoryScope, config.ObjMergePolicy), "no revision is written")

	var unchanged proposalAnswer
	require.Equal(t, http.StatusOK, e.call(adminTok, "PUT", objectPath(factoryScope, config.ObjMergePolicy), policy("ask", "30m"), &unchanged))
	require.NotNil(t, unchanged.Changed)
	assert.False(t, *unchanged.Changed)
	assert.True(t, unchanged.GitManaged)
}

func TestPutConfigWithoutFactoryFilesWritesARevision(t *testing.T) {
	e := newEnv(t, nil)
	e.forge.AddRepo("acme/api", "", map[string]string{"README.md": "api"})
	var out proposalAnswer
	require.Equal(t, http.StatusOK, e.call(adminTok, "PUT", objectPath(factoryScope, config.ObjMergePolicy), policy("ask", "45m"), &out))
	require.NotNil(t, out.Revision)
	assert.Zero(t, out.PullRequest.Number)
	assert.Zero(t, e.writeCalls())
}

func TestPutConfigWithoutAMergePolicyKeyWritesARevision(t *testing.T) {
	e := newEnv(t, nil)
	e.forge.AddRepo("acme/api", "", map[string]string{".factory/factory.yaml": "# soon\n"})
	var out proposalAnswer
	require.Equal(t, http.StatusOK, e.call(adminTok, "PUT", objectPath(factoryScope, config.ObjMergePolicy), policy("ask", "45m"), &out))
	require.NotNil(t, out.Revision)
	assert.Zero(t, e.writeCalls())
}

func TestPutConfigProposesWithoutARevision(t *testing.T) {
	e := newEnv(t, nil)
	e.forge.AddRepo("acme/api", "", map[string]string{".factory/schedules.yaml": schedulesA})
	assert.Equal(t, http.StatusNotFound, e.call(operatorTok, "GET", objectPath(factoryScope, config.ObjSchedules), nil, nil))

	body := map[string]any{"content": map[string]any{"schedules": []any{
		map[string]any{"name": "A", "cron": "0 3 * * *", "skill": "daily-digest"},
		map[string]any{"name": "B", "cron": "0 4 * * *", "skill": "daily-digest"},
	}}}
	var out proposalAnswer
	require.Equal(t, http.StatusAccepted, e.call(operatorTok, "PUT", objectPath(factoryScope, config.ObjSchedules), body, &out))
	assert.Positive(t, out.PullRequest.Number)
	assert.Zero(t, e.revisions(factoryScope, config.ObjSchedules))
}

func TestPutConfigRefusals(t *testing.T) {
	sched := map[string]any{"content": map[string]any{"schedules": []any{}}}

	e := newEnv(t, nil)
	e.forge.AddRepo("acme/api", "", map[string]string{".factory/factory.yaml": factoryYAML, ".factory/schedules.yaml": schedulesA})
	assert.Equal(t, http.StatusForbidden, e.call(viewerTok, "PUT", objectPath(factoryScope, config.ObjSchedules), sched, nil))
	assert.Equal(t, http.StatusForbidden, e.call(operatorTok, "PUT", objectPath(factoryScope, config.ObjMergePolicy), policy("ask", "45m"), nil))
	assert.Equal(t, http.StatusBadRequest, e.call(adminTok, "PUT", objectPath(factoryScope, config.ObjMergePolicy), policy("x", "45m"), nil))

	_, err := e.cfg.Put(context.Background(), factoryScope, config.ObjMergePolicy, config.MergePolicy{Mode: config.MergeAsk, TriggerPermission: "admin"}, "ana@acme.test", "")
	require.NoError(t, err)
	var out proposalAnswer
	require.Equal(t, http.StatusConflict, e.call(adminTok, "PUT", objectPath(factoryScope, config.ObjMergePolicy), policy("ask", "45m"), &out))
	assert.Contains(t, out.Error, "trigger_permission is admin")

	broken := newEnv(t, nil)
	broken.forge.AddRepo("acme/api", "", map[string]string{".factory/factory.yaml": "merge_policy: [\n"})
	require.Equal(t, http.StatusUnprocessableEntity, broken.call(adminTok, "PUT", objectPath(factoryScope, config.ObjMergePolicy), policy("ask", "45m"), &out))
	assert.Contains(t, out.Error, "factory.yaml")

	assert.Zero(t, e.writeCalls())
	assert.Zero(t, broken.writeCalls())
}

func TestPutConfigWhenTheForgeFails(t *testing.T) {
	e := newEnv(t, nil)
	e.forge.AddRepo("acme/api", "", map[string]string{".factory/factory.yaml": factoryYAML})
	e.forge.SetError("GetRepo", errors.New("upstream 502 body"))
	var out proposalAnswer
	require.Equal(t, http.StatusServiceUnavailable, e.call(adminTok, "PUT", objectPath(factoryScope, config.ObjMergePolicy), policy("ask", "45m"), &out))
	assert.Contains(t, out.Error, "could not read .factory/")
	assert.NotContains(t, out.Error, "upstream")
	assert.Zero(t, e.revisions(factoryScope, config.ObjMergePolicy))
}

func TestRollbackOfAGitManagedObjectOpensAPullRequest(t *testing.T) {
	e := newEnv(t, nil)
	e.forge.AddRepo("acme/api", "", map[string]string{".factory/schedules.yaml": schedulesA})
	ctx := context.Background()
	first, err := e.cfg.Put(ctx, factoryScope, config.ObjSchedules, config.Schedules{Schedules: []config.Schedule{
		{Name: "old", Cron: "0 1 * * *", Skill: "daily-digest"}}}, "git:aaa", "")
	require.NoError(t, err)
	second, err := e.cfg.Put(ctx, factoryScope, config.ObjSchedules, config.Schedules{Schedules: []config.Schedule{
		{Name: "A", Cron: "0 3 * * *", Skill: "daily-digest"}}}, "git:bbb", "")
	require.NoError(t, err)

	var out proposalAnswer
	require.Equal(t, http.StatusAccepted, e.call(operatorTok, "POST", "/api/v1/revisions/"+first.ID+"/activate", nil, &out))
	assert.Positive(t, out.PullRequest.Number)
	active, _ := e.cfg.Active(factoryScope, config.ObjSchedules)
	assert.Equal(t, second.ID, active.ID, "nothing is rolled back in kōjō")
}

func TestGetConfigShowsGitManagedAndPending(t *testing.T) {
	e := newEnv(t, nil)
	e.forge.AddRepo("acme/api", "", map[string]string{".factory/schedules.yaml": schedulesA})
	_, err := e.cfg.Put(context.Background(), factoryScope, config.ObjSchedules, config.Schedules{Schedules: []config.Schedule{
		{Name: "A", Cron: "0 3 * * *", Skill: "daily-digest"}}}, "git:aaa", "")
	require.NoError(t, err)

	type state struct {
		Revision   store.Revision `json:"revision"`
		GitManaged *bool          `json:"git_managed"`
		Pending    *struct {
			Number  int    `json:"number"`
			URL     string `json:"url"`
			Content struct {
				Schedules []config.Schedule `json:"schedules"`
			} `json:"content"`
		} `json:"pending"`
	}
	var before state
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", objectPath(factoryScope, config.ObjSchedules), nil, &before))
	require.NotNil(t, before.GitManaged)
	assert.True(t, *before.GitManaged)
	assert.Nil(t, before.Pending)

	body := map[string]any{"content": map[string]any{"schedules": []any{
		map[string]any{"name": "A", "cron": "0 3 * * *", "skill": "daily-digest"},
		map[string]any{"name": "B", "cron": "0 4 * * *", "skill": "daily-digest"},
	}}}
	var out proposalAnswer
	require.Equal(t, http.StatusAccepted, e.call(operatorTok, "PUT", objectPath(factoryScope, config.ObjSchedules), body, &out))

	var after state
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", objectPath(factoryScope, config.ObjSchedules), nil, &after))
	require.NotNil(t, after.Pending)
	assert.Equal(t, out.PullRequest.Number, after.Pending.Number)
	assert.Equal(t, out.PullRequest.URL, after.Pending.URL)
	require.Len(t, after.Pending.Content.Schedules, 2)
	assert.Equal(t, "B", after.Pending.Content.Schedules[1].Name)

	var org state
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", objectPath("org", config.ObjMergePolicy), nil, &org))
	assert.Nil(t, org.GitManaged, "an org object has neither field")
	assert.Nil(t, org.Pending)
}
