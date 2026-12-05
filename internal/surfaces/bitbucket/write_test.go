package bitbucket

import (
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/surfaces/forge"
)

func TestOnlyKojoBranchesAreWritten(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	change := []forge.FileChange{{Path: "a.go", Content: []byte("package a\n")}}

	refused := []string{"main", "master", "release/1.x", "", "kojo", "kojo/", "Kojo/fix", "feature/kojo/fix", "refs/heads/kojo/fix"}
	for _, branch := range refused {
		err := f.CreateBranch(t.Context(), testRepo, branch, headSHA)
		require.ErrorContains(t, err, "only pushes to kojo/* branches", branch)
		_, err = f.CommitFiles(t.Context(), testRepo, branch, "msg", change)
		require.ErrorContains(t, err, "only pushes to kojo/* branches", branch)
	}
	for _, branch := range []string{"kojo/a..b", "kojo/a b", "kojo/x.lock", "kojo//x", "kojo/x/", `kojo/a"b`} {
		err := f.CreateBranch(t.Context(), testRepo, branch, headSHA)
		require.ErrorContains(t, err, "not a valid branch name", branch)
		_, err = f.CommitFiles(t.Context(), testRepo, branch, "msg", change)
		require.ErrorContains(t, err, "not a valid branch name", branch)
	}

	bad := map[string][]forge.FileChange{
		"at least one file change": nil,
		"not a clean path":         {{Path: "/etc/passwd"}},
		"inside .git":              {{Path: ".git/hooks/pre-commit"}},
		"changed twice":            {{Path: "a"}, {Path: "a"}},
		"only 100644 and 100755":   {{Path: "link", Mode: "120000"}},
		"double quote":             {{Path: `say "hi".txt`}},
		"control":                  {{Path: "a\r\nContent-Type: x"}},
	}
	for want, changes := range bad {
		_, err := f.CommitFiles(t.Context(), testRepo, "kojo/fix-12", "msg", changes)
		require.Error(t, err, want)
		if want != "double quote" && want != "control" {
			require.ErrorContains(t, err, want)
		}
	}
	_, err := f.CommitFiles(t.Context(), testRepo, "kojo/fix-12", " ", change)
	require.ErrorContains(t, err, "needs a message")
	assert.Empty(t, api.seen(), "a refused write makes no request at all")
}

func TestCreateBranch(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.json("POST "+repoBase+"/refs/branches", 201, branchRef("kojo/fix-12", baseSHA))
	require.NoError(t, f.CreateBranch(t.Context(), testRepo, "kojo/fix-12", baseSHA))
	assert.Equal(t, map[string]any{"name": "kojo/fix-12", "target": map[string]any{"hash": baseSHA}},
		bodyOf(t, api.last("POST "+repoBase+"/refs/branches")))

	api.json("POST "+repoBase+"/refs/branches", 400, obj{"type": "error", "error": obj{"message": "BRANCH_ALREADY_EXISTS"}})
	require.ErrorContains(t, f.CreateBranch(t.Context(), testRepo, "kojo/fix-12", baseSHA), "BRANCH_ALREADY_EXISTS")
}

// formPart is one part of a POST /src body.
type formPart struct {
	disposition string
	params      map[string]string
	value       string
}

// parts reads a multipart body in order.
func parts(t *testing.T, r *http.Request) []formPart {
	t.Helper()
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	require.NoError(t, err)
	require.Equal(t, "multipart/form-data", mediaType)
	mr := multipart.NewReader(r.Body, params["boundary"])
	var out []formPart
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			return out
		}
		require.NoError(t, err)
		b, err := io.ReadAll(p)
		require.NoError(t, err)
		disp := p.Header.Get("Content-Disposition")
		_, dp, err := mime.ParseMediaType(disp)
		require.NoError(t, err, disp)
		out = append(out, formPart{disposition: disp, params: dp, value: string(b)})
	}
}

func TestCommitFiles(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	const newSHA = "0a1b2c3d4e5f60718293a4b5c6d7e8f901234567"
	api.json("GET "+repoBase+"/refs/branches/kojo/fix-12", 200, branchRef("kojo/fix-12", headSHA))
	var got []formPart
	api.handle("POST "+repoBase+"/src", func(w http.ResponseWriter, r *http.Request) {
		got = parts(t, r)
		w.Header().Set("Location", api.url(repoBase+"/commit/"+newSHA))
		w.WriteHeader(http.StatusCreated)
	})

	sha, err := f.CommitFiles(t.Context(), testRepo, "kojo/fix-12", "fix: the widget\n\nLonger text.", []forge.FileChange{
		{Path: "widget/widget.go", Content: []byte("package widget\n")},
		{Path: "scripts/run.sh", Content: []byte("#!/bin/sh\n"), Mode: "100755"},
		{Path: "message", Content: []byte("a file named like a field\n")},
		{Path: "old.txt", Delete: true},
	})
	require.NoError(t, err)
	assert.Equal(t, newSHA, sha)

	fields := map[string][]string{}
	files := map[string]formPart{}
	for _, p := range got {
		if _, isFile := p.params["filename"]; isFile {
			files[p.params["name"]] = p
		} else {
			fields[p.params["name"]] = append(fields[p.params["name"]], p.value)
		}
	}
	assert.Equal(t, map[string][]string{
		"message": {"fix: the widget\n\nLonger text."},
		"branch":  {"kojo/fix-12"},
		"parents": {headSHA},
		"files":   {"/old.txt"},
	}, fields, "the parent is the head the branch was read at")
	require.Len(t, files, 3)
	assert.Equal(t, "package widget\n", files["/widget/widget.go"].value)
	assert.Equal(t, "widget.go", files["/widget/widget.go"].params["filename"])
	assert.NotContains(t, files["/widget/widget.go"].disposition, "x-attributes")
	assert.Equal(t, "executable", files["/scripts/run.sh"].params["x-attributes"])
	assert.Equal(t, "a file named like a field\n", files["/message"].value, "a leading slash keeps it a file")

	t.Run("without a Location, the branch says what was written", func(t *testing.T) {
		api.handle("POST "+repoBase+"/src", func(w http.ResponseWriter, _ *http.Request) {
			api.json("GET "+repoBase+"/refs/branches/kojo/fix-12", 200, branchRef("kojo/fix-12", newSHA, headSHA))
			w.WriteHeader(http.StatusCreated)
		})
		api.json("GET "+repoBase+"/refs/branches/kojo/fix-12", 200, branchRef("kojo/fix-12", headSHA))
		sha, err := f.CommitFiles(t.Context(), testRepo, "kojo/fix-12", "msg", []forge.FileChange{{Path: "a", Content: []byte("a")}})
		require.NoError(t, err)
		assert.Equal(t, newSHA, sha)

		// The head is not a child of the parent: someone pushed after.
		api.handle("POST "+repoBase+"/src", func(w http.ResponseWriter, _ *http.Request) {
			api.json("GET "+repoBase+"/refs/branches/kojo/fix-12", 200, branchRef("kojo/fix-12", mergeSHA, newSHA))
			w.WriteHeader(http.StatusCreated)
		})
		api.json("GET "+repoBase+"/refs/branches/kojo/fix-12", 200, branchRef("kojo/fix-12", headSHA))
		_, err = f.CommitFiles(t.Context(), testRepo, "kojo/fix-12", "msg", []forge.FileChange{{Path: "a", Content: []byte("a")}})
		require.ErrorContains(t, err, "cannot tell which commit was written")
	})

	t.Run("a missing branch", func(t *testing.T) {
		_, err := f.CommitFiles(t.Context(), testRepo, "kojo/none", "msg", []forge.FileChange{{Path: "a", Content: []byte("a")}})
		require.ErrorIs(t, err, forge.ErrNotFound)
	})
}

func TestCommitFilesWithAnExpectedHead(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.json("GET "+repoBase+"/refs/branches/kojo/fix-12", 200, branchRef("kojo/fix-12", headSHA))
	change := []forge.FileChange{{Path: "a.go", Content: []byte("package a\n")}}

	// Someone pushed after the follow-up read the branch.
	_, err := f.CommitFiles(forge.WithExpectedHead(t.Context(), baseSHA), testRepo, "kojo/fix-12", "msg", change)
	require.ErrorIs(t, err, forge.ErrHeadMoved)
	assert.Zero(t, api.count("POST "+repoBase+"/src"), "nothing is sent")

	// Someone pushes between the read and the commit: Bitbucket refuses a
	// parent that is no longer the head.
	api.json("POST "+repoBase+"/src", 409, obj{"type": "error", "error": obj{"message": "Parent " + headSHA + " is not the tip of kojo/fix-12"}})
	_, err = f.CommitFiles(forge.WithExpectedHead(t.Context(), headSHA), testRepo, "kojo/fix-12", "msg", change)
	require.ErrorIs(t, err, forge.ErrHeadMoved)
	var fields []string
	for _, p := range parts(t, requestOf(api.last("POST "+repoBase+"/src"))) {
		if p.params["name"] == "parents" {
			fields = append(fields, p.value)
		}
	}
	assert.Equal(t, []string{headSHA}, fields, "the commit is pinned to the expected head")

	_, err = f.CommitFiles(t.Context(), testRepo, "kojo/fix-12", "msg", change)
	require.Error(t, err)
	assert.NotErrorIs(t, err, forge.ErrHeadMoved, "without an expected head it is an ordinary failure")
	assert.ErrorContains(t, err, "the branch moved")

	api.handle("POST "+repoBase+"/src", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "https://api.bitbucket.org/2.0/repositories/acme/widgets/commit/"+mergeSHA)
		w.WriteHeader(http.StatusCreated)
	})
	sha, err := f.CommitFiles(forge.WithExpectedHead(t.Context(), headSHA), testRepo, "kojo/fix-12", "msg", change)
	require.NoError(t, err)
	assert.Equal(t, mergeSHA, sha)
}

// requestOf rebuilds a recorded request, for reading its body again.
func requestOf(r recorded) *http.Request {
	req, _ := http.NewRequest(r.Method, "http://fake"+r.Path, strings.NewReader(string(r.Body)))
	req.Header = r.Header
	return req
}

func TestOpenPR(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	opened := pull(13, "OPEN", true)
	opened["author"] = obj{"type": "user", "account_id": testBot, "uuid": testBotUUID}
	api.json("POST "+repoBase+"/pullrequests", 201, opened)
	api.commits(headSHA, baseSHA)

	pr, err := f.OpenPR(t.Context(), testRepo, forge.PRRequest{Head: "kojo/fix-12", Base: "main", Title: "Fix the widget", Body: "Fixes the widget.", Draft: true})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"title": "Fix the widget", "description": "Fixes the widget.", "draft": true,
		"source":      map[string]any{"branch": map[string]any{"name": "kojo/fix-12"}},
		"destination": map[string]any{"branch": map[string]any{"name": "main"}},
	}, bodyOf(t, api.last("POST "+repoBase+"/pullrequests")))
	assert.Equal(t, 13, pr.Number)
	assert.True(t, pr.Draft)
	assert.Equal(t, testBot, pr.Author)
	assert.Equal(t, headSHA, pr.HeadSHA)
	assert.Equal(t, baseSHA, pr.BaseSHA)
}

func TestComment(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.json("POST "+repoBase+"/pullrequests/12/comments", 201, obj{
		"id": 77, "content": obj{"raw": "Opened #13."}, "user": obj{"type": "user", "account_id": testBot},
		"created_on": "2026-12-03T10:00:00+00:00", "links": obj{"html": obj{"href": "https://bitbucket.org/acme/widgets/pull-requests/12/_/diff#comment-77"}},
	})
	c, err := f.Comment(forge.WithPullRequest(t.Context(), true), testRepo, 12, "Opened #13.")
	require.NoError(t, err)
	assert.Equal(t, "77", c.ID)
	assert.Equal(t, testBot, c.Author)
	assert.Equal(t, map[string]any{"content": map[string]any{"raw": "Opened #13."}}, bodyOf(t, api.last("POST "+repoBase+"/pullrequests/12/comments")))

	_, err = f.Comment(t.Context(), testRepo, 99, "nowhere")
	require.ErrorIs(t, err, forge.ErrNotFound)
}

func TestUpdatePR(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	draft := pull(13, "OPEN", true)
	draft["reviewers"] = []obj{account("557058:bob", "bob"), {"type": "user", "account_id": "557058:carol"}}
	api.json("GET "+repoBase+"/pullrequests/13", 200, draft)
	api.json("PUT "+repoBase+"/pullrequests/13", 200, draft)

	require.NoError(t, f.UpdatePR(t.Context(), testRepo, 13, "", "New description."))
	assert.Equal(t, map[string]any{
		"title": "Fix the widget", "description": "New description.", "draft": true,
		"reviewers": []any{map[string]any{"uuid": "{557058:bob-uuid}"}, map[string]any{"account_id": "557058:carol"}},
	}, bodyOf(t, api.last("PUT "+repoBase+"/pullrequests/13")), "the reviewers and the draft state go back as they were")

	require.NoError(t, f.UpdatePR(t.Context(), testRepo, 13, "New title", ""))
	body := bodyOf(t, api.last("PUT "+repoBase+"/pullrequests/13"))
	assert.Equal(t, "New title", body["title"])
	assert.Equal(t, "Fixes the widget.", body["description"], "an empty body leaves the description")

	before := len(api.seen())
	require.NoError(t, f.UpdatePR(t.Context(), testRepo, 13, "", ""))
	assert.Len(t, api.seen(), before, "nothing to change, nothing sent")

	require.ErrorIs(t, f.UpdatePR(t.Context(), testRepo, 99, "", "x"), forge.ErrNotFound)
}

func TestMergePR(t *testing.T) {
	t.Parallel()

	t.Run("pinned to the head", func(t *testing.T) {
		api, f := newFake(t)
		api.json("GET "+repoBase+"/pullrequests/12", 200, pull(12, "OPEN", false))
		api.commits(headSHA)
		merged := pull(12, "MERGED", false)
		api.json("POST "+repoBase+"/pullrequests/12/merge", 200, merged)

		require.NoError(t, f.MergePR(t.Context(), testRepo, 12, "squash", headSHA))
		assert.Equal(t, map[string]any{"type": "pullrequest", "merge_strategy": "squash"}, bodyOf(t, api.last("POST "+repoBase+"/pullrequests/12/merge")))
		require.NoError(t, f.MergePR(t.Context(), testRepo, 12, "", ""), "an empty head pins the merge to the head found")
		assert.Equal(t, "merge_commit", bodyOf(t, api.last("POST "+repoBase+"/pullrequests/12/merge"))["merge_strategy"])

		err := f.MergePR(t.Context(), testRepo, 12, "merge", baseSHA)
		require.ErrorIs(t, err, forge.ErrHeadMoved)
		assert.Equal(t, 2, api.count("POST "+repoBase+"/pullrequests/12/merge"), "a moved head is not merged")

		require.ErrorContains(t, f.MergePR(t.Context(), testRepo, 12, "octopus", headSHA), "not merge, squash or rebase")
		err = f.MergePR(t.Context(), testRepo, 12, "rebase", headSHA)
		require.ErrorContains(t, err, "does not allow the rebase_fast_forward merge strategy")
	})

	t.Run("a draft is marked ready first", func(t *testing.T) {
		api, f := newFake(t)
		draft := pull(12, "OPEN", true)
		draft["reviewers"] = []obj{account("557058:bob", "bob")}
		api.json("GET "+repoBase+"/pullrequests/12", 200, draft)
		api.commits(headSHA)
		api.json("PUT "+repoBase+"/pullrequests/12", 200, pull(12, "OPEN", false))
		api.json("POST "+repoBase+"/pullrequests/12/merge", 200, pull(12, "MERGED", false))

		require.NoError(t, f.MergePR(t.Context(), testRepo, 12, "merge", headSHA))
		put := bodyOf(t, api.last("PUT "+repoBase+"/pullrequests/12"))
		assert.Equal(t, false, put["draft"])
		assert.Equal(t, "Fix the widget", put["title"])
		assert.Len(t, put["reviewers"], 1)
		seen := api.seen()
		assert.Less(t, indexOf(seen, "PUT "+repoBase+"/pullrequests/12"), indexOf(seen, "POST "+repoBase+"/pullrequests/12/merge"))
	})

	t.Run("not open", func(t *testing.T) {
		api, f := newFake(t)
		api.json("GET "+repoBase+"/pullrequests/12", 200, pull(12, "DECLINED", false))
		require.ErrorContains(t, f.MergePR(t.Context(), testRepo, 12, "merge", headSHA), "is declined, not open")
	})

	t.Run("a ref changes during the merge", func(t *testing.T) {
		api, f := newFake(t)
		api.json("GET "+repoBase+"/pullrequests/12", 200, pull(12, "OPEN", false))
		api.commits(headSHA)
		api.json("POST "+repoBase+"/pullrequests/12/merge", 409, obj{"type": "error", "error": obj{"message": "refs changed"}})
		require.ErrorIs(t, f.MergePR(t.Context(), testRepo, 12, "merge", headSHA), forge.ErrHeadMoved)
	})

	t.Run("a merge run as a task", func(t *testing.T) {
		api, f := newFake(t)
		f.pollEvery, f.pollFor = time.Millisecond, time.Minute
		api.json("GET "+repoBase+"/pullrequests/12", 200, pull(12, "OPEN", false))
		api.commits(headSHA)
		task := repoBase + "/pullrequests/12/merge/task-status/abc"
		api.handle("POST "+repoBase+"/pullrequests/12/merge", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", api.url(task))
			w.WriteHeader(http.StatusAccepted)
		})
		polls := 0
		api.handle("GET "+task, func(w http.ResponseWriter, _ *http.Request) {
			polls++
			if polls < 3 {
				reply(w, 200, obj{"task_status": "PENDING"})
				return
			}
			reply(w, 200, obj{"task_status": "SUCCESS", "merge_result": pull(12, "MERGED", false)})
		})
		require.NoError(t, f.MergePR(t.Context(), testRepo, 12, "merge", headSHA))
		assert.Equal(t, 3, polls)

		// A merge queue keeps it pending.
		f.pollFor = 5 * time.Millisecond
		api.json("GET "+task, 200, obj{"task_status": "PENDING"})
		err := f.MergePR(t.Context(), testRepo, 12, "merge", headSHA)
		require.ErrorContains(t, err, "still pending")

		// The task failed.
		api.json("GET "+task, 400, obj{"type": "error", "error": obj{"message": "left the merge queue without merging"}})
		require.ErrorContains(t, f.MergePR(t.Context(), testRepo, 12, "merge", headSHA), "left the merge queue")

		// A task elsewhere is not followed.
		api.handle("POST "+repoBase+"/pullrequests/12/merge", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "https://evil.example.com/2.0/task")
			w.WriteHeader(http.StatusAccepted)
		})
		require.ErrorContains(t, f.MergePR(t.Context(), testRepo, 12, "merge", headSHA), "refusing to follow")
	})
}

func indexOf(list []string, s string) int {
	for i, x := range list {
		if x == s {
			return i
		}
	}
	return -1
}

// personsPR registers pull request #7 of acme/widgets, open, from branch of
// the same repository into main, with edit applied, and the repository.
func personsPR(api *fakeAPI, branch string, edit func(obj)) {
	repo := func(name string) obj { return obj{"type": "repository", "full_name": name} }
	pr := pull(7, "OPEN", false)
	pr["author"] = account("557058:ana", "ana")
	pr["source"] = obj{"branch": obj{"name": branch}, "commit": obj{"hash": headSHA}, "repository": repo("acme/widgets")}
	pr["destination"] = obj{"branch": obj{"name": "main"}, "commit": obj{"hash": baseSHA}, "repository": repo("acme/widgets")}
	if edit != nil {
		edit(pr)
	}
	api.json("GET "+repoBase+"/pullrequests/7", 200, pr)
	api.json("GET "+repoBase, 200, repository())
	api.json("GET "+repoBase+"/refs/branches/main", 200, branchRef("main", baseSHA))
}

func TestCommitFilesToAPersonsBranch(t *testing.T) {
	t.Parallel()
	change := []forge.FileChange{{Path: "a.go", Content: []byte("package a\n")}}
	for branch, escaped := range map[string]string{
		"fix/#12": "fix/%2312", "a+b": "a+b", "ü": "%C3%BC", "feature/x.y": "feature/x.y",
	} {
		t.Run(branch, func(t *testing.T) {
			t.Parallel()
			api, f := newFake(t)
			personsPR(api, branch, nil)
			api.json("GET "+repoBase+"/refs/branches/"+escaped, 200, branchRef(branch, headSHA))
			api.handle("POST "+repoBase+"/src", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", "https://api.bitbucket.org/2.0/repositories/acme/widgets/commit/"+mergeSHA)
				w.WriteHeader(http.StatusCreated)
			})

			ctx := forge.WithExpectedHead(forge.WithTargetPullRequest(t.Context(), 7), headSHA)
			sha, err := f.CommitFiles(ctx, testRepo, branch, "fix: the build", change)
			require.NoError(t, err)
			assert.Equal(t, mergeSHA, sha)
			assert.Equal(t, 1, api.count("GET "+repoBase+"/refs/branches/"+escaped), "the branch read names it")
			fields := map[string]string{}
			for _, p := range parts(t, requestOf(api.last("POST "+repoBase+"/src"))) {
				if name := p.params["name"]; name == "branch" || name == "parents" {
					fields[name] = p.value
				}
			}
			assert.Equal(t, map[string]string{"branch": branch, "parents": headSHA}, fields, "the commit names it, on the head read")
		})
	}
}

func TestCommitFilesRefusesAPersonsBranch(t *testing.T) {
	t.Parallel()
	change := []forge.FileChange{{Path: "a.go", Content: []byte("package a\n")}}
	onlyReads := func(t *testing.T, api *fakeAPI) {
		t.Helper()
		for _, c := range api.seen() {
			assert.True(t, strings.HasPrefix(c, "GET "), "no write: %s", c)
		}
	}

	t.Run("no pull request in the context", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		personsPR(api, "feature", nil)
		_, err := f.CommitFiles(forge.WithExpectedHead(t.Context(), headSHA), testRepo, "feature", "msg", change)
		require.ErrorContains(t, err, "only pushes to kojo/* branches")
		assert.Empty(t, api.seen())
	})
	t.Run("no expected head", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		personsPR(api, "feature", nil)
		_, err := f.CommitFiles(forge.WithTargetPullRequest(t.Context(), 7), testRepo, "feature", "msg", change)
		require.ErrorContains(t, err, "only pushes to kojo/* branches")
		assert.Empty(t, api.seen())
	})
	for name, c := range map[string]struct {
		branch string
		edit   func(obj)
	}{
		"a pull request whose head is another branch": {"feature", func(p obj) { p["source"].(obj)["branch"] = obj{"name": "other"} }},
		"a closed pull request":                       {"feature", func(p obj) { p["state"] = "DECLINED" }},
		"a fork's pull request": {"feature", func(p obj) {
			p["source"].(obj)["repository"] = obj{"type": "repository", "full_name": "ana/widgets"}
		}},
		"the default branch": {"main", func(p obj) {
			p["source"].(obj)["branch"] = obj{"name": "main"}
			p["destination"].(obj)["branch"] = obj{"name": "release"}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			api, f := newFake(t)
			personsPR(api, c.branch, c.edit)
			ctx := forge.WithExpectedHead(forge.WithTargetPullRequest(t.Context(), 7), headSHA)
			_, err := f.CommitFiles(ctx, testRepo, c.branch, "msg", change)
			require.ErrorIs(t, err, forge.ErrBranchRefused)
			onlyReads(t, api)
		})
	}
}
