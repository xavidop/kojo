package gitlab

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// The notes follow GitLab's documentation of merge request notes and of
// diff notes ("Create a new thread in the merge request diff"): a note on a
// line of the diff has a position, a note on the merge request itself none.
func TestListReviewComments(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.json("GET "+proj+"/merge_requests/8", 200, mrJSON(8, "opened", false))
	api.json("GET "+proj+"/merge_requests/8/notes", 200, []obj{
		{"id": 301, "body": "Thanks!", "author": obj{"username": "ana"}, "system": false, "created_at": "2026-12-01T10:00:00Z"},
		{"id": 302, "body": "added 1 commit", "author": obj{"username": "ana"}, "system": true, "created_at": "2026-12-01T10:01:00Z"},
		{"id": 303, "type": "DiffNote", "body": "Name this constant.", "author": obj{"username": "bob"}, "system": false,
			"created_at": "2026-12-01T10:02:00Z",
			"position": obj{"base_sha": "b", "start_sha": "s", "head_sha": "h", "position_type": "text",
				"old_path": "add.sh", "new_path": "add.sh", "old_line": nil, "new_line": 4}},
		{"id": 304, "type": "DiffNote", "body": "Why remove this?", "author": obj{"username": "bob"}, "system": false,
			"created_at": "2026-12-01T10:03:00Z",
			"position":   obj{"position_type": "text", "old_path": "old.sh", "new_path": "old.sh", "old_line": 7, "new_line": nil}},
	})
	got, err := f.ListReviewComments(t.Context(), testRepo, 8)
	require.NoError(t, err)
	mr := "https://gitlab.com/acme/tools/widgets/-/merge_requests/8"
	assert.Equal(t, []forge.ReviewComment{
		{ID: "303", Author: "bob", Body: "Name this constant.", Path: "add.sh", Line: 4, HTMLURL: mr + "#note_303",
			CreatedAt: time.Date(2026, 12, 1, 10, 2, 0, 0, time.UTC)},
		{ID: "304", Author: "bob", Body: "Why remove this?", Path: "old.sh", Line: 7, HTMLURL: mr + "#note_304",
			CreatedAt: time.Date(2026, 12, 1, 10, 3, 0, 0, time.UTC)},
	}, got, "only the notes on lines of the diff")

	_, err = f.ListReviewComments(t.Context(), testRepo, 9)
	require.ErrorIs(t, err, forge.ErrNotFound)
}

func TestCheckRuns(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.json("GET "+proj+"/pipelines", 200, []obj{
		{"id": 12, "ref": "kojo/fix-12", "source": "push"},
		{"id": 11, "ref": "kojo/fix-12", "source": "push"}, // older: not read
	})
	api.json("GET "+proj+"/pipelines/12/jobs", 200, []obj{
		{"id": 70, "name": "test", "status": "failed", "failure_reason": "script_failure", "web_url": "https://gitlab.com/j/70"},
		{"id": 71, "name": "lint", "status": "failed", "allow_failure": true, "web_url": "https://gitlab.com/j/71"},
		{"id": 72, "name": "build", "status": "success"},
		{"id": 73, "name": "deploy", "status": "manual"},
	})
	api.handle("GET "+proj+"/jobs/70/trace", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("section_start:1700000000:step_script\r\x1b[0K\x1b[32;1m$ sh test.sh\x1b[0;m\nexpected 5, got -1\r\nsection_end:1700000001:step_script\r\x1b[0K\x1b[31;1mERROR: Job failed: exit code 1\x1b[0;m\n"))
	})
	got, err := f.CheckRuns(t.Context(), testRepo, "abc123")
	require.NoError(t, err)
	assert.Equal(t, []forge.CheckRun{
		{Name: "test", State: forge.ChecksFailure, URL: "https://gitlab.com/j/70",
			Output: "failure reason: script_failure\n\n$ sh test.sh\nexpected 5, got -1\n\nERROR: Job failed: exit code 1"},
		{Name: "lint", State: forge.ChecksSuccess, URL: "https://gitlab.com/j/71"},
		{Name: "build", State: forge.ChecksSuccess},
		{Name: "deploy", State: forge.ChecksPending},
	}, got)
	assert.Equal(t, 0, api.count("GET "+proj+"/pipelines/11/jobs"))
	q, err := url.ParseQuery(api.last("GET " + proj + "/pipelines").Query)
	require.NoError(t, err)
	assert.Equal(t, "abc123", q.Get("sha"))

	t.Run("no pipelines: the commit statuses", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json("GET "+proj+"/pipelines", 200, []obj{})
		api.json("GET "+proj+"/repository/commits/abc123/statuses", 200, []obj{
			{"name": "ci/external", "status": "failed", "description": "2 tests failed", "target_url": "https://ci.example/1"},
			{"name": "ci/external", "status": "success"}, // older
		})
		got, err := f.CheckRuns(t.Context(), testRepo, "abc123")
		require.NoError(t, err)
		assert.Equal(t, []forge.CheckRun{{Name: "ci/external", State: forge.ChecksFailure, URL: "https://ci.example/1", Output: "2 tests failed"}}, got)
	})
}

func TestCommitFiles_ExpectedHead(t *testing.T) {
	t.Parallel()
	branch := "/repository/branches/" + url.PathEscape("kojo/fix-12")
	setup := func(t *testing.T, head string, commit func(http.ResponseWriter)) (*fakeAPI, *Forge) {
		api, f := newFake(t)
		api.json("GET "+proj+branch, 200, obj{"name": "kojo/fix-12", "commit": obj{"id": head}})
		for p, last := range map[string]string{"README.md": "c3", "old.txt": "c1"} {
			api.handle("HEAD "+proj+"/repository/files/"+url.PathEscape(p), func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "c5", r.URL.Query().Get("ref"), "files are looked at in the commit the change was built on")
				w.Header().Set("X-Gitlab-Last-Commit-Id", last)
				w.WriteHeader(200)
			})
		}
		api.handle("POST "+proj+"/repository/commits", func(w http.ResponseWriter, _ *http.Request) { commit(w) })
		return api, f
	}
	changes := []forge.FileChange{
		{Path: "README.md", Content: []byte("new\n")},
		{Path: "new.txt", Content: []byte("x\n")},
		{Path: "old.txt", Delete: true},
	}
	ctx := forge.WithExpectedHead(context.Background(), "c5")

	t.Run("at the expected head: each update and delete names the file's last commit", func(t *testing.T) {
		t.Parallel()
		api, f := setup(t, "c5", func(w http.ResponseWriter) { reply(w, 201, obj{"id": "c6"}) })
		sha, err := f.CommitFiles(ctx, testRepo, "kojo/fix-12", "msg", changes)
		require.NoError(t, err)
		assert.Equal(t, "c6", sha)
		var got []string
		for _, a := range bodyOf(t, api.last("POST "+proj+"/repository/commits"))["actions"].([]any) {
			m := a.(map[string]any)
			got = append(got, strings.TrimSpace(m["action"].(string)+" "+m["file_path"].(string)+" "+asString(m["last_commit_id"])))
		}
		assert.Equal(t, []string{"update README.md c3", "create new.txt", "delete old.txt c1"}, got)
	})

	t.Run("elsewhere: nothing is written", func(t *testing.T) {
		t.Parallel()
		api, f := setup(t, "c9", func(w http.ResponseWriter) { reply(w, 201, obj{"id": "c10"}) })
		_, err := f.CommitFiles(ctx, testRepo, "kojo/fix-12", "msg", changes)
		require.ErrorIs(t, err, forge.ErrHeadMoved)
		assert.Equal(t, 0, api.count("POST "+proj+"/repository/commits"))
	})

	t.Run("a file changed after the branch was read: refused, and ErrHeadMoved", func(t *testing.T) {
		t.Parallel()
		_, f := setup(t, "c5", func(w http.ResponseWriter) {
			reply(w, 400, obj{"message": "You are attempting to update a file that has changed since you started editing it."})
		})
		_, err := f.CommitFiles(ctx, testRepo, "kojo/fix-12", "msg", changes)
		require.ErrorIs(t, err, forge.ErrHeadMoved)
	})
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}
