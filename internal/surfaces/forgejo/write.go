package forgejo

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// wipPrefix is how OpenPR marks a draft: the forge reads it from the title.
const wipPrefix = "WIP: "

// wipRE matches the title prefixes the forge treats as work in progress by
// default (WORK_IN_PROGRESS_PREFIXES).
var wipRE = regexp.MustCompile(`(?i)^\s*(?:(?:wip:|\[wip\])\s*)+`)

// Comment posts a comment on an issue or pull request.
func (f *Forge) Comment(ctx context.Context, repo forge.Repo, number int, body string) (*forge.Comment, error) {
	var c apiComment
	rq := request{
		method: http.MethodPost,
		path:   "/issues/" + strconv.Itoa(number) + "/comments",
		body:   map[string]string{"body": body},
	}
	if err := f.repoCall(ctx, repo, rq, &c); err != nil {
		return nil, err
	}
	out := c.comment()
	return &out, nil
}

// CreateBranch creates the branch name at fromSHA. name must be kojo/*. It
// fails if the branch exists.
func (f *Forge) CreateBranch(ctx context.Context, repo forge.Repo, name, fromSHA string) error {
	if err := checkBranch(name); err != nil {
		return err
	}
	rq := request{
		method: http.MethodPost,
		path:   "/branches",
		body:   map[string]string{"new_branch_name": name, "old_ref_name": fromSHA},
	}
	if err := f.repoCall(ctx, repo, rq, nil); err != nil {
		return fmt.Errorf("forgejo: creating branch %s: %w", name, err)
	}
	return nil
}

// fileOp is one file of a commit, ready for either contents endpoint.
type fileOp struct {
	Operation string `json:"operation"` // create, update, delete
	Path      string `json:"path"`
	Content   string `json:"content,omitempty"` // base64
	// SHA is the blob being replaced or deleted.
	SHA string `json:"sha,omitempty"`
}

// fileResponse is the answer of every contents write.
type fileResponse struct {
	Commit struct {
		SHA string `json:"sha"`
	} `json:"commit"`
}

// blobSHA returns the SHA of the file at path on branch, or "" when there
// is none.
func (f *Forge) blobSHA(ctx context.Context, repo forge.Repo, branch, filePath string) (string, error) {
	var c struct {
		Type string `json:"type"`
		SHA  string `json:"sha"`
	}
	rq := request{
		method: http.MethodGet,
		path:   "/contents/" + escapePath(filePath),
		query:  url.Values{"ref": {branch}},
	}
	resp, err := f.repoSend(ctx, repo, rq)
	if errors.Is(err, forge.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(strings.TrimSpace(string(resp.body)), "[") {
		return "", fmt.Errorf("forgejo: %s is a directory on %s", filePath, branch)
	}
	if err := json.Unmarshal(resp.body, &c); err != nil {
		return "", fmt.Errorf("forgejo: decoding the response of GET %s: %w", rq.path, err)
	}
	if c.Type != "file" {
		return "", fmt.Errorf("forgejo: %s is a %s on %s, not a file", filePath, c.Type, branch)
	}
	return c.SHA, nil
}

// writableBranch is the branch rule of CommitFiles. A kojo/* branch is
// written as before. A branch outside kojo/* is written only when the
// context names a pull request (forge.WithTargetPullRequest) and an expected
// head (forge.WithExpectedHead), and that pull request, read here from the
// forge, is open, has exactly this head branch, comes from this repository
// and not a fork, and the branch is not the default branch
// (forge.CheckPullRequestBranch). Without either mark the kojo/* refusal
// stands and no request is made.
func (f *Forge) writableBranch(ctx context.Context, repo forge.Repo, branch string) error {
	if strings.HasPrefix(branch, branchPrefix) {
		return checkBranch(branch)
	}
	number, named := forge.TargetPullRequest(ctx)
	if _, pinned := forge.ExpectedHead(ctx); !named || !pinned {
		return checkBranch(branch)
	}
	if !validRefName(branch) {
		return fmt.Errorf("forgejo: %q is not a valid branch name", branch)
	}
	pr, err := f.GetPR(ctx, repo, number)
	if err != nil {
		return fmt.Errorf("forgejo: reading pull request #%d before writing to its branch: %w", number, err)
	}
	info, err := f.GetRepo(ctx, repo)
	if err != nil {
		return fmt.Errorf("forgejo: reading the repository before writing to a pull request's branch: %w", err)
	}
	return forge.CheckPullRequestBranch(repo, info.DefaultBranch, pr, branch)
}

// CommitFiles writes the changes on top of branch, which must exist, and
// returns the SHA of the last commit it made: one commit for all files, or
// one per file on a server without the multi-file endpoint. The branch is
// kojo/*, or the head of a person's pull request that the write names
// (writableBranch).
//
// It looks at the branch to choose between create and update and to find
// the blob each update or delete replaces; when the branch changed in
// between, the forge refuses the commit. With forge.WithExpectedHead it
// starts only when the branch is at that commit and reads the blobs there,
// so a push that landed after the branch was read and changed one of the
// files makes the forge refuse the commit, and that is forge.ErrHeadMoved
// too; a push that changed other files stays, under the new commit. The
// one-file-at-a-time fallback of an old server checks each file the same
// way. The contents API has no file mode:
// creating a file with mode 100755 is refused, and an updated file keeps the
// mode it has.
func (f *Forge) CommitFiles(ctx context.Context, repo forge.Repo, branch, message string, changes []forge.FileChange) (string, error) {
	if err := f.writableBranch(ctx, repo, branch); err != nil {
		return "", err
	}
	if err := checkChanges(changes); err != nil {
		return "", err
	}
	if strings.TrimSpace(message) == "" {
		return "", errors.New("forgejo: a commit needs a message")
	}

	ref := branch
	expected, pinned := forge.ExpectedHead(ctx)
	if pinned {
		b, err := f.branch(ctx, repo, branch)
		if err != nil {
			return "", fmt.Errorf("forgejo: reading branch %s: %w", branch, err)
		}
		if b.Commit.ID != expected {
			return "", fmt.Errorf("forgejo: branch %s is at %s, not %s: %w", branch, b.Commit.ID, expected, forge.ErrHeadMoved)
		}
		ref = expected
	}
	ops := make([]fileOp, 0, len(changes))
	for _, c := range changes {
		sha, err := f.blobSHA(ctx, repo, ref, c.Path)
		if err != nil {
			return "", fmt.Errorf("forgejo: looking up %s on %s: %w", c.Path, branch, err)
		}
		op := fileOp{Path: c.Path, SHA: sha}
		switch {
		case c.Delete && sha == "":
			return "", fmt.Errorf("forgejo: cannot delete %s: it is not on %s", c.Path, branch)
		case c.Delete:
			op.Operation = "delete"
		case sha == "" && fileMode(c) == "100755":
			return "", fmt.Errorf("forgejo: cannot create %s as an executable file: the contents API has no file mode", c.Path)
		case sha == "":
			op.Operation = "create"
		default:
			op.Operation = "update"
		}
		if !c.Delete {
			op.Content = base64.StdEncoding.EncodeToString(c.Content)
		}
		ops = append(ops, op)
	}

	if !f.perFile.Load() {
		var out fileResponse
		rq := request{
			method: http.MethodPost,
			path:   "/contents",
			body:   map[string]any{"branch": branch, "message": message, "files": ops},
		}
		err := f.repoCall(ctx, repo, rq, &out)
		var ae *apiError
		switch {
		case err == nil && out.Commit.SHA == "":
			return "", errors.New("forgejo: the commit came back without a SHA")
		case err == nil:
			return out.Commit.SHA, nil
		case errors.As(err, &ae) && (ae.status == http.StatusNotFound || ae.status == http.StatusMethodNotAllowed):
			// No multi-file endpoint on this server, or no such repository:
			// the per-file calls tell which.
		case pinned && errors.As(err, &ae) && (ae.status == http.StatusConflict || ae.status == http.StatusUnprocessableEntity):
			// A blob is not the one read at the expected head, or a file to
			// create exists: a push landed after the branch was read.
			return "", fmt.Errorf("forgejo: committing to %s: %w: %w", branch, forge.ErrHeadMoved, err)
		default:
			return "", fmt.Errorf("forgejo: committing to %s: %w", branch, err)
		}
	}

	sha, err := f.commitPerFile(ctx, repo, branch, message, ops)
	if err != nil {
		return "", err
	}
	if !f.perFile.Swap(true) {
		f.log.WarnContext(ctx, "forgejo: the server has no multi-file contents endpoint; committing one file at a time", "base", f.base)
	}
	return sha, nil
}

// commitPerFile writes one commit per file, each with the same message,
// through the single-file contents endpoints of Gitea before 1.20. It is not
// atomic: a failure leaves the commits made so far on the branch.
func (f *Forge) commitPerFile(ctx context.Context, repo forge.Repo, branch, message string, ops []fileOp) (string, error) {
	var last string
	for i, op := range ops {
		body := map[string]string{"branch": branch, "message": message}
		rq := request{path: "/contents/" + escapePath(op.Path), body: body}
		switch op.Operation {
		case "create":
			rq.method = http.MethodPost
			body["content"] = op.Content
		case "update":
			rq.method = http.MethodPut
			body["content"], body["sha"] = op.Content, op.SHA
		case "delete":
			rq.method = http.MethodDelete
			body["sha"] = op.SHA
		}
		var out fileResponse
		if err := f.repoCall(ctx, repo, rq, &out); err != nil {
			var ae *apiError
			if _, pinned := forge.ExpectedHead(ctx); pinned && errors.As(err, &ae) && (ae.status == http.StatusConflict || ae.status == http.StatusUnprocessableEntity) {
				return "", fmt.Errorf("forgejo: committing %s to %s (file %d of %d): %w: %w", op.Path, branch, i+1, len(ops), forge.ErrHeadMoved, err)
			}
			return "", fmt.Errorf("forgejo: committing %s to %s (file %d of %d): %w", op.Path, branch, i+1, len(ops), err)
		}
		last = out.Commit.SHA
	}
	if last == "" {
		return "", errors.New("forgejo: the commit came back without a SHA")
	}
	return last, nil
}

// OpenPR opens a pull request from req.Head into req.Base. A draft gets the
// "WIP: " title prefix, which is how the forge marks one.
func (f *Forge) OpenPR(ctx context.Context, repo forge.Repo, req forge.PRRequest) (*forge.PullRequest, error) {
	title := req.Title
	if req.Draft && !wipRE.MatchString(title) {
		title = wipPrefix + title
	}
	var p apiPR
	rq := request{
		method: http.MethodPost,
		path:   "/pulls",
		body:   map[string]string{"head": req.Head, "base": req.Base, "title": title, "body": req.Body},
	}
	if err := f.repoCall(ctx, repo, rq, &p); err != nil {
		return nil, fmt.Errorf("forgejo: opening a pull request from %s: %w", req.Head, err)
	}
	return p.pr(), nil
}

// UpdatePR changes a pull request's title and description with one PATCH.
// An empty title or body is left out, so that one stays as it is; with both
// empty nothing is sent. The forge reads a draft from the title, so a new
// title keeps the pull request's draft state: it gets the "WIP: " prefix on
// a draft and loses any WIP prefix on a pull request that is ready. That
// takes a read first; a new description alone is one request.
func (f *Forge) UpdatePR(ctx context.Context, repo forge.Repo, number int, title, body string) error {
	fields := map[string]string{}
	if body != "" {
		fields["body"] = body
	}
	if title != "" {
		bare := wipRE.ReplaceAllString(title, "")
		if strings.TrimSpace(bare) == "" {
			return fmt.Errorf("forgejo: the title %q has nothing but a WIP prefix", title)
		}
		p, err := f.getPR(ctx, repo, number)
		if err != nil {
			return err
		}
		if p.draft() {
			bare = wipPrefix + bare
		}
		fields["title"] = bare
	}
	if len(fields) == 0 {
		return nil
	}
	rq := request{method: http.MethodPatch, path: "/pulls/" + strconv.Itoa(number), body: fields}
	if err := f.repoCall(ctx, repo, rq, nil); err != nil {
		return fmt.Errorf("forgejo: updating #%d: %w", number, err)
	}
	return nil
}

// MergePR merges a pull request. method is merge (the default), squash or
// rebase. A draft is taken out of draft first, by removing the WIP prefix
// from its title.
func (f *Forge) MergePR(ctx context.Context, repo forge.Repo, number int, method, headSHA string) error {
	switch method {
	case "":
		method = "merge"
	case "merge", "squash", "rebase":
	default:
		return fmt.Errorf("forgejo: merge method %q is not merge, squash or rebase", method)
	}
	p, err := f.getPR(ctx, repo, number)
	if err != nil {
		return err
	}
	if headSHA == "" {
		headSHA = p.Head.SHA
	}
	if p.Head.SHA != headSHA {
		return fmt.Errorf("forgejo: #%d is at %s, not at %s: %w", number, p.Head.SHA, headSHA, forge.ErrHeadMoved)
	}
	pull := "/pulls/" + strconv.Itoa(number)
	if wipRE.MatchString(p.Title) {
		rq := request{method: http.MethodPatch, path: pull, body: map[string]string{"title": wipRE.ReplaceAllString(p.Title, "")}}
		if err := f.repoCall(ctx, repo, rq, nil); err != nil {
			return fmt.Errorf("forgejo: marking #%d ready: %w", number, err)
		}
	}
	rq := request{
		method: http.MethodPost,
		path:   pull + "/merge",
		// The head commit makes the forge refuse when commits arrived after
		// the policy looked at the pull request.
		body: map[string]string{"Do": method, "head_commit_id": headSHA},
	}
	if err := f.repoCall(ctx, repo, rq, nil); err != nil {
		return fmt.Errorf("forgejo: merging #%d: %w", number, err)
	}
	return nil
}
