package forgejo

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

func TestNew(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		cfg      config.Forgejo
		wantAPI  string
		wantHost string
		wantErr  string
	}{
		{"instance root", config.Forgejo{BaseURL: "https://code.example.com/", Token: "t"}, "https://code.example.com/api/v1", "code.example.com", ""},
		{"sub-path and port", config.Forgejo{BaseURL: "http://example.com:3000/git", Token: "t"}, "http://example.com:3000/git/api/v1", "example.com:3000", ""},
		{"port 443", config.Forgejo{BaseURL: "https://code.example.com:443/", Token: "t"}, "https://code.example.com:443/api/v1", "code.example.com", ""},
		{"API root given", config.Forgejo{BaseURL: "https://code.example.com/api/v1", Token: "t"}, "https://code.example.com/api/v1", "code.example.com", ""},
		{"no base URL", config.Forgejo{Token: "t"}, "", "", "base_url is required"},
		{"no token", config.Forgejo{BaseURL: "https://code.example.com"}, "", "", "token is required"},
		{"bad base URL", config.Forgejo{BaseURL: "code.example.com", Token: "t"}, "", "", "not an http(s) URL"},
	}
	for _, tt := range tests {
		f, err := New(tt.cfg, WithClock(time.Now))
		if tt.wantErr != "" {
			require.ErrorContains(t, err, tt.wantErr, tt.name)
			continue
		}
		require.NoError(t, err, tt.name)
		assert.Equal(t, "forgejo", f.Name())
		assert.Equal(t, tt.wantAPI, f.api, tt.name)
		assert.Equal(t, tt.wantHost, f.host, tt.name)
	}
}

func TestBotLogin(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	for range 2 {
		login, err := f.BotLogin(t.Context())
		require.NoError(t, err)
		assert.Equal(t, testBot, login)
	}
	assert.Equal(t, 1, api.count("GET /user"))
}

func TestErrorMapping(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		status       int
		body         string
		notFound     bool
		unauthorized bool
		contains     string
	}{
		{"404", 404, `{"errors":[],"message":"The target couldn't be found.","url":"https://code.example.com/api/swagger"}`, true, false, "The target couldn't be found."},
		{"401", 401, `{"message":"user does not exist [uid: 0, name: ]"}`, false, true, "user does not exist"},
		{"403", 403, `{"message":"token does not have at least one of required scope(s): [write:repository]"}`, false, true, "required scope(s)"},
		{"422 with details", 422, `{"message":"Validation failed","errors":["title is required","head is required"]}`, false, false, "Validation failed; title is required; head is required"},
		{"409", 409, `{"message":"pull request already exists for these targets"}`, false, false, "already exists"},
		{"500 not JSON", 500, "<html>oops</html>", false, false, "500: <html>oops</html>"},
		{"502 empty", 502, "", false, false, "502: Bad Gateway"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			api, f := newFake(t)
			api.handle("GET "+repoBase+"/pulls/1", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			})
			_, err := f.GetPR(t.Context(), testRepo, 1)
			require.Error(t, err)
			assert.Equal(t, tt.notFound, errors.Is(err, forge.ErrNotFound), "ErrNotFound")
			assert.Equal(t, tt.unauthorized, errors.Is(err, forge.ErrUnauthorized), "ErrUnauthorized")
			assert.ErrorContains(t, err, tt.contains)
			assert.ErrorContains(t, err, "forgejo: GET "+repoBase+"/pulls/1")
			assert.NotContains(t, err.Error(), testToken, "the token never ends up in an error")
		})
	}

	t.Run("unreachable", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.srv.Close()
		_, err := f.GetPR(t.Context(), testRepo, 1)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), testToken)
	})

	t.Run("bad repository path", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		for _, p := range []string{"", "widgets", "acme/", "/widgets", "acme/tools/widgets"} {
			_, err := f.GetRepo(t.Context(), forge.Repo{Forge: Name, Path: p})
			require.ErrorContains(t, err, "not owner/name", p)
		}
		assert.Empty(t, api.seen())
	})
}

func TestResponseLargerThanTheBoundIsAnError(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.handle("GET "+repoBase+"/raw/big.bin", func(w http.ResponseWriter, _ *http.Request) {
		chunk := make([]byte, 1<<20)
		for range maxBody>>20 + 1 {
			_, _ = w.Write(chunk)
		}
	})
	_, err := f.GetFile(t.Context(), testRepo, "main", "big.bin")
	require.ErrorContains(t, err, "larger than")
}

func TestGetRepo(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.json("GET "+repoBase, 200, obj{
		"full_name": "acme/widgets", "default_branch": "release/1.x", "private": true,
		"clone_url": "https://code.example.com/acme/widgets.git", "html_url": "https://code.example.com/acme/widgets",
	})
	api.json("GET "+repoBase+"/branches/release/1.x", 200, obj{"name": "release/1.x", "commit": obj{"id": "abc123"}})

	got, err := f.GetRepo(t.Context(), testRepo)
	require.NoError(t, err)
	assert.Equal(t, &forge.RepoInfo{
		Repo: testRepo, DefaultBranch: "release/1.x", HeadSHA: "abc123", Private: true,
		CloneURL: "https://code.example.com/acme/widgets.git", HTMLURL: "https://code.example.com/acme/widgets",
	}, got)

	api.json("GET "+repoBase, 200, obj{"full_name": "acme/widgets", "default_branch": "main", "empty": true})
	got, err = f.GetRepo(t.Context(), testRepo)
	require.NoError(t, err)
	assert.Empty(t, got.HeadSHA, "an empty repository has no head")
	assert.Equal(t, 1, api.count("GET "+repoBase+"/branches/release/1.x"))

	_, err = f.GetRepo(t.Context(), forge.Repo{Forge: Name, Path: "acme/nope"})
	require.ErrorIs(t, err, forge.ErrNotFound)
}

// pages serves items in pages of size, the way the forge does: it ignores
// the limit asked for when it is above its own maximum.
func pages(t *testing.T, items []obj, size int, headers bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "50", r.URL.Query().Get("limit"))
		page := 1
		_, _ = fmt.Sscan(r.URL.Query().Get("page"), &page)
		start := min((page-1)*size, len(items))
		end := min(start+size, len(items))
		if headers {
			w.Header().Set("X-Total-Count", fmt.Sprint(len(items)))
		}
		reply(w, 200, items[start:end])
	}
}

func TestListRepos_Paginated(t *testing.T) {
	t.Parallel()
	repos := []obj{
		{"full_name": "acme/a", "default_branch": "main", "private": true},
		{"full_name": "acme/b", "default_branch": "trunk"},
		{"full_name": "kojo-bot/c"},
		{"full_name": "acme/d"},
		{"full_name": "acme/e"},
	}

	t.Run("with X-Total-Count", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.handle("GET /user/repos", pages(t, repos, 2, true))
		got, err := f.ListRepos(t.Context())
		require.NoError(t, err)
		require.Len(t, got, 5)
		assert.Equal(t, forge.RepoInfo{Repo: forge.Repo{Forge: Name, Path: "acme/a"}, DefaultBranch: "main", Private: true}, got[0])
		assert.Equal(t, "acme/e", got[4].Repo.Path)
		assert.Equal(t, 3, api.count("GET /user/repos"), "stops when the total is reached")
	})

	t.Run("without headers: until an empty page", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.handle("GET /user/repos", pages(t, repos, 2, false))
		got, err := f.ListRepos(t.Context())
		require.NoError(t, err)
		assert.Len(t, got, 5)
		assert.Equal(t, 4, api.count("GET /user/repos"))
	})

	t.Run("an endpoint that ignores the page", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json("GET /user/repos", 200, repos)
		got, err := f.ListRepos(t.Context())
		require.NoError(t, err)
		assert.Len(t, got, 5, "no duplicates")
		assert.Equal(t, 2, api.count("GET /user/repos"))
	})

	t.Run("a list that never ends", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.handle("GET /user/repos", func(w http.ResponseWriter, r *http.Request) {
			reply(w, 200, []obj{{"full_name": "acme/" + r.URL.Query().Get("page")}})
		})
		got, err := f.ListRepos(t.Context())
		require.NoError(t, err)
		assert.Len(t, got, maxPages)
	})
}

func TestIssuesAndComments(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.json("GET "+repoBase+"/issues/12", 200, obj{
		"number": 12, "title": "Crash", "body": "It crashes.", "state": "open", "user": obj{"login": "alice"},
		"labels": []obj{{"name": "bug"}, {"name": "kojo"}}, "html_url": "https://code.example.com/acme/widgets/issues/12",
		"created_at": "2026-11-01T10:00:00Z", "updated_at": "2026-11-02T10:00:00Z", "pull_request": nil,
	})
	api.json("GET "+repoBase+"/issues/15", 200, obj{"number": 15, "state": "closed", "pull_request": obj{"merged": true}})
	api.json("GET "+repoBase+"/issues/12/comments", 200, []obj{
		{"id": 1, "body": "one", "user": obj{"login": "alice"}, "html_url": "https://code.example.com/c/1", "created_at": "2026-11-01T10:00:00Z"},
		{"id": 2, "body": "two", "user": obj{"login": testBot}},
	})
	api.json("POST "+repoBase+"/issues/12/comments", 201, obj{"id": 3, "body": "Opened #16.", "user": obj{"login": testBot}, "html_url": "https://code.example.com/c/3"})

	issue, err := f.GetIssue(t.Context(), testRepo, 12)
	require.NoError(t, err)
	assert.Equal(t, &forge.Issue{
		Number: 12, Title: "Crash", Body: "It crashes.", State: "open", Author: "alice",
		Labels: []string{"bug", "kojo"}, HTMLURL: "https://code.example.com/acme/widgets/issues/12",
		CreatedAt: time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC),
	}, issue)

	pr, err := f.GetIssue(t.Context(), testRepo, 15)
	require.NoError(t, err)
	assert.True(t, pr.IsPR)
	_, err = f.GetIssue(t.Context(), testRepo, 99)
	require.ErrorIs(t, err, forge.ErrNotFound)

	comments, err := f.ListComments(t.Context(), testRepo, 12)
	require.NoError(t, err)
	require.Len(t, comments, 2)
	assert.Equal(t, forge.Comment{
		ID: "1", Author: "alice", Body: "one", HTMLURL: "https://code.example.com/c/1",
		CreatedAt: time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC),
	}, comments[0])
	assert.Equal(t, 1, api.count("GET "+repoBase+"/issues/12/comments"), "comments come in one answer")

	c, err := f.Comment(t.Context(), testRepo, 12, "Opened #16.")
	require.NoError(t, err)
	assert.Equal(t, &forge.Comment{ID: "3", Author: testBot, Body: "Opened #16.", HTMLURL: "https://code.example.com/c/3"}, c)
	assert.Equal(t, map[string]any{"body": "Opened #16."}, bodyOf(t, api.last("POST "+repoBase+"/issues/12/comments")))
	_, err = f.Comment(t.Context(), testRepo, 99, "x")
	require.ErrorIs(t, err, forge.ErrNotFound)
}

func TestListIssues(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	var items []obj
	for n := 1; n <= 6; n++ {
		item := obj{"number": n, "title": "issue"}
		if n%3 == 0 {
			item["pull_request"] = obj{"merged": false} // an old server ignoring type=issues
		}
		items = append(items, item)
	}
	api.handle("GET "+repoBase+"/issues", pages(t, items, 2, true))

	all, err := f.ListIssues(t.Context(), testRepo, forge.ListIssuesOptions{
		State: "all", Labels: []string{"bug", "kojo"}, Since: time.Date(2026, 11, 1, 12, 0, 0, 0, time.FixedZone("CET", 3600)),
	})
	require.NoError(t, err)
	require.Len(t, all, 4, "pull requests are left out")
	assert.Equal(t, []int{1, 2, 4, 5}, []int{all[0].Number, all[1].Number, all[2].Number, all[3].Number})
	q := api.last("GET " + repoBase + "/issues").Query
	for _, want := range []string{"state=all", "type=issues", "labels=bug%2Ckojo", "since=2026-11-01T11%3A00%3A00Z", "page=3"} {
		assert.Contains(t, q, want)
	}

	limited, err := f.ListIssues(t.Context(), testRepo, forge.ListIssuesOptions{Limit: 3})
	require.NoError(t, err)
	assert.Equal(t, []int{1, 2, 4}, []int{limited[0].Number, limited[1].Number, limited[2].Number})
	assert.Equal(t, 5, api.count("GET "+repoBase+"/issues"), "stops once the limit is reached")
	assert.Contains(t, api.last("GET "+repoBase+"/issues").Query, "state=open")

	_, err = f.ListIssues(t.Context(), testRepo, forge.ListIssuesOptions{State: "merged"})
	require.ErrorContains(t, err, "not open, closed or all")
}

func TestPullRequests(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.json("GET "+repoBase+"/pulls/15", 200, obj{
		"number": 15, "title": "WIP: Fix crash", "body": "Fixes #12", "state": "open", "draft": true,
		"user": obj{"login": testBot}, "head": obj{"ref": "kojo/fix-12", "sha": "abc123"},
		"base": obj{"ref": "main"}, "html_url": "https://code.example.com/acme/widgets/pulls/15",
	})
	api.json("GET "+repoBase+"/pulls/16", 200, obj{"number": 16, "title": "Fix", "state": "closed", "merged": true})
	api.json("GET "+repoBase+"/pulls/17", 200, obj{"number": 17, "title": "[wip] old server, no draft field", "state": "open"})
	api.handle("GET "+repoBase+"/pulls/15.diff", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "*/*", r.Header.Get("Accept"))
		_, _ = w.Write([]byte("diff --git a/a.go b/a.go\n"))
	})

	pr, err := f.GetPR(t.Context(), testRepo, 15)
	require.NoError(t, err)
	assert.Equal(t, &forge.PullRequest{
		Number: 15, Title: "WIP: Fix crash", Body: "Fixes #12", State: "open", Draft: true, Author: testBot,
		Head: "kojo/fix-12", HeadSHA: "abc123", Fork: true, Base: "main", HTMLURL: "https://code.example.com/acme/widgets/pulls/15",
	}, pr)

	pr, err = f.GetPR(t.Context(), testRepo, 16)
	require.NoError(t, err)
	assert.Equal(t, "merged", pr.State)
	assert.False(t, pr.Draft)

	pr, err = f.GetPR(t.Context(), testRepo, 17)
	require.NoError(t, err)
	assert.True(t, pr.Draft, "the title prefix marks a draft")

	diff, err := f.GetPRDiff(t.Context(), testRepo, 15)
	require.NoError(t, err)
	assert.Equal(t, "diff --git a/a.go b/a.go\n", diff)

	_, err = f.GetPR(t.Context(), testRepo, 99)
	require.ErrorIs(t, err, forge.ErrNotFound)
	_, err = f.GetPRDiff(t.Context(), testRepo, 99)
	require.ErrorIs(t, err, forge.ErrNotFound)
}

func TestListPullRequests(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	// Most recently updated first, as sort=recentupdate asks, in pages of
	// two. The forge sends null for a pull request it failed to read, and
	// #29 shows up again, as it does when it is updated in between.
	items := []obj{
		{"number": 30, "state": "open", "updated_at": "2026-11-03T12:00:00Z", "merge_commit_sha": nil, "merge_base": "mb30",
			"head": obj{"ref": "feature", "sha": "h30"}, "base": obj{"ref": "main", "sha": "main-now"}},
		{"number": 29, "title": "Fix crash", "body": "Fixes #12", "state": "closed", "merged": true, "user": obj{"login": "ana"},
			"created_at": "2026-11-02T08:00:00Z", "updated_at": "2026-11-03T10:00:00Z", "merged_at": "2026-11-03T09:00:00Z",
			"merge_commit_sha": "m29", "merge_base": "mb29", "head": obj{"ref": "fix-12", "sha": "h29"},
			"base": obj{"ref": "main", "sha": "main-now"}, "html_url": "https://code.example.com/acme/widgets/pulls/29"},
		nil,
		{"number": 29, "state": "closed", "merged": true, "updated_at": "2026-11-03T10:00:00Z"},
		{"number": 28, "state": "closed", "merged": false, "updated_at": "2026-11-02T10:00:00Z"},
		{"number": 27, "state": "open", "draft": true, "updated_at": "2026-11-01T10:00:00Z"},
		{"number": 26, "state": "closed", "merged": true, "updated_at": "2026-10-01T09:00:00Z", "merged_at": "2026-10-01T09:00:00Z", "merge_commit_sha": "m26"},
	}
	route := "GET " + repoBase + "/pulls"
	api.handle(route, pages(t, items, 2, true))
	numbers := func(prs []forge.PullRequest) []int {
		out := make([]int, 0, len(prs))
		for _, pr := range prs {
			out = append(out, pr.Number)
		}
		return out
	}
	ctx := t.Context()

	all, err := f.ListPullRequests(ctx, testRepo, forge.ListPullRequestsOptions{State: "all"})
	require.NoError(t, err)
	assert.Equal(t, []int{30, 29, 28, 27, 26}, numbers(all), "every page, #29 once, no null")
	assert.Equal(t, 4, api.count(route), "stops when the total is reached")
	q := api.last(route).Query
	for _, want := range []string{"state=all", "sort=recentupdate", "limit=50", "page=4"} {
		assert.Contains(t, q, want)
	}
	assert.Equal(t, forge.PullRequest{
		Number: 29, Title: "Fix crash", Body: "Fixes #12", State: "merged", Merged: true, Author: "ana",
		Head: "fix-12", HeadSHA: "h29", Fork: true, Base: "main", BaseSHA: "mb29", MergeCommitSHA: "m29",
		HTMLURL:   "https://code.example.com/acme/widgets/pulls/29",
		CreatedAt: time.Date(2026, 11, 2, 8, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC),
		MergedAt: time.Date(2026, 11, 3, 9, 0, 0, 0, time.UTC),
	}, all[1], "BaseSHA is merge_base: base.sha is the base branch now")
	assert.Equal(t, "mb30", all[0].BaseSHA)
	assert.Empty(t, all[0].MergeCommitSHA)
	assert.True(t, all[3].Draft)

	for state, want := range map[string][]int{"open": {30, 27}, "closed": {28}, "merged": {29, 26}} {
		got, err := f.ListPullRequests(ctx, testRepo, forge.ListPullRequestsOptions{State: state})
		require.NoError(t, err, state)
		assert.Equal(t, want, numbers(got), state)
		for _, pr := range got {
			assert.Equal(t, state == "merged", pr.Merged, "#%d", pr.Number)
			assert.Equal(t, state, pr.State, "#%d", pr.Number)
		}
		wantQuery := "state=closed"
		if state == "open" {
			wantQuery = "state=open"
		}
		assert.Contains(t, api.last(route).Query, wantQuery, state)
	}

	before := api.count(route)
	since, err := f.ListPullRequests(ctx, testRepo, forge.ListPullRequestsOptions{
		State: "all", Since: time.Date(2026, 11, 2, 1, 0, 0, 0, time.FixedZone("CET", 3600)),
	})
	require.NoError(t, err)
	assert.Equal(t, []int{30, 29, 28}, numbers(since))
	assert.Equal(t, before+3, api.count(route), "the pages stop at the first pull request updated before since")
	assert.NotContains(t, api.last(route).Query, "since", "the forge's list has no since filter")

	before = api.count(route)
	limited, err := f.ListPullRequests(ctx, testRepo, forge.ListPullRequestsOptions{State: "all", Limit: 2})
	require.NoError(t, err)
	assert.Equal(t, []int{30, 29}, numbers(limited))
	assert.Equal(t, before+1, api.count(route), "stops once the limit is reached")

	_, err = f.ListPullRequests(ctx, testRepo, forge.ListPullRequestsOptions{State: "draft"})
	require.ErrorContains(t, err, "not open, closed, merged or all")
}

// The pull request object of a real Forgejo 17.0.2 delivery is the one the
// API returns (convert.ToAPIPullRequest). After a merge its base.sha is the
// merge commit, the base branch's new head; merge_base is the commit the
// change started from.
func TestPullRequestFromARealMerge(t *testing.T) {
	t.Parallel()
	var delivery struct {
		PullRequest apiPR `json:"pull_request"`
	}
	require.NoError(t, json.Unmarshal(raw(t, "pull_request.closed.merged.json"), &delivery))
	assert.Equal(t, &forge.PullRequest{
		Number: 1, Title: "Fix crash on start", Body: "Fixes #12.", State: "merged", Merged: true, Author: "kojo-bot",
		Head: "kojo/fix-crash-0a1b2c3d", HeadSHA: "8e49ea04122649367dff920558f122c811678af9", HeadRepo: "alice/widgets",
		Base: "main", BaseSHA: "068b19dc2ff0e108db62d9f01dfb76f1e5e3a748",
		MergeCommitSHA: "1bf534f58d4d9570c4daec22f82cb2335997ccd5",
		HTMLURL:        "https://code.example.com/alice/widgets/pulls/1",
		CreatedAt:      time.Date(2026, 12, 2, 17, 4, 45, 0, time.UTC),
		UpdatedAt:      time.Date(2026, 12, 2, 17, 4, 51, 0, time.UTC),
		MergedAt:       time.Date(2026, 12, 2, 17, 4, 51, 0, time.UTC),
	}, delivery.PullRequest.pr())
}

func TestGetFile(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	const route = "GET " + repoBase + "/raw/.factory/skills/fix%20it.yaml"
	api.handle(route, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("name: fix\n")) })

	got, err := f.GetFile(t.Context(), testRepo, "kojo/fix-12", "/.factory/skills/fix it.yaml")
	require.NoError(t, err)
	assert.Equal(t, "name: fix\n", string(got))
	assert.Equal(t, "ref=kojo%2Ffix-12", api.last(route).Query)

	_, err = f.GetFile(t.Context(), testRepo, "", ".factory/skills/fix it.yaml")
	require.NoError(t, err)
	assert.Empty(t, api.last(route).Query, "no ref: the default branch")

	for _, missing := range []string{"nope.txt", ""} {
		_, err = f.GetFile(t.Context(), testRepo, "main", missing)
		require.ErrorIs(t, err, forge.ErrNotFound, missing)
	}
}

func TestListFiles(t *testing.T) {
	t.Parallel()
	sha := strings.Repeat("a", 40)
	api, f := newFake(t)
	api.json("GET "+repoBase, 200, obj{"full_name": "acme/widgets", "default_branch": "main"})
	api.json("GET "+repoBase+"/branches/main", 200, obj{"commit": obj{"id": sha}})
	api.json("GET "+repoBase+"/branches/kojo/fix-12", 200, obj{"commit": obj{"id": sha}})
	// The tree comes in two pages.
	api.handle("GET "+repoBase+"/git/trees/"+sha, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		assert.Equal(t, "true", q.Get("recursive"))
		if q.Get("page") == "2" {
			reply(w, 200, obj{"truncated": false, "tree": []obj{
				{"path": ".factory/kojo.yaml", "type": "blob"},
				{"path": ".factory-old/x.yaml", "type": "blob"},
			}})
			return
		}
		reply(w, 200, obj{"truncated": true, "tree": []obj{
			{"path": "README.md", "type": "blob"},
			{"path": ".factory", "type": "tree"},
			{"path": ".factory/skills/fix.yaml", "type": "blob"},
			{"path": "vendor/lib", "type": "commit"},
		}})
	})
	api.json("GET "+repoBase+"/git/trees/v1.0.0", 200, obj{"tree": []obj{{"path": "README.md", "type": "blob"}}})

	got, err := f.ListFiles(t.Context(), testRepo, "kojo/fix-12", "/.factory/")
	require.NoError(t, err)
	assert.Equal(t, []string{".factory/kojo.yaml", ".factory/skills/fix.yaml"}, got)

	got, err = f.ListFiles(t.Context(), testRepo, "", "")
	require.NoError(t, err, "no ref: the default branch")
	assert.Equal(t, []string{".factory-old/x.yaml", ".factory/kojo.yaml", ".factory/skills/fix.yaml", "README.md"}, got)

	before := len(api.seen())
	got, err = f.ListFiles(t.Context(), testRepo, sha, "missing/dir")
	require.NoError(t, err)
	assert.Empty(t, got)
	assert.Equal(t, before+2, len(api.seen()), "a full SHA needs no lookup: just the two tree pages")

	got, err = f.ListFiles(t.Context(), testRepo, "v1.0.0", "")
	require.NoError(t, err, "a tag is not a branch and is used as it is")
	assert.Equal(t, []string{"README.md"}, got)

	_, err = f.ListFiles(t.Context(), testRepo, "no-such-ref", ".factory")
	require.ErrorIs(t, err, forge.ErrNotFound)
}

func TestPermission(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	for user, permission := range map[string]string{"owner": "owner", "admin": "admin", "dev": "write", "reader": "read", "stranger": "none"} {
		api.json("GET "+repoBase+"/collaborators/"+user+"/permission", 200, obj{"permission": permission, "role_name": permission})
	}
	want := map[string]forge.Permission{
		"owner": forge.PermissionAdmin, "admin": forge.PermissionAdmin, "dev": forge.PermissionWrite,
		"reader": forge.PermissionRead, "stranger": forge.PermissionNone, "ghost": forge.PermissionNone, "": forge.PermissionNone,
	}
	for user, perm := range want {
		got, err := f.Permission(t.Context(), testRepo, user)
		require.NoError(t, err, user)
		assert.Equal(t, perm, got, user)
	}

	// The bot is not an administrator of the repository.
	api.json("GET "+repoBase+"/collaborators/dev/permission", 403, obj{"message": "Only admins can query all permissions"})
	_, err := f.Permission(t.Context(), testRepo, "dev")
	require.ErrorIs(t, err, forge.ErrUnauthorized)
}

func TestBranchProtection(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.json("GET "+repoBase, 200, obj{"full_name": "acme/widgets"})
	api.json("GET "+repoBase+"/branches/main", 200, obj{
		"name": "main", "protected": true, "required_approvals": 2,
		"enable_status_check": true, "status_check_contexts": []string{"ci/test", "ci/lint"},
	})
	api.json("GET "+repoBase+"/branches/release/1.x", 200, obj{
		"name": "release/1.x", "protected": true, "required_approvals": 1,
		"enable_status_check": false, "status_check_contexts": []string{"stale"},
	})
	api.json("GET "+repoBase+"/branches/dev", 200, obj{"name": "dev", "protected": false, "required_approvals": 0})

	tests := map[string]*forge.Protection{
		"main":        {Protected: true, RequiredChecks: []string{"ci/test", "ci/lint"}, RequiredReviews: 2},
		"release/1.x": {Protected: true, RequiredReviews: 1},
		"dev":         {},
		"no-such":     {},
	}
	for branch, want := range tests {
		got, err := f.BranchProtection(t.Context(), testRepo, branch)
		require.NoError(t, err, branch)
		assert.Equal(t, want, got, branch)
	}

	_, err := f.BranchProtection(t.Context(), forge.Repo{Forge: Name, Path: "acme/nope"}, "main")
	require.ErrorIs(t, err, forge.ErrNotFound, "a missing repository is an error, not 'unprotected'")

	api.json("GET "+repoBase+"/branches/main", 500, obj{"message": "boom"})
	_, err = f.BranchProtection(t.Context(), testRepo, "main")
	require.ErrorContains(t, err, "boom")
}

func TestChecksStatus(t *testing.T) {
	t.Parallel()
	tests := []struct {
		state string
		count int
		want  forge.ChecksState
	}{
		{"", 0, forge.ChecksNone},
		{"pending", 0, forge.ChecksNone},
		{"success", 2, forge.ChecksSuccess},
		{"warning", 1, forge.ChecksSuccess},
		{"pending", 1, forge.ChecksPending},
		{"failure", 3, forge.ChecksFailure},
		{"error", 1, forge.ChecksFailure},
		{"", 1, forge.ChecksNone},
	}
	for _, tt := range tests {
		api, f := newFake(t)
		api.json("GET "+repoBase+"/commits/abc123/status", 200, obj{
			"state": tt.state, "total_count": tt.count, "statuses": make([]obj, tt.count),
		})
		got, err := f.ChecksStatus(t.Context(), testRepo, "abc123")
		require.NoError(t, err)
		assert.Equal(t, tt.want, got, "%s/%d", tt.state, tt.count)
	}

	_, f := newFake(t)
	_, err := f.ChecksStatus(t.Context(), testRepo, "nope")
	require.ErrorIs(t, err, forge.ErrNotFound)
}

func TestCloneCredentials(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	creds, err := f.CloneCredentials(t.Context(), testRepo)
	require.NoError(t, err)
	assert.Equal(t, []sandbox.HostCredential{{
		Name: "forgejo", Host: api.srv.Listener.Addr().String(), Header: "Authorization",
		Value:       "Basic " + base64.StdEncoding.EncodeToString([]byte("kojo:"+testToken)),
		Placeholder: sandbox.Placeholder("forgejo"),
		ReadOnly:    true,
		GitFetch:    true,
	}}, creds)
	assert.True(t, creds[0].Expires.IsZero(), "the token does not expire")
	assert.Empty(t, api.seen(), "nothing to ask the forge")

	_, err = f.CloneCredentials(t.Context(), forge.Repo{Forge: Name, Path: "nope"})
	require.ErrorContains(t, err, "not owner/name")
}

func TestCheck(t *testing.T) {
	t.Parallel()
	t.Run("everything in place", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json("GET /version", 200, obj{"version": "11.0.3+gitea-1.22.0"})
		require.NoError(t, f.Check(t.Context()))
	})

	t.Run("every gap is reported", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		f.secret = nil
		api.json("GET /version", 200, obj{"version": "11.0.3"})
		api.json("GET /user", 401, obj{"message": "invalid token"})
		err := f.Check(t.Context())
		require.ErrorIs(t, err, forge.ErrUnauthorized)
		assert.ErrorContains(t, err, "cannot authenticate at "+api.srv.URL)
		assert.ErrorContains(t, err, "webhook_secret is empty")
	})

	t.Run("not a Forgejo API", func(t *testing.T) {
		t.Parallel()
		_, f := newFake(t)
		err := f.Check(t.Context())
		require.ErrorContains(t, err, "cannot reach")
	})

	t.Run("unreachable", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.srv.Close()
		err := f.Check(t.Context())
		require.ErrorContains(t, err, "cannot reach")
		assert.NotErrorIs(t, err, forge.ErrUnauthorized)
	})
}

func TestPullRequestHeadRepoAndFork(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	base := obj{"ref": "main", "repo": obj{"full_name": "acme/widgets"}}
	head := func(repo any) obj { return obj{"ref": "feature", "sha": "h1", "repo": repo} }
	api.json("GET "+repoBase+"/pulls/1", 200, obj{"number": 1, "state": "open", "head": head(obj{"full_name": "acme/widgets"}), "base": base})
	api.json("GET "+repoBase+"/pulls/2", 200, obj{"number": 2, "state": "open", "head": head(obj{"full_name": "ana/widgets"}), "base": base})
	// The head of a fork that was deleted has "repo": null.
	api.json("GET "+repoBase+"/pulls/3", 200, obj{"number": 3, "state": "open", "head": head(nil), "base": base})
	api.json("GET "+repoBase+"/pulls/4", 200, obj{"number": 4, "state": "open", "head": head(obj{"full_name": "Acme/Widgets"}), "base": base})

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

// TestLabelAddedBy reads the issue timeline as Forgejo 17.0.2 writes it,
// checked against its swagger (TimelineComment: type, body, user, label; the
// timeline takes page and limit) and its source: newIssueLabel creates a
// CommentTypeLabel comment with Content "1", deleteIssueLabel one with no
// Content (models/issues/issue_label.go), and ToTimelineComment gives
// Type: "label", Body: Content and User: the doer
// (services/convert/issue_comment.go).
func TestLabelAddedBy(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	label := func(name, by string, added bool) obj {
		body := ""
		if added {
			body = "1"
		}
		return obj{"type": "label", "body": body, "user": obj{"login": by}, "label": obj{"name": name, "color": "ededed"}}
	}
	timeline := func(pages ...[]obj) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			page := 1
			if p := r.URL.Query().Get("page"); p != "" {
				_, _ = fmt.Sscan(p, &page)
			}
			if page > len(pages) {
				reply(w, 200, []obj{})
				return
			}
			reply(w, 200, pages[page-1])
		}
	}
	api.handle("GET "+repoBase+"/issues/7/timeline", timeline(
		[]obj{
			label("kojo:commit", "ana", true),
			{"type": "comment", "body": "please fix", "user": obj{"login": "ana"}},
			label("kojo:commit", "bob", false),
		},
		[]obj{label("KOJO:Commit", "carol", true), label("bug", "dan", true)},
	))
	api.handle("GET "+repoBase+"/issues/8/timeline", timeline(
		[]obj{label("kojo:commit", "ana", true)},
		[]obj{label("kojo:commit", "bob", false)},
	))
	api.handle("GET "+repoBase+"/issues/9/timeline", timeline([]obj{label("bug", "dan", true)}))

	by, err := f.LabelAddedBy(t.Context(), testRepo, 7, "kojo:commit")
	require.NoError(t, err)
	assert.Equal(t, "carol", by, "the latest addition, on the second page, compared without case")
	by, err = f.LabelAddedBy(t.Context(), testRepo, 8, "kojo:commit")
	require.NoError(t, err)
	assert.Empty(t, by, "removed since")
	by, err = f.LabelAddedBy(t.Context(), testRepo, 9, "kojo:commit")
	require.NoError(t, err)
	assert.Empty(t, by, "never added")
}
