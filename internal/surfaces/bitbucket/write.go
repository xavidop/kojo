package bitbucket

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// Comment posts a comment on a pull request's conversation. A number
// marked as an issue (forge.WithPullRequest) is forge.ErrNotFound:
// Bitbucket Cloud has no issues.
func (f *Forge) Comment(ctx context.Context, repo forge.Repo, number int, body string) (*forge.Comment, error) {
	if isPR, known := forge.IsPullRequest(ctx); known && !isPR {
		return nil, notAnIssue(repo, number)
	}
	var c apiComment
	rq := request{
		method: http.MethodPost,
		path:   "/pullrequests/" + strconv.Itoa(number) + "/comments",
		body:   map[string]any{"content": map[string]string{"raw": body}},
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
		path:   "/refs/branches",
		body:   map[string]any{"name": name, "target": map[string]string{"hash": fromSHA}},
	}
	if err := f.repoCall(ctx, repo, rq, nil); err != nil {
		return fmt.Errorf("bitbucket: creating branch %s: %w", name, err)
	}
	return nil
}

// fileMode is the git mode of a change, 100644 unless it says 100755.
func fileMode(c forge.FileChange) string {
	if c.Mode == "100755" {
		return "100755"
	}
	return "100644"
}

// commitForm is the multipart body of POST /src: the message, the branch
// and the parent commit as fields; each new or changed file as a file
// field named by its path from the repository root, with the executable
// attribute for mode 100755; each deleted path in a files field without a
// file of that name. Paths start with a slash, so that a file named like a
// field ("message") is still a file.
func commitForm(branch, parent, message string, changes []forge.FileChange) ([]byte, string, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	fields := [][2]string{{"message", message}, {"branch", branch}, {"parents", parent}}
	for _, c := range changes {
		if c.Delete {
			fields = append(fields, [2]string{"files", "/" + c.Path})
		}
	}
	for _, kv := range fields {
		if err := w.WriteField(kv[0], kv[1]); err != nil {
			return nil, "", err
		}
	}
	for _, c := range changes {
		if c.Delete {
			continue
		}
		// checkChanges keeps quotes, backslashes and control characters
		// out of paths, so they need no escaping here.
		disp := fmt.Sprintf(`form-data; name="/%s"; filename="%s"`, c.Path, path.Base(c.Path))
		if fileMode(c) == "100755" {
			disp += `; x-attributes="executable"`
		}
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", disp)
		h.Set("Content-Type", "application/octet-stream")
		part, err := w.CreatePart(h)
		if err != nil {
			return nil, "", err
		}
		if _, err := part.Write(c.Content); err != nil {
			return nil, "", err
		}
	}
	if err := w.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), w.FormDataContentType(), nil
}

// locationCommit finds the commit in the Location of a POST /src answer.
var locationCommit = regexp.MustCompile(`/commit/([0-9a-f]{40})(?:$|[/?#])`)

// writableBranch is the branch rule of CommitFiles. A kojo/* branch is
// written as before. A branch outside kojo/* is written only when the
// context names a pull request (forge.WithTargetPullRequest) and an expected
// head (forge.WithExpectedHead), and that pull request, read here from
// Bitbucket, is open, has exactly this source branch, comes from this
// repository and not a fork, and the branch is not the main branch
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
		return fmt.Errorf("bitbucket: %q is not a valid branch name", branch)
	}
	pr, err := f.GetPR(ctx, repo, number)
	if err != nil {
		return fmt.Errorf("bitbucket: reading pull request #%d before writing to its branch: %w", number, err)
	}
	info, err := f.GetRepo(ctx, repo)
	if err != nil {
		return fmt.Errorf("bitbucket: reading the repository before writing to a pull request's branch: %w", err)
	}
	return forge.CheckPullRequestBranch(repo, info.DefaultBranch, pr, branch)
}

// CommitFiles writes the changes as one commit on top of branch, which
// must exist, and returns its SHA. The branch is kojo/*, or the source
// branch of a person's pull request that the write names (writableBranch).
//
// It reads the branch's head and names it as the commit's parent, and
// Bitbucket refuses (409) a commit whose parent is no longer the branch's
// head: a push that lands in between is never overwritten. With
// forge.WithExpectedHead the head must be that commit before anything is
// sent, and both a different head and a refusal are forge.ErrHeadMoved.
// Files keep exactly the mode given: an updated executable file stays
// executable only with mode 100755.
func (f *Forge) CommitFiles(ctx context.Context, repo forge.Repo, branch, message string, changes []forge.FileChange) (string, error) {
	if err := f.writableBranch(ctx, repo, branch); err != nil {
		return "", err
	}
	if err := checkChanges(changes); err != nil {
		return "", err
	}
	if strings.TrimSpace(message) == "" {
		return "", errors.New("bitbucket: a commit needs a message")
	}
	b, err := f.branch(ctx, repo, branch)
	if err != nil {
		return "", fmt.Errorf("bitbucket: reading branch %s: %w", branch, err)
	}
	parent := b.Target.Hash
	expected, pinned := forge.ExpectedHead(ctx)
	if pinned && parent != expected {
		return "", fmt.Errorf("bitbucket: branch %s is at %s, not %s: %w", branch, parent, expected, forge.ErrHeadMoved)
	}
	form, contentType, err := commitForm(branch, parent, message, changes)
	if err != nil {
		return "", fmt.Errorf("bitbucket: building the commit: %w", err)
	}
	resp, err := f.repoSend(ctx, repo, request{method: http.MethodPost, path: "/src", form: form, formType: contentType})
	switch {
	case statusOf(err) == http.StatusConflict && pinned:
		return "", fmt.Errorf("bitbucket: committing to %s: %w: %w", branch, forge.ErrHeadMoved, err)
	case statusOf(err) == http.StatusConflict:
		return "", fmt.Errorf("bitbucket: committing to %s: the branch moved while the commit was made: %w", branch, err)
	case err != nil:
		return "", fmt.Errorf("bitbucket: committing to %s: %w", branch, err)
	}
	if m := locationCommit.FindStringSubmatch(resp.header.Get("Location")); m != nil {
		return m[1], nil
	}
	// Bitbucket documents only the 201: the branch says what it wrote.
	after, err := f.branch(ctx, repo, branch)
	if err != nil {
		return "", fmt.Errorf("bitbucket: reading branch %s after the commit: %w", branch, err)
	}
	if after.Target.Hash == parent || len(after.Target.Parents) == 0 || after.Target.Parents[0].Hash != parent {
		return "", fmt.Errorf("bitbucket: committed to %s, but its head %s is not a child of %s: cannot tell which commit was written", branch, after.Target.Hash, parent)
	}
	return after.Target.Hash, nil
}

// OpenPR opens a pull request from req.Head into req.Base, as a draft when
// req.Draft is set.
func (f *Forge) OpenPR(ctx context.Context, repo forge.Repo, req forge.PRRequest) (*forge.PullRequest, error) {
	var p apiPR
	rq := request{
		method: http.MethodPost,
		path:   "/pullrequests",
		body: map[string]any{
			"title":       req.Title,
			"description": req.Body,
			"source":      map[string]any{"branch": map[string]string{"name": req.Head}},
			"destination": map[string]any{"branch": map[string]string{"name": req.Base}},
			"draft":       req.Draft,
		},
	}
	if err := f.repoCall(ctx, repo, rq, &p); err != nil {
		return nil, fmt.Errorf("bitbucket: opening a pull request from %s: %w", req.Head, err)
	}
	pr := p.pr()
	if err := f.expandPR(ctx, repo, pr, true); err != nil {
		return nil, err
	}
	return pr, nil
}

// reviewers is the reviewers field of a PUT: the pull request's reviewers
// as they are. Bitbucket has been reported to drop the reviewers of a PUT
// that leaves the field out.
func reviewers(p *apiPR) []map[string]string {
	out := []map[string]string{}
	for _, r := range p.Reviewers {
		switch {
		case r.UUID != "":
			out = append(out, map[string]string{"uuid": r.UUID})
		case r.AccountID != "":
			out = append(out, map[string]string{"account_id": r.AccountID})
		}
	}
	return out
}

// put changes a pull request with one PUT that carries its title,
// description, reviewers and draft state, each as given.
func (f *Forge) put(ctx context.Context, repo forge.Repo, p *apiPR, title, body string, draft bool) error {
	rq := request{
		method: http.MethodPut,
		path:   "/pullrequests/" + strconv.Itoa(p.ID),
		body:   map[string]any{"title": title, "description": body, "reviewers": reviewers(p), "draft": draft},
	}
	return f.repoCall(ctx, repo, rq, nil)
}

// UpdatePR changes a pull request's title and description. An empty title
// or body leaves that one as it is; with both empty nothing is sent.
// Bitbucket's PUT takes the whole pull request, so the adapter reads it
// first and sends back its reviewers and its draft state unchanged.
func (f *Forge) UpdatePR(ctx context.Context, repo forge.Repo, number int, title, body string) error {
	if title == "" && body == "" {
		return nil
	}
	p, err := f.getPR(ctx, repo, number)
	if err != nil {
		return err
	}
	if title == "" {
		title = p.Title
	}
	if body == "" {
		body = p.body()
	}
	if err := f.put(ctx, repo, p, title, body, p.Draft); err != nil {
		return fmt.Errorf("bitbucket: updating #%d: %w", number, err)
	}
	return nil
}

// mergeStrategies maps the merge policy's methods to Bitbucket's merge
// strategies. A rebase is rebase_fast_forward: the commits rebased onto
// the destination, without a merge commit.
var mergeStrategies = map[string]string{
	"":       "merge_commit",
	"merge":  "merge_commit",
	"squash": "squash",
	"rebase": "rebase_fast_forward",
}

// MergePR merges a pull request. method is merge (the default), squash or
// rebase, and must be one the destination branch allows. A draft is
// marked ready first.
//
// Bitbucket's merge endpoint takes no expected head commit. MergePR reads
// the pull request's head right before it merges and returns
// forge.ErrHeadMoved when that is not headSHA; a push in the moment
// between that read and the merge is merged with it, and is then logged as
// an error. A merge Bitbucket runs as a task (a long one, or one the
// destination's merge queue takes) is waited for up to two minutes; one
// still pending then is an error that says so.
func (f *Forge) MergePR(ctx context.Context, repo forge.Repo, number int, method, headSHA string) error {
	strategy, ok := mergeStrategies[method]
	if !ok {
		return fmt.Errorf("bitbucket: merge method %q is not merge, squash or rebase", method)
	}
	p, err := f.getPR(ctx, repo, number)
	if err != nil {
		return err
	}
	if p.State != "OPEN" {
		return fmt.Errorf("bitbucket: #%d is %s, not open", number, strings.ToLower(p.State))
	}
	head, err := f.expand(ctx, repo, p.Source.hash())
	if err != nil {
		return err
	}
	if headSHA == "" {
		headSHA = head
	}
	if head != headSHA {
		return fmt.Errorf("bitbucket: #%d is at %s, not at %s: %w", number, head, headSHA, forge.ErrHeadMoved)
	}
	if allowed := p.Destination.Branch.MergeStrategies; len(allowed) > 0 && !slices.Contains(allowed, strategy) {
		return fmt.Errorf("bitbucket: %s does not allow the %s merge strategy (it allows %s)", p.Destination.Branch.Name, strategy, strings.Join(allowed, ", "))
	}
	if p.Draft {
		if err := f.put(ctx, repo, p, p.Title, p.body(), false); err != nil {
			return fmt.Errorf("bitbucket: marking #%d ready: %w", number, err)
		}
	}
	rq := request{
		method: http.MethodPost,
		path:   "/pullrequests/" + strconv.Itoa(number) + "/merge",
		body:   map[string]string{"type": "pullrequest", "merge_strategy": strategy},
	}
	resp, err := f.repoSend(ctx, repo, rq)
	switch {
	case statusOf(err) == http.StatusConflict:
		return fmt.Errorf("bitbucket: merging #%d: a branch changed during the merge: %w: %w", number, forge.ErrHeadMoved, err)
	case err != nil:
		return fmt.Errorf("bitbucket: merging #%d: %w", number, err)
	}
	merged := resp.body
	if resp.status == http.StatusAccepted {
		if merged, err = f.awaitMerge(ctx, number, resp.header.Get("Location")); err != nil {
			return err
		}
	}
	var result apiPR
	if len(bytes.TrimSpace(merged)) > 0 && json.Unmarshal(merged, &result) == nil {
		if got := result.Source.hash(); got != "" && !strings.HasPrefix(headSHA, got) {
			f.log.ErrorContext(ctx, "bitbucket: merged a head other than the one whose checks were read",
				"repo", repo.Path, "number", number, "merged", got, "checked", headSHA)
		}
	}
	return nil
}

// awaitMerge polls the task Bitbucket runs a merge as, and returns the
// merged pull request.
func (f *Forge) awaitMerge(ctx context.Context, number int, location string) ([]byte, error) {
	if location == "" {
		return nil, fmt.Errorf("bitbucket: merging #%d: the merge was accepted without a task to follow", number)
	}
	deadline := f.now().Add(f.pollFor)
	for {
		var task struct {
			Status string          `json:"task_status"`
			Result json.RawMessage `json:"merge_result"`
		}
		err := f.call(ctx, request{method: http.MethodGet, url: location}, &task)
		switch {
		case err != nil:
			return nil, fmt.Errorf("bitbucket: merging #%d: %w", number, err)
		case task.Status == "SUCCESS":
			return task.Result, nil
		case f.now().After(deadline):
			return nil, fmt.Errorf("bitbucket: merging #%d: the merge is still pending after %s (a merge queue lands it later)", number, f.pollFor)
		}
		t := time.NewTimer(f.pollEvery)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
}
