package github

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

	refused := []string{
		"main", "master", "release/1.x", "", "kojo", "kojo/", "Kojo/fix", "feature/kojo/fix",
		"refs/heads/kojo/fix", " kojo/fix",
	}
	for _, branch := range refused {
		err := f.CreateBranch(t.Context(), testRepo, branch, "abc123")
		require.ErrorContains(t, err, "only pushes to kojo/* branches", branch)
		_, err = f.CommitFiles(t.Context(), testRepo, branch, "msg", change)
		require.ErrorContains(t, err, "only pushes to kojo/* branches", branch)
	}
	invalid := []string{"kojo/a..b", "kojo/a b", "kojo/a~1", "kojo/a:b", "kojo/x.lock", "kojo/.hidden", "kojo//x", "kojo/x/", "kojo/-x", "kojo/a\x00b"}
	for _, branch := range invalid {
		err := f.CreateBranch(t.Context(), testRepo, branch, "abc123")
		require.ErrorContains(t, err, "not a valid branch name", branch)
		_, err = f.CommitFiles(t.Context(), testRepo, branch, "msg", change)
		require.ErrorContains(t, err, "not a valid branch name", branch)
	}
	assert.Empty(t, api.seen(), "a refused write makes no request at all")
}

func TestCheckChanges(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		changes []forge.FileChange
		wantErr string
	}{
		{"ok", []forge.FileChange{{Path: "a/b.go"}, {Path: "run.sh", Mode: "100755"}, {Path: "old", Delete: true, Mode: "whatever"}}, ""},
		{"none", nil, "at least one file change"},
		{"empty path", []forge.FileChange{{Path: ""}}, "not a clean path"},
		{"absolute", []forge.FileChange{{Path: "/etc/passwd"}}, "not a clean path"},
		{"parent", []forge.FileChange{{Path: "../x"}}, "not a clean path"},
		{"inner parent", []forge.FileChange{{Path: "a/../../x"}}, "not a clean path"},
		{"dot segment", []forge.FileChange{{Path: "./a"}}, "not a clean path"},
		{"trailing slash", []forge.FileChange{{Path: "a/"}}, "not a clean path"},
		{"control character", []forge.FileChange{{Path: "a\nb"}}, "not a clean path"},
		{"git directory", []forge.FileChange{{Path: ".git/hooks/pre-commit"}}, "inside .git"},
		{"nested git directory", []forge.FileChange{{Path: "sub/.GIT/config"}}, "inside .git"},
		{"twice", []forge.FileChange{{Path: "a"}, {Path: "a", Delete: true}}, "changed twice"},
		{"symlink mode", []forge.FileChange{{Path: "link", Mode: "120000"}}, "only 100644 and 100755"},
		{"submodule mode", []forge.FileChange{{Path: "mod", Mode: "160000"}}, "only 100644 and 100755"},
	}
	for _, tt := range tests {
		err := checkChanges(tt.changes)
		if tt.wantErr == "" {
			require.NoError(t, err, tt.name)
			continue
		}
		require.ErrorContains(t, err, tt.wantErr, tt.name)
	}
	// .gitignore and .github are not .git.
	require.NoError(t, checkChanges([]forge.FileChange{{Path: ".gitignore"}, {Path: ".github/CODEOWNERS"}}))
}

// gitStore is the Git Data API of one repository, in memory: enough to run
// CreateBranch → CommitFiles → OpenPR against.
type gitStore struct {
	mu      sync.Mutex
	n       int
	refs    map[string]string            // branch → commit
	commits map[string]obj               // sha → {tree, parents, message}
	trees   map[string]map[string]string // sha → path → "mode blob"
	blobs   map[string][]byte
	pulls   []obj
	ops     []string
}

func (g *gitStore) id(prefix string) string {
	g.n++
	return fmt.Sprintf("%s%038d", prefix, g.n)
}

func newGitStore(api *fakeAPI) *gitStore {
	g := &gitStore{
		refs:    map[string]string{"main": "c0"},
		commits: map[string]obj{"c0": {"tree": "t0"}},
		trees:   map[string]map[string]string{"t0": {"README.md": "100644 b0", "old.txt": "100644 b1", "run.sh": "100644 b2"}},
		blobs:   map[string][]byte{},
	}
	decode := func(r *http.Request, v any) { _ = json.NewDecoder(r.Body).Decode(v) }
	locked := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			g.mu.Lock()
			defer g.mu.Unlock()
			assert.True(api.t, strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ghs_token"), "installation token")
			g.ops = append(g.ops, r.Method+" "+strings.TrimPrefix(r.URL.Path, repoBase))
			h(w, r)
		}
	}

	api.handle("POST "+repoBase+"/git/refs", locked(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Ref, SHA string }
		decode(r, &in)
		branch := strings.TrimPrefix(in.Ref, "refs/heads/")
		if _, exists := g.refs[branch]; exists {
			reply(w, 422, obj{"message": "Reference already exists"})
			return
		}
		g.refs[branch] = in.SHA
		reply(w, 201, obj{"ref": in.Ref, "object": obj{"sha": in.SHA}})
	}))
	api.handle("GET "+repoBase+"/git/ref/heads/kojo/fix-12", locked(func(w http.ResponseWriter, _ *http.Request) {
		sha, ok := g.refs["kojo/fix-12"]
		if !ok {
			reply(w, 404, obj{"message": "Not Found"})
			return
		}
		reply(w, 200, obj{"object": obj{"sha": sha}})
	}))
	api.handle("POST "+repoBase+"/git/blobs", locked(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Content, Encoding string }
		decode(r, &in)
		assert.Equal(api.t, "base64", in.Encoding)
		data, err := base64.StdEncoding.DecodeString(in.Content)
		assert.NoError(api.t, err)
		sha := g.id("b")
		g.blobs[sha] = data
		reply(w, 201, obj{"sha": sha})
	}))
	api.handle("POST "+repoBase+"/git/trees", locked(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			BaseTree string `json:"base_tree"`
			Tree     []struct {
				Path, Mode, Type string
				SHA              *string
			}
		}
		decode(r, &in)
		tree := map[string]string{}
		for p, e := range g.trees[in.BaseTree] {
			tree[p] = e
		}
		for _, e := range in.Tree {
			assert.Equal(api.t, "blob", e.Type)
			if e.SHA == nil {
				if _, ok := tree[e.Path]; !ok {
					reply(w, 422, obj{"message": "GitRPC::BadObjectState"})
					return
				}
				delete(tree, e.Path)
				continue
			}
			tree[e.Path] = e.Mode + " " + *e.SHA
		}
		sha := g.id("t")
		g.trees[sha] = tree
		reply(w, 201, obj{"sha": sha})
	}))
	api.handle("POST "+repoBase+"/git/commits", locked(func(w http.ResponseWriter, r *http.Request) {
		var in obj
		decode(r, &in)
		sha := g.id("c")
		g.commits[sha] = in
		reply(w, 201, obj{"sha": sha})
	}))
	api.handle("PATCH "+repoBase+"/git/refs/heads/kojo/fix-12", locked(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			SHA   string
			Force *bool
		}
		decode(r, &in)
		if assert.NotNil(api.t, in.Force) {
			assert.False(api.t, *in.Force, "never a forced update")
		}
		parents, _ := g.commits[in.SHA]["parents"].([]any)
		if len(parents) != 1 || parents[0] != g.refs["kojo/fix-12"] {
			reply(w, 422, obj{"message": "Update is not a fast forward"})
			return
		}
		g.refs["kojo/fix-12"] = in.SHA
		reply(w, 200, obj{"object": obj{"sha": in.SHA}})
	}))
	api.handle("POST "+repoBase+"/pulls", locked(func(w http.ResponseWriter, r *http.Request) {
		var in obj
		decode(r, &in)
		head, _ := in["head"].(string)
		pr := obj{
			"number": 16, "node_id": "PR_node16", "title": in["title"], "body": in["body"], "state": "open",
			"draft": in["draft"], "user": obj{"login": "kojo[bot]"},
			"head": obj{"ref": head, "sha": g.refs[head]}, "base": obj{"ref": in["base"]},
			"html_url": "https://github.com/acme/widgets/pull/16",
		}
		g.pulls = append(g.pulls, pr)
		reply(w, 201, pr)
	}))
	return g
}

func TestCreateBranchCommitFilesOpenPR(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	g := newGitStore(api)
	// The parent commit is looked up by its SHA; register it once the
	// branch exists.
	api.json("GET "+repoBase+"/git/commits/c0", 200, obj{"sha": "c0", "tree": obj{"sha": "t0"}})
	ctx := t.Context()

	require.NoError(t, f.CreateBranch(ctx, testRepo, "kojo/fix-12", "c0"))
	err := f.CreateBranch(ctx, testRepo, "kojo/fix-12", "c0")
	require.ErrorContains(t, err, "Reference already exists", "creating a branch twice fails")

	sha, err := f.CommitFiles(ctx, testRepo, "kojo/fix-12", "fix: do not crash on start\n\nFixes #12", []forge.FileChange{
		{Path: "cmd/main.go", Content: []byte("package main\n")},
		{Path: "run.sh", Content: []byte("#!/bin/sh\nexec app\n"), Mode: "100755"},
		{Path: "bin/data", Content: []byte{0x00, 0xff, 0x10}},
		{Path: "old.txt", Delete: true},
	})
	require.NoError(t, err)

	g.mu.Lock()
	assert.Equal(t, sha, g.refs["kojo/fix-12"], "the branch points at the new commit")
	assert.Equal(t, "c0", g.refs["main"], "main is untouched")
	commit := g.commits[sha]
	assert.Equal(t, "fix: do not crash on start\n\nFixes #12", commit["message"])
	assert.Equal(t, []any{"c0"}, commit["parents"])
	assert.NotContains(t, commit, "author", "GitHub attributes and signs the commit as the App")
	tree := g.trees[commit["tree"].(string)]
	require.Len(t, tree, 4)
	assert.Equal(t, "100644 b0", tree["README.md"], "untouched files come from the base tree")
	assert.NotContains(t, tree, "old.txt")
	for p, want := range map[string]struct{ mode, content string }{
		"cmd/main.go": {"100644", "package main\n"},
		"run.sh":      {"100755", "#!/bin/sh\nexec app\n"},
		"bin/data":    {"100644", "\x00\xff\x10"},
	} {
		mode, blob, _ := strings.Cut(tree[p], " ")
		assert.Equal(t, want.mode, mode, p)
		assert.Equal(t, want.content, string(g.blobs[blob]), p)
	}
	assert.Equal(t, []string{
		"POST /git/refs", "POST /git/refs",
		"GET /git/ref/heads/kojo/fix-12",
		"POST /git/blobs", "POST /git/blobs", "POST /git/blobs",
		"POST /git/trees", "POST /git/commits", "PATCH /git/refs/heads/kojo/fix-12",
	}, g.ops)
	g.mu.Unlock()

	pr, err := f.OpenPR(ctx, testRepo, forge.PRRequest{
		Head: "kojo/fix-12", Base: "main", Title: "fix: do not crash on start", Body: "Fixes #12", Draft: true,
	})
	require.NoError(t, err)
	assert.Equal(t, &forge.PullRequest{
		Number: 16, Title: "fix: do not crash on start", Body: "Fixes #12", State: "open", Draft: true,
		Author: "kojo[bot]", Head: "kojo/fix-12", HeadSHA: sha, Fork: true, Base: "main",
		HTMLURL: "https://github.com/acme/widgets/pull/16",
	}, pr)
	assert.Equal(t, map[string]any{
		"title": "fix: do not crash on start", "head": "kojo/fix-12", "base": "main", "body": "Fixes #12", "draft": true,
	}, bodyOf(t, api.last("POST "+repoBase+"/pulls")))

	// A second commit builds on the first.
	api.json("GET "+repoBase+"/git/commits/"+sha, 200, obj{"sha": sha, "tree": obj{"sha": commit["tree"]}})
	sha2, err := f.CommitFiles(ctx, testRepo, "kojo/fix-12", "test: cover the crash", []forge.FileChange{
		{Path: "cmd/main_test.go", Content: []byte("package main\n")},
	})
	require.NoError(t, err)
	g.mu.Lock()
	assert.Equal(t, []any{sha}, g.commits[sha2]["parents"])
	assert.Len(t, g.trees[g.commits[sha2]["tree"].(string)], 5)
	g.mu.Unlock()
}

func TestCommitFiles_Failures(t *testing.T) {
	t.Parallel()
	change := []forge.FileChange{{Path: "a.go", Content: []byte("x")}}

	t.Run("branch does not exist", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		newGitStore(api)
		_, err := f.CommitFiles(t.Context(), testRepo, "kojo/fix-12", "msg", change)
		require.ErrorIs(t, err, forge.ErrNotFound)
		assert.ErrorContains(t, err, "reading branch kojo/fix-12")
	})

	t.Run("no message, no changes", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		_, err := f.CommitFiles(t.Context(), testRepo, "kojo/fix-12", "  ", change)
		require.ErrorContains(t, err, "needs a message")
		_, err = f.CommitFiles(t.Context(), testRepo, "kojo/fix-12", "msg", nil)
		require.ErrorContains(t, err, "at least one file change")
		_, err = f.CommitFiles(t.Context(), testRepo, "kojo/fix-12", "msg", []forge.FileChange{{Path: ".git/config"}})
		require.ErrorContains(t, err, "inside .git")
		assert.Empty(t, api.seen())
	})

	t.Run("deleting a file that is not there", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		g := newGitStore(api)
		g.refs["kojo/fix-12"] = "c0"
		api.json("GET "+repoBase+"/git/commits/c0", 200, obj{"tree": obj{"sha": "t0"}})
		_, err := f.CommitFiles(t.Context(), testRepo, "kojo/fix-12", "msg", []forge.FileChange{{Path: "nope", Delete: true}})
		require.ErrorContains(t, err, "building the tree")
		assert.Equal(t, "c0", g.refs["kojo/fix-12"])
	})

	t.Run("the branch moved meanwhile: the update is refused, not forced", func(t *testing.T) {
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
		_, err := f.CommitFiles(t.Context(), testRepo, "kojo/fix-12", "msg", change)
		require.ErrorContains(t, err, "not a fast forward")
		assert.Equal(t, "c-someone-else", g.refs["kojo/fix-12"])
	})
}

func TestComment(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.json("POST "+repoBase+"/issues/12/comments", 201, obj{
		"id": 9002, "body": "Opened #16.", "user": obj{"login": "kojo[bot]"},
		"html_url": "https://github.com/acme/widgets/issues/12#issuecomment-9002", "created_at": "2026-12-02T10:00:00Z",
	})
	c, err := f.Comment(t.Context(), testRepo, 12, "Opened #16.")
	require.NoError(t, err)
	assert.Equal(t, "9002", c.ID)
	assert.Equal(t, "kojo[bot]", c.Author)
	assert.Equal(t, "https://github.com/acme/widgets/issues/12#issuecomment-9002", c.HTMLURL)
	assert.Equal(t, map[string]any{"body": "Opened #16."}, bodyOf(t, api.last("POST "+repoBase+"/issues/12/comments")))

	_, err = f.Comment(t.Context(), testRepo, 99, "x")
	require.ErrorIs(t, err, forge.ErrNotFound)
}

func TestUpdatePR(t *testing.T) {
	t.Parallel()
	const pull = repoBase + "/pulls/16"
	api, f := newFake(t)
	api.json("PATCH "+pull, 200, obj{"number": 16, "title": "Fix crash", "body": "updated", "state": "open", "draft": true})
	ctx := t.Context()

	require.NoError(t, f.UpdatePR(ctx, testRepo, 16, "", "Links the others."))
	got := api.last("PATCH " + pull)
	assert.Equal(t, map[string]any{"body": "Links the others."}, bodyOf(t, got), "an empty title is left out")
	assert.Equal(t, "Bearer ghs_token1", got.Auth, "with the installation token")

	require.NoError(t, f.UpdatePR(ctx, testRepo, 16, "fix: crash on start", "Fixes #12"))
	assert.Equal(t, map[string]any{"title": "fix: crash on start", "body": "Fixes #12"}, bodyOf(t, api.last("PATCH "+pull)))
	assert.Equal(t, 0, api.count("GET "+pull), "the draft state is a flag of its own: the title is sent as given")

	before := len(api.seen())
	require.NoError(t, f.UpdatePR(ctx, testRepo, 16, "", ""))
	assert.Len(t, api.seen(), before, "nothing to change, nothing sent")

	err := f.UpdatePR(ctx, testRepo, 99, "", "x")
	require.ErrorIs(t, err, forge.ErrNotFound)
	assert.ErrorContains(t, err, "updating #99")

	api.json("PATCH "+pull, 422, obj{"message": "Validation Failed", "errors": []obj{{"message": "body is too long (maximum is 65536 characters)"}}})
	require.ErrorContains(t, f.UpdatePR(ctx, testRepo, 16, "", "x"), "updating #16")
}

func TestMergePR(t *testing.T) {
	t.Parallel()
	pull := func(draft bool) obj {
		return obj{"number": 16, "node_id": "PR_node16", "state": "open", "draft": draft, "head": obj{"ref": "kojo/fix-12", "sha": "abc123"}}
	}

	t.Run("ready pull request", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json("GET "+repoBase+"/pulls/16", 200, pull(false))
		api.json("PUT "+repoBase+"/pulls/16/merge", 200, obj{"merged": true})
		require.NoError(t, f.MergePR(t.Context(), testRepo, 16, "squash", ""))
		assert.Equal(t, map[string]any{"merge_method": "squash", "sha": "abc123"}, bodyOf(t, api.last("PUT "+repoBase+"/pulls/16/merge")))
		assert.Equal(t, 0, api.count("POST /graphql"))

		require.NoError(t, f.MergePR(t.Context(), testRepo, 16, "", ""))
		assert.Equal(t, "merge", bodyOf(t, api.last("PUT "+repoBase+"/pulls/16/merge"))["merge_method"])
	})

	t.Run("a head that moved is not merged", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json("GET "+repoBase+"/pulls/16", 200, pull(true))
		// The checks were read for another commit than the one the pull
		// request is at now: nothing is marked ready and nothing is merged.
		require.ErrorIs(t, f.MergePR(t.Context(), testRepo, 16, "merge", "0ld5ha"), forge.ErrHeadMoved)
		assert.Equal(t, 0, api.count("POST /graphql"))
		assert.Equal(t, 0, api.count("PUT "+repoBase+"/pulls/16/merge"))

		api.json("PUT "+repoBase+"/pulls/16/merge", 200, obj{"merged": true})
		api.json("POST /graphql", 200, obj{"data": obj{"markPullRequestReadyForReview": obj{"pullRequest": obj{"isDraft": false}}}})
		require.NoError(t, f.MergePR(t.Context(), testRepo, 16, "merge", "abc123"))
		assert.Equal(t, "abc123", bodyOf(t, api.last("PUT "+repoBase+"/pulls/16/merge"))["sha"])
	})

	t.Run("a draft is marked ready first", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json("GET "+repoBase+"/pulls/16", 200, pull(true))
		api.json("PUT "+repoBase+"/pulls/16/merge", 200, obj{"merged": true})
		api.json("POST /graphql", 200, obj{"data": obj{"markPullRequestReadyForReview": obj{"pullRequest": obj{"isDraft": false}}}})
		require.NoError(t, f.MergePR(t.Context(), testRepo, 16, "merge", ""))

		gql := api.last("POST /graphql")
		assert.Equal(t, "Bearer ghs_token1", gql.Auth)
		body := bodyOf(t, gql)
		assert.Contains(t, body["query"], "markPullRequestReadyForReview")
		assert.Equal(t, map[string]any{"id": "PR_node16"}, body["variables"])
		seen := api.seen()
		assert.Equal(t, []string{"POST /graphql", "PUT " + repoBase + "/pulls/16/merge"}, seen[len(seen)-2:])
	})

	t.Run("GraphQL errors stop the merge", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json("GET "+repoBase+"/pulls/16", 200, pull(true))
		api.json("POST /graphql", 200, obj{"errors": []obj{{"message": "Resource not accessible by integration"}}})
		err := f.MergePR(t.Context(), testRepo, 16, "merge", "")
		require.ErrorContains(t, err, "marking #16 ready for review: Resource not accessible by integration")
		assert.Equal(t, 0, api.count("PUT "+repoBase+"/pulls/16/merge"))
	})

	t.Run("not mergeable", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json("GET "+repoBase+"/pulls/16", 200, pull(false))
		api.json("PUT "+repoBase+"/pulls/16/merge", 405, obj{"message": "Required status check \"ci\" is failing"})
		err := f.MergePR(t.Context(), testRepo, 16, "merge", "")
		require.ErrorContains(t, err, "merging #16")
		assert.ErrorContains(t, err, "is failing")
	})

	t.Run("unknown method", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		require.ErrorContains(t, f.MergePR(t.Context(), testRepo, 16, "octopus", ""), "not merge, squash or rebase")
		assert.Empty(t, api.seen())
	})
}

func TestGraphQLEndpointOnEnterpriseServer(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	// As if base_url were https://ghe.example.com/api/v3.
	f.api = api.srv.URL + "/api/v3"
	f.graphql = api.srv.URL + "/api/graphql"
	const base = "/api/v3" + repoBase
	api.json("GET /api/v3/app", 200, obj{"slug": testSlug})
	api.json("GET "+base+"/installation", 200, obj{"id": 7})
	api.handle("POST /api/v3/app/installations/7/access_tokens", api.issueToken)
	api.json("GET "+base+"/pulls/16", 200, obj{"number": 16, "node_id": "PR_x", "draft": true, "head": obj{"sha": "abc"}})
	api.json("POST /api/graphql", 200, obj{"data": obj{}})
	api.json("PUT "+base+"/pulls/16/merge", 200, obj{"merged": true})

	require.NoError(t, f.MergePR(t.Context(), testRepo, 16, "rebase", ""))
	assert.Equal(t, 1, api.count("POST /api/graphql"))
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
	api.json("GET "+repoBase+"/git/ref/heads/main", 200, obj{"object": obj{"sha": "c0"}})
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
			api.json("GET "+repoBase+"/git/ref/heads/"+escaped, 200, obj{"object": obj{"sha": "h1"}})
			api.json("GET "+repoBase+"/git/commits/h1", 200, obj{"sha": "h1", "tree": obj{"sha": "t1"}})
			api.json("POST "+repoBase+"/git/blobs", 201, obj{"sha": "b1"})
			api.json("POST "+repoBase+"/git/trees", 201, obj{"sha": "t2"})
			api.json("POST "+repoBase+"/git/commits", 201, obj{"sha": "c2"})
			api.json("PATCH "+repoBase+"/git/refs/heads/"+escaped, 200, obj{"object": obj{"sha": "c2"}})

			ctx := forge.WithExpectedHead(forge.WithTargetPullRequest(t.Context(), 7), "h1")
			sha, err := f.CommitFiles(ctx, testRepo, branch, "fix: the build", change)
			require.NoError(t, err)
			assert.Equal(t, "c2", sha)
			assert.Equal(t, 1, api.count("GET "+repoBase+"/git/ref/heads/"+escaped), "the branch read names it")
			assert.Equal(t, map[string]any{"sha": "c2", "force": false},
				bodyOf(t, api.last("PATCH "+repoBase+"/git/refs/heads/"+escaped)), "the ref update names it")
			assert.Equal(t, []any{"h1"}, bodyOf(t, api.last("POST "+repoBase+"/git/commits"))["parents"])
		})
	}
}

func TestCommitFilesRefusesAPersonsBranch(t *testing.T) {
	t.Parallel()
	change := []forge.FileChange{{Path: "a.go", Content: []byte("package a\n")}}
	onlyReads := func(t *testing.T, api *fakeAPI) {
		t.Helper()
		for _, c := range api.seen() {
			assert.True(t, strings.HasPrefix(c, "GET ") || strings.HasPrefix(c, "POST /app/installations/"), "no write: %s", c)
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
