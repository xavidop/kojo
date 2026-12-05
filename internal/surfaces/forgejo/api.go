package forgejo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/surfaces/forge"
)

type apiUser struct {
	Login string `json:"login"`
}

type apiRepo struct {
	FullName      string `json:"full_name"`
	DefaultBranch string `json:"default_branch"`
	CloneURL      string `json:"clone_url"`
	HTMLURL       string `json:"html_url"`
	Private       bool   `json:"private"`
	Empty         bool   `json:"empty"`
}

func (r apiRepo) info() forge.RepoInfo {
	return forge.RepoInfo{
		Repo:          forge.Repo{Forge: Name, Path: r.FullName},
		DefaultBranch: r.DefaultBranch,
		CloneURL:      r.CloneURL,
		HTMLURL:       r.HTMLURL,
		Private:       r.Private,
	}
}

type apiIssue struct {
	Number int     `json:"number"`
	Title  string  `json:"title"`
	Body   string  `json:"body"`
	State  string  `json:"state"`
	User   apiUser `json:"user"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
	HTMLURL     string          `json:"html_url"`
	PullRequest json.RawMessage `json:"pull_request"`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
}

func (i apiIssue) issue() forge.Issue {
	out := forge.Issue{
		Number: i.Number, Title: i.Title, Body: i.Body, State: i.State,
		Author: i.User.Login, HTMLURL: i.HTMLURL, IsPR: present(i.PullRequest),
		CreatedAt: i.CreatedAt, UpdatedAt: i.UpdatedAt,
	}
	for _, l := range i.Labels {
		out.Labels = append(out.Labels, l.Name)
	}
	return out
}

type apiComment struct {
	ID        int64     `json:"id"`
	Body      string    `json:"body"`
	User      apiUser   `json:"user"`
	HTMLURL   string    `json:"html_url"`
	CreatedAt time.Time `json:"created_at"`
}

func (c apiComment) comment() forge.Comment {
	return forge.Comment{
		ID: strconv.FormatInt(c.ID, 10), Author: c.User.Login, Body: c.Body,
		HTMLURL: c.HTMLURL, CreatedAt: c.CreatedAt,
	}
}

type apiPR struct {
	Number   int        `json:"number"`
	Title    string     `json:"title"`
	Body     string     `json:"body"`
	State    string     `json:"state"`
	Draft    bool       `json:"draft"`
	Merged   bool       `json:"merged"`
	MergedAt *time.Time `json:"merged_at"`
	// MergeCommitSHA is null until the pull request is merged.
	MergeCommitSHA string `json:"merge_commit_sha"`
	// MergeBase is the merge base the forge last computed. Base.SHA is not
	// read: it is the base branch's head at the time of the call.
	MergeBase string  `json:"merge_base"`
	User      apiUser `json:"user"`
	Head      struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
		// Repo is null when the head was a fork that has been deleted.
		Repo *apiPRRepo `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref  string     `json:"ref"`
		Repo *apiPRRepo `json:"repo"`
	} `json:"base"`
	HTMLURL   string    `json:"html_url"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// draft reports whether the pull request is a work in progress. Servers
// before Gitea 1.21 have no draft field: the title prefix says it.
func (p apiPR) draft() bool { return p.Draft || wipRE.MatchString(p.Title) }

// apiPRRepo is the repository of a pull request's head or base.
type apiPRRepo struct {
	FullName string `json:"full_name"`
}

func (p apiPR) pr() *forge.PullRequest {
	out := &forge.PullRequest{
		Number: p.Number, Title: p.Title, Body: p.Body, State: p.State, Draft: p.draft(),
		Author: p.User.Login, Head: p.Head.Ref, HeadSHA: p.Head.SHA, Base: p.Base.Ref, BaseSHA: p.MergeBase,
		HTMLURL: p.HTMLURL, CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt,
	}
	if p.Head.Repo != nil {
		out.HeadRepo = p.Head.Repo.FullName
	}
	// An unknown head or base repository counts as a fork: kōjō never
	// writes to it.
	out.Fork = p.Head.Repo == nil || p.Base.Repo == nil || out.HeadRepo == "" ||
		!strings.EqualFold(p.Head.Repo.FullName, p.Base.Repo.FullName)
	if p.Merged {
		out.State, out.Merged, out.MergeCommitSHA = forge.PRMerged, true, p.MergeCommitSHA
		if p.MergedAt != nil {
			out.MergedAt = *p.MergedAt
		}
	}
	return out
}

func (f *Forge) getRepo(ctx context.Context, repo forge.Repo) (*apiRepo, error) {
	var r apiRepo
	if err := f.repoCall(ctx, repo, request{method: http.MethodGet}, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// GetRepo describes a repository and the head of its default branch.
// HeadSHA is empty for a repository without commits.
func (f *Forge) GetRepo(ctx context.Context, repo forge.Repo) (*forge.RepoInfo, error) {
	r, err := f.getRepo(ctx, repo)
	if err != nil {
		return nil, err
	}
	info := r.info()
	if r.DefaultBranch == "" || r.Empty {
		return &info, nil
	}
	b, err := f.branch(ctx, repo, r.DefaultBranch)
	switch {
	case err == nil:
		info.HeadSHA = b.Commit.ID
	case !errors.Is(err, forge.ErrNotFound):
		return nil, err
	}
	return &info, nil
}

// apiBranch is a branch with the protection that applies to it.
type apiBranch struct {
	Name   string `json:"name"`
	Commit struct {
		ID string `json:"id"`
	} `json:"commit"`
	Protected           bool     `json:"protected"`
	RequiredApprovals   int      `json:"required_approvals"`
	EnableStatusCheck   bool     `json:"enable_status_check"`
	StatusCheckContexts []string `json:"status_check_contexts"`
}

func (f *Forge) branch(ctx context.Context, repo forge.Repo, name string) (*apiBranch, error) {
	var b apiBranch
	rq := request{method: http.MethodGet, path: "/branches/" + escapePath(name)}
	if err := f.repoCall(ctx, repo, rq, &b); err != nil {
		return nil, err
	}
	return &b, nil
}

// ListRepos lists the repositories the token's user owns or was given
// access to. HeadSHA is not filled.
func (f *Forge) ListRepos(ctx context.Context) ([]forge.RepoInfo, error) {
	repos, err := list[apiRepo](ctx, f, request{method: http.MethodGet, path: "/user/repos"}, 0)
	if err != nil {
		return nil, err
	}
	out := make([]forge.RepoInfo, 0, len(repos))
	for _, r := range repos {
		out = append(out, r.info())
	}
	return out, nil
}

// GetIssue reads an issue. A pull request number returns its issue side,
// with IsPR set.
func (f *Forge) GetIssue(ctx context.Context, repo forge.Repo, number int) (*forge.Issue, error) {
	var i apiIssue
	if err := f.repoCall(ctx, repo, request{method: http.MethodGet, path: "/issues/" + strconv.Itoa(number)}, &i); err != nil {
		return nil, err
	}
	issue := i.issue()
	return &issue, nil
}

// ListIssues lists issues, newest first, without pull requests.
func (f *Forge) ListIssues(ctx context.Context, repo forge.Repo, opts forge.ListIssuesOptions) ([]forge.Issue, error) {
	q := url.Values{"type": {"issues"}}
	switch opts.State {
	case "", "open":
		q.Set("state", "open")
	case "closed", "all":
		q.Set("state", opts.State)
	default:
		return nil, fmt.Errorf("forgejo: issue state %q is not open, closed or all", opts.State)
	}
	if len(opts.Labels) > 0 {
		q.Set("labels", strings.Join(opts.Labels, ","))
	}
	if !opts.Since.IsZero() {
		q.Set("since", opts.Since.UTC().Format(time.RFC3339))
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	// "type" keeps pull requests out; a server that does not know it sends
	// them, so they are dropped here as well.
	rq := request{method: http.MethodGet, path: "/issues", query: q}
	issues, err := repoListWhere(ctx, f, repo, rq, limit, func(i apiIssue) bool { return !present(i.PullRequest) })
	if err != nil {
		return nil, err
	}
	out := make([]forge.Issue, 0, len(issues))
	for _, i := range issues {
		out = append(out, i.issue())
	}
	return out, nil
}

// ListComments lists the comments of an issue or pull request, oldest
// first. The forge returns them in one answer.
// maxLabelPages bounds the timeline LabelAddedBy reads.
const maxLabelPages = 10

// LabelAddedBy is the login of whoever added label (compared without case)
// to an issue or pull request, as its timeline says: the latest entry of
// type "label" whose body is "1" (an addition; a removal has an empty body)
// not followed by a removal, "" when there is none. This is how Forgejo and
// Gitea record a label change (CommentTypeLabel). A timeline longer than
// maxLabelPages pages answers "" with a warning: the latest entry may be past
// what was read, so no label adder counts.
func (f *Forge) LabelAddedBy(ctx context.Context, repo forge.Repo, number int, label string) (string, error) {
	type entry struct {
		Type  string  `json:"type"`
		Body  string  `json:"body"`
		User  apiUser `json:"user"`
		Label *struct {
			Name string `json:"name"`
		} `json:"label"`
	}
	base, err := repoPath(repo)
	if err != nil {
		return "", err
	}
	limit := maxLabelPages*pageSize + 1
	rq := request{method: http.MethodGet, path: base + "/issues/" + strconv.Itoa(number) + "/timeline"}
	entries, err := list[entry](ctx, f, rq, limit)
	if err != nil {
		return "", err
	}
	if len(entries) >= limit {
		f.log.WarnContext(ctx, "forgejo: timeline too long to tell who added a label; no label adder counts",
			"repo", repo.String(), "number", number, "pages", maxLabelPages)
		return "", nil
	}
	by := ""
	for _, e := range entries {
		if e.Type != "label" || e.Label == nil || !strings.EqualFold(e.Label.Name, label) {
			continue
		}
		by = ""
		if e.Body == "1" {
			by = e.User.Login
		}
	}
	return by, nil
}

func (f *Forge) ListComments(ctx context.Context, repo forge.Repo, number int) ([]forge.Comment, error) {
	var comments []apiComment
	rq := request{method: http.MethodGet, path: "/issues/" + strconv.Itoa(number) + "/comments"}
	if err := f.repoCall(ctx, repo, rq, &comments); err != nil {
		return nil, err
	}
	out := make([]forge.Comment, 0, len(comments))
	for _, c := range comments {
		out = append(out, c.comment())
	}
	return out, nil
}

func (f *Forge) getPR(ctx context.Context, repo forge.Repo, number int) (*apiPR, error) {
	var p apiPR
	if err := f.repoCall(ctx, repo, request{method: http.MethodGet, path: "/pulls/" + strconv.Itoa(number)}, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

// GetPR reads a pull request.
func (f *Forge) GetPR(ctx context.Context, repo forge.Repo, number int) (*forge.PullRequest, error) {
	p, err := f.getPR(ctx, repo, number)
	if err != nil {
		return nil, err
	}
	return p.pr(), nil
}

// ListPullRequests lists pull requests, the most recently updated first
// (sort=recentupdate). The forge's list knows neither a merged state nor a
// since filter: closed and merged are its "closed", told apart by "merged",
// and the pages stop at the first pull request updated before opts.Since.
func (f *Forge) ListPullRequests(ctx context.Context, repo forge.Repo, opts forge.ListPullRequestsOptions) ([]forge.PullRequest, error) {
	state := opts.State
	q := url.Values{"sort": {"recentupdate"}}
	switch state {
	case "", forge.PROpen:
		state = forge.PROpen
		q.Set("state", "open")
	case forge.PRClosed, forge.PRMerged:
		q.Set("state", "closed")
	case forge.PRAll:
		q.Set("state", "all")
	default:
		return nil, fmt.Errorf("forgejo: pull request state %q is not open, closed, merged or all", opts.State)
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	// A pull request the forge fails to read is null in its list. One
	// updated while the pages are read can show up twice.
	seen := map[int]bool{}
	rq := request{method: http.MethodGet, path: "/pulls", query: q}
	prs, err := repoListScan(ctx, f, repo, rq, limit, func(p *apiPR) (bool, bool) {
		if p == nil {
			return false, false
		}
		if p.UpdatedAt.Before(opts.Since) {
			return false, true
		}
		keep := !seen[p.Number] && (state == forge.PRAll || p.pr().State == state)
		seen[p.Number] = true
		return keep, false
	})
	if err != nil {
		return nil, err
	}
	out := make([]forge.PullRequest, 0, len(prs))
	for _, p := range prs {
		out = append(out, *p.pr())
	}
	return out, nil
}

// GetPRDiff returns the unified diff of a pull request.
func (f *Forge) GetPRDiff(ctx context.Context, repo forge.Repo, number int) (string, error) {
	rq := request{method: http.MethodGet, path: "/pulls/" + strconv.Itoa(number) + ".diff", raw: true}
	resp, err := f.repoSend(ctx, repo, rq)
	if err != nil {
		return "", err
	}
	return string(resp.body), nil
}

// GetFile reads one file at ref (a branch, tag or commit; empty means the
// default branch).
func (f *Forge) GetFile(ctx context.Context, repo forge.Repo, ref, filePath string) ([]byte, error) {
	filePath = strings.Trim(filePath, "/")
	if filePath == "" {
		return nil, fmt.Errorf("forgejo: no file path: %w", forge.ErrNotFound)
	}
	rq := request{method: http.MethodGet, path: "/raw/" + escapePath(filePath), raw: true}
	if ref != "" {
		rq.query = url.Values{"ref": {ref}}
	}
	resp, err := f.repoSend(ctx, repo, rq)
	if err != nil {
		return nil, err
	}
	return resp.body, nil
}

var fullSHA = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// treePageSize is how many entries one page of a tree is asked to carry.
const treePageSize = 1000

// ListFiles lists the files under dir at ref, recursively and sorted, as
// paths relative to the repository root. Submodules are left out. A ref that
// does not exist is forge.ErrNotFound; a dir that does not exist is an empty
// list.
func (f *Forge) ListFiles(ctx context.Context, repo forge.Repo, ref, dir string) ([]string, error) {
	dir = strings.Trim(path.Clean("/"+dir), "/")
	if ref == "" {
		r, err := f.getRepo(ctx, repo)
		if err != nil {
			return nil, err
		}
		ref = r.DefaultBranch
	}
	// The tree endpoint takes one path segment: a branch is resolved to its
	// commit first, since its name may contain slashes.
	sha := ref
	if !fullSHA.MatchString(ref) {
		b, err := f.branch(ctx, repo, ref)
		switch {
		case err == nil:
			sha = b.Commit.ID
		case !errors.Is(err, forge.ErrNotFound):
			return nil, err
		}
	}

	type tree struct {
		Tree []struct {
			Path string `json:"path"`
			Type string `json:"type"` // blob, tree, commit
		} `json:"tree"`
		Truncated bool `json:"truncated"`
	}
	var files []string
	for page := 1; ; page++ {
		var t tree
		rq := request{
			method: http.MethodGet,
			path:   "/git/trees/" + url.PathEscape(sha),
			query:  url.Values{"recursive": {"true"}, "per_page": {strconv.Itoa(treePageSize)}, "page": {strconv.Itoa(page)}},
		}
		if err := f.repoCall(ctx, repo, rq, &t); err != nil {
			return nil, err
		}
		for _, e := range t.Tree {
			if e.Type == "blob" && (dir == "" || strings.HasPrefix(e.Path, dir+"/")) {
				files = append(files, e.Path)
			}
		}
		if !t.Truncated || len(t.Tree) == 0 {
			break
		}
		if page == maxPages {
			f.log.WarnContext(ctx, "forgejo: tree cut short", "repo", repo.Path, "pages", maxPages)
			break
		}
	}
	slices.Sort(files)
	return slices.Compact(files), nil
}

// Permission returns a user's access to a repository. A user the forge does
// not know has PermissionNone. The forge has no triage or maintain level.
//
// The forge only answers this for a repository administrator, so the bot
// has to be one; otherwise the error is forge.ErrUnauthorized.
func (f *Forge) Permission(ctx context.Context, repo forge.Repo, user string) (forge.Permission, error) {
	if user == "" {
		return forge.PermissionNone, nil
	}
	var out struct {
		Permission string `json:"permission"`
	}
	rq := request{method: http.MethodGet, path: "/collaborators/" + url.PathEscape(user) + "/permission"}
	if err := f.repoCall(ctx, repo, rq, &out); err != nil {
		if errors.Is(err, forge.ErrNotFound) {
			return forge.PermissionNone, nil
		}
		return forge.PermissionNone, err
	}
	switch out.Permission {
	case "owner", "admin":
		return forge.PermissionAdmin, nil
	case "write":
		return forge.PermissionWrite, nil
	case "read":
		return forge.PermissionRead, nil
	}
	return forge.PermissionNone, nil
}

// BranchProtection describes the protection rule that applies to a branch,
// glob rules included. A branch that does not exist is not protected.
func (f *Forge) BranchProtection(ctx context.Context, repo forge.Repo, name string) (*forge.Protection, error) {
	b, err := f.branch(ctx, repo, name)
	if errors.Is(err, forge.ErrNotFound) {
		// The answer is the same for a missing branch and a missing
		// repository; only the first means "not protected".
		if _, err := f.getRepo(ctx, repo); err != nil {
			return nil, err
		}
		return &forge.Protection{}, nil
	}
	if err != nil {
		return nil, err
	}
	prot := &forge.Protection{Protected: b.Protected}
	if b.Protected {
		prot.RequiredReviews = b.RequiredApprovals
		if b.EnableStatusCheck {
			prot.RequiredChecks = b.StatusCheckContexts
		}
	}
	return prot, nil
}

// ChecksStatus is the combined commit status of a commit, which includes
// the jobs of Forgejo and Gitea Actions. A warning counts as success.
func (f *Forge) ChecksStatus(ctx context.Context, repo forge.Repo, sha string) (forge.ChecksState, error) {
	var combined struct {
		State      string            `json:"state"`
		TotalCount int               `json:"total_count"`
		Statuses   []json.RawMessage `json:"statuses"`
	}
	rq := request{method: http.MethodGet, path: "/commits/" + url.PathEscape(sha) + "/status"}
	if err := f.repoCall(ctx, repo, rq, &combined); err != nil {
		return "", err
	}
	if combined.TotalCount == 0 && len(combined.Statuses) == 0 {
		return forge.ChecksNone, nil
	}
	switch combined.State {
	case "success", "warning":
		return forge.ChecksSuccess, nil
	case "failure", "error":
		return forge.ChecksFailure, nil
	case "":
		return forge.ChecksNone, nil
	}
	return forge.ChecksPending, nil
}
