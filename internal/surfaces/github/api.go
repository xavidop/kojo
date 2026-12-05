package github

import (
	"bytes"
	"context"
	"encoding/base64"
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

// apiPR is a pull request as GET /pulls/{n} and the list GET /pulls return
// it. The list has no "merged": merged_at is what says it.
type apiPR struct {
	NodeID   string     `json:"node_id"`
	Number   int        `json:"number"`
	Title    string     `json:"title"`
	Body     string     `json:"body"`
	State    string     `json:"state"`
	Draft    bool       `json:"draft"`
	Merged   bool       `json:"merged"`
	MergedAt *time.Time `json:"merged_at"`
	// MergeCommitSHA is the test merge commit while the pull request is
	// open, and what the merge put on the base branch once it is merged.
	MergeCommitSHA string  `json:"merge_commit_sha"`
	User           apiUser `json:"user"`
	Head           struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
		// Repo is null when the head was a fork that has been deleted.
		Repo *apiPRRepo `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref  string     `json:"ref"`
		SHA  string     `json:"sha"`
		Repo *apiPRRepo `json:"repo"`
	} `json:"base"`
	HTMLURL   string    `json:"html_url"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// apiPRRepo is the repository of a pull request's head or base.
type apiPRRepo struct {
	FullName string `json:"full_name"`
}

func (p apiPR) pr() *forge.PullRequest {
	out := &forge.PullRequest{
		Number: p.Number, Title: p.Title, Body: p.Body, State: p.State, Draft: p.Draft,
		Author: p.User.Login, Head: p.Head.Ref, HeadSHA: p.Head.SHA, Base: p.Base.Ref, BaseSHA: p.Base.SHA,
		HTMLURL: p.HTMLURL, CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt,
	}
	if p.Head.Repo != nil {
		out.HeadRepo = p.Head.Repo.FullName
	}
	// An unknown head or base repository counts as a fork: kōjō never
	// writes to it.
	out.Fork = p.Head.Repo == nil || p.Base.Repo == nil || out.HeadRepo == "" ||
		!strings.EqualFold(p.Head.Repo.FullName, p.Base.Repo.FullName)
	if p.Merged || p.MergedAt != nil {
		out.State, out.Merged, out.MergeCommitSHA = forge.PRMerged, true, p.MergeCommitSHA
		if p.MergedAt != nil {
			out.MergedAt = *p.MergedAt
		}
	}
	return out
}

// GetRepo describes a repository and the head of its default branch.
// HeadSHA is empty for a repository without commits.
func (f *Forge) GetRepo(ctx context.Context, repo forge.Repo) (*forge.RepoInfo, error) {
	var r apiRepo
	if err := f.repoCall(ctx, repo, request{method: http.MethodGet}, &r); err != nil {
		return nil, err
	}
	info := r.info()
	if r.DefaultBranch == "" {
		return &info, nil
	}
	sha, err := f.branchSHA(ctx, repo, r.DefaultBranch)
	var ae *apiError
	switch {
	case err == nil:
		info.HeadSHA = sha
	case errors.As(err, &ae) && (ae.status == http.StatusNotFound || ae.status == http.StatusConflict):
		// An empty repository has a default branch name and no ref.
	default:
		return nil, err
	}
	return &info, nil
}

// branchSHA returns the commit a branch points at.
func (f *Forge) branchSHA(ctx context.Context, repo forge.Repo, branch string) (string, error) {
	var ref struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	rq := request{method: http.MethodGet, path: "/git/ref/heads/" + escapePath(branch)}
	if err := f.repoCall(ctx, repo, rq, &ref); err != nil {
		return "", err
	}
	return ref.Object.SHA, nil
}

// apiInstallation is one entry of GET /app/installations.
type apiInstallation struct {
	ID      int64 `json:"id"`
	Account struct {
		Login string `json:"login"`
	} `json:"account"`
	Permissions map[string]string `json:"permissions"`
	SuspendedAt *time.Time        `json:"suspended_at"`
}

func (f *Forge) installations(ctx context.Context) ([]apiInstallation, error) {
	auth, err := f.appAuth()
	if err != nil {
		return nil, err
	}
	rq := request{method: http.MethodGet, path: "/app/installations", auth: auth}
	return paginate(ctx, f, rq, 0, array[apiInstallation])
}

// ListRepos lists the repositories of every installation of the App that
// is not suspended. HeadSHA is not filled.
func (f *Forge) ListRepos(ctx context.Context) ([]forge.RepoInfo, error) {
	installs, err := f.installations(ctx)
	if err != nil {
		return nil, err
	}
	var out []forge.RepoInfo
	for _, inst := range installs {
		if inst.SuspendedAt != nil {
			continue
		}
		token, err := f.installationToken(ctx, inst.ID)
		if err != nil {
			return nil, err
		}
		rq := request{method: http.MethodGet, path: "/installation/repositories", auth: "Bearer " + token}
		repos, err := paginate(ctx, f, rq, 0, func(body []byte) ([]apiRepo, error) {
			var page struct {
				Repositories []apiRepo `json:"repositories"`
			}
			err := json.Unmarshal(body, &page)
			return page.Repositories, err
		})
		if err != nil {
			return nil, err
		}
		f.mu.Lock()
		for _, r := range repos {
			f.repoInst[strings.ToLower(r.FullName)] = inst.ID
		}
		f.mu.Unlock()
		for _, r := range repos {
			out = append(out, r.info())
		}
	}
	return out, nil
}

// GetIssue reads an issue. A pull request number returns its issue side,
// with IsPR set.
func (f *Forge) GetIssue(ctx context.Context, repo forge.Repo, number int) (*forge.Issue, error) {
	var i apiIssue
	rq := request{method: http.MethodGet, path: "/issues/" + strconv.Itoa(number)}
	if err := f.repoCall(ctx, repo, rq, &i); err != nil {
		return nil, err
	}
	issue := i.issue()
	return &issue, nil
}

// ListIssues lists issues, newest first, without pull requests.
func (f *Forge) ListIssues(ctx context.Context, repo forge.Repo, opts forge.ListIssuesOptions) ([]forge.Issue, error) {
	q := url.Values{}
	switch opts.State {
	case "", "open":
		q.Set("state", "open")
	case "closed", "all":
		q.Set("state", opts.State)
	default:
		return nil, fmt.Errorf("github: issue state %q is not open, closed or all", opts.State)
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
	rq := request{method: http.MethodGet, path: "/issues", query: q}
	return repoList(ctx, f, repo, rq, limit, func(body []byte) ([]forge.Issue, error) {
		page, err := array[apiIssue](body)
		if err != nil {
			return nil, err
		}
		issues := make([]forge.Issue, 0, len(page))
		for _, i := range page {
			if !present(i.PullRequest) {
				issues = append(issues, i.issue())
			}
		}
		return issues, nil
	})
}

// ListComments lists the comments of an issue or pull request, oldest
// first. Review comments on a diff are not included.
func (f *Forge) ListComments(ctx context.Context, repo forge.Repo, number int) ([]forge.Comment, error) {
	rq := request{method: http.MethodGet, path: "/issues/" + strconv.Itoa(number) + "/comments"}
	return repoList(ctx, f, repo, rq, 0, func(body []byte) ([]forge.Comment, error) {
		page, err := array[apiComment](body)
		if err != nil {
			return nil, err
		}
		comments := make([]forge.Comment, 0, len(page))
		for _, c := range page {
			comments = append(comments, c.comment())
		}
		return comments, nil
	})
}

// maxLabelPages bounds the timeline LabelAddedBy reads.
const maxLabelPages = 10

// LabelAddedBy is the login of whoever added label (compared without case)
// to an issue or pull request, as its timeline says: the latest labeled
// event not followed by an unlabeled one, "" when there is none. A timeline
// longer than maxLabelPages pages answers "" with a warning: the latest
// event may be past what was read, so no label adder counts.
func (f *Forge) LabelAddedBy(ctx context.Context, repo forge.Repo, number int, label string) (string, error) {
	type event struct {
		Event string  `json:"event"`
		Actor apiUser `json:"actor"`
		Label struct {
			Name string `json:"name"`
		} `json:"label"`
	}
	rq := request{method: http.MethodGet, path: "/issues/" + strconv.Itoa(number) + "/timeline"}
	limit := maxLabelPages*pageSize + 1
	events, err := repoList(ctx, f, repo, rq, limit, func(body []byte) ([]event, error) {
		return array[event](body)
	})
	if err != nil {
		return "", err
	}
	if len(events) >= limit {
		f.log.WarnContext(ctx, "github: timeline too long to tell who added a label; no label adder counts",
			"repo", repo.String(), "number", number, "pages", maxLabelPages)
		return "", nil
	}
	by := ""
	for _, ev := range events {
		if !strings.EqualFold(ev.Label.Name, label) {
			continue
		}
		switch ev.Event {
		case "labeled":
			by = ev.Actor.Login
		case "unlabeled":
			by = ""
		}
	}
	return by, nil
}

func (f *Forge) getPR(ctx context.Context, repo forge.Repo, number int) (*apiPR, error) {
	var p apiPR
	rq := request{method: http.MethodGet, path: "/pulls/" + strconv.Itoa(number)}
	if err := f.repoCall(ctx, repo, rq, &p); err != nil {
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

// ListPullRequests lists pull requests, the most recently updated first.
// GitHub's list knows neither a merged state nor a since filter: closed and
// merged are both its "closed", told apart by merged_at, and the pages stop
// at the first pull request updated before opts.Since.
func (f *Forge) ListPullRequests(ctx context.Context, repo forge.Repo, opts forge.ListPullRequestsOptions) ([]forge.PullRequest, error) {
	state := opts.State
	q := url.Values{"sort": {"updated"}, "direction": {"desc"}}
	switch state {
	case "", forge.PROpen:
		state = forge.PROpen
		q.Set("state", "open")
	case forge.PRClosed, forge.PRMerged:
		q.Set("state", "closed")
	case forge.PRAll:
		q.Set("state", "all")
	default:
		return nil, fmt.Errorf("github: pull request state %q is not open, closed, merged or all", opts.State)
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	// A pull request updated while the pages are read moves to the first
	// page and pushes another one onto the next: it is listed once.
	seen := map[int]bool{}
	rq := request{method: http.MethodGet, path: "/pulls", query: q}
	return repoList(ctx, f, repo, rq, limit, func(body []byte) ([]forge.PullRequest, error) {
		page, err := array[apiPR](body)
		if err != nil {
			return nil, err
		}
		prs := make([]forge.PullRequest, 0, len(page))
		for _, p := range page {
			if p.UpdatedAt.Before(opts.Since) {
				return prs, errLastPage
			}
			pr := p.pr()
			if seen[pr.Number] || (state != forge.PRAll && pr.State != state) {
				continue
			}
			seen[pr.Number] = true
			prs = append(prs, *pr)
		}
		return prs, nil
	})
}

// GetPRDiff returns the unified diff of a pull request.
func (f *Forge) GetPRDiff(ctx context.Context, repo forge.Repo, number int) (string, error) {
	rq := request{method: http.MethodGet, path: "/pulls/" + strconv.Itoa(number), accept: acceptDiff}
	resp, err := f.repoSend(ctx, repo, rq)
	if err != nil {
		return "", err
	}
	return string(resp.body), nil
}

// GetFile reads one file at ref (a branch, tag or commit; empty means the
// default branch). A directory, a submodule or a missing path is
// forge.ErrNotFound.
func (f *Forge) GetFile(ctx context.Context, repo forge.Repo, ref, filePath string) ([]byte, error) {
	filePath = strings.Trim(filePath, "/")
	if filePath == "" {
		return nil, fmt.Errorf("github: no file path: %w", forge.ErrNotFound)
	}
	q := url.Values{}
	if ref != "" {
		q.Set("ref", ref)
	}
	rq := request{method: http.MethodGet, path: "/contents/" + escapePath(filePath), query: q}
	resp, err := f.repoSend(ctx, repo, rq)
	if err != nil {
		return nil, err
	}
	if bytes.HasPrefix(bytes.TrimSpace(resp.body), []byte("[")) {
		return nil, fmt.Errorf("github: %s is a directory: %w", filePath, forge.ErrNotFound)
	}
	var c apiBlob
	if err := decode(rq, resp.body, &c); err != nil {
		return nil, err
	}
	if c.Type != "file" {
		return nil, fmt.Errorf("github: %s is a %s, not a file: %w", filePath, c.Type, forge.ErrNotFound)
	}
	if c.Encoding != "base64" || (c.Content == "" && c.Size > 0) {
		// The contents API leaves out files over 1 MB; the blob has them.
		rq = request{method: http.MethodGet, path: "/git/blobs/" + url.PathEscape(c.SHA)}
		c = apiBlob{}
		if err := f.repoCall(ctx, repo, rq, &c); err != nil {
			return nil, err
		}
		if c.Encoding != "base64" {
			return nil, fmt.Errorf("github: blob of %s has encoding %q", filePath, c.Encoding)
		}
	}
	data, err := base64.StdEncoding.DecodeString(c.Content)
	if err != nil {
		return nil, fmt.Errorf("github: decoding %s: %w", filePath, err)
	}
	return data, nil
}

// apiBlob is a file of the contents API or a blob of the Git Data API.
type apiBlob struct {
	Type     string `json:"type"`
	Encoding string `json:"encoding"`
	Content  string `json:"content"`
	SHA      string `json:"sha"`
	Size     int64  `json:"size"`
}

type apiTree struct {
	SHA  string `json:"sha"`
	Tree []struct {
		Path string `json:"path"`
		Type string `json:"type"` // blob, tree, commit
		SHA  string `json:"sha"`
	} `json:"tree"`
	Truncated bool `json:"truncated"`
}

func (f *Forge) tree(ctx context.Context, repo forge.Repo, sha string, recursive bool) (*apiTree, error) {
	rq := request{method: http.MethodGet, path: "/git/trees/" + url.PathEscape(sha)}
	if recursive {
		rq.query = url.Values{"recursive": {"1"}}
	}
	var t apiTree
	if err := f.repoCall(ctx, repo, rq, &t); err != nil {
		return nil, err
	}
	return &t, nil
}

var fullSHA = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// resolveCommit turns a branch, tag or abbreviated SHA into a commit SHA.
// An empty ref is the head of the default branch.
func (f *Forge) resolveCommit(ctx context.Context, repo forge.Repo, ref string) (string, error) {
	if fullSHA.MatchString(ref) {
		return ref, nil
	}
	if ref == "" {
		ref = "HEAD"
	}
	rq := request{method: http.MethodGet, path: "/commits/" + escapePath(ref), accept: acceptSHA}
	resp, err := f.repoSend(ctx, repo, rq)
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.status == http.StatusUnprocessableEntity {
			return "", fmt.Errorf("github: no commit for ref %q: %w", ref, forge.ErrNotFound)
		}
		return "", err
	}
	sha := strings.TrimSpace(string(resp.body))
	if !fullSHA.MatchString(sha) {
		return "", fmt.Errorf("github: ref %q resolved to %q, which is not a commit SHA", ref, clip(sha, 80))
	}
	return sha, nil
}

// ListFiles lists the files under dir at ref, recursively and sorted, as
// paths relative to the repository root. Submodules are left out. A ref that
// does not exist is forge.ErrNotFound; a dir that does not exist is an empty
// list.
func (f *Forge) ListFiles(ctx context.Context, repo forge.Repo, ref, dir string) ([]string, error) {
	dir = strings.Trim(path.Clean("/"+dir), "/")
	commit, err := f.resolveCommit(ctx, repo, ref)
	if err != nil {
		return nil, err
	}
	whole, err := f.tree(ctx, repo, commit, true)
	if err != nil {
		return nil, err
	}
	var files []string
	if !whole.Truncated {
		for _, e := range whole.Tree {
			if e.Type == "blob" && (dir == "" || strings.HasPrefix(e.Path, dir+"/")) {
				files = append(files, e.Path)
			}
		}
		slices.Sort(files)
		return files, nil
	}

	// The repository is too large for one answer: find dir's own tree and
	// list from there.
	sha := commit
	if dir != "" {
		for seg := range strings.SplitSeq(dir, "/") {
			level, err := f.tree(ctx, repo, sha, false)
			if err != nil {
				return nil, err
			}
			sha = ""
			for _, e := range level.Tree {
				if e.Path == seg && e.Type == "tree" {
					sha = e.SHA
				}
			}
			if sha == "" {
				return nil, nil
			}
		}
	}
	if files, err = f.walkTree(ctx, repo, sha, dir); err != nil {
		return nil, err
	}
	slices.Sort(files)
	return files, nil
}

// walkTree lists the blobs below a tree, level by level where the recursive
// listing is truncated.
func (f *Forge) walkTree(ctx context.Context, repo forge.Repo, sha, prefix string) ([]string, error) {
	t, err := f.tree(ctx, repo, sha, true)
	if err != nil {
		return nil, err
	}
	var files []string
	if !t.Truncated {
		for _, e := range t.Tree {
			if e.Type == "blob" {
				files = append(files, path.Join(prefix, e.Path))
			}
		}
		return files, nil
	}
	if t, err = f.tree(ctx, repo, sha, false); err != nil {
		return nil, err
	}
	if t.Truncated {
		f.log.WarnContext(ctx, "github: directory listing truncated by GitHub", "repo", repo.Path, "dir", prefix)
	}
	for _, e := range t.Tree {
		switch e.Type {
		case "blob":
			files = append(files, path.Join(prefix, e.Path))
		case "tree":
			sub, err := f.walkTree(ctx, repo, e.SHA, path.Join(prefix, e.Path))
			if err != nil {
				return nil, err
			}
			files = append(files, sub...)
		}
	}
	return files, nil
}

// Permission returns a user's role on a repository. A user GitHub does not
// know, or one without access, has PermissionNone. On a public repository
// everyone has at least PermissionRead.
func (f *Forge) Permission(ctx context.Context, repo forge.Repo, user string) (forge.Permission, error) {
	if user == "" {
		return forge.PermissionNone, nil
	}
	var out struct {
		Permission string `json:"permission"`
		RoleName   string `json:"role_name"`
	}
	rq := request{method: http.MethodGet, path: "/collaborators/" + url.PathEscape(user) + "/permission"}
	if err := f.repoCall(ctx, repo, rq, &out); err != nil {
		if errors.Is(err, forge.ErrNotFound) {
			return forge.PermissionNone, nil
		}
		return forge.PermissionNone, err
	}
	// role_name is finer (triage, maintain) but can be a custom role;
	// permission is always one of admin, write, read, none.
	if p, ok := permissionOf(out.RoleName); ok {
		return p, nil
	}
	p, _ := permissionOf(out.Permission)
	return p, nil
}

func permissionOf(role string) (forge.Permission, bool) {
	switch strings.ToLower(role) {
	case "admin":
		return forge.PermissionAdmin, true
	case "maintain":
		return forge.PermissionMaintain, true
	case "write", "push":
		return forge.PermissionWrite, true
	case "triage":
		return forge.PermissionTriage, true
	case "read", "pull":
		return forge.PermissionRead, true
	case "none":
		return forge.PermissionNone, true
	}
	return forge.PermissionNone, false
}

// BranchProtection merges the two ways GitHub protects a branch: rulesets
// and classic branch protection. Protected is true when either applies.
// Reading classic protection needs the administration:read permission.
func (f *Forge) BranchProtection(ctx context.Context, repo forge.Repo, branch string) (*forge.Protection, error) {
	prot := &forge.Protection{}

	rq := request{method: http.MethodGet, path: "/rules/branches/" + escapePath(branch)}
	rules, err := repoList(ctx, f, repo, rq, 0, array[apiRule])
	if err != nil && !errors.Is(err, forge.ErrNotFound) {
		// 404: an Enterprise Server without rulesets.
		return nil, err
	}
	for _, r := range rules {
		prot.Protected = true
		switch r.Type {
		case "pull_request":
			prot.RequiredReviews = max(prot.RequiredReviews, r.Parameters.RequiredApprovingReviewCount)
		case "required_status_checks":
			for _, c := range r.Parameters.RequiredStatusChecks {
				prot.RequiredChecks = append(prot.RequiredChecks, c.Context)
			}
		}
	}

	var classic struct {
		RequiredStatusChecks *struct {
			Contexts []string `json:"contexts"`
			Checks   []struct {
				Context string `json:"context"`
			} `json:"checks"`
		} `json:"required_status_checks"`
		RequiredPullRequestReviews *struct {
			RequiredApprovingReviewCount int `json:"required_approving_review_count"`
		} `json:"required_pull_request_reviews"`
	}
	rq = request{method: http.MethodGet, path: "/branches/" + escapePath(branch) + "/protection"}
	err = f.repoCall(ctx, repo, rq, &classic)
	var ae *apiError
	switch {
	case err == nil:
		prot.Protected = true
		if c := classic.RequiredStatusChecks; c != nil {
			prot.RequiredChecks = append(prot.RequiredChecks, c.Contexts...)
			for _, check := range c.Checks {
				prot.RequiredChecks = append(prot.RequiredChecks, check.Context)
			}
		}
		if r := classic.RequiredPullRequestReviews; r != nil {
			prot.RequiredReviews = max(prot.RequiredReviews, r.RequiredApprovingReviewCount)
		}
	case errors.As(err, &ae) && ae.status == http.StatusNotFound && strings.Contains(strings.ToLower(ae.message), "not protected"):
		// No classic protection on this branch.
	case errors.Is(err, forge.ErrUnauthorized) && prot.Protected:
		// Without administration:read the rulesets are all we can see, and
		// they already protect the branch.
		f.log.WarnContext(ctx, "github: cannot read classic branch protection", "repo", repo.Path, "branch", branch, "err", err)
	default:
		return nil, err
	}

	slices.Sort(prot.RequiredChecks)
	prot.RequiredChecks = slices.Compact(prot.RequiredChecks)
	return prot, nil
}

// apiRule is one active rule of GET /rules/branches/{branch}.
type apiRule struct {
	Type       string `json:"type"`
	Parameters struct {
		RequiredApprovingReviewCount int `json:"required_approving_review_count"`
		RequiredStatusChecks         []struct {
			Context string `json:"context"`
		} `json:"required_status_checks"`
	} `json:"parameters"`
}

// ChecksStatus combines the check runs of a commit with its commit
// statuses: failure if anything failed, else pending if anything is still
// running, else success, and none when the commit has neither.
func (f *Forge) ChecksStatus(ctx context.Context, repo forge.Repo, sha string) (forge.ChecksState, error) {
	type checkRun struct {
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
	}
	base := "/commits/" + url.PathEscape(sha)
	runs, err := repoList(ctx, f, repo, request{method: http.MethodGet, path: base + "/check-runs"}, 0,
		func(body []byte) ([]checkRun, error) {
			var page struct {
				CheckRuns []checkRun `json:"check_runs"`
			}
			err := json.Unmarshal(body, &page)
			return page.CheckRuns, err
		})
	if err != nil {
		return "", err
	}
	var failed, pending, passed bool
	for _, r := range runs {
		switch {
		case r.Status != "completed":
			pending = true
		case r.Conclusion == "success" || r.Conclusion == "neutral" || r.Conclusion == "skipped":
			passed = true
		default:
			failed = true
		}
	}

	var combined struct {
		State      string `json:"state"`
		TotalCount int    `json:"total_count"`
	}
	err = f.repoCall(ctx, repo, request{method: http.MethodGet, path: base + "/status"}, &combined)
	switch {
	case err == nil:
		if combined.TotalCount > 0 {
			switch combined.State {
			case "success":
				passed = true
			case "pending":
				pending = true
			default:
				failed = true
			}
		}
	case errors.Is(err, forge.ErrUnauthorized):
		// An App created before kōjō asked for statuses:read. Check runs
		// still tell most of the story; Check reports the gap.
		f.log.WarnContext(ctx, "github: cannot read commit statuses", "repo", repo.Path, "err", err)
	default:
		return "", err
	}

	switch {
	case failed:
		return forge.ChecksFailure, nil
	case pending:
		return forge.ChecksPending, nil
	case passed:
		return forge.ChecksSuccess, nil
	}
	return forge.ChecksNone, nil
}
