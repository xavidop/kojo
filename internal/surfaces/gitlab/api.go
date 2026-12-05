package gitlab

import (
	"cmp"
	"context"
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
	Username string `json:"username"`
}

type apiProject struct {
	PathWithNamespace string `json:"path_with_namespace"`
	DefaultBranch     string `json:"default_branch"`
	HTTPURLToRepo     string `json:"http_url_to_repo"`
	WebURL            string `json:"web_url"`
	Visibility        string `json:"visibility"`
	// OnlyMergeGreen is the "pipelines must succeed" merge check.
	OnlyMergeGreen bool `json:"only_allow_merge_if_pipeline_succeeds"`
}

func (p apiProject) info() forge.RepoInfo {
	return forge.RepoInfo{
		Repo:          forge.Repo{Forge: Name, Path: p.PathWithNamespace},
		DefaultBranch: p.DefaultBranch,
		CloneURL:      p.HTTPURLToRepo,
		HTMLURL:       p.WebURL,
		// "internal" is visible to every signed-in user, not to the world.
		Private: p.Visibility != "public",
	}
}

type apiIssue struct {
	IID         int       `json:"iid"`
	Title       string    `json:"title"`
	Description string    `json:"description"`
	State       string    `json:"state"`
	Author      apiUser   `json:"author"`
	Labels      []string  `json:"labels"`
	WebURL      string    `json:"web_url"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

func (i apiIssue) issue() forge.Issue {
	return forge.Issue{
		Number: i.IID, Title: i.Title, Body: i.Description, State: stateOf(i.State),
		Author: i.Author.Username, Labels: i.Labels, HTMLURL: i.WebURL,
		CreatedAt: i.CreatedAt, UpdatedAt: i.UpdatedAt,
	}
}

type apiMR struct {
	IID            int      `json:"iid"`
	Title          string   `json:"title"`
	Description    string   `json:"description"`
	State          string   `json:"state"`
	Draft          bool     `json:"draft"`
	WorkInProgress bool     `json:"work_in_progress"`
	Author         apiUser  `json:"author"`
	Labels         []string `json:"labels"`
	SourceBranch   string   `json:"source_branch"`
	TargetBranch   string   `json:"target_branch"`
	// SourceProjectID is the project the source branch is in: another one
	// for a fork, 0 (null) when that project was deleted.
	SourceProjectID int64     `json:"source_project_id"`
	TargetProjectID int64     `json:"target_project_id"`
	SHA             string    `json:"sha"`
	WebURL          string    `json:"web_url"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
	// MergeCommitSHA and SquashCommitSHA are null until the merge request
	// is merged; a fast-forward without squashing sets neither.
	MergeCommitSHA  string     `json:"merge_commit_sha"`
	SquashCommitSHA string     `json:"squash_commit_sha"`
	MergedAt        *time.Time `json:"merged_at"`
	// DiffRefs is only in the answer for one merge request, not in lists.
	DiffRefs *struct {
		BaseSHA string `json:"base_sha"`
	} `json:"diff_refs"`
}

func (m apiMR) draft() bool { return m.Draft || m.WorkInProgress }

// prIn is the merge request of repo as kōjō sees it. GitLab names the
// source and target projects by ID, not path, so HeadRepo is repo's path
// when they are the same project, and empty for a fork (or a deleted source
// project), which counts as a fork.
func (m apiMR) prIn(repo forge.Repo) *forge.PullRequest {
	out := &forge.PullRequest{
		Number: m.IID, Title: m.Title, Body: m.Description, State: stateOf(m.State), Draft: m.draft(),
		Author: m.Author.Username, Head: m.SourceBranch, HeadSHA: m.SHA, Base: m.TargetBranch,
		HTMLURL: m.WebURL, CreatedAt: m.CreatedAt, UpdatedAt: m.UpdatedAt,
	}
	out.Fork = m.SourceProjectID == 0 || m.SourceProjectID != m.TargetProjectID
	if !out.Fork {
		out.HeadRepo = repo.Path
	}
	if m.DiffRefs != nil {
		out.BaseSHA = m.DiffRefs.BaseSHA
	}
	if out.State == forge.PRMerged {
		// GitLab's own order for the commit a merge left on the target
		// branch (MergeRequest#merged_commit_sha).
		out.Merged, out.MergeCommitSHA = true, cmp.Or(m.MergeCommitSHA, m.SquashCommitSHA, m.SHA)
		if m.MergedAt != nil {
			out.MergedAt = *m.MergedAt
		}
	}
	return out
}

// issue is the issue side of a merge request.
func (m apiMR) issue() forge.Issue {
	state := stateOf(m.State)
	if state == "merged" {
		state = "closed"
	}
	return forge.Issue{
		Number: m.IID, Title: m.Title, Body: m.Description, State: state,
		Author: m.Author.Username, Labels: m.Labels, HTMLURL: m.WebURL, IsPR: true,
		CreatedAt: m.CreatedAt, UpdatedAt: m.UpdatedAt,
	}
}

// stateOf maps GitLab's states onto open, closed and merged. "locked" is a
// merge request in the middle of being merged.
func stateOf(state string) string {
	switch state {
	case "opened", "locked":
		return "open"
	}
	return state
}

type apiNote struct {
	ID        int64     `json:"id"`
	Body      string    `json:"body"`
	Author    apiUser   `json:"author"`
	System    bool      `json:"system"`
	CreatedAt time.Time `json:"created_at"`
}

func (n apiNote) comment(threadURL string) forge.Comment {
	id := strconv.FormatInt(n.ID, 10)
	c := forge.Comment{ID: id, Author: n.Author.Username, Body: n.Body, CreatedAt: n.CreatedAt}
	if threadURL != "" {
		c.HTMLURL = threadURL + "#note_" + id
	}
	return c
}

// GetRepo describes a project and the head of its default branch. HeadSHA
// is empty for a project without commits.
func (f *Forge) GetRepo(ctx context.Context, repo forge.Repo) (*forge.RepoInfo, error) {
	var p apiProject
	if err := f.projectCall(ctx, repo, request{method: http.MethodGet}, &p); err != nil {
		return nil, err
	}
	info := p.info()
	if p.DefaultBranch == "" {
		return &info, nil
	}
	b, err := f.branch(ctx, repo, p.DefaultBranch)
	switch {
	case err == nil:
		info.HeadSHA = b.Commit.ID
	case !errors.Is(err, forge.ErrNotFound):
		return nil, err
	}
	return &info, nil
}

type apiBranch struct {
	Name      string `json:"name"`
	Protected bool   `json:"protected"`
	Commit    struct {
		ID string `json:"id"`
	} `json:"commit"`
}

func (f *Forge) branch(ctx context.Context, repo forge.Repo, name string) (*apiBranch, error) {
	var b apiBranch
	rq := request{method: http.MethodGet, path: "/repository/branches/" + url.PathEscape(name)}
	if err := f.projectCall(ctx, repo, rq, &b); err != nil {
		return nil, err
	}
	return &b, nil
}

// ListRepos lists the projects the token's user is a member of, archived
// ones left out. For a project access token that is its one project; for a
// group access token, the projects of the group. HeadSHA is not filled.
func (f *Forge) ListRepos(ctx context.Context) ([]forge.RepoInfo, error) {
	rq := request{
		method: http.MethodGet,
		path:   "/projects",
		query:  url.Values{"membership": {"true"}, "archived": {"false"}, "order_by": {"id"}, "sort": {"asc"}},
	}
	projects, err := list[apiProject](ctx, f, rq, 0)
	if err != nil {
		return nil, err
	}
	out := make([]forge.RepoInfo, 0, len(projects))
	for _, p := range projects {
		out = append(out, p.info())
	}
	return out, nil
}

// ErrAmbiguousNumber is returned by GetIssue, ListComments and Comment when
// a project has both an issue and a merge request with the number and the
// context does not say which is meant (see forge.WithPullRequest).
var ErrAmbiguousNumber = errors.New("gitlab: the number is both an issue and a merge request")

// thread is an issue or a merge request: what a number resolved to.
type thread struct {
	// kind is the API collection: issues or merge_requests.
	kind  string
	issue forge.Issue
}

func (t *thread) path(number int) string {
	return "/" + t.kind + "/" + strconv.Itoa(number)
}

func (f *Forge) getIssue(ctx context.Context, repo forge.Repo, number int) (*thread, error) {
	var i apiIssue
	if err := f.projectCall(ctx, repo, request{method: http.MethodGet, path: "/issues/" + strconv.Itoa(number)}, &i); err != nil {
		return nil, err
	}
	return &thread{kind: "issues", issue: i.issue()}, nil
}

func (f *Forge) getMR(ctx context.Context, repo forge.Repo, number int) (*apiMR, error) {
	var m apiMR
	if err := f.projectCall(ctx, repo, request{method: http.MethodGet, path: "/merge_requests/" + strconv.Itoa(number)}, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

func (f *Forge) getMRThread(ctx context.Context, repo forge.Repo, number int) (*thread, error) {
	m, err := f.getMR(ctx, repo, number)
	if err != nil {
		return nil, err
	}
	return &thread{kind: "merge_requests", issue: m.issue()}, nil
}

// resolve finds what number names. With the mark of forge.WithPullRequest
// in the context it is one request; without, it asks for both and refuses to
// guess when both exist.
func (f *Forge) resolve(ctx context.Context, repo forge.Repo, number int) (*thread, error) {
	if isPR, known := forge.IsPullRequest(ctx); known {
		if isPR {
			return f.getMRThread(ctx, repo, number)
		}
		return f.getIssue(ctx, repo, number)
	}
	issue, issueErr := f.getIssue(ctx, repo, number)
	if issueErr != nil && !errors.Is(issueErr, forge.ErrNotFound) {
		return nil, issueErr
	}
	mr, mrErr := f.getMRThread(ctx, repo, number)
	if mrErr != nil && !errors.Is(mrErr, forge.ErrNotFound) {
		return nil, mrErr
	}
	switch {
	case issueErr == nil && mrErr == nil:
		return nil, fmt.Errorf("%w: %s has issue #%d and merge request !%d", ErrAmbiguousNumber, repo.Path, number, number)
	case issueErr == nil:
		return issue, nil
	case mrErr == nil:
		return mr, nil
	}
	return nil, issueErr
}

// GetIssue reads an issue, or the issue side of a merge request with IsPR
// set. forge.WithPullRequest says which one a number means.
func (f *Forge) GetIssue(ctx context.Context, repo forge.Repo, number int) (*forge.Issue, error) {
	t, err := f.resolve(ctx, repo, number)
	if err != nil {
		return nil, err
	}
	return &t.issue, nil
}

// ListIssues lists issues, newest first. Merge requests are never part of
// the list.
func (f *Forge) ListIssues(ctx context.Context, repo forge.Repo, opts forge.ListIssuesOptions) ([]forge.Issue, error) {
	q := url.Values{"order_by": {"created_at"}, "sort": {"desc"}}
	switch opts.State {
	case "", "open":
		q.Set("state", "opened")
	case "closed", "all":
		q.Set("state", opts.State)
	default:
		return nil, fmt.Errorf("gitlab: issue state %q is not open, closed or all", opts.State)
	}
	if len(opts.Labels) > 0 {
		q.Set("labels", strings.Join(opts.Labels, ","))
	}
	if !opts.Since.IsZero() {
		q.Set("updated_after", opts.Since.UTC().Format(time.RFC3339))
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	issues, err := projectList[apiIssue](ctx, f, repo, request{method: http.MethodGet, path: "/issues", query: q}, limit)
	if err != nil {
		return nil, err
	}
	out := make([]forge.Issue, 0, len(issues))
	for _, i := range issues {
		out = append(out, i.issue())
	}
	return out, nil
}

// ListComments lists the comments of an issue or merge request, oldest
// first, without GitLab's system notes ("changed the description").
// forge.WithPullRequest says which one a number means.
func (f *Forge) ListComments(ctx context.Context, repo forge.Repo, number int) ([]forge.Comment, error) {
	t, err := f.resolve(ctx, repo, number)
	if err != nil {
		return nil, err
	}
	rq := request{
		method: http.MethodGet,
		path:   t.path(number) + "/notes",
		query:  url.Values{"order_by": {"created_at"}, "sort": {"asc"}},
	}
	notes, err := projectList[apiNote](ctx, f, repo, rq, 0)
	if err != nil {
		return nil, err
	}
	out := make([]forge.Comment, 0, len(notes))
	for _, n := range notes {
		if !n.System {
			out = append(out, n.comment(t.issue.HTMLURL))
		}
	}
	return out, nil
}

// maxLabelPages bounds the label events LabelAddedBy reads.
const maxLabelPages = 10

// LabelAddedBy is the username of whoever added label (compared without
// case) to a merge request, or to an issue when the context marks the
// number as one (forge.WithPullRequest), as its resource label events say:
// the latest add not followed by a remove, "" when there is none. More
// events than maxLabelPages pages answer "" with a warning: the latest may
// be past what was read, so no label adder counts.
func (f *Forge) LabelAddedBy(ctx context.Context, repo forge.Repo, number int, label string) (string, error) {
	kind := "merge_requests"
	if isPR, known := forge.IsPullRequest(ctx); known && !isPR {
		kind = "issues"
	}
	type event struct {
		Action string  `json:"action"`
		User   apiUser `json:"user"`
		// Label is null when the label was deleted from the project.
		Label *struct {
			Name string `json:"name"`
		} `json:"label"`
	}
	limit := maxLabelPages*pageSize + 1
	rq := request{method: http.MethodGet, path: "/" + kind + "/" + strconv.Itoa(number) + "/resource_label_events"}
	events, err := projectList[event](ctx, f, repo, rq, limit)
	if err != nil {
		return "", err
	}
	if len(events) >= limit {
		f.log.WarnContext(ctx, "gitlab: too many label events to tell who added a label; no label adder counts",
			"repo", repo.String(), "number", number, "pages", maxLabelPages)
		return "", nil
	}
	by := ""
	for _, ev := range events {
		if ev.Label == nil || !strings.EqualFold(ev.Label.Name, label) {
			continue
		}
		switch ev.Action {
		case "add":
			by = ev.User.Username
		case "remove":
			by = ""
		}
	}
	return by, nil
}

// GetPR reads a merge request.
func (f *Forge) GetPR(ctx context.Context, repo forge.Repo, number int) (*forge.PullRequest, error) {
	m, err := f.getMR(ctx, repo, number)
	if err != nil {
		return nil, err
	}
	return m.prIn(repo), nil
}

// ListPullRequests lists merge requests, the most recently updated first.
// GitLab filters by state (its closed is closed without merging) and by
// updated_after itself. Its list has no diff_refs, so BaseSHA is empty
// unless opts.WithBaseSHA asks for each merge request to be read again.
func (f *Forge) ListPullRequests(ctx context.Context, repo forge.Repo, opts forge.ListPullRequestsOptions) ([]forge.PullRequest, error) {
	q := url.Values{"order_by": {"updated_at"}, "sort": {"desc"}}
	switch opts.State {
	case "", forge.PROpen:
		q.Set("state", "opened")
	case forge.PRClosed, forge.PRMerged, forge.PRAll:
		q.Set("state", opts.State)
	default:
		return nil, fmt.Errorf("gitlab: merge request state %q is not open, closed, merged or all", opts.State)
	}
	if !opts.Since.IsZero() {
		q.Set("updated_after", opts.Since.UTC().Format(time.RFC3339))
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	mrs, err := projectList[apiMR](ctx, f, repo, request{method: http.MethodGet, path: "/merge_requests", query: q}, limit)
	if err != nil {
		return nil, err
	}
	out := make([]forge.PullRequest, 0, len(mrs))
	// A merge request updated while the pages are read can show up twice.
	seen := map[int]bool{}
	for _, m := range mrs {
		if seen[m.IID] {
			continue
		}
		seen[m.IID] = true
		if opts.WithBaseSHA && m.DiffRefs == nil {
			one, err := f.getMR(ctx, repo, m.IID)
			if err != nil {
				return nil, err
			}
			m.DiffRefs = one.DiffRefs
		}
		out = append(out, *m.prIn(repo))
	}
	return out, nil
}

// apiDiff is one file of GET /merge_requests/{iid}/diffs.
type apiDiff struct {
	OldPath     string `json:"old_path"`
	NewPath     string `json:"new_path"`
	AMode       string `json:"a_mode"`
	BMode       string `json:"b_mode"`
	Diff        string `json:"diff"`
	NewFile     bool   `json:"new_file"`
	RenamedFile bool   `json:"renamed_file"`
	DeletedFile bool   `json:"deleted_file"`
}

// GetPRDiff returns the unified diff of a merge request. It asks for the
// raw diff (GitLab 17.9 and later); on an older instance it builds one from
// the per-file diffs, where GitLab leaves out the hunks of very large files.
func (f *Forge) GetPRDiff(ctx context.Context, repo forge.Repo, number int) (string, error) {
	base, err := projectPath(repo)
	if err != nil {
		return "", err
	}
	mr := base + "/merge_requests/" + strconv.Itoa(number)
	resp, err := f.send(ctx, request{method: http.MethodGet, path: mr + "/raw_diffs", raw: true})
	if err == nil {
		return string(resp.body), nil
	}
	if !errors.Is(err, forge.ErrNotFound) {
		return "", err
	}
	// Either the merge request does not exist or the endpoint does not:
	// the per-file list tells which.
	diffs, err := list[apiDiff](ctx, f, request{method: http.MethodGet, path: mr + "/diffs"}, 0)
	if err != nil {
		return "", err
	}
	return unifiedDiff(diffs), nil
}

// unifiedDiff writes per-file diffs the way git does.
func unifiedDiff(diffs []apiDiff) string {
	var b strings.Builder
	for _, d := range diffs {
		fmt.Fprintf(&b, "diff --git a/%s b/%s\n", d.OldPath, d.NewPath)
		switch {
		case d.NewFile:
			fmt.Fprintf(&b, "new file mode %s\n", d.BMode)
		case d.DeletedFile:
			fmt.Fprintf(&b, "deleted file mode %s\n", d.AMode)
		default:
			if d.AMode != d.BMode && d.AMode != "" && d.BMode != "" {
				fmt.Fprintf(&b, "old mode %s\nnew mode %s\n", d.AMode, d.BMode)
			}
			if d.RenamedFile {
				fmt.Fprintf(&b, "rename from %s\nrename to %s\n", d.OldPath, d.NewPath)
			}
		}
		if d.Diff == "" {
			continue
		}
		if !strings.HasPrefix(d.Diff, "--- ") {
			from, to := "a/"+d.OldPath, "b/"+d.NewPath
			if d.NewFile {
				from = "/dev/null"
			}
			if d.DeletedFile {
				to = "/dev/null"
			}
			fmt.Fprintf(&b, "--- %s\n+++ %s\n", from, to)
		}
		b.WriteString(d.Diff)
		if !strings.HasSuffix(d.Diff, "\n") {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// GetFile reads one file at ref (a branch, tag or commit; empty means the
// default branch).
func (f *Forge) GetFile(ctx context.Context, repo forge.Repo, ref, filePath string) ([]byte, error) {
	filePath = strings.Trim(filePath, "/")
	if filePath == "" {
		return nil, fmt.Errorf("gitlab: no file path: %w", forge.ErrNotFound)
	}
	if ref == "" {
		ref = "HEAD"
	}
	base, err := projectPath(repo)
	if err != nil {
		return nil, err
	}
	rq := request{
		method: http.MethodGet,
		path:   base + "/repository/files/" + url.PathEscape(filePath) + "/raw",
		query:  url.Values{"ref": {ref}},
		raw:    true,
	}
	resp, err := f.send(ctx, rq)
	if err != nil {
		return nil, err
	}
	return resp.body, nil
}

// ListFiles lists the files under dir at ref, recursively and sorted, as
// paths relative to the repository root. Submodules are left out. A ref that
// does not exist is forge.ErrNotFound; a dir that does not exist is an empty
// list.
func (f *Forge) ListFiles(ctx context.Context, repo forge.Repo, ref, dir string) ([]string, error) {
	dir = strings.Trim(path.Clean("/"+dir), "/")
	if ref == "" {
		ref = "HEAD"
	}
	q := url.Values{"ref": {ref}, "recursive": {"true"}}
	if dir != "" {
		q.Set("path", dir)
	}
	type entry struct {
		Path string `json:"path"`
		Type string `json:"type"` // blob, tree, commit
	}
	entries, err := projectList[entry](ctx, f, repo, request{method: http.MethodGet, path: "/repository/tree", query: q}, 0)
	var ae *apiError
	if errors.As(err, &ae) && ae.status == http.StatusNotFound && strings.Contains(ae.message, "Tree Not Found") && dir != "" {
		// GitLab says the same for a missing directory and a missing ref.
		rq := request{method: http.MethodGet, path: "/repository/commits/" + url.PathEscape(ref)}
		if err := f.projectCall(ctx, repo, rq, nil); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var files []string
	for _, e := range entries {
		if e.Type == "blob" {
			files = append(files, e.Path)
		}
	}
	slices.Sort(files)
	return files, nil
}

// Permission maps a member's access level onto the forge scale: Guest is
// read, Planner and Reporter are triage, Developer is write, Maintainer is
// maintain and Owner is admin. Inherited (group) membership counts. Someone
// who is not a member has PermissionRead on a public project and
// PermissionNone elsewhere.
func (f *Forge) Permission(ctx context.Context, repo forge.Repo, user string) (forge.Permission, error) {
	if user == "" {
		return forge.PermissionNone, nil
	}
	type member struct {
		Username    string `json:"username"`
		State       string `json:"state"`
		AccessLevel int    `json:"access_level"`
	}
	rq := request{method: http.MethodGet, path: "/members/all", query: url.Values{"query": {user}}}
	members, err := projectList[member](ctx, f, repo, rq, 0)
	if err != nil {
		return forge.PermissionNone, err
	}
	for _, m := range members {
		if !strings.EqualFold(m.Username, user) {
			continue
		}
		if m.State != "" && m.State != "active" {
			return forge.PermissionNone, nil
		}
		return permissionOf(m.AccessLevel), nil
	}
	var p apiProject
	if err := f.projectCall(ctx, repo, request{method: http.MethodGet}, &p); err != nil {
		return forge.PermissionNone, err
	}
	if p.Visibility == "public" {
		return forge.PermissionRead, nil
	}
	return forge.PermissionNone, nil
}

// permissionOf maps a GitLab access level (10 Guest … 50 Owner).
func permissionOf(level int) forge.Permission {
	switch {
	case level >= 50:
		return forge.PermissionAdmin
	case level >= 40:
		return forge.PermissionMaintain
	case level >= 30:
		return forge.PermissionWrite
	case level >= 15:
		return forge.PermissionTriage
	case level >= 10:
		return forge.PermissionRead
	}
	return forge.PermissionNone
}

// BranchProtection reports whether a branch is protected (wildcard rules
// included). For a protected branch, RequiredReviews is the largest
// approval rule that applies to it, on tiers that have approval rules, and
// RequiredChecks is ["pipeline"] when the project only merges with a
// successful pipeline.
func (f *Forge) BranchProtection(ctx context.Context, repo forge.Repo, name string) (*forge.Protection, error) {
	b, err := f.branch(ctx, repo, name)
	var ae *apiError
	if errors.As(err, &ae) && ae.status == http.StatusNotFound && strings.Contains(ae.message, "Branch Not Found") {
		return &forge.Protection{}, nil
	}
	if err != nil {
		return nil, err
	}
	prot := &forge.Protection{Protected: b.Protected}
	if !b.Protected {
		return prot, nil
	}

	var p apiProject
	if err := f.projectCall(ctx, repo, request{method: http.MethodGet}, &p); err != nil {
		return nil, err
	}
	if p.OnlyMergeGreen {
		prot.RequiredChecks = []string{"pipeline"}
	}

	type rule struct {
		ApprovalsRequired int  `json:"approvals_required"`
		AllProtected      bool `json:"applies_to_all_protected_branches"`
		ProtectedBranches []struct {
			Name string `json:"name"`
		} `json:"protected_branches"`
	}
	rules, err := projectList[rule](ctx, f, repo, request{method: http.MethodGet, path: "/approval_rules"}, 0)
	switch {
	case errors.Is(err, forge.ErrNotFound), errors.Is(err, forge.ErrUnauthorized):
		// No approval rules on this tier, or not for this token.
		return prot, nil
	case err != nil:
		return nil, err
	}
	for _, r := range rules {
		applies := r.AllProtected || len(r.ProtectedBranches) == 0
		for _, pb := range r.ProtectedBranches {
			applies = applies || wildcardMatch(pb.Name, name)
		}
		if applies {
			prot.RequiredReviews = max(prot.RequiredReviews, r.ApprovalsRequired)
		}
	}
	return prot, nil
}

// wildcardMatch matches a protected branch name, in which * stands for any
// run of characters, slashes included.
func wildcardMatch(pattern, name string) bool {
	if !strings.Contains(pattern, "*") {
		return pattern == name
	}
	parts := strings.Split(pattern, "*")
	for i, p := range parts {
		parts[i] = regexp.QuoteMeta(p)
	}
	re, err := regexp.Compile("^" + strings.Join(parts, ".*") + "$")
	return err == nil && re.MatchString(name)
}

// ChecksStatus summarizes the pipelines of a commit: the latest one per ref
// and source. A commit without pipelines falls back to its commit statuses.
// A cancelled pipeline counts as a failure; one waiting for a manual job as
// pending; a skipped one does not count.
func (f *Forge) ChecksStatus(ctx context.Context, repo forge.Repo, sha string) (forge.ChecksState, error) {
	type pipeline struct {
		Ref    string `json:"ref"`
		Source string `json:"source"`
		Status string `json:"status"`
	}
	rq := request{
		method: http.MethodGet,
		path:   "/pipelines",
		query:  url.Values{"sha": {sha}, "order_by": {"id"}, "sort": {"desc"}},
	}
	pipelines, err := projectList[pipeline](ctx, f, repo, rq, 0)
	if err != nil {
		return "", err
	}
	var states []string
	seen := map[string]bool{}
	for _, p := range pipelines {
		if key := p.Ref + "\x00" + p.Source; !seen[key] {
			seen[key] = true
			states = append(states, p.Status)
		}
	}

	if len(pipelines) == 0 {
		type status struct {
			Name         string `json:"name"`
			Status       string `json:"status"`
			AllowFailure bool   `json:"allow_failure"`
		}
		rq := request{method: http.MethodGet, path: "/repository/commits/" + url.PathEscape(sha) + "/statuses"}
		statuses, err := projectList[status](ctx, f, repo, rq, 0)
		if err != nil {
			return "", err
		}
		// The list is newest first: the first status of a name is current.
		for _, s := range statuses {
			if seen[s.Name] {
				continue
			}
			seen[s.Name] = true
			if s.AllowFailure && (s.Status == "failed" || s.Status == "canceled") {
				continue
			}
			states = append(states, s.Status)
		}
	}

	var failed, pending, passed bool
	for _, s := range states {
		switch s {
		case "success":
			passed = true
		case "failed", "canceled", "canceling":
			failed = true
		case "skipped":
		default: // created, waiting_for_resource, preparing, pending, running, manual, scheduled
			pending = true
		}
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
