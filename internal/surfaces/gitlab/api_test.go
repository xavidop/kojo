package gitlab

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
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
		cfg      config.GitLab
		wantAPI  string
		wantHost string
		wantErr  string
	}{
		{"gitlab.com by default", config.GitLab{Token: "t"}, "https://gitlab.com/api/v4", "gitlab.com", ""},
		{"self-managed", config.GitLab{Token: "t", BaseURL: "https://git.example.com:8443/"}, "https://git.example.com:8443/api/v4", "git.example.com:8443", ""},
		{"relative root", config.GitLab{Token: "t", BaseURL: "https://example.com/gitlab"}, "https://example.com/gitlab/api/v4", "example.com", ""},
		{"API root given", config.GitLab{Token: "t", BaseURL: "https://git.example.com/api/v4/"}, "https://git.example.com/api/v4", "git.example.com", ""},
		{"no token", config.GitLab{BaseURL: "https://gitlab.com"}, "", "", "token is required"},
		{"bad base URL", config.GitLab{Token: "t", BaseURL: "gitlab.example.com"}, "", "", "not an http(s) URL"},
	}
	for _, tt := range tests {
		f, err := New(tt.cfg)
		if tt.wantErr != "" {
			require.ErrorContains(t, err, tt.wantErr, tt.name)
			continue
		}
		require.NoError(t, err, tt.name)
		assert.Equal(t, "gitlab", f.Name())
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
		{"404", 404, `{"message":"404 Project Not Found"}`, true, false, "404 Project Not Found"},
		{"401", 401, `{"message":"401 Unauthorized"}`, false, true, "401 Unauthorized"},
		{"403", 403, `{"message":"403 Forbidden"}`, false, true, "403 Forbidden"},
		{"403 insufficient scope", 403, `{"error":"insufficient_scope","error_description":"The request requires higher privileges than provided by the access token.","scope":"api"}`, false, true, "insufficient_scope: The request requires higher privileges"},
		{"400 field errors", 400, `{"message":{"title":["can't be blank"]}}`, false, false, `{"title":["can't be blank"]}`},
		{"400 error key", 400, `{"error":"branch is missing"}`, false, false, "branch is missing"},
		{"429", 429, `{"message":"429 Too Many Requests"}`, false, false, "Too Many Requests"},
		{"500 not JSON", 500, "<html>oops</html>", false, false, "500: <html>oops</html>"},
		{"502 empty", 502, "", false, false, "502: Bad Gateway"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			api, f := newFake(t)
			api.handle("GET "+proj+"/merge_requests/1", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			})
			_, err := f.GetPR(t.Context(), testRepo, 1)
			require.Error(t, err)
			assert.Equal(t, tt.notFound, errors.Is(err, forge.ErrNotFound), "ErrNotFound")
			assert.Equal(t, tt.unauthorized, errors.Is(err, forge.ErrUnauthorized), "ErrUnauthorized")
			assert.ErrorContains(t, err, tt.contains)
			assert.ErrorContains(t, err, "gitlab: GET "+proj+"/merge_requests/1")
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

	t.Run("bad project path", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		for _, p := range []string{"", "/acme/widgets", "acme/widgets/", "acme//widgets"} {
			_, err := f.GetRepo(t.Context(), forge.Repo{Forge: Name, Path: p})
			require.ErrorContains(t, err, "not a project path", p)
		}
		assert.Empty(t, api.seen())
	})
}

func TestResponseLargerThanTheBoundIsAnError(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.handle("GET "+proj+"/repository/files/big.bin/raw", func(w http.ResponseWriter, _ *http.Request) {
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
	api.json("GET "+proj, 200, obj{
		"id": 42, "path_with_namespace": "acme/tools/widgets", "default_branch": "release/1.x", "visibility": "internal",
		"http_url_to_repo": "https://gitlab.com/acme/tools/widgets.git", "web_url": "https://gitlab.com/acme/tools/widgets",
	})
	api.json("GET "+proj+"/repository/branches/release%2F1.x", 200, obj{"name": "release/1.x", "commit": obj{"id": "abc123"}})

	got, err := f.GetRepo(t.Context(), testRepo)
	require.NoError(t, err)
	assert.Equal(t, &forge.RepoInfo{
		Repo: testRepo, DefaultBranch: "release/1.x", HeadSHA: "abc123", Private: true,
		CloneURL: "https://gitlab.com/acme/tools/widgets.git", HTMLURL: "https://gitlab.com/acme/tools/widgets",
	}, got)

	// A project without commits has no default branch.
	api.json("GET "+proj, 200, obj{"path_with_namespace": "acme/tools/widgets", "default_branch": nil, "visibility": "public"})
	got, err = f.GetRepo(t.Context(), testRepo)
	require.NoError(t, err)
	assert.Empty(t, got.HeadSHA)
	assert.False(t, got.Private)

	_, err = f.GetRepo(t.Context(), forge.Repo{Forge: Name, Path: "acme/nope"})
	require.ErrorIs(t, err, forge.ErrNotFound)
}

func TestListRepos_Paginated(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.handle("GET /projects", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		assert.Equal(t, "true", q.Get("membership"))
		assert.Equal(t, "false", q.Get("archived"))
		assert.Equal(t, "100", q.Get("per_page"))
		switch q.Get("page") {
		case "", "1":
			w.Header().Set("X-Next-Page", "2")
			reply(w, 200, []obj{{"path_with_namespace": "acme/a", "default_branch": "main", "visibility": "private"}})
		case "2":
			w.Header().Set("X-Next-Page", "3")
			reply(w, 200, []obj{{"path_with_namespace": "acme/b", "default_branch": "trunk", "visibility": "public"}})
		default:
			w.Header().Set("X-Next-Page", "")
			reply(w, 200, []obj{{"path_with_namespace": "acme/sub/c"}})
		}
	})
	repos, err := f.ListRepos(t.Context())
	require.NoError(t, err)
	require.Len(t, repos, 3)
	assert.Equal(t, forge.RepoInfo{Repo: forge.Repo{Forge: Name, Path: "acme/a"}, DefaultBranch: "main", Private: true}, repos[0])
	assert.Equal(t, "trunk", repos[1].DefaultBranch)
	assert.False(t, repos[1].Private)
	assert.Equal(t, "acme/sub/c", repos[2].Repo.Path)
	assert.Equal(t, 3, api.count("GET /projects"))
}

func TestPaginationStopsAtMaxPages(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.handle("GET /projects", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Next-Page", "2")
		reply(w, 200, []obj{{"path_with_namespace": "acme/a"}})
	})
	repos, err := f.ListRepos(t.Context())
	require.NoError(t, err)
	assert.Len(t, repos, maxPages)
}

func issueJSON(iid int) obj {
	return obj{
		"iid": iid, "title": "Crash", "description": "It crashes.", "state": "opened", "author": obj{"username": "alice"},
		"labels": []string{"bug", "kojo"}, "web_url": fmt.Sprintf("https://gitlab.com/acme/tools/widgets/-/issues/%d", iid),
		"created_at": "2026-11-01T10:00:00.000Z", "updated_at": "2026-11-02T10:00:00.000+01:00",
	}
}

func mrJSON(iid int, state string, draft bool) obj {
	return obj{
		"iid": iid, "title": "Fix crash", "description": "Fixes #12", "state": state, "draft": draft,
		"author": obj{"username": testBot}, "source_branch": "kojo/fix-12", "target_branch": "main", "sha": "abc123", "source_project_id": 42, "target_project_id": 42,
		"web_url": fmt.Sprintf("https://gitlab.com/acme/tools/widgets/-/merge_requests/%d", iid), "labels": []string{},
	}
}

func TestIssueOrMergeRequestNumber(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.json("GET "+proj+"/issues/12", 200, issueJSON(12))                     // only an issue
	api.json("GET "+proj+"/merge_requests/7", 200, mrJSON(7, "merged", false)) // only a merge request
	api.json("GET "+proj+"/issues/5", 200, issueJSON(5))                       // both
	api.json("GET "+proj+"/merge_requests/5", 200, mrJSON(5, "opened", true))
	ctx := t.Context()

	issue, err := f.GetIssue(ctx, testRepo, 12)
	require.NoError(t, err)
	assert.Equal(t, &forge.Issue{
		Number: 12, Title: "Crash", Body: "It crashes.", State: "open", Author: "alice", Labels: []string{"bug", "kojo"},
		HTMLURL:   "https://gitlab.com/acme/tools/widgets/-/issues/12",
		CreatedAt: time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC), UpdatedAt: issue.UpdatedAt,
	}, issue)
	assert.True(t, issue.UpdatedAt.Equal(time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)))

	mr, err := f.GetIssue(ctx, testRepo, 7)
	require.NoError(t, err)
	assert.True(t, mr.IsPR)
	assert.Equal(t, "closed", mr.State, "the issue side of a merged merge request is closed")
	assert.Equal(t, "Fix crash", mr.Title)

	_, err = f.GetIssue(ctx, testRepo, 5)
	require.ErrorIs(t, err, ErrAmbiguousNumber)
	assert.ErrorContains(t, err, "issue #5 and merge request !5")
	_, err = f.ListComments(ctx, testRepo, 5)
	require.ErrorIs(t, err, ErrAmbiguousNumber)
	_, err = f.Comment(ctx, testRepo, 5, "hello")
	require.ErrorIs(t, err, ErrAmbiguousNumber, "never a comment on a guessed thread")
	assert.Equal(t, 0, api.count("POST "+proj+"/issues/5/notes"))
	assert.Equal(t, 0, api.count("POST "+proj+"/merge_requests/5/notes"))

	// With a hint there is nothing to guess, and one request less.
	asIssue, err := f.GetIssue(forge.WithPullRequest(ctx, false), testRepo, 5)
	require.NoError(t, err)
	assert.False(t, asIssue.IsPR)
	before := api.count("GET " + proj + "/issues/5")
	asMR, err := f.GetIssue(forge.WithPullRequest(ctx, true), testRepo, 5)
	require.NoError(t, err)
	assert.True(t, asMR.IsPR)
	assert.Equal(t, before, api.count("GET "+proj+"/issues/5"))

	_, err = f.GetIssue(ctx, testRepo, 99)
	require.ErrorIs(t, err, forge.ErrNotFound)
	_, err = f.GetIssue(forge.WithPullRequest(ctx, false), testRepo, 7)
	require.ErrorIs(t, err, forge.ErrNotFound, "marked as an issue, !7 is not looked for")
	_, err = f.GetIssue(forge.WithPullRequest(ctx, true), testRepo, 12)
	require.ErrorIs(t, err, forge.ErrNotFound, "marked as a merge request, #12 is not looked for")

	// An error other than "not found" is not read as "does not exist".
	api.json("GET "+proj+"/merge_requests/12", 500, obj{"message": "boom"})
	_, err = f.GetIssue(ctx, testRepo, 12)
	require.ErrorContains(t, err, "boom")
}

func TestComments(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.json("GET "+proj+"/issues/5", 200, issueJSON(5))
	api.json("GET "+proj+"/merge_requests/5", 200, mrJSON(5, "opened", true))
	api.handle("GET "+proj+"/merge_requests/5/notes", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "asc", r.URL.Query().Get("sort"))
		if r.URL.Query().Get("page") == "2" {
			reply(w, 200, []obj{{"id": 3, "body": "three", "author": obj{"username": testBot}}})
			return
		}
		w.Header().Set("X-Next-Page", "2")
		reply(w, 200, []obj{
			{"id": 1, "body": "one", "author": obj{"username": "alice"}, "created_at": "2026-11-01T10:00:00Z"},
			{"id": 2, "body": "added 1 commit", "author": obj{"username": "alice"}, "system": true},
		})
	})
	api.json("POST "+proj+"/merge_requests/5/notes", 201, obj{"id": 4, "body": "Done.", "author": obj{"username": testBot}})
	api.json("POST "+proj+"/issues/5/notes", 201, obj{"id": 5, "body": "On it.", "author": obj{"username": testBot}})
	mrCtx := forge.WithPullRequest(t.Context(), true)

	comments, err := f.ListComments(mrCtx, testRepo, 5)
	require.NoError(t, err)
	require.Len(t, comments, 2, "system notes are left out")
	assert.Equal(t, forge.Comment{
		ID: "1", Author: "alice", Body: "one", CreatedAt: time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC),
		HTMLURL: "https://gitlab.com/acme/tools/widgets/-/merge_requests/5#note_1",
	}, comments[0])
	assert.Equal(t, "three", comments[1].Body)

	c, err := f.Comment(mrCtx, testRepo, 5, "Done.")
	require.NoError(t, err)
	assert.Equal(t, "4", c.ID)
	assert.Equal(t, testBot, c.Author)
	assert.Equal(t, "https://gitlab.com/acme/tools/widgets/-/merge_requests/5#note_4", c.HTMLURL)
	assert.Equal(t, map[string]any{"body": "Done."}, bodyOf(t, api.last("POST "+proj+"/merge_requests/5/notes")))

	c, err = f.Comment(forge.WithPullRequest(t.Context(), false), testRepo, 5, "On it.")
	require.NoError(t, err)
	assert.Equal(t, "https://gitlab.com/acme/tools/widgets/-/issues/5#note_5", c.HTMLURL)

	_, err = f.Comment(mrCtx, testRepo, 99, "x")
	require.ErrorIs(t, err, forge.ErrNotFound)
}

func TestListIssues(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.handle("GET "+proj+"/issues", func(w http.ResponseWriter, r *http.Request) {
		page := 1
		_, _ = fmt.Sscan(r.URL.Query().Get("page"), &page)
		if page < 3 {
			w.Header().Set("X-Next-Page", fmt.Sprint(page+1))
		}
		reply(w, 200, []obj{issueJSON(page * 10), issueJSON(page*10 + 1)})
	})

	all, err := f.ListIssues(t.Context(), testRepo, forge.ListIssuesOptions{
		State: "all", Labels: []string{"bug", "kojo"}, Since: time.Date(2026, 11, 1, 12, 0, 0, 0, time.FixedZone("CET", 3600)),
	})
	require.NoError(t, err)
	assert.Len(t, all, 6)
	assert.Equal(t, 30, all[4].Number)
	q := api.last("GET " + proj + "/issues").Query
	assert.Contains(t, q, "state=all")
	assert.Contains(t, q, "labels=bug%2Ckojo")
	assert.Contains(t, q, "updated_after=2026-11-01T11%3A00%3A00Z")
	assert.Contains(t, q, "page=3")

	limited, err := f.ListIssues(t.Context(), testRepo, forge.ListIssuesOptions{Limit: 3})
	require.NoError(t, err)
	assert.Len(t, limited, 3)
	assert.Equal(t, 5, api.count("GET "+proj+"/issues"), "stops once the limit is reached")
	assert.Contains(t, api.last("GET "+proj+"/issues").Query, "state=opened", "open is the default, and GitLab calls it opened")

	_, err = f.ListIssues(t.Context(), testRepo, forge.ListIssuesOptions{State: "closed"})
	require.NoError(t, err)
	assert.Contains(t, api.last("GET "+proj+"/issues").Query, "state=closed")

	_, err = f.ListIssues(t.Context(), testRepo, forge.ListIssuesOptions{State: "merged"})
	require.ErrorContains(t, err, "not open, closed or all")
}

func TestGetPR(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.json("GET "+proj+"/merge_requests/7", 200, mrJSON(7, "opened", true))
	api.json("GET "+proj+"/merge_requests/8", 200, mrJSON(8, "merged", false))
	api.json("GET "+proj+"/merge_requests/9", 200, obj{"iid": 9, "state": "locked", "work_in_progress": true})

	pr, err := f.GetPR(t.Context(), testRepo, 7)
	require.NoError(t, err)
	assert.Equal(t, &forge.PullRequest{
		Number: 7, Title: "Fix crash", Body: "Fixes #12", State: "open", Draft: true, Author: testBot,
		Head: "kojo/fix-12", HeadSHA: "abc123", HeadRepo: "acme/tools/widgets", Base: "main",
		HTMLURL: "https://gitlab.com/acme/tools/widgets/-/merge_requests/7",
	}, pr)

	pr, err = f.GetPR(t.Context(), testRepo, 8)
	require.NoError(t, err)
	assert.Equal(t, "merged", pr.State)
	assert.False(t, pr.Draft)

	pr, err = f.GetPR(t.Context(), testRepo, 9)
	require.NoError(t, err)
	assert.Equal(t, "open", pr.State, "locked: being merged right now")
	assert.True(t, pr.Draft, "work_in_progress is the old name of draft")

	_, err = f.GetPR(t.Context(), testRepo, 99)
	require.ErrorIs(t, err, forge.ErrNotFound)
}

func TestListPullRequests(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	merged := mrJSON(21, "merged", false)
	merged["merge_commit_sha"], merged["squash_commit_sha"], merged["merged_at"] = "m21", "s21", "2026-11-03T09:00:00Z"
	merged["created_at"], merged["updated_at"] = "2026-11-02T08:00:00Z", "2026-11-03T10:00:00Z"
	squashed := mrJSON(20, "merged", false) // squashed and fast-forwarded: no merge commit
	squashed["squash_commit_sha"] = "s20"
	forwarded := mrJSON(19, "merged", false) // fast-forwarded: neither
	forwarded["sha"] = "h19"
	// Three pages, most recently updated first; #21 shows up again on page
	// 2, as it does when it is updated in between.
	pages := [][]obj{
		{mrJSON(22, "opened", true), merged},
		{merged, squashed, forwarded},
		{mrJSON(18, "closed", false)},
	}
	route := "GET " + proj + "/merge_requests"
	api.handle(route, func(w http.ResponseWriter, r *http.Request) {
		page := 1
		_, _ = fmt.Sscan(r.URL.Query().Get("page"), &page)
		if page < len(pages) {
			w.Header().Set("X-Next-Page", fmt.Sprint(page+1))
		}
		reply(w, 200, pages[page-1])
	})
	for _, n := range []int{22, 21, 20, 19, 18} {
		one := mrJSON(n, "opened", false)
		one["diff_refs"] = obj{"base_sha": fmt.Sprintf("b%d", n), "head_sha": "abc123", "start_sha": "s"}
		api.json(fmt.Sprintf("GET %s/merge_requests/%d", proj, n), 200, one)
	}
	numbers := func(prs []forge.PullRequest) []int {
		out := make([]int, 0, len(prs))
		for _, pr := range prs {
			out = append(out, pr.Number)
		}
		return out
	}
	ctx := t.Context()

	all, err := f.ListPullRequests(ctx, testRepo, forge.ListPullRequestsOptions{
		State: "all", Since: time.Date(2026, 11, 1, 12, 0, 0, 0, time.FixedZone("CET", 3600)),
	})
	require.NoError(t, err)
	assert.Equal(t, []int{22, 21, 20, 19, 18}, numbers(all), "every page, #21 once")
	assert.Equal(t, 3, api.count(route))
	q := api.last(route).Query
	for _, want := range []string{"state=all", "order_by=updated_at", "sort=desc", "per_page=100", "updated_after=2026-11-01T11%3A00%3A00Z", "page=3"} {
		assert.Contains(t, q, want)
	}
	assert.Equal(t, forge.PullRequest{
		Number: 21, Title: "Fix crash", Body: "Fixes #12", State: "merged", Merged: true, Author: testBot,
		Head: "kojo/fix-12", HeadSHA: "abc123", HeadRepo: "acme/tools/widgets", Base: "main", MergeCommitSHA: "m21",
		HTMLURL:   "https://gitlab.com/acme/tools/widgets/-/merge_requests/21",
		CreatedAt: time.Date(2026, 11, 2, 8, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC),
		MergedAt: time.Date(2026, 11, 3, 9, 0, 0, 0, time.UTC),
	}, all[1], "the list has no diff_refs: no BaseSHA without WithBaseSHA")
	assert.Equal(t, "s20", all[2].MergeCommitSHA, "squashed: the squash commit")
	assert.Equal(t, "h19", all[3].MergeCommitSHA, "fast-forwarded: the head")
	for _, pr := range []forge.PullRequest{all[0], all[4]} {
		assert.False(t, pr.Merged, "#%d", pr.Number)
		assert.Empty(t, pr.MergeCommitSHA, "#%d", pr.Number)
		assert.True(t, pr.MergedAt.IsZero(), "#%d", pr.Number)
	}
	assert.Equal(t, "open", all[0].State)
	assert.True(t, all[0].Draft)
	assert.Equal(t, "closed", all[4].State)
	assert.Zero(t, api.count("GET "+proj+"/merge_requests/21"), "no merge request is read on its own")

	for state, want := range map[string]string{"": "opened", "open": "opened", "closed": "closed", "merged": "merged"} {
		_, err := f.ListPullRequests(ctx, testRepo, forge.ListPullRequestsOptions{State: state, Limit: 1})
		require.NoError(t, err, state)
		assert.Contains(t, api.last(route).Query, "state="+want, state)
		assert.NotContains(t, api.last(route).Query, "updated_after", state)
	}

	before := api.count(route)
	based, err := f.ListPullRequests(ctx, testRepo, forge.ListPullRequestsOptions{State: "all", Limit: 2, WithBaseSHA: true})
	require.NoError(t, err)
	assert.Equal(t, []int{22, 21}, numbers(based))
	assert.Equal(t, []string{"b22", "b21"}, []string{based[0].BaseSHA, based[1].BaseSHA}, "diff_refs.base_sha of each merge request")
	assert.Equal(t, before+1, api.count(route), "stops once the limit is reached")
	assert.Equal(t, 1, api.count("GET "+proj+"/merge_requests/21"))
	assert.Zero(t, api.count("GET "+proj+"/merge_requests/20"))

	pr, err := f.GetPR(ctx, testRepo, 20)
	require.NoError(t, err)
	assert.Equal(t, "b20", pr.BaseSHA, "one merge request has diff_refs")

	_, err = f.ListPullRequests(ctx, testRepo, forge.ListPullRequestsOptions{State: "locked"})
	require.ErrorContains(t, err, "not open, closed, merged or all")
}

func TestGetPRDiff(t *testing.T) {
	t.Parallel()
	const raw = "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-old\n+new\n"

	t.Run("raw diff", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.handle("GET "+proj+"/merge_requests/7/raw_diffs", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(raw))
		})
		diff, err := f.GetPRDiff(t.Context(), testRepo, 7)
		require.NoError(t, err)
		assert.Equal(t, raw, diff)
	})

	t.Run("older GitLab: built from the per-file diffs", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.handle("GET "+proj+"/merge_requests/7/diffs", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("page") == "2" {
				reply(w, 200, []obj{
					{"old_path": "gone.txt", "new_path": "gone.txt", "a_mode": "100644", "b_mode": "0", "deleted_file": true, "diff": "@@ -1 +0,0 @@\n-bye\n"},
					{"old_path": "old/name.go", "new_path": "new/name.go", "a_mode": "100644", "b_mode": "100644", "renamed_file": true, "diff": ""},
					{"old_path": "run.sh", "new_path": "run.sh", "a_mode": "100644", "b_mode": "100755", "diff": ""},
					{"old_path": "pre.go", "new_path": "pre.go", "a_mode": "100644", "b_mode": "100644", "diff": "--- a/pre.go\n+++ b/pre.go\n@@ -1 +1 @@\n-a\n+b"},
				})
				return
			}
			w.Header().Set("X-Next-Page", "2")
			reply(w, 200, []obj{
				{"old_path": "a.go", "new_path": "a.go", "a_mode": "100644", "b_mode": "100644", "diff": "@@ -1 +1 @@\n-old\n+new\n"},
				{"old_path": "b.go", "new_path": "b.go", "a_mode": "0", "b_mode": "100644", "new_file": true, "diff": "@@ -0,0 +1 @@\n+package b\n"},
			})
		})
		diff, err := f.GetPRDiff(t.Context(), testRepo, 7)
		require.NoError(t, err)
		assert.Equal(t, `diff --git a/a.go b/a.go
--- a/a.go
+++ b/a.go
@@ -1 +1 @@
-old
+new
diff --git a/b.go b/b.go
new file mode 100644
--- /dev/null
+++ b/b.go
@@ -0,0 +1 @@
+package b
diff --git a/gone.txt b/gone.txt
deleted file mode 100644
--- a/gone.txt
+++ /dev/null
@@ -1 +0,0 @@
-bye
diff --git a/old/name.go b/new/name.go
rename from old/name.go
rename to new/name.go
diff --git a/run.sh b/run.sh
old mode 100644
new mode 100755
diff --git a/pre.go b/pre.go
--- a/pre.go
+++ b/pre.go
@@ -1 +1 @@
-a
+b
`, diff)
	})

	t.Run("no such merge request", func(t *testing.T) {
		t.Parallel()
		_, f := newFake(t)
		_, err := f.GetPRDiff(t.Context(), testRepo, 99)
		require.ErrorIs(t, err, forge.ErrNotFound)
	})

	t.Run("an error is not a reason to fall back", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json("GET "+proj+"/merge_requests/7/raw_diffs", 403, obj{"message": "403 Forbidden"})
		_, err := f.GetPRDiff(t.Context(), testRepo, 7)
		require.ErrorIs(t, err, forge.ErrUnauthorized)
		assert.Equal(t, 0, api.count("GET "+proj+"/merge_requests/7/diffs"))
	})
}

func TestGetFile(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	const route = "GET " + proj + "/repository/files/.factory%2Fskills%2Ffix%20it.yaml/raw"
	api.handle(route, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "*/*", r.Header.Get("Accept"))
		_, _ = w.Write([]byte("name: fix\n"))
	})

	got, err := f.GetFile(t.Context(), testRepo, "kojo/fix-12", "/.factory/skills/fix it.yaml")
	require.NoError(t, err)
	assert.Equal(t, "name: fix\n", string(got))
	assert.Equal(t, "ref=kojo%2Ffix-12", api.last(route).Query)

	_, err = f.GetFile(t.Context(), testRepo, "", ".factory/skills/fix it.yaml")
	require.NoError(t, err)
	assert.Equal(t, "ref=HEAD", api.last(route).Query, "no ref: the default branch")

	for _, missing := range []string{"nope.txt", ""} {
		_, err = f.GetFile(t.Context(), testRepo, "main", missing)
		require.ErrorIs(t, err, forge.ErrNotFound, missing)
	}
}

func TestListFiles(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.handle("GET "+proj+"/repository/tree", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		assert.Equal(t, "true", q.Get("recursive"))
		switch {
		case q.Get("ref") == "gone":
			reply(w, 404, obj{"message": "404 Tree Not Found"})
		case q.Get("path") == "missing/dir":
			reply(w, 404, obj{"message": "404 Tree Not Found"})
		case q.Get("path") == ".factory" && q.Get("page") == "2":
			reply(w, 200, []obj{{"path": ".factory/kojo.yaml", "type": "blob"}})
		case q.Get("path") == ".factory":
			w.Header().Set("X-Next-Page", "2")
			reply(w, 200, []obj{
				{"path": ".factory/skills", "type": "tree"},
				{"path": ".factory/skills/fix.yaml", "type": "blob"},
				{"path": ".factory/vendored", "type": "commit"},
			})
		default:
			reply(w, 200, []obj{{"path": "README.md", "type": "blob"}, {"path": "docs", "type": "tree"}})
		}
	})
	api.json("GET "+proj+"/repository/commits/kojo%2Ffix-12", 200, obj{"id": "abc123"})
	api.json("GET "+proj+"/repository/commits/gone", 404, obj{"message": "404 Commit Not Found"})

	got, err := f.ListFiles(t.Context(), testRepo, "kojo/fix-12", "/.factory/")
	require.NoError(t, err)
	assert.Equal(t, []string{".factory/kojo.yaml", ".factory/skills/fix.yaml"}, got)

	got, err = f.ListFiles(t.Context(), testRepo, "", "")
	require.NoError(t, err)
	assert.Equal(t, []string{"README.md"}, got)
	q := api.last("GET " + proj + "/repository/tree").Query
	assert.Contains(t, q, "ref=HEAD")
	assert.NotContains(t, q, "path=")

	got, err = f.ListFiles(t.Context(), testRepo, "kojo/fix-12", "missing/dir")
	require.NoError(t, err, "a missing directory on an existing ref is an empty list")
	assert.Empty(t, got)

	_, err = f.ListFiles(t.Context(), testRepo, "gone", ".factory")
	require.ErrorIs(t, err, forge.ErrNotFound, "a missing ref is not an empty list")
	_, err = f.ListFiles(t.Context(), testRepo, "gone", "")
	require.ErrorIs(t, err, forge.ErrNotFound)

	_, err = f.ListFiles(t.Context(), forge.Repo{Forge: Name, Path: "acme/nope"}, "main", ".factory")
	require.ErrorIs(t, err, forge.ErrNotFound, "a missing project is not an empty list")
}

func TestPermission(t *testing.T) {
	t.Parallel()
	members := map[string][]obj{
		"owner":   {{"username": "owner", "state": "active", "access_level": 50}},
		"lead":    {{"username": "lead", "state": "active", "access_level": 40}},
		"dev":     {{"username": "developer", "access_level": 20}, {"username": "Dev", "state": "active", "access_level": 30}},
		"rep":     {{"username": "rep", "state": "active", "access_level": 20}},
		"planner": {{"username": "planner", "state": "active", "access_level": 15}},
		"guest":   {{"username": "guest", "state": "active", "access_level": 10}},
		"minimal": {{"username": "minimal", "state": "active", "access_level": 5}},
		"blocked": {{"username": "blocked", "state": "blocked", "access_level": 40}},
		"al":      {{"username": "alice", "state": "active", "access_level": 50}}, // matches the query, is someone else
	}
	want := map[string]forge.Permission{
		"owner": forge.PermissionAdmin, "lead": forge.PermissionMaintain, "dev": forge.PermissionWrite,
		"rep": forge.PermissionTriage, "planner": forge.PermissionTriage, "guest": forge.PermissionRead,
		"minimal": forge.PermissionNone, "blocked": forge.PermissionNone, "al": forge.PermissionNone,
		"stranger": forge.PermissionNone, "": forge.PermissionNone,
	}
	for _, visibility := range []string{"private", "internal", "public"} {
		t.Run(visibility, func(t *testing.T) {
			t.Parallel()
			api, f := newFake(t)
			api.handle("GET "+proj+"/members/all", func(w http.ResponseWriter, r *http.Request) {
				reply(w, 200, members[r.URL.Query().Get("query")])
			})
			api.json("GET "+proj, 200, obj{"visibility": visibility})
			for user, perm := range want {
				got, err := f.Permission(t.Context(), testRepo, user)
				require.NoError(t, err, user)
				// On a public project anyone who is not a member can read.
				if visibility == "public" && (user == "al" || user == "stranger") {
					perm = forge.PermissionRead
				}
				assert.Equal(t, perm, got, user)
			}
		})
	}

	api, f := newFake(t)
	api.json("GET "+proj+"/members/all", 403, obj{"message": "403 Forbidden"})
	_, err := f.Permission(t.Context(), testRepo, "dev")
	require.ErrorIs(t, err, forge.ErrUnauthorized)
}

func TestBranchProtection(t *testing.T) {
	t.Parallel()
	const branchRoute = "GET " + proj + "/repository/branches/release%2F1.x"
	rules := []obj{
		{"name": "All", "approvals_required": 1},
		{"name": "Release", "approvals_required": 3, "protected_branches": []obj{{"name": "release/*"}}},
		{"name": "Main only", "approvals_required": 5, "protected_branches": []obj{{"name": "main"}}},
		{"name": "Every protected", "approvals_required": 2, "applies_to_all_protected_branches": true, "protected_branches": []obj{{"name": "main"}}},
	}

	t.Run("protected, with approvals and a required pipeline", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json(branchRoute, 200, obj{"name": "release/1.x", "protected": true})
		api.json("GET "+proj, 200, obj{"only_allow_merge_if_pipeline_succeeds": true})
		api.json("GET "+proj+"/approval_rules", 200, rules)
		got, err := f.BranchProtection(t.Context(), testRepo, "release/1.x")
		require.NoError(t, err)
		assert.Equal(t, &forge.Protection{Protected: true, RequiredChecks: []string{"pipeline"}, RequiredReviews: 3}, got)
	})

	t.Run("protected, tier without approval rules", func(t *testing.T) {
		t.Parallel()
		for _, status := range []int{404, 403} {
			api, f := newFake(t)
			api.json(branchRoute, 200, obj{"name": "release/1.x", "protected": true})
			api.json("GET "+proj, 200, obj{"only_allow_merge_if_pipeline_succeeds": false})
			api.json("GET "+proj+"/approval_rules", status, obj{"message": "nope"})
			got, err := f.BranchProtection(t.Context(), testRepo, "release/1.x")
			require.NoError(t, err)
			assert.Equal(t, &forge.Protection{Protected: true}, got)
		}
	})

	t.Run("not protected", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json(branchRoute, 200, obj{"name": "release/1.x", "protected": false})
		got, err := f.BranchProtection(t.Context(), testRepo, "release/1.x")
		require.NoError(t, err)
		assert.Equal(t, &forge.Protection{}, got)
		assert.Equal(t, 0, api.count("GET "+proj+"/approval_rules"))
	})

	t.Run("no such branch", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json(branchRoute, 404, obj{"message": "404 Branch Not Found"})
		got, err := f.BranchProtection(t.Context(), testRepo, "release/1.x")
		require.NoError(t, err)
		assert.Equal(t, &forge.Protection{}, got)
	})

	t.Run("no such project is an error, not 'unprotected'", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json(branchRoute, 404, obj{"message": "404 Project Not Found"})
		_, err := f.BranchProtection(t.Context(), testRepo, "release/1.x")
		require.ErrorIs(t, err, forge.ErrNotFound)
	})

	t.Run("approval rules fail", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json(branchRoute, 200, obj{"protected": true})
		api.json("GET "+proj, 200, obj{})
		api.json("GET "+proj+"/approval_rules", 500, obj{"message": "boom"})
		_, err := f.BranchProtection(t.Context(), testRepo, "release/1.x")
		require.ErrorContains(t, err, "boom")
	})
}

func TestWildcardMatch(t *testing.T) {
	t.Parallel()
	tests := []struct {
		pattern, name string
		want          bool
	}{
		{"main", "main", true},
		{"main", "main2", false},
		{"*", "anything/at/all", true},
		{"release/*", "release/1.x", true},
		{"release/*", "release/1.x/hotfix", true},
		{"release/*", "releases", false},
		{"*-stable", "1.2-stable", true},
		{"v*.x", "v1.x", true},
		{"v*.x", "v1ax", false},
		{"a+b*", "a+bc", true},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, wildcardMatch(tt.pattern, tt.name), "%s ~ %s", tt.pattern, tt.name)
	}
}

func TestChecksStatus(t *testing.T) {
	t.Parallel()
	pl := func(ref, source, status string) obj { return obj{"ref": ref, "source": source, "status": status} }
	st := func(name, status string, allowFailure bool) obj {
		return obj{"name": name, "status": status, "allow_failure": allowFailure}
	}
	tests := []struct {
		name      string
		pipelines []obj
		statuses  []obj
		want      forge.ChecksState
	}{
		{"nothing at all", nil, nil, forge.ChecksNone},
		{"passed", []obj{pl("main", "push", "success")}, nil, forge.ChecksSuccess},
		{"failed", []obj{pl("main", "push", "failed")}, nil, forge.ChecksFailure},
		{"canceled", []obj{pl("main", "push", "canceled")}, nil, forge.ChecksFailure},
		{"running", []obj{pl("main", "push", "running")}, nil, forge.ChecksPending},
		{"waiting for a manual job", []obj{pl("main", "push", "manual")}, nil, forge.ChecksPending},
		{"created", []obj{pl("main", "push", "created")}, nil, forge.ChecksPending},
		{"skipped only", []obj{pl("main", "push", "skipped")}, nil, forge.ChecksNone},
		{"a retry passed: only the latest pipeline of a ref and source counts",
			[]obj{pl("kojo/x", "push", "success"), pl("kojo/x", "push", "failed")}, nil, forge.ChecksSuccess},
		{"branch pipeline passed, merge request pipeline failed",
			[]obj{pl("refs/merge-requests/7/head", "merge_request_event", "failed"), pl("kojo/x", "push", "success")}, nil, forge.ChecksFailure},
		{"one passed, one still running",
			[]obj{pl("kojo/x", "push", "success"), pl("kojo/x", "external", "pending")}, nil, forge.ChecksPending},
		{"failure beats pending",
			[]obj{pl("kojo/x", "push", "running"), pl("kojo/x", "external", "failed")}, nil, forge.ChecksFailure},
		{"no pipeline, statuses passed", nil, []obj{st("ci", "success", false), st("lint", "success", false)}, forge.ChecksSuccess},
		{"no pipeline, a status failed", nil, []obj{st("ci", "success", false), st("lint", "failed", false)}, forge.ChecksFailure},
		{"no pipeline, a status may fail", nil, []obj{st("ci", "success", false), st("lint", "failed", true)}, forge.ChecksSuccess},
		{"no pipeline, the newest status of a name wins", nil, []obj{st("ci", "success", false), st("ci", "failed", false)}, forge.ChecksSuccess},
		{"no pipeline, a status is running", nil, []obj{st("ci", "running", false)}, forge.ChecksPending},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			api, f := newFake(t)
			api.handle("GET "+proj+"/pipelines", func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "abc123", r.URL.Query().Get("sha"))
				reply(w, 200, append([]obj{}, tt.pipelines...))
			})
			api.json("GET "+proj+"/repository/commits/abc123/statuses", 200, append([]obj{}, tt.statuses...))
			got, err := f.ChecksStatus(t.Context(), testRepo, "abc123")
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			if len(tt.pipelines) > 0 {
				assert.Equal(t, 0, api.count("GET "+proj+"/repository/commits/abc123/statuses"))
			}
		})
	}

	t.Run("unknown commit", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json("GET "+proj+"/pipelines", 200, []obj{})
		api.json("GET "+proj+"/repository/commits/nope/statuses", 404, obj{"message": "404 Commit Not Found"})
		_, err := f.ChecksStatus(t.Context(), testRepo, "nope")
		require.ErrorIs(t, err, forge.ErrNotFound)
	})
}

func TestCloneCredentials(t *testing.T) {
	t.Parallel()
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("oauth2:"+testToken))
	api, f := newFake(t)
	api.json("GET /personal_access_tokens/self", 200, obj{"name": "kojo", "scopes": []string{"api"}, "active": true, "expires_at": "2027-06-30"})

	creds, err := f.CloneCredentials(t.Context(), testRepo)
	require.NoError(t, err)
	expires := time.Date(2027, 6, 30, 0, 0, 0, 0, time.UTC)
	assert.Equal(t, []sandbox.HostCredential{
		{Name: "gitlab", Host: api.srv.Listener.Addr().String(), Header: "Authorization", Value: basic, Placeholder: sandbox.Placeholder("gitlab"), Expires: expires, ReadOnly: true, GitFetch: true},
	}, creds, "git's credential only: the proxy sets it on git's fetch, and the API on the same host gets nothing")

	_, err = f.CloneCredentials(t.Context(), testRepo)
	require.NoError(t, err)
	assert.Equal(t, 1, api.count("GET /personal_access_tokens/self"), "the token is described once")

	_, err = f.CloneCredentials(t.Context(), forge.Repo{Forge: Name, Path: ""})
	require.ErrorContains(t, err, "not a project path")

	t.Run("token without an expiry, or a GitLab that cannot say", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json("GET /personal_access_tokens/self", 200, obj{"name": "kojo", "scopes": []string{"api"}, "active": true, "expires_at": nil})
		creds, err := f.CloneCredentials(t.Context(), testRepo)
		require.NoError(t, err)
		assert.True(t, creds[0].Expires.IsZero())

		_, f = newFake(t) // no route: 404, as GitLab before 15.5
		creds, err = f.CloneCredentials(t.Context(), testRepo)
		require.NoError(t, err)
		require.Len(t, creds, 1)
		assert.True(t, creds[0].Expires.IsZero())
	})

	t.Run("rejected token", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json("GET /personal_access_tokens/self", 401, obj{"message": "401 Unauthorized"})
		_, err := f.CloneCredentials(t.Context(), testRepo)
		require.ErrorIs(t, err, forge.ErrUnauthorized)
	})
}

func TestCheck(t *testing.T) {
	t.Parallel()
	t.Run("everything in place", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json("GET /personal_access_tokens/self", 200, obj{"name": "kojo", "scopes": []string{"api", "read_repository"}, "active": true, "expires_at": "2027-06-30"})
		require.NoError(t, f.Check(t.Context()))
	})

	t.Run("every gap is reported", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		f.secret = nil
		api.json("GET /personal_access_tokens/self", 200, obj{"name": "kojo", "scopes": []string{"read_api", "read_repository"}, "active": false, "expires_at": "2026-12-01"})
		err := f.Check(t.Context())
		require.Error(t, err)
		assert.ErrorContains(t, err, "webhook_secret is empty")
		assert.ErrorContains(t, err, `the token "kojo" is revoked or expired`)
		assert.ErrorContains(t, err, `the token "kojo" lacks the api scope (has read_api, read_repository)`)
		assert.ErrorContains(t, err, `the token "kojo" expired on 2026-12-01`)
	})

	t.Run("GitLab that cannot describe a token", func(t *testing.T) {
		t.Parallel()
		_, f := newFake(t)
		require.NoError(t, f.Check(t.Context()))
	})

	t.Run("bad token", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json("GET /user", 401, obj{"message": "401 Unauthorized"})
		err := f.Check(t.Context())
		require.ErrorIs(t, err, forge.ErrUnauthorized)
		assert.ErrorContains(t, err, "cannot authenticate at "+api.srv.URL)
	})

	t.Run("unreachable", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.srv.Close()
		err := f.Check(t.Context())
		require.Error(t, err)
		assert.NotErrorIs(t, err, forge.ErrUnauthorized)
	})
}

func TestPullRequestHeadRepoAndFork(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	mr := func(iid int, source any) obj {
		m := mrJSON(iid, "opened", false)
		m["source_project_id"], m["target_project_id"] = source, 42
		return m
	}
	api.json("GET "+proj+"/merge_requests/1", 200, mr(1, 42))
	api.json("GET "+proj+"/merge_requests/2", 200, mr(2, 77))
	// A merge request whose source project was deleted has no source
	// project ID.
	api.json("GET "+proj+"/merge_requests/3", 200, mr(3, nil))
	api.json("GET "+proj+"/merge_requests", 200, []obj{mr(1, 42), mr(2, 77)})

	for n, want := range map[int]struct {
		headRepo string
		fork     bool
	}{1: {"acme/tools/widgets", false}, 2: {"", true}, 3: {"", true}} {
		pr, err := f.GetPR(t.Context(), testRepo, n)
		require.NoError(t, err)
		assert.Equal(t, want.headRepo, pr.HeadRepo, n)
		assert.Equal(t, want.fork, pr.Fork, n)
	}
	list, err := f.ListPullRequests(t.Context(), testRepo, forge.ListPullRequestsOptions{})
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, "acme/tools/widgets", list[0].HeadRepo)
	assert.True(t, list[1].Fork)
}

func TestLabelAddedBy(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	event := func(action, label, by string) obj {
		return obj{
			"id": 1, "user": obj{"username": by}, "resource_type": "MergeRequest", "resource_id": 7,
			"label": obj{"id": 3, "name": label}, "action": action, "created_at": "2026-12-01T10:00:00.000Z",
		}
	}
	events := func(pages ...[]obj) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			page := 1
			if p := r.URL.Query().Get("page"); p != "" {
				_, _ = fmt.Sscan(p, &page)
			}
			if page < len(pages) {
				w.Header().Set("X-Next-Page", fmt.Sprint(page+1))
			}
			reply(w, 200, pages[page-1])
		}
	}
	api.handle("GET "+proj+"/merge_requests/7/resource_label_events", events(
		[]obj{event("add", "kojo:commit", "ana"), event("remove", "kojo:commit", "bob")},
		[]obj{event("add", "KOJO:Commit", "carol"), event("add", "bug", "dan")},
	))
	api.handle("GET "+proj+"/merge_requests/8/resource_label_events", events(
		[]obj{event("add", "kojo:commit", "ana")},
		[]obj{event("remove", "kojo:commit", "bob")},
	))
	// A label deleted from the project leaves its events with no label.
	api.json("GET "+proj+"/merge_requests/9/resource_label_events", 200, []obj{
		{"id": 1, "user": obj{"username": "dan"}, "label": nil, "action": "add"},
	})
	api.json("GET "+proj+"/issues/10/resource_label_events", 200, []obj{event("add", "kojo:commit", "erin")})

	ctx := forge.WithPullRequest(t.Context(), true)
	by, err := f.LabelAddedBy(ctx, testRepo, 7, "kojo:commit")
	require.NoError(t, err)
	assert.Equal(t, "carol", by, "the latest addition, on the second page, compared without case")
	assert.Contains(t, api.last("GET "+proj+"/merge_requests/7/resource_label_events").Query, "per_page=100")

	by, err = f.LabelAddedBy(ctx, testRepo, 8, "kojo:commit")
	require.NoError(t, err)
	assert.Empty(t, by, "removed since")
	by, err = f.LabelAddedBy(ctx, testRepo, 9, "kojo:commit")
	require.NoError(t, err)
	assert.Empty(t, by, "never added")
	by, err = f.LabelAddedBy(forge.WithPullRequest(t.Context(), false), testRepo, 10, "kojo:commit")
	require.NoError(t, err)
	assert.Equal(t, "erin", by, "an issue's events")
}
