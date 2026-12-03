package forgejo

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// The payloads follow the PullReview and PullReviewComment objects of the
// Forgejo and Gitea API (GET /repos/{owner}/{repo}/pulls/{index}/reviews and
// .../reviews/{id}/comments).
func TestListReviewComments(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.json("GET "+repoBase+"/pulls/8/reviews", 200, []obj{
		{"id": 1, "user": obj{"login": "bob"}, "body": "Use a constant.", "state": "REQUEST_CHANGES", "comments_count": 2,
			"html_url": "https://code.example/acme/widgets/pulls/8#issuecomment-1", "submitted_at": "2026-12-01T10:00:00Z"},
		{"id": 2, "user": obj{"login": "ana"}, "body": "", "state": "APPROVED", "comments_count": 0, "submitted_at": "2026-12-01T10:05:00Z"},
		{"id": 3, "user": obj{"login": "ana"}, "body": "draft", "state": "PENDING", "comments_count": 1},
		{"id": 4, "user": obj{"login": "eve"}, "body": "ignore", "state": "COMMENT", "dismissed": true, "comments_count": 1,
			"submitted_at": "2026-12-01T10:06:00Z"},
		{"id": 5, "user": obj{"login": "bob"}, "body": "", "state": "COMMENT", "stale": true, "comments_count": 1,
			"submitted_at": "2026-12-01T09:00:00Z"},
	})
	api.json("GET "+repoBase+"/pulls/8/reviews/1/comments", 200, []obj{
		{"id": 11, "user": obj{"login": "bob"}, "body": "This is 5, not -1.", "path": "add.sh", "position": 2, "original_position": 0,
			"diff_hunk": "@@ -1,2 +1,2 @@", "html_url": "https://code.example/acme/widgets/pulls/8/files#issuecomment-11",
			"created_at": "2026-12-01T09:59:00Z"},
		{"id": 12, "user": obj{"login": "bob"}, "body": "Why remove it?", "path": "old.sh", "position": 0, "original_position": 6,
			"created_at": "2026-12-01T09:59:30Z"},
	})
	api.json("GET "+repoBase+"/pulls/8/reviews/5/comments", 200, []obj{
		{"id": 13, "user": obj{"login": "bob"}, "body": "Earlier.", "path": "add.sh", "position": 1, "created_at": "2026-12-01T08:59:00Z"},
	})
	got, err := f.ListReviewComments(t.Context(), testRepo, 8)
	require.NoError(t, err)
	at := func(h, m, s int) time.Time { return time.Date(2026, 12, 1, h, m, s, 0, time.UTC) }
	assert.Equal(t, []forge.ReviewComment{
		{ID: "13", Author: "bob", Body: "Earlier.", Path: "add.sh", Line: 1, Outdated: true, CreatedAt: at(8, 59, 0)},
		{ID: "11", Author: "bob", Body: "This is 5, not -1.", Path: "add.sh", Line: 2, DiffHunk: "@@ -1,2 +1,2 @@",
			HTMLURL: "https://code.example/acme/widgets/pulls/8/files#issuecomment-11", CreatedAt: at(9, 59, 0)},
		{ID: "12", Author: "bob", Body: "Why remove it?", Path: "old.sh", Line: 6, CreatedAt: at(9, 59, 30)},
		{ID: "review-1", Author: "bob", Body: "Use a constant.", State: forge.ReviewChangesRequested,
			HTMLURL: "https://code.example/acme/widgets/pulls/8#issuecomment-1", CreatedAt: at(10, 0, 0)},
	}, got, "oldest first; a pending review and a dismissed one are left out with their comments")
	assert.Equal(t, 0, api.count("GET "+repoBase+"/pulls/8/reviews/2/comments"), "a review without comments is not read")
	assert.Equal(t, 0, api.count("GET "+repoBase+"/pulls/8/reviews/4/comments"))
}

func TestCheckRuns(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.json("GET "+repoBase+"/commits/abc123/status", 200, obj{"state": "failure", "total_count": 3, "statuses": []obj{
		{"context": "test / unit (push)", "status": "failure", "description": "Failing after 12s", "target_url": "https://code.example/actions/runs/4"},
		{"context": "lint", "status": "warning", "description": "2 warnings"},
		{"context": "build", "status": "pending"},
	}})
	got, err := f.CheckRuns(t.Context(), testRepo, "abc123")
	require.NoError(t, err)
	assert.Equal(t, []forge.CheckRun{
		{Name: "test / unit (push)", State: forge.ChecksFailure, URL: "https://code.example/actions/runs/4", Output: "Failing after 12s"},
		{Name: "lint", State: forge.ChecksSuccess, Output: "2 warnings"},
		{Name: "build", State: forge.ChecksPending},
	}, got)
}

func TestCommitFiles_ExpectedHead(t *testing.T) {
	t.Parallel()
	ctx := forge.WithExpectedHead(context.Background(), "c5")
	change := []forge.FileChange{{Path: "README.md", Content: []byte("new\n")}}
	setup := func(t *testing.T, head string, commit func(http.ResponseWriter)) (*fakeAPI, *Forge) {
		api, f := newFake(t)
		api.json("GET "+repoBase+"/branches/kojo/fix-12", 200, obj{"name": "kojo/fix-12", "commit": obj{"id": head}})
		api.handle("GET "+repoBase+"/contents/README.md", func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "c5", r.URL.Query().Get("ref"), "the blob is read in the commit the change was built on")
			reply(w, 200, obj{"type": "file", "sha": "blob-at-c5"})
		})
		api.handle("POST "+repoBase+"/contents", func(w http.ResponseWriter, _ *http.Request) { commit(w) })
		return api, f
	}

	t.Run("at the expected head: the blob read there is the one replaced", func(t *testing.T) {
		t.Parallel()
		api, f := setup(t, "c5", func(w http.ResponseWriter) { reply(w, 201, obj{"commit": obj{"sha": "c6"}}) })
		sha, err := f.CommitFiles(ctx, testRepo, "kojo/fix-12", "msg", change)
		require.NoError(t, err)
		assert.Equal(t, "c6", sha)
		files := bodyOf(t, api.last("POST "+repoBase+"/contents"))["files"].([]any)
		assert.Equal(t, "blob-at-c5", files[0].(map[string]any)["sha"])
	})

	t.Run("elsewhere: nothing is written", func(t *testing.T) {
		t.Parallel()
		api, f := setup(t, "c9", func(w http.ResponseWriter) { reply(w, 201, obj{"commit": obj{"sha": "c10"}}) })
		_, err := f.CommitFiles(ctx, testRepo, "kojo/fix-12", "msg", change)
		require.ErrorIs(t, err, forge.ErrHeadMoved)
		assert.Equal(t, 0, api.count("POST "+repoBase+"/contents"))
	})

	t.Run("the file changed after the branch was read: refused, and ErrHeadMoved", func(t *testing.T) {
		t.Parallel()
		_, f := setup(t, "c5", func(w http.ResponseWriter) {
			reply(w, 422, obj{"message": "sha does not match [given: blob-at-c5, expected: blob-later]"})
		})
		_, err := f.CommitFiles(ctx, testRepo, "kojo/fix-12", "msg", change)
		require.ErrorIs(t, err, forge.ErrHeadMoved)
	})
}
