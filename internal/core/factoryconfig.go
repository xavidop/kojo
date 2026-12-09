package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/factory"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// A repository that keeps its merge policy or schedules in .factory/ gets
// edits made in kōjō (the dashboard, the API, MCP, `kojo config apply`, a
// rollback) as a pull request that changes only that setting, because the
// next push's SyncRepo would undo an edit saved in kōjō alone (§17.9).

// FactoryProposal is an edit of a repository's settings/merge_policy or
// schedules, for ProposeFactoryChange.
type FactoryProposal struct {
	Repo, Object   string          // repository id; config.ObjMergePolicy or config.ObjSchedules
	Content        json.RawMessage // the new object, as PUT /config/object takes it
	Actor, Message string          // who asked, and their note
	// DryRun checks and builds everything and writes nothing: no commit,
	// no pull request, no audit entry, no metric.
	DryRun bool
}

// FactoryResult is what ProposeFactoryChange did.
type FactoryResult struct {
	// GitManaged is false when the repository does not keep the object in
	// .factory/: the caller writes a revision, as before.
	GitManaged bool
	// PullRequest is the pull request opened or updated; with DryRun, or
	// when Unchanged, the pending one, if any.
	PullRequest *forge.PullRequest
	// Updated is set when an open pull request got (or with DryRun would
	// get) a new commit.
	Updated bool
	// Unchanged is set when the file already makes this object: nothing
	// was pushed.
	Unchanged bool
	// Notes say what of the proposal was not written, such as
	// trigger_permission.
	Notes []string
}

// FactoryPending is the open pull request kōjō opened for an object.
type FactoryPending struct {
	Number int    `json:"number"`
	URL    string `json:"url"`
	// Content is the object the pull request's file makes, normalised as
	// SyncRepo would store it, so a second edit builds on the first.
	Content json.RawMessage `json:"content,omitempty"`
}

// FactoryState says whether a repository keeps an object in .factory/ and
// which pull request of kōjō's changes it.
type FactoryState struct {
	GitManaged bool
	// File is the object the default branch's file makes, normalised as
	// SyncRepo would store it: what an edit is made against when the scope
	// has no revision yet.
	File    json.RawMessage
	Pending *FactoryPending
}

var (
	// ErrFactoryUnparsable is a .factory file that does not parse, on the
	// default branch or on the pending pull request's branch (422).
	ErrFactoryUnparsable = errors.New("factory: a .factory file does not parse")
	// ErrFactoryConflict is a proposal kōjō refuses: a trigger_permission
	// it cannot carry, a branch that moved twice, a Move with nothing to
	// move (409).
	ErrFactoryConflict = errors.New("factory: refused")
	// ErrFactoryUnavailable is a forge that did not answer (503). Its text
	// is kōjō's own; the forge's is logged.
	ErrFactoryUnavailable = errors.New("factory: the forge did not answer")
)

// The branches kōjō writes .factory/ changes on, each followed by a short
// random suffix. Nothing else is written: never the default branch.
const (
	BranchMergePolicy = "kojo/config-merge-policy-"
	BranchSchedules   = "kojo/config-schedules-"
	BranchMove        = "kojo/config-move-to-repository-"
)

// objMove keys the Move's pull request among the pending ones.
const objMove = "move"

// pendingTTL is how long the list of open pull requests is reused for
// FactoryState, per repository.
const pendingTTL = 60 * time.Second

// changeMarker starts the part of a description a later edit rewrites.
const changeMarker = "<!-- kojo:config-change -->"

// FactoryObject reports whether object at scope is one a repository can
// keep in .factory/, and which repository.
func FactoryObject(scope, object string) (repo string, ok bool) {
	repo, ok = strings.CutPrefix(scope, "repo:")
	if !ok || repo == "" || (object != config.ObjMergePolicy && object != config.ObjSchedules) {
		return "", false
	}
	return repo, true
}

func factoryPath(object string) string {
	if object == config.ObjMergePolicy {
		return factory.FactoryPath
	}
	return factory.SchedulesPath
}

func factoryFileName(object string) string {
	return strings.TrimPrefix(factoryPath(object), skills.FactoryDir+"/")
}

func branchPrefix(object string) string {
	switch object {
	case config.ObjMergePolicy:
		return BranchMergePolicy
	case config.ObjSchedules:
		return BranchSchedules
	}
	return BranchMove
}

func factoryTitle(object string) string {
	if object == config.ObjMergePolicy {
		return "Update the merge policy"
	}
	return "Update the schedules"
}

// shortID is a short random branch suffix.
func shortID() string {
	id := store.NewID("c")
	return id[len(id)-6:]
}

// mention is an @ that starts a mention: at the start or after anything
// that cannot be part of an address, so ana@acme.test stays readable.
var mention = regexp.MustCompile(`(^|[^\w.+-])@`)

// defuseMentions keeps text people wrote from notifying anyone.
func defuseMentions(s string) string { return mention.ReplaceAllString(s, "${1}@\u200b") }

// pendingEntry is the open pull requests of kōjō's on .factory/ of one
// repository, by object (and objMove), as listed at a time.
type pendingEntry struct {
	at  time.Time
	prs map[string]forge.PullRequest
}

// factorySource is a repository's .factory/ at its default branch.
type factorySource struct {
	id    string
	repo  forge.Repo
	f     forge.Forge
	info  *forge.RepoInfo
	layer *skills.RepoLayer
}

// unavailable logs a forge's failure and returns kōjō's own message.
func (e *Engine) unavailable(repoID, step string, err error) error {
	e.Log.Warn("factory: the forge did not answer", "repo", repoID, "step", step, "err", err)
	return fmt.Errorf("%w: could not read .factory/ of %s from the forge; try again", ErrFactoryUnavailable, repoID)
}

// factorySource reads .factory/ of a repository at its default branch. It
// is nil when kōjō cannot read the repository there at all: a forge that
// is not configured, or a repository the forge does not have.
func (e *Engine) factorySource(ctx context.Context, repoID string) (*factorySource, error) {
	repo, err := skills.ParseRepoID(repoID)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrRejected, err)
	}
	f, ok := e.Forges[repo.Forge]
	if !ok || e.Skills == nil {
		return nil, nil
	}
	info, err := f.GetRepo(ctx, repo)
	if errors.Is(err, forge.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, e.unavailable(repoID, "get repository", err)
	}
	layer, err := e.Skills.ReadRepo(ctx, repoID)
	if errors.Is(err, forge.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, e.unavailable(repoID, "read .factory", err)
	}
	return &factorySource{id: repoID, repo: repo, f: f, info: info, layer: layer}, nil
}

// managed reports whether the default branch keeps object in .factory/: a
// factory.yaml with a merge_policy key, or a schedules.yaml.
func (e *Engine) managed(src *factorySource, object string) (bool, error) {
	name := factoryFileName(object)
	if msg, ok := src.layer.Unreadable[name]; ok {
		return false, e.unavailable(src.id, "read "+name, errors.New(msg))
	}
	if msg, ok := src.layer.Problems[name]; ok {
		return false, fmt.Errorf("%w: .factory/%s does not parse: %s. Fix the file in git first", ErrFactoryUnparsable, name, msg)
	}
	if object == config.ObjMergePolicy {
		return src.layer.Factory != nil && src.layer.Factory.MergePolicy != nil, nil
	}
	return src.layer.Schedules != nil, nil
}

// orgTrigger is the org's trigger_permission, which SyncRepo gives every
// repository whose factory.yaml holds its merge policy.
func (e *Engine) orgTrigger() string {
	return e.Config.Snapshot("").MergePolicy.TriggerPermission
}

// triggerOverride refuses to move a repository's merge policy to git while
// the repository has a trigger_permission of its own, set in kōjō: after the
// merge SyncRepo would quietly replace it with the org's. A revision
// SyncRepo wrote counts as the org's.
func (e *Engine) triggerOverride(repoID string) error {
	rev, ok := e.Config.Active(store.RepoScope(repoID), config.ObjMergePolicy)
	if !ok || strings.HasPrefix(rev.Author, "git:") {
		return nil
	}
	var mp config.MergePolicy
	if err := json.Unmarshal(rev.Content, &mp); err != nil || mp.Inherit {
		return nil
	}
	mp.ApplyDefaults()
	if org := e.orgTrigger(); mp.TriggerPermission != org {
		return fmt.Errorf("%w: this repository's trigger_permission is %s and the org's is %s: .factory/factory.yaml cannot set it, so after the merge the repository would take the org's. Set trigger_permission at the org, or remove the repository's override first",
			ErrFactoryConflict, mp.TriggerPermission, org)
	}
	return nil
}

// listPending lists the open pull requests kōjō opened on .factory/ of a
// repository, by object, and keeps the list for FactoryState.
func (e *Engine) listPending(ctx context.Context, src *factorySource) (map[string]forge.PullRequest, error) {
	prs, err := e.botPullRequests(ctx, src)
	if err != nil {
		return nil, err
	}
	out := map[string]forge.PullRequest{}
	for _, pr := range prs {
		for _, object := range []string{config.ObjMergePolicy, config.ObjSchedules, objMove} {
			if _, seen := out[object]; !seen && strings.HasPrefix(pr.Head, branchPrefix(object)) {
				out[object] = pr
			}
		}
	}
	e.factoryMu.Lock()
	if e.factoryPending == nil {
		e.factoryPending = map[string]pendingEntry{}
	}
	e.factoryPending[src.id] = pendingEntry{at: e.now(), prs: out}
	e.factoryMu.Unlock()
	return out, nil
}

// botPullRequests is the open pull requests kōjō's own account opened in
// the repository, among the 200 most recently updated. A forge that fails
// to answer is ErrFactoryUnavailable.
func (e *Engine) botPullRequests(ctx context.Context, src *factorySource) ([]forge.PullRequest, error) {
	bot, err := src.f.BotLogin(ctx)
	if err != nil {
		return nil, e.unavailable(src.id, "bot login", err)
	}
	prs, err := src.f.ListPullRequests(ctx, src.repo, forge.ListPullRequestsOptions{State: forge.PROpen, Limit: 200})
	if err != nil {
		return nil, e.unavailable(src.id, "list pull requests", err)
	}
	var out []forge.PullRequest
	for _, pr := range prs {
		if strings.EqualFold(pr.Author, bot) {
			out = append(out, pr)
		}
	}
	return out, nil
}

// cachedPending is listPending, reused for pendingTTL.
func (e *Engine) cachedPending(ctx context.Context, src *factorySource) (map[string]forge.PullRequest, error) {
	e.factoryMu.Lock()
	ent, ok := e.factoryPending[src.id]
	e.factoryMu.Unlock()
	if ok && e.now().Before(ent.at.Add(pendingTTL)) {
		return ent.prs, nil
	}
	return e.listPending(ctx, src)
}

// rememberPending records a pull request kōjō just opened or wrote to, so
// the next FactoryState sees it at once.
func (e *Engine) rememberPending(repoID, object string, pr forge.PullRequest) {
	e.factoryMu.Lock()
	defer e.factoryMu.Unlock()
	if e.factoryPending == nil {
		e.factoryPending = map[string]pendingEntry{}
	}
	ent, ok := e.factoryPending[repoID]
	prs := map[string]forge.PullRequest{}
	if ok {
		for k, v := range ent.prs {
			prs[k] = v
		}
	} else {
		ent.at = e.now()
	}
	prs[object] = pr
	e.factoryPending[repoID] = pendingEntry{at: ent.at, prs: prs}
}

// normSchedules makes two lists that mean the same compare equal: an empty
// list is empty, not nil, and an empty repos list is none.
func normSchedules(s config.Schedules) config.Schedules {
	out := config.Schedules{Schedules: make([]config.Schedule, 0, len(s.Schedules))}
	for _, sc := range s.Schedules {
		if len(sc.Repos) == 0 {
			sc.Repos = nil
		}
		out.Schedules = append(out.Schedules, sc)
	}
	return out
}

// fileObject is the object a .factory file makes, normalised as SyncRepo
// stores it. A factory.yaml without a merge_policy key makes nil: the
// org's policy.
func fileObject(object string, data []byte, org string) (any, error) {
	if object == config.ObjMergePolicy {
		f, err := skills.ParseFactory(data)
		if err != nil {
			return nil, err
		}
		if f.MergePolicy == nil {
			return nil, nil
		}
		return skills.SyncedMergePolicy(*f.MergePolicy, org), nil
	}
	s, err := skills.ParseSchedules(data)
	if err != nil {
		return nil, err
	}
	return normSchedules(*s), nil
}

// layerObject is the object the default branch's file makes.
func layerObject(layer *skills.RepoLayer, object, org string) any {
	if object == config.ObjMergePolicy {
		if layer.Factory == nil || layer.Factory.MergePolicy == nil {
			return nil
		}
		return skills.SyncedMergePolicy(*layer.Factory.MergePolicy, org)
	}
	if layer.Schedules == nil {
		return normSchedules(config.Schedules{})
	}
	return normSchedules(*layer.Schedules)
}

// describeChange is the change from before to after as diff lines.
func describeChange(object string, before, after any) string {
	if object == config.ObjMergePolicy {
		b, _ := before.(config.MergePolicy)
		a, _ := after.(config.MergePolicy)
		return factory.DescribeMergePolicy(b, a)
	}
	b, _ := before.(config.Schedules)
	a, _ := after.(config.Schedules)
	return factory.DescribeSchedules(b, a)
}

// factoryBuild is a .factory file edited to make a proposal.
type factoryBuild struct {
	before    any // what the file made
	out       []byte
	unchanged bool
}

// buildFactory reads the file at the pending pull request's head (or the
// default branch's) and edits it to make want (nil: take the merge policy
// back to the org's). The result must parse back into want.
func (e *Engine) buildFactory(ctx context.Context, src *factorySource, object string, pending *forge.PullRequest, want any, org string) (*factoryBuild, error) {
	ref, where := src.layer.SHA, "the default branch"
	if pending != nil {
		ref, where = pending.HeadSHA, fmt.Sprintf("pull request #%d", pending.Number)
	}
	path := factoryPath(object)
	data, err := src.f.GetFile(ctx, src.repo, ref, path)
	switch {
	case errors.Is(err, forge.ErrNotFound) && pending != nil:
		return nil, fmt.Errorf("%w: %s no longer has %s: put it back, or close the pull request", ErrFactoryConflict, where, path)
	case err != nil:
		return nil, e.unavailable(src.id, "read "+path, err)
	}
	before, err := fileObject(object, data, org)
	if err != nil {
		return nil, fmt.Errorf("%w: %s on %s does not parse: %v. Fix the file first", ErrFactoryUnparsable, path, where, err)
	}
	b := &factoryBuild{before: before}
	switch {
	case object == config.ObjMergePolicy && before == nil:
		if want == nil {
			b.unchanged = true
			return b, nil
		}
		return nil, fmt.Errorf("%w: %s takes the merge policy back to the org's: merge or close it before another change", ErrFactoryConflict, where)
	case want == nil:
		b.out, err = factory.RemoveMergePolicy(data)
	case reflect.DeepEqual(before, want):
		b.unchanged = true
		return b, nil
	case object == config.ObjMergePolicy:
		b.out, err = factory.EditMergePolicy(data, before.(config.MergePolicy), want.(config.MergePolicy))
	default:
		b.out, err = factory.EditSchedules(data, want.(config.Schedules))
	}
	if err != nil {
		e.Log.Error("factory: could not edit the file", "repo", src.id, "file", path, "err", err)
		return nil, fmt.Errorf("factory: could not edit %s: %w", path, err)
	}
	got, err := fileObject(object, b.out, org)
	if err != nil || !reflect.DeepEqual(got, want) {
		e.Log.Error("factory: the edited file does not make the proposal", "repo", src.id, "file", path,
			"err", err, "got", fmt.Sprintf("%+v", got), "want", fmt.Sprintf("%+v", want))
		return nil, fmt.Errorf("factory: the edited %s does not make the proposal", path)
	}
	return b, nil
}

// ProposeFactoryChange is the one path every writer of a repository's
// merge policy or schedules takes. When the repository keeps the object in
// .factory/ at its default branch, the edit becomes a commit to kōjō's open
// pull request for that object, or a new pull request, and no revision is
// written: the live setting changes when the merge's push runs SyncRepo.
// Otherwise GitManaged is false and the caller writes a revision.
func (e *Engine) ProposeFactoryChange(ctx context.Context, p FactoryProposal) (*FactoryResult, error) {
	e.init()
	res, err := e.proposeFactory(ctx, p)
	if err != nil && !p.DryRun && (errors.Is(err, ErrFactoryConflict) || errors.Is(err, ErrFactoryUnparsable)) {
		e.Metrics.configProposal(p.Object, "refused")
	}
	return res, err
}

func (e *Engine) proposeFactory(ctx context.Context, p FactoryProposal) (*FactoryResult, error) {
	if _, ok := FactoryObject(store.RepoScope(p.Repo), p.Object); !ok {
		return nil, fmt.Errorf("%w: only a repository's %s and %s can be proposed to .factory/", ErrRejected, config.ObjMergePolicy, config.ObjSchedules)
	}
	v, err := config.DecodeObject(p.Object, p.Content)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrRejected, err)
	}
	src, err := e.factorySource(ctx, p.Repo)
	if err != nil {
		return nil, err
	}
	if src == nil {
		return &FactoryResult{}, nil
	}
	managed, err := e.managed(src, p.Object)
	if err != nil {
		return nil, err
	}
	if !managed {
		if err := e.moveOpen(ctx, src, p.Object); err != nil {
			return nil, err
		}
		return &FactoryResult{}, nil
	}

	org := e.orgTrigger()
	res := &FactoryResult{GitManaged: true}
	var want any
	triggerNote := false
	if p.Object == config.ObjMergePolicy {
		if err := e.triggerOverride(p.Repo); err != nil {
			return nil, err
		}
		mp := v.(config.MergePolicy)
		if !mp.Inherit {
			if mp.TriggerPermission != "" && mp.TriggerPermission != org {
				triggerNote = true
				res.Notes = append(res.Notes, fmt.Sprintf("trigger_permission is not written: .factory/factory.yaml cannot set it, and the repository takes the org's (%s).", org))
			}
			want = skills.SyncedMergePolicy(mp, org)
		}
	} else {
		want = normSchedules(v.(config.Schedules))
	}

	prs, err := e.listPending(ctx, src)
	if err != nil {
		return nil, err
	}
	var pending *forge.PullRequest
	if pr, ok := prs[p.Object]; ok {
		pending = &pr
	}
	b, err := e.buildFactory(ctx, src, p.Object, pending, want, org)
	if err != nil {
		return nil, err
	}
	if b.unchanged {
		if triggerNote {
			return nil, fmt.Errorf("%w: trigger_permission cannot be set in .factory/factory.yaml: set it in the org's merge policy", ErrFactoryConflict)
		}
		res.Unchanged, res.PullRequest = true, pending
		return res, nil
	}
	if p.DryRun {
		res.PullRequest, res.Updated = pending, pending != nil
		return res, nil
	}

	orig := layerObject(src.layer, p.Object, org)
	tail := factoryChangeSection(p.Object, orig, want)
	message := factoryTitle(p.Object) + "\n\n"
	if m := strings.TrimSpace(p.Message); m != "" {
		message += m + "\n\n"
	}
	message += "Asked by " + p.Actor + " in kōjō."
	change := func(out []byte) []forge.FileChange {
		return []forge.FileChange{{Path: factoryPath(p.Object), Content: out}}
	}

	var pr forge.PullRequest
	if pending != nil {
		sha, err := src.f.CommitFiles(forge.WithExpectedHead(ctx, pending.HeadSHA), src.repo, pending.Head, message, change(b.out))
		if errors.Is(err, forge.ErrHeadMoved) {
			// Someone pushed to the branch: build on their commit, once.
			fresh, gerr := src.f.GetPR(ctx, src.repo, pending.Number)
			if gerr != nil {
				return nil, e.unavailable(src.id, "get pull request", gerr)
			}
			pending = fresh
			if b, err = e.buildFactory(ctx, src, p.Object, pending, want, org); err != nil {
				return nil, err
			}
			if b.unchanged {
				res.Unchanged = true
				return res, nil
			}
			sha, err = src.f.CommitFiles(forge.WithExpectedHead(ctx, pending.HeadSHA), src.repo, pending.Head, message, change(b.out))
			if errors.Is(err, forge.ErrHeadMoved) {
				return nil, fmt.Errorf("%w: the pull request's branch moved while kōjō was writing to it; try again", ErrFactoryConflict)
			}
		}
		if err != nil {
			return nil, e.writeFailed(src.id, "commit", err)
		}
		pr = *pending
		pr.HeadSHA = sha
		res.Updated = true

		note := defuseMentions(p.Actor) + " added a change in kōjō"
		if m := strings.TrimSpace(p.Message); m != "" {
			note += ": " + defuseMentions(m)
		}
		note += ".\n\n```diff\n" + describeChange(p.Object, b.before, want) + "```\n"
		if want == nil {
			note = defuseMentions(p.Actor) + " added a change in kōjō: the `merge_policy` key is removed.\n"
		}
		if _, err := src.f.Comment(ctx, src.repo, pr.Number, note); err != nil {
			e.Log.Warn("factory: could not comment on the pull request", "repo", src.id, "pr", pr.Number, "err", err)
		}
		head, _, found := strings.Cut(pending.Body, changeMarker)
		if !found {
			head = strings.TrimRight(pending.Body, "\n") + "\n\n"
		}
		if err := src.f.UpdatePR(ctx, src.repo, pr.Number, "", fitBody(head, tail)); err != nil {
			e.Log.Warn("factory: could not update the pull request's description", "repo", src.id, "pr", pr.Number, "err", err)
		}
	} else {
		branch := branchPrefix(p.Object) + shortID()
		if err := src.f.CreateBranch(ctx, src.repo, branch, src.layer.SHA); err != nil {
			return nil, e.writeFailed(src.id, "create branch", err)
		}
		sha, err := src.f.CommitFiles(forge.WithExpectedHead(ctx, src.layer.SHA), src.repo, branch, message, change(b.out))
		if err != nil {
			return nil, e.writeFailed(src.id, "commit", err)
		}
		opened, err := src.f.OpenPR(ctx, src.repo, forge.PRRequest{
			Head: branch, Base: src.info.DefaultBranch, Title: factoryTitle(p.Object),
			Body: fitBody(factoryAsker(p.Actor, p.Message), tail),
		})
		if err != nil {
			return nil, e.writeFailed(src.id, "open pull request", err)
		}
		pr = *opened
		pr.HeadSHA = sha
	}
	res.PullRequest = &pr
	e.rememberPending(src.id, p.Object, pr)

	outcome := "opened"
	if res.Updated {
		outcome = "updated"
	}
	e.Metrics.configProposal(p.Object, outcome)
	detail, _ := json.Marshal(map[string]any{
		"scope": store.RepoScope(src.id), "object": p.Object, "pull_request": pr.HTMLURL,
		"updated": res.Updated, "message": p.Message,
	})
	if err := e.Store.AppendAudit(context.WithoutCancel(ctx), store.AuditEntry{
		Actor: p.Actor, Action: "config.propose", Target: store.RepoScope(src.id) + "/" + p.Object, Detail: detail,
	}); err != nil {
		e.Log.Error("audit write failed", "action", "config.propose", "repo", src.id, "err", err)
	}
	return res, nil
}

// writeFailed logs a forge's refusal of a write and returns kōjō's own
// message.
func (e *Engine) writeFailed(repoID, step string, err error) error {
	e.Log.Warn("factory: the forge refused a write", "repo", repoID, "step", step, "err", err)
	return fmt.Errorf("%w: could not write to %s through the forge; try again", ErrFactoryUnavailable, repoID)
}

// factoryAsker is the head of a proposal's description: who asked, and
// their note.
func factoryAsker(actor, message string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s asked for this change in kōjō.\n\n", defuseMentions(actor))
	if m := strings.TrimSpace(message); m != "" {
		for line := range strings.SplitSeq(m, "\n") {
			b.WriteString("> " + defuseMentions(line) + "\n")
		}
		b.WriteString("\n")
	}
	return b.String()
}

// factoryChangeSection is the part of a proposal's description each edit
// writes again: the whole change from the default branch, and how it
// applies.
func factoryChangeSection(object string, orig, want any) string {
	var b strings.Builder
	b.WriteString(changeMarker + "\n## The change\n\n")
	if want == nil {
		b.WriteString("The `merge_policy` key is removed: the repository takes the org's merge policy.\n\n")
	} else {
		b.WriteString("```diff\n" + describeChange(object, orig, want) + "```\n\n")
	}
	b.WriteString("Merging this applies it: kōjō reads `.factory/` on the push.\n")
	if mp, ok := want.(config.MergePolicy); ok && mp.Mode == config.MergeAuto {
		b.WriteString("\n`mode: auto_merge` applies only where an admin allowed auto-merge for this repository; elsewhere kōjō asks first.\n")
	}
	return b.String()
}

// FactoryState says whether a repository keeps object in .factory/ at its
// default branch, and which open pull request of kōjō's changes it, with
// the object that pull request's file makes. The list of pull requests is
// reused for a minute; a proposal made here updates it at once.
func (e *Engine) FactoryState(ctx context.Context, repoID, object string) (*FactoryState, error) {
	e.init()
	if _, ok := FactoryObject(store.RepoScope(repoID), object); !ok {
		return &FactoryState{}, nil
	}
	src, err := e.factorySource(ctx, repoID)
	if err != nil {
		return nil, err
	}
	if src == nil {
		return &FactoryState{}, nil
	}
	managed, err := e.managed(src, object)
	if err != nil {
		return nil, err
	}
	if !managed {
		return &FactoryState{}, nil
	}
	st := &FactoryState{GitManaged: true}
	st.File, _ = json.Marshal(layerObject(src.layer, object, e.orgTrigger()))
	prs, err := e.cachedPending(ctx, src)
	if err != nil {
		return nil, err
	}
	pr, ok := prs[object]
	if !ok {
		return st, nil
	}
	st.Pending = &FactoryPending{Number: pr.Number, URL: pr.HTMLURL}
	data, err := src.f.GetFile(ctx, src.repo, pr.HeadSHA, factoryPath(object))
	if err != nil {
		e.Log.Warn("factory: could not read the pending pull request's file", "repo", repoID, "pr", pr.Number, "err", err)
		return st, nil
	}
	obj, err := fileObject(object, data, e.orgTrigger())
	if err != nil {
		return st, nil
	}
	if obj == nil {
		obj = config.MergePolicy{Inherit: true}
	}
	st.Pending.Content, _ = json.Marshal(obj)
	return st, nil
}
