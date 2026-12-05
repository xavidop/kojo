package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// Linked repositories.
//
// A product whose code lives in several repositories (an API and its web
// client, a service and its SDKs) needs changes that span them. The repos
// object links a repository to the other repositories of its product, and a
// trusted request can name more (the input "linked.<name>"). Every session
// on the repository clones them next to the workspace at .kojo/linked/<name>.
// The session's own repository stays at the workspace root, so skills,
// checks and recorded values work as they always did. Each linked
// repository is a git repository of its own: it is diffed on its own, and
// each one that changed gets its own branch and pull request.
//
// Writing to a linked repository needs what writing to the session's own
// repository needs, judged for that repository: a trusted request, and,
// for a request that came from a forge, a requester with the repository's
// trigger permission. A linked repository without them is cloned read-only:
// the file tools refuse to write there and the goal critic fails a change
// in it, and nothing of it is ever published. Visibility follows the rule of
// reference repositories: a private repository is not read for a session
// that can publish to a public one, and a public one is not written to from
// a private one.

const (
	// linkedDir is where linked repositories go, relative to the workspace.
	// The diff of the session's own repository leaves it out (notReferences).
	linkedDir = ".kojo/linked"
	// linkedInput is the prefix of the request inputs that name a linked
	// repository: "linked.web" = "github/acme/web".
	linkedInput = "linked."
)

// linkedRepo is one linked repository of a session, as its checkpoint
// remembers it.
type linkedRepo struct {
	// Name is the directory under .kojo/linked: the repository's last path
	// segment.
	Name string `json:"name"`
	// Repo is forge/owner/name.
	Repo string `json:"repo"`
	// Configured is set when the repos object links it; otherwise the
	// request named it.
	Configured bool `json:"configured,omitempty"`
	// Writable says whether the session may change it. ReadOnly says why
	// not, when it may not.
	Writable bool   `json:"writable,omitempty"`
	ReadOnly string `json:"read_only,omitempty"`
	// Skipped says why it is not in the workspace at all.
	Skipped string `json:"skipped,omitempty"`

	// Resolved when the session starts.
	CloneURL   string `json:"clone_url,omitempty"`
	BaseBranch string `json:"base_branch,omitempty"`
	URL        string `json:"url,omitempty"`
	Private    bool   `json:"private,omitempty"`
	// BaseSHA is the commit that was cloned: what its pull request is
	// measured from.
	BaseSHA string `json:"base_sha,omitempty"`
	// Ref is what is cloned when it is not BaseBranch: for a follow-up on a
	// pull request of a change across repositories, the branch of the
	// change's pull request in this one.
	Ref string `json:"ref,omitempty"`
	// PR is the pull request the session opened on it.
	PR *prRef `json:"pr,omitempty"`
}

// dir is the linked repository's checkout, relative to the workspace.
func (l *linkedRepo) dir() string { return linkedDir + "/" + l.Name }

// cloned reports whether the linked repository is in the workspace.
func (l *linkedRepo) cloned() bool { return l.Skipped == "" && l.BaseSHA != "" }

// linkedInputs returns the repositories a request's inputs name as linked,
// sorted. The input's name must be the directory the repository gets, so
// two inputs cannot name one repository twice.
func linkedInputs(inputs map[string]string) ([]string, error) {
	var out []string
	for k, v := range inputs {
		name, ok := strings.CutPrefix(k, linkedInput)
		if !ok {
			continue
		}
		repo := strings.TrimSpace(v)
		if !config.ValidLinkedRepo(repo) {
			return nil, fmt.Errorf("linked repository %q is not forge/owner/name", v)
		}
		if name != config.LinkedName(repo) {
			return nil, fmt.Errorf("the input %s names %s, whose directory is %s/%s: write it as %s%s", k, repo, linkedDir,
				config.LinkedName(repo), linkedInput, config.LinkedName(repo))
		}
		out = append(out, repo)
	}
	sort.Strings(out)
	return out, nil
}

// checkLinked returns the linked repositories of a request: the ones the
// repository's entry in the repos object links, then the ones the request
// names. A named one the request may not have is refused; a configured one
// that cannot be used is kept with the reason (Skipped), so the session can
// say why it is missing. It runs before the request is queued and when the
// session starts; snap is the config the repos object is read from.
func (e *Engine) checkLinked(req *store.Request, snap *config.Snapshot) ([]linkedRepo, error) {
	named, err := linkedInputs(req.Inputs)
	if err != nil {
		return nil, err
	}
	switch {
	case req.Inputs["KOJO_FIXTURE"] != "":
		if len(named) > 0 {
			return nil, errors.New("a fixture session has no linked repositories")
		}
		return nil, nil
	case req.Repo == "":
		if len(named) > 0 {
			return nil, errors.New("linked repositories need a session on a repository")
		}
		return nil, nil
	case len(named) > 0 && !req.Actor.Trusted:
		// Like a reference repository, a linked one is read with kōjō's
		// access: only someone who may trigger write actions names one.
		return nil, fmt.Errorf("%s is not allowed to name a linked repository", req.Actor.ID)
	}
	var out []linkedRepo
	byDir := map[string]int{}
	add := func(repo string, configured bool) error {
		name := config.LinkedName(repo)
		if i, ok := byDir[strings.ToLower(name)]; ok {
			if out[i].Repo == repo {
				out[i].Configured = out[i].Configured || configured
				return nil
			}
			return fmt.Errorf("linked repositories %s and %s would both be cloned at %s/%s", out[i].Repo, repo, linkedDir, name)
		}
		l := linkedRepo{Name: name, Repo: repo, Configured: configured}
		forgeName, _, _ := strings.Cut(repo, "/")
		switch {
		case e.Forges[forgeName] == nil:
			l.Skipped = "its forge is not configured"
		case !e.Config.Snapshot(repo).RepoEnabled(repo):
			// Not a way to reach a repository the factory was not given.
			l.Skipped = "it is not enabled"
		}
		if !configured && l.Skipped != "" {
			return fmt.Errorf("linked repository %s: %s", repo, l.Skipped)
		}
		byDir[strings.ToLower(name)] = len(out)
		out = append(out, l)
		return nil
	}
	for _, repo := range snap.Repos.Repos[req.Repo].Linked {
		// The object's validation refuses both; an old revision may not.
		if repo == req.Repo || !config.ValidLinkedRepo(repo) {
			continue
		}
		if err := add(repo, true); err != nil {
			return nil, err
		}
	}
	for _, repo := range named {
		if repo == req.Repo {
			return nil, fmt.Errorf("linked repository %s is the session's own repository", repo)
		}
		if err := add(repo, false); err != nil {
			return nil, err
		}
	}
	if len(out) > config.MaxLinked {
		return nil, fmt.Errorf("a session takes at most %d linked repositories", config.MaxLinked)
	}
	return out, nil
}

// loadLinked resolves the session's linked repositories once, when it
// starts: where each is cloned from, and whether the session may change it.
func (r *run) loadLinked(ctx context.Context) error {
	if r.st.Linked != nil {
		return nil // resolved before a restart
	}
	req := r.ses.Request
	list, err := r.e.checkLinked(&req, r.snap)
	if err != nil {
		return permanent("%w", err)
	}
	for i := range list {
		l := &list[i]
		if l.Skipped == "" {
			repo, _ := skills.ParseRepoID(l.Repo)
			f := r.e.Forges[repo.Forge]
			info, err := f.GetRepo(ctx, repo)
			if err != nil {
				return fmt.Errorf("read linked repository %s: %w", l.Repo, err)
			}
			l.CloneURL, l.BaseBranch, l.URL, l.Private = info.CloneURL, info.DefaultBranch, info.HTMLURL, info.Private
			if err := r.linkedAccess(ctx, l, f); err != nil {
				return err
			}
		}
		if l.Skipped != "" {
			r.audit(ctx, "linked.skip", l.Repo, map[string]any{"name": l.Name, "reason": l.Skipped})
			continue
		}
		r.audit(ctx, "linked.attach", l.Repo, map[string]any{"name": l.Name, "writable": l.Writable, "read_only": l.ReadOnly,
			"configured": l.Configured})
	}
	r.st.Linked = list
	return nil
}

// linkedAccess decides whether the session reads a linked repository at all
// and whether it may change it. A dry run publishes nothing, so visibility
// does not limit it.
func (r *run) linkedAccess(ctx context.Context, l *linkedRepo, f forge.Forge) error {
	req := r.ses.Request
	publishes := !req.DryRun
	if publishes && l.Private && !r.st.Private {
		// What the session publishes is derived from what it read.
		l.Skipped = fmt.Sprintf("it is private and %s is not: a session that can publish there does not read it", req.Repo)
		return nil
	}
	switch {
	case !req.Actor.Trusted:
		l.ReadOnly = "the request does not come from someone who may trigger write actions"
	case !operatorTrusted(req):
		l.ReadOnly = linkedReadOnly(req)
	case publishes && !l.Private && r.st.Private:
		l.ReadOnly = fmt.Sprintf("it is public and %s is private: work made from a private repository is not published where anyone can read it", req.Repo)
	}
	// A request from a forge carries an account on that forge, and that
	// account's permission on the linked repository decides, as it decides
	// on the session's own. Requests from the CLI, the dashboard, MCP and
	// chat come from a kōjō role, which holds for every repository.
	if origin := r.e.Forges[req.Surface]; origin != nil {
		if origin.Name() != f.Name() {
			if l.Private {
				l.Skipped = fmt.Sprintf("it is private, and the request came from an account on %s, so whether the requester may read it is not known", origin.Name())
				return nil
			}
			if l.ReadOnly == "" {
				l.ReadOnly = fmt.Sprintf("the request came from an account on %s, and the repository is on %s", origin.Name(), f.Name())
			}
		} else {
			repo, _ := skills.ParseRepoID(l.Repo)
			perm, err := f.Permission(ctx, repo, req.Actor.ID)
			if err != nil {
				return fmt.Errorf("permission on linked repository %s: %w", l.Repo, err)
			}
			if l.Private && !perm.AtLeast(forge.PermissionRead) {
				l.Skipped = "it is private and the requester cannot read it"
				return nil
			}
			need := forge.Permission(r.e.Config.Snapshot(l.Repo).MergePolicy.TriggerPermission)
			if l.ReadOnly == "" && !perm.AtLeast(need) {
				l.ReadOnly = fmt.Sprintf("the requester's permission on it is %q, and changing it needs %q", perm, need)
			}
		}
	}
	if fu := r.st.FollowUp; fu != nil {
		// A follow-up changes the one pull request it was asked on. The
		// other repositories show the change as a whole: the branch of the
		// change's pull request there, when it is still open.
		if l.ReadOnly == "" {
			l.ReadOnly = fmt.Sprintf("this session is a follow-up on pull request #%d of %s, and a follow-up changes only that pull request", fu.Number, req.Repo)
		}
		l.Ref = fu.Branches[l.Repo]
	}
	l.Writable = l.ReadOnly == ""
	return nil
}

type linkedKey struct{}

// withLinked marks ctx for the sandbox driver's credential lookup: while the
// core clones the named linked repository, the forge's credential is that
// repository's.
func withLinked(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, linkedKey{}, name)
}

// sessionLinked returns the linked repositories a session resolved when it
// started, from its checkpoint.
func sessionLinked(ses *store.Session) []linkedRepo {
	var st struct {
		Linked []linkedRepo `json:"linked"`
	}
	if len(ses.Checkpoint) == 0 || json.Unmarshal(ses.Checkpoint, &st) != nil {
		return nil
	}
	return st.Linked
}

// linkedCredentialRepo says which repository a credential named after a
// forge is for while the core clones a session's linked repository: that
// one, if the session resolved it, it is in the workspace, and it is still
// enabled. With name empty it is the first such repository on the forge.
func (e *Engine) linkedCredentialRepo(ses *store.Session, forgeName, name string) (string, bool, error) {
	for _, l := range sessionLinked(ses) {
		if l.Skipped != "" || !strings.HasPrefix(l.Repo, forgeName+"/") || (name != "" && l.Name != name) {
			continue
		}
		if !e.Config.Snapshot(l.Repo).RepoEnabled(l.Repo) {
			if name == "" {
				continue
			}
			return "", true, fmt.Errorf("credential %s: linked repository %s is not enabled", forgeName, l.Repo)
		}
		return l.Repo, true, nil
	}
	if name != "" {
		return "", true, fmt.Errorf("credential %s does not belong to the session's linked repository %q", forgeName, name)
	}
	return "", false, nil
}

// linkedPolicy is what the sandbox may reach while the core clones a linked
// repository: that repository's git host, with its forge's credential.
func linkedPolicy(l *linkedRepo) sandbox.Policy {
	u, err := url.Parse(l.CloneURL)
	if err != nil || u.Hostname() == "" {
		return sandbox.Policy{}
	}
	forgeName, _, _ := strings.Cut(l.Repo, "/")
	return sandbox.Policy{
		EgressAllow: []string{sandbox.EgressHost(u)},
		Credentials: []sandbox.CredentialRef{{Name: forgeName, Hosts: []string{sandbox.EgressHost(u)}, Scope: "contents:read"}},
	}
}

// withLinkedCredentials adds the credentials cloning the session's linked
// repositories needs to the ones a sandbox is created with. Some drivers
// (sbx) cannot add a credential route later.
func (r *run) withLinkedCredentials(creds []sandbox.CredentialRef) []sandbox.CredentialRef {
	for i := range r.st.Linked {
		if r.st.Linked[i].Skipped != "" {
			continue
		}
		for _, c := range linkedPolicy(&r.st.Linked[i]).Credentials {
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

// excludeLinked prepares the linked directory, as excludeReferences does
// for reference repositories: a repository whose own files are in the way is
// refused, and git of the session's repository ignores the directory.
const excludeLinked = `if [ -L .kojo ] || [ -L ` + linkedDir + ` ]; then
  echo "this repository has a symbolic link at ` + linkedDir + `, where linked repositories go" >&2
  exit 3
fi
if [ -n "$(git ls-files -- ` + linkedDir + ` | head -n 1)" ]; then
  echo "this repository tracks files under ` + linkedDir + `, where linked repositories go" >&2
  exit 3
fi
mkdir -p .git/info ` + linkedDir + `
grep -qxF '/` + linkedDir + `/' .git/info/exclude 2>/dev/null || echo '/` + linkedDir + `/' >> .git/info/exclude
`

// cloneLinkedScript clones one linked repository at its default branch, or
// at the ref a follow-up names (linkedRepo.Ref). URL, name and ref travel as
// environment, never as shell text.
const cloneLinkedScript = `set -e
` + excludeLinked + `dir="` + linkedDir + `/$KOJO_LINKED_NAME"
rm -rf "$dir"
git init -q "$dir"
cd "$dir"
git remote add origin "$KOJO_LINKED_URL"
git fetch -q --depth 50 origin "$KOJO_LINKED_REF"
git checkout -q -B kojo-work FETCH_HEAD
git rev-parse HEAD`

// prepareLinked clones the session's linked repositories into a new
// workspace. While one is cloned the sandbox's policy is that repository's
// alone; restore, the policy of the skill about to run, is applied again
// before anything else happens in the sandbox.
func (r *run) prepareLinked(ctx context.Context, parent string, sb sandbox.Sandbox, restore sandbox.Policy) (err error) {
	var todo []*linkedRepo
	for i := range r.st.Linked {
		if r.st.Linked[i].Skipped == "" {
			todo = append(todo, &r.st.Linked[i])
		}
	}
	if len(todo) == 0 {
		return nil
	}
	defer func() {
		if perr := sb.ApplyPolicy(ctx, restore); perr != nil && err == nil {
			err = fmt.Errorf("apply sandbox policy: %w", perr)
		}
	}()
	for _, l := range todo {
		_, done := r.step(ctx, parent, store.StepSandbox, "clone linked "+l.Name, map[string]any{
			"sandbox": sb.ID(), "repo": l.Repo, "dir": l.dir(), "writable": l.Writable})
		err := r.cloneLinked(ctx, sb, l)
		done(map[string]any{"sha": l.BaseSHA}, err)
		if err != nil {
			return err
		}
		r.audit(ctx, "linked.clone", l.Repo, map[string]any{"name": l.Name, "sha": l.BaseSHA, "sandbox": sb.ID()})
	}
	return nil
}

func (r *run) cloneLinked(ctx context.Context, sb sandbox.Sandbox, l *linkedRepo) error {
	if err := sb.ApplyPolicy(withLinked(ctx, l.Name), linkedPolicy(l)); err != nil {
		return fmt.Errorf("apply sandbox policy for linked repository %s: %w", l.Name, err)
	}
	ref := l.BaseBranch
	if l.Ref != "" {
		ref = "refs/heads/" + l.Ref
	}
	out, err := sh(ctx, sb, cloneLinkedScript, map[string]string{"KOJO_LINKED_NAME": l.Name, "KOJO_LINKED_URL": l.CloneURL,
		"KOJO_LINKED_REF": ref}, 0)
	if err != nil {
		if strings.HasPrefix(err.Error(), "exit 3:") {
			// The session's repository itself is in the way.
			return permanent("clone linked repository %s: %w", l.Repo, err)
		}
		return fmt.Errorf("clone linked repository %s: %w", l.Repo, err)
	}
	l.BaseSHA = lastLine(out)
	return nil
}

// linkedEnv is the environment that tells commands and checks where the
// linked repositories are: KOJO_LINKED="web=.kojo/linked/web sdk=...". It is
// nil when the workspace holds none.
func (r *run) linkedEnv() map[string]string {
	var pairs []string
	for i := range r.st.Linked {
		if l := &r.st.Linked[i]; l.cloned() {
			pairs = append(pairs, l.Name+"="+l.dir())
		}
	}
	if len(pairs) == 0 {
		return nil
	}
	return map[string]string{"KOJO_LINKED": strings.Join(pairs, " ")}
}

// linkedAt returns the cloned linked repository a workspace path is in, and
// the path inside it ("." for the repository itself). It is nil for a path
// outside every linked repository.
func (r *run) linkedAt(rel string) (*linkedRepo, string) {
	rest, ok := strings.CutPrefix(rel, linkedDir+"/")
	if !ok {
		return nil, ""
	}
	name, inner, _ := strings.Cut(rest, "/")
	for i := range r.st.Linked {
		if l := &r.st.Linked[i]; l.Name == name && l.cloned() {
			if inner == "" {
				inner = "."
			}
			return l, inner
		}
	}
	return nil, ""
}

// checkLinkedWrite refuses a write under .kojo/linked that the session may
// not make: in a repository that is not there, in a read-only one, or into
// a linked repository's .git.
func (r *run) checkLinkedWrite(rel string) error {
	if rel != linkedDir && !strings.HasPrefix(rel, linkedDir+"/") {
		return nil
	}
	l, inner := r.linkedAt(rel)
	switch {
	case l == nil:
		return fmt.Errorf("%s is not in a linked repository of this session", rel)
	case !l.Writable:
		return fmt.Errorf("the linked repository %s (%s) is read-only in this session: %s", l.Name, l.Repo, l.ReadOnly)
	case inner == ".":
		return errors.New("path is a linked repository, not a file in it")
	case inner == ".git" || strings.HasPrefix(inner, ".git/"):
		return errors.New("the .git directory is off limits")
	}
	return nil
}

// snapshotLinked remembers the state of each linked repository when a skill
// run starts, by name: what the goal critic measures the run's change from.
func (r *run) snapshotLinked(ctx context.Context, sb sandbox.Sandbox) (map[string]string, error) {
	out := map[string]string{}
	for i := range r.st.Linked {
		l := &r.st.Linked[i]
		if !l.cloned() {
			continue
		}
		ok, err := linkedPresent(ctx, sb, l)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue // the critic reports it
		}
		res, err := sh(ctx, sb, `cd "$KOJO_DIR" && git add -A . && git write-tree`, map[string]string{"KOJO_DIR": l.dir()}, 0)
		if err != nil {
			return nil, fmt.Errorf("snapshot linked repository %s: %w", l.Name, err)
		}
		out[l.Name] = lastLine(res)
	}
	return out, nil
}

// linkedPresent reports whether a linked repository is still where it was
// cloned. A subagent with a shell can remove it.
func linkedPresent(ctx context.Context, sb sandbox.Sandbox, l *linkedRepo) (bool, error) {
	res, err := sb.Exec(ctx, sandbox.ExecRequest{Script: `test -d "$KOJO_DIR/.git"`, Dir: sandbox.WorkspacePath,
		Env: map[string]string{"KOJO_DIR": l.dir()}, Timeout: time.Minute})
	if err != nil {
		return false, err
	}
	return res.ExitCode == 0, nil
}

// repoChange is one repository's part of a session's change.
type repoChange struct {
	// linked is nil for the session's own repository.
	linked *linkedRepo
	diff   *diffInfo
}

// wsPath is a path of the change as the workspace has it.
func (c *repoChange) wsPath(p string) string {
	if c.linked == nil {
		return p
	}
	return c.linked.dir() + "/" + p
}

// repo is the repository the change is in.
func (c *repoChange) repo(r *run) string {
	if c.linked == nil {
		return r.ses.Repo
	}
	return c.linked.Repo
}

// workspaceChange diffs the session's repository against root, and each
// cloned linked repository against base(l), each on its own. With all set
// it diffs the read-only linked repositories too, as the goal critic must;
// without, only the ones that can be published. Repositories that did not
// change are left out, except the session's own when all is set. gone
// lists the linked repositories no longer in the workspace.
func (r *run) workspaceChange(ctx context.Context, sb sandbox.Sandbox, root string, base func(*linkedRepo) string, all, withPatch bool) (parts []repoChange, gone []*linkedRepo, err error) {
	d, err := diffSince(ctx, sb, root, withPatch)
	if err != nil {
		return nil, nil, err
	}
	if all || len(d.Files) > 0 {
		parts = append(parts, repoChange{diff: d})
	}
	for i := range r.st.Linked {
		l := &r.st.Linked[i]
		if !l.cloned() || (!all && !l.Writable) {
			continue
		}
		ok, err := linkedPresent(ctx, sb, l)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			gone = append(gone, l)
			continue
		}
		ld, err := diffIn(ctx, sb, l.dir(), firstNonEmpty(base(l), l.BaseSHA), withPatch)
		if err != nil {
			return nil, nil, fmt.Errorf("linked repository %s: %w", l.Name, err)
		}
		if len(ld.Files) > 0 {
			parts = append(parts, repoChange{linked: l, diff: ld})
		}
	}
	return parts, gone, nil
}

// sessionChange is everything the session changed since it cloned its
// repositories, published or not: what git_diff shows a subagent.
func (r *run) sessionChange(ctx context.Context, sb sandbox.Sandbox) (*diffInfo, error) {
	parts, _, err := r.workspaceChange(ctx, sb, r.st.BaseSHA, func(l *linkedRepo) string { return l.BaseSHA }, true, true)
	if err != nil {
		return nil, err
	}
	return combine(parts), nil
}

// publishable is the part of the session's change that can be published:
// its own repository's and the writable linked repositories', each since it
// was cloned. A linked repository that is gone is left out with a warning:
// the goal critic already failed the run that removed it.
func (r *run) publishable(ctx context.Context, sb sandbox.Sandbox) ([]repoChange, error) {
	parts, gone, err := r.workspaceChange(ctx, sb, r.st.BaseSHA, func(l *linkedRepo) string { return l.BaseSHA }, false, true)
	for _, l := range gone {
		r.log.Warn("a linked repository is gone from the workspace; its change cannot be published", "linked", l.Repo)
	}
	return parts, err
}

// combine is a change across repositories as one diff: paths as the
// workspace has them, the totals summed, the patches one after the other
// (a linked repository's patch already names its paths so).
func combine(parts []repoChange) *diffInfo {
	out := &diffInfo{}
	var patch strings.Builder
	for _, c := range parts {
		for _, f := range c.diff.Files {
			f.Path = c.wsPath(f.Path)
			out.Files = append(out.Files, f)
		}
		out.Added += c.diff.Added
		out.Removed += c.diff.Removed
		patch.WriteString(c.diff.Patch)
	}
	out.Patch = patch.String()
	if len(out.Patch) > maxDiffBytes {
		out.Patch = out.Patch[:maxDiffBytes]
	}
	return out
}

// spansLinked reports whether a change reaches beyond the session's own
// repository.
func spansLinked(parts []repoChange) bool {
	for _, c := range parts {
		if c.linked != nil {
			return true
		}
	}
	return false
}

// isLinkedPath reports whether a workspace path is inside the linked
// directory.
func isLinkedPath(p string) bool {
	return p == linkedDir || strings.HasPrefix(p, linkedDir+"/")
}

// linkedNotes tells a subagent which linked repositories its sandbox holds
// and which of them it may change. Everything in it is the core's own: the
// repository IDs were validated, the reasons are written here.
func (r *run) linkedNotes(writes bool) string {
	var b strings.Builder
	for i := range r.st.Linked {
		l := &r.st.Linked[i]
		switch {
		case l.Skipped != "":
			fmt.Fprintf(&b, "- The linked repository %q (%s) is not in this sandbox: %s.\n", l.Name, l.Repo, l.Skipped)
		case !l.cloned():
			continue
		case l.Writable && writes:
			fmt.Fprintf(&b, "- Linked repository %q (%s, default branch %s) is checked out at %s: another repository of the same product. You may change it with your tools as you change this one; what you change there is published as a pull request of its own.\n",
				l.Name, l.Repo, l.BaseBranch, l.dir())
		case l.Writable:
			fmt.Fprintf(&b, "- Linked repository %q (%s, default branch %s) is checked out at %s: another repository of the same product.\n",
				l.Name, l.Repo, l.BaseBranch, l.dir())
		default:
			fmt.Fprintf(&b, "- Linked repository %q (%s, default branch %s) is checked out at %s, read-only in this session: %s. Read it, do not change it: the file tools refuse to write there, and a change there fails the acceptance criteria.\n",
				l.Name, l.Repo, l.BaseBranch, l.dir(), l.ReadOnly)
		}
	}
	if env := r.linkedEnv(); env != nil {
		fmt.Fprintf(&b, "- Each linked repository is a git repository of its own; the one at the root does not see its files. Give list_files and search a path under %s to look into one, and run git there with git -C %s/<name>. Its own AGENTS.md, if it has one, is in its directory. $KOJO_LINKED lists them as name=directory pairs for your commands: %s.\n",
			linkedDir, linkedDir, env["KOJO_LINKED"])
	}
	return b.String()
}

// orchestratorLinked tells the orchestrator which linked repositories the
// sandboxes hold and which may be changed.
func (r *run) orchestratorLinked() string {
	if len(r.st.Linked) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\nLinked repositories: other repositories of the same product, cloned next to this one in every sandbox.\n")
	for i := range r.st.Linked {
		l := &r.st.Linked[i]
		switch {
		case l.Skipped != "":
			fmt.Fprintf(&b, "- %s (%s): not available, %s\n", l.Name, l.Repo, l.Skipped)
		case l.Writable:
			fmt.Fprintf(&b, "- %s (%s) at %s: may be changed\n", l.Name, l.Repo, l.dir())
		default:
			fmt.Fprintf(&b, "- %s (%s) at %s: read-only, %s\n", l.Name, l.Repo, l.dir(), l.ReadOnly)
		}
	}
	b.WriteString("A change may span the repository and the linked repositories that may be changed: tell each subagent which of them to work in and where they are. One pull request is opened per repository that changed.\n")
	return b.String()
}

// linkedSkipNotes tells the requester which linked repositories the session
// did not read, and why.
func (r *run) linkedSkipNotes() string {
	var b strings.Builder
	for i := range r.st.Linked {
		if l := &r.st.Linked[i]; l.Skipped != "" {
			fmt.Fprintf(&b, "\n- %s: %s.", l.Repo, l.Skipped)
		}
	}
	if b.Len() == 0 {
		return ""
	}
	return "\n\nLinked repositories this session did not read:" + b.String()
}

// linkedReadOnly is why a trusted request whose trust is narrow (a
// production alert, a red default branch) changes no linked repository:
// its setting lets it change code in its own repository and nothing more.
func linkedReadOnly(req store.Request) string {
	if req.Kind == store.KindBranchRed {
		return fmt.Sprintf("a failed check on the default branch started the session, and it changes only %s, the repository whose branch is red", req.Repo)
	}
	return fmt.Sprintf("a production alert started the session, and it changes only %s, the repository the alert maps to", req.Repo)
}
