package forgetest

import (
	"context"
	"encoding/base64"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// branchPrefix is the only namespace CreateBranch and CommitFiles write to.
const branchPrefix = "kojo/"

// credentialLifetime is how long a credential of CloneCredentials lasts.
const credentialLifetime = time.Hour

// Name is the name given to New.
func (f *Fake) Name() string { return f.name }

// BotLogin is DefaultBotLogin unless SetBotLogin changed it.
func (f *Fake) BotLogin(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failure("BotLogin"); err != nil {
		return "", err
	}
	return f.botLogin, nil
}

// GetRepo describes a repository, with the head of its default branch.
func (f *Fake) GetRepo(_ context.Context, id forge.Repo) (*forge.RepoInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failure("GetRepo"); err != nil {
		return nil, err
	}
	r, err := f.repo(id)
	if err != nil {
		return nil, err
	}
	info := r.info
	info.HeadSHA = r.branches[info.DefaultBranch]
	return &info, nil
}

// ListRepos lists every repository, sorted by path. Like the real adapters
// it leaves HeadSHA empty.
func (f *Fake) ListRepos(context.Context) ([]forge.RepoInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failure("ListRepos"); err != nil {
		return nil, err
	}
	out := make([]forge.RepoInfo, 0, len(f.repos))
	for _, p := range slices.Sorted(maps.Keys(f.repos)) {
		out = append(out, f.repos[p].info)
	}
	return out, nil
}

// GetIssue reads an issue, or the issue side of a pull request.
func (f *Fake) GetIssue(_ context.Context, id forge.Repo, number int) (*forge.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failure("GetIssue"); err != nil {
		return nil, err
	}
	r, err := f.repo(id)
	if err != nil {
		return nil, err
	}
	issue, ok := r.issues[number]
	if !ok {
		return nil, fmt.Errorf("forgetest: %s#%d: %w", id.Path, number, forge.ErrNotFound)
	}
	out := *issue
	out.Labels = slices.Clone(issue.Labels)
	return &out, nil
}

// ListIssues lists issues, newest first, without pull requests. An issue
// matches when it has every label asked for.
func (f *Fake) ListIssues(_ context.Context, id forge.Repo, opts forge.ListIssuesOptions) ([]forge.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failure("ListIssues"); err != nil {
		return nil, err
	}
	r, err := f.repo(id)
	if err != nil {
		return nil, err
	}
	state := opts.State
	if state == "" {
		state = "open"
	}
	if state != "open" && state != "closed" && state != "all" {
		return nil, fmt.Errorf("forgetest: issue state %q is not open, closed or all", opts.State)
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	numbers := slices.Sorted(maps.Keys(r.issues))
	slices.Reverse(numbers)
	var out []forge.Issue
	for _, n := range numbers {
		issue := r.issues[n]
		if issue.IsPR || (state != "all" && issue.State != state) || issue.UpdatedAt.Before(opts.Since) {
			continue
		}
		if slices.ContainsFunc(opts.Labels, func(l string) bool { return !slices.Contains(issue.Labels, l) }) {
			continue
		}
		c := *issue
		c.Labels = slices.Clone(issue.Labels)
		if out = append(out, c); len(out) == limit {
			break
		}
	}
	return out, nil
}

// ListComments lists the comments of an issue or pull request, oldest
// first.
func (f *Fake) ListComments(_ context.Context, id forge.Repo, number int) ([]forge.Comment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failure("ListComments"); err != nil {
		return nil, err
	}
	r, err := f.repo(id)
	if err != nil {
		return nil, err
	}
	if _, ok := r.issues[number]; !ok {
		return nil, fmt.Errorf("forgetest: %s#%d: %w", id.Path, number, forge.ErrNotFound)
	}
	return slices.Clone(r.comments[number]), nil
}

// GetPR reads a pull request. While it is open, HeadSHA follows its head
// branch.
func (f *Fake) GetPR(_ context.Context, id forge.Repo, number int) (*forge.PullRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failure("GetPR"); err != nil {
		return nil, err
	}
	r, err := f.repo(id)
	if err != nil {
		return nil, err
	}
	pr, err := r.pr(id, number)
	if err != nil {
		return nil, err
	}
	out := r.view(pr)
	return &out, nil
}

// view is a copy of a pull request as the forge.Forge methods return it,
// with the times of its issue side.
func (r *repo) view(pr *forge.PullRequest) forge.PullRequest {
	out := *pr
	if issue, ok := r.issues[pr.Number]; ok {
		out.CreatedAt, out.UpdatedAt = issue.CreatedAt, issue.UpdatedAt
	}
	out.Merged = out.State == forge.PRMerged
	return out
}

// ListPullRequests lists pull requests, the most recently updated first
// (the higher number first between equals). Closed means closed without
// being merged.
func (f *Fake) ListPullRequests(_ context.Context, id forge.Repo, opts forge.ListPullRequestsOptions) ([]forge.PullRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failure("ListPullRequests"); err != nil {
		return nil, err
	}
	r, err := f.repo(id)
	if err != nil {
		return nil, err
	}
	state := opts.State
	switch state {
	case "":
		state = forge.PROpen
	case forge.PROpen, forge.PRClosed, forge.PRMerged, forge.PRAll:
	default:
		return nil, fmt.Errorf("forgetest: pull request state %q is not open, closed, merged or all", opts.State)
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	var out []forge.PullRequest
	for _, n := range slices.Sorted(maps.Keys(r.prs)) {
		pr, err := r.pr(id, n)
		if err != nil {
			return nil, err
		}
		v := r.view(pr)
		if (state != forge.PRAll && v.State != state) || v.UpdatedAt.Before(opts.Since) {
			continue
		}
		out = append(out, v)
	}
	slices.SortStableFunc(out, func(a, b forge.PullRequest) int {
		if c := b.UpdatedAt.Compare(a.UpdatedAt); c != 0 {
			return c
		}
		return b.Number - a.Number
	})
	return out[:min(len(out), limit)], nil
}

// pr finds a pull request and brings its head SHA up to date.
func (r *repo) pr(id forge.Repo, number int) (*forge.PullRequest, error) {
	pr, ok := r.prs[number]
	if !ok {
		return nil, fmt.Errorf("forgetest: %s pull request #%d: %w", id.Path, number, forge.ErrNotFound)
	}
	if sha, ok := r.branches[pr.Head]; ok && pr.State == "open" {
		pr.HeadSHA = sha
	}
	return pr, nil
}

// GetPRDiff returns the diff set with SetPRDiff, or one computed between
// the base branch and the pull request's head, in which every changed file
// is replaced as a whole.
func (f *Fake) GetPRDiff(_ context.Context, id forge.Repo, number int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failure("GetPRDiff"); err != nil {
		return "", err
	}
	r, err := f.repo(id)
	if err != nil {
		return "", err
	}
	pr, err := r.pr(id, number)
	if err != nil {
		return "", err
	}
	if diff, ok := r.diffs[number]; ok {
		return diff, nil
	}
	head, ok := r.commits[pr.HeadSHA]
	if !ok {
		return "", nil
	}
	var base map[string]file
	if c, err := r.resolve(pr.Base); err == nil {
		base = c.files
	}
	return wholeFileDiff(base, head.files), nil
}

// GetFile reads one file at ref.
func (f *Fake) GetFile(_ context.Context, id forge.Repo, ref, filePath string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failure("GetFile"); err != nil {
		return nil, err
	}
	r, err := f.repo(id)
	if err != nil {
		return nil, err
	}
	c, err := r.resolve(ref)
	if err != nil {
		return nil, err
	}
	file, ok := c.files[strings.Trim(filePath, "/")]
	if !ok {
		return nil, fmt.Errorf("forgetest: %s at %q: %w", filePath, ref, forge.ErrNotFound)
	}
	return slices.Clone(file.content), nil
}

// ListFiles lists the files under dir at ref, recursively and sorted.
func (f *Fake) ListFiles(_ context.Context, id forge.Repo, ref, dir string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failure("ListFiles"); err != nil {
		return nil, err
	}
	r, err := f.repo(id)
	if err != nil {
		return nil, err
	}
	c, err := r.resolve(ref)
	if err != nil {
		return nil, err
	}
	dir = strings.Trim(path.Clean("/"+dir), "/")
	var out []string
	for _, p := range slices.Sorted(maps.Keys(c.files)) {
		if dir == "" || strings.HasPrefix(p, dir+"/") {
			out = append(out, p)
		}
	}
	return out, nil
}

// Permission returns what SetPermission set for the user, in any case, or
// forge.PermissionNone.
func (f *Fake) Permission(_ context.Context, id forge.Repo, user string) (forge.Permission, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failure("Permission"); err != nil {
		return forge.PermissionNone, err
	}
	r, err := f.repo(id)
	if err != nil {
		return forge.PermissionNone, err
	}
	if p, ok := r.perms[strings.ToLower(user)]; ok {
		return p, nil
	}
	return forge.PermissionNone, nil
}

// BranchProtection returns what SetProtection set for the branch, or an
// unprotected Protection.
func (f *Fake) BranchProtection(_ context.Context, id forge.Repo, branch string) (*forge.Protection, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failure("BranchProtection"); err != nil {
		return nil, err
	}
	r, err := f.repo(id)
	if err != nil {
		return nil, err
	}
	p := r.protection[branch]
	p.RequiredChecks = slices.Clone(p.RequiredChecks)
	return &p, nil
}

// ChecksStatus returns what SetChecks set for the commit, or
// forge.ChecksNone.
func (f *Fake) ChecksStatus(_ context.Context, id forge.Repo, sha string) (forge.ChecksState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failure("ChecksStatus"); err != nil {
		return "", err
	}
	r, err := f.repo(id)
	if err != nil {
		return "", err
	}
	if state, ok := r.checks[sha]; ok {
		return state, nil
	}
	return forge.ChecksNone, nil
}

// CheckRuns returns what SetCheckRuns set for the commit. A commit with
// only a combined state (SetChecks) has one check named "checks".
func (f *Fake) CheckRuns(_ context.Context, id forge.Repo, sha string) ([]forge.CheckRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failure("CheckRuns"); err != nil {
		return nil, err
	}
	r, err := f.repo(id)
	if err != nil {
		return nil, err
	}
	if runs, ok := r.runs[sha]; ok {
		return slices.Clone(runs), nil
	}
	if state, ok := r.checks[sha]; ok && state != forge.ChecksNone {
		return []forge.CheckRun{{Name: "checks", State: state}}, nil
	}
	return nil, nil
}

// ListReviewComments returns the review comments AddReviewComment added to
// a pull request, oldest first.
func (f *Fake) ListReviewComments(_ context.Context, id forge.Repo, number int) ([]forge.ReviewComment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failure("ListReviewComments"); err != nil {
		return nil, err
	}
	r, err := f.repo(id)
	if err != nil {
		return nil, err
	}
	if _, err := r.pr(id, number); err != nil {
		return nil, err
	}
	list := r.reviews[number]
	if len(list) > forge.MaxReviewComments {
		list = list[len(list)-forge.MaxReviewComments:]
	}
	return slices.Clone(list), nil
}

// Comment posts a comment as the bot.
func (f *Fake) Comment(_ context.Context, id forge.Repo, number int, body string) (*forge.Comment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failure("Comment"); err != nil {
		return nil, err
	}
	r, err := f.repo(id)
	if err != nil {
		return nil, err
	}
	if _, ok := r.issues[number]; !ok {
		return nil, fmt.Errorf("forgetest: %s#%d: %w", id.Path, number, forge.ErrNotFound)
	}
	c := f.addComment(r, number, f.botLogin, body)
	f.calls = append(f.calls, Call{Method: "Comment", Repo: id, Number: number, Text: body})
	return &c, nil
}

// CreateBranch creates the branch name at fromSHA. name must be kojo/* and
// new; fromSHA must be a commit of the repository.
func (f *Fake) CreateBranch(_ context.Context, id forge.Repo, name, fromSHA string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failure("CreateBranch"); err != nil {
		return err
	}
	if err := checkBranch(name); err != nil {
		return err
	}
	r, err := f.repo(id)
	if err != nil {
		return err
	}
	if _, ok := r.branches[name]; ok {
		return fmt.Errorf("forgetest: branch %s already exists", name)
	}
	if _, ok := r.commits[fromSHA]; !ok {
		return fmt.Errorf("forgetest: commit %q: %w", fromSHA, forge.ErrNotFound)
	}
	r.branches[name] = fromSHA
	f.calls = append(f.calls, Call{Method: "CreateBranch", Repo: id, Branch: name, SHA: fromSHA})
	return nil
}

// CommitFiles writes one commit on top of branch, which must exist, and
// returns its SHA. The branch is kojo/*, or the head of the open,
// same-repository pull request named by forge.WithTargetPullRequest, with
// forge.WithExpectedHead set (writableBranch), like the real adapters.
func (f *Fake) CommitFiles(ctx context.Context, id forge.Repo, branch, message string, changes []forge.FileChange) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failure("CommitFiles"); err != nil {
		return "", err
	}
	if err := checkChanges(changes); err != nil {
		return "", err
	}
	if strings.TrimSpace(message) == "" {
		return "", fmt.Errorf("forgetest: a commit needs a message")
	}
	r, err := f.repo(id)
	if err != nil {
		return "", err
	}
	if err := writableBranch(ctx, id, r, branch); err != nil {
		return "", err
	}
	if want, ok := forge.ExpectedHead(ctx); ok {
		if head, exists := r.branches[branch]; exists && head != want {
			return "", fmt.Errorf("forgetest: branch %s is at %s, not %s: %w", branch, head, want, forge.ErrHeadMoved)
		}
	}
	sha, err := r.commitChanges(branch, message, changes)
	if err != nil {
		return "", err
	}
	recorded := make([]forge.FileChange, len(changes))
	for i, c := range changes {
		c.Content = slices.Clone(c.Content)
		recorded[i] = c
	}
	f.calls = append(f.calls, Call{Method: "CommitFiles", Repo: id, Branch: branch, SHA: sha, Text: message, Changes: recorded})
	return sha, nil
}

// OpenPR opens a pull request as the bot. Head and Base must be branches,
// and there may be no other open pull request between them.
func (f *Fake) OpenPR(_ context.Context, id forge.Repo, req forge.PRRequest) (*forge.PullRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failure("OpenPR"); err != nil {
		return nil, err
	}
	r, err := f.repo(id)
	if err != nil {
		return nil, err
	}
	for _, b := range []string{req.Head, req.Base} {
		if _, ok := r.branches[b]; !ok {
			return nil, fmt.Errorf("forgetest: branch %q: %w", b, forge.ErrNotFound)
		}
	}
	for _, pr := range r.prs {
		if pr.State == "open" && pr.Head == req.Head && pr.Base == req.Base {
			return nil, fmt.Errorf("forgetest: pull request #%d is already open from %s into %s", pr.Number, req.Head, req.Base)
		}
	}
	number := f.addPR(r, forge.PullRequest{
		Title: req.Title, Body: req.Body, Draft: req.Draft, Author: f.botLogin, Head: req.Head, Base: req.Base,
	})
	f.calls = append(f.calls, Call{Method: "OpenPR", Repo: id, Number: number, Branch: req.Head, PR: &req})
	out := r.view(r.prs[number])
	return &out, nil
}

// UpdatePR changes a pull request's title and description, in any state. An
// empty title or body leaves that one as it is; with both empty nothing
// changes and no call is recorded. The draft state stays as it is.
func (f *Fake) UpdatePR(_ context.Context, id forge.Repo, number int, title, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failure("UpdatePR"); err != nil {
		return err
	}
	r, err := f.repo(id)
	if err != nil {
		return err
	}
	pr, err := r.pr(id, number)
	if err != nil {
		return err
	}
	if title == "" && body == "" {
		return nil
	}
	issue := r.issues[number]
	if title != "" {
		pr.Title, issue.Title = title, title
	}
	if body != "" {
		pr.Body, issue.Body = body, body
	}
	issue.UpdatedAt = f.now()
	f.calls = append(f.calls, Call{Method: "UpdatePR", Repo: id, Number: number, PR: &forge.PRRequest{Title: title, Body: body}})
	return nil
}

// MergePR merges an open pull request: the base branch moves to the head
// commit, whatever the method (merge, squash, rebase or empty). A draft is
// taken out of draft, as the real adapters do, and a head other than headSHA
// is refused with ErrHeadMoved.
func (f *Fake) MergePR(_ context.Context, id forge.Repo, number int, method, headSHA string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failure("MergePR"); err != nil {
		return err
	}
	switch method {
	case "", "merge", "squash", "rebase":
	default:
		return fmt.Errorf("forgetest: merge method %q is not merge, squash or rebase", method)
	}
	r, err := f.repo(id)
	if err != nil {
		return err
	}
	pr, err := r.pr(id, number)
	if err != nil {
		return err
	}
	if pr.State != "open" {
		return fmt.Errorf("forgetest: pull request #%d is %s, not open", number, pr.State)
	}
	if headSHA != "" && pr.HeadSHA != headSHA {
		return fmt.Errorf("forgetest: #%d is at %s, not at %s: %w", number, pr.HeadSHA, headSHA, forge.ErrHeadMoved)
	}
	r.branches[pr.Base] = pr.HeadSHA
	pr.State, pr.Draft = "merged", false
	pr.Merged, pr.MergedAt, pr.MergeCommitSHA = true, f.now(), pr.HeadSHA
	r.issues[number].State = "closed"
	r.issues[number].UpdatedAt = pr.MergedAt
	f.calls = append(f.calls, Call{Method: "MergePR", Repo: id, Number: number, Text: method})
	return nil
}

// CloneCredentials returns two made-up credentials that expire in an hour:
// Basic for git.<name>.test and Bearer for api.<name>.test, with a new
// token on every call.
func (f *Fake) CloneCredentials(_ context.Context, id forge.Repo) ([]sandbox.HostCredential, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failure("CloneCredentials"); err != nil {
		return nil, err
	}
	if _, err := f.repo(id); err != nil {
		return nil, err
	}
	f.tokens++
	token := fmt.Sprintf("forgetest-token-%d", f.tokens)
	git := sandbox.HostCredential{
		Name:        f.name,
		Host:        "git." + f.name + ".test",
		Header:      "Authorization",
		Value:       "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token)),
		Placeholder: sandbox.Placeholder(f.name),
		Expires:     f.now().Add(credentialLifetime),
		ReadOnly:    true,
		GitFetch:    true,
	}
	api := git
	api.Host = "api." + f.name + ".test"
	api.Value = "Bearer " + token
	api.GitFetch = false
	return []sandbox.HostCredential{git, api}, nil
}

// Check succeeds unless SetError("Check", err) says otherwise.
// LabelAddedBy is who added label (compared without case) to an issue or
// pull request: the latest addition of a label that is on now, "" when
// none.
func (f *Fake) LabelAddedBy(_ context.Context, id forge.Repo, number int, label string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failure("LabelAddedBy"); err != nil {
		return "", err
	}
	r, err := f.repo(id)
	if err != nil {
		return "", err
	}
	by := ""
	for _, ev := range r.labels[number] {
		if !strings.EqualFold(ev.label, label) {
			continue
		}
		by = ""
		if ev.added {
			by = ev.by
		}
	}
	return by, nil
}

func (f *Fake) Check(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.failure("Check")
}

// writableBranch is the rule of the real adapters' writes: a kojo/* branch,
// or a branch outside it only when the context names a pull request and an
// expected head, and that pull request, as the forge has it now, passes
// forge.CheckPullRequestBranch. Without either mark the kojo/* refusal
// stands.
func writableBranch(ctx context.Context, id forge.Repo, r *repo, branch string) error {
	if strings.HasPrefix(branch, branchPrefix) {
		return checkBranch(branch)
	}
	n, ok := forge.TargetPullRequest(ctx)
	if _, expected := forge.ExpectedHead(ctx); !ok || !expected {
		return checkBranch(branch)
	}
	var pr *forge.PullRequest
	if p, err := r.pr(id, n); err == nil {
		view := r.view(p)
		pr = &view
	}
	return forge.CheckPullRequestBranch(id, r.info.DefaultBranch, pr, branch)
}

// checkBranch refuses every branch outside kojo/*, like the real adapters.
func checkBranch(name string) error {
	rest, ok := strings.CutPrefix(name, branchPrefix)
	if !ok || rest == "" {
		return fmt.Errorf("forgetest: refusing to write to branch %q: kōjō only pushes to kojo/* branches", name)
	}
	if strings.HasSuffix(name, "/") || strings.HasSuffix(name, ".") || strings.HasSuffix(name, ".lock") ||
		strings.Contains(name, "..") || strings.Contains(name, "//") ||
		strings.ContainsFunc(name, func(r rune) bool { return unicode.IsControl(r) || strings.ContainsRune(" ~^:?*[\\", r) }) {
		return fmt.Errorf("forgetest: %q is not a valid branch name", name)
	}
	return nil
}

// checkChanges validates the files of one commit, like the real adapters:
// clean relative paths, nothing inside .git, regular file modes only, no
// path twice.
func checkChanges(changes []forge.FileChange) error {
	if len(changes) == 0 {
		return fmt.Errorf("forgetest: a commit needs at least one file change")
	}
	seen := make(map[string]bool, len(changes))
	for _, c := range changes {
		p := c.Path
		if p == "" || p == "." || strings.HasPrefix(p, "/") || path.Clean(p) != p ||
			p == ".." || strings.HasPrefix(p, "../") || strings.ContainsFunc(p, unicode.IsControl) {
			return fmt.Errorf("forgetest: %q is not a clean path relative to the repository root", p)
		}
		for seg := range strings.SplitSeq(p, "/") {
			if strings.EqualFold(seg, ".git") {
				return fmt.Errorf("forgetest: refusing to write inside .git: %q", p)
			}
		}
		if seen[p] {
			return fmt.Errorf("forgetest: %q is changed twice in one commit", p)
		}
		seen[p] = true
		if !c.Delete && c.Mode != "" && c.Mode != "100644" && c.Mode != "100755" {
			return fmt.Errorf("forgetest: %q has file mode %q: only 100644 and 100755 are allowed", p, c.Mode)
		}
	}
	return nil
}

// wholeFileDiff writes a unified diff between two snapshots in which a
// changed file loses all its old lines and gains all its new ones.
func wholeFileDiff(base, head map[string]file) string {
	paths := slices.Collect(maps.Keys(base))
	for p := range head {
		if _, ok := base[p]; !ok {
			paths = append(paths, p)
		}
	}
	slices.Sort(paths)

	var b strings.Builder
	for _, p := range paths {
		before, had := base[p]
		after, has := head[p]
		if had && has && string(before.content) == string(after.content) && before.mode == after.mode {
			continue
		}
		oldLines, newLines := lines(before.content), lines(after.content)
		fmt.Fprintf(&b, "diff --git a/%s b/%s\n", p, p)
		from, to := "a/"+p, "b/"+p
		switch {
		case !had:
			fmt.Fprintf(&b, "new file mode %s\n", after.mode)
			from = "/dev/null"
		case !has:
			fmt.Fprintf(&b, "deleted file mode %s\n", before.mode)
			to = "/dev/null"
		case before.mode != after.mode:
			fmt.Fprintf(&b, "old mode %s\nnew mode %s\n", before.mode, after.mode)
		}
		if len(oldLines) == 0 && len(newLines) == 0 {
			continue
		}
		fmt.Fprintf(&b, "--- %s\n+++ %s\n@@ -%s +%s @@\n", from, to, hunkRange(len(oldLines)), hunkRange(len(newLines)))
		for _, l := range oldLines {
			b.WriteString("-" + l + "\n")
		}
		for _, l := range newLines {
			b.WriteString("+" + l + "\n")
		}
	}
	return b.String()
}

// lines splits content into lines without their terminators.
func lines(content []byte) []string {
	if len(content) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(content), "\n"), "\n")
}

// hunkRange is the "start,count" of a hunk that covers a whole file.
func hunkRange(n int) string {
	if n == 0 {
		return "0,0"
	}
	return fmt.Sprintf("1,%d", n)
}
