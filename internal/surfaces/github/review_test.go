package github

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// The payloads follow the examples of GitHub's REST documentation for "List
// review comments on a pull request" and "List reviews for a pull request".
func TestListReviewComments(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	line := 14
	api.json("GET "+repoBase+"/pulls/12/comments", 200, []obj{
		{"id": 10, "user": obj{"login": "octocat"}, "body": "Great stuff!", "path": "file1.txt", "line": line, "original_line": 12,
			"diff_hunk": "@@ -16,33 +16,40 @@ public class Connection : IConnection...", "html_url": "https://github.com/acme/widgets/pull/12#discussion-diff-10",
			"created_at": "2026-12-01T10:05:00Z"},
		{"id": 11, "user": obj{"login": "hubot"}, "body": "This moved.", "path": "file2.txt", "line": nil, "original_line": 3,
			"created_at": "2026-12-01T10:01:00Z"},
	})
	api.json("GET "+repoBase+"/pulls/12/reviews", 200, []obj{
		{"id": 80, "user": obj{"login": "octocat"}, "body": "Please use a constant here.", "state": "CHANGES_REQUESTED",
			"html_url": "https://github.com/acme/widgets/pull/12#pullrequestreview-80", "submitted_at": "2026-12-01T10:06:00Z"},
		{"id": 81, "user": obj{"login": "hubot"}, "body": "", "state": "APPROVED", "submitted_at": "2026-12-01T10:07:00Z"},
		{"id": 82, "user": obj{"login": "hubot"}, "body": "draft thoughts", "state": "PENDING"},
		{"id": 83, "user": obj{"login": "hubot"}, "body": "set aside", "state": "DISMISSED", "submitted_at": "2026-12-01T10:08:00Z"},
	})

	got, err := f.ListReviewComments(t.Context(), testRepo, 12)
	require.NoError(t, err)
	at := func(s string) time.Time { v, _ := time.Parse(time.RFC3339, s); return v }
	assert.Equal(t, []forge.ReviewComment{
		{ID: "11", Author: "hubot", Body: "This moved.", Path: "file2.txt", Line: 3, Outdated: true, CreatedAt: at("2026-12-01T10:01:00Z")},
		{ID: "10", Author: "octocat", Body: "Great stuff!", Path: "file1.txt", Line: 14,
			DiffHunk: "@@ -16,33 +16,40 @@ public class Connection : IConnection...", HTMLURL: "https://github.com/acme/widgets/pull/12#discussion-diff-10",
			CreatedAt: at("2026-12-01T10:05:00Z")},
		{ID: "review-80", Author: "octocat", Body: "Please use a constant here.", State: forge.ReviewChangesRequested,
			HTMLURL: "https://github.com/acme/widgets/pull/12#pullrequestreview-80", CreatedAt: at("2026-12-01T10:06:00Z")},
	}, got, "oldest first; a review without text, a pending one and a dismissed one are left out")

	_, err = f.ListReviewComments(t.Context(), testRepo, 99)
	require.ErrorIs(t, err, forge.ErrNotFound)
}

func TestCheckRuns(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.json("GET "+repoBase+"/commits/abc123/check-runs", 200, obj{"total_count": 3, "check_runs": []obj{
		{"name": "test", "status": "completed", "conclusion": "failure", "html_url": "https://github.com/acme/widgets/runs/4",
			"output": obj{"title": "1 test failed", "summary": "TestAdd failed", "text": "--- FAIL: TestAdd\n    add_test.go:9: got 1, want 5"}},
		{"name": "lint", "status": "completed", "conclusion": "skipped", "details_url": "https://ci.example/lint"},
		{"name": "build", "status": "in_progress"},
	}})
	api.json("GET "+repoBase+"/commits/abc123/status", 200, obj{"state": "failure", "total_count": 1, "statuses": []obj{
		{"context": "ci/legacy", "state": "error", "description": "The build errored", "target_url": "https://ci.example/7"},
	}})
	got, err := f.CheckRuns(t.Context(), testRepo, "abc123")
	require.NoError(t, err)
	assert.Equal(t, []forge.CheckRun{
		{Name: "test", State: forge.ChecksFailure, URL: "https://github.com/acme/widgets/runs/4",
			Output: "1 test failed\n\nTestAdd failed\n\n--- FAIL: TestAdd\n    add_test.go:9: got 1, want 5"},
		{Name: "lint", State: forge.ChecksSuccess, URL: "https://ci.example/lint"},
		{Name: "build", State: forge.ChecksPending},
		{Name: "ci/legacy", State: forge.ChecksFailure, URL: "https://ci.example/7", Output: "The build errored"},
	}, got)

	t.Run("statuses not readable: the runs", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json("GET "+repoBase+"/commits/abc123/check-runs", 200, obj{"check_runs": []obj{{"name": "test", "status": "completed", "conclusion": "success"}}})
		api.json("GET "+repoBase+"/commits/abc123/status", 403, obj{"message": "Resource not accessible by integration"})
		got, err := f.CheckRuns(t.Context(), testRepo, "abc123")
		require.NoError(t, err)
		assert.Equal(t, []forge.CheckRun{{Name: "test", State: forge.ChecksSuccess}}, got)
	})

	t.Run("a long output keeps its end", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		long := make([]byte, forge.MaxCheckOutput+100)
		for i := range long {
			long[i] = 'x'
		}
		api.json("GET "+repoBase+"/commits/abc123/check-runs", 200, obj{"check_runs": []obj{
			{"name": "test", "status": "completed", "conclusion": "failure", "output": obj{"text": string(long) + "THE END"}}}})
		api.json("GET "+repoBase+"/commits/abc123/status", 200, obj{"statuses": []obj{}})
		got, err := f.CheckRuns(t.Context(), testRepo, "abc123")
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Len(t, got[0].Output, forge.MaxCheckOutput)
		assert.Contains(t, got[0].Output, "THE END")
	})
}

func TestCommitFiles_ExpectedHead(t *testing.T) {
	t.Parallel()
	change := []forge.FileChange{{Path: "a.go", Content: []byte("x")}}
	pinned := func(sha string) context.Context { return forge.WithExpectedHead(context.Background(), sha) }

	t.Run("at the expected head: committed on top of it", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		g := newGitStore(api)
		g.refs["kojo/fix-12"] = "c0"
		api.json("GET "+repoBase+"/git/commits/c0", 200, obj{"sha": "c0", "tree": obj{"sha": "t0"}})
		sha, err := f.CommitFiles(pinned("c0"), testRepo, "kojo/fix-12", "msg", change)
		require.NoError(t, err)
		g.mu.Lock()
		defer g.mu.Unlock()
		assert.Equal(t, sha, g.refs["kojo/fix-12"])
		assert.Equal(t, []any{"c0"}, g.commits[sha]["parents"])
	})

	t.Run("elsewhere: nothing is written", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		g := newGitStore(api)
		g.refs["kojo/fix-12"] = "c-someone-else"
		_, err := f.CommitFiles(pinned("c0"), testRepo, "kojo/fix-12", "msg", change)
		require.ErrorIs(t, err, forge.ErrHeadMoved)
		assert.Equal(t, 0, api.count("POST "+repoBase+"/git/blobs"))
		assert.Equal(t, "c-someone-else", g.refs["kojo/fix-12"])
	})

	t.Run("moved after it was read: the refused update is ErrHeadMoved", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		g := newGitStore(api)
		g.refs["kojo/fix-12"] = "c0"
		api.handle("GET "+repoBase+"/git/commits/c0", func(w http.ResponseWriter, _ *http.Request) {
			g.mu.Lock()
			g.refs["kojo/fix-12"] = "c-someone-else"
			g.mu.Unlock()
			reply(w, 200, obj{"tree": obj{"sha": "t0"}})
		})
		_, err := f.CommitFiles(pinned("c0"), testRepo, "kojo/fix-12", "msg", change)
		require.ErrorIs(t, err, forge.ErrHeadMoved)
		assert.Equal(t, "c-someone-else", g.refs["kojo/fix-12"])
	})
}
