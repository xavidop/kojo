package forgejo

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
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
		"not a clean path":         {{Path: "/etc/passwd"}},
		"inside .git":              {{Path: ".git/hooks/pre-commit"}},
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

// repoStore is the contents API of one repository, in memory: enough to run
// CreateBranch → CommitFiles → OpenPR against. Every write checks the blob
// SHA it was given, as the forge does.
type repoStore struct {
	mu       sync.Mutex
	n        int
	branches map[string]string            // branch → commit
	trees    map[string]map[string]string // commit → path → content
	messages map[string]string
	// batch is whether the server has the multi-file endpoint.
	batch bool
}

// blob is a stand-in for a blob SHA: it only has to change with the content.
func blob(content string) string { return fmt.Sprintf("blob-%x", content) }

type storeOp struct {
	Operation, Path, Content, SHA string
}

// apply runs ops against the head of branch and commits the result.
func (s *repoStore) apply(branch, message string, ops []storeOp) (string, int, string) {
	head, ok := s.branches[branch]
	if !ok {
		return "", 404, "branch does not exist"
	}
	tree := map[string]string{}
	for p, c := range s.trees[head] {
		tree[p] = c
	}
	for _, op := range ops {
		existing, exists := tree[op.Path]
		raw, _ := base64.StdEncoding.DecodeString(op.Content)
		switch {
		case op.Operation == "create" && !exists:
			tree[op.Path] = string(raw)
		case op.Operation == "create":
			return "", 422, "repository file already exists [path: " + op.Path + "]"
		case !exists:
			return "", 404, "file does not exist [path: " + op.Path + "]"
		case op.SHA != blob(existing):
			return "", 422, "sha does not match [given: " + op.SHA + "]"
		case op.Operation == "update":
			tree[op.Path] = string(raw)
		case op.Operation == "delete":
			delete(tree, op.Path)
		default:
			return "", 422, "unknown operation " + op.Operation
		}
	}
	s.n++
	sha := fmt.Sprintf("c%d", s.n)
	s.trees[sha], s.messages[sha], s.branches[branch] = tree, message, sha
	return sha, 201, ""
}

func newRepoStore(api *fakeAPI, batch bool, paths ...string) *repoStore {
	s := &repoStore{
		batch:    batch,
		branches: map[string]string{"main": "c0"},
		trees: map[string]map[string]string{"c0": {
			"README.md": "# widgets\n", "old.txt": "old\n", "run.sh": "#!/bin/sh\n",
		}},
		messages: map[string]string{},
	}
	answer := func(w http.ResponseWriter, sha string, status int, msg string) {
		if msg != "" {
			reply(w, status, obj{"message": msg})
			return
		}
		reply(w, status, obj{"commit": obj{"sha": sha}})
	}

	api.handle("POST "+repoBase+"/branches", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			New string `json:"new_branch_name"`
			Old string `json:"old_ref_name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		s.mu.Lock()
		defer s.mu.Unlock()
		if _, ok := s.branches[in.New]; ok {
			reply(w, 409, obj{"message": "The branch already exists."})
			return
		}
		s.branches[in.New] = in.Old
		reply(w, 201, obj{"name": in.New, "commit": obj{"id": in.Old}})
	})
	api.handle("POST "+repoBase+"/contents", func(w http.ResponseWriter, r *http.Request) {
		if !s.batch {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var in struct {
			Branch, Message string
			Files           []storeOp
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		s.mu.Lock()
		defer s.mu.Unlock()
		sha, status, msg := s.apply(in.Branch, in.Message, in.Files)
		answer(w, sha, status, msg)
	})
	for _, p := range paths {
		route := repoBase + "/contents/" + p
		api.handle("GET "+route, func(w http.ResponseWriter, r *http.Request) {
			s.mu.Lock()
			defer s.mu.Unlock()
			content, ok := s.trees[s.branches[r.URL.Query().Get("ref")]][p]
			if !ok {
				reply(w, 404, obj{"message": "The target couldn't be found."})
				return
			}
			reply(w, 200, obj{"type": "file", "path": p, "sha": blob(content)})
		})
		single := func(operation string) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				var in struct{ Branch, Message, Content, SHA string }
				_ = json.NewDecoder(r.Body).Decode(&in)
				s.mu.Lock()
				defer s.mu.Unlock()
				sha, status, msg := s.apply(in.Branch, in.Message, []storeOp{{Operation: operation, Path: p, Content: in.Content, SHA: in.SHA}})
				if status == 201 && operation != "create" {
					status = 200
				}
				answer(w, sha, status, msg)
			}
		}
		api.handle("POST "+route, single("create"))
		api.handle("PUT "+route, single("update"))
		api.handle("DELETE "+route, single("delete"))
	}
	return s
}

var flowChanges = []forge.FileChange{
	{Path: "cmd/main.go", Content: []byte("package main\n")},                   // create
	{Path: "README.md", Content: []byte("# widgets\n\nNow stable.\n")},         // update
	{Path: "run.sh", Content: []byte("#!/bin/sh\nexec app\n"), Mode: "100755"}, // update: the mode stays what it is
	{Path: "bin/data", Content: []byte{0x00, 0xff, 0x10}},                      // create, binary
	{Path: "old.txt", Delete: true},
}

var flowTree = map[string]string{
	"cmd/main.go": "package main\n",
	"README.md":   "# widgets\n\nNow stable.\n",
	"run.sh":      "#!/bin/sh\nexec app\n",
	"bin/data":    "\x00\xff\x10",
}

func TestCreateBranchCommitFilesOpenPR(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	s := newRepoStore(api, true, "cmd/main.go", "README.md", "run.sh", "bin/data", "old.txt")
	ctx := t.Context()

	require.NoError(t, f.CreateBranch(ctx, testRepo, "kojo/fix-12", "c0"))
	assert.Equal(t, map[string]any{"new_branch_name": "kojo/fix-12", "old_ref_name": "c0"}, bodyOf(t, api.last("POST "+repoBase+"/branches")))
	err := f.CreateBranch(ctx, testRepo, "kojo/fix-12", "c0")
	require.ErrorContains(t, err, "already exists", "creating a branch twice fails")

	sha, err := f.CommitFiles(ctx, testRepo, "kojo/fix-12", "fix: do not crash on start", flowChanges)
	require.NoError(t, err)

	body := bodyOf(t, api.last("POST "+repoBase+"/contents"))
	assert.Equal(t, "kojo/fix-12", body["branch"])
	assert.Equal(t, "fix: do not crash on start", body["message"])
	var ops []string
	for _, raw := range body["files"].([]any) {
		m := raw.(map[string]any)
		line := m["operation"].(string) + " " + m["path"].(string)
		if sha, ok := m["sha"]; ok {
			line += " " + sha.(string)
		}
		ops = append(ops, line)
	}
	assert.Equal(t, []string{
		"create cmd/main.go",
		"update README.md " + blob("# widgets\n"),
		"update run.sh " + blob("#!/bin/sh\n"),
		"create bin/data",
		"delete old.txt " + blob("old\n"),
	}, ops)

	s.mu.Lock()
	assert.Equal(t, sha, s.branches["kojo/fix-12"])
	assert.Equal(t, "c0", s.branches["main"], "main is untouched")
	assert.Equal(t, flowTree, s.trees[sha])
	assert.Equal(t, 1, s.n, "one commit for all files")
	s.mu.Unlock()
	assert.Equal(t, 0, api.count("PUT "+repoBase+"/contents/README.md"))

	api.handle("POST "+repoBase+"/pulls", func(w http.ResponseWriter, r *http.Request) {
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		reply(w, 201, obj{
			"number": 16, "title": in["title"], "body": in["body"], "state": "open", "user": obj{"login": testBot},
			"draft": strings.HasPrefix(in["title"], "WIP: "),
			"head":  obj{"ref": in["head"], "sha": sha}, "base": obj{"ref": in["base"]},
			"html_url": "https://code.example.com/acme/widgets/pulls/16",
		})
	})
	pr, err := f.OpenPR(ctx, testRepo, forge.PRRequest{
		Head: "kojo/fix-12", Base: "main", Title: "fix: do not crash on start", Body: "Fixes #12", Draft: true,
	})
	require.NoError(t, err)
	assert.Equal(t, &forge.PullRequest{
		Number: 16, Title: "WIP: fix: do not crash on start", Body: "Fixes #12", State: "open", Draft: true,
		Author: testBot, Head: "kojo/fix-12", HeadSHA: sha, Fork: true, Base: "main",
		HTMLURL: "https://code.example.com/acme/widgets/pulls/16",
	}, pr)
	assert.Equal(t, map[string]any{
		"head": "kojo/fix-12", "base": "main", "title": "WIP: fix: do not crash on start", "body": "Fixes #12",
	}, bodyOf(t, api.last("POST "+repoBase+"/pulls")))
}

func TestCommitFiles_ServerWithoutTheMultiFileEndpoint(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	s := newRepoStore(api, false, "cmd/main.go", "README.md", "run.sh", "bin/data", "old.txt")
	s.branches["kojo/fix-12"] = "c0"

	sha, err := f.CommitFiles(t.Context(), testRepo, "kojo/fix-12", "fix: do not crash on start", flowChanges)
	require.NoError(t, err)
	s.mu.Lock()
	assert.Equal(t, "c5", sha, "the last of five commits")
	assert.Equal(t, sha, s.branches["kojo/fix-12"])
	assert.Equal(t, flowTree, s.trees[sha])
	assert.Equal(t, "fix: do not crash on start", s.messages["c1"])
	assert.Equal(t, "fix: do not crash on start", s.messages["c5"])
	s.mu.Unlock()
	assert.Equal(t, 1, api.count("POST "+repoBase+"/contents"))
	seen := api.seen()
	assert.Equal(t, []string{
		"POST " + repoBase + "/contents",
		"POST " + repoBase + "/contents/cmd/main.go",
		"PUT " + repoBase + "/contents/README.md",
		"PUT " + repoBase + "/contents/run.sh",
		"POST " + repoBase + "/contents/bin/data",
		"DELETE " + repoBase + "/contents/old.txt",
	}, seen[len(seen)-6:])
	assert.Equal(t, map[string]any{"branch": "kojo/fix-12", "message": "fix: do not crash on start", "sha": blob("old\n")},
		bodyOf(t, api.last("DELETE "+repoBase+"/contents/old.txt")))

	// The adapter remembers: the next commit does not try the endpoint again.
	_, err = f.CommitFiles(t.Context(), testRepo, "kojo/fix-12", "fix: typo", []forge.FileChange{
		{Path: "README.md", Content: []byte("# widgets\n")},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, api.count("POST "+repoBase+"/contents"))
}

func TestCommitFiles_Failures(t *testing.T) {
	t.Parallel()

	t.Run("a new executable file is refused before anything is written", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		s := newRepoStore(api, true, "a.go", "tool.sh")
		s.branches["kojo/fix-12"] = "c0"
		_, err := f.CommitFiles(t.Context(), testRepo, "kojo/fix-12", "msg", []forge.FileChange{
			{Path: "a.go", Content: []byte("x")},
			{Path: "tool.sh", Content: []byte("#!/bin/sh\n"), Mode: "100755"},
		})
		require.ErrorContains(t, err, "cannot create tool.sh as an executable file")
		assert.Equal(t, 0, api.count("POST "+repoBase+"/contents"))
		assert.Equal(t, "c0", s.branches["kojo/fix-12"])
	})

	t.Run("deleting a file that is not there", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		newRepoStore(api, true, "nope")
		_, err := f.CommitFiles(t.Context(), testRepo, "kojo/fix-12", "msg", []forge.FileChange{{Path: "nope", Delete: true}})
		require.ErrorContains(t, err, "cannot delete nope")
		assert.Equal(t, 0, api.count("POST "+repoBase+"/contents"))
	})

	t.Run("the path is a directory", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json("GET "+repoBase+"/contents/docs", 200, []obj{{"type": "file", "path": "docs/a.md"}})
		_, err := f.CommitFiles(t.Context(), testRepo, "kojo/fix-12", "msg", []forge.FileChange{{Path: "docs", Content: []byte("x")}})
		require.ErrorContains(t, err, "docs is a directory")
	})

	t.Run("the path is a submodule", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json("GET "+repoBase+"/contents/vendor", 200, obj{"type": "submodule", "sha": "5ub"})
		_, err := f.CommitFiles(t.Context(), testRepo, "kojo/fix-12", "msg", []forge.FileChange{{Path: "vendor", Content: []byte("x")}})
		require.ErrorContains(t, err, "vendor is a submodule")
	})

	t.Run("the branch changed between the lookup and the commit", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		s := newRepoStore(api, true, "README.md")
		s.branches["kojo/fix-12"] = "c0"
		api.handle("GET "+repoBase+"/contents/README.md", func(w http.ResponseWriter, _ *http.Request) {
			reply(w, 200, obj{"type": "file", "sha": "stale-blob"})
		})
		_, err := f.CommitFiles(t.Context(), testRepo, "kojo/fix-12", "msg", []forge.FileChange{{Path: "README.md", Content: []byte("x")}})
		require.ErrorContains(t, err, "committing to kojo/fix-12")
		assert.ErrorContains(t, err, "sha does not match")
		assert.Equal(t, "c0", s.branches["kojo/fix-12"], "nothing is written")
	})

	t.Run("no such repository: not mistaken for an old server", func(t *testing.T) {
		t.Parallel()
		_, f := newFake(t)
		_, err := f.CommitFiles(t.Context(), testRepo, "kojo/fix-12", "msg", []forge.FileChange{{Path: "a.go", Content: []byte("x")}})
		require.ErrorIs(t, err, forge.ErrNotFound)
		assert.False(t, f.perFile.Load())
	})

	t.Run("lookup forbidden", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json("GET "+repoBase+"/contents/a.go", 403, obj{"message": "token does not have at least one of required scope(s): [read:repository]"})
		_, err := f.CommitFiles(t.Context(), testRepo, "kojo/fix-12", "msg", []forge.FileChange{{Path: "a.go", Content: []byte("x")}})
		require.ErrorIs(t, err, forge.ErrUnauthorized)
		assert.ErrorContains(t, err, "looking up a.go on kojo/fix-12")
	})
}

func TestOpenPR_Titles(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.json("POST "+repoBase+"/pulls", 201, obj{"number": 16, "state": "open"})
	tests := []struct {
		title string
		draft bool
		want  string
	}{
		{"Fix crash", true, "WIP: Fix crash"},
		{"Fix crash", false, "Fix crash"},
		{"WIP: Fix crash", true, "WIP: Fix crash"},
		{"[wip] Fix crash", true, "[wip] Fix crash"},
		{"Wiping the cache", true, "WIP: Wiping the cache"},
	}
	for _, tt := range tests {
		_, err := f.OpenPR(t.Context(), testRepo, forge.PRRequest{Head: "kojo/x", Base: "main", Title: tt.title, Draft: tt.draft})
		require.NoError(t, err)
		assert.Equal(t, tt.want, bodyOf(t, api.last("POST "+repoBase+"/pulls"))["title"])
	}

	api.json("POST "+repoBase+"/pulls", 409, obj{"message": "pull request already exists for these targets"})
	_, err := f.OpenPR(t.Context(), testRepo, forge.PRRequest{Head: "kojo/x", Base: "main", Title: "x"})
	require.ErrorContains(t, err, "already exists")
}

func TestUpdatePR(t *testing.T) {
	t.Parallel()
	const pull = repoBase + "/pulls/16"
	pr := func(title string) obj {
		return obj{"number": 16, "title": title, "body": "Fixes #12", "state": "open", "head": obj{"ref": "kojo/fix-12", "sha": "abc123"}}
	}

	t.Run("a description alone is one request", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		// The forge answers an edit with 201.
		api.json("PATCH "+pull, 201, pr("WIP: Fix crash"))
		require.NoError(t, f.UpdatePR(t.Context(), testRepo, 16, "", "Links the others."))
		assert.Equal(t, map[string]any{"body": "Links the others."}, bodyOf(t, api.last("PATCH "+pull)))
		assert.Equal(t, 0, api.count("GET "+pull))
	})

	t.Run("a new title keeps the draft state", func(t *testing.T) {
		t.Parallel()
		for _, c := range []struct {
			name, current, title, want string
		}{
			{"a draft keeps its prefix", "WIP: Fix crash", "Fix the crash", "WIP: Fix the crash"},
			{"a draft's prefix is not doubled", "[WIP] Fix crash", "wip: Fix the crash", "WIP: Fix the crash"},
			{"a ready one stays ready", "Fix crash", "WIP: Fix the crash", "Fix the crash"},
		} {
			t.Run(c.name, func(t *testing.T) {
				t.Parallel()
				api, f := newFake(t)
				api.json("GET "+pull, 200, pr(c.current))
				api.json("PATCH "+pull, 201, pr(c.want))
				require.NoError(t, f.UpdatePR(t.Context(), testRepo, 16, c.title, "Fixes #12"))
				assert.Equal(t, map[string]any{"title": c.want, "body": "Fixes #12"}, bodyOf(t, api.last("PATCH "+pull)))
			})
		}
	})

	t.Run("nothing to change", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		require.NoError(t, f.UpdatePR(t.Context(), testRepo, 16, "", ""))
		require.ErrorContains(t, f.UpdatePR(t.Context(), testRepo, 16, "[wip]", "x"), "nothing but a WIP prefix")
		assert.Empty(t, api.seen())
	})

	t.Run("not found", func(t *testing.T) {
		t.Parallel()
		_, f := newFake(t)
		err := f.UpdatePR(t.Context(), testRepo, 99, "", "x")
		require.ErrorIs(t, err, forge.ErrNotFound)
		assert.ErrorContains(t, err, "updating #99")
		require.ErrorIs(t, f.UpdatePR(t.Context(), testRepo, 99, "Fix", ""), forge.ErrNotFound)
	})
}

func TestMergePR(t *testing.T) {
	t.Parallel()
	const pull = repoBase + "/pulls/16"
	pr := func(title string) obj {
		return obj{"number": 16, "title": title, "state": "open", "head": obj{"ref": "kojo/fix-12", "sha": "abc123"}}
	}

	t.Run("a head that moved is not merged", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json("GET "+pull, 200, pr("WIP: Fix crash"))
		require.ErrorIs(t, f.MergePR(t.Context(), testRepo, 16, "merge", "0ld5ha"), forge.ErrHeadMoved)
		assert.Equal(t, 0, api.count("PATCH "+pull), "not taken out of draft")
		assert.Equal(t, 0, api.count("POST "+pull+"/merge"))
	})

	t.Run("ready pull request", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json("GET "+pull, 200, pr("Fix crash"))
		api.json("POST "+pull+"/merge", 200, obj{})
		require.NoError(t, f.MergePR(t.Context(), testRepo, 16, "squash", ""))
		assert.Equal(t, map[string]any{"Do": "squash", "head_commit_id": "abc123"}, bodyOf(t, api.last("POST "+pull+"/merge")))
		assert.Equal(t, 0, api.count("PATCH "+pull))

		require.NoError(t, f.MergePR(t.Context(), testRepo, 16, "", ""))
		assert.Equal(t, "merge", bodyOf(t, api.last("POST "+pull+"/merge"))["Do"])
	})

	t.Run("a draft is taken out of draft first", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json("GET "+pull, 200, pr("WIP: [WIP] Fix crash"))
		api.json("PATCH "+pull, 201, pr("Fix crash"))
		api.json("POST "+pull+"/merge", 200, obj{})
		require.NoError(t, f.MergePR(t.Context(), testRepo, 16, "rebase", ""))
		assert.Equal(t, map[string]any{"title": "Fix crash"}, bodyOf(t, api.last("PATCH "+pull)))
		seen := api.seen()
		assert.Equal(t, []string{"PATCH " + pull, "POST " + pull + "/merge"}, seen[len(seen)-2:])
	})

	t.Run("not mergeable", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json("GET "+pull, 200, pr("Fix crash"))
		api.json("POST "+pull+"/merge", 405, obj{"message": "Please try again later"})
		err := f.MergePR(t.Context(), testRepo, 16, "merge", "")
		require.ErrorContains(t, err, "merging #16")
		assert.ErrorContains(t, err, "Please try again later")
	})

	t.Run("unknown method", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		require.ErrorContains(t, f.MergePR(t.Context(), testRepo, 16, "octopus", ""), "not merge, squash or rebase")
		assert.Empty(t, api.seen())
	})

	t.Run("no such pull request", func(t *testing.T) {
		t.Parallel()
		_, f := newFake(t)
		require.ErrorIs(t, f.MergePR(t.Context(), testRepo, 99, "", ""), forge.ErrNotFound)
	})
}

// personsPR registers pull request #7 of acme/widgets, open, from branch of
// the same repository into main, with edit applied, and the repository.
func personsPR(api *fakeAPI, branch string, edit func(obj)) {
	pr := obj{
		"number": 7, "state": "open", "user": obj{"login": "ana"},
		"head": obj{"ref": branch, "sha": "h1", "repo": obj{"full_name": "acme/widgets"}},
		"base": obj{"ref": "main", "sha": "c0", "repo": obj{"full_name": "acme/widgets"}},
	}
	if edit != nil {
		edit(pr)
	}
	api.json("GET "+repoBase+"/pulls/7", 200, pr)
	api.json("GET "+repoBase, 200, obj{"full_name": "acme/widgets", "default_branch": "main"})
	api.json("GET "+repoBase+"/branches/main", 200, obj{"name": "main", "commit": obj{"id": "c0"}})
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
			api.json("GET "+repoBase+"/branches/"+escaped, 200, obj{"name": branch, "commit": obj{"id": "h1"}})
			api.json("POST "+repoBase+"/contents", 201, obj{"commit": obj{"sha": "c2"}})

			ctx := forge.WithExpectedHead(forge.WithTargetPullRequest(t.Context(), 7), "h1")
			sha, err := f.CommitFiles(ctx, testRepo, branch, "fix: the build", change)
			require.NoError(t, err)
			assert.Equal(t, "c2", sha)
			assert.Equal(t, 1, api.count("GET "+repoBase+"/branches/"+escaped), "the branch read names it")
			assert.Equal(t, branch, bodyOf(t, api.last("POST "+repoBase+"/contents"))["branch"], "the commit names it")
			assert.Contains(t, api.last("GET "+repoBase+"/contents/a.go").Query, "ref=h1", "blobs are read at the expected head")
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
		_, err := f.CommitFiles(forge.WithExpectedHead(t.Context(), "h1"), testRepo, "feature", "msg", change)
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
		"a pull request whose head is another branch": {"feature", func(p obj) { p["head"].(obj)["ref"] = "other" }},
		"a closed pull request":                       {"feature", func(p obj) { p["state"] = "closed" }},
		"a fork's pull request":                       {"feature", func(p obj) { p["head"].(obj)["repo"] = obj{"full_name": "ana/widgets"} }},
		"the default branch":                          {"main", func(p obj) { p["head"].(obj)["ref"] = "main"; p["base"].(obj)["ref"] = "release" }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			api, f := newFake(t)
			personsPR(api, c.branch, c.edit)
			ctx := forge.WithExpectedHead(forge.WithTargetPullRequest(t.Context(), 7), "h1")
			_, err := f.CommitFiles(ctx, testRepo, c.branch, "msg", change)
			require.ErrorIs(t, err, forge.ErrBranchRefused)
			onlyReads(t, api)
		})
	}
}
