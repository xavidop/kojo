package bitbucket

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// ErrNoIssues is returned by ListIssues: Bitbucket Cloud removed its issue
// tracker, from the web and from the API, in August 2026.
var ErrNoIssues = errors.New("bitbucket: Bitbucket Cloud has no issue tracker: Atlassian removed it in August 2026")

type apiLink struct {
	Href string `json:"href"`
}

type apiRepo struct {
	FullName   string `json:"full_name"`
	IsPrivate  bool   `json:"is_private"`
	MainBranch *struct {
		Name string `json:"name"`
	} `json:"mainbranch"`
	Links struct {
		HTML  apiLink `json:"html"`
		Clone []struct {
			Name string `json:"name"`
			Href string `json:"href"`
		} `json:"clone"`
	} `json:"links"`
}

func (r apiRepo) info() forge.RepoInfo {
	out := forge.RepoInfo{
		Repo:    forge.Repo{Forge: Name, Path: r.FullName},
		HTMLURL: r.Links.HTML.Href,
		Private: r.IsPrivate,
	}
	if r.MainBranch != nil {
		out.DefaultBranch = r.MainBranch.Name
	}
	for _, c := range r.Links.Clone {
		if c.Name != "https" {
			continue
		}
		// The API puts the caller's user name into the clone URL.
		if u, err := url.Parse(c.Href); err == nil {
			u.User = nil
			out.CloneURL = u.String()
		}
	}
	if out.CloneURL == "" && out.HTMLURL != "" {
		out.CloneURL = out.HTMLURL + ".git"
	}
	return out
}

// apiRef is a branch or a tag: its head commit, with that commit's parents.
type apiRef struct {
	Name   string `json:"name"`
	Target struct {
		Hash    string `json:"hash"`
		Parents []struct {
			Hash string `json:"hash"`
		} `json:"parents"`
	} `json:"target"`
}

type apiEndpoint struct {
	Branch struct {
		Name            string   `json:"name"`
		MergeStrategies []string `json:"merge_strategies"`
	} `json:"branch"`
	Commit *struct {
		Hash string `json:"hash"`
	} `json:"commit"`
	// Repository is the repository the branch is in; null for the source
	// of a fork that was deleted.
	Repository *struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

// repo is the endpoint's repository as workspace/name, "" when unknown.
func (e apiEndpoint) repo() string {
	if e.Repository == nil {
		return ""
	}
	return e.Repository.FullName
}

func (e apiEndpoint) hash() string {
	if e.Commit == nil {
		return ""
	}
	return e.Commit.Hash
}

type apiPR struct {
	ID          int    `json:"id"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Summary     struct {
		Raw string `json:"raw"`
	} `json:"summary"`
	State       string      `json:"state"` // OPEN, MERGED, DECLINED, SUPERSEDED
	Draft       bool        `json:"draft"`
	Author      apiAccount  `json:"author"`
	Source      apiEndpoint `json:"source"`
	Destination apiEndpoint `json:"destination"`
	MergeCommit *struct {
		Hash string `json:"hash"`
	} `json:"merge_commit"`
	Reviewers []apiAccount `json:"reviewers"`
	Links     struct {
		HTML apiLink `json:"html"`
	} `json:"links"`
	CreatedOn time.Time `json:"created_on"`
	UpdatedOn time.Time `json:"updated_on"`
}

func (p apiPR) body() string {
	if p.Description != "" {
		return p.Description
	}
	return p.Summary.Raw
}

// state is the forge's name for the pull request's state.
func (p apiPR) state() string {
	switch p.State {
	case "OPEN":
		return forge.PROpen
	case "MERGED":
		return forge.PRMerged
	}
	return forge.PRClosed // DECLINED, SUPERSEDED
}

// pr converts the pull request. Its commits are as Bitbucket abbreviates
// them; expand replaces them with full hashes.
func (p apiPR) pr() *forge.PullRequest {
	out := &forge.PullRequest{
		Number: p.ID, Title: p.Title, Body: p.body(), State: p.state(), Draft: p.Draft,
		Author: p.Author.login(), Head: p.Source.Branch.Name, HeadSHA: p.Source.hash(),
		Base: p.Destination.Branch.Name, BaseSHA: p.Destination.hash(),
		HTMLURL: p.Links.HTML.Href, CreatedAt: p.CreatedOn, UpdatedAt: p.UpdatedOn,
		HeadRepo: p.Source.repo(),
	}
	// An unknown source or destination repository counts as a fork: kōjō
	// never writes to it.
	out.Fork = out.HeadRepo == "" || p.Destination.repo() == "" ||
		!strings.EqualFold(out.HeadRepo, p.Destination.repo())
	if out.State == forge.PRMerged {
		// Bitbucket keeps no merge time: the last update is the merge
		// unless the pull request changed after it.
		out.Merged, out.MergedAt = true, p.UpdatedOn
		if p.MergeCommit != nil {
			out.MergeCommitSHA = p.MergeCommit.Hash
		}
	}
	return out
}

func (p apiPR) issue() forge.Issue {
	state := "open"
	if p.State != "OPEN" {
		state = "closed"
	}
	return forge.Issue{
		Number: p.ID, Title: p.Title, Body: p.body(), State: state, Author: p.Author.login(),
		HTMLURL: p.Links.HTML.Href, IsPR: true, CreatedAt: p.CreatedOn, UpdatedAt: p.UpdatedOn,
	}
}

type apiComment struct {
	ID      int64 `json:"id"`
	Content struct {
		Raw string `json:"raw"`
	} `json:"content"`
	User    apiAccount `json:"user"`
	Deleted bool       `json:"deleted"`
	// Pending is a comment of a review that is not published yet.
	Pending bool `json:"pending"`
	// Inline places a comment on a line of the diff: To is the line in the
	// new version, From the line in the old one.
	Inline *struct {
		Path string `json:"path"`
		From *int   `json:"from"`
		To   *int   `json:"to"`
	} `json:"inline"`
	Links struct {
		HTML apiLink `json:"html"`
	} `json:"links"`
	CreatedOn time.Time `json:"created_on"`
}

func (c apiComment) comment() forge.Comment {
	return forge.Comment{
		ID: strconv.FormatInt(c.ID, 10), Author: c.User.login(), Body: c.Content.Raw,
		HTMLURL: c.Links.HTML.Href, CreatedAt: c.CreatedOn,
	}
}

// line is the line an inline comment is on: in the new version, or in the
// old one for a comment on a removed line.
func (c apiComment) line() int {
	switch {
	case c.Inline == nil:
		return 0
	case c.Inline.To != nil:
		return *c.Inline.To
	case c.Inline.From != nil:
		return *c.Inline.From
	}
	return 0
}

// expand returns the full hash of an abbreviated one, which is how
// Bitbucket names the commits of a pull request. It costs one request per
// commit the adapter has not seen before. A commit the forge no longer has
// expands to "".
func (f *Forge) expand(ctx context.Context, repo forge.Repo, hash string) (string, error) {
	switch {
	case hash == "" || fullSHA.MatchString(hash):
		return hash, nil
	case !shortSHA.MatchString(hash):
		return "", fmt.Errorf("bitbucket: %q is not a commit hash", hash)
	}
	key := repo.Path + "@" + hash
	f.mu.Lock()
	full, ok := f.shas[key]
	f.mu.Unlock()
	if ok {
		return full, nil
	}
	var c struct {
		Hash string `json:"hash"`
	}
	err := f.repoCall(ctx, repo, request{method: http.MethodGet, path: "/commit/" + url.PathEscape(hash)}, &c)
	switch {
	case errors.Is(err, forge.ErrNotFound):
		return "", nil
	case err != nil:
		return "", err
	case !fullSHA.MatchString(c.Hash) || !strings.HasPrefix(c.Hash, hash):
		return "", fmt.Errorf("bitbucket: commit %s came back as %q", hash, c.Hash)
	}
	f.mu.Lock()
	if len(f.shas) >= maxSHAs {
		clear(f.shas)
	}
	f.shas[key] = c.Hash
	f.mu.Unlock()
	return c.Hash, nil
}

// expandPR replaces the abbreviated commits of a pull request with full
// hashes: the head always, the base and the merge commit when all is set.
func (f *Forge) expandPR(ctx context.Context, repo forge.Repo, pr *forge.PullRequest, all bool) error {
	fields := []*string{&pr.HeadSHA}
	if all {
		fields = append(fields, &pr.BaseSHA, &pr.MergeCommitSHA)
	}
	for _, field := range fields {
		full, err := f.expand(ctx, repo, *field)
		if err != nil {
			return err
		}
		*field = full
	}
	return nil
}

func (f *Forge) getRepo(ctx context.Context, repo forge.Repo) (*apiRepo, error) {
	var r apiRepo
	if err := f.repoCall(ctx, repo, request{method: http.MethodGet}, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// GetRepo describes a repository and the head of its main branch. HeadSHA
// is empty for a repository without commits.
func (f *Forge) GetRepo(ctx context.Context, repo forge.Repo) (*forge.RepoInfo, error) {
	r, err := f.getRepo(ctx, repo)
	if err != nil {
		return nil, err
	}
	info := r.info()
	if info.DefaultBranch == "" {
		return &info, nil
	}
	b, err := f.branch(ctx, repo, info.DefaultBranch)
	switch {
	case err == nil:
		info.HeadSHA = b.Target.Hash
	case !errors.Is(err, forge.ErrNotFound):
		return nil, err
	}
	return &info, nil
}

func (f *Forge) branch(ctx context.Context, repo forge.Repo, name string) (*apiRef, error) {
	var b apiRef
	if err := f.repoCall(ctx, repo, request{method: http.MethodGet, path: "/refs/branches/" + escapePath(name)}, &b); err != nil {
		return nil, err
	}
	return &b, nil
}

// resolve turns a ref (a branch, a tag or a commit; empty means the main
// branch) into a full commit hash. A ref that names nothing is
// forge.ErrNotFound.
func (f *Forge) resolve(ctx context.Context, repo forge.Repo, ref string) (string, error) {
	if fullSHA.MatchString(ref) {
		return ref, nil
	}
	if ref == "" {
		info, err := f.GetRepo(ctx, repo)
		if err != nil {
			return "", err
		}
		if info.HeadSHA == "" {
			return "", fmt.Errorf("bitbucket: %s has no commits: %w", repo.Path, forge.ErrNotFound)
		}
		return info.HeadSHA, nil
	}
	b, err := f.branch(ctx, repo, ref)
	if err == nil {
		return b.Target.Hash, nil
	}
	if !errors.Is(err, forge.ErrNotFound) {
		return "", err
	}
	var t apiRef
	err = f.repoCall(ctx, repo, request{method: http.MethodGet, path: "/refs/tags/" + escapePath(ref)}, &t)
	if err == nil {
		return t.Target.Hash, nil
	}
	if !errors.Is(err, forge.ErrNotFound) || !shortSHA.MatchString(ref) {
		return "", err
	}
	return f.expandOrMissing(ctx, repo, ref)
}

// expandOrMissing expands an abbreviated hash, and is forge.ErrNotFound
// for one that names no commit.
func (f *Forge) expandOrMissing(ctx context.Context, repo forge.Repo, ref string) (string, error) {
	full, err := f.expand(ctx, repo, ref)
	if err == nil && full == "" {
		err = fmt.Errorf("bitbucket: no branch, tag or commit %q in %s: %w", ref, repo.Path, forge.ErrNotFound)
	}
	return full, err
}

// ListRepos lists the repositories of the configured workspace that the
// token's account can see. HeadSHA is not filled.
func (f *Forge) ListRepos(ctx context.Context) ([]forge.RepoInfo, error) {
	rq := request{method: http.MethodGet, path: "/repositories/" + url.PathEscape(f.workspace)}
	repos, err := list[apiRepo](ctx, f, rq, 0)
	if err != nil {
		return nil, err
	}
	out := make([]forge.RepoInfo, 0, len(repos))
	for _, r := range repos {
		out = append(out, r.info())
	}
	return out, nil
}

// notAnIssue is the error for a number the caller says is an issue.
func notAnIssue(repo forge.Repo, number int) error {
	return fmt.Errorf("bitbucket: %s has no issue #%d: Bitbucket Cloud has no issue tracker: %w", repo.Path, number, forge.ErrNotFound)
}

// GetIssue reads the issue side of a pull request, with IsPR set: a
// number means a pull request, since Bitbucket Cloud has no issues. A
// number marked as an issue (forge.WithPullRequest) is forge.ErrNotFound.
func (f *Forge) GetIssue(ctx context.Context, repo forge.Repo, number int) (*forge.Issue, error) {
	if isPR, known := forge.IsPullRequest(ctx); known && !isPR {
		return nil, notAnIssue(repo, number)
	}
	p, err := f.getPR(ctx, repo, number)
	if err != nil {
		return nil, err
	}
	issue := p.issue()
	return &issue, nil
}

// ListIssues returns ErrNoIssues: Bitbucket Cloud has no issue tracker.
func (f *Forge) ListIssues(_ context.Context, _ forge.Repo, opts forge.ListIssuesOptions) ([]forge.Issue, error) {
	switch opts.State {
	case "", "open", "closed", "all":
	default:
		return nil, fmt.Errorf("bitbucket: issue state %q is not open, closed or all", opts.State)
	}
	return nil, ErrNoIssues
}

// prComments lists every comment of a pull request, oldest first, without
// deleted ones and comments of a review that is not published.
func (f *Forge) prComments(ctx context.Context, repo forge.Repo, number int) ([]apiComment, error) {
	rq := request{method: http.MethodGet, path: "/pullrequests/" + strconv.Itoa(number) + "/comments"}
	comments, err := repoListScan(ctx, f, repo, rq, 0, func(c apiComment) (bool, bool) {
		return !c.Deleted && !c.Pending, false
	})
	if err != nil {
		return nil, err
	}
	sort.SliceStable(comments, func(i, j int) bool {
		if !comments[i].CreatedOn.Equal(comments[j].CreatedOn) {
			return comments[i].CreatedOn.Before(comments[j].CreatedOn)
		}
		return comments[i].ID < comments[j].ID
	})
	return comments, nil
}

// ListComments lists the comments on a pull request's conversation, oldest
// first. Comments on lines of the diff are ListReviewComments'.
func (f *Forge) ListComments(ctx context.Context, repo forge.Repo, number int) ([]forge.Comment, error) {
	if isPR, known := forge.IsPullRequest(ctx); known && !isPR {
		return nil, notAnIssue(repo, number)
	}
	comments, err := f.prComments(ctx, repo, number)
	if err != nil {
		return nil, err
	}
	out := make([]forge.Comment, 0, len(comments))
	for _, c := range comments {
		if c.Inline == nil {
			out = append(out, c.comment())
		}
	}
	return out, nil
}

func (f *Forge) getPR(ctx context.Context, repo forge.Repo, number int) (*apiPR, error) {
	var p apiPR
	if err := f.repoCall(ctx, repo, request{method: http.MethodGet, path: "/pullrequests/" + strconv.Itoa(number)}, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

// LabelAddedBy is always "": Bitbucket Cloud's pull requests have no labels,
// so there only the author's own mention commits to their branch. It makes
// no request.
func (f *Forge) LabelAddedBy(context.Context, forge.Repo, int, string) (string, error) {
	return "", nil
}

// GetPR reads a pull request, with the full hashes of its commits.
func (f *Forge) GetPR(ctx context.Context, repo forge.Repo, number int) (*forge.PullRequest, error) {
	p, err := f.getPR(ctx, repo, number)
	if err != nil {
		return nil, err
	}
	pr := p.pr()
	if err := f.expandPR(ctx, repo, pr, true); err != nil {
		return nil, err
	}
	return pr, nil
}

// ListPullRequests lists pull requests, the most recently updated first.
// Bitbucket filters by state and by update time itself (sort=-updated_on,
// q=updated_on>=…); closed is DECLINED and SUPERSEDED. HeadSHA is expanded
// to a full hash for each pull request; BaseSHA and MergeCommitSHA only
// with opts.WithBaseSHA, since each costs a request.
func (f *Forge) ListPullRequests(ctx context.Context, repo forge.Repo, opts forge.ListPullRequestsOptions) ([]forge.PullRequest, error) {
	state := opts.State
	q := url.Values{"sort": {"-updated_on"}}
	switch state {
	case "", forge.PROpen:
		state = forge.PROpen
		q["state"] = []string{"OPEN"}
	case forge.PRClosed:
		q["state"] = []string{"DECLINED", "SUPERSEDED"}
	case forge.PRMerged:
		q["state"] = []string{"MERGED"}
	case forge.PRAll:
		q["state"] = []string{"OPEN", "MERGED", "DECLINED", "SUPERSEDED"}
	default:
		return nil, fmt.Errorf("bitbucket: pull request state %q is not open, closed, merged or all", opts.State)
	}
	if !opts.Since.IsZero() {
		// Whole seconds, rounded down: the list is filtered exactly below.
		q.Set("q", "updated_on >= "+opts.Since.UTC().Truncate(time.Second).Format("2006-01-02T15:04:05-07:00"))
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	// One updated while the pages are read can show up twice.
	seen := map[int]bool{}
	rq := request{method: http.MethodGet, path: "/pullrequests", query: q}
	prs, err := repoListScan(ctx, f, repo, rq, limit, func(p apiPR) (bool, bool) {
		if p.UpdatedOn.Before(opts.Since) {
			return false, true
		}
		keep := !seen[p.ID] && (state == forge.PRAll || p.state() == state)
		seen[p.ID] = true
		return keep, false
	})
	if err != nil {
		return nil, err
	}
	out := make([]forge.PullRequest, 0, len(prs))
	for _, p := range prs {
		pr := p.pr()
		if err := f.expandPR(ctx, repo, pr, opts.WithBaseSHA); err != nil {
			return nil, err
		}
		if !opts.WithBaseSHA {
			pr.BaseSHA, pr.MergeCommitSHA = "", ""
		}
		out = append(out, *pr)
	}
	return out, nil
}

// GetPRDiff returns the unified diff of a pull request. The endpoint
// answers with a redirect to the diff of the commits it compares.
func (f *Forge) GetPRDiff(ctx context.Context, repo forge.Repo, number int) (string, error) {
	if isPR, known := forge.IsPullRequest(ctx); known && !isPR {
		return "", notAnIssue(repo, number)
	}
	rq := request{method: http.MethodGet, path: "/pullrequests/" + strconv.Itoa(number) + "/diff", raw: true}
	resp, err := f.repoSend(ctx, repo, rq)
	if err != nil {
		return "", err
	}
	return string(resp.body), nil
}

// treeEntry is one entry of a directory listing.
type treeEntry struct {
	Type       string   `json:"type"` // commit_file, commit_directory
	Path       string   `json:"path"`
	Attributes []string `json:"attributes"`
}

// isListing reports whether an answer of GET /src is a directory listing
// rather than a file's contents. A file comes as an attachment; a listing
// is a page of commit_file and commit_directory entries.
func isListing(resp *response) bool {
	if strings.HasPrefix(strings.ToLower(resp.header.Get("Content-Disposition")), "attachment") {
		return false
	}
	var p page[treeEntry]
	if json.Unmarshal(resp.body, &p) != nil {
		return false
	}
	for _, e := range p.Values {
		if e.Type != "commit_file" && e.Type != "commit_directory" {
			return false
		}
	}
	return p.Values != nil
}

// GetFile reads one file at ref (a branch, tag or commit; empty means the
// main branch). A branch or tag is resolved to its commit first: a ref in
// the path of /src may not hold a slash.
func (f *Forge) GetFile(ctx context.Context, repo forge.Repo, ref, filePath string) ([]byte, error) {
	filePath = strings.Trim(filePath, "/")
	if filePath == "" {
		return nil, fmt.Errorf("bitbucket: no file path: %w", forge.ErrNotFound)
	}
	sha, err := f.resolve(ctx, repo, ref)
	if err != nil {
		return nil, err
	}
	rq := request{method: http.MethodGet, path: "/src/" + sha + "/" + escapePath(filePath), raw: true}
	resp, err := f.repoSend(ctx, repo, rq)
	if err != nil {
		return nil, err
	}
	if isListing(resp) {
		return nil, fmt.Errorf("bitbucket: %s is a directory, not a file: %w", filePath, forge.ErrNotFound)
	}
	return resp.body, nil
}

// listDepth is how deep one directory listing reaches (max_depth). A
// deeper one can time out, which Bitbucket answers with 555.
const listDepth = 8

// maxDirRequests bounds the requests of one ListFiles.
const maxDirRequests = 500

// ListFiles lists the files under dir at ref, recursively and sorted, as
// paths relative to the repository root. Submodules are left out. A ref
// that does not exist is forge.ErrNotFound; a dir that does not exist is
// an empty list.
//
// Each listing reaches listDepth directories down; a directory at that
// depth is listed in turn. A listing that times out (555) is asked again
// one level at a time.
func (f *Forge) ListFiles(ctx context.Context, repo forge.Repo, ref, dir string) ([]string, error) {
	dir = strings.Trim(path.Clean("/"+dir), "/")
	sha, err := f.resolve(ctx, repo, ref)
	if err != nil {
		return nil, err
	}
	var files []string
	queue := []string{dir}
	requests := 0
	for len(queue) > 0 {
		d := queue[0]
		queue = queue[1:]
		depth := listDepth
		for {
			p := "/src/" + sha + "/"
			if d != "" {
				p += escapePath(d) + "/"
			}
			rq := request{method: http.MethodGet, path: p, query: url.Values{"max_depth": {strconv.Itoa(depth)}, "pagelen": {"100"}}}
			entries, err := repoList[treeEntry](ctx, f, repo, rq, 0)
			requests++
			switch {
			case errors.Is(err, forge.ErrNotFound) && d == dir:
				return []string{}, nil
			case statusOf(err) == 555 && depth > 1:
				depth = 1
				continue
			case err != nil:
				return nil, err
			}
			base := 0
			if d != "" {
				base = strings.Count(d, "/") + 1
			}
			for _, e := range entries {
				switch {
				case e.Type == "commit_file" && !slices.Contains(e.Attributes, "subrepository"):
					files = append(files, e.Path)
				case e.Type == "commit_directory" && strings.Count(strings.Trim(e.Path, "/"), "/")+1-base == depth:
					// Its contents are below this listing's reach.
					queue = append(queue, strings.Trim(e.Path, "/"))
				}
			}
			break
		}
		if requests >= maxDirRequests && len(queue) > 0 {
			f.log.WarnContext(ctx, "bitbucket: file list cut short", "repo", repo.Path, "requests", requests)
			break
		}
	}
	slices.Sort(files)
	return slices.Compact(files), nil
}

// Permission returns a user's effective access to a repository: the
// highest it has, directly or through a group. user is an Atlassian
// account ID, or a UUID in braces. Anyone else has PermissionNone. The
// forge has no triage or maintain level.
//
// Bitbucket only answers this for a repository administrator, so the bot
// has to be one; otherwise the error is forge.ErrUnauthorized.
func (f *Forge) Permission(ctx context.Context, repo forge.Repo, user string) (forge.Permission, error) {
	if user == "" {
		return forge.PermissionNone, nil
	}
	ws, slug, ok := strings.Cut(repo.Path, "/")
	if !ok || ws == "" || slug == "" || strings.Contains(slug, "/") {
		return forge.PermissionNone, fmt.Errorf("bitbucket: repository %q is not workspace/repository", repo.Path)
	}
	field := "user.account_id"
	if strings.HasPrefix(user, "{") {
		field = "user.uuid"
	}
	rq := request{
		method: http.MethodGet,
		path:   "/workspaces/" + url.PathEscape(ws) + "/permissions/repositories/" + url.PathEscape(slug),
		query:  url.Values{"q": {field + " = " + bbqlString(user)}},
	}
	type entry struct {
		Permission string     `json:"permission"`
		User       apiAccount `json:"user"`
	}
	entries, err := list[entry](ctx, f, rq, 0)
	if err != nil {
		return forge.PermissionNone, err
	}
	who := apiAccount{AccountID: user}
	if field == "user.uuid" {
		who = apiAccount{UUID: user}
	}
	best := forge.PermissionNone
	for _, e := range entries {
		// Only an entry that names the account counts, whatever the
		// forge's filter did.
		if !e.User.same(who) {
			continue
		}
		p := forge.PermissionNone
		switch e.Permission {
		case "admin":
			p = forge.PermissionAdmin
		case "write":
			p = forge.PermissionWrite
		case "read":
			p = forge.PermissionRead
		}
		if p.AtLeast(best) {
			best = p
		}
	}
	return best, nil
}

// apiRestriction is a branch restriction: a branch permission or a merge
// check.
type apiRestriction struct {
	Kind            string `json:"kind"`
	BranchMatchKind string `json:"branch_match_kind"` // glob (default), branching_model
	BranchType      string `json:"branch_type"`
	Pattern         string `json:"pattern"`
	Value           *int   `json:"value"`
}

// branchingModel is the repository's effective branching model: which
// branch is the development and the production one, and the prefixes of
// the other branch types.
type branchingModel struct {
	Development *struct {
		Name string `json:"name"`
	} `json:"development"`
	Production *struct {
		Name string `json:"name"`
	} `json:"production"`
	BranchTypes []struct {
		Kind   string `json:"kind"`
		Prefix string `json:"prefix"`
	} `json:"branch_types"`
}

// typeOf is the branch type of name in the model, or "".
func (m *branchingModel) typeOf(name string) string {
	switch {
	case m.Development != nil && m.Development.Name == name:
		return "development"
	case m.Production != nil && m.Production.Name == name:
		return "production"
	}
	for _, t := range m.BranchTypes {
		if t.Prefix != "" && strings.HasPrefix(name, t.Prefix) {
			return t.Kind
		}
	}
	return ""
}

// BranchProtection describes the restrictions that apply to a branch, by
// name, glob pattern or branch type. Protected is set when any applies: a
// branch permission (write, merge, history rewrite, deletion) or a merge
// check. RequiredReviews and RequiredChecks are filled only where merge
// checks are enforced (enforce_merge_checks, a Premium feature); elsewhere
// Bitbucket warns about an unmet check and still merges. Bitbucket counts
// passing builds rather than naming them, so RequiredChecks is one entry
// that says how many.
//
// Reading branch restrictions needs the admin:repository:bitbucket scope
// and an account that administers the repository.
func (f *Forge) BranchProtection(ctx context.Context, repo forge.Repo, name string) (*forge.Protection, error) {
	restrictions, err := repoList[apiRestriction](ctx, f, repo, request{method: http.MethodGet, path: "/branch-restrictions"}, 0)
	if err != nil {
		return nil, err
	}
	var model *branchingModel
	var applying []apiRestriction
	for _, r := range restrictions {
		if r.BranchMatchKind == "branching_model" {
			if model == nil {
				model = &branchingModel{}
				if err := f.repoCall(ctx, repo, request{method: http.MethodGet, path: "/effective-branching-model"}, model); err != nil {
					return nil, err
				}
			}
			if r.BranchType == "" || model.typeOf(name) != r.BranchType {
				continue
			}
		} else if !globMatch(r.Pattern, name) {
			continue
		}
		applying = append(applying, r)
	}
	prot := &forge.Protection{Protected: len(applying) > 0}
	if !slices.ContainsFunc(applying, func(r apiRestriction) bool { return r.Kind == "enforce_merge_checks" }) {
		return prot, nil
	}
	builds := 0
	for _, r := range applying {
		if r.Value == nil {
			continue
		}
		switch r.Kind {
		case "require_approvals_to_merge", "require_default_reviewer_approvals_to_merge":
			prot.RequiredReviews = max(prot.RequiredReviews, *r.Value)
		case "require_passing_builds_to_merge":
			builds = max(builds, *r.Value)
		}
	}
	if builds > 0 {
		noun := "builds"
		if builds == 1 {
			noun = "build"
		}
		prot.RequiredChecks = []string{fmt.Sprintf("%d passing %s", builds, noun)}
	}
	return prot, nil
}

// apiStatus is a commit status (a build status): Bitbucket Pipelines and
// other CI tools report their results as one.
type apiStatus struct {
	Key         string `json:"key"`
	Name        string `json:"name"`
	State       string `json:"state"` // SUCCESSFUL, FAILED, INPROGRESS, STOPPED
	Description string `json:"description"`
	URL         string `json:"url"`
}

func (s apiStatus) checkState() forge.ChecksState {
	switch s.State {
	case "SUCCESSFUL":
		return forge.ChecksSuccess
	case "FAILED", "STOPPED":
		return forge.ChecksFailure
	}
	return forge.ChecksPending
}

func (f *Forge) statuses(ctx context.Context, repo forge.Repo, sha string) ([]apiStatus, error) {
	if !shortSHA.MatchString(sha) {
		return nil, fmt.Errorf("bitbucket: %q is not a commit hash", sha)
	}
	rq := request{method: http.MethodGet, path: "/commit/" + sha + "/statuses"}
	return repoList[apiStatus](ctx, f, repo, rq, 0)
}

// ChecksStatus combines the commit statuses of a commit, those of
// Bitbucket Pipelines included: any failed or stopped one is a failure,
// then any in progress is pending; with none it is ChecksNone.
func (f *Forge) ChecksStatus(ctx context.Context, repo forge.Repo, sha string) (forge.ChecksState, error) {
	list, err := f.statuses(ctx, repo, sha)
	if err != nil {
		return "", err
	}
	if len(list) == 0 {
		return forge.ChecksNone, nil
	}
	var pending bool
	for _, s := range list {
		switch s.checkState() {
		case forge.ChecksFailure:
			return forge.ChecksFailure, nil
		case forge.ChecksPending:
			pending = true
		}
	}
	if pending {
		return forge.ChecksPending, nil
	}
	return forge.ChecksSuccess, nil
}
