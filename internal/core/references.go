package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// Reference repositories.
//
// A session works on one repository. A request may name others to read
// next to it: the request input "reference.<name>" holds a repository, and
// optionally the pull request, the ref or the commit range of it that the
// work is about. The core clones each one into .kojo/refs/<name> of the
// workspace, a directory git ignores and the core leaves out of every diff,
// so nothing of a reference repository can end up in the session's pull
// request.
//
// Who may name one is decided before anything is queued (checkReferences):
// the request must be trusted and the repository must be enabled, so kōjō
// reads no repository it was not given. The clone credential is the
// reference repository's own, issued by its forge adapter like the
// session's, and it is in the proxy only while the core's clone runs.

const (
	// referencesDir is where reference repositories go, relative to the
	// workspace. Paths under it never appear in a diff (diffSince).
	referencesDir = ".kojo/refs"
	// referenceInput is the prefix of the request inputs that name a
	// reference repository: "reference.source".
	referenceInput = "reference."
	// fixtureReferencesInput names the fixture directory that holds an eval
	// case's reference repositories. Only in-process callers can set a
	// KOJO_ input.
	fixtureReferencesInput = "KOJO_FIXTURE_REFERENCES"
	// maxReferences bounds the reference repositories of one session.
	maxReferences = 4
	// mentionReferenceName is the name of the reference a mention or a
	// merge follow-up attaches.
	mentionReferenceName = "source"
)

// notReferences is the git pathspec of the core's own diffs of the session's
// repository: the whole workspace but the reference repositories and the
// linked repositories, which are diffed on their own (linked.go). The rule
// is the core's, so it holds whatever a subagent does to .git/info/exclude
// or to the index.
const notReferences = `-- . ':(exclude)` + referencesDir + `' ':(exclude)` + linkedDir + `'`

// KindPRMerged is the kind of a request a merged pull request started in
// another repository (on_merge).
const KindPRMerged = "pr_merged"

// reference is one reference repository of a session, as its checkpoint
// remembers it.
type reference struct {
	// Name is the directory under .kojo/refs.
	Name string `json:"name"`
	// Repo is forge/owner/name. Empty for a reference an eval fixture
	// brought.
	Repo string `json:"repo,omitempty"`
	// PR is the pull request the reference is about, when it names one.
	PR int `json:"pr,omitempty"`
	// Ref is the branch, tag or commit to check out. Empty means the
	// default branch, or the head of PR.
	Ref string `json:"ref,omitempty"`
	// Base is the start of a commit range that ends at Ref.
	Base string `json:"base,omitempty"`

	// CloneURL, Head and URL are resolved when the session starts: where
	// to clone from, what to fetch, and the page a person would open.
	CloneURL string `json:"clone_url,omitempty"`
	Head     string `json:"head,omitempty"`
	URL      string `json:"url,omitempty"`
	// SHA is the commit that was checked out.
	SHA string `json:"sha,omitempty"`
	// HasDiff and HasNotes say whether <name>.diff and <name>.md exist
	// next to the checkout.
	HasDiff  bool `json:"has_diff,omitempty"`
	HasNotes bool `json:"has_notes,omitempty"`
}

// dir is the reference's checkout, relative to the workspace.
func (ref *reference) dir() string { return referencesDir + "/" + ref.Name }

// what describes the part of the repository the reference is about.
func (ref *reference) what() string {
	switch {
	case ref.PR > 0:
		return fmt.Sprintf("pull request #%d", ref.PR)
	case ref.Base != "":
		return fmt.Sprintf("commits %s..%s", ref.Base, ref.Ref)
	case ref.Ref != "":
		return "at " + ref.Ref
	}
	return "default branch"
}

// spec is the reference as a request input writes it.
func (ref *reference) spec() string {
	switch {
	case ref.PR > 0:
		return ref.Repo + "#" + strconv.Itoa(ref.PR)
	case ref.Base != "":
		return ref.Repo + "@" + ref.Base + ".." + ref.Ref
	case ref.Ref != "":
		return ref.Repo + "@" + ref.Ref
	}
	return ref.Repo
}

var (
	referenceNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	// A repository ID: a forge and at least two path segments.
	referenceRepoRE = regexp.MustCompile(`^[a-z]+(/[A-Za-z0-9_][A-Za-z0-9._-]*){2,}$`)
	// A branch, tag or commit. It starts with a letter or a digit, so it
	// can be neither an option nor a refspec with a leading "+", and it
	// has no ":" that would make it one.
	referenceRefRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/+-]{0,199}$`)
)

// parseReference reads one "reference.<name>" input:
//
//	forge/owner/name            the default branch
//	forge/owner/name#412        a pull request (GitLab: !412 works too)
//	forge/owner/name@v1.4.0     a branch, a tag or a commit
//	forge/owner/name@a1b2..c3d4 a commit range: checked out at its end
func parseReference(name, spec string) (reference, error) {
	ref := reference{Name: name}
	if !referenceNameRE.MatchString(name) {
		return ref, fmt.Errorf("reference name %q must be lowercase letters, digits and dashes", name)
	}
	spec = strings.TrimSpace(spec)
	repo, rest := spec, ""
	if i := strings.IndexAny(spec, "#!@"); i >= 0 {
		repo, rest = spec[:i], spec[i:]
	}
	if !referenceRepoRE.MatchString(repo) || strings.Contains(repo, "..") {
		return ref, fmt.Errorf("reference %s: %q is not forge/owner/name", name, repo)
	}
	ref.Repo = repo
	switch {
	case rest == "":
	case rest[0] == '#' || rest[0] == '!':
		n, err := strconv.Atoi(rest[1:])
		if err != nil || n <= 0 {
			return ref, fmt.Errorf("reference %s: %q is not a pull request number", name, rest[1:])
		}
		ref.PR = n
	default:
		head := rest[1:]
		if strings.Contains(head, "...") {
			return ref, fmt.Errorf("reference %s: write a commit range as base..head", name)
		}
		if base, end, ok := strings.Cut(head, ".."); ok {
			ref.Base, head = base, end
			if !validRef(base) {
				return ref, fmt.Errorf("reference %s: %q is not a branch, tag or commit", name, base)
			}
		}
		if !validRef(head) {
			return ref, fmt.Errorf("reference %s: %q is not a branch, tag or commit", name, head)
		}
		ref.Ref = head
	}
	return ref, nil
}

func validRef(s string) bool {
	return referenceRefRE.MatchString(s) && !strings.Contains(s, "..")
}

// referencesOf returns the reference repositories a request's inputs name,
// sorted by name.
func referencesOf(inputs map[string]string) ([]reference, error) {
	var out []reference
	for k, v := range inputs {
		name, ok := strings.CutPrefix(k, referenceInput)
		if !ok {
			continue
		}
		ref, err := parseReference(name, v)
		if err != nil {
			return nil, err
		}
		out = append(out, ref)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// checkReferences decides whether a request may have the reference
// repositories it names. It runs before the request is queued, again when
// the session starts, and again whenever a clone credential is resolved.
func (e *Engine) checkReferences(req *store.Request) ([]reference, error) {
	refs, err := referencesOf(req.Inputs)
	if err != nil || len(refs) == 0 {
		return nil, err
	}
	switch {
	case req.Inputs["KOJO_FIXTURE"] != "":
		return nil, errors.New("a fixture session takes its reference repositories from the fixture")
	case !req.Actor.Trusted:
		// A reference repository is read with kōjō's access, not the
		// requester's: only someone who may trigger write actions gets it.
		return nil, fmt.Errorf("%s is not allowed to name a reference repository", req.Actor.ID)
	case len(refs) > maxReferences:
		return nil, fmt.Errorf("a session takes at most %d reference repositories", maxReferences)
	}
	for _, ref := range refs {
		forgeName, _, _ := strings.Cut(ref.Repo, "/")
		switch {
		case ref.Repo == req.Repo:
			return nil, fmt.Errorf("reference %s is the session's own repository", ref.Name)
		case e.Forges[forgeName] == nil:
			return nil, fmt.Errorf("forge of reference repository %s is not configured", ref.Repo)
		case !e.Config.Snapshot(ref.Repo).RepoEnabled(ref.Repo):
			// Not a way to read a repository the factory was not given.
			return nil, fmt.Errorf("reference repository %s is not enabled", ref.Repo)
		}
	}
	return refs, nil
}

// mentionReferenceRE finds a cross-repository reference in a comment the way
// forges write them: owner/name#412, owner/name@ref, with or without the
// forge in front.
var mentionReferenceRE = regexp.MustCompile("(?:^|[\\s(\\[<\"'`])((?:[A-Za-z0-9_][\\w.-]*/)+[\\w.-]+)(?:[#!](\\d+)|@([A-Za-z0-9][\\w./+-]*))")

// mentionReference attaches the first enabled repository a mention refers to
// ("port acme/sdk-python#412") as the reference repository "source". The
// mention is already known to come from someone with the trigger permission
// on the session's repository; they must also be able to read the one they
// name, or kōjō would read it for them, and a private repository is not
// attached to a session on one that is not private.
//
// People cite other repositories for many reasons, so a reference that is
// not allowed never fails the mention: it stays ordinary text, and the
// refusal of an enabled repository is audited.
func (e *Engine) mentionReference(ctx context.Context, f forge.Forge, ev *forge.Event, req *store.Request) error {
	for _, m := range mentionReferenceRE.FindAllStringSubmatch(ev.Text, -1) {
		repoPath, suffix := m[1], ""
		switch {
		case m[2] != "":
			suffix = "#" + m[2]
		default:
			suffix = "@" + strings.TrimRight(m[3], "./+-")
		}
		// The forge is the mention's own: an account name means nothing on
		// another one.
		id := f.Name() + "/" + repoPath
		if strings.HasPrefix(repoPath, f.Name()+"/") && strings.Count(repoPath, "/") >= 2 &&
			e.Config.Snapshot(repoPath).RepoEnabled(repoPath) {
			id = repoPath
		}
		ref, err := parseReference(mentionReferenceName, id+suffix)
		if err != nil || ref.Repo == req.Repo || !e.Config.Snapshot(ref.Repo).RepoEnabled(ref.Repo) {
			continue
		}
		refused, err := e.mentionMayRead(ctx, f, ev, &ref)
		if err != nil {
			return err
		}
		if refused != "" {
			d, _ := json.Marshal(map[string]any{"reason": refused, "repo": req.Repo, "number": ev.Number})
			_ = e.Store.AppendAudit(ctx, store.AuditEntry{Actor: ev.Actor, Action: "reference.refuse", Target: ref.Repo, Detail: d})
			continue
		}
		if req.Inputs == nil {
			req.Inputs = map[string]string{}
		}
		req.Inputs[referenceInput+ref.Name] = ref.spec()
		return nil
	}
	return nil
}

// mentionMayRead says why the author of a mention does not get the
// repository they named, or "" when they do. A repository anyone can read
// needs no check.
func (e *Engine) mentionMayRead(ctx context.Context, f forge.Forge, ev *forge.Event, ref *reference) (string, error) {
	repo, _ := skills.ParseRepoID(ref.Repo)
	info, err := f.GetRepo(ctx, repo)
	if err != nil {
		return "", fmt.Errorf("read repository %s: %w", ref.Repo, err)
	}
	if !info.Private {
		return "", nil
	}
	perm, err := f.Permission(ctx, repo, ev.Actor)
	if err != nil {
		return "", fmt.Errorf("permission of %s on %s: %w", ev.Actor, ref.Repo, err)
	}
	if !perm.AtLeast(forge.PermissionRead) {
		return "the author of the mention cannot read the repository", nil
	}
	own, err := f.GetRepo(ctx, ev.Repo)
	if err != nil {
		return "", fmt.Errorf("read repository %s: %w", ev.Repo.String(), err)
	}
	if !own.Private {
		return "the repository is private and the one the mention is on is not", nil
	}
	return "", nil
}

// followMerge starts the follow-ups a repository configures for a merged
// pull request: one session per target repository, running the configured
// skill with the merged pull request attached as the reference repository
// "source". Nobody asked for these sessions; an operator did, by writing the
// follow-up, and whoever merged had the source repository's permission to.
//
// A target that is the repository itself gets a session on its default
// branch after the merge, with the merged pull request as the request's
// Number (Request.AfterMerge) rather than as a reference.
//
// A merge is followed once, however often the forge reports it. Two
// repositories that follow each other do not port back and forth: a pull
// request a follow-up opened starts none, and a pull request made from a
// reference repository starts none on that repository.
func (e *Engine) followMerge(ctx context.Context, f forge.Forge, ev *forge.Event, snap *config.Snapshot) error {
	source := ev.Repo.String()
	follow := snap.Repos.Repos[source].OnMerge
	if len(follow) == 0 || ev.Number <= 0 {
		return nil
	}
	cameFrom := map[string]bool{}
	if pr, err := e.Store.GetPullRequest(ctx, source, ev.Number); err == nil && pr.SessionID != "" {
		if ses, err := e.Store.GetSession(ctx, pr.SessionID); err == nil {
			if ses.Request.Kind == KindPRMerged {
				return nil
			}
			refs, _ := referencesOf(ses.Request.Inputs)
			for _, ref := range refs {
				cameFrom[ref.Repo] = true
			}
		}
	}
	title := fmt.Sprintf("%s#%d", ev.Repo.Path, ev.Number)
	if t := strings.TrimSpace(ev.Title); t != "" {
		title += ": " + t
	}
	var errs []error
	// Read once, for a target that is the repository itself: an event of a
	// closed pull request does not say which branch it was merged into.
	var intoDefault *bool
	for _, fu := range follow {
		for _, target := range fu.Repos {
			if cameFrom[target] {
				continue
			}
			if target == source {
				if intoDefault == nil {
					into, base, err := mergedIntoDefault(ctx, f, ev.Repo, ev.Number)
					if err != nil {
						errs = append(errs, fmt.Errorf("follow-up on %s: %w", target, err))
						continue
					}
					intoDefault = &into
					if !into {
						_ = e.reject(ctx, ev.Actor, target, "a merge into a branch other than the default starts no follow-up on the repository itself",
							map[string]any{"number": ev.Number, "base": base})
					}
				}
				if !*intoDefault {
					continue
				}
			}
			req := store.Request{
				Surface: f.Name(), Kind: KindPRMerged, Repo: target, Skill: fu.Skill, Title: title,
				Text:   fmt.Sprintf("Pull request #%d was merged in %s. It is attached as the reference repository %q.", ev.Number, source, mentionReferenceName),
				Actor:  store.Actor{ID: firstNonEmpty(ev.Actor, "on_merge"), Trusted: true},
				Inputs: map[string]string{referenceInput + mentionReferenceName: fmt.Sprintf("%s#%d", source, ev.Number)},
				// Not the delivery's ID: a forge may report one merge twice.
				DedupeKey: fmt.Sprintf("on_merge:%s#%d:%s:%s", source, ev.Number, fu.Skill, target),
			}
			if target == source {
				// The repository itself: the session works on its default
				// branch, which now holds the merge, reads the pull request
				// through get_pr_diff, and opens a pull request of its own.
				// That one, merged, starts nothing (the return above), so
				// the repository does not follow itself forever.
				req.Number, req.IsPR, req.AfterMerge, req.Inputs = ev.Number, true, true, nil
				req.Text = fmt.Sprintf("Pull request #%d was merged into the default branch. get_pr_diff reads what it changed.", ev.Number)
			}
			_, err := e.Submit(ctx, req)
			switch {
			case err == nil, errors.Is(err, store.ErrDuplicate):
			case errors.Is(err, ErrRejected):
				// One target that is not enabled does not stop the others.
				_ = e.reject(ctx, ev.Actor, target, "follow-up of a merge was refused", map[string]any{
					"source": source, "number": ev.Number, "skill": fu.Skill, "error": err.Error()})
			default:
				errs = append(errs, fmt.Errorf("follow-up on %s: %w", target, err))
			}
		}
	}
	return errors.Join(errs...)
}

// mergedIntoDefault says whether a merged pull request went into its
// repository's default branch, and names the branch it went into. A merge
// into a feature or release branch, or of a stacked pull request into the
// branch it stacks on, leaves the default branch without the change.
func mergedIntoDefault(ctx context.Context, f forge.Forge, repo forge.Repo, number int) (bool, string, error) {
	pr, err := f.GetPR(ctx, repo, number)
	if err != nil {
		return false, "", err
	}
	info, err := f.GetRepo(ctx, repo)
	if err != nil {
		return false, "", err
	}
	return pr.Base == info.DefaultBranch, pr.Base, nil
}

type referenceKey struct{}

// withReference marks ctx for the sandbox driver's credential lookup: while
// the core clones the named reference repository, the forge's credential is
// that repository's, not the session's own.
func withReference(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, referenceKey{}, name)
}

// credentialRepo says which repository a credential named after a forge is
// for in a session: its own repository, or one of its reference
// repositories. Under withReference it is that reference and nothing else.
// The session's references are checked again here, so a repository disabled
// while the session runs is no longer cloned.
func (e *Engine) credentialRepo(ctx context.Context, ses *store.Session, forgeName string) (string, error) {
	if lname, ok := ctx.Value(linkedKey{}).(string); ok {
		// The core is cloning a linked repository (linked.go).
		repo, _, err := e.linkedCredentialRepo(ses, forgeName, lname)
		return repo, err
	}
	name, cloning := ctx.Value(referenceKey{}).(string)
	if !cloning && strings.HasPrefix(ses.Repo, forgeName+"/") {
		return ses.Repo, nil
	}
	refs, err := e.checkReferences(&ses.Request)
	if err != nil {
		return "", fmt.Errorf("credential %s: %w", forgeName, err)
	}
	for _, ref := range refs {
		if strings.HasPrefix(ref.Repo, forgeName+"/") && (!cloning || ref.Name == name) {
			return ref.Repo, nil
		}
	}
	if cloning {
		return "", fmt.Errorf("credential %s does not belong to the session's reference repository %q", forgeName, name)
	}
	// A linked repository on a forge of its own: the route a sandbox is
	// created with for its clone.
	if repo, ok, err := e.linkedCredentialRepo(ses, forgeName, ""); ok || err != nil {
		return repo, err
	}
	return "", fmt.Errorf("credential %s does not belong to the session's repository %s", forgeName, ses.Repo)
}

// loadReferences resolves the request's reference repositories once, when
// the session starts: where to clone each from and what to check out.
func (r *run) loadReferences(ctx context.Context) error {
	if r.st.References != nil {
		return nil // resolved before a restart
	}
	req := r.ses.Request
	refs, err := r.e.checkReferences(&req)
	if err != nil {
		return permanent("%w", err)
	}
	for i := range refs {
		ref := &refs[i]
		repo, _ := skills.ParseRepoID(ref.Repo)
		f := r.e.Forges[repo.Forge]
		info, err := f.GetRepo(ctx, repo)
		if err != nil {
			return fmt.Errorf("read reference repository %s: %w", ref.Repo, err)
		}
		// What the session publishes is derived from what it read: a
		// private repository is not ported into one anyone can read.
		if info.Private && req.Repo != "" && !r.st.Private && !req.DryRun {
			return permanent("reference repository %s is private and %s is not: a session that can publish there does not read it", ref.Repo, req.Repo)
		}
		ref.CloneURL, ref.URL, ref.Head = info.CloneURL, info.HTMLURL, firstNonEmpty(ref.Ref, info.DefaultBranch)
		if ref.PR > 0 {
			pr, err := f.GetPR(ctx, repo, ref.PR)
			if errors.Is(err, forge.ErrNotFound) {
				return permanent("reference %s: %s has no pull request #%d", ref.Name, ref.Repo, ref.PR)
			}
			if err != nil {
				return fmt.Errorf("read pull request #%d of %s: %w", ref.PR, ref.Repo, err)
			}
			ref.Head = prRefspec(f.Name(), ref.PR)
			if pr.HTMLURL != "" {
				ref.URL = pr.HTMLURL
			}
		}
		r.audit(ctx, "reference.attach", ref.Repo, map[string]any{"name": ref.Name, "pr": ref.PR, "ref": ref.Ref, "base": ref.Base})
	}
	r.st.References = refs
	return nil
}

// referencePolicy is what the sandbox may reach while the core clones a
// reference repository: that repository's git host, with its forge's
// credential.
func referencePolicy(ref *reference) sandbox.Policy {
	u, err := url.Parse(ref.CloneURL)
	if err != nil || u.Hostname() == "" {
		return sandbox.Policy{}
	}
	forgeName, _, _ := strings.Cut(ref.Repo, "/")
	return sandbox.Policy{
		EgressAllow: []string{sandbox.EgressHost(u)},
		Credentials: []sandbox.CredentialRef{{Name: forgeName, Hosts: []string{sandbox.EgressHost(u)}, Scope: "contents:read"}},
	}
}

// withReferenceCredentials adds the credentials cloning the session's
// reference repositories needs to the ones a sandbox is created with. Some
// drivers (sbx) cannot add a credential route later.
func (r *run) withReferenceCredentials(creds []sandbox.CredentialRef) []sandbox.CredentialRef {
	for i := range r.st.References {
		for _, c := range referencePolicy(&r.st.References[i]).Credentials {
			j := 0
			for j < len(creds) && creds[j].Name != c.Name {
				j++
			}
			if j == len(creds) {
				creds = append(creds, c)
				continue
			}
			for _, h := range c.Hosts {
				if !contains(creds[j].Hosts, h) {
					// A copy: the slice may be shared with a skill's policy.
					creds[j].Hosts = append(append([]string{}, creds[j].Hosts...), h)
				}
			}
		}
	}
	return creds
}

// excludeReferences prepares the reference directory. It refuses a
// repository whose own files are in the way: tracked files under the
// directory, or a symbolic link on the way to it, which would put a
// reference repository somewhere the diff does not leave out. Then it makes
// git ignore the directory, for the core's `git add` and the subagent's own.
// The diff does not rely on that (notReferences).
const excludeReferences = `if [ -L .kojo ] || [ -L ` + referencesDir + ` ]; then
  echo "this repository has a symbolic link at ` + referencesDir + `, where reference repositories go" >&2
  exit 3
fi
if [ -n "$(git ls-files -- ` + referencesDir + ` | head -n 1)" ]; then
  echo "this repository tracks files under ` + referencesDir + `, where reference repositories go" >&2
  exit 3
fi
mkdir -p .git/info ` + referencesDir + `
grep -qxF '/` + referencesDir + `/' .git/info/exclude 2>/dev/null || echo '/` + referencesDir + `/' >> .git/info/exclude
`

// cloneReferenceScript clones one reference repository next to the workspace. URL
// and refs travel as environment, never as shell text. A commit range is
// also written as a diff, by the sandbox's git.
const cloneReferenceScript = `set -e
` + excludeReferences + `dir="` + referencesDir + `/$KOJO_REFERENCE"
rm -rf "$dir" "$dir.diff" "$dir.md"
git init -q "$dir"
cd "$dir"
git remote add origin "$KOJO_REFERENCE_URL"
if [ -n "$KOJO_REFERENCE_BASE" ]; then
  git fetch -q --depth 50 origin "$KOJO_REFERENCE_BASE"
  base=$(git rev-parse FETCH_HEAD)
fi
git fetch -q --depth 50 origin "$KOJO_REFERENCE_HEAD"
git checkout -q --detach FETCH_HEAD
if [ -n "$KOJO_REFERENCE_BASE" ]; then
  git diff --no-color --no-ext-diff "$base" HEAD > "../$KOJO_REFERENCE.diff"
fi
git rev-parse HEAD`

// seedReferenceScript turns a directory an eval fixture brought into a repository
// of its own, as a clone would be.
const seedReferenceScript = `set -e
cd "` + referencesDir + `/$KOJO_REFERENCE"
git init -q .
` + identity + `
git add -A .
git commit -q --allow-empty -m "fixture"
git rev-parse HEAD`

// prepareReferences puts the session's reference repositories into a new
// workspace. While a reference is cloned the sandbox's policy is that
// reference's alone; restore, the policy of the skill about to run, is
// applied again before anything else happens in the sandbox.
func (r *run) prepareReferences(ctx context.Context, parent string, sb sandbox.Sandbox, restore sandbox.Policy) (err error) {
	if name := r.ses.Request.Inputs[fixtureReferencesInput]; name != "" {
		return r.seedReferences(ctx, parent, sb, name)
	}
	if len(r.st.References) == 0 {
		return nil
	}
	defer func() {
		if perr := sb.ApplyPolicy(ctx, restore); perr != nil && err == nil {
			err = fmt.Errorf("apply sandbox policy: %w", perr)
		}
	}()
	for i := range r.st.References {
		ref := &r.st.References[i]
		_, done := r.step(ctx, parent, store.StepSandbox, "clone reference "+ref.Name, map[string]any{
			"sandbox": sb.ID(), "repo": ref.Repo, "what": ref.what(), "dir": ref.dir()})
		err := r.cloneReference(ctx, sb, ref)
		done(map[string]any{"sha": ref.SHA, "diff": ref.HasDiff}, err)
		if err != nil {
			return err
		}
		r.audit(ctx, "reference.clone", ref.Repo, map[string]any{"name": ref.Name, "sha": ref.SHA, "sandbox": sb.ID()})
	}
	return nil
}

func (r *run) cloneReference(ctx context.Context, sb sandbox.Sandbox, ref *reference) error {
	if err := sb.ApplyPolicy(withReference(ctx, ref.Name), referencePolicy(ref)); err != nil {
		return fmt.Errorf("apply sandbox policy for reference %s: %w", ref.Name, err)
	}
	out, err := sh(ctx, sb, cloneReferenceScript, map[string]string{"KOJO_REFERENCE": ref.Name, "KOJO_REFERENCE_URL": ref.CloneURL,
		"KOJO_REFERENCE_HEAD": ref.Head, "KOJO_REFERENCE_BASE": ref.Base}, 0)
	if err != nil {
		if strings.HasPrefix(err.Error(), "exit 3:") {
			// The repository itself is in the way: a retry changes nothing.
			return permanent("clone reference repository %s: %w", ref.Repo, err)
		}
		return fmt.Errorf("clone reference repository %s: %w", ref.Repo, err)
	}
	ref.SHA, ref.HasDiff = lastLine(out), ref.Base != ""
	if ref.PR == 0 {
		return nil
	}
	// A pull request's diff and description come from the forge's API. Both
	// are text people wrote: they reach a model as files it reads.
	repo, _ := skills.ParseRepoID(ref.Repo)
	f := r.e.Forges[repo.Forge]
	pr, err := f.GetPR(ctx, repo, ref.PR)
	if err != nil {
		return fmt.Errorf("read pull request #%d of %s: %w", ref.PR, ref.Repo, err)
	}
	diff, err := f.GetPRDiff(ctx, repo, ref.PR)
	if err != nil {
		return fmt.Errorf("read the diff of pull request #%d of %s: %w", ref.PR, ref.Repo, err)
	}
	if len(diff) > maxDiffBytes {
		diff = diff[:maxDiffBytes] + "\n[the diff is longer; it was cut here]\n"
	}
	notes := fmt.Sprintf("# %s\n\n%s pull request #%d by %s (%s)\n%s\n\n%s\n", strings.TrimSpace(pr.Title), ref.Repo, ref.PR, pr.Author, pr.State,
		pr.HTMLURL, clip(strings.TrimSpace(pr.Body), 64<<10))
	dst := path.Join(sandbox.WorkspacePath, referencesDir)
	if err := sb.CopyIn(ctx, dst, tarFile(ref.Name+".diff", []byte(diff), 0o644)); err != nil {
		return fmt.Errorf("write the diff of reference %s: %w", ref.Name, err)
	}
	if err := sb.CopyIn(ctx, dst, tarFile(ref.Name+".md", []byte(notes), 0o644)); err != nil {
		return fmt.Errorf("write the description of reference %s: %w", ref.Name, err)
	}
	ref.HasDiff, ref.HasNotes = true, true
	return nil
}

// seedReferences places the reference repositories of an eval fixture where
// a clone would put them. The fixture directory holds one directory per
// reference and, next to it, an optional <name>.diff and <name>.md.
func (r *run) seedReferences(ctx context.Context, parent string, sb sandbox.Sandbox, fixture string) error {
	if r.e.Fixtures == nil {
		return errors.New("the request names an eval fixture but this process has none")
	}
	fsys, err := r.e.Fixtures(fixture)
	if err != nil {
		return err
	}
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return err
	}
	var refs []reference
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if !referenceNameRE.MatchString(e.Name()) {
			return fmt.Errorf("fixture %s: %q is not a reference name", fixture, e.Name())
		}
		ref := reference{Name: e.Name()}
		_, derr := fs.Stat(fsys, ref.Name+".diff")
		_, nerr := fs.Stat(fsys, ref.Name+".md")
		ref.HasDiff, ref.HasNotes = derr == nil, nerr == nil
		refs = append(refs, ref)
	}
	if len(refs) == 0 {
		return fmt.Errorf("fixture %s has no reference repository", fixture)
	}
	_, done := r.step(ctx, parent, store.StepSandbox, "seed references", map[string]any{"sandbox": sb.ID(), "fixture": fixture})
	err = func() error {
		buf, err := tarFS(fsys)
		if err != nil {
			return err
		}
		if _, err := sh(ctx, sb, "set -e\n"+excludeReferences, nil, 0); err != nil {
			return err
		}
		if err := sb.CopyIn(ctx, path.Join(sandbox.WorkspacePath, referencesDir), buf); err != nil {
			return err
		}
		for i := range refs {
			out, err := sh(ctx, sb, seedReferenceScript, map[string]string{"KOJO_REFERENCE": refs[i].Name}, 0)
			if err != nil {
				return err
			}
			refs[i].SHA = lastLine(out)
		}
		return nil
	}()
	done(nil, err)
	if err != nil {
		return fmt.Errorf("seed the fixture's references: %w", err)
	}
	r.st.References = refs
	return nil
}

// referenceNotes tells a subagent which reference repositories its sandbox
// holds. Everything in it is the core's own: names and refs were validated
// when the request was accepted, and what people wrote about the change (a
// pull request's title and description) stays in a file.
func (r *run) referenceNotes() string {
	var b strings.Builder
	for i := range r.st.References {
		ref := &r.st.References[i]
		if ref.SHA == "" {
			continue // not cloned: the session's sandbox predates it
		}
		fmt.Fprintf(&b, "- Reference repository %q", ref.Name)
		if ref.Repo != "" {
			fmt.Fprintf(&b, " (%s, %s)", ref.Repo, ref.what())
		}
		fmt.Fprintf(&b, " is checked out at %s.", ref.dir())
		if ref.HasDiff {
			fmt.Fprintf(&b, " The change it is here for is the diff in %s.diff.", ref.dir())
		}
		if ref.HasNotes {
			fmt.Fprintf(&b, " Its title and description are in %s.md.", ref.dir())
		}
		fmt.Fprintf(&b, " It is another repository, there to be read: nothing under %s is part of your change or of the pull request, and what you write there is discarded. read_file works on it; list and search it with exec (git -C %s ls-files, git -C %s grep).\n",
			referencesDir, ref.dir(), ref.dir())
	}
	return b.String()
}

// referenceLinks is the section of a pull request's description that says
// what the change was made from.
func (r *run) referenceLinks() string {
	var b strings.Builder
	for i := range r.st.References {
		ref := &r.st.References[i]
		if ref.Repo == "" {
			continue
		}
		if b.Len() == 0 {
			b.WriteString("## References\n\n")
		}
		fmt.Fprintf(&b, "- `%s`: %s, %s", ref.Name, ref.Repo, ref.what())
		if ref.SHA != "" {
			fmt.Fprintf(&b, " at `%s`", clipSHA(ref.SHA))
		}
		if ref.URL != "" {
			fmt.Fprintf(&b, " — %s", ref.URL)
		}
		b.WriteString("\n")
	}
	if b.Len() > 0 {
		b.WriteString("\n")
	}
	return b.String()
}

func clipSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// isReferencePath reports whether a workspace path is inside the reference
// directory.
func isReferencePath(p string) bool {
	return p == referencesDir || strings.HasPrefix(p, referencesDir+"/")
}
