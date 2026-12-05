package github

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/xavidop/kojo/internal/surfaces/forge"
)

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
		path:   "/git/refs",
		body:   map[string]string{"ref": "refs/heads/" + name, "sha": fromSHA},
	}
	if err := f.repoCall(ctx, repo, rq, nil); err != nil {
		return fmt.Errorf("github: creating branch %s: %w", name, err)
	}
	return nil
}

// treeEntry is one file of POST /git/trees. A nil SHA deletes the path.
type treeEntry struct {
	Path string  `json:"path"`
	Mode string  `json:"mode"`
	Type string  `json:"type"`
	SHA  *string `json:"sha"`
}

// CommitFiles writes one commit on top of branch, which must exist, and
// returns the commit's SHA. The branch is kojo/*, or the head of a person's
// pull request that the write names (writableBranch). It uploads a blob per
// file, builds a tree on the branch's tree, commits it and moves the branch
// without force: when the branch moved in the meantime the update fails and
// nothing is lost. With forge.WithExpectedHead it starts only when the
// branch is at that commit, and a branch that moved after it was read is
// forge.ErrHeadMoved too. The commit is authored by the App's bot and signed
// by GitHub.
func (f *Forge) CommitFiles(ctx context.Context, repo forge.Repo, branch, message string, changes []forge.FileChange) (string, error) {
	if err := f.writableBranch(ctx, repo, branch); err != nil {
		return "", err
	}
	if err := checkChanges(changes); err != nil {
		return "", err
	}
	if strings.TrimSpace(message) == "" {
		return "", fmt.Errorf("github: a commit needs a message")
	}

	head, err := f.branchSHA(ctx, repo, branch)
	if err != nil {
		return "", fmt.Errorf("github: reading branch %s: %w", branch, err)
	}
	want, pinned := forge.ExpectedHead(ctx)
	if pinned && head != want {
		return "", fmt.Errorf("github: branch %s is at %s, not %s: %w", branch, head, want, forge.ErrHeadMoved)
	}
	var parent struct {
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
	}
	if err := f.repoCall(ctx, repo, request{method: http.MethodGet, path: "/git/commits/" + head}, &parent); err != nil {
		return "", err
	}

	entries := make([]treeEntry, 0, len(changes))
	for _, c := range changes {
		entry := treeEntry{Path: c.Path, Mode: "100644", Type: "blob"}
		if !c.Delete {
			var blob struct {
				SHA string `json:"sha"`
			}
			rq := request{
				method: http.MethodPost,
				path:   "/git/blobs",
				body: map[string]string{
					"content":  base64.StdEncoding.EncodeToString(c.Content),
					"encoding": "base64",
				},
			}
			if err := f.repoCall(ctx, repo, rq, &blob); err != nil {
				return "", fmt.Errorf("github: uploading %s: %w", c.Path, err)
			}
			entry.Mode, entry.SHA = fileMode(c), &blob.SHA
		}
		entries = append(entries, entry)
	}

	var tree struct {
		SHA string `json:"sha"`
	}
	rq := request{
		method: http.MethodPost,
		path:   "/git/trees",
		body:   map[string]any{"base_tree": parent.Tree.SHA, "tree": entries},
	}
	if err := f.repoCall(ctx, repo, rq, &tree); err != nil {
		return "", fmt.Errorf("github: building the tree: %w", err)
	}

	var commit struct {
		SHA string `json:"sha"`
	}
	rq = request{
		method: http.MethodPost,
		path:   "/git/commits",
		body:   map[string]any{"message": message, "tree": tree.SHA, "parents": []string{head}},
	}
	if err := f.repoCall(ctx, repo, rq, &commit); err != nil {
		return "", fmt.Errorf("github: creating the commit: %w", err)
	}

	rq = request{
		method: http.MethodPatch,
		path:   "/git/refs/heads/" + escapePath(branch),
		body:   map[string]any{"sha": commit.SHA, "force": false},
	}
	if err := f.repoCall(ctx, repo, rq, nil); err != nil {
		var ae *apiError
		if pinned && errors.As(err, &ae) && ae.status == http.StatusUnprocessableEntity {
			// Not a fast-forward: someone pushed after the branch was read.
			// The commit made here is on no branch.
			return "", fmt.Errorf("github: moving branch %s to %s: %w: %w", branch, commit.SHA, forge.ErrHeadMoved, err)
		}
		return "", fmt.Errorf("github: moving branch %s to %s: %w", branch, commit.SHA, err)
	}
	return commit.SHA, nil
}

// writableBranch is the branch rule of CommitFiles. A kojo/* branch is
// written as before. A branch outside kojo/* is written only when the
// context names a pull request (forge.WithTargetPullRequest) and an expected
// head (forge.WithExpectedHead), and that pull request, read here from
// GitHub, is open, has exactly this head branch, comes from this repository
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
		return fmt.Errorf("github: %q is not a valid branch name", branch)
	}
	pr, err := f.GetPR(ctx, repo, number)
	if err != nil {
		return fmt.Errorf("github: reading pull request #%d before writing to its branch: %w", number, err)
	}
	info, err := f.GetRepo(ctx, repo)
	if err != nil {
		return fmt.Errorf("github: reading the repository before writing to a pull request's branch: %w", err)
	}
	return forge.CheckPullRequestBranch(repo, info.DefaultBranch, pr, branch)
}

// OpenPR opens a pull request from req.Head into req.Base, as a draft when
// req.Draft is set.
func (f *Forge) OpenPR(ctx context.Context, repo forge.Repo, req forge.PRRequest) (*forge.PullRequest, error) {
	var p apiPR
	rq := request{
		method: http.MethodPost,
		path:   "/pulls",
		body: map[string]any{
			"title": req.Title, "head": req.Head, "base": req.Base, "body": req.Body, "draft": req.Draft,
		},
	}
	if err := f.repoCall(ctx, repo, rq, &p); err != nil {
		return nil, fmt.Errorf("github: opening a pull request from %s: %w", req.Head, err)
	}
	return p.pr(), nil
}

// UpdatePR changes a pull request's title and description with one PATCH.
// An empty title or body is left out, so that one stays as it is; with both
// empty nothing is sent. GitHub keeps the draft state in a flag of its own,
// so a new title does not change it.
func (f *Forge) UpdatePR(ctx context.Context, repo forge.Repo, number int, title, body string) error {
	fields := map[string]string{}
	if title != "" {
		fields["title"] = title
	}
	if body != "" {
		fields["body"] = body
	}
	if len(fields) == 0 {
		return nil
	}
	rq := request{method: http.MethodPatch, path: "/pulls/" + strconv.Itoa(number), body: fields}
	if err := f.repoCall(ctx, repo, rq, nil); err != nil {
		return fmt.Errorf("github: updating #%d: %w", number, err)
	}
	return nil
}

// MergePR merges a pull request. method is merge (the default), squash or
// rebase. A draft is marked ready for review first, because GitHub does not
// merge drafts.
func (f *Forge) MergePR(ctx context.Context, repo forge.Repo, number int, method, headSHA string) error {
	switch method {
	case "":
		method = "merge"
	case "merge", "squash", "rebase":
	default:
		return fmt.Errorf("github: merge method %q is not merge, squash or rebase", method)
	}
	p, err := f.getPR(ctx, repo, number)
	if err != nil {
		return err
	}
	if headSHA == "" {
		headSHA = p.Head.SHA
	}
	if p.Head.SHA != headSHA {
		return fmt.Errorf("github: #%d is at %s, not at %s: %w", number, p.Head.SHA, headSHA, forge.ErrHeadMoved)
	}
	if p.Draft {
		if err := f.markReady(ctx, repo, p.NodeID); err != nil {
			return fmt.Errorf("github: marking #%d ready for review: %w", number, err)
		}
	}
	rq := request{
		method: http.MethodPut,
		path:   "/pulls/" + strconv.Itoa(number) + "/merge",
		// The head SHA makes GitHub refuse when commits arrived after the
		// policy looked at the pull request.
		body: map[string]string{"merge_method": method, "sha": headSHA},
	}
	if err := f.repoCall(ctx, repo, rq, nil); err != nil {
		return fmt.Errorf("github: merging #%d: %w", number, err)
	}
	return nil
}

// markReady takes a pull request out of draft. Only the GraphQL API can.
func (f *Forge) markReady(ctx context.Context, repo forge.Repo, nodeID string) error {
	_, token, err := f.repoToken(ctx, repo)
	if err != nil {
		return err
	}
	rq := request{
		method: http.MethodPost,
		path:   "/graphql",
		auth:   "Bearer " + token,
		body: map[string]any{
			"query":     `mutation($id: ID!) { markPullRequestReadyForReview(input: {pullRequestId: $id}) { pullRequest { isDraft } } }`,
			"variables": map[string]string{"id": nodeID},
		},
	}
	resp, err := f.sendURL(ctx, f.graphql, rq)
	if err != nil {
		return err
	}
	var out struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(resp.body, &out); err != nil {
		return fmt.Errorf("github: decoding the GraphQL response: %w", err)
	}
	var errs []error
	for _, e := range out.Errors {
		errs = append(errs, errors.New(e.Message))
	}
	return errors.Join(errs...)
}
