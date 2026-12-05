package bitbucket

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// repository is a repository as GET /repositories/{workspace}/{repo}
// answers it. The https clone link carries the caller's user name.
func repository() obj {
	return obj{
		"type": "repository", "full_name": "acme/widgets", "name": "widgets", "is_private": true,
		"uuid": "{673a6070-3421-46c9-9d48-90745f7bfe8e}", "mainbranch": obj{"type": "branch", "name": "main"},
		"has_issues": false,
		"links": obj{
			"html": obj{"href": "https://bitbucket.org/acme/widgets"},
			"clone": []obj{
				{"name": "https", "href": "https://kojo-bot@bitbucket.org/acme/widgets.git"},
				{"name": "ssh", "href": "git@bitbucket.org:acme/widgets.git"},
			},
		},
	}
}

// branchRef is a branch as GET .../refs/branches/{name} answers it.
func branchRef(name, sha string, parents ...string) obj {
	ps := []obj{}
	for _, p := range parents {
		ps = append(ps, obj{"type": "commit", "hash": p})
	}
	return obj{"type": "branch", "name": name, "target": obj{"type": "commit", "hash": sha, "parents": ps}}
}

func TestGetRepo(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.json("GET "+repoBase, 200, repository())
	api.json("GET "+repoBase+"/refs/branches/main", 200, branchRef("main", baseSHA))

	info, err := f.GetRepo(t.Context(), testRepo)
	require.NoError(t, err)
	assert.Equal(t, &forge.RepoInfo{
		Repo: testRepo, DefaultBranch: "main", HeadSHA: baseSHA,
		CloneURL: "https://bitbucket.org/acme/widgets.git", HTMLURL: "https://bitbucket.org/acme/widgets", Private: true,
	}, info, "the clone URL carries no user name")

	empty := repository()
	empty["mainbranch"] = nil
	api.json("GET "+repoBase, 200, empty)
	info, err = f.GetRepo(t.Context(), testRepo)
	require.NoError(t, err)
	assert.Empty(t, info.HeadSHA, "a repository without commits")

	_, err = f.GetRepo(t.Context(), forge.Repo{Forge: Name, Path: "acme/missing"})
	require.ErrorIs(t, err, forge.ErrNotFound)
	_, err = f.GetRepo(t.Context(), forge.Repo{Forge: Name, Path: "acme/widgets/extra"})
	require.ErrorContains(t, err, "not workspace/repository")
}

func TestListsFollowNextLinks(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.handle("GET /repositories/acme", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("page") {
		case "":
			assert.Equal(t, "50", r.URL.Query().Get("pagelen"))
			reply(w, 200, obj{"pagelen": 50, "values": []obj{{"full_name": "acme/widgets"}, {"full_name": "acme/gadgets"}},
				"next": api.url("/repositories/acme?page=2&pagelen=50")})
		case "2":
			reply(w, 200, obj{"pagelen": 50, "values": []obj{{"full_name": "acme/gizmos"}}})
		}
	})
	repos, err := f.ListRepos(t.Context())
	require.NoError(t, err)
	var names []string
	for _, r := range repos {
		names = append(names, r.Repo.Path)
		assert.Empty(t, r.HeadSHA)
	}
	assert.Equal(t, []string{"acme/widgets", "acme/gadgets", "acme/gizmos"}, names)
	assert.Equal(t, 2, api.count("GET /repositories/acme"))

	t.Run("a next link elsewhere is not followed", func(t *testing.T) {
		for _, next := range []string{
			"https://evil.example.com/2.0/repositories/acme?page=2",
			api.srv.URL + "/other/repositories/acme?page=2",
			"http://user:pass@" + api.srv.Listener.Addr().String() + "/2.0/repositories/acme?page=2",
		} {
			api.json("GET /repositories/acme", 200, obj{"values": []obj{{"full_name": "acme/widgets"}}, "next": next})
			_, err := f.ListRepos(t.Context())
			require.ErrorContains(t, err, "refusing to follow", next)
		}
	})
}

func TestPullRequestsAndTheirCommits(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	merged := pull(7, "MERGED", false)
	merged["merge_commit"] = obj{"hash": short(mergeSHA)}
	api.json("GET "+repoBase+"/pullrequests/7", 200, merged)
	api.commits(headSHA, baseSHA, mergeSHA)

	pr, err := f.GetPR(t.Context(), testRepo, 7)
	require.NoError(t, err)
	assert.Equal(t, &forge.PullRequest{
		Number: 7, Title: "Fix the widget", Body: "Fixes the widget.", State: forge.PRMerged, Merged: true,
		Author: "557058:alice", Head: "kojo/fix-12", HeadSHA: headSHA, HeadRepo: "acme/widgets", Base: "main", BaseSHA: baseSHA,
		MergeCommitSHA: mergeSHA, HTMLURL: "https://bitbucket.org/acme/widgets/pull-requests/7",
		CreatedAt: time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
		MergedAt: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
	}, normalized(pr))

	_, err = f.GetPR(t.Context(), testRepo, 7)
	require.NoError(t, err)
	assert.Equal(t, 1, api.count("GET "+repoBase+"/commit/"+short(headSHA)), "an abbreviated hash is expanded once")

	issue, err := f.GetIssue(t.Context(), testRepo, 7)
	require.NoError(t, err)
	assert.True(t, issue.IsPR)
	assert.Equal(t, "closed", issue.State)
	assert.Equal(t, "Fixes the widget.", issue.Body)

	for _, state := range []string{"DECLINED", "SUPERSEDED"} {
		api.json("GET "+repoBase+"/pullrequests/8", 200, pull(8, state, false))
		pr, err := f.GetPR(t.Context(), testRepo, 8)
		require.NoError(t, err)
		assert.Equal(t, forge.PRClosed, pr.State, state)
		assert.False(t, pr.Merged)
		assert.Empty(t, pr.MergeCommitSHA)
	}

	_, err = f.GetPR(t.Context(), testRepo, 99)
	require.ErrorIs(t, err, forge.ErrNotFound)

	t.Run("a commit the forge no longer has", func(t *testing.T) {
		gone := pull(9, "DECLINED", false)
		gone["source"].(obj)["commit"] = obj{"hash": "abcdef123456"}
		api.json("GET "+repoBase+"/pullrequests/9", 200, gone)
		pr, err := f.GetPR(t.Context(), testRepo, 9)
		require.NoError(t, err)
		assert.Empty(t, pr.HeadSHA)
	})
}

// normalized puts a pull request's times in UTC.
func normalized(pr *forge.PullRequest) *forge.PullRequest {
	out := *pr
	out.CreatedAt, out.UpdatedAt = out.CreatedAt.UTC(), out.UpdatedAt.UTC()
	if !out.MergedAt.IsZero() {
		out.MergedAt = out.MergedAt.UTC()
	}
	return &out
}

func TestNoIssues(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	asIssue := forge.WithPullRequest(t.Context(), false)

	_, err := f.GetIssue(asIssue, testRepo, 3)
	require.ErrorIs(t, err, forge.ErrNotFound)
	assert.ErrorContains(t, err, "no issue tracker")
	_, err = f.ListComments(asIssue, testRepo, 3)
	require.ErrorIs(t, err, forge.ErrNotFound)
	_, err = f.Comment(asIssue, testRepo, 3, "hello")
	require.ErrorIs(t, err, forge.ErrNotFound)
	_, err = f.ListIssues(t.Context(), testRepo, forge.ListIssuesOptions{})
	require.ErrorIs(t, err, ErrNoIssues)
	_, err = f.ListIssues(t.Context(), testRepo, forge.ListIssuesOptions{State: "stale"})
	require.ErrorContains(t, err, "not open, closed or all")
	assert.Empty(t, api.seen(), "nothing is asked for")
}

func TestListPullRequests(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	since := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	newer := pull(5, "MERGED", false)
	newer["updated_on"] = "2026-12-02T10:00:00+00:00"
	newer["merge_commit"] = obj{"hash": short(mergeSHA)}
	older := pull(4, "MERGED", false)
	older["updated_on"] = "2026-11-20T10:00:00+00:00"
	api.handle("GET "+repoBase+"/pullrequests", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("page") == "2" {
			reply(w, 200, obj{"values": []obj{older, pull(3, "MERGED", false)}})
			return
		}
		assert.Equal(t, []string{"MERGED"}, q["state"])
		assert.Equal(t, "-updated_on", q.Get("sort"))
		assert.Equal(t, "updated_on >= 2026-12-01T00:00:00+00:00", q.Get("q"))
		reply(w, 200, obj{"values": []obj{newer, newer}, "next": api.url(repoBase + "/pullrequests?page=2")})
	})
	api.commits(headSHA, baseSHA, mergeSHA)

	list, err := f.ListPullRequests(t.Context(), testRepo, forge.ListPullRequestsOptions{State: forge.PRMerged, Since: since})
	require.NoError(t, err)
	require.Len(t, list, 1, "the duplicate is dropped, and the list stops before the first older one")
	assert.Equal(t, 5, list[0].Number)
	assert.Equal(t, headSHA, list[0].HeadSHA)
	assert.Empty(t, list[0].BaseSHA, "only with WithBaseSHA")
	assert.Empty(t, list[0].MergeCommitSHA, "only with WithBaseSHA")
	assert.Zero(t, api.count("GET "+repoBase+"/commit/"+short(baseSHA)))

	list, err = f.ListPullRequests(t.Context(), testRepo, forge.ListPullRequestsOptions{State: forge.PRMerged, Since: since, WithBaseSHA: true})
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, baseSHA, list[0].BaseSHA)
	assert.Equal(t, mergeSHA, list[0].MergeCommitSHA)
	assert.Equal(t, time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC), list[0].MergedAt.UTC())

	states := map[string][]string{
		"":             {"OPEN"},
		forge.PROpen:   {"OPEN"},
		forge.PRClosed: {"DECLINED", "SUPERSEDED"},
		forge.PRAll:    {"OPEN", "MERGED", "DECLINED", "SUPERSEDED"},
	}
	for state, want := range states {
		api.handle("GET "+repoBase+"/pullrequests", func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, want, r.URL.Query()["state"], state)
			assert.Empty(t, r.URL.Query().Get("q"))
			reply(w, 200, obj{"values": []obj{pull(1, "OPEN", true), pull(2, "DECLINED", false), pull(6, "SUPERSEDED", false)}})
		})
		list, err := f.ListPullRequests(t.Context(), testRepo, forge.ListPullRequestsOptions{State: state, Limit: 2})
		require.NoError(t, err, state)
		assert.LessOrEqual(t, len(list), 2, state)
		for _, p := range list {
			switch state {
			case "", forge.PROpen:
				assert.Equal(t, forge.PROpen, p.State)
				assert.True(t, p.Draft)
			case forge.PRClosed:
				assert.Equal(t, forge.PRClosed, p.State)
			}
		}
	}
	_, err = f.ListPullRequests(t.Context(), testRepo, forge.ListPullRequestsOptions{State: "draft"})
	require.ErrorContains(t, err, "not open, closed, merged or all")
}

func TestListComments(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	line := 42
	api.json("GET "+repoBase+"/pullrequests/12/comments", 200, obj{"values": []obj{
		{"id": 3, "content": obj{"raw": "second"}, "user": account("557058:bob", "bob"), "created_on": "2026-12-01T11:00:00+00:00",
			"links": obj{"html": obj{"href": "https://bitbucket.org/acme/widgets/pull-requests/12/_/diff#comment-3"}}},
		{"id": 1, "content": obj{"raw": "first"}, "user": account("557058:alice", "alice"), "created_on": "2026-12-01T10:00:00+00:00"},
		{"id": 2, "content": obj{"raw": "on a line"}, "user": account("557058:alice", "alice"), "created_on": "2026-12-01T10:30:00+00:00",
			"inline": obj{"path": "a.go", "to": line}},
		{"id": 4, "content": obj{"raw": ""}, "deleted": true, "user": account("557058:alice", "alice"), "created_on": "2026-12-01T12:00:00+00:00"},
		{"id": 5, "content": obj{"raw": "draft"}, "pending": true, "user": account("557058:bob", "bob"), "created_on": "2026-12-01T12:30:00+00:00"},
	}})

	comments, err := f.ListComments(forge.WithPullRequest(t.Context(), true), testRepo, 12)
	require.NoError(t, err)
	require.Len(t, comments, 2)
	assert.Equal(t, "1", comments[0].ID)
	assert.Equal(t, "first", comments[0].Body)
	assert.Equal(t, "557058:alice", comments[0].Author)
	assert.Equal(t, "3", comments[1].ID)
	assert.Equal(t, "https://bitbucket.org/acme/widgets/pull-requests/12/_/diff#comment-3", comments[1].HTMLURL)

	// Without the mark a number is a pull request: there are no issues.
	comments, err = f.ListComments(t.Context(), testRepo, 12)
	require.NoError(t, err)
	assert.Len(t, comments, 2)
}

func TestGetFile(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.json("GET "+repoBase, 200, repository())
	api.json("GET "+repoBase+"/refs/branches/main", 200, branchRef("main", baseSHA))
	api.json("GET "+repoBase+"/refs/branches/feature/x", 200, branchRef("feature/x", headSHA))
	api.json("GET "+repoBase+"/refs/tags/v1.0", 200, obj{"type": "tag", "name": "v1.0", "target": obj{"hash": mergeSHA}})
	api.commits(mergeSHA)
	file := func(content string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Disposition", `attachment; filename="file"`)
			_, _ = w.Write([]byte(content))
		}
	}
	api.handle("GET "+repoBase+"/src/"+baseSHA+"/docs/read%20me.md", file("on main\n"))
	api.handle("GET "+repoBase+"/src/"+headSHA+"/docs/read%20me.md", file("on feature/x\n"))
	api.handle("GET "+repoBase+"/src/"+mergeSHA+"/docs/read%20me.md", file(`{"values": [{"type": "commit_file"}]}`))
	api.json("GET "+repoBase+"/src/"+baseSHA+"/docs", 200, obj{"pagelen": 10, "values": []obj{
		{"type": "commit_file", "path": "docs/read me.md", "attributes": []string{}},
		{"type": "commit_directory", "path": "docs/img"},
	}})

	for ref, want := range map[string]string{
		"":              "on main\n",
		"main":          "on main\n",
		"feature/x":     "on feature/x\n",
		headSHA:         "on feature/x\n",
		"v1.0":          `{"values": [{"type": "commit_file"}]}`,
		short(mergeSHA): `{"values": [{"type": "commit_file"}]}`,
	} {
		got, err := f.GetFile(t.Context(), testRepo, ref, "/docs/read me.md")
		require.NoError(t, err, ref)
		assert.Equal(t, want, string(got), "ref %q: a JSON file that comes as an attachment is a file", ref)
	}

	_, err := f.GetFile(t.Context(), testRepo, "main", "docs")
	require.ErrorIs(t, err, forge.ErrNotFound, "a directory is not a file")
	_, err = f.GetFile(t.Context(), testRepo, "main", "missing.txt")
	require.ErrorIs(t, err, forge.ErrNotFound)
	_, err = f.GetFile(t.Context(), testRepo, "no-such-branch", "README.md")
	require.ErrorIs(t, err, forge.ErrNotFound)
	_, err = f.GetFile(t.Context(), testRepo, "main", "/")
	require.ErrorIs(t, err, forge.ErrNotFound)
}

func TestListFiles(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.json("GET "+repoBase+"/refs/branches/main", 200, branchRef("main", baseSHA))
	root := "GET " + repoBase + "/src/" + baseSHA + "/"
	api.handle(root, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "8", r.URL.Query().Get("max_depth"))
		reply(w, 200, obj{"values": []obj{
			{"type": "commit_file", "path": "README.md"},
			{"type": "commit_directory", "path": "a"},
			{"type": "commit_file", "path": "a/b.go"},
			{"type": "commit_file", "path": "vendor/lib", "attributes": []string{"subrepository"}},
			{"type": "commit_directory", "path": "deep/1/2/3/4/5/6/7"},
			{"type": "commit_directory", "path": "slow"},
		}})
	})
	api.json(root+"deep/1/2/3/4/5/6/7/", 200, obj{"values": []obj{{"type": "commit_file", "path": "deep/1/2/3/4/5/6/7/x.txt"}}})
	// A listing that times out is asked one level at a time.
	api.handle(root+"slow/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("max_depth") != "1" {
			reply(w, 555, obj{"type": "error", "error": obj{"message": "timeout"}})
			return
		}
		reply(w, 200, obj{"values": []obj{{"type": "commit_file", "path": "slow/z.txt"}}})
	})

	files, err := f.ListFiles(t.Context(), testRepo, "main", "")
	require.NoError(t, err)
	assert.Equal(t, []string{"README.md", "a/b.go", "deep/1/2/3/4/5/6/7/x.txt"}, files,
		"submodules are left out; slow/ is not at the listing's depth, so it is not listed again")

	files, err = f.ListFiles(t.Context(), testRepo, "main", "slow")
	require.NoError(t, err)
	assert.Equal(t, []string{"slow/z.txt"}, files)
	assert.Equal(t, 2, api.count(root+"slow/"), "a 555, then one level")

	none, err := f.ListFiles(t.Context(), testRepo, "main", ".factory")
	require.NoError(t, err)
	assert.NotNil(t, none)
	assert.Empty(t, none, "a missing directory is an empty list")
	_, err = f.ListFiles(t.Context(), testRepo, "no-such-branch", "")
	require.ErrorIs(t, err, forge.ErrNotFound)
}

func TestPermission(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	route := "GET /workspaces/acme/permissions/repositories/widgets"
	answer := func(want string, entries ...obj) {
		api.handle(route, func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, want, r.URL.Query().Get("q"))
			reply(w, 200, obj{"values": entries})
		})
	}
	entry := func(id, perm string) obj {
		return obj{"type": "repository_permission", "permission": perm, "user": account(id, "x")}
	}

	for perm, want := range map[string]forge.Permission{
		"admin": forge.PermissionAdmin, "write": forge.PermissionWrite, "read": forge.PermissionRead, "none": forge.PermissionNone,
	} {
		answer(`user.account_id = "557058:alice"`, entry("557058:alice", perm))
		got, err := f.Permission(t.Context(), testRepo, "557058:alice")
		require.NoError(t, err)
		assert.Equal(t, want, got, perm)
	}

	answer(`user.account_id = "557058:alice"`, entry("557058:mallory", "admin"))
	got, err := f.Permission(t.Context(), testRepo, "557058:alice")
	require.NoError(t, err)
	assert.Equal(t, forge.PermissionNone, got, "an entry that names another account does not count")

	answer(`user.account_id = "no-such-user"`)
	got, err = f.Permission(t.Context(), testRepo, "no-such-user")
	require.NoError(t, err)
	assert.Equal(t, forge.PermissionNone, got)

	answer(`user.uuid = "{1234}"`, obj{"permission": "write", "user": obj{"type": "user", "uuid": "{1234}"}})
	got, err = f.Permission(t.Context(), testRepo, "{1234}")
	require.NoError(t, err)
	assert.Equal(t, forge.PermissionWrite, got, "a UUID is looked up as one")

	answer(`user.account_id = "a\"b"`)
	_, err = f.Permission(t.Context(), testRepo, `a"b`)
	require.NoError(t, err, "a quote is escaped in the query")

	api.json(route, 403, obj{"type": "error", "error": obj{"message": "You must be an administrator"}})
	_, err = f.Permission(t.Context(), testRepo, "557058:alice")
	require.ErrorIs(t, err, forge.ErrUnauthorized)

	before := len(api.seen())
	got, err = f.Permission(t.Context(), testRepo, "")
	require.NoError(t, err)
	assert.Equal(t, forge.PermissionNone, got)
	assert.Len(t, api.seen(), before)
}

func TestBranchProtection(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	two, one := 2, 1
	restrictions := []obj{
		{"kind": "push", "branch_match_kind": "glob", "pattern": "main"},
		{"kind": "require_approvals_to_merge", "branch_match_kind": "glob", "pattern": "*", "value": two},
		{"kind": "require_passing_builds_to_merge", "branch_match_kind": "glob", "pattern": "main", "value": one},
		{"kind": "delete", "branch_match_kind": "branching_model", "branch_type": "release", "pattern": ""},
	}
	api.json("GET "+repoBase+"/effective-branching-model", 200, obj{
		"development":  obj{"name": "main", "use_mainbranch": true},
		"production":   obj{"name": "prod", "use_mainbranch": false},
		"branch_types": []obj{{"kind": "release", "prefix": "release/"}, {"kind": "feature", "prefix": "feature/"}},
	})
	api.json("GET "+repoBase+"/branch-restrictions", 200, obj{"values": restrictions})

	prot, err := f.BranchProtection(t.Context(), testRepo, "main")
	require.NoError(t, err)
	assert.Equal(t, &forge.Protection{Protected: true}, prot, "merge checks that are not enforced only warn")

	enforced := append(restrictions, obj{"kind": "enforce_merge_checks", "branch_match_kind": "glob", "pattern": "main"})
	api.json("GET "+repoBase+"/branch-restrictions", 200, obj{"values": enforced})
	prot, err = f.BranchProtection(t.Context(), testRepo, "main")
	require.NoError(t, err)
	assert.Equal(t, &forge.Protection{Protected: true, RequiredReviews: 2, RequiredChecks: []string{"1 passing build"}}, prot)

	prot, err = f.BranchProtection(t.Context(), testRepo, "release/2.0")
	require.NoError(t, err)
	assert.Equal(t, &forge.Protection{Protected: true}, prot, "by branch type, and the * pattern's check is not enforced there")

	api.json("GET "+repoBase+"/branch-restrictions", 200, obj{"values": []obj{
		{"kind": "push", "branch_match_kind": "glob", "pattern": "release/*"},
		{"kind": "force", "branch_match_kind": "branching_model", "branch_type": "production"},
	}})
	prot, err = f.BranchProtection(t.Context(), testRepo, "main")
	require.NoError(t, err)
	assert.False(t, prot.Protected)
	prot, err = f.BranchProtection(t.Context(), testRepo, "prod")
	require.NoError(t, err)
	assert.True(t, prot.Protected, "the production branch of the branching model")

	api.json("GET "+repoBase+"/branch-restrictions", 403, obj{"type": "error", "error": obj{"message": "admin needed"}})
	_, err = f.BranchProtection(t.Context(), testRepo, "main")
	require.ErrorIs(t, err, forge.ErrUnauthorized)
}

func TestGlobMatch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		pattern, name string
		want          bool
	}{
		{"main", "main", true},
		{"main", "mainline", false},
		{"*", "anything/at/all", true},
		{"PROJECT-*", "PROJECT-1234", true},
		{"PROJECT-*", "team/PROJECT-1", false},
		{"*PROJECT-*", "team/PROJECT-1", true},
		{"release/*", "release/1.0/hotfix", true},
		{"release/*", "release", false},
		{"a*b*c", "a-x-b-y-c", true},
		{"a*b*c", "a-c-b", false},
		{"ab*b", "ab", false},
	} {
		assert.Equal(t, tc.want, globMatch(tc.pattern, tc.name), "%s ~ %s", tc.pattern, tc.name)
	}
}

func TestChecksStatus(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	route := "GET " + repoBase + "/commit/" + headSHA + "/statuses"
	for want, states := range map[forge.ChecksState][]string{
		forge.ChecksNone:    nil,
		forge.ChecksSuccess: {"SUCCESSFUL", "SUCCESSFUL"},
		forge.ChecksPending: {"SUCCESSFUL", "INPROGRESS"},
		forge.ChecksFailure: {"INPROGRESS", "FAILED"},
	} {
		values := []obj{}
		for i, s := range states {
			values = append(values, obj{"type": "build", "key": "k" + string(rune('0'+i)), "state": s})
		}
		api.json(route, 200, obj{"values": values})
		got, err := f.ChecksStatus(t.Context(), testRepo, headSHA)
		require.NoError(t, err)
		assert.Equal(t, want, got, "%v", states)
	}
	api.json(route, 200, obj{"values": []obj{{"state": "STOPPED"}}})
	got, err := f.ChecksStatus(t.Context(), testRepo, headSHA)
	require.NoError(t, err)
	assert.Equal(t, forge.ChecksFailure, got, "a stopped build did not pass")

	_, err = f.ChecksStatus(t.Context(), testRepo, "main/../x")
	require.ErrorContains(t, err, "not a commit hash")
}

func TestPullRequestHeadRepoAndFork(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.commits(headSHA, baseSHA)
	repo := func(name string) obj { return obj{"type": "repository", "full_name": name} }
	with := func(id int, source any) obj {
		p := pull(id, "OPEN", false)
		p["source"].(obj)["repository"] = source
		p["destination"].(obj)["repository"] = repo("acme/widgets")
		return p
	}
	api.json("GET "+repoBase+"/pullrequests/1", 200, with(1, repo("acme/widgets")))
	api.json("GET "+repoBase+"/pullrequests/2", 200, with(2, repo("ana/widgets")))
	// The source of a fork that was deleted has no repository.
	api.json("GET "+repoBase+"/pullrequests/3", 200, with(3, nil))
	api.json("GET "+repoBase+"/pullrequests/4", 200, with(4, repo("Acme/Widgets")))

	for n, want := range map[int]struct {
		headRepo string
		fork     bool
	}{
		1: {"acme/widgets", false}, 2: {"ana/widgets", true}, 3: {"", true}, 4: {"Acme/Widgets", false},
	} {
		pr, err := f.GetPR(t.Context(), testRepo, n)
		require.NoError(t, err)
		assert.Equal(t, want.headRepo, pr.HeadRepo, n)
		assert.Equal(t, want.fork, pr.Fork, n)
	}
}

// Bitbucket Cloud's pull requests have no labels, so nobody added one.
func TestLabelAddedByHasNoLabels(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	by, err := f.LabelAddedBy(t.Context(), testRepo, 7, "kojo:commit")
	require.NoError(t, err)
	assert.Empty(t, by)
	assert.Empty(t, api.seen(), "nothing is asked for")

	api.json("GET "+repoBase+"/pullrequests/7", 200, pull(7, "OPEN", false))
	api.commits(headSHA, baseSHA)
	issue, err := f.GetIssue(forge.WithPullRequest(t.Context(), true), testRepo, 7)
	require.NoError(t, err)
	assert.Empty(t, issue.Labels)
}
