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
	var got struct {
		Revision   *store.Revision `json:"revision"`
		GitManaged bool            `json:"git_managed"`
	}
	require.Equal(t, http.StatusOK, e.call(operatorTok, "GET", objectPath(factoryScope, config.ObjSchedules), nil, &got))
	assert.Nil(t, got.Revision)
	assert.True(t, got.GitManaged)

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

// applyDoc is an export that sets the schedules of acme/a, acme/b and
// acme/c on the forgejo fake.
func applyDoc(cron string) string {
	doc := "version: 1\nobjects:\n"
	for _, r := range []string{"a", "b", "c"} {
		doc += "  - scope: repo:forgejo/acme/" + r + "\n    object: schedules\n    content:\n      schedules:\n" +
			"        - {name: nightly, cron: \"" + cron + "\", skill: daily-digest}\n"
	}
	return doc
}

type applyAnswer struct {
	DryRun  bool `json:"dry_run"`
	Results []struct {
		Scope   string `json:"scope"`
		Object  string `json:"object"`
		Changed bool   `json:"changed"`
	} `json:"results"`
	PullRequests []struct {
		Scope  string   `json:"scope"`
		Object string   `json:"object"`
		Action string   `json:"action"`
		Number int      `json:"number"`
		URL    string   `json:"url"`
		Notes  []string `json:"notes"`
	} `json:"pull_requests"`
	Error string `json:"error"`
}

func TestApplyConfigProposesGitManagedObjects(t *testing.T) {
	e := newEnv(t, nil)
	for _, r := range []string{"a", "b"} {
		e.forge.AddRepo("acme/"+r, "", map[string]string{"README.md": r})
	}
	e.forge.AddRepo("acme/c", "", map[string]string{".factory/schedules.yaml": schedulesA})

	var dry applyAnswer
	require.Equal(t, http.StatusOK, e.call(adminTok, "POST", "/api/v1/config/apply?dry_run=1", applyDoc("0 3 * * *"), &dry))
	assert.True(t, dry.DryRun)
	require.Len(t, dry.Results, 2)
	for _, r := range dry.Results {
		assert.True(t, r.Changed)
		assert.NotEqual(t, "repo:forgejo/acme/c", r.Scope)
	}
	require.Len(t, dry.PullRequests, 1)
	assert.Equal(t, "repo:forgejo/acme/c", dry.PullRequests[0].Scope)
	assert.Equal(t, config.ObjSchedules, dry.PullRequests[0].Object)
	assert.Equal(t, "open", dry.PullRequests[0].Action)
	assert.Zero(t, e.writeCalls())
	for _, r := range []string{"a", "b", "c"} {
		assert.Zero(t, e.revisions("repo:forgejo/acme/"+r, config.ObjSchedules))
	}

	var real applyAnswer
	require.Equal(t, http.StatusOK, e.call(adminTok, "POST", "/api/v1/config/apply", applyDoc("0 3 * * *"), &real))
	assert.Equal(t, 1, e.revisions("repo:forgejo/acme/a", config.ObjSchedules))
	assert.Equal(t, 1, e.revisions("repo:forgejo/acme/b", config.ObjSchedules))
	assert.Zero(t, e.revisions("repo:forgejo/acme/c", config.ObjSchedules))
	require.Len(t, real.PullRequests, 1)
	opened := real.PullRequests[0]
	assert.Equal(t, "opened", opened.Action)
	assert.Positive(t, opened.Number)
	assert.NotEmpty(t, opened.URL)

	var again applyAnswer
	require.Equal(t, http.StatusOK, e.call(adminTok, "POST", "/api/v1/config/apply?dry_run=1", applyDoc("0 4 * * *"), &again))
	require.Len(t, again.PullRequests, 1)
	assert.Equal(t, "update", again.PullRequests[0].Action)
	assert.Equal(t, opened.Number, again.PullRequests[0].Number)
	assert.Equal(t, opened.URL, again.PullRequests[0].URL)

	var same applyAnswer
	require.Equal(t, http.StatusOK, e.call(adminTok, "POST", "/api/v1/config/apply", applyDoc("0 3 * * *"), &same))
	require.Len(t, same.PullRequests, 1)
	assert.Equal(t, "unchanged", same.PullRequests[0].Action, "applying again changes nothing")
}

func TestApplyConfigRefusesBeforeWriting(t *testing.T) {
	e := newEnv(t, nil)
	for _, r := range []string{"a", "b"} {
		e.forge.AddRepo("acme/"+r, "", map[string]string{"README.md": r})
	}
	e.forge.AddRepo("acme/c", "", map[string]string{".factory/schedules.yaml": "schedules: [\n"})
	var out applyAnswer
	require.Equal(t, http.StatusUnprocessableEntity, e.call(adminTok, "POST", "/api/v1/config/apply", applyDoc("0 3 * * *"), &out))
	assert.Contains(t, out.Error, "schedules.yaml")
	assert.Zero(t, e.revisions("repo:forgejo/acme/a", config.ObjSchedules))
	assert.Zero(t, e.revisions("repo:forgejo/acme/b", config.ObjSchedules))
	assert.Zero(t, e.writeCalls())
}

// moveAnswer is the answer of POST /repos/{id}/factory.
type moveAnswer struct {
	PullRequest struct {
		Number int    `json:"number"`
		URL    string `json:"url"`
	} `json:"pull_request"`
	Created   []string `json:"created"`
	LeftAlone []string `json:"left_alone"`
	Error     string   `json:"error"`
}

func TestMoveToFactoryRoute(t *testing.T) {
	for _, path := range []string{"/api/v1/repos/forgejo/acme/api/factory", "/api/v1/repos/forgejo%2Facme%2Fapi/factory"} {
		t.Run(path, func(t *testing.T) {
			e := newEnv(t, nil)
			e.forge.AddRepo("acme/api", "", map[string]string{".factory/schedules.yaml": schedulesA})
			_, err := e.cfg.Put(context.Background(), factoryScope, config.ObjMergePolicy, config.MergePolicy{Mode: config.MergeAsk}, "ana@acme.test", "")
			require.NoError(t, err)

			assert.Equal(t, http.StatusForbidden, e.call(operatorTok, "POST", path, nil, nil))
			var out moveAnswer
			require.Equal(t, http.StatusAccepted, e.call(adminTok, "POST", path, nil, &out), out.Error)
			assert.Positive(t, out.PullRequest.Number)
			assert.NotEmpty(t, out.PullRequest.URL)
			assert.Equal(t, []string{".factory/factory.yaml"}, out.Created)
			assert.Equal(t, []string{".factory/schedules.yaml"}, out.LeftAlone)
		})
	}

	e := newEnv(t, nil)
	e.forge.AddRepo("acme/api", "", map[string]string{"README.md": "api"})
	assert.Equal(t, http.StatusNotFound, e.call(adminTok, "POST", "/api/v1/repos/forgejo/acme/api", nil, nil))
	var out moveAnswer
	require.Equal(t, http.StatusConflict, e.call(adminTok, "POST", "/api/v1/repos/forgejo/acme/api/factory", nil, &out))
	assert.Contains(t, out.Error, "nothing to move")
}

func TestListReposWithFactoryState(t *testing.T) {
	e := newEnv(t, nil)
	e.forge.AddRepo("acme/api", "", map[string]string{".factory/factory.yaml": factoryYAML})
	e.forge.AddRepo("acme/web", "", map[string]string{"README.md": "web"})
	e.forge.AddRepo("acme/other", "", map[string]string{"README.md": "other"})
	_, err := e.cfg.Put(context.Background(), store.ScopeOrg, config.ObjRepos, config.Repos{Repos: map[string]config.RepoEntry{
		"forgejo/acme/api":  {Enabled: true},
		"forgejo/acme/web":  {Enabled: true},
		"forgejo/acme/gone": {},
	}}, "test", "")
	require.NoError(t, err)

	type state struct {
		FactoryYAML    bool `json:"factory_yaml"`
		MergePolicyKey bool `json:"merge_policy_key"`
		SchedulesYAML  bool `json:"schedules_yaml"`
		Movable        bool `json:"movable"`
	}
	type listing struct {
		Repos []struct {
			ID           string `json:"id"`
			Factory      *state `json:"factory"`
			FactoryError string `json:"factory_error"`
		} `json:"repos"`
	}
	var out listing
	require.Equal(t, http.StatusOK, e.call(adminTok, "GET", "/api/v1/repos?factory=1", nil, &out))
	byID := map[string]int{}
	for i, r := range out.Repos {
		byID[r.ID] = i
	}
	api := out.Repos[byID["forgejo/acme/api"]]
	require.NotNil(t, api.Factory)
	assert.Equal(t, state{FactoryYAML: true, MergePolicyKey: true}, *api.Factory)
	web := out.Repos[byID["forgejo/acme/web"]]
	require.NotNil(t, web.Factory)
	assert.True(t, web.Factory.Movable)
	assert.Nil(t, out.Repos[byID["forgejo/acme/other"]].Factory, "only configured repositories are read")
	gone := out.Repos[byID["forgejo/acme/gone"]]
	assert.Nil(t, gone.Factory)
	assert.NotEmpty(t, gone.FactoryError)

	var plain listing
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/repos", nil, &plain))
	for _, r := range plain.Repos {
		assert.Nil(t, r.Factory, r.ID)
		assert.Empty(t, r.FactoryError, r.ID)
	}
}

func TestGetConfigOfAGitManagedObjectWithoutARevision(t *testing.T) {
	e := newEnv(t, nil)
	e.forge.AddRepo("acme/api", "", map[string]string{
		".factory/factory.yaml":   "merge_policy:\n  mode: ask\n  merge_method: rebase\n",
		".factory/schedules.yaml": schedulesA,
	})
	type state struct {
		Revision   *store.Revision `json:"revision"`
		Role       string          `json:"role"`
		GitManaged *bool           `json:"git_managed"`
		File       map[string]any  `json:"file"`
	}

	// The form starts from what the file holds, not from the org's value:
	// saving it then changes only what the person changed.
	var mp state
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", objectPath(factoryScope, config.ObjMergePolicy), nil, &mp))
	assert.Nil(t, mp.Revision)
	assert.Equal(t, config.RoleAdmin, mp.Role)
	require.NotNil(t, mp.GitManaged)
	assert.True(t, *mp.GitManaged)
	assert.Equal(t, "ask", mp.File["mode"])
	assert.Equal(t, "rebase", mp.File["merge_method"])

	var sched state
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", objectPath(factoryScope, config.ObjSchedules), nil, &sched))
	assert.Nil(t, sched.Revision)
	require.Len(t, sched.File["schedules"], 1)

	e.forge.AddRepo("acme/web", "", map[string]string{"README.md": "web"})
	assert.Equal(t, http.StatusNotFound, e.call(viewerTok, "GET", objectPath("repo:forgejo/acme/web", config.ObjMergePolicy), nil, nil),
		"a repository that keeps nothing in .factory/ still has no value of its own")
}

func TestApplyConfigLeavesAnObjectItsRevisionHolds(t *testing.T) {
	e := newEnv(t, nil)
	e.forge.AddRepo("acme/api", "", map[string]string{".factory/schedules.yaml": schedulesA})
	_, err := e.cfg.Put(context.Background(), factoryScope, config.ObjSchedules, config.Schedules{Schedules: []config.Schedule{
		{Name: "A", Cron: "0 3 * * *", Skill: "daily-digest"}}}, "git:aaa", "")
	require.NoError(t, err)
	live, ok := e.cfg.Active(factoryScope, config.ObjSchedules)
	require.True(t, ok)

	body := map[string]any{"content": map[string]any{"schedules": []any{
		map[string]any{"name": "A", "cron": "0 3 * * *", "skill": "daily-digest"},
		map[string]any{"name": "B", "cron": "0 4 * * *", "skill": "daily-digest"},
	}}}
	var opened proposalAnswer
	require.Equal(t, http.StatusAccepted, e.call(operatorTok, "PUT", objectPath(factoryScope, config.ObjSchedules), body, &opened))
	writes := e.writeCalls()

	// An export taken before that edit, applied again (from CI, say),
	// carries the live revision: it leaves the pull request alone.
	doc := `{"version": 1, "objects": [{"scope": "` + factoryScope + `", "object": "schedules", "content": ` + string(live.Content) + `}]}`
	var out applyAnswer
	require.Equal(t, http.StatusOK, e.call(adminTok, "POST", "/api/v1/config/apply", doc, &out), out.Error)
	for _, pr := range out.PullRequests {
		assert.Equal(t, "unchanged", pr.Action)
	}
	assert.Equal(t, writes, e.writeCalls(), "nothing is pushed to the pull request")
	assert.Equal(t, 1, e.revisions(factoryScope, config.ObjSchedules))

	var after struct {
		Pending *struct {
			Content struct {
				Schedules []config.Schedule `json:"schedules"`
			} `json:"content"`
		} `json:"pending"`
	}
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", objectPath(factoryScope, config.ObjSchedules), nil, &after))
	require.NotNil(t, after.Pending)
	assert.Len(t, after.Pending.Content.Schedules, 2, "the pull request still adds B")
}

func TestListReposFactoryStateIsForAdmins(t *testing.T) {
	e := newEnv(t, nil)
	e.forge.AddRepo("acme/api", "", map[string]string{".factory/factory.yaml": factoryYAML})
	_, err := e.cfg.Put(context.Background(), store.ScopeOrg, config.ObjRepos, config.Repos{Repos: map[string]config.RepoEntry{
		"forgejo/acme/api": {Enabled: true},
	}}, "test", "")
	require.NoError(t, err)

	var out struct {
		Repos []struct {
			ID      string          `json:"id"`
			Factory *map[string]any `json:"factory"`
		} `json:"repos"`
	}
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/repos?factory=1", nil, &out))
	for _, r := range out.Repos {
		assert.Nil(t, r.Factory, "%s: a viewer's listing reads no .factory/", r.ID)
	}
}
