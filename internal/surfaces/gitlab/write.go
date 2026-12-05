package gitlab

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// draftPrefix is how OpenPR marks a draft: GitLab reads it from the title.
const draftPrefix = "Draft: "

// draftRE matches the title prefixes GitLab treats as a draft marker.
var draftRE = regexp.MustCompile(`(?i)^\s*(?:(?:\[draft\]|\(draft\)|draft:)\s*)+`)

// Comment posts a comment on an issue or merge request.
// forge.WithPullRequest says which one a number means.
func (f *Forge) Comment(ctx context.Context, repo forge.Repo, number int, body string) (*forge.Comment, error) {
	t, err := f.resolve(ctx, repo, number)
	if err != nil {
		return nil, err
	}
	var n apiNote
	rq := request{method: http.MethodPost, path: t.path(number) + "/notes", body: map[string]string{"body": body}}
	if err := f.projectCall(ctx, repo, rq, &n); err != nil {
		return nil, err
	}
	c := n.comment(t.issue.HTMLURL)
	return &c, nil
}

// CreateBranch creates the branch name at fromSHA. name must be kojo/*. It
// fails if the branch exists.
func (f *Forge) CreateBranch(ctx context.Context, repo forge.Repo, name, fromSHA string) error {
	if err := checkBranch(name); err != nil {
		return err
	}
	rq := request{
		method: http.MethodPost,
		path:   "/repository/branches",
		body:   map[string]string{"branch": name, "ref": fromSHA},
	}
	if err := f.projectCall(ctx, repo, rq, nil); err != nil {
		return fmt.Errorf("gitlab: creating branch %s: %w", name, err)
	}
	return nil
}

// commitAction is one entry of "actions" in POST /repository/commits.
type commitAction struct {
	Action   string `json:"action"` // create, update, delete, chmod
	FilePath string `json:"file_path"`
	Content  string `json:"content,omitempty"`
	Encoding string `json:"encoding,omitempty"`
	// ExecuteFilemode is only read by chmod.
	ExecuteFilemode *bool `json:"execute_filemode,omitempty"`
	// LastCommitID is the last commit that changed the file as the caller
	// saw it. GitLab reads it for update and delete, and refuses the
	// commit when the file changed on the branch since.
	LastCommitID string `json:"last_commit_id,omitempty"`
}

// fileState says whether a file exists at ref (a branch or a commit),
// whether it is executable and which commit last changed it. It is a HEAD
// request: GitLab answers in headers.
func (f *Forge) fileState(ctx context.Context, repo forge.Repo, ref, filePath string) (st fileStat, err error) {
	base, err := projectPath(repo)
	if err != nil {
		return st, err
	}
	rq := request{
		method: http.MethodHead,
		path:   base + "/repository/files/" + url.PathEscape(filePath),
		query:  url.Values{"ref": {ref}},
	}
	resp, err := f.send(ctx, rq)
	if errors.Is(err, forge.ErrNotFound) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	return fileStat{exists: true, executable: resp.header.Get("X-Gitlab-Execute-Filemode") == "true",
		lastCommit: resp.header.Get("X-Gitlab-Last-Commit-Id")}, nil
}

// fileStat is what fileState found.
type fileStat struct {
	exists, executable bool
	lastCommit         string
}

// writableBranch is the branch rule of CommitFiles. A kojo/* branch is
// written as before. A branch outside kojo/* is written only when the
// context names a merge request (forge.WithTargetPullRequest) and an
// expected head (forge.WithExpectedHead), and that merge request, read here
// from GitLab, is open, has exactly this source branch, comes from this
// project and not a fork, and the branch is not the default branch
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
		return fmt.Errorf("gitlab: %q is not a valid branch name", branch)
	}
	pr, err := f.GetPR(ctx, repo, number)
	if err != nil {
		return fmt.Errorf("gitlab: reading merge request !%d before writing to its branch: %w", number, err)
	}
	info, err := f.GetRepo(ctx, repo)
	if err != nil {
		return fmt.Errorf("gitlab: reading the project before writing to a merge request's branch: %w", err)
	}
	return forge.CheckPullRequestBranch(repo, info.DefaultBranch, pr, branch)
}

// CommitFiles writes one commit on top of branch, which must exist, and
// returns the commit's SHA. The branch is kojo/*, or the source branch of a
// person's merge request that the write names (writableBranch). It looks at the branch to choose
// between create and update for each file, and adds a chmod action where
// the executable bit has to change. GitLab applies all actions or none; when
// the branch changed in between so that an action no longer fits, the commit
// is refused.
//
// With forge.WithExpectedHead it starts only when the branch is at that
// commit, looks at the files there, and names for each update and delete
// the last commit that changed the file (last_commit_id): GitLab refuses the
// commit when a push that landed after the branch was read changed one of
// those files, and that is forge.ErrHeadMoved too. A push that changed other
// files stays, under the new commit.
func (f *Forge) CommitFiles(ctx context.Context, repo forge.Repo, branch, message string, changes []forge.FileChange) (string, error) {
	if err := f.writableBranch(ctx, repo, branch); err != nil {
		return "", err
	}
	if err := checkChanges(changes); err != nil {
		return "", err
	}
	if strings.TrimSpace(message) == "" {
		return "", errors.New("gitlab: a commit needs a message")
	}

	ref := branch
	expected, pinned := forge.ExpectedHead(ctx)
	if pinned {
		b, err := f.branch(ctx, repo, branch)
		if err != nil {
			return "", fmt.Errorf("gitlab: reading branch %s: %w", branch, err)
		}
		if b.Commit.ID != expected {
			return "", fmt.Errorf("gitlab: branch %s is at %s, not %s: %w", branch, b.Commit.ID, expected, forge.ErrHeadMoved)
		}
		ref = expected
	}
	actions := make([]commitAction, 0, len(changes))
	for _, c := range changes {
		if c.Delete && !pinned {
			actions = append(actions, commitAction{Action: "delete", FilePath: c.Path})
			continue
		}
		st, err := f.fileState(ctx, repo, ref, c.Path)
		if err != nil {
			return "", fmt.Errorf("gitlab: looking up %s on %s: %w", c.Path, branch, err)
		}
		if c.Delete {
			actions = append(actions, commitAction{Action: "delete", FilePath: c.Path, LastCommitID: st.lastCommit})
			continue
		}
		action := commitAction{
			Action:   "create",
			FilePath: c.Path,
			Content:  base64.StdEncoding.EncodeToString(c.Content),
			Encoding: "base64",
		}
		if st.exists {
			action.Action = "update"
			if pinned {
				action.LastCommitID = st.lastCommit
			}
		}
		actions = append(actions, action)
		if want := fileMode(c) == "100755"; want != st.executable {
			actions = append(actions, commitAction{Action: "chmod", FilePath: c.Path, ExecuteFilemode: &want})
		}
	}

	var commit struct {
		ID string `json:"id"`
	}
	rq := request{
		method: http.MethodPost,
		path:   "/repository/commits",
		body:   map[string]any{"branch": branch, "commit_message": message, "actions": actions},
	}
	if err := f.projectCall(ctx, repo, rq, &commit); err != nil {
		var ae *apiError
		if pinned && errors.As(err, &ae) && ae.status == http.StatusBadRequest && strings.Contains(ae.message, "changed since") {
			// "You are attempting to update a file that has changed since
			// you started editing it."
			return "", fmt.Errorf("gitlab: committing to %s: %w: %w", branch, forge.ErrHeadMoved, err)
		}
		return "", fmt.Errorf("gitlab: committing to %s: %w", branch, err)
	}
	if commit.ID == "" {
		return "", errors.New("gitlab: the commit came back without an ID")
	}
	return commit.ID, nil
}

// OpenPR opens a merge request from req.Head into req.Base. A draft gets
// the "Draft: " title prefix, which is how GitLab marks one.
func (f *Forge) OpenPR(ctx context.Context, repo forge.Repo, req forge.PRRequest) (*forge.PullRequest, error) {
	title := req.Title
	if req.Draft && !draftRE.MatchString(title) {
		title = draftPrefix + title
	}
	var m apiMR
	rq := request{
		method: http.MethodPost,
		path:   "/merge_requests",
		body: map[string]string{
			"source_branch": req.Head, "target_branch": req.Base, "title": title, "description": req.Body,
		},
	}
	if err := f.projectCall(ctx, repo, rq, &m); err != nil {
		return nil, fmt.Errorf("gitlab: opening a merge request from %s: %w", req.Head, err)
	}
	return m.prIn(repo), nil
}

// UpdatePR changes a merge request's title and description. An empty title
// or body is left out, so that one stays as it is; with both empty nothing
// is sent. GitLab reads a draft from the title, so a new title keeps the
// merge request's draft state: it gets the "Draft: " prefix on a draft and
// loses any draft prefix on a merge request that is ready. That takes a read
// first; a new description alone is one request.
func (f *Forge) UpdatePR(ctx context.Context, repo forge.Repo, number int, title, body string) error {
	fields := map[string]string{}
	if body != "" {
		fields["description"] = body
	}
	if title != "" {
		bare := draftRE.ReplaceAllString(title, "")
		if strings.TrimSpace(bare) == "" {
			return fmt.Errorf("gitlab: the title %q has nothing but a draft prefix", title)
		}
		m, err := f.getMR(ctx, repo, number)
		if err != nil {
			return err
		}
		if m.draft() {
			bare = draftPrefix + bare
		}
		fields["title"] = bare
	}
	if len(fields) == 0 {
		return nil
	}
	rq := request{method: http.MethodPut, path: "/merge_requests/" + strconv.Itoa(number), body: fields}
	if err := f.projectCall(ctx, repo, rq, nil); err != nil {
		return fmt.Errorf("gitlab: updating !%d: %w", number, err)
	}
	return nil
}

// MergePR merges a merge request. method is merge (the default: whatever
// the project's merge method is) or squash. A draft is taken out of draft
// first, by removing the title prefix.
//
// GitLab checks mergeability in the background: a merge right after a push
// or after leaving draft can be refused until it has. The caller retries.
func (f *Forge) MergePR(ctx context.Context, repo forge.Repo, number int, method, headSHA string) error {
	body := map[string]any{}
	switch method {
	case "", "merge":
	case "squash":
		body["squash"] = true
	case "rebase":
		return errors.New("gitlab: merge method rebase is not supported: set the project's merge method to fast-forward and use merge")
	default:
		return fmt.Errorf("gitlab: merge method %q is not merge or squash", method)
	}
	m, err := f.getMR(ctx, repo, number)
	if err != nil {
		return err
	}
	if headSHA == "" {
		headSHA = m.SHA
	}
	if m.SHA != headSHA {
		return fmt.Errorf("gitlab: !%d is at %s, not at %s: %w", number, m.SHA, headSHA, forge.ErrHeadMoved)
	}
	mr := "/merge_requests/" + strconv.Itoa(number)
	if m.draft() {
		rq := request{method: http.MethodPut, path: mr, body: map[string]string{"title": draftRE.ReplaceAllString(m.Title, "")}}
		if err := f.projectCall(ctx, repo, rq, nil); err != nil {
			return fmt.Errorf("gitlab: marking !%d ready: %w", number, err)
		}
	}
	// The head SHA makes GitLab refuse when commits arrived after the
	// policy looked at the merge request.
	body["sha"] = headSHA
	if err := f.projectCall(ctx, repo, request{method: http.MethodPut, path: mr + "/merge", body: body}, nil); err != nil {
		return fmt.Errorf("gitlab: merging !%d: %w", number, err)
	}
	return nil
}
