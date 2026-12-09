package core

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/xavidop/kojo/internal/netguard"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// Sessions of an eval from a repository's own history (internal/eval,
// kojo eval --history). A merged pull request fixed an issue; the skill gets
// the issue at the commit before the fix and must not be able to see the
// fix in any way, or the number the eval reports means nothing:
//
//   - The workspace is fetched at the commit before the fix and nothing
//     else: no tags, no remote, no FETCH_HEAD. Every object in it is an
//     ancestor of that commit.
//   - The forge is reachable from the sandbox only while the core fetches.
//     Every other policy the session applies leaves out the forge's hosts
//     (and GitHub's content hosts) and its credential, whatever the kit
//     allows. Package registries the kit allows stay.
//   - The forge tools see the repository as it was when the fix was opened
//     (frozenForge): nothing created at or after that moment, never the
//     fix's pull request, and the issue still open.
//   - Team memory saved at or after that moment is not searched, and the
//     repository's AGENTS.md and .factory/memory are read from the
//     workspace, not from the default branch.
//
// A history request is always a dry run: nothing is pushed or posted.
//
// A check session (HistoryRequest.Check) calls no model. It validates a
// case (the fix's tests fail without the fix and pass with it) or scores
// another session's change with the fix's tests. Its workspace is not shown
// to any model, so it fetches the fix as well.

// historyTestTimeout bounds one run of the operator's test command.
const historyTestTimeout = 30 * time.Minute

// historyOutputBytes is how much of a test run's output a check keeps.
const historyOutputBytes = 4000

// checkHistory validates a history request at intake: what it must carry,
// and that it can do nothing but a dry run of one skill.
func checkHistory(req *store.Request) error {
	h := req.History
	if h == nil {
		return nil
	}
	switch {
	case !req.DryRun:
		return errors.New("a history eval session is always a dry run")
	case req.Repo == "" || req.Skill == "":
		return errors.New("a history eval session names a repository and a skill")
	case !req.Actor.Trusted:
		return errors.New("a history eval session is started by a trusted operator")
	case h.FixPR <= 0 || !isSHA(h.FixSHA):
		return errors.New("a history eval session names the fix's pull request and its commit")
	case h.Cutoff.IsZero():
		return errors.New("a history eval session has a cutoff")
	case h.BaseSHA != "" && !isSHA(h.BaseSHA), h.PRBaseSHA != "" && !isSHA(h.PRBaseSHA):
		return errors.New("a history eval session names commits by their full SHA")
	case len(req.Inputs) > 0 || req.DraftID != "":
		return errors.New("a history eval session takes no inputs and no draft")
	}
	if c := h.Check; c != nil {
		switch {
		case strings.TrimSpace(c.TestCmd) == "":
			return errors.New("a history check needs the test command")
		case len(c.Tests) == 0:
			return errors.New("a history check needs the fix's test files")
		case c.ResultOf != "" && h.BaseSHA == "":
			return errors.New("scoring a result needs the commit before the fix")
		}
		for _, p := range append(slices.Clone(c.Tests), c.Code...) {
			if !safeHistoryPath(p) {
				return fmt.Errorf("path %q cannot be passed to git safely", p)
			}
		}
		return nil
	}
	if h.BaseSHA == "" {
		return errors.New("a history eval session names the commit before the fix")
	}
	return nil
}

func isSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// safeHistoryPath reports whether a repository path can be handed to git
// one per line: relative, clean, no control characters, and not starting
// with a quote (git would unquote it).
func safeHistoryPath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "\"") || strings.ContainsAny(p, "\x00\n\r") {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." || seg == ".git" {
			return false
		}
	}
	return true
}

// historyOf is the history part of the session's request, nil for any
// other session.
func (r *run) historyOf() *store.HistoryRequest { return r.ses.Request.History }

// ---- Egress ----

// forgeDomains are the domains through which a sandbox could read the
// repository at any commit: the clone URL's host and, for GitHub, the hosts
// it serves file contents from.
func forgeDomains(cloneURL string) []string {
	u, err := url.Parse(cloneURL)
	if err != nil || u.Hostname() == "" {
		return nil
	}
	host := netguard.LowerASCII(u.Hostname())
	out := []string{host}
	if host == "github.com" {
		out = append(out, "githubusercontent.com")
	}
	return out
}

// reaches reports whether an egress allowlist entry ("host" or
// "*.domain") lets a request through to domain or one of its subdomains.
// Entries are compared with A to Z lower-cased (netguard.LowerASCII), and
// one that holds a byte outside ASCII or a '%' counts as reaching it: it is
// dropped rather than matched by a rule it was not written for.
func reaches(entry, domain string) bool {
	entry = netguard.LowerASCII(strings.TrimSpace(entry))
	if !netguard.ASCIIHost(entry) {
		return true
	}
	if host, _, err := net.SplitHostPort(entry); err == nil {
		entry = host // on any port
	}
	base, wildcard := strings.CutPrefix(entry, "*.")
	under := func(sub, parent string) bool { return sub == parent || strings.HasSuffix(sub, "."+parent) }
	return under(base, domain) || (wildcard && under(domain, base))
}

// withoutForge is a policy with nothing that reaches the forge: no
// allowlist entry that reaches its domains, and not its credential.
func withoutForge(p sandbox.Policy, cloneURL, forgeName string) sandbox.Policy {
	domains := forgeDomains(cloneURL)
	out := sandbox.Policy{}
	for _, h := range p.EgressAllow {
		if !slices.ContainsFunc(domains, func(d string) bool { return reaches(h, d) }) {
			out.EgressAllow = append(out.EgressAllow, h)
		}
	}
	for _, c := range p.Credentials {
		if c.Name != forgeName {
			out.Credentials = append(out.Credentials, c)
		}
	}
	return out
}

// offForge is a run's own addition to a policy (an engine's or a command
// server's egress and credentials) as a history session may have it: hosts
// that reach the forge are dropped, and so is a credential left with no
// host. Any other session keeps all of it.
func (r *run) offForge(hosts []string, creds ...sandbox.CredentialRef) ([]string, []sandbox.CredentialRef) {
	if r.historyOf() == nil {
		return hosts, creds
	}
	domains := forgeDomains(r.st.CloneURL)
	keep := func(h string) bool {
		return !slices.ContainsFunc(domains, func(d string) bool { return reaches(h, d) })
	}
	var outCreds []sandbox.CredentialRef
	for _, c := range creds {
		c.Hosts = slices.DeleteFunc(slices.Clone(c.Hosts), func(h string) bool { return !keep(h) })
		if len(c.Hosts) > 0 {
			outCreds = append(outCreds, c)
		}
	}
	return slices.DeleteFunc(slices.Clone(hosts), func(h string) bool { return !keep(h) }), outCreds
}

// historyPolicy is the policy of a skill in a history session: its kit's,
// without the forge.
func (r *run) historyPolicy(sk *skills.Skill) sandbox.Policy {
	forgeName, _, _ := strings.Cut(r.ses.Repo, "/")
	return withoutForge(sk.Policy(), r.st.CloneURL, forgeName)
}

// historyFetchPolicy is what the sandbox may reach while the core fetches
// the commits of a history session: the repository's git host, with the
// forge's read-only clone credential, and nothing else.
func (r *run) historyFetchPolicy() sandbox.Policy {
	u, err := url.Parse(r.st.CloneURL)
	if err != nil || u.Hostname() == "" {
		return sandbox.Policy{}
	}
	forgeName, _, _ := strings.Cut(r.ses.Repo, "/")
	return sandbox.Policy{
		EgressAllow: []string{sandbox.EgressHost(u)},
		Credentials: []sandbox.CredentialRef{{Name: forgeName, Hosts: []string{sandbox.EgressHost(u)}, Scope: "contents:read"}},
	}
}

// withHistoryCredentials adds the clone credential to the ones a history
// session's sandbox is created with: some drivers (sbx) cannot add a
// credential route later, and the fetch needs it.
func (r *run) withHistoryCredentials(creds []sandbox.CredentialRef) []sandbox.CredentialRef {
	if r.historyOf() == nil {
		return creds
	}
	for _, c := range r.historyFetchPolicy().Credentials {
		i := slices.IndexFunc(creds, func(x sandbox.CredentialRef) bool { return x.Name == c.Name })
		if i < 0 {
			creds = append(creds, c)
			continue
		}
		for _, h := range c.Hosts {
			if !contains(creds[i].Hosts, h) {
				creds[i].Hosts = append(append([]string{}, creds[i].Hosts...), h)
			}
		}
	}
	return creds
}

// ---- The workspace ----

// fetchReplayScript puts the commit before the fix into the workspace and
// nothing else: no tags, no remote to fetch from later, no FETCH_HEAD.
const fetchReplayScript = `set -e
git init -q .
` + identity + `
git fetch -q --no-tags --depth 50 "$KOJO_CLONE_URL" "$KOJO_BASE_SHA"
git checkout -q -B kojo-work FETCH_HEAD
rm -f .git/FETCH_HEAD
git rev-parse HEAD`

// fetchCheckScript fetches the fix (with its parents when validating) and
// the commit before it (or the pull request's base, the fallback), under
// local refs a check reads from.
const fetchCheckScript = `set -e
git init -q .
` + identity + `
git fetch -q --no-tags --depth "$KOJO_FIX_DEPTH" "$KOJO_CLONE_URL" "$KOJO_FIX_SHA"
git update-ref refs/kojo/fix FETCH_HEAD
if [ -n "$KOJO_BASE_SHA" ]; then
  if git fetch -q --no-tags --depth 1 "$KOJO_CLONE_URL" "$KOJO_BASE_SHA"; then
    git update-ref refs/kojo/base FETCH_HEAD
  elif [ -n "$KOJO_BASE_REQUIRED" ]; then
    exit 1
  fi
fi
rm -f .git/FETCH_HEAD`

// cloneHistory prepares the workspace of a history session. While it
// fetches, the sandbox's policy is the fetch policy alone; the skill's
// policy without the forge is applied again before anything else runs.
func (r *run) cloneHistory(ctx context.Context, sb sandbox.Sandbox) (err error) {
	h := r.historyOf()
	sk, ok := r.set.Skills[r.ses.Request.Skill]
	if !ok {
		return permanent("skill %q is not available for %s", r.ses.Request.Skill, r.ses.Repo)
	}
	if err := sb.ApplyPolicy(ctx, r.historyFetchPolicy()); err != nil {
		return fmt.Errorf("apply sandbox policy: %w", err)
	}
	defer func() {
		if perr := sb.ApplyPolicy(ctx, r.historyPolicy(sk)); perr != nil && err == nil {
			err = fmt.Errorf("apply sandbox policy: %w", perr)
		}
	}()
	if h.Check != nil {
		env := map[string]string{"KOJO_CLONE_URL": r.st.CloneURL, "KOJO_FIX_SHA": h.FixSHA, "KOJO_FIX_DEPTH": "2", "KOJO_BASE_SHA": h.PRBaseSHA}
		if h.Check.ResultOf != "" {
			env["KOJO_FIX_DEPTH"], env["KOJO_BASE_SHA"], env["KOJO_BASE_REQUIRED"] = "1", h.BaseSHA, "1"
		}
		if _, err := sh(ctx, sb, fetchCheckScript, env, 0); err != nil {
			return permanent("fetch the fix of %s: %w", r.ses.Repo, err)
		}
		return nil
	}
	out, err := sh(ctx, sb, fetchReplayScript, map[string]string{"KOJO_CLONE_URL": r.st.CloneURL, "KOJO_BASE_SHA": h.BaseSHA}, 0)
	if err != nil {
		return permanent("fetch %s at the commit before the fix: %w", r.ses.Repo, err)
	}
	head := lastLine(out)
	if head != h.BaseSHA {
		return permanent("the workspace is at %s, not at the commit before the fix %s", head, h.BaseSHA)
	}
	r.st.BaseSHA = head
	r.readKnowledge(ctx, sb)
	return nil
}

// knowledgeScript prints .factory/memory as the resolver would put it into
// a prompt, from the workspace.
const knowledgeScript = `[ -d .factory/memory ] || exit 0
find .factory/memory -type f | LC_ALL=C sort | while IFS= read -r f; do
  printf '## %s\n\n' "${f#.factory/memory/}"
  cat "$f"
  printf '\n\n'
done`

// forgetLaterKnowledge drops what the skill resolver read from the default
// branch as it is today: a history session gets the repository's AGENTS.md
// and .factory/memory from its workspace, at the commit before the fix
// (readKnowledge).
func (r *run) forgetLaterKnowledge() {
	if r.historyOf() != nil && r.set != nil {
		r.set.AgentsMD, r.set.Knowledge, r.set.MemoryFiles = "", "", nil
	}
}

func (r *run) readKnowledge(ctx context.Context, sb sandbox.Sandbox) {
	r.set.AgentsMD, r.set.Knowledge, r.set.MemoryFiles = "", "", nil
	if b, _, err := readFile(ctx, sb, "AGENTS.md", maxFileBytes); err == nil {
		r.set.AgentsMD = clip(string(b), 24<<10)
	}
	if out, err := sh(ctx, sb, knowledgeScript, nil, 32<<10); err == nil {
		r.set.Knowledge = clip(strings.TrimSpace(out), 24<<10)
	}
}

// ---- Memory ----

// historyMemoryK is how many memories a history session asks for, so that
// k remain after the later ones are left out.
func (r *run) historyMemoryK(k int) int {
	if r.historyOf() == nil {
		return k
	}
	return 4 * k
}

// beforeCutoff leaves out the memories saved at or after the cutoff of a
// history session, and keeps at most k.
func (r *run) beforeCutoff(hits []store.Memory, k int) []store.Memory {
	h := r.historyOf()
	if h == nil {
		return hits
	}
	out := hits[:0:0]
	for _, m := range hits {
		if m.CreatedAt.Before(h.Cutoff) && len(out) < k {
			out = append(out, m)
		}
	}
	return out
}

// ---- The forge ----

// frozen is the forge the tools of a history session see.
func (r *run) frozen(f forge.Forge) forge.Forge {
	h := r.historyOf()
	if h == nil {
		return f
	}
	return &frozenForge{Forge: f, issue: r.ses.Request.Number, fixPR: h.FixPR, cutoff: h.Cutoff, base: h.BaseSHA}
}

// frozenForge is a forge as it was at a moment of its history, for the
// tools of a history session: nothing created at or after cutoff, never
// the fix's pull request, the issue the case is about still open, and no
// writes. What the forge only reports as it is now (the state of another
// issue, a pull request that was still open) is shown as now, except that
// a pull request merged at or after cutoff is shown open, and its diff,
// which may have changed since, is not shown.
type frozenForge struct {
	forge.Forge
	issue, fixPR int
	cutoff       time.Time
	base         string
}

var errFrozen = errors.New("a history eval session reads the forge as it was and writes nothing")

func (f *frozenForge) hidden(n int, created time.Time) bool {
	return n == f.fixPR || created.IsZero() || !created.Before(f.cutoff)
}

func (f *frozenForge) notFound(repo forge.Repo, n int) error {
	return fmt.Errorf("%s#%d: %w", repo.Path, n, forge.ErrNotFound)
}

func (f *frozenForge) clamp(t time.Time) time.Time {
	if t.Before(f.cutoff) {
		return t
	}
	return f.cutoff.Add(-time.Second)
}

func (f *frozenForge) issueView(is forge.Issue) forge.Issue {
	is.UpdatedAt = f.clamp(is.UpdatedAt)
	if is.Number == f.issue {
		is.State = "open"
	}
	return is
}

// shift moves a Since the tools measured from now to the same distance
// before the cutoff.
func (f *frozenForge) shift(since time.Time) time.Time {
	if since.IsZero() {
		return since
	}
	return f.cutoff.Add(-time.Since(since))
}

func (f *frozenForge) GetIssue(ctx context.Context, repo forge.Repo, number int) (*forge.Issue, error) {
	if number == f.fixPR {
		return nil, f.notFound(repo, number)
	}
	is, err := f.Forge.GetIssue(ctx, repo, number)
	if err != nil {
		return nil, err
	}
	if number != f.issue && f.hidden(number, is.CreatedAt) {
		return nil, f.notFound(repo, number)
	}
	v := f.issueView(*is)
	return &v, nil
}

func (f *frozenForge) ListIssues(ctx context.Context, repo forge.Repo, opts forge.ListIssuesOptions) ([]forge.Issue, error) {
	want := opts.State
	if want == "" {
		want = "open"
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	since := f.shift(opts.Since)
	list, err := f.Forge.ListIssues(ctx, repo, forge.ListIssuesOptions{State: "all", Labels: opts.Labels, Since: since, Limit: min(max(4*limit, 100), 400)})
	if err != nil {
		return nil, err
	}
	var out []forge.Issue
	for _, is := range list {
		if is.Number != f.issue && f.hidden(is.Number, is.CreatedAt) {
			continue
		}
		v := f.issueView(is)
		if (want != "all" && v.State != want) || v.UpdatedAt.Before(since) {
			continue
		}
		if out = append(out, v); len(out) == limit {
			break
		}
	}
	return out, nil
}

func (f *frozenForge) ListComments(ctx context.Context, repo forge.Repo, number int) ([]forge.Comment, error) {
	if number == f.fixPR {
		return nil, f.notFound(repo, number)
	}
	if number != f.issue {
		is, err := f.Forge.GetIssue(ctx, repo, number)
		if err != nil {
			return nil, err
		}
		if f.hidden(number, is.CreatedAt) {
			return nil, f.notFound(repo, number)
		}
	}
	list, err := f.Forge.ListComments(ctx, repo, number)
	if err != nil {
		return nil, err
	}
	var out []forge.Comment
	for _, c := range list {
		if !c.CreatedAt.IsZero() && c.CreatedAt.Before(f.cutoff) {
			out = append(out, c)
		}
	}
	return out, nil
}

// prView is a pull request as it was at the cutoff, or false when it did
// not exist yet (or is the fix).
func (f *frozenForge) prView(pr forge.PullRequest) (forge.PullRequest, bool) {
	if f.hidden(pr.Number, pr.CreatedAt) {
		return forge.PullRequest{}, false
	}
	switch {
	case pr.Merged && !pr.MergedAt.IsZero() && pr.MergedAt.Before(f.cutoff):
	case pr.State == forge.PRClosed && !pr.Merged && pr.UpdatedAt.Before(f.cutoff):
		// Closed, and nothing happened to it after the cutoff.
	default:
		pr.State, pr.Merged, pr.MergedAt, pr.MergeCommitSHA = forge.PROpen, false, time.Time{}, ""
	}
	pr.UpdatedAt = f.clamp(pr.UpdatedAt)
	return pr, true
}

func (f *frozenForge) ListPullRequests(ctx context.Context, repo forge.Repo, opts forge.ListPullRequestsOptions) ([]forge.PullRequest, error) {
	want := opts.State
	if want == "" {
		want = forge.PROpen
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	since := f.shift(opts.Since)
	list, err := f.Forge.ListPullRequests(ctx, repo, forge.ListPullRequestsOptions{State: forge.PRAll, Since: since,
		Limit: min(max(4*limit, 100), 400), WithBaseSHA: opts.WithBaseSHA})
	if err != nil {
		return nil, err
	}
	var out []forge.PullRequest
	for _, pr := range list {
		v, ok := f.prView(pr)
		if !ok || (want != forge.PRAll && v.State != want) || v.UpdatedAt.Before(since) {
			continue
		}
		if out = append(out, v); len(out) == limit {
			break
		}
	}
	return out, nil
}

func (f *frozenForge) GetPR(ctx context.Context, repo forge.Repo, number int) (*forge.PullRequest, error) {
	if number == f.fixPR {
		return nil, f.notFound(repo, number)
	}
	pr, err := f.Forge.GetPR(ctx, repo, number)
	if err != nil {
		return nil, err
	}
	v, ok := f.prView(*pr)
	if !ok {
		return nil, f.notFound(repo, number)
	}
	return &v, nil
}

func (f *frozenForge) GetPRDiff(ctx context.Context, repo forge.Repo, number int) (string, error) {
	pr, err := f.GetPR(ctx, repo, number)
	if err != nil {
		return "", err
	}
	if !pr.Merged {
		return "", fmt.Errorf("pull request #%d was not merged at this point of the repository's history: its diff today is not the one it had then", number)
	}
	return f.Forge.GetPRDiff(ctx, repo, number)
}

// ListReviewComments is the review of a pull request that existed then, as
// far as it was written then.
func (f *frozenForge) ListReviewComments(ctx context.Context, repo forge.Repo, number int) ([]forge.ReviewComment, error) {
	if _, err := f.GetPR(ctx, repo, number); err != nil {
		return nil, err
	}
	list, err := f.Forge.ListReviewComments(ctx, repo, number)
	if err != nil {
		return nil, err
	}
	var out []forge.ReviewComment
	for _, c := range list {
		if !c.CreatedAt.IsZero() && c.CreatedAt.Before(f.cutoff) {
			out = append(out, c)
		}
	}
	return out, nil
}

// LabelAddedBy knows no adder: the forge reports labels as they are now,
// after the cutoff, so a history eval sees no label history.
func (f *frozenForge) LabelAddedBy(context.Context, forge.Repo, int, string) (string, error) {
	return "", nil
}

// CheckRuns is refused: the forge reports a commit's checks as they are
// now, which is not what they were.
func (f *frozenForge) CheckRuns(context.Context, forge.Repo, string) ([]forge.CheckRun, error) {
	return nil, errors.New("a history eval session does not read checks: the forge reports them as they are now")
}

func (f *frozenForge) GetFile(ctx context.Context, repo forge.Repo, ref, p string) ([]byte, error) {
	if ref != f.base || f.base == "" {
		return nil, errFrozen
	}
	return f.Forge.GetFile(ctx, repo, ref, p)
}

func (f *frozenForge) ListFiles(ctx context.Context, repo forge.Repo, ref, dir string) ([]string, error) {
	if ref != f.base || f.base == "" {
		return nil, errFrozen
	}
	return f.Forge.ListFiles(ctx, repo, ref, dir)
}

func (f *frozenForge) Comment(context.Context, forge.Repo, int, string) (*forge.Comment, error) {
	return nil, errFrozen
}

func (f *frozenForge) CreateBranch(context.Context, forge.Repo, string, string) error {
	return errFrozen
}

func (f *frozenForge) CommitFiles(context.Context, forge.Repo, string, string, []forge.FileChange) (string, error) {
	return "", errFrozen
}

func (f *frozenForge) OpenPR(context.Context, forge.Repo, forge.PRRequest) (*forge.PullRequest, error) {
	return nil, errFrozen
}

func (f *frozenForge) UpdatePR(context.Context, forge.Repo, int, string, string) error {
	return errFrozen
}

func (f *frozenForge) MergePR(context.Context, forge.Repo, int, string, string) error {
	return errFrozen
}

// ---- Check sessions ----

// historyCheck runs a check session: no model, the operator's test command
// against the fix or against another session's change.
func (r *run) historyCheck(ctx context.Context) error {
	if err := r.load(ctx); err != nil {
		return err
	}
	req := r.ses.Request
	h := req.History
	sk, ok := r.set.Skills[req.Skill]
	if !ok {
		return permanent("skill %q is not available for %s%s", req.Skill, req.Repo, r.problemsFor(req.Skill))
	}
	// The check runs in the skill's own image, with its kit setup, so the
	// test command finds what the skill's sessions find.
	sb, err := r.sandboxFor(ctx, "", sk)
	if err != nil {
		return err
	}
	out := &store.HistoryOutcome{}
	res := &store.SessionResult{Outcome: outcomeDryRun, Outputs: map[string]string{}, History: out}
	r.ses.Result = res
	var verdict string
	if h.Check.ResultOf == "" {
		verdict, err = r.validateFix(ctx, sb, sk, out)
	} else {
		verdict, err = r.scoreResult(ctx, sb, sk, out)
	}
	if err != nil {
		r.ses.Result = nil
		return err
	}
	res.Passed = verdict == ""
	res.Summary = firstNonEmpty(verdict, "The check held.")
	r.st.Failure = verdict
	r.st.BaseSHA = out.BaseSHA
	r.save(ctx)
	return nil
}

// validateFix finds the commit before the fix and checks the case: with
// only the fix's test changes the test command fails, with the whole fix
// it passes. A case that does not hold gets the reason as verdict; err is
// for a check that could not run.
func (r *run) validateFix(ctx context.Context, sb sandbox.Sandbox, sk *skills.Skill, out *store.HistoryOutcome) (string, error) {
	h := r.historyOf()
	c := h.Check
	list, err := sh(ctx, sb, `git rev-list --parents -n 1 refs/kojo/fix`, nil, 0)
	if err != nil {
		return "", fmt.Errorf("read the fix's parents: %w", err)
	}
	parents := strings.Fields(lastLine(list))
	if len(parents) == 0 || parents[0] != h.FixSHA {
		return "", permanent("the fetch did not bring the fix %s", h.FixSHA)
	}
	_, done := r.step(ctx, "", store.StepExec, "find the commit before the fix", map[string]any{"fix": h.FixSHA, "parents": parents[1:], "pr_base": h.PRBaseSHA})
	base, why, err := r.commitBefore(ctx, sb, parents, append(slices.Clone(c.Tests), c.Code...))
	done(map[string]any{"base": base, "why": why}, err)
	if err != nil {
		return "", err
	}
	if base == "" {
		return why, nil
	}
	out.BaseSHA = base

	// The commit before the fix must not have its change already.
	changed, err := changedBetween(ctx, sb, base, "refs/kojo/fix")
	if err != nil {
		return "", err
	}
	if !slices.ContainsFunc(c.Code, func(p string) bool { return changed[p] }) {
		return "the commit before the fix already has its change", nil
	}
	if _, err := sh(ctx, sb, `git checkout -q -B kojo-work "$KOJO_BASE"`, map[string]string{"KOJO_BASE": base}, 0); err != nil {
		return "", fmt.Errorf("check out the commit before the fix: %w", err)
	}
	tests := only(c.Tests, changed)
	if len(tests) == 0 {
		return "the fix changes no test file against the commit before it", nil
	}
	if err := r.runSetup(ctx, "", sb, sk); err != nil {
		return "", err
	}

	if err := restoreFrom(ctx, sb, "refs/kojo/fix", tests); err != nil {
		return "", err
	}
	before, err := r.runTests(ctx, sb, "the commit before the fix with the fix's tests", out)
	if err != nil {
		return "", err
	}
	if before.ExitCode == 0 && !before.TimedOut {
		return "the fix's tests pass without the fix", nil
	}
	// Back to the commit before the fix for those files only: what the kit
	// setup did to the workspace stays.
	if err := restoreFrom(ctx, sb, base, tests); err != nil {
		return "", err
	}
	if err := restoreFrom(ctx, sb, "refs/kojo/fix", only(append(slices.Clone(c.Tests), c.Code...), changed)); err != nil {
		return "", err
	}
	after, err := r.runTests(ctx, sb, "the commit before the fix with the whole fix", out)
	if err != nil {
		return "", err
	}
	if after.ExitCode != 0 || after.TimedOut {
		return fmt.Sprintf("the fix's tests do not pass with the whole fix (%s)", exitText(after)), nil
	}
	return "", nil
}

// commitBefore decides which commit is the state before the fix. A merge
// commit's first parent is. A single-parent commit's parent is when that
// commit changed exactly the pull request's files (a squash, or a rebase of
// one commit); otherwise the fix landed as several commits (a rebase) and
// the pull request's base is the commit it was made against. An empty base
// comes with the reason the case cannot be used.
func (r *run) commitBefore(ctx context.Context, sb sandbox.Sandbox, parents, files []string) (base, why string, err error) {
	h := r.historyOf()
	switch {
	case len(parents) >= 3:
		return parents[1], "merge commit: its first parent", nil
	case len(parents) == 2:
		changed, err := changedBetween(ctx, sb, parents[1], "refs/kojo/fix")
		if err != nil {
			return "", "", err
		}
		same := len(changed) == len(files)
		for _, f := range files {
			same = same && changed[f]
		}
		if same {
			return parents[1], "single commit with the pull request's files: its parent", nil
		}
	}
	if h.PRBaseSHA == "" {
		return "", "the fix landed as several commits and the forge reports no base for its pull request", nil
	}
	if _, err := sh(ctx, sb, `git cat-file -e refs/kojo/base^{commit}`, nil, 0); err != nil {
		return "", "the fix landed as several commits and its pull request's base could not be fetched", nil
	}
	return h.PRBaseSHA, "several commits: the pull request's base", nil
}

// changedBetween lists the paths that differ between two commits.
func changedBetween(ctx context.Context, sb sandbox.Sandbox, a, b string) (map[string]bool, error) {
	out, err := sh(ctx, sb, `git diff --no-renames --name-only -z "$KOJO_A" "$KOJO_B"`, map[string]string{"KOJO_A": a, "KOJO_B": b}, 4<<20)
	if err != nil {
		return nil, fmt.Errorf("compare %s with %s: %w", a, b, err)
	}
	set := map[string]bool{}
	for _, p := range strings.Split(out, "\x00") {
		if p != "" {
			set[p] = true
		}
	}
	return set, nil
}

// only keeps the paths that are in set.
func only(paths []string, set map[string]bool) []string {
	var out []string
	for _, p := range paths {
		if set[p] {
			out = append(out, p)
		}
	}
	return out
}

// restoreFrom gives paths the content they have in a commit: written,
// replaced, or removed when the commit does not have them. Paths travel one
// per line, as literal pathspecs.
func restoreFrom(ctx context.Context, sb sandbox.Sandbox, source string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	_, err := sh(ctx, sb, `printf '%s\n' "$KOJO_PATHS" | git restore --source="$KOJO_SOURCE" --staged --worktree --pathspec-from-file=-`,
		map[string]string{"KOJO_PATHS": strings.Join(paths, "\n"), "KOJO_SOURCE": source, "GIT_LITERAL_PATHSPECS": "1"}, 0)
	if err != nil {
		return fmt.Errorf("write the files of %s: %w", source, err)
	}
	return nil
}

// runTests runs the operator's test command once, records it as a step and
// in out. The fix's test files are in KOJO_HIDDEN_TESTS, one per line.
func (r *run) runTests(ctx context.Context, sb sandbox.Sandbox, what string, out *store.HistoryOutcome) (store.TestRun, error) {
	c := r.historyOf().Check
	_, done := r.step(ctx, "", store.StepExec, "test command", map[string]any{"command": c.TestCmd, "what": what})
	env := map[string]string{"KOJO_HIDDEN_TESTS": strings.Join(c.Tests, "\n")}
	for k, v := range gitEnv {
		env[k] = v
	}
	started := time.Now()
	res, err := sb.Exec(ctx, sandbox.ExecRequest{Script: c.TestCmd, Dir: sandbox.WorkspacePath, Env: env,
		Timeout: historyTestTimeout, MaxOutput: 64 << 10})
	if err != nil {
		done(nil, err)
		return store.TestRun{}, fmt.Errorf("run the test command: %w", err)
	}
	run := store.TestRun{What: what, ExitCode: res.ExitCode, TimedOut: res.TimedOut, Seconds: time.Since(started).Seconds(),
		Output: tail(strings.TrimSpace(res.Stdout+"\n"+res.Stderr), historyOutputBytes)}
	out.Runs = append(out.Runs, run)
	done(map[string]any{"exit_code": res.ExitCode, "timed_out": res.TimedOut, "output": run.Output}, nil)
	return run, nil
}

func exitText(t store.TestRun) string {
	if t.TimedOut {
		return fmt.Sprintf("timed out after %s", historyTestTimeout)
	}
	return fmt.Sprintf("exit %d", t.ExitCode)
}

// tail is the end of s, at most n bytes after the mark, starting on a
// character boundary.
func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := len(s) - n
	for cut < len(s) && !utf8.RuneStart(s[cut]) {
		cut++
	}
	return "…" + s[cut:]
}

// scoreResult rebuilds the result of another session of the case at the
// commit before the fix (only its change carries over, not what else its
// sandbox held), writes the fix's version of its test files over it, and
// runs the test command. The verdict is empty when the tests pass.
func (r *run) scoreResult(ctx context.Context, sb sandbox.Sandbox, sk *skills.Skill, out *store.HistoryOutcome) (string, error) {
	h := r.historyOf()
	c := h.Check
	scored, err := r.e.Store.GetSession(ctx, c.ResultOf)
	if err != nil {
		return "", permanent("the session to score, %s: %w", c.ResultOf, err)
	}
	if scored.Request.History == nil || scored.Request.History.FixSHA != h.FixSHA || scored.Repo != r.ses.Repo {
		return "", permanent("session %s is not a session of this case", c.ResultOf)
	}
	out.BaseSHA = h.BaseSHA
	if _, err := sh(ctx, sb, `git checkout -q -B kojo-work refs/kojo/base`, nil, 0); err != nil {
		return "", fmt.Errorf("check out the commit before the fix: %w", err)
	}
	// The change first: in the session it was made after the kit setup ran,
	// so it may hold what the setup changed.
	if patch := resultPatch(scored); patch != "" {
		_, done := r.step(ctx, "", store.StepExec, "apply the result", map[string]any{"session": c.ResultOf, "bytes": len(patch)})
		err := sb.CopyIn(ctx, sandbox.WorkspacePath, tarFile(".git/kojo-result.patch", []byte(patch), 0o644))
		if err == nil {
			_, err = sh(ctx, sb, `git apply --index --whitespace=nowarn .git/kojo-result.patch && rm -f .git/kojo-result.patch`, nil, 0)
		}
		done(nil, err)
		if err != nil {
			return "", permanent("the result of session %s does not apply to the commit before the fix: %w", c.ResultOf, err)
		}
	}
	if err := r.runSetup(ctx, "", sb, sk); err != nil {
		return "", err
	}
	changed, err := changedBetween(ctx, sb, "refs/kojo/base", "refs/kojo/fix")
	if err != nil {
		return "", err
	}
	if err := restoreFrom(ctx, sb, "refs/kojo/fix", only(c.Tests, changed)); err != nil {
		return "", err
	}
	run, err := r.runTests(ctx, sb, "the result with the fix's tests", out)
	if err != nil {
		return "", err
	}
	if run.ExitCode != 0 || run.TimedOut {
		return fmt.Sprintf("the fix's tests fail on the result (%s)", exitText(run)), nil
	}
	return "", nil
}

// resultPatch is the change a session produced, as a patch git applies.
func resultPatch(ses *store.Session) string {
	if ses.Result == nil || strings.TrimSpace(ses.Result.Diff) == "" {
		return ""
	}
	p := ses.Result.Diff
	if !strings.HasSuffix(p, "\n") {
		p += "\n"
	}
	return p
}
