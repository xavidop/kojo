package gitlab

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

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
		err := f.CreateBranch(t.Context(), testRepo, branch, "abc123")
		require.ErrorContains(t, err, "only pushes to kojo/* branches", branch)
		_, err = f.CommitFiles(t.Context(), testRepo, branch, "msg", change)
		require.ErrorContains(t, err, "only pushes to kojo/* branches", branch)
	}
	for _, branch := range []string{"kojo/a..b", "kojo/a b", "kojo/x.lock", "kojo//x", "kojo/x/"} {
		err := f.CreateBranch(t.Context(), testRepo, branch, "abc123")
		require.ErrorContains(t, err, "not a valid branch name", branch)
		_, err = f.CommitFiles(t.Context(), testRepo, branch, "msg", change)
		require.ErrorContains(t, err, "not a valid branch name", branch)
	}

	bad := map[string][]forge.FileChange{
		"at least one file change": nil,
		"not a clean path":         {{Path: "../x"}},
		"inside .git":              {{Path: ".git/config"}},
		"changed twice":            {{Path: "a"}, {Path: "a"}},
		"only 100644 and 100755":   {{Path: "link", Mode: "120000"}},
	}
	for want, changes := range bad {
		_, err := f.CommitFiles(t.Context(), testRepo, "kojo/fix-12", "msg", changes)
		require.ErrorContains(t, err, want)
	}
	_, err := f.CommitFiles(t.Context(), testRepo, "kojo/fix-12", " ", change)
	require.ErrorContains(t, err, "needs a message")
	assert.Empty(t, api.seen(), "a refused write makes no request at all")
}

// repoStore is the repository side of one GitLab project, in memory: enough
// to run CreateBranch → CommitFiles → OpenPR against. It applies commit
// actions the way GitLab does, failing the whole commit on the first action
// that does not fit.
type repoStore struct {
	mu       sync.Mutex
	n        int
	branches map[string]string          // branch → commit
	trees    map[string]map[string]file // commit → path → file
	messages map[string]string
}

type file struct {
	content string
	exec    bool
}

func newRepoStore(api *fakeAPI) *repoStore {
	s := &repoStore{
		branches: map[string]string{"main": "c0"},
		trees: map[string]map[string]file{"c0": {
			"README.md": {content: "# widgets\n"},
			"old.txt":   {content: "old\n"},
			"run.sh":    {content: "#!/bin/sh\n"},
			"tool":      {content: "#!/bin/sh\n", exec: true},
		}},
		messages: map[string]string{},
	}
	api.handle("POST "+proj+"/repository/branches", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Branch, Ref string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		s.mu.Lock()
		defer s.mu.Unlock()
		if _, ok := s.branches[in.Branch]; ok {
			reply(w, 400, obj{"message": "Branch already exists"})
			return
		}
		if _, ok := s.trees[in.Ref]; !ok {
			reply(w, 400, obj{"message": "Invalid reference name: " + in.Ref})
			return
		}
		s.branches[in.Branch] = in.Ref
		reply(w, 201, obj{"name": in.Branch, "commit": obj{"id": in.Ref}})
	})
	api.handle("POST "+proj+"/repository/commits", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Branch        string
			CommitMessage string `json:"commit_message"`
			Force         bool
			Actions       []struct {
				Action          string
				FilePath        string `json:"file_path"`
				Content         string
				Encoding        string
				ExecuteFilemode *bool `json:"execute_filemode"`
			}
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		s.mu.Lock()
		defer s.mu.Unlock()
		assert.False(api.t, in.Force, "never a forced commit")
		head, ok := s.branches[in.Branch]
		if !ok {
			reply(w, 400, obj{"message": "You can only create or edit files when you are on a branch"})
			return
		}
		tree := map[string]file{}
		for p, f := range s.trees[head] {
			tree[p] = f
		}
		for _, a := range in.Actions {
			existing, exists := tree[a.FilePath]
			var content string
			if a.Action == "create" || a.Action == "update" {
				assert.Equal(api.t, "base64", a.Encoding)
				raw, err := base64.StdEncoding.DecodeString(a.Content)
				assert.NoError(api.t, err)
				content = string(raw)
			}
			switch {
			case a.Action == "create" && !exists:
				tree[a.FilePath] = file{content: content}
			case a.Action == "update" && exists:
				tree[a.FilePath] = file{content: content, exec: existing.exec}
			case a.Action == "delete" && exists:
				delete(tree, a.FilePath)
			case a.Action == "chmod" && exists && a.ExecuteFilemode != nil:
				existing.exec = *a.ExecuteFilemode
				tree[a.FilePath] = existing
			case a.Action == "create":
				reply(w, 400, obj{"message": "A file with this name already exists"})
				return
			default:
				reply(w, 400, obj{"message": "A file with this name doesn't exist"})
				return
			}
		}
		s.n++
		sha := fmt.Sprintf("c%d", s.n)
		s.trees[sha], s.messages[sha], s.branches[in.Branch] = tree, in.CommitMessage, sha
		reply(w, 201, obj{"id": sha, "message": in.CommitMessage})
	})
	return s
}

// serveFiles answers the HEAD requests CommitFiles uses to look at a file.
func (s *repoStore) serveFiles(api *fakeAPI, paths ...string) {
	for _, p := range paths {
		api.handle("HEAD "+proj+"/repository/files/"+url.PathEscape(p), func(w http.ResponseWriter, r *http.Request) {
			s.mu.Lock()
			defer s.mu.Unlock()
			f, ok := s.trees[s.branches[r.URL.Query().Get("ref")]][p]
			if !ok {
				w.WriteHeader(404)
				return
			}
			w.Header().Set("X-Gitlab-Execute-Filemode", fmt.Sprint(f.exec))
			w.WriteHeader(200)
		})
	}
}

func TestCreateBranchCommitFilesOpenPR(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	s := newRepoStore(api)
	s.serveFiles(api, "cmd/main.go", "README.md", "run.sh", "tool", "new.sh")
	ctx := t.Context()

	require.NoError(t, f.CreateBranch(ctx, testRepo, "kojo/fix-12", "c0"))
	assert.Equal(t, map[string]any{"branch": "kojo/fix-12", "ref": "c0"}, bodyOf(t, api.last("POST "+proj+"/repository/branches")))
	err := f.CreateBranch(ctx, testRepo, "kojo/fix-12", "c0")
	require.ErrorContains(t, err, "Branch already exists", "creating a branch twice fails")

	sha, err := f.CommitFiles(ctx, testRepo, "kojo/fix-12", "fix: do not crash on start", []forge.FileChange{
		{Path: "cmd/main.go", Content: []byte("package main\n")},                   // create
		{Path: "README.md", Content: []byte("# widgets\n\nNow stable.\n")},         // update
		{Path: "run.sh", Content: []byte("#!/bin/sh\nexec app\n"), Mode: "100755"}, // update + chmod on
		{Path: "tool", Content: []byte("not a script any more\n")},                 // update + chmod off
		{Path: "new.sh", Content: []byte{0x00, 0xff}, Mode: "100755"},              // create + chmod on
		{Path: "old.txt", Delete: true},
	})
	require.NoError(t, err)

	var actions []string
	for _, a := range bodyOf(t, api.last("POST "+proj+"/repository/commits"))["actions"].([]any) {
		m := a.(map[string]any)
		line := m["action"].(string) + " " + m["file_path"].(string)
		if mode, ok := m["execute_filemode"]; ok {
			line += fmt.Sprint(" ", mode)
		}
		actions = append(actions, line)
	}
	assert.Equal(t, []string{
		"create cmd/main.go",
		"update README.md",
		"update run.sh", "chmod run.sh true",
		"update tool", "chmod tool false",
		"create new.sh", "chmod new.sh true",
		"delete old.txt",
	}, actions)

	s.mu.Lock()
	assert.Equal(t, sha, s.branches["kojo/fix-12"])
	assert.Equal(t, "c0", s.branches["main"], "main is untouched")
	assert.Equal(t, "fix: do not crash on start", s.messages[sha])
	assert.Equal(t, map[string]file{
		"cmd/main.go": {content: "package main\n"},
		"README.md":   {content: "# widgets\n\nNow stable.\n"},
		"run.sh":      {content: "#!/bin/sh\nexec app\n", exec: true},
		"tool":        {content: "not a script any more\n"},
		"new.sh":      {content: "\x00\xff", exec: true},
	}, s.trees[sha])
	s.mu.Unlock()

	// A second commit sees the first: the file is now updated, not created.
	sha2, err := f.CommitFiles(ctx, testRepo, "kojo/fix-12", "fix: typo", []forge.FileChange{
		{Path: "cmd/main.go", Content: []byte("package main // fixed\n")},
		{Path: "new.sh", Content: []byte("#!/bin/sh\n"), Mode: "100755"},
	})
	require.NoError(t, err)
	assert.NotEqual(t, sha, sha2)
	raw := string(api.last("POST " + proj + "/repository/commits").Body)
	assert.Equal(t, 2, strings.Count(raw, `"action":"update"`))
	assert.NotContains(t, raw, "chmod", "the mode is already right")

	api.handle("POST "+proj+"/merge_requests", func(w http.ResponseWriter, r *http.Request) {
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		mr := mrJSON(8, "opened", strings.HasPrefix(in["title"], "Draft: "))
		mr["title"], mr["description"], mr["sha"] = in["title"], in["description"], sha2
		mr["source_branch"], mr["target_branch"] = in["source_branch"], in["target_branch"]
		mr["source_project_id"], mr["target_project_id"] = 42, 42
		reply(w, 201, mr)
	})
	pr, err := f.OpenPR(ctx, testRepo, forge.PRRequest{
		Head: "kojo/fix-12", Base: "main", Title: "fix: do not crash on start", Body: "Fixes #12", Draft: true,
	})
	require.NoError(t, err)
	assert.Equal(t, &forge.PullRequest{
		Number: 8, Title: "Draft: fix: do not crash on start", Body: "Fixes #12", State: "open", Draft: true,
		Author: testBot, Head: "kojo/fix-12", HeadSHA: sha2, HeadRepo: "acme/tools/widgets", Base: "main",
		HTMLURL: "https://gitlab.com/acme/tools/widgets/-/merge_requests/8",
	}, pr)
	assert.Equal(t, map[string]any{
		"source_branch": "kojo/fix-12", "target_branch": "main",
		"title": "Draft: fix: do not crash on start", "description": "Fixes #12",
	}, bodyOf(t, api.last("POST "+proj+"/merge_requests")))
}

func TestOpenPR_Titles(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.json("POST "+proj+"/merge_requests", 201, mrJSON(8, "opened", false))
	tests := []struct {
		title string
		draft bool
		want  string
	}{
		{"Fix crash", true, "Draft: Fix crash"},
		{"Fix crash", false, "Fix crash"},
		{"Draft: Fix crash", true, "Draft: Fix crash"},
		{"draft: Fix crash", true, "draft: Fix crash"},
		{"[Draft] Fix crash", true, "[Draft] Fix crash"},
		{"Drafting the fix", true, "Draft: Drafting the fix"},
	}
	for _, tt := range tests {
		_, err := f.OpenPR(t.Context(), testRepo, forge.PRRequest{Head: "kojo/x", Base: "main", Title: tt.title, Draft: tt.draft})
		require.NoError(t, err)
		assert.Equal(t, tt.want, bodyOf(t, api.last("POST "+proj+"/merge_requests"))["title"])
	}

	api.json("POST "+proj+"/merge_requests", 409, obj{"message": []string{"Another open merge request already exists for this source branch: !8"}})
	_, err := f.OpenPR(t.Context(), testRepo, forge.PRRequest{Head: "kojo/x", Base: "main", Title: "x"})
	require.ErrorContains(t, err, "Another open merge request already exists")
}

func TestCommitFiles_Failures(t *testing.T) {
	t.Parallel()
	change := []forge.FileChange{{Path: "a.go", Content: []byte("x")}}

	t.Run("branch does not exist", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		newRepoStore(api)
		_, err := f.CommitFiles(t.Context(), testRepo, "kojo/fix-12", "msg", change)
		require.ErrorContains(t, err, "committing to kojo/fix-12")
		assert.ErrorContains(t, err, "when you are on a branch")
	})

	t.Run("deleting a file that is not there", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		s := newRepoStore(api)
		s.branches["kojo/fix-12"] = "c0"
		_, err := f.CommitFiles(t.Context(), testRepo, "kojo/fix-12", "msg", []forge.FileChange{{Path: "nope", Delete: true}})
		require.ErrorContains(t, err, "doesn't exist")
		assert.Equal(t, "c0", s.branches["kojo/fix-12"])
	})

	t.Run("the file lookup fails", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.handle("HEAD "+proj+"/repository/files/a.go", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(403) })
		_, err := f.CommitFiles(t.Context(), testRepo, "kojo/fix-12", "msg", change)
		require.ErrorIs(t, err, forge.ErrUnauthorized)
		assert.ErrorContains(t, err, "looking up a.go on kojo/fix-12")
		assert.Equal(t, 0, api.count("POST "+proj+"/repository/commits"))
	})
}

func TestUpdatePR(t *testing.T) {
	t.Parallel()
	const mrRoute = proj + "/merge_requests/8"

	t.Run("a description alone is one request", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json("PUT "+mrRoute, 200, mrJSON(8, "opened", true))
		require.NoError(t, f.UpdatePR(t.Context(), testRepo, 8, "", "Links the others."))
		assert.Equal(t, map[string]any{"description": "Links the others."}, bodyOf(t, api.last("PUT "+mrRoute)))
		assert.Equal(t, 0, api.count("GET "+mrRoute))
	})

	t.Run("a new title keeps the draft state", func(t *testing.T) {
		t.Parallel()
		for _, c := range []struct {
			name, title, want string
			draft             bool
		}{
			{"a draft keeps its prefix", "Fix the crash", "Draft: Fix the crash", true},
			{"a draft's prefix is not doubled", "[Draft] Fix the crash", "Draft: Fix the crash", true},
			{"a ready one stays ready", "Draft: Fix the crash", "Fix the crash", false},
		} {
			t.Run(c.name, func(t *testing.T) {
				t.Parallel()
				api, f := newFake(t)
				api.json("GET "+mrRoute, 200, mrJSON(8, "opened", c.draft))
				api.json("PUT "+mrRoute, 200, mrJSON(8, "opened", c.draft))
				require.NoError(t, f.UpdatePR(t.Context(), testRepo, 8, c.title, "Fixes #12"))
				assert.Equal(t, map[string]any{"title": c.want, "description": "Fixes #12"}, bodyOf(t, api.last("PUT "+mrRoute)))
			})
		}
	})

	t.Run("nothing to change", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		require.NoError(t, f.UpdatePR(t.Context(), testRepo, 8, "", ""))
		require.ErrorContains(t, f.UpdatePR(t.Context(), testRepo, 8, "Draft: ", "x"), "nothing but a draft prefix")
		assert.Empty(t, api.seen(), "GitLab refuses an update without attributes: nothing is sent")
	})

	t.Run("not found", func(t *testing.T) {
		t.Parallel()
		_, f := newFake(t)
		err := f.UpdatePR(t.Context(), testRepo, 99, "", "x")
		require.ErrorIs(t, err, forge.ErrNotFound)
		assert.ErrorContains(t, err, "updating !99")
		require.ErrorIs(t, f.UpdatePR(t.Context(), testRepo, 99, "Fix", ""), forge.ErrNotFound)
	})
}

func TestMergePR(t *testing.T) {
	t.Parallel()
	const mrRoute = proj + "/merge_requests/8"

	t.Run("a head that moved is not merged", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json("GET "+mrRoute, 200, mrJSON(8, "opened", true))
		require.ErrorIs(t, f.MergePR(t.Context(), testRepo, 8, "", "0ld5ha"), forge.ErrHeadMoved)
		assert.Equal(t, 0, api.count("PUT "+mrRoute), "not taken out of draft")
		assert.Equal(t, 0, api.count("PUT "+mrRoute+"/merge"))
	})

	t.Run("ready merge request", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json("GET "+mrRoute, 200, mrJSON(8, "opened", false))
		api.json("PUT "+mrRoute+"/merge", 200, mrJSON(8, "merged", false))
		require.NoError(t, f.MergePR(t.Context(), testRepo, 8, "", ""))
		assert.Equal(t, map[string]any{"sha": "abc123"}, bodyOf(t, api.last("PUT "+mrRoute+"/merge")))
		assert.Equal(t, 0, api.count("PUT "+mrRoute))

		require.NoError(t, f.MergePR(t.Context(), testRepo, 8, "squash", ""))
		assert.Equal(t, map[string]any{"sha": "abc123", "squash": true}, bodyOf(t, api.last("PUT "+mrRoute+"/merge")))
	})

	t.Run("a draft is taken out of draft first", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		mr := mrJSON(8, "opened", true)
		mr["title"] = "Draft: [draft] Fix crash"
		api.json("GET "+mrRoute, 200, mr)
		api.json("PUT "+mrRoute, 200, mrJSON(8, "opened", false))
		api.json("PUT "+mrRoute+"/merge", 200, mrJSON(8, "merged", false))
		require.NoError(t, f.MergePR(t.Context(), testRepo, 8, "merge", ""))
		assert.Equal(t, map[string]any{"title": "Fix crash"}, bodyOf(t, api.last("PUT "+mrRoute)))
		seen := api.seen()
		assert.Equal(t, []string{"PUT " + mrRoute, "PUT " + mrRoute + "/merge"}, seen[len(seen)-2:])
	})

	t.Run("not mergeable", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json("GET "+mrRoute, 200, mrJSON(8, "opened", false))
		api.json("PUT "+mrRoute+"/merge", 405, obj{"message": "405 Method Not Allowed"})
		err := f.MergePR(t.Context(), testRepo, 8, "merge", "")
		require.ErrorContains(t, err, "merging !8")
		assert.ErrorContains(t, err, "405")
	})

	t.Run("unsupported methods", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		require.ErrorContains(t, f.MergePR(t.Context(), testRepo, 8, "rebase", ""), "rebase is not supported")
		require.ErrorContains(t, f.MergePR(t.Context(), testRepo, 8, "octopus", ""), "not merge or squash")
		assert.Empty(t, api.seen())
	})

	t.Run("no such merge request", func(t *testing.T) {
		t.Parallel()
		_, f := newFake(t)
		require.ErrorIs(t, f.MergePR(t.Context(), testRepo, 99, "", ""), forge.ErrNotFound)
	})
}

// personsMR registers merge request !7 of acme/tools/widgets, open, from
// branch of the same project into main, with edit applied, and the project.
func personsMR(api *fakeAPI, branch string, edit func(obj)) {
	mr := obj{
		"iid": 7, "state": "opened", "author": obj{"username": "ana"},
		"source_branch": branch, "target_branch": "main", "sha": "h1",
		"source_project_id": 42, "target_project_id": 42,
	}
	if edit != nil {
		edit(mr)
	}
	api.json("GET "+proj+"/merge_requests/7", 200, mr)
	api.json("GET "+proj, 200, obj{"id": 42, "path_with_namespace": "acme/tools/widgets", "default_branch": "main"})
	api.json("GET "+proj+"/repository/branches/main", 200, obj{"name": "main", "commit": obj{"id": "c0"}})
}

func TestCommitFilesToAPersonsBranch(t *testing.T) {
	t.Parallel()
	change := []forge.FileChange{{Path: "a.go", Content: []byte("package a\n")}}
	for branch, escaped := range map[string]string{
		"fix/#12": "fix%2F%2312", "a+b": "a+b", "ü": "%C3%BC", "feature/x.y": "feature%2Fx.y",
	} {
		t.Run(branch, func(t *testing.T) {
			t.Parallel()
			api, f := newFake(t)
			personsMR(api, branch, nil)
			api.json("GET "+proj+"/repository/branches/"+escaped, 200, obj{"name": branch, "commit": obj{"id": "h1"}})
			api.json("POST "+proj+"/repository/commits", 201, obj{"id": "c2"})

			ctx := forge.WithExpectedHead(forge.WithTargetPullRequest(t.Context(), 7), "h1")
			sha, err := f.CommitFiles(ctx, testRepo, branch, "fix: the build", change)
			require.NoError(t, err)
			assert.Equal(t, "c2", sha)
			assert.Equal(t, 1, api.count("GET "+proj+"/repository/branches/"+escaped), "the branch read names it")
			body := bodyOf(t, api.last("POST "+proj+"/repository/commits"))
			assert.Equal(t, branch, body["branch"], "the commit names it")
			q, err := url.ParseQuery(api.last("HEAD " + proj + "/repository/files/a.go").Query)
			require.NoError(t, err)
			assert.Equal(t, "h1", q.Get("ref"), "files are looked up at the expected head")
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
		personsMR(api, "feature", nil)
		_, err := f.CommitFiles(forge.WithExpectedHead(t.Context(), "h1"), testRepo, "feature", "msg", change)
		require.ErrorContains(t, err, "only pushes to kojo/* branches")
		assert.Empty(t, api.seen())
	})
	t.Run("no expected head", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		personsMR(api, "feature", nil)
		_, err := f.CommitFiles(forge.WithTargetPullRequest(t.Context(), 7), testRepo, "feature", "msg", change)
		require.ErrorContains(t, err, "only pushes to kojo/* branches")
		assert.Empty(t, api.seen())
	})
	for name, c := range map[string]struct {
		branch string
		edit   func(obj)
	}{
		"a pull request whose head is another branch": {"feature", func(m obj) { m["source_branch"] = "other" }},
		"a closed pull request":                       {"feature", func(m obj) { m["state"] = "closed" }},
		"a fork's pull request":                       {"feature", func(m obj) { m["source_project_id"] = 77 }},
		"the default branch":                          {"main", func(m obj) { m["source_branch"] = "main"; m["target_branch"] = "release" }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			api, f := newFake(t)
			personsMR(api, c.branch, c.edit)
			ctx := forge.WithExpectedHead(forge.WithTargetPullRequest(t.Context(), 7), "h1")
			_, err := f.CommitFiles(ctx, testRepo, c.branch, "msg", change)
			require.ErrorIs(t, err, forge.ErrBranchRefused)
			onlyReads(t, api)
		})
	}
}
