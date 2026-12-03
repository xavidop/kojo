package bitbucket

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/forge/forgetest"
)

// TestAdapterPassesTheSuite runs forgetest.RunSuite, the behaviour the core
// relies on from every forge, against the adapter and an in-memory
// Bitbucket Cloud.
func TestAdapterPassesTheSuite(t *testing.T) {
	t.Parallel()
	bb := newBitbucket(t)
	f, err := New(config.Bitbucket{Workspace: testWorkspace, Token: testToken, WebhookSecret: testSecret},
		WithAPIURL(bb.srv.URL+"/2.0"), WithHTTPClient(bb.srv.Client()), WithLogger(slog.New(slog.DiscardHandler)))
	require.NoError(t, err)
	forgetest.RunSuite(t, forgetest.Suite{Forge: f, Repo: testRepo, File: "README.md", NoIssues: true, Branch: "kojo/suite"})

	bb.mu.Lock()
	defer bb.mu.Unlock()
	assert.Equal(t, bb.initial, bb.branches["main"], "the main branch never moved")
}

// bitbucket is an in-memory Bitbucket Cloud with one repository,
// acme/widgets: the endpoints the adapter uses, in Bitbucket's shapes. A
// pull request's commits are abbreviated as Bitbucket does, POST /src
// refuses a parent that is not the branch's head (409), and the diff of a
// pull request answers with a redirect.
type bitbucket struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	now      time.Time
	commits  map[string]*bbCommit
	branches map[string]string
	prs      map[int]*bbPR
	initial  string
}

type bbCommit struct {
	sha, parent string
	files       map[string]string
}

type bbPR struct {
	id                        int
	title, description, state string
	draft                     bool
	source, destination, base string
	created, updated          time.Time
	comments                  []map[string]any
}

func newBitbucket(t *testing.T) *bitbucket {
	bb := &bitbucket{t: t, now: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC),
		commits: map[string]*bbCommit{}, branches: map[string]string{}, prs: map[int]*bbPR{}}
	root := bb.commit("", map[string]string{"README.md": "# widgets\n", "src/widget.go": "package widget\n"})
	bb.branches["main"], bb.initial = root, root
	bb.srv = httptest.NewServer(http.HandlerFunc(bb.serve))
	t.Cleanup(bb.srv.Close)
	return bb
}

// commit stores a commit and returns its hash.
func (bb *bitbucket) commit(parent string, files map[string]string) string {
	h := sha1.New()
	_, _ = fmt.Fprintf(h, "%s\n%d\n", parent, len(bb.commits))
	for _, p := range slices.Sorted(maps.Keys(files)) {
		_, _ = fmt.Fprintf(h, "%s\x00%s\x00", p, files[p])
	}
	sha := hex.EncodeToString(h.Sum(nil))
	bb.commits[sha] = &bbCommit{sha: sha, parent: parent, files: files}
	return sha
}

func (bb *bitbucket) tick() time.Time {
	bb.now = bb.now.Add(time.Second)
	return bb.now
}

func (bb *bitbucket) bot() map[string]any {
	return map[string]any{"type": "user", "account_id": testBot, "uuid": testBotUUID, "nickname": "kojo"}
}

func (bb *bitbucket) errorReply(w http.ResponseWriter, status int, msg string) {
	reply(w, status, obj{"type": "error", "error": obj{"message": msg}})
}

func (bb *bitbucket) ref(name string) map[string]any {
	sha := bb.branches[name]
	parents := []obj{}
	if c := bb.commits[sha]; c.parent != "" {
		parents = append(parents, obj{"type": "commit", "hash": c.parent})
	}
	return obj{"type": "branch", "name": name, "target": obj{"type": "commit", "hash": sha, "parents": parents}}
}

func (bb *bitbucket) prJSON(p *bbPR) map[string]any {
	head := bb.branches[p.source]
	return obj{
		"type": "pullrequest", "id": p.id, "title": p.title, "description": p.description, "state": p.state, "draft": p.draft,
		"author":      bb.bot(),
		"source":      obj{"branch": obj{"name": p.source}, "commit": obj{"hash": head[:12]}},
		"destination": obj{"branch": obj{"name": p.destination}, "commit": obj{"hash": p.base[:12]}},
		"links":       obj{"html": obj{"href": "https://bitbucket.org/acme/widgets/pull-requests/" + strconv.Itoa(p.id)}},
		"created_on":  p.created.Format(time.RFC3339Nano), "updated_on": p.updated.Format(time.RFC3339Nano),
	}
}

func (bb *bitbucket) serve(w http.ResponseWriter, r *http.Request) {
	bb.mu.Lock()
	defer bb.mu.Unlock()
	assert.Equal(bb.t, "Bearer "+testToken, r.Header.Get("Authorization"))
	p, ok := strings.CutPrefix(r.URL.EscapedPath(), "/2.0")
	if !ok {
		bb.errorReply(w, 404, "not below /2.0")
		return
	}
	switch {
	case r.Method == http.MethodGet && p == "/user":
		reply(w, 200, bb.bot())
	case r.Method == http.MethodGet && p == "/repositories/acme":
		reply(w, 200, obj{"values": []obj{bb.repoJSON()}})
	case p == "/workspaces/acme/permissions/repositories/widgets":
		reply(w, 200, obj{"values": []obj{}})
	case p == "/repositories/acme/widgets":
		reply(w, 200, bb.repoJSON())
	case strings.HasPrefix(p, "/repositories/acme/widgets/"):
		bb.repoRoute(w, r, strings.TrimPrefix(p, "/repositories/acme/widgets"))
	default:
		bb.errorReply(w, 404, "Resource not found")
	}
}

func (bb *bitbucket) repoJSON() map[string]any {
	return obj{"type": "repository", "full_name": "acme/widgets", "is_private": true, "mainbranch": obj{"name": "main"},
		"links": obj{"html": obj{"href": "https://bitbucket.org/acme/widgets"},
			"clone": []obj{{"name": "https", "href": "https://kojo@bitbucket.org/acme/widgets.git"}}}}
}

// unescape decodes a slash-separated, escaped path.
func unescape(p string) string {
	s, err := url.PathUnescape(p)
	if err != nil {
		return "\x00invalid"
	}
	return s
}

func (bb *bitbucket) repoRoute(w http.ResponseWriter, r *http.Request, p string) {
	get, post, put := r.Method == http.MethodGet, r.Method == http.MethodPost, r.Method == http.MethodPut
	switch {
	case post && p == "/refs/branches":
		var in struct {
			Name   string `json:"name"`
			Target struct {
				Hash string `json:"hash"`
			} `json:"target"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		switch {
		case bb.branches[in.Name] != "":
			bb.errorReply(w, 400, "BRANCH_ALREADY_EXISTS")
		case bb.commits[in.Target.Hash] == nil:
			bb.errorReply(w, 400, "no such commit")
		default:
			bb.branches[in.Name] = in.Target.Hash
			reply(w, 201, bb.ref(in.Name))
		}
	case get && strings.HasPrefix(p, "/refs/branches/"):
		name := unescape(strings.TrimPrefix(p, "/refs/branches/"))
		if bb.branches[name] == "" {
			bb.errorReply(w, 404, "Branch not found")
			return
		}
		reply(w, 200, bb.ref(name))
	case get && strings.HasSuffix(p, "/statuses") && strings.HasPrefix(p, "/commit/"):
		reply(w, 200, obj{"values": []obj{}})
	case get && strings.HasPrefix(p, "/commit/"):
		prefix := strings.TrimPrefix(p, "/commit/")
		for sha := range bb.commits {
			if strings.HasPrefix(sha, prefix) {
				reply(w, 200, obj{"type": "commit", "hash": sha})
				return
			}
		}
		bb.errorReply(w, 404, "Commit not found")
	case get && strings.HasPrefix(p, "/src/"):
		bb.src(w, r, strings.TrimPrefix(p, "/src/"))
	case post && p == "/src":
		bb.commitForm(w, r)
	case get && p == "/branch-restrictions":
		reply(w, 200, obj{"values": []obj{}})
	case p == "/pullrequests":
		if post {
			bb.openPR(w, r)
		} else {
			bb.listPRs(w, r)
		}
	case strings.HasPrefix(p, "/pullrequests/"):
		rest := strings.TrimPrefix(p, "/pullrequests/")
		idText, sub, _ := strings.Cut(rest, "/")
		id, _ := strconv.Atoi(idText)
		pr := bb.prs[id]
		if pr == nil {
			bb.errorReply(w, 404, "Pull request not found")
			return
		}
		switch {
		case get && sub == "":
			reply(w, 200, bb.prJSON(pr))
		case put && sub == "":
			var in struct {
				Title       string `json:"title"`
				Description string `json:"description"`
				Draft       *bool  `json:"draft"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			pr.title, pr.description, pr.updated = in.Title, in.Description, bb.tick()
			if in.Draft != nil {
				pr.draft = *in.Draft
			}
			reply(w, 200, bb.prJSON(pr))
		case get && sub == "diff":
			spec := bb.branches[pr.source] + ".." + pr.base
			w.Header().Set("Location", "/2.0/repositories/acme/widgets/diff/"+spec)
			w.WriteHeader(http.StatusFound)
		case get && sub == "comments":
			reply(w, 200, obj{"values": pr.comments})
		case post && sub == "comments":
			var in struct {
				Content struct {
					Raw string `json:"raw"`
				} `json:"content"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			c := obj{"id": 1000 + len(pr.comments), "content": obj{"raw": in.Content.Raw}, "user": bb.bot(),
				"created_on": bb.tick().Format(time.RFC3339Nano)}
			pr.comments = append(pr.comments, c)
			reply(w, 201, c)
		default:
			bb.errorReply(w, 404, "Resource not found")
		}
	case get && strings.HasPrefix(p, "/diff/"):
		head, base, _ := strings.Cut(strings.TrimPrefix(p, "/diff/"), "..")
		bb.diff(w, base, head)
	default:
		// Pipelines are not enabled on this repository, and tags and
		// everything else do not exist.
		bb.errorReply(w, 404, "Resource not found")
	}
}

// src answers GET /src/{commit}/{path}: a file's bytes as an attachment,
// or a directory's entries down to max_depth.
func (bb *bitbucket) src(w http.ResponseWriter, r *http.Request, rest string) {
	sha, p, _ := strings.Cut(rest, "/")
	c := bb.commits[sha]
	if c == nil {
		bb.errorReply(w, 404, "Commit not found")
		return
	}
	dir := strings.HasSuffix(p, "/") || p == ""
	p = strings.Trim(unescape(p), "/")
	if content, ok := c.files[p]; ok && !dir {
		w.Header().Set("Content-Disposition", `attachment; filename="`+p[strings.LastIndex(p, "/")+1:]+`"`)
		_, _ = io.WriteString(w, content)
		return
	}
	depth, _ := strconv.Atoi(r.URL.Query().Get("max_depth"))
	depth = max(depth, 1)
	prefix := ""
	if p != "" {
		prefix = p + "/"
	}
	seen := map[string]bool{}
	var entries []obj
	for _, file := range slices.Sorted(maps.Keys(c.files)) {
		rel, ok := strings.CutPrefix(file, prefix)
		if !ok {
			continue
		}
		segs := strings.Split(rel, "/")
		for i := 1; i < len(segs) && i <= depth; i++ {
			d := prefix + strings.Join(segs[:i], "/")
			if !seen[d] {
				seen[d] = true
				entries = append(entries, obj{"type": "commit_directory", "path": d})
			}
		}
		if len(segs) <= depth {
			entries = append(entries, obj{"type": "commit_file", "path": file, "attributes": []string{}})
		}
	}
	if entries == nil {
		bb.errorReply(w, 404, "No such file or directory: "+p)
		return
	}
	reply(w, 200, obj{"pagelen": 100, "values": entries})
}

// commitForm answers POST /src.
func (bb *bitbucket) commitForm(w http.ResponseWriter, r *http.Request) {
	mr, err := r.MultipartReader()
	if err != nil {
		bb.errorReply(w, 400, "not multipart")
		return
	}
	fields := map[string][]string{}
	files := map[string]string{}
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			bb.errorReply(w, 400, err.Error())
			return
		}
		b, _ := io.ReadAll(part)
		_, params, _ := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
		if _, isFile := params["filename"]; isFile {
			files[strings.TrimPrefix(params["name"], "/")] = string(b)
		} else {
			fields[params["name"]] = append(fields[params["name"]], string(b))
		}
	}
	branch, parents := first(fields["branch"]), first(fields["parents"])
	head := bb.branches[branch]
	switch {
	case head == "":
		bb.errorReply(w, 400, "no branch")
		return
	case parents != "" && parents != head:
		bb.errorReply(w, 409, "Parent "+parents+" is not the tip of "+branch)
		return
	case first(fields["message"]) == "":
		bb.errorReply(w, 400, "no message")
		return
	}
	tree := map[string]string{}
	for p, c := range bb.commits[head].files {
		tree[p] = c
	}
	for _, del := range fields["files"] {
		if _, uploaded := files[strings.TrimPrefix(del, "/")]; !uploaded {
			delete(tree, strings.TrimPrefix(del, "/"))
		}
	}
	for p, c := range files {
		tree[p] = c
	}
	sha := bb.commit(head, tree)
	bb.branches[branch] = sha
	w.Header().Set("Location", bb.srv.URL+"/2.0/repositories/acme/widgets/commit/"+sha)
	w.WriteHeader(http.StatusCreated)
}

func first(v []string) string {
	if len(v) == 0 {
		return ""
	}
	return v[0]
}

func (bb *bitbucket) openPR(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Title       string `json:"title"`
		Description string `json:"description"`
		Draft       bool   `json:"draft"`
		Source      struct {
			Branch struct {
				Name string `json:"name"`
			} `json:"branch"`
		} `json:"source"`
		Destination struct {
			Branch struct {
				Name string `json:"name"`
			} `json:"branch"`
		} `json:"destination"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	if bb.branches[in.Source.Branch.Name] == "" || bb.branches[in.Destination.Branch.Name] == "" {
		bb.errorReply(w, 400, "no such branch")
		return
	}
	now := bb.tick()
	pr := &bbPR{id: len(bb.prs) + 1, title: in.Title, description: in.Description, state: "OPEN", draft: in.Draft,
		source: in.Source.Branch.Name, destination: in.Destination.Branch.Name, base: bb.branches[in.Destination.Branch.Name],
		created: now, updated: now}
	bb.prs[pr.id] = pr
	reply(w, 201, bb.prJSON(pr))
}

func (bb *bitbucket) listPRs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var since time.Time
	if expr := q.Get("q"); expr != "" {
		v, ok := strings.CutPrefix(expr, "updated_on >= ")
		require.True(bb.t, ok, "q %q", expr)
		var err error
		since, err = time.Parse(time.RFC3339, v)
		require.NoError(bb.t, err)
	}
	assert.Equal(bb.t, "-updated_on", q.Get("sort"))
	var list []*bbPR
	for _, p := range bb.prs {
		if slices.Contains(q["state"], p.state) && !p.updated.Before(since) {
			list = append(list, p)
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].updated.After(list[j].updated) })
	values := []obj{}
	for _, p := range list {
		values = append(values, bb.prJSON(p))
	}
	reply(w, 200, obj{"values": values})
}

// diff answers GET /diff/{head}..{base} with a unified diff of whole
// files.
func (bb *bitbucket) diff(w http.ResponseWriter, base, head string) {
	from, to := bb.commits[base], bb.commits[head]
	if from == nil || to == nil {
		bb.errorReply(w, 404, "Commit not found")
		return
	}
	paths := map[string]bool{}
	for p := range from.files {
		paths[p] = true
	}
	for p := range to.files {
		paths[p] = true
	}
	var b strings.Builder
	for _, p := range slices.Sorted(maps.Keys(paths)) {
		old, hadOld := from.files[p]
		now, hasNew := to.files[p]
		if hadOld == hasNew && old == now {
			continue
		}
		fmt.Fprintf(&b, "diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n@@ -1 +1 @@\n", p, p, p, p)
		for _, l := range strings.Split(strings.TrimSuffix(old, "\n"), "\n") {
			if hadOld {
				fmt.Fprintf(&b, "-%s\n", l)
			}
		}
		for _, l := range strings.Split(strings.TrimSuffix(now, "\n"), "\n") {
			if hasNew {
				fmt.Fprintf(&b, "+%s\n", l)
			}
		}
	}
	w.Header().Set("Content-Type", "text/plain")
	_, _ = io.WriteString(w, b.String())
}
