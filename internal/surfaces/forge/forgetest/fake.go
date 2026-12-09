// Package forgetest is an in-memory forge.Forge for the core's unit tests
// and for dev stacks that run without a real forge.
//
// A Fake holds repositories with branches, commits and files, issues,
// comments, pull requests, permissions, branch protection and check states.
// Tests seed it (AddRepo, AddIssue, SetPermission, ...), run the code under
// test and then read what it did, through the forge.Forge methods or
// through Calls, which lists the successful writes in order.
//
// # Auth model
//
// There is none: every call is allowed. Webhooks are the exception. A
// delivery is a JSON-encoded forge.Event with the shared secret in
// SecretHeader, so that a test server can exercise its verification path;
// WebhookRequest builds one.
//
// # What it keeps from the real adapters
//
//   - CreateBranch and CommitFiles refuse any branch that is not kojo/*,
//     and CommitFiles accepts the same paths and file modes. With
//     forge.WithExpectedHead it writes nothing to a branch that is not at
//     that commit and returns forge.ErrHeadMoved.
//   - CheckRuns lists what SetCheckRuns set, and ListReviewComments what
//     AddReviewComment added.
//   - Missing things are forge.ErrNotFound.
//   - ParseWebhook ignores what the bot did itself, except failed checks and
//     pushes to branches other than its own.
//   - ListRepos leaves RepoInfo.HeadSHA empty; ListIssues leaves pull
//     requests out; MergePR takes a draft out of draft.
//   - ListPullRequests lists the most recently updated first, and a comment
//     on a pull request updates it.
//
// # Limitations
//
// Commits are snapshots, not git objects: SHAs are stable hashes that no
// git would compute. MergePR moves the base branch to the head commit
// whatever the method, so a pull request's MergeCommitSHA is its head, and
// its BaseSHA is the base branch's commit when it was added. GetPRDiff replaces each changed file as a whole
// instead of computing minimal hunks. Nothing enforces branch protection or
// permissions: they are data for the core's own policy to read.
package forgetest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// DefaultSecret is the webhook secret of a new Fake.
const DefaultSecret = "forgetest-secret"

// DefaultBotLogin is the bot account of a new Fake.
const DefaultBotLogin = "kojo-bot"

// DefaultBranch is the default branch AddRepo uses when given none.
const DefaultBranch = "main"

var _ forge.Forge = (*Fake)(nil)

// Fake is an in-memory forge. It is safe for concurrent use.
type Fake struct {
	mu       sync.Mutex
	name     string
	botLogin string
	secret   string
	now      func() time.Time
	repos    map[string]*repo
	calls    []Call
	failures map[string]error
	// counts are the forge.Forge calls by method, failed ones included
	// (failure, Tally), since New or ResetCalls.
	counts map[string]int
	tokens int
}

// repo is the state of one repository.
type repo struct {
	info       forge.RepoInfo
	branches   map[string]string // branch → commit SHA
	commits    map[string]*commit
	issues     map[int]*forge.Issue
	comments   map[int][]forge.Comment
	prs        map[int]*forge.PullRequest
	diffs      map[int]string
	perms      map[string]forge.Permission // lower-cased login
	protection map[string]forge.Protection
	checks     map[string]forge.ChecksState
	runs       map[string][]forge.CheckRun   // commit → its checks
	reviews    map[int][]forge.ReviewComment // pull request → its review
	labels     map[int][]labelEvent          // issue or pull request → its label history
	lastNumber int
	lastID     int
}

// commit is a snapshot of every file.
type commit struct {
	sha     string
	parent  string
	message string
	files   map[string]file
}

type file struct {
	content []byte
	mode    string
}

// Call is one successful write, as recorded by Calls.
type Call struct {
	// Method is CreateBranch, CommitFiles, OpenPR, UpdatePR, Comment or
	// MergePR.
	Method string
	Repo   forge.Repo
	// Number is the issue or pull request: the target of Comment, UpdatePR
	// and MergePR, the pull request OpenPR created.
	Number int
	// Branch is the branch CreateBranch created, CommitFiles wrote to or
	// OpenPR used as head.
	Branch string
	// SHA is the commit CreateBranch started from or CommitFiles created.
	SHA string
	// Text is the comment body, the commit message or the merge method.
	Text string
	// Changes are the files of CommitFiles.
	Changes []forge.FileChange
	// PR is the request of OpenPR, or the Title and Body UpdatePR was given
	// (empty for the one it left as it was).
	PR *forge.PRRequest
}

// New returns an empty forge called name (github, gitlab, forgejo or
// anything else), with DefaultBotLogin and DefaultSecret.
func New(name string) *Fake {
	return &Fake{
		name:     name,
		botLogin: DefaultBotLogin,
		secret:   DefaultSecret,
		now:      time.Now,
		repos:    map[string]*repo{},
		failures: map[string]error{},
		counts:   map[string]int{},
	}
}

// SetBotLogin changes the account the forge acts as.
func (f *Fake) SetBotLogin(login string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.botLogin = login
}

// SetWebhookSecret changes the secret ParseWebhook expects. An empty secret
// makes it reject every delivery.
func (f *Fake) SetWebhookSecret(secret string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.secret = secret
}

// SetClock sets the clock used for timestamps and credential expiry.
func (f *Fake) SetClock(now func() time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = now
}

// SetError makes the named forge.Forge method (GetRepo, CommitFiles,
// Check, ...) fail with err until it is cleared with a nil error. The method
// does nothing else while it fails.
func (f *Fake) SetError(method string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil {
		delete(f.failures, method)
		return
	}
	f.failures[method] = err
}

// AddRepo adds a repository whose default branch (DefaultBranch when
// defaultBranch is empty) has one commit with files, a map of path to
// content. Adding a path twice replaces the repository.
func (f *Fake) AddRepo(path, defaultBranch string, files map[string]string) forge.Repo {
	f.mu.Lock()
	defer f.mu.Unlock()
	if defaultBranch == "" {
		defaultBranch = DefaultBranch
	}
	id := forge.Repo{Forge: f.name, Path: path}
	web := "https://" + f.name + ".test/" + path
	r := &repo{
		info: forge.RepoInfo{
			Repo: id, DefaultBranch: defaultBranch, CloneURL: web + ".git", HTMLURL: web,
		},
		branches:   map[string]string{},
		commits:    map[string]*commit{},
		issues:     map[int]*forge.Issue{},
		comments:   map[int][]forge.Comment{},
		prs:        map[int]*forge.PullRequest{},
		diffs:      map[int]string{},
		perms:      map[string]forge.Permission{},
		protection: map[string]forge.Protection{},
		checks:     map[string]forge.ChecksState{},
		runs:       map[string][]forge.CheckRun{},
		reviews:    map[int][]forge.ReviewComment{},
		labels:     map[int][]labelEvent{},
	}
	tree := make(map[string]file, len(files))
	for p, content := range files {
		tree[p] = file{content: []byte(content), mode: "100644"}
	}
	r.branches[defaultBranch] = r.addCommit("", "initial commit", tree)
	f.repos[path] = r
	return id
}

// SetPrivate marks a repository private or public. New ones are public.
func (f *Fake) SetPrivate(repo forge.Repo, private bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mustRepo(repo).info.Private = private
}

// SeedCommit writes a commit as a person would: on any branch, without the
// kojo/* rule and without recording a Call. A branch that does not exist is
// created from the default branch first. It returns the commit's SHA.
func (f *Fake) SeedCommit(repo forge.Repo, branch, message string, changes []forge.FileChange) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.mustRepo(repo)
	if _, ok := r.branches[branch]; !ok {
		r.branches[branch] = r.branches[r.info.DefaultBranch]
	}
	sha, err := r.commitChanges(branch, message, changes)
	if err != nil {
		panic("forgetest: SeedCommit: " + err.Error())
	}
	return sha
}

// AddIssue adds an issue and returns its number. A zero Number gets the
// next free one; an empty State is open; an empty Author is "alice"; zero
// timestamps are now.
func (f *Fake) AddIssue(repo forge.Repo, issue forge.Issue) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.mustRepo(repo)
	return f.addIssue(r, issue)
}

func (f *Fake) addIssue(r *repo, issue forge.Issue) int {
	if issue.Number == 0 {
		issue.Number = r.lastNumber + 1
	}
	r.lastNumber = max(r.lastNumber, issue.Number)
	if issue.State == "" {
		issue.State = "open"
	}
	if issue.Author == "" {
		issue.Author = "alice"
	}
	if issue.CreatedAt.IsZero() {
		issue.CreatedAt = f.now()
	}
	if issue.UpdatedAt.IsZero() {
		issue.UpdatedAt = issue.CreatedAt
	}
	if issue.HTMLURL == "" {
		kind := "issues"
		if issue.IsPR {
			kind = "pull"
		}
		issue.HTMLURL = fmt.Sprintf("%s/%s/%d", r.info.HTMLURL, kind, issue.Number)
	}
	r.issues[issue.Number] = &issue
	return issue.Number
}

// AddComment adds a comment by author to an issue or pull request and
// returns it. It is not recorded as a Call.
func (f *Fake) AddComment(repo forge.Repo, number int, author, body string) forge.Comment {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.mustRepo(repo)
	if _, ok := r.issues[number]; !ok {
		panic(fmt.Sprintf("forgetest: AddComment: %s has no #%d", repo.Path, number))
	}
	return f.addComment(r, number, author, body)
}

func (f *Fake) addComment(r *repo, number int, author, body string) forge.Comment {
	r.lastID++
	c := forge.Comment{
		ID: fmt.Sprint(r.lastID), Author: author, Body: body, CreatedAt: f.now(),
		HTMLURL: fmt.Sprintf("%s#comment-%d", r.issues[number].HTMLURL, r.lastID),
	}
	r.comments[number] = append(r.comments[number], c)
	if c.CreatedAt.After(r.issues[number].UpdatedAt) {
		r.issues[number].UpdatedAt = c.CreatedAt
	}
	return c
}

// AddPR adds a pull request as a person would have opened it and returns
// its number. Head and Base must be branches (Base defaults to the default
// branch); a zero Number gets the next free one, shared with issues; an
// empty State is open; an empty Author is "alice". Zero timestamps are now,
// as for AddIssue; empty HeadSHA and BaseSHA are the heads of the branches.
// A merged pull request without MergedAt was merged when it was last
// updated, and one without MergeCommitSHA was merged at its head, as MergePR
// does.
func (f *Fake) AddPR(repo forge.Repo, pr forge.PullRequest) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.mustRepo(repo)
	if pr.Base == "" {
		pr.Base = r.info.DefaultBranch
	}
	for _, b := range []string{pr.Head, pr.Base} {
		if _, ok := r.branches[b]; !ok {
			panic(fmt.Sprintf("forgetest: AddPR: %s has no branch %q", repo.Path, b))
		}
	}
	if pr.Author == "" {
		pr.Author = "alice"
	}
	return f.addPR(r, pr)
}

func (f *Fake) addPR(r *repo, pr forge.PullRequest) int {
	if pr.State == "" {
		pr.State = "open"
	}
	if pr.HeadRepo == "" && !pr.Fork {
		pr.HeadRepo = r.info.Repo.Path
	}
	if pr.HeadSHA == "" {
		pr.HeadSHA = r.branches[pr.Head]
	}
	if pr.BaseSHA == "" {
		pr.BaseSHA = r.branches[pr.Base]
	}
	state := pr.State
	if state == "merged" {
		state = "closed"
	}
	// The times live on the issue side, which comments and updates move.
	pr.Number = f.addIssue(r, forge.Issue{
		Number: pr.Number, Title: pr.Title, Body: pr.Body, State: state, Author: pr.Author, IsPR: true,
		HTMLURL: pr.HTMLURL, CreatedAt: pr.CreatedAt, UpdatedAt: pr.UpdatedAt,
	})
	issue := r.issues[pr.Number]
	pr.HTMLURL = issue.HTMLURL
	pr.CreatedAt, pr.UpdatedAt = time.Time{}, time.Time{}
	pr.Merged = pr.State == "merged"
	switch {
	case !pr.Merged:
		pr.MergedAt, pr.MergeCommitSHA = time.Time{}, ""
	case pr.MergedAt.IsZero():
		pr.MergedAt = issue.UpdatedAt
	}
	if pr.Merged && pr.MergeCommitSHA == "" {
		pr.MergeCommitSHA = pr.HeadSHA
	}
	r.prs[pr.Number] = &pr
	return pr.Number
}

// ClosePR closes an open pull request without merging it, as a person does
// in the forge's interface. Its branch stays.
func (f *Fake) ClosePR(repo forge.Repo, number int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.mustRepo(repo)
	pr, ok := r.prs[number]
	if !ok {
		panic(fmt.Sprintf("forgetest: ClosePR: %s has no pull request #%d", repo.Path, number))
	}
	if sha, ok := r.branches[pr.Head]; ok && pr.State == forge.PROpen {
		pr.HeadSHA = sha
	}
	pr.State = forge.PRClosed
	r.issues[number].State = "closed"
	r.issues[number].UpdatedAt = f.now()
}

// labelEvent is one addition or removal of a label, as a forge's timeline
// records it.
type labelEvent struct {
	label string
	by    string
	added bool
}

// AddLabel puts label on an issue or pull request as the account by does
// in the forge's interface. Names are compared without case, as forges do.
// It is not recorded as a Call.
func (f *Fake) AddLabel(repo forge.Repo, number int, label, by string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.mustRepo(repo)
	issue := r.issues[number]
	if issue == nil {
		panic(fmt.Sprintf("forgetest: AddLabel: %s has no #%d", repo.Path, number))
	}
	if !slices.ContainsFunc(issue.Labels, func(l string) bool { return strings.EqualFold(l, label) }) {
		issue.Labels = append(issue.Labels, label)
	}
	r.labels[number] = append(r.labels[number], labelEvent{label: label, by: by, added: true})
}

// RemoveLabel takes label off an issue or pull request as the account by
// does. It is not recorded as a Call.
func (f *Fake) RemoveLabel(repo forge.Repo, number int, label, by string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.mustRepo(repo)
	issue := r.issues[number]
	if issue == nil {
		panic(fmt.Sprintf("forgetest: RemoveLabel: %s has no #%d", repo.Path, number))
	}
	issue.Labels = slices.DeleteFunc(issue.Labels, func(l string) bool { return strings.EqualFold(l, label) })
	r.labels[number] = append(r.labels[number], labelEvent{label: label, by: by})
}

// EditPR changes a pull request as a person or the forge would (closing
// it, replacing its head branch, marking it a fork), keeping its issue
// side's state in step. It is not recorded as a Call.
func (f *Fake) EditPR(repo forge.Repo, number int, edit func(*forge.PullRequest)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.mustRepo(repo)
	pr := r.prs[number]
	if pr == nil {
		panic(fmt.Sprintf("forgetest: EditPR: %s has no pull request #%d", repo.Path, number))
	}
	edit(pr)
	if issue := r.issues[number]; issue != nil {
		issue.State = pr.State
		if pr.State == forge.PRMerged {
			issue.State = forge.PRClosed
		}
	}
}

// SetDraft marks a pull request a draft, or ready for review, as a person
// does in the forge's interface.
func (f *Fake) SetDraft(repo forge.Repo, number int, draft bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mustRepo(repo).prs[number].Draft = draft
}

// SetPermission sets a user's access level on a repository. Users without
// one have forge.PermissionNone.
func (f *Fake) SetPermission(repo forge.Repo, user string, p forge.Permission) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mustRepo(repo).perms[strings.ToLower(user)] = p
}

// SetProtection sets the protection of a branch. Branches without one are
// unprotected.
func (f *Fake) SetProtection(repo forge.Repo, branch string, p forge.Protection) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mustRepo(repo).protection[branch] = p
}

// SetChecks sets the combined check state of a commit. Commits without one
// have forge.ChecksNone.
func (f *Fake) SetChecks(repo forge.Repo, sha string, state forge.ChecksState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mustRepo(repo).checks[sha] = state
}

// SetCheckRuns sets the checks of a commit, as CheckRuns lists them. It
// also sets the commit's combined state, as ChecksStatus combines it:
// failure if one failed, else pending if one is pending, else success.
func (f *Fake) SetCheckRuns(repo forge.Repo, sha string, runs []forge.CheckRun) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.mustRepo(repo)
	r.runs[sha] = slices.Clone(runs)
	state := forge.ChecksNone
	for _, c := range runs {
		switch {
		case c.State == forge.ChecksFailure:
			state = forge.ChecksFailure
		case c.State == forge.ChecksPending && state != forge.ChecksFailure:
			state = forge.ChecksPending
		case state == forge.ChecksNone:
			state = forge.ChecksSuccess
		}
	}
	r.checks[sha] = state
}

// AddReviewComment adds a comment to the review of a pull request: one on a
// line when Path is set, the text of a review when State is. An empty ID
// gets the next free one, an empty Author is "alice", and a zero CreatedAt
// is now. It is not recorded as a Call.
func (f *Fake) AddReviewComment(repo forge.Repo, number int, c forge.ReviewComment) forge.ReviewComment {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.mustRepo(repo)
	if c.ID == "" {
		r.lastID++
		c.ID = fmt.Sprint(r.lastID)
	}
	if c.Author == "" {
		c.Author = "alice"
	}
	if c.CreatedAt.IsZero() {
		c.CreatedAt = f.now()
	}
	r.reviews[number] = append(r.reviews[number], c)
	return c
}

// SetPRDiff sets what GetPRDiff returns for a pull request, instead of the
// diff the Fake computes.
func (f *Fake) SetPRDiff(repo forge.Repo, number int, diff string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mustRepo(repo).diffs[number] = diff
}

// Calls returns the successful CreateBranch, CommitFiles, OpenPR, UpdatePR,
// Comment and MergePR calls so far, in order. Refused and failed calls are
// not in it.
func (f *Fake) Calls() []Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// ResetCalls forgets the recorded calls and the call counts. The forge's
// state stays.
func (f *Fake) ResetCalls() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = nil
	f.counts = map[string]int{}
}

// CallCount is how many times the forge.Forge method was called, reads and
// failed calls included; "" counts every method. Name is not counted.
func (f *Fake) CallCount(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	if method != "" {
		return f.counts[method]
	}
	n := 0
	for _, c := range f.counts {
		n += c
	}
	return n
}

// Tally counts a call of the forge.Forge method that a wrapper of the Fake
// answered itself, so CallCount sees every call made through it.
func (f *Fake) Tally(method string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.counts[method]++
}

// Branch returns the commit a branch points at.
func (f *Fake) Branch(repo forge.Repo, name string) (sha string, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, found := f.repos[repo.Path]
	if !found {
		return "", false
	}
	sha, ok = r.branches[name]
	return sha, ok
}

// Files returns every file at ref (a branch, a commit SHA, or empty for the
// default branch) as a map of path to content. It is nil when the
// repository or the ref does not exist.
func (f *Fake) Files(repo forge.Repo, ref string) map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.repos[repo.Path]
	if !ok {
		return nil
	}
	c, err := r.resolve(ref)
	if err != nil {
		return nil
	}
	out := make(map[string]string, len(c.files))
	for p, file := range c.files {
		out[p] = string(file.content)
	}
	return out
}

// mustRepo is for seeding: a test that seeds a repository it never added
// has a bug worth a panic.
func (f *Fake) mustRepo(id forge.Repo) *repo {
	r, ok := f.repos[id.Path]
	if !ok {
		panic(fmt.Sprintf("forgetest: no repository %q: call AddRepo first", id.Path))
	}
	return r
}

// repo finds a repository for a forge.Forge call.
func (f *Fake) repo(id forge.Repo) (*repo, error) {
	r, ok := f.repos[id.Path]
	if !ok {
		return nil, fmt.Errorf("forgetest: repository %s: %w", id.Path, forge.ErrNotFound)
	}
	return r, nil
}

// failure counts a call of method and returns the error SetError planted
// for it. The caller holds f.mu.
func (f *Fake) failure(method string) error {
	f.counts[method]++
	return f.failures[method]
}

// addCommit stores a snapshot and returns its SHA: a hash of the parent,
// the message and the files, cut to the 40 hex digits of a git object ID.
func (r *repo) addCommit(parent, message string, files map[string]file) string {
	var b bytes.Buffer
	fmt.Fprintf(&b, "parent %s\nmessage %d %s\n", parent, len(message), message)
	for _, p := range slices.Sorted(maps.Keys(files)) {
		fmt.Fprintf(&b, "%s %s %d\n", files[p].mode, p, len(files[p].content))
		b.Write(files[p].content)
	}
	sum := sha256.Sum256(b.Bytes())
	sha := hex.EncodeToString(sum[:20])
	r.commits[sha] = &commit{sha: sha, parent: parent, message: message, files: files}
	return sha
}

// commitChanges applies changes on top of branch and moves it.
func (r *repo) commitChanges(branch, message string, changes []forge.FileChange) (string, error) {
	head, ok := r.branches[branch]
	if !ok {
		return "", fmt.Errorf("forgetest: branch %s: %w", branch, forge.ErrNotFound)
	}
	files := maps.Clone(r.commits[head].files)
	for _, c := range changes {
		if c.Delete {
			if _, ok := files[c.Path]; !ok {
				return "", fmt.Errorf("forgetest: cannot delete %s: it is not on %s", c.Path, branch)
			}
			delete(files, c.Path)
			continue
		}
		mode := "100644"
		if c.Mode == "100755" {
			mode = c.Mode
		}
		files[c.Path] = file{content: bytes.Clone(c.Content), mode: mode}
	}
	sha := r.addCommit(head, message, files)
	r.branches[branch] = sha
	return sha, nil
}

// resolve finds the commit of a branch, a refs/heads/ name or a SHA. An
// empty ref is the default branch.
func (r *repo) resolve(ref string) (*commit, error) {
	if ref == "" {
		ref = r.info.DefaultBranch
	}
	if sha, ok := r.branches[strings.TrimPrefix(ref, "refs/heads/")]; ok {
		return r.commits[sha], nil
	}
	if c, ok := r.commits[ref]; ok {
		return c, nil
	}
	return nil, fmt.Errorf("forgetest: ref %q: %w", ref, forge.ErrNotFound)
}
