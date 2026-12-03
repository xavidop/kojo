package bitbucket

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/surfaces/forge"
)

func TestListReviewComments(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	to, from := 42, 7
	api.handle("GET "+repoBase+"/pullrequests/12/comments", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			reply(w, 200, obj{"values": []obj{
				{"id": 30, "content": obj{"raw": "on a removed line"}, "user": account("557058:bob", "bob"), "created_on": "2026-12-01T09:00:00+00:00",
					"inline": obj{"path": "old.go", "from": from, "to": nil}},
			}})
			return
		}
		reply(w, 200, obj{"values": []obj{
			{"id": 10, "content": obj{"raw": "conversation"}, "user": account("557058:alice", "alice"), "created_on": "2026-12-01T08:00:00+00:00"},
			{"id": 20, "content": obj{"raw": "This loop never ends."}, "user": account("557058:alice", "alice"), "created_on": "2026-12-01T10:00:00+00:00",
				"inline": obj{"path": "widget/widget.go", "from": nil, "to": to},
				"links":  obj{"html": obj{"href": "https://bitbucket.org/acme/widgets/pull-requests/12/_/diff#comment-20"}}},
			{"id": 25, "content": obj{"raw": "not yet"}, "pending": true, "user": account("557058:bob", "bob"), "created_on": "2026-12-01T11:00:00+00:00",
				"inline": obj{"path": "widget/widget.go", "to": to}},
		}, "next": api.url(repoBase + "/pullrequests/12/comments?page=2")})
	})

	got, err := f.ListReviewComments(t.Context(), testRepo, 12)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, forge.ReviewComment{ID: "30", Author: "557058:bob", Body: "on a removed line", Path: "old.go", Line: 7,
		CreatedAt: got[0].CreatedAt}, got[0], "oldest first, the old line of a removed one")
	assert.Equal(t, "20", got[1].ID)
	assert.Equal(t, "widget/widget.go", got[1].Path)
	assert.Equal(t, 42, got[1].Line)
	assert.Empty(t, got[1].State, "a Bitbucket review has no text of its own")
	assert.Equal(t, "https://bitbucket.org/acme/widgets/pull-requests/12/_/diff#comment-20", got[1].HTMLURL)
}

func TestListReviewCommentsKeepsTheNewest(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	var values []obj
	for i := range forge.MaxReviewComments + 5 {
		values = append(values, obj{"id": i + 1, "content": obj{"raw": fmt.Sprint(i + 1)}, "user": account("557058:a", "a"),
			"created_on": fmt.Sprintf("2026-12-01T%02d:%02d:00+00:00", i/60, i%60), "inline": obj{"path": "a.go", "to": 1}})
	}
	api.json("GET "+repoBase+"/pullrequests/12/comments", 200, obj{"values": values})
	got, err := f.ListReviewComments(t.Context(), testRepo, 12)
	require.NoError(t, err)
	require.Len(t, got, forge.MaxReviewComments)
	assert.Equal(t, "6", got[0].ID)
	assert.Equal(t, fmt.Sprint(forge.MaxReviewComments+5), got[len(got)-1].ID)
}

func TestCheckRuns(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.json("GET "+repoBase+"/commit/"+headSHA+"/statuses", 200, obj{"values": []obj{
		{"type": "build", "key": "{8f4b9a3e-pipeline}", "name": "Pipeline #42 for kojo/fix-12", "state": "FAILED",
			"description": "Build failed", "url": "https://bitbucket.org/acme/widgets/pipelines/results/42"},
		{"type": "build", "key": "lint", "name": "", "state": "SUCCESSFUL", "description": "  clean  "},
		{"type": "build", "key": "deploy", "name": "Deploy", "state": "INPROGRESS"},
	}})
	run := "{8f4b9a3e-2c1d-4e5f-9a8b-7c6d5e4f3a2b}"
	api.handle("GET "+repoBase+"/pipelines", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		assert.Equal(t, headSHA, q.Get("target.commit.hash"))
		assert.Equal(t, "-created_on", q.Get("sort"))
		reply(w, 200, obj{"values": []obj{
			{"uuid": run, "build_number": 42, "state": obj{"name": "COMPLETED", "result": obj{"name": "FAILED"}}},
			{"uuid": "{passed}", "build_number": 41, "state": obj{"name": "COMPLETED", "result": obj{"name": "SUCCESSFUL"}}},
			{"uuid": "{running}", "build_number": 43, "state": obj{"name": "IN_PROGRESS"}},
		}})
	})
	steps := "/pipelines/%7B8f4b9a3e-2c1d-4e5f-9a8b-7c6d5e4f3a2b%7D/steps"
	api.json("GET "+repoBase+steps, 200, obj{"values": []obj{
		{"uuid": "{s1}", "name": "Build", "state": obj{"name": "COMPLETED", "result": obj{"name": "SUCCESSFUL"}}},
		{"uuid": "{s2}", "name": "Test", "state": obj{"name": "COMPLETED", "result": obj{"name": "FAILED"}}},
		{"uuid": "{s3}", "state": obj{"name": "COMPLETED", "result": obj{"name": "ERROR"}}},
	}})
	longLog := strings.Repeat("x", forge.MaxCheckOutput) + "\nFAIL: TestWidget (0.01s)\n"
	api.handle("GET "+repoBase+steps+"/%7Bs2%7D/log", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, fmt.Sprintf("bytes=-%d", forge.MaxCheckOutput), r.Header.Get("Range"))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte(longLog[len(longLog)-forge.MaxCheckOutput:]))
	})
	// A log shorter than the range is read whole.
	api.handle("GET "+repoBase+steps+"/%7Bs3%7D/log", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		_, _ = w.Write([]byte("error: no space left on device\n"))
	})

	runs, err := f.CheckRuns(t.Context(), testRepo, headSHA)
	require.NoError(t, err)
	require.Len(t, runs, 5)
	assert.Equal(t, forge.CheckRun{Name: "Pipeline #42 for kojo/fix-12", State: forge.ChecksFailure, Output: "Build failed",
		URL: "https://bitbucket.org/acme/widgets/pipelines/results/42"}, runs[0])
	assert.Equal(t, forge.CheckRun{Name: "lint", State: forge.ChecksSuccess, Output: "clean"}, runs[1], "the key names a status without a name")
	assert.Equal(t, forge.ChecksPending, runs[2].State)
	assert.Equal(t, "Pipelines #42: Test", runs[3].Name)
	assert.Equal(t, forge.ChecksFailure, runs[3].State)
	assert.True(t, strings.HasSuffix(runs[3].Output, "FAIL: TestWidget (0.01s)"), "the end of the log")
	assert.LessOrEqual(t, len(runs[3].Output), forge.MaxCheckOutput)
	assert.Equal(t, "Pipelines #42: step 2", runs[4].Name, "a step without a name")
	assert.Equal(t, "error: no space left on device", runs[4].Output)
	assert.Zero(t, api.count("GET "+repoBase+"/pipelines/%7Bpassed%7D/steps"), "only failed runs are read")

	t.Run("without Pipelines, the statuses alone", func(t *testing.T) {
		api.json("GET "+repoBase+"/pipelines", 404, obj{"type": "error", "error": obj{"message": "not enabled"}})
		runs, err := f.CheckRuns(t.Context(), testRepo, headSHA)
		require.NoError(t, err)
		assert.Len(t, runs, 3)
	})
}
