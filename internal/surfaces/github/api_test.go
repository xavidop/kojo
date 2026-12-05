package github

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

const repoBase = "/repos/acme/widgets"

func TestNew(t *testing.T) {
	t.Parallel()
	_, keyPEM := testKey()
	keyFile := filepath.Join(t.TempDir(), "app.pem")
	require.NoError(t, os.WriteFile(keyFile, []byte(keyPEM), 0o600))

	tests := []struct {
		name    string
		cfg     config.GitHub
		wantErr string
	}{
		{"inline key", config.GitHub{AppID: "1", PrivateKey: keyPEM}, ""},
		{"key with escaped newlines", config.GitHub{AppID: "1", PrivateKey: strings.ReplaceAll(keyPEM, "\n", `\n`)}, ""},
		{"key file", config.GitHub{AppID: "1", PrivateKeyFile: keyFile}, ""},
		{"no app id", config.GitHub{PrivateKey: keyPEM}, "app_id is required"},
		{"no key", config.GitHub{AppID: "1"}, "private_key or private_key_file is required"},
		{"missing key file", config.GitHub{AppID: "1", PrivateKeyFile: keyFile + ".nope"}, "reading private_key_file"},
		{"not a key", config.GitHub{AppID: "1", PrivateKey: "hunter2"}, "not an RSA key"},
		{"bad base URL", config.GitHub{AppID: "1", PrivateKey: keyPEM, BaseURL: "ghe.example.com"}, "not an http(s) URL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f, err := New(tt.cfg)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.NotContains(t, err.Error(), "PRIVATE KEY")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "github", f.Name())
		})
	}
}

func TestResolveEndpoints(t *testing.T) {
	t.Parallel()
	tests := []struct {
		base string
		want endpoints
	}{
		{"", endpoints{
			api: "https://api.github.com", graphql: "https://api.github.com/graphql", web: "https://github.com",
			apiHost: "api.github.com", gitHost: "github.com",
		}},
		{"https://api.acme.ghe.com/", endpoints{
			api: "https://api.acme.ghe.com", graphql: "https://api.acme.ghe.com/graphql", web: "https://acme.ghe.com",
			apiHost: "api.acme.ghe.com", gitHost: "acme.ghe.com",
		}},
		{"https://ghe.example.com:8443/api/v3/", endpoints{
			api: "https://ghe.example.com:8443/api/v3", graphql: "https://ghe.example.com:8443/api/graphql",
			web: "https://ghe.example.com:8443", apiHost: "ghe.example.com:8443", gitHost: "ghe.example.com:8443",
		}},
	}
	for _, tt := range tests {
		got, err := resolveEndpoints(tt.base)
		require.NoError(t, err, tt.base)
		assert.Equal(t, tt.want, got, tt.base)
	}
}

func TestInstallationTokenIsCachedUntilFiveMinutesBeforeExpiry(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.json("GET "+repoBase+"/issues/1", 200, obj{"number": 1})
	get := func() string {
		_, err := f.GetIssue(t.Context(), testRepo, 1)
		require.NoError(t, err)
		return api.last("GET " + repoBase + "/issues/1").Auth
	}

	assert.Equal(t, "Bearer ghs_token1", get())
	api.clock.advance(54 * time.Minute)
	assert.Equal(t, "Bearer ghs_token1", get(), "six minutes left: still good")
	assert.Equal(t, 1, api.count("POST /app/installations/7/access_tokens"))
	assert.Equal(t, 1, api.count("GET "+repoBase+"/installation"), "the installation is looked up once")

	api.clock.advance(2 * time.Minute)
	assert.Equal(t, "Bearer ghs_token2", get(), "four minutes left: renewed")
	assert.Equal(t, 2, api.count("POST /app/installations/7/access_tokens"))
}

func TestInstallationToken_ReinstalledApp(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.json("GET "+repoBase+"/issues/1", 200, obj{"number": 1})
	_, err := f.GetIssue(t.Context(), testRepo, 1)
	require.NoError(t, err)

	// The App is removed and installed again: a new installation ID.
	api.clock.advance(2 * time.Hour)
	api.json("POST /app/installations/7/access_tokens", 404, obj{"message": "Not Found"})
	api.json("GET "+repoBase+"/installation", 200, obj{"id": 8})
	api.handle("POST /app/installations/8/access_tokens", api.issueToken)

	_, err = f.GetIssue(t.Context(), testRepo, 1)
	require.NoError(t, err)
	assert.Equal(t, 1, api.count("POST /app/installations/8/access_tokens"))
}

func TestRejectedTokenIsDropped(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.json("GET "+repoBase+"/issues/1", 401, obj{"message": "Bad credentials"})
	_, err := f.GetIssue(t.Context(), testRepo, 1)
	require.ErrorIs(t, err, forge.ErrUnauthorized)

	api.json("GET "+repoBase+"/issues/1", 200, obj{"number": 1})
	_, err = f.GetIssue(t.Context(), testRepo, 1)
	require.NoError(t, err)
	assert.Equal(t, "Bearer ghs_token2", api.last("GET "+repoBase+"/issues/1").Auth)
}

func TestAppNotInstalled(t *testing.T) {
	t.Parallel()
	_, f := newFake(t)
	_, err := f.GetRepo(t.Context(), forge.Repo{Forge: Name, Path: "acme/elsewhere"})
	require.ErrorIs(t, err, forge.ErrNotFound)
	assert.ErrorContains(t, err, "not installed on acme/elsewhere")

	_, err = f.GetRepo(t.Context(), forge.Repo{Forge: Name, Path: "no-slash"})
	require.ErrorContains(t, err, "not owner/name")
}

func TestErrorMapping(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		status       int
		header       http.Header
		body         string
		notFound     bool
		unauthorized bool
		contains     string
	}{
		{"404", 404, nil, `{"message":"Not Found"}`, true, false, "404: Not Found"},
		{"401", 401, nil, `{"message":"Bad credentials"}`, false, true, "Bad credentials"},
		{"403", 403, nil, `{"message":"Resource not accessible by integration"}`, false, true, "Resource not accessible by integration"},
		{"403 primary rate limit", 403, http.Header{"X-Ratelimit-Remaining": {"0"}}, `{"message":"API rate limit exceeded"}`, false, false, "rate limit"},
		{"403 secondary rate limit", 403, http.Header{"Retry-After": {"60"}}, `{"message":"You have exceeded a secondary rate limit"}`, false, false, "secondary rate limit"},
		{"422 with details", 422, nil, `{"message":"Validation Failed","errors":[{"resource":"Issue","field":"title","code":"missing_field"},{"message":"body is too long"},"plain"]}`, false, false, "Validation Failed; title missing_field; body is too long; plain"},
		{"500 not JSON", 500, nil, "<html>oops</html>", false, false, "500: <html>oops</html>"},
		{"502 empty", 502, nil, "", false, false, "502: Bad Gateway"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			api, f := newFake(t)
			api.handle("GET "+repoBase+"/issues/1", func(w http.ResponseWriter, _ *http.Request) {
				for k, v := range tt.header {
					w.Header()[k] = v
				}
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			})
			_, err := f.GetIssue(t.Context(), testRepo, 1)
			require.Error(t, err)
			assert.Equal(t, tt.notFound, errors.Is(err, forge.ErrNotFound), "ErrNotFound")
			assert.Equal(t, tt.unauthorized, errors.Is(err, forge.ErrUnauthorized), "ErrUnauthorized")
			assert.ErrorContains(t, err, tt.contains)
			assert.ErrorContains(t, err, "github: GET "+repoBase+"/issues/1")
			assert.NotContains(t, err.Error(), "ghs_", "a token never ends up in an error")
		})
	}
}

func TestResponseLargerThanTheBoundIsAnError(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.handle("GET "+repoBase+"/pulls/1", func(w http.ResponseWriter, _ *http.Request) {
		chunk := make([]byte, 1<<20)
		for range maxBody>>20 + 1 {
			_, _ = w.Write(chunk)
		}
	})
	_, err := f.GetPRDiff(t.Context(), testRepo, 1)
	require.ErrorContains(t, err, "larger than")
}

func TestGetRepo(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.json("GET "+repoBase, 200, obj{
		"full_name": "acme/widgets", "default_branch": "release/1.x", "private": true,
		"clone_url": "https://github.com/acme/widgets.git", "html_url": "https://github.com/acme/widgets",
	})
	api.json("GET "+repoBase+"/git/ref/heads/release/1.x", 200, obj{"object": obj{"sha": "abc123"}})

	got, err := f.GetRepo(t.Context(), testRepo)
	require.NoError(t, err)
	assert.Equal(t, &forge.RepoInfo{
		Repo: testRepo, DefaultBranch: "release/1.x", HeadSHA: "abc123", Private: true,
		CloneURL: "https://github.com/acme/widgets.git", HTMLURL: "https://github.com/acme/widgets",
	}, got)
	assert.Equal(t, "application/vnd.github+json", api.last("GET "+repoBase).Accept)

	// An empty repository: GitHub answers 409 for its refs.
	api.json("GET "+repoBase+"/git/ref/heads/release/1.x", 409, obj{"message": "Git Repository is empty."})
	got, err = f.GetRepo(t.Context(), testRepo)
	require.NoError(t, err)
	assert.Empty(t, got.HeadSHA)
}

func TestListRepos_AcrossInstallationsAndPages(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	suspended := "2026-01-01T00:00:00Z"
	api.handle("GET /app/installations", func(w http.ResponseWriter, r *http.Request) {
		api.requireJWT(r)
		assert.Equal(t, "100", r.URL.Query().Get("per_page"))
		if r.URL.Query().Get("page") == "2" {
			reply(w, 200, []obj{{"id": 8}, {"id": 9, "suspended_at": suspended}})
			return
		}
		// GitHub links to its own host; only the query must be followed.
		w.Header().Set("Link", `<https://api.github.com/app/installations?per_page=100&page=2>; rel="next", <https://api.github.com/app/installations?per_page=100&page=2>; rel="last"`)
		reply(w, 200, []obj{{"id": 7}})
	})
	api.handle("POST /app/installations/8/access_tokens", api.issueToken)
	api.handle("GET /installation/repositories", func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer ghs_token1": // installation 7, two pages
			if r.URL.Query().Get("page") == "2" {
				reply(w, 200, obj{"total_count": 2, "repositories": []obj{{"full_name": "acme/gadgets", "default_branch": "trunk"}}})
				return
			}
			w.Header().Set("Link", fmt.Sprintf(`<%s/installation/repositories?per_page=100&page=2>; rel="next"`, api.srv.URL))
			reply(w, 200, obj{"total_count": 2, "repositories": []obj{{"full_name": "acme/widgets", "default_branch": "main", "private": true}}})
		case "Bearer ghs_token2": // installation 8
			reply(w, 200, obj{"total_count": 1, "repositories": []obj{{"full_name": "Other/Thing", "default_branch": "main"}}})
		default:
			reply(w, 401, obj{"message": "Bad credentials"})
		}
	})

	repos, err := f.ListRepos(t.Context())
	require.NoError(t, err)
	require.Len(t, repos, 3)
	assert.Equal(t, []string{"acme/widgets", "acme/gadgets", "Other/Thing"},
		[]string{repos[0].Repo.Path, repos[1].Repo.Path, repos[2].Repo.Path})
	assert.True(t, repos[0].Private)
	assert.Equal(t, "trunk", repos[1].DefaultBranch)
	assert.Equal(t, 0, api.count("POST /app/installations/9/access_tokens"), "suspended installations are skipped")

	// The list also taught the adapter which installation covers a repo.
	api.json("GET /repos/other/thing/issues/1", 200, obj{"number": 1})
	_, err = f.GetIssue(t.Context(), forge.Repo{Forge: Name, Path: "other/thing"}, 1)
	require.NoError(t, err)
	assert.Equal(t, 0, api.count("GET /repos/other/thing/installation"))
}

func TestIssuesAndComments(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.json("GET "+repoBase+"/issues/12", 200, obj{
		"number": 12, "title": "Crash", "body": "It crashes.", "state": "open", "user": obj{"login": "alice"},
		"labels": []obj{{"name": "bug"}, {"name": "kojo"}}, "html_url": "https://github.com/acme/widgets/issues/12",
		"created_at": "2026-11-01T10:00:00Z", "updated_at": "2026-11-02T10:00:00Z",
	})
	api.json("GET "+repoBase+"/issues/15", 200, obj{"number": 15, "state": "closed", "pull_request": obj{"url": "x"}})

	issue, err := f.GetIssue(t.Context(), testRepo, 12)
	require.NoError(t, err)
	assert.Equal(t, &forge.Issue{
		Number: 12, Title: "Crash", Body: "It crashes.", State: "open", Author: "alice",
		Labels: []string{"bug", "kojo"}, HTMLURL: "https://github.com/acme/widgets/issues/12",
		CreatedAt: time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC),
	}, issue)

	pr, err := f.GetIssue(t.Context(), testRepo, 15)
	require.NoError(t, err)
	assert.True(t, pr.IsPR)

	_, err = f.GetIssue(t.Context(), testRepo, 99)
	require.ErrorIs(t, err, forge.ErrNotFound)

	api.handle("GET "+repoBase+"/issues/12/comments", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			reply(w, 200, []obj{{"id": 3, "body": "three", "user": obj{"login": "kojo[bot]"}}})
			return
		}
		w.Header().Set("Link", `<https://api.github.com/x?page=2&per_page=100>; rel="next"`)
		reply(w, 200, []obj{
			{"id": 1, "body": "one", "user": obj{"login": "alice"}, "html_url": "https://github.com/c/1", "created_at": "2026-11-01T10:00:00Z"},
			{"id": 2, "body": "two", "user": obj{"login": "bob"}},
		})
	})
	comments, err := f.ListComments(t.Context(), testRepo, 12)
	require.NoError(t, err)
	require.Len(t, comments, 3)
	assert.Equal(t, forge.Comment{
		ID: "1", Author: "alice", Body: "one", HTMLURL: "https://github.com/c/1",
		CreatedAt: time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC),
	}, comments[0])
	assert.Equal(t, "kojo[bot]", comments[2].Author)
}

func TestListIssues(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	// Three pages of two; every second entry is a pull request.
	api.handle("GET "+repoBase+"/issues", func(w http.ResponseWriter, r *http.Request) {
		page := 1
		_, _ = fmt.Sscan(r.URL.Query().Get("page"), &page)
		if page < 3 {
			w.Header().Set("Link", fmt.Sprintf(`<%s%s/issues?page=%d&per_page=100&state=all>; rel="next"`, api.srv.URL, repoBase, page+1))
		}
		reply(w, 200, []obj{
			{"number": page * 10, "title": "issue"},
			{"number": page*10 + 1, "title": "pull", "pull_request": obj{}},
		})
	})

	all, err := f.ListIssues(t.Context(), testRepo, forge.ListIssuesOptions{
		State: "all", Labels: []string{"bug", "kojo"}, Since: time.Date(2026, 11, 1, 12, 0, 0, 0, time.FixedZone("CET", 3600)),
	})
	require.NoError(t, err)
	require.Len(t, all, 3, "pull requests are left out")
	assert.Equal(t, []int{10, 20, 30}, []int{all[0].Number, all[1].Number, all[2].Number})
	assert.Equal(t, 3, api.count("GET "+repoBase+"/issues"))

	api.mu.Lock()
	first := api.calls[len(api.calls)-3].Query
	api.mu.Unlock()
	assert.Contains(t, first, "state=all")
	assert.Contains(t, first, "labels=bug%2Ckojo")
	assert.Contains(t, first, "since=2026-11-01T11%3A00%3A00Z")
	assert.Contains(t, first, "per_page=100")

	limited, err := f.ListIssues(t.Context(), testRepo, forge.ListIssuesOptions{Limit: 2})
	require.NoError(t, err)
	assert.Len(t, limited, 2)
	assert.Equal(t, 5, api.count("GET "+repoBase+"/issues"), "stops once the limit is reached")
	assert.Contains(t, api.last("GET "+repoBase+"/issues").Query, "state=all", "the next link's query is followed")

	_, err = f.ListIssues(t.Context(), testRepo, forge.ListIssuesOptions{State: "merged"})
	require.ErrorContains(t, err, "not open, closed or all")
}

func TestPaginationStopsAtMaxPages(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.handle("GET "+repoBase+"/issues/1/comments", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Link", `<https://api.github.com/x?page=2>; rel="next"`)
		reply(w, 200, []obj{{"id": 1}})
	})
	comments, err := f.ListComments(t.Context(), testRepo, 1)
	require.NoError(t, err)
	assert.Len(t, comments, maxPages)
}

func TestNextQuery(t *testing.T) {
	t.Parallel()
	tests := []struct {
		link string
		want string
	}{
		{"", ""},
		{`<https://api.github.com/r?page=2>; rel="next", <https://api.github.com/r?page=5>; rel="last"`, "page=2"},
		{`<https://api.github.com/r?page=1>; rel="prev", <https://api.github.com/r?after=Y3Vyc29y&labels=a,b>; rel="next"`, "after=Y3Vyc29y&labels=a%2Cb"},
		{`<https://api.github.com/r?page=1>; rel="first", <https://api.github.com/r?page=4>; rel="prev"`, ""},
		{`<broken`, ""},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, nextQuery(tt.link).Encode(), tt.link)
	}
}

func TestPullRequests(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.handle("GET "+repoBase+"/pulls/15", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") == "application/vnd.github.diff" {
			_, _ = w.Write([]byte("diff --git a/a.go b/a.go\n"))
			return
		}
		reply(w, 200, obj{
			"number": 15, "title": "Fix crash", "body": "Fixes #12", "state": "open", "draft": true,
			"user": obj{"login": "kojo[bot]"}, "head": obj{"ref": "kojo/fix-12", "sha": "abc123"},
			"base": obj{"ref": "main"}, "html_url": "https://github.com/acme/widgets/pull/15",
		})
	})
	api.json("GET "+repoBase+"/pulls/16", 200, obj{"number": 16, "state": "closed", "merged": true})
	api.json("GET "+repoBase+"/pulls/17", 200, obj{"number": 17, "state": "closed", "merged_at": "2026-11-01T10:00:00Z"})
	api.json("GET "+repoBase+"/pulls/18", 200, obj{"number": 18, "state": "closed"})

	pr, err := f.GetPR(t.Context(), testRepo, 15)
	require.NoError(t, err)
	assert.Equal(t, &forge.PullRequest{
		Number: 15, Title: "Fix crash", Body: "Fixes #12", State: "open", Draft: true, Author: "kojo[bot]",
		Head: "kojo/fix-12", HeadSHA: "abc123", Fork: true, Base: "main", HTMLURL: "https://github.com/acme/widgets/pull/15",
	}, pr)

	for number, state := range map[int]string{16: "merged", 17: "merged", 18: "closed"} {
		pr, err := f.GetPR(t.Context(), testRepo, number)
		require.NoError(t, err)
		assert.Equal(t, state, pr.State, number)
	}

	diff, err := f.GetPRDiff(t.Context(), testRepo, 15)
	require.NoError(t, err)
	assert.Equal(t, "diff --git a/a.go b/a.go\n", diff)

	_, err = f.GetPR(t.Context(), testRepo, 99)
	require.ErrorIs(t, err, forge.ErrNotFound)
}

func TestListPullRequests(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	// Three pages, most recently updated first, as sort=updated asks. #29
	// shows up again on page 2, as it does when it is updated in between.
	pages := [][]obj{
		{
			{"number": 30, "state": "open", "updated_at": "2026-11-03T12:00:00Z", "merge_commit_sha": "test-merge-30",
				"head": obj{"ref": "feature", "sha": "h30"}, "base": obj{"ref": "main", "sha": "b30"}},
			{"number": 29, "title": "Fix crash", "body": "Fixes #12", "state": "closed", "user": obj{"login": "ana"},
				"created_at": "2026-11-02T08:00:00Z", "updated_at": "2026-11-03T10:00:00Z", "merged_at": "2026-11-03T09:00:00Z",
				"merge_commit_sha": "m29", "head": obj{"ref": "fix-12", "sha": "h29"}, "base": obj{"ref": "main", "sha": "b29"},
				"html_url": "https://github.com/acme/widgets/pull/29"},
		},
		{
			{"number": 29, "state": "closed", "updated_at": "2026-11-03T10:00:00Z", "merged_at": "2026-11-03T09:00:00Z"},
			{"number": 28, "state": "closed", "updated_at": "2026-11-02T10:00:00Z", "merge_commit_sha": "test-merge-28"},
			{"number": 27, "state": "open", "draft": true, "updated_at": "2026-11-01T10:00:00Z"},
		},
		{
			{"number": 26, "state": "closed", "updated_at": "2026-10-01T09:00:00Z", "merged_at": "2026-10-01T09:00:00Z", "merge_commit_sha": "m26"},
		},
	}
	route := "GET " + repoBase + "/pulls"
	api.handle(route, func(w http.ResponseWriter, r *http.Request) {
		page := 1
		_, _ = fmt.Sscan(r.URL.Query().Get("page"), &page)
		if page < len(pages) {
			w.Header().Set("Link", fmt.Sprintf(`<%s%s/pulls?page=%d&per_page=100&state=%s&sort=updated&direction=desc>; rel="next"`,
				api.srv.URL, repoBase, page+1, r.URL.Query().Get("state")))
		}
		reply(w, 200, pages[page-1])
	})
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
	assert.Equal(t, []int{30, 29, 28, 27, 26}, numbers(all), "every page, #29 once")
	assert.Equal(t, 3, api.count(route))
	api.mu.Lock()
	first := api.calls[len(api.calls)-3].Query
	api.mu.Unlock()
	for _, want := range []string{"state=all", "sort=updated", "direction=desc", "per_page=100"} {
		assert.Contains(t, first, want)
	}
	assert.Equal(t, forge.PullRequest{
		Number: 29, Title: "Fix crash", Body: "Fixes #12", State: "merged", Merged: true, Author: "ana",
		Head: "fix-12", HeadSHA: "h29", Fork: true, Base: "main", BaseSHA: "b29", MergeCommitSHA: "m29",
		HTMLURL:   "https://github.com/acme/widgets/pull/29",
		CreatedAt: time.Date(2026, 11, 2, 8, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC),
		MergedAt: time.Date(2026, 11, 3, 9, 0, 0, 0, time.UTC),
	}, all[1])
	assert.Empty(t, all[0].MergeCommitSHA, "the test merge commit of an open pull request is not a merge")
	assert.Equal(t, "b30", all[0].BaseSHA)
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
	merged, err := f.ListPullRequests(ctx, testRepo, forge.ListPullRequestsOptions{State: "merged"})
	require.NoError(t, err)
	assert.Equal(t, "m26", merged[1].MergeCommitSHA)
	assert.Equal(t, time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC), merged[1].MergedAt)

	before := api.count(route)
	since, err := f.ListPullRequests(ctx, testRepo, forge.ListPullRequestsOptions{
		State: "all", Since: time.Date(2026, 11, 2, 1, 0, 0, 0, time.FixedZone("CET", 3600)),
	})
	require.NoError(t, err)
	assert.Equal(t, []int{30, 29, 28}, numbers(since))
	assert.Equal(t, before+2, api.count(route), "the pages stop at the first pull request updated before since")
	assert.NotContains(t, api.last(route).Query, "since", "GitHub's list has no since filter")

	before = api.count(route)
	limited, err := f.ListPullRequests(ctx, testRepo, forge.ListPullRequestsOptions{State: "all", Limit: 2})
	require.NoError(t, err)
	assert.Equal(t, []int{30, 29}, numbers(limited))
	assert.Equal(t, before+1, api.count(route), "stops once the limit is reached")

	_, err = f.ListPullRequests(ctx, testRepo, forge.ListPullRequestsOptions{State: "draft"})
	require.ErrorContains(t, err, "not open, closed, merged or all")
}

// GitHub's documented pull_request object: a pull request closed without
// being merged still carries a merge_commit_sha (its last test merge), which
// is not a merge.
func TestPullRequestFromTheDocumentedExample(t *testing.T) {
	t.Parallel()
	p := example(t, "pull_request.closed.json")["pull_request"].(obj)
	decodePR := func(p obj) *forge.PullRequest {
		b, err := json.Marshal(p)
		require.NoError(t, err)
		var out apiPR
		require.NoError(t, json.Unmarshal(b, &out))
		return out.pr()
	}
	closed := decodePR(p)
	assert.Equal(t, &forge.PullRequest{
		Number: 2, Title: "Update the README with new information.", Body: "This is a pretty simple change that we need to pull into master.",
		State: "closed", Author: "Codertocat", Head: "changes", HeadSHA: "ec26c3e57ca3a959ca5aad62de7213c562f8c821", HeadRepo: "Codertocat/Hello-World",
		Base: "master", BaseSHA: "f95f852bd8fca8fcc58a9a2d6c842781e32a215e", HTMLURL: "https://github.com/Codertocat/Hello-World/pull/2",
		CreatedAt: time.Date(2019, 5, 15, 15, 20, 33, 0, time.UTC), UpdatedAt: time.Date(2019, 5, 15, 15, 21, 18, 0, time.UTC),
	}, closed)

	p["merged"], p["merged_at"] = true, "2019-05-15T15:21:18Z"
	merged := decodePR(p)
	assert.True(t, merged.Merged)
	assert.Equal(t, "merged", merged.State)
	assert.Equal(t, "c4295bd74fb0f4fda03689c3df3f2803b658fd85", merged.MergeCommitSHA)
	assert.Equal(t, time.Date(2019, 5, 15, 15, 21, 18, 0, time.UTC), merged.MergedAt)
}

func TestGetFile(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	content := "name: fix\nsteps: [a, b]\n"
	// GitHub wraps base64 at 60 columns.
	wrapped := base64.StdEncoding.EncodeToString([]byte(content))
	wrapped = wrapped[:10] + "\n" + wrapped[10:] + "\n"
	api.json("GET "+repoBase+"/contents/.factory/skills/fix%20it.yaml", 200, obj{
		"type": "file", "encoding": "base64", "content": wrapped, "sha": "b10b", "size": len(content),
	})
	api.json("GET "+repoBase+"/contents/empty", 200, obj{"type": "file", "encoding": "base64", "content": "", "size": 0})
	api.json("GET "+repoBase+"/contents/docs", 200, []obj{{"type": "file", "name": "a.md"}})
	api.json("GET "+repoBase+"/contents/vendor/lib", 200, obj{"type": "submodule", "sha": "5ub"})
	api.json("GET "+repoBase+"/contents/big.bin", 200, obj{"type": "file", "encoding": "none", "content": "", "sha": "b16", "size": 2 << 20})
	api.json("GET "+repoBase+"/git/blobs/b16", 200, obj{"encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte("big"))})

	got, err := f.GetFile(t.Context(), testRepo, "kojo/fix-12", "/.factory/skills/fix it.yaml")
	require.NoError(t, err)
	assert.Equal(t, content, string(got))
	assert.Equal(t, "ref=kojo%2Ffix-12", api.last("GET "+repoBase+"/contents/.factory/skills/fix%20it.yaml").Query)

	got, err = f.GetFile(t.Context(), testRepo, "", "empty")
	require.NoError(t, err)
	assert.Empty(t, got)
	assert.Empty(t, api.last("GET "+repoBase+"/contents/empty").Query, "no ref: the default branch")

	got, err = f.GetFile(t.Context(), testRepo, "main", "big.bin")
	require.NoError(t, err)
	assert.Equal(t, "big", string(got))

	for _, missing := range []string{"docs", "vendor/lib", "nope.txt", ""} {
		_, err = f.GetFile(t.Context(), testRepo, "main", missing)
		require.ErrorIs(t, err, forge.ErrNotFound, missing)
	}
}

func TestListFiles(t *testing.T) {
	t.Parallel()
	sha := strings.Repeat("a", 40)
	api, f := newFake(t)
	api.handle("GET "+repoBase+"/commits/kojo/fix-12", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "application/vnd.github.sha", r.Header.Get("Accept"))
		_, _ = w.Write([]byte(sha))
	})
	api.json("GET "+repoBase+"/commits/HEAD", 422, obj{"message": "No commit found for SHA: HEAD"})
	api.json("GET "+repoBase+"/git/trees/"+sha, 200, obj{"sha": "t0", "tree": []obj{
		{"path": "README.md", "type": "blob"},
		{"path": ".factory", "type": "tree"},
		{"path": ".factory/skills", "type": "tree"},
		{"path": ".factory/skills/fix.yaml", "type": "blob"},
		{"path": ".factory/kojo.yaml", "type": "blob"},
		{"path": ".factory-old/x.yaml", "type": "blob"},
		{"path": "vendor/lib", "type": "commit"},
	}})

	got, err := f.ListFiles(t.Context(), testRepo, "kojo/fix-12", ".factory/")
	require.NoError(t, err)
	assert.Equal(t, []string{".factory/kojo.yaml", ".factory/skills/fix.yaml"}, got)
	assert.Equal(t, "recursive=1", api.last("GET "+repoBase+"/git/trees/"+sha).Query)

	got, err = f.ListFiles(t.Context(), testRepo, sha, "")
	require.NoError(t, err)
	assert.Equal(t, []string{".factory-old/x.yaml", ".factory/kojo.yaml", ".factory/skills/fix.yaml", "README.md"}, got)
	assert.Equal(t, 1, api.count("GET "+repoBase+"/commits/kojo/fix-12"), "a full SHA needs no lookup")

	got, err = f.ListFiles(t.Context(), testRepo, sha, "missing/dir")
	require.NoError(t, err)
	assert.Empty(t, got)

	_, err = f.ListFiles(t.Context(), testRepo, "", ".factory")
	require.ErrorIs(t, err, forge.ErrNotFound, "a ref without a commit")
	_, err = f.ListFiles(t.Context(), testRepo, "no-such-branch", ".factory")
	require.ErrorIs(t, err, forge.ErrNotFound)
}

func TestListFiles_TruncatedTree(t *testing.T) {
	t.Parallel()
	sha := strings.Repeat("b", 40)
	api, f := newFake(t)
	// The whole repository does not fit in one answer, and neither does
	// .factory, so the adapter walks .factory level by level.
	api.handle("GET "+repoBase+"/git/trees/"+sha, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("recursive") == "1" {
			reply(w, 200, obj{"truncated": true, "tree": []obj{{"path": "README.md", "type": "blob"}}})
			return
		}
		reply(w, 200, obj{"tree": []obj{
			{"path": "README.md", "type": "blob", "sha": "f0"},
			{"path": ".factory", "type": "tree", "sha": "t1"},
		}})
	})
	api.handle("GET "+repoBase+"/git/trees/t1", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("recursive") == "1" {
			reply(w, 200, obj{"truncated": true, "tree": []obj{}})
			return
		}
		reply(w, 200, obj{"tree": []obj{
			{"path": "kojo.yaml", "type": "blob", "sha": "f1"},
			{"path": "skills", "type": "tree", "sha": "t2"},
		}})
	})
	api.json("GET "+repoBase+"/git/trees/t2", 200, obj{"tree": []obj{
		{"path": "fix.yaml", "type": "blob", "sha": "f2"},
		{"path": "deep", "type": "tree", "sha": "t3"},
		{"path": "deep/more.yaml", "type": "blob", "sha": "f3"},
	}})

	got, err := f.ListFiles(t.Context(), testRepo, sha, ".factory")
	require.NoError(t, err)
	assert.Equal(t, []string{".factory/kojo.yaml", ".factory/skills/deep/more.yaml", ".factory/skills/fix.yaml"}, got)

	got, err = f.ListFiles(t.Context(), testRepo, sha, "docs")
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestPermission(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	perm := func(user, permission, role string) {
		api.json("GET "+repoBase+"/collaborators/"+user+"/permission", 200, obj{"permission": permission, "role_name": role})
	}
	perm("owner", "admin", "admin")
	perm("lead", "write", "maintain")
	perm("dev", "write", "write")
	perm("helper", "read", "triage")
	perm("reader", "read", "read")
	perm("custom", "write", "release-manager")
	perm("stranger", "none", "none")
	perm("dependabot%5Bbot%5D", "write", "write")

	tests := map[string]forge.Permission{
		"owner": forge.PermissionAdmin, "lead": forge.PermissionMaintain, "dev": forge.PermissionWrite,
		"helper": forge.PermissionTriage, "reader": forge.PermissionRead, "custom": forge.PermissionWrite,
		"stranger": forge.PermissionNone, "ghost": forge.PermissionNone, "": forge.PermissionNone,
		"dependabot[bot]": forge.PermissionWrite,
	}
	for user, want := range tests {
		got, err := f.Permission(t.Context(), testRepo, user)
		require.NoError(t, err, user)
		assert.Equal(t, want, got, user)
	}

	api.json("GET "+repoBase+"/collaborators/dev/permission", 403, obj{"message": "Resource not accessible by integration"})
	_, err := f.Permission(t.Context(), testRepo, "dev")
	require.ErrorIs(t, err, forge.ErrUnauthorized)
}

func TestBranchProtection(t *testing.T) {
	t.Parallel()
	rulesRoute := "GET " + repoBase + "/rules/branches/main"
	classicRoute := "GET " + repoBase + "/branches/main/protection"
	notProtected := obj{"message": "Branch not protected"}
	classic := obj{
		"required_status_checks":        obj{"contexts": []string{"ci/test", "ci/lint"}, "checks": []obj{{"context": "ci/test"}, {"context": "build"}}},
		"required_pull_request_reviews": obj{"required_approving_review_count": 2},
	}
	rules := []obj{
		{"type": "deletion"},
		{"type": "pull_request", "parameters": obj{"required_approving_review_count": 1}},
		{"type": "required_status_checks", "parameters": obj{"required_status_checks": []obj{{"context": "ci/test"}, {"context": "e2e"}}}},
	}

	tests := []struct {
		name          string
		rulesStatus   int
		rules         any
		classicStatus int
		classic       any
		want          *forge.Protection
		wantErr       error
	}{
		{"no protection", 200, []obj{}, 404, notProtected, &forge.Protection{}, nil},
		{"classic only", 200, []obj{}, 200, classic,
			&forge.Protection{Protected: true, RequiredChecks: []string{"build", "ci/lint", "ci/test"}, RequiredReviews: 2}, nil},
		{"ruleset only", 200, rules, 404, notProtected,
			&forge.Protection{Protected: true, RequiredChecks: []string{"ci/test", "e2e"}, RequiredReviews: 1}, nil},
		{"both: checks are merged, the stricter review count wins", 200, rules, 200, classic,
			&forge.Protection{Protected: true, RequiredChecks: []string{"build", "ci/lint", "ci/test", "e2e"}, RequiredReviews: 2}, nil},
		{"a ruleset that only blocks deletion still protects", 200, []obj{{"type": "deletion"}}, 404, notProtected,
			&forge.Protection{Protected: true}, nil},
		{"server without rulesets", 404, obj{"message": "Not Found"}, 200, classic,
			&forge.Protection{Protected: true, RequiredChecks: []string{"build", "ci/lint", "ci/test"}, RequiredReviews: 2}, nil},
		{"no administration permission, ruleset visible", 200, rules, 403, obj{"message": "Resource not accessible by integration"},
			&forge.Protection{Protected: true, RequiredChecks: []string{"ci/test", "e2e"}, RequiredReviews: 1}, nil},
		{"no administration permission, nothing visible", 200, []obj{}, 403, obj{"message": "Resource not accessible by integration"},
			nil, forge.ErrUnauthorized},
		{"unknown repository or branch is not 'unprotected'", 404, obj{"message": "Not Found"}, 404, obj{"message": "Not Found"},
			nil, forge.ErrNotFound},
		{"rules fail", 500, obj{"message": "boom"}, 200, classic, nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			api, f := newFake(t)
			api.json(rulesRoute, tt.rulesStatus, tt.rules)
			api.json(classicRoute, tt.classicStatus, tt.classic)
			got, err := f.BranchProtection(t.Context(), testRepo, "main")
			if tt.want == nil {
				require.Error(t, err)
				if tt.wantErr != nil {
					require.ErrorIs(t, err, tt.wantErr)
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestChecksStatus(t *testing.T) {
	t.Parallel()
	run := func(status, conclusion string) obj { return obj{"status": status, "conclusion": conclusion} }
	tests := []struct {
		name         string
		runs         []obj
		state        string
		statuses     int
		statusStatus int
		want         forge.ChecksState
	}{
		{"nothing at all", nil, "pending", 0, 200, forge.ChecksNone},
		{"runs passed", []obj{run("completed", "success"), run("completed", "skipped"), run("completed", "neutral")}, "pending", 0, 200, forge.ChecksSuccess},
		{"a run failed", []obj{run("completed", "success"), run("completed", "failure")}, "success", 1, 200, forge.ChecksFailure},
		{"a run was cancelled", []obj{run("completed", "cancelled")}, "pending", 0, 200, forge.ChecksFailure},
		{"a run is in progress", []obj{run("completed", "success"), run("in_progress", "")}, "success", 1, 200, forge.ChecksPending},
		{"failure beats pending", []obj{run("queued", ""), run("completed", "timed_out")}, "pending", 1, 200, forge.ChecksFailure},
		{"statuses only, success", nil, "success", 2, 200, forge.ChecksSuccess},
		{"statuses only, pending", nil, "pending", 1, 200, forge.ChecksPending},
		{"runs passed, a status failed", []obj{run("completed", "success")}, "failure", 1, 200, forge.ChecksFailure},
		{"runs passed, a status is pending", []obj{run("completed", "success")}, "pending", 1, 200, forge.ChecksPending},
		{"statuses not readable: runs decide", []obj{run("completed", "success")}, "", 0, 403, forge.ChecksSuccess},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			api, f := newFake(t)
			api.json("GET "+repoBase+"/commits/abc123/check-runs", 200, obj{"total_count": len(tt.runs), "check_runs": tt.runs})
			api.json("GET "+repoBase+"/commits/abc123/status", tt.statusStatus, obj{"state": tt.state, "total_count": tt.statuses, "message": "Resource not accessible by integration"})
			got, err := f.ChecksStatus(t.Context(), testRepo, "abc123")
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}

	t.Run("check runs are paginated", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.handle("GET "+repoBase+"/commits/abc123/check-runs", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("page") == "2" {
				reply(w, 200, obj{"check_runs": []obj{run("completed", "failure")}})
				return
			}
			w.Header().Set("Link", `<https://api.github.com/x?page=2>; rel="next"`)
			reply(w, 200, obj{"check_runs": []obj{run("completed", "success")}})
		})
		api.json("GET "+repoBase+"/commits/abc123/status", 200, obj{"state": "pending", "total_count": 0})
		got, err := f.ChecksStatus(t.Context(), testRepo, "abc123")
		require.NoError(t, err)
		assert.Equal(t, forge.ChecksFailure, got)
	})

	t.Run("an error is not a state", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json("GET "+repoBase+"/commits/abc123/check-runs", 500, obj{"message": "boom"})
		_, err := f.ChecksStatus(t.Context(), testRepo, "abc123")
		require.Error(t, err)
	})
}

func TestCloneCredentials(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	// The fake API is one host for git and API, like Enterprise Server.
	creds, err := f.CloneCredentials(t.Context(), testRepo)
	require.NoError(t, err)
	expires := api.clock.now().Add(time.Hour)
	require.Len(t, creds, 1)
	assert.Equal(t, sandbox.HostCredential{
		Name: "github", Host: api.srv.Listener.Addr().String(), Header: "Authorization",
		Value:       "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:ghs_token1")),
		Placeholder: sandbox.Placeholder("github"), Expires: expires,
		ReadOnly: true, GitFetch: true,
	}, creds[0])

	body := bodyOf(t, api.last("POST /app/installations/7/access_tokens"))
	assert.Equal(t, map[string]any{
		"repositories": []any{"widgets"},
		"permissions":  map[string]any{"contents": "read", "metadata": "read"},
	}, body, "the token is limited to the one repository, read-only")

	// github.com: git and the API are different hosts.
	f.gitHost, f.apiHost = "github.com", "api.github.com"
	creds, err = f.CloneCredentials(t.Context(), testRepo)
	require.NoError(t, err)
	require.Len(t, creds, 2)
	assert.Equal(t, "github.com", creds[0].Host)
	assert.Equal(t, "Basic "+base64.StdEncoding.EncodeToString([]byte("x-access-token:ghs_token2")), creds[0].Value)
	assert.True(t, creds[0].GitFetch, "github.com serves git")
	assert.Equal(t, sandbox.HostCredential{
		Name: "github", Host: "api.github.com", Header: "Authorization", Value: "Bearer ghs_token2",
		Placeholder: sandbox.Placeholder("github"), Expires: expires,
		ReadOnly: true,
	}, creds[1])

	// Clone tokens are never reused for the core's own calls.
	api.json("GET "+repoBase+"/issues/1", 200, obj{"number": 1})
	_, err = f.GetIssue(t.Context(), testRepo, 1)
	require.NoError(t, err)
	assert.Equal(t, "Bearer ghs_token3", api.last("GET "+repoBase+"/issues/1").Auth)

	_, err = f.CloneCredentials(t.Context(), forge.Repo{Forge: Name, Path: "acme/elsewhere"})
	require.ErrorIs(t, err, forge.ErrNotFound)
}

func TestPullRequestHeadRepoAndFork(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	base := obj{"ref": "main", "repo": obj{"full_name": "acme/widgets"}}
	head := func(repo any) obj { return obj{"ref": "feature", "sha": "h1", "repo": repo} }
	api.json("GET "+repoBase+"/pulls/1", 200, obj{"number": 1, "state": "open", "head": head(obj{"full_name": "acme/widgets"}), "base": base})
	api.json("GET "+repoBase+"/pulls/2", 200, obj{"number": 2, "state": "open", "head": head(obj{"full_name": "ana/widgets"}), "base": base})
	// GitHub answers "repo": null for the head of a fork that was deleted.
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

func TestLabelAddedBy(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	labeled := func(event, label, by string) obj {
		return obj{"event": event, "actor": obj{"login": by}, "label": obj{"name": label, "color": "ededed"}}
	}
	timeline := func(pages ...[]obj) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			page := 1
			if p := r.URL.Query().Get("page"); p != "" {
				page, _ = strconv.Atoi(p)
			}
			if page < len(pages) {
				w.Header().Set("Link", fmt.Sprintf(`<https://api.github.com/x?page=%d&per_page=100>; rel="next"`, page+1))
			}
			reply(w, 200, pages[page-1])
		}
	}
	api.handle("GET "+repoBase+"/issues/7/timeline", timeline(
		[]obj{
			labeled("labeled", "kojo:commit", "ana"),
			{"event": "commented", "actor": obj{"login": "ana"}, "body": "please fix"},
			labeled("unlabeled", "kojo:commit", "bob"),
		},
		[]obj{labeled("labeled", "KOJO:Commit", "carol"), labeled("labeled", "bug", "dan")},
	))
	api.handle("GET "+repoBase+"/issues/8/timeline", timeline(
		[]obj{labeled("labeled", "kojo:commit", "ana")},
		[]obj{labeled("unlabeled", "kojo:commit", "bob")},
	))
	api.json("GET "+repoBase+"/issues/9/timeline", 200, []obj{labeled("labeled", "bug", "dan")})

	by, err := f.LabelAddedBy(t.Context(), testRepo, 7, "kojo:commit")
	require.NoError(t, err)
	assert.Equal(t, "carol", by, "the latest addition, on the second page, compared without case")
	q, err := url.ParseQuery(api.last("GET " + repoBase + "/issues/7/timeline").Query)
	require.NoError(t, err)
	assert.Equal(t, "100", q.Get("per_page"), "100 a page")
	assert.Equal(t, "2", q.Get("page"))

	by, err = f.LabelAddedBy(t.Context(), testRepo, 8, "kojo:commit")
	require.NoError(t, err)
	assert.Empty(t, by, "removed since")
	by, err = f.LabelAddedBy(t.Context(), testRepo, 9, "kojo:commit")
	require.NoError(t, err)
	assert.Empty(t, by, "never added")
}
