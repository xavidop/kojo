package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/factory"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// Moving a repository's settings to git (§17.9): one pull request that
// writes the merge policy and schedules set in kōjō into .factory/. Once it
// is merged, the push's SyncRepo reads them from there, and later edits in
// kōjō become pull requests.

// FactoryMove is the pull request MoveFactory opened.
type FactoryMove struct {
	PullRequest *forge.PullRequest
	// Created are the files the pull request creates, or gives their
	// merge_policy key: ".factory/factory.yaml", ".factory/schedules.yaml".
	Created []string
	// LeftAlone are the files that exist and stay as they are.
	LeftAlone []string
}

// FactoryFiles is which of the files kōjō's settings can live in a
// repository's default branch has.
type FactoryFiles struct {
	FactoryYAML    bool `json:"factory_yaml"`
	MergePolicyKey bool `json:"merge_policy_key"`
	SchedulesYAML  bool `json:"schedules_yaml"`
	// Movable is true when neither file exists, or factory.yaml exists
	// without a merge_policy key: what the dashboard offers a move for.
	Movable bool `json:"movable"`
}

const (
	moveTitle   = "Keep kōjō's settings for this repository in .factory/"
	moveMessage = "Move kōjō's settings for this repository to .factory/"
)

// factoryReadable refuses a layer whose factory.yaml or schedules.yaml the
// forge listed but kōjō could not read, or that does not parse.
func (e *Engine) factoryReadable(repoID string, layer *skills.RepoLayer) error {
	for _, name := range []string{"factory.yaml", "schedules.yaml"} {
		if msg, ok := layer.Unreadable[name]; ok {
			return e.unavailable(repoID, "read "+name, errors.New(msg))
		}
		if msg, ok := layer.Problems[name]; ok {
			return fmt.Errorf("%w: .factory/%s does not parse: %s; fix .factory/%s first", ErrFactoryUnparsable, name, msg, name)
		}
	}
	return nil
}

// moveOpen refuses an edit of object kept in kōjō while kōjō's pull request
// that moves the repository's settings to .factory/ is open and writes that
// object: its merge would replace a revision saved now.
func (e *Engine) moveOpen(ctx context.Context, src *factorySource, object string) error {
	prs, err := e.listPending(ctx, src)
	if err != nil {
		return err
	}
	pr, ok := prs[objMove]
	if !ok {
		return nil
	}
	name := factoryFileName(object)
	data, err := src.f.GetFile(ctx, src.repo, pr.HeadSHA, factoryPath(object))
	if errors.Is(err, forge.ErrNotFound) {
		return nil
	}
	if err != nil {
		return e.unavailable(src.id, "read the move's "+name, err)
	}
	if obj, err := fileObject(object, data, e.orgTrigger()); err == nil && obj == nil {
		return nil // a factory.yaml the move leaves without a merge_policy key
	}
	return fmt.Errorf("%w: kōjō's pull request that moves this repository's settings to .factory/ is open: %s. It writes .factory/%s, so an edit saved here now would be replaced when it merges. Merge or close it first",
		ErrFactoryConflict, pr.HTMLURL, name)
}

// FactoryFiles reads .factory/ of a repository's default branch, and no
// pull request.
func (e *Engine) FactoryFiles(ctx context.Context, repoID string) (*FactoryFiles, error) {
	repo, err := skills.ParseRepoID(repoID)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrRejected, err)
	}
	if _, ok := e.Forges[repo.Forge]; !ok || e.Skills == nil {
		return nil, fmt.Errorf("%w: no forge %s is configured", ErrRejected, repo.Forge)
	}
	layer, err := e.Skills.ReadRepo(ctx, repoID)
	if errors.Is(err, forge.ErrNotFound) {
		return nil, fmt.Errorf("%w: the forge does not have %s", ErrRejected, repoID)
	}
	if err != nil {
		return nil, e.unavailable(repoID, "read .factory", err)
	}
	if err := e.factoryReadable(repoID, layer); err != nil {
		return nil, err
	}
	f := &FactoryFiles{
		FactoryYAML:    layer.Factory != nil,
		MergePolicyKey: layer.Factory != nil && layer.Factory.MergePolicy != nil,
		SchedulesYAML:  layer.Schedules != nil,
	}
	f.Movable = (!f.FactoryYAML && !f.SchedulesYAML) || (f.FactoryYAML && !f.MergePolicyKey)
	return f, nil
}

// MoveFactory opens one pull request that writes a repository's merge
// policy and schedules, as set in kōjō, into .factory/. A file that exists
// is left alone, except a factory.yaml without a merge_policy key, which
// gains one.
func (e *Engine) MoveFactory(ctx context.Context, repoID, actor string) (*FactoryMove, error) {
	e.init()
	mv, err := e.moveFactory(ctx, repoID, actor)
	if err != nil && (errors.Is(err, ErrFactoryConflict) || errors.Is(err, ErrFactoryUnparsable)) {
		e.Metrics.configProposal(objMove, "refused")
	}
	return mv, err
}

// scopeObjects is the export MoveFactory builds the files from: the org's
// merge policy (for its trigger_permission) and the repository's merge
// policy and schedules, as active now. Skills are not moved.
func (e *Engine) scopeObjects(scope string) (*config.Export, error) {
	doc := &config.Export{Version: 1}
	for _, o := range [][2]string{
		{store.ScopeOrg, config.ObjMergePolicy}, {scope, config.ObjMergePolicy}, {scope, config.ObjSchedules},
	} {
		rev, ok := e.Config.Active(o[0], o[1])
		if !ok {
			continue
		}
		var content any
		if err := json.Unmarshal(rev.Content, &content); err != nil {
			return nil, fmt.Errorf("factory: %s/%s: %w", o[0], o[1], err)
		}
		doc.Objects = append(doc.Objects, config.ExportObject{Scope: o[0], Object: o[1], Content: content})
	}
	return doc, nil
}

func (e *Engine) moveFactory(ctx context.Context, repoID, actor string) (*FactoryMove, error) {
	src, err := e.factorySource(ctx, repoID)
	if err != nil {
		return nil, err
	}
	if src == nil {
		return nil, fmt.Errorf("%w: kōjō cannot read %s: its forge is not configured, or the forge does not have it", ErrRejected, repoID)
	}
	if err := e.factoryReadable(src.id, src.layer); err != nil {
		return nil, err
	}
	if err := e.triggerOverride(src.id); err != nil {
		return nil, err
	}
	prs, err := e.listPending(ctx, src)
	if err != nil {
		return nil, err
	}
	if pr, ok := prs[objMove]; ok {
		return nil, fmt.Errorf("%w: a move to the repository is already open: %s", ErrFactoryConflict, pr.HTMLURL)
	}

	scope := store.RepoScope(src.id)
	doc, err := e.scopeObjects(scope)
	if err != nil {
		return nil, err
	}
	planned := map[string][]byte{}
	if slices.ContainsFunc(doc.Objects, func(o config.ExportObject) bool { return o.Scope == scope }) {
		files, _, _, err := factory.Plan(doc, scope)
		if err != nil {
			return nil, fmt.Errorf("factory: %w", err)
		}
		for _, f := range files {
			planned[f.Path] = f.Data
		}
	}
	if len(planned) == 0 {
		return nil, fmt.Errorf("%w: nothing to move: %s has no merge policy of its own and no schedules", ErrFactoryConflict, scope)
	}

	org := e.orgTrigger()
	mv := &FactoryMove{}
	var changes []forge.FileChange
	var reasons []string
	created := func(path string, data []byte) {
		changes = append(changes, forge.FileChange{Path: path, Content: data})
		mv.Created = append(mv.Created, path)
	}

	// factory.yaml: the merge policy.
	var wantPolicy config.MergePolicy
	if data, ok := planned["factory.yaml"]; ok {
		rev, _ := e.Config.Active(scope, config.ObjMergePolicy)
		var mp config.MergePolicy
		if err := json.Unmarshal(rev.Content, &mp); err != nil {
			return nil, fmt.Errorf("factory: %s/%s: %w", scope, config.ObjMergePolicy, err)
		}
		wantPolicy = skills.SyncedMergePolicy(mp, org)
		switch {
		case src.layer.Factory == nil:
			created(factory.FactoryPath, data)
		case src.layer.Factory.MergePolicy != nil:
			mv.LeftAlone = append(mv.LeftAlone, factory.FactoryPath)
			reasons = append(reasons, factory.FactoryPath+" already holds a merge policy")
		default:
			cur, err := src.f.GetFile(ctx, src.repo, src.layer.SHA, factory.FactoryPath)
			if err != nil {
				return nil, e.unavailable(src.id, "read "+factory.FactoryPath, err)
			}
			out, err := factory.AddMergePolicy(cur, mp)
			if err != nil {
				return nil, fmt.Errorf("%w: kōjō cannot add a merge_policy key to %s (%v): add it in git", ErrFactoryConflict, factory.FactoryPath, err)
			}
			created(factory.FactoryPath, out)
		}
	} else {
		if src.layer.Factory != nil {
			mv.LeftAlone = append(mv.LeftAlone, factory.FactoryPath)
		}
		reasons = append(reasons, scope+" has no merge policy of its own")
	}

	// schedules.yaml: the schedules.
	var wantSchedules config.Schedules
	if data, ok := planned["schedules.yaml"]; ok {
		if src.layer.Schedules != nil {
			mv.LeftAlone = append(mv.LeftAlone, factory.SchedulesPath)
			reasons = append(reasons, factory.SchedulesPath+" already exists")
		} else {
			rev, _ := e.Config.Active(scope, config.ObjSchedules)
			if err := json.Unmarshal(rev.Content, &wantSchedules); err != nil {
				return nil, fmt.Errorf("factory: %s/%s: %w", scope, config.ObjSchedules, err)
			}
			created(factory.SchedulesPath, data)
		}
	} else {
		if src.layer.Schedules != nil {
			mv.LeftAlone = append(mv.LeftAlone, factory.SchedulesPath)
		}
		reasons = append(reasons, scope+" has no schedules")
	}

	if len(changes) == 0 {
		return nil, fmt.Errorf("%w: nothing to move: %s", ErrFactoryConflict, strings.Join(reasons, "; "))
	}

	// Every file written must make the setting it moves.
	for _, c := range changes {
		object, want := config.ObjMergePolicy, any(wantPolicy)
		if c.Path == factory.SchedulesPath {
			object, want = config.ObjSchedules, normSchedules(wantSchedules)
		}
		got, err := fileObject(object, c.Content, org)
		if err != nil || !reflect.DeepEqual(got, want) {
			e.Log.Error("factory: a moved file does not make the setting", "repo", src.id, "file", c.Path,
				"err", err, "got", fmt.Sprintf("%+v", got), "want", fmt.Sprintf("%+v", want))
			return nil, fmt.Errorf("factory: the written %s does not make %s's %s", c.Path, scope, object)
		}
	}

	branch := BranchMove + shortID()
	if err := src.f.CreateBranch(ctx, src.repo, branch, src.layer.SHA); err != nil {
		return nil, e.writeFailed(src.id, "create branch", err)
	}
	sha, err := src.f.CommitFiles(forge.WithExpectedHead(ctx, src.layer.SHA), src.repo, branch,
		moveMessage+"\n\nAsked by "+actor+" in kōjō.", changes)
	if err != nil {
		return nil, e.writeFailed(src.id, "commit", err)
	}
	opened, err := src.f.OpenPR(ctx, src.repo, forge.PRRequest{
		Head: branch, Base: src.info.DefaultBranch, Title: moveTitle, Body: moveBody(actor, mv),
	})
	if err != nil {
		return nil, e.writeFailed(src.id, "open pull request", err)
	}
	pr := *opened
	pr.HeadSHA = sha
	mv.PullRequest = &pr
	e.rememberPending(src.id, objMove, pr)

	e.Metrics.configProposal(objMove, "opened")
	detail, _ := json.Marshal(map[string]any{"pull_request": pr.HTMLURL, "created": mv.Created, "left_alone": mv.LeftAlone})
	if err := e.Store.AppendAudit(context.WithoutCancel(ctx), store.AuditEntry{
		Actor: actor, Action: "config.move", Target: scope, Detail: detail,
	}); err != nil {
		e.Log.Error("audit write failed", "action", "config.move", "repo", src.id, "err", err)
	}
	return mv, nil
}

// moveBody is the description of a move's pull request.
func moveBody(actor string, mv *FactoryMove) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s asked to keep kōjō's settings for this repository in `.factory/`.\n\n", defuseMentions(actor))
	b.WriteString("This pull request writes:\n\n")
	for _, p := range mv.Created {
		what := "the schedules set in kōjō"
		if p == factory.FactoryPath {
			what = "the merge policy set in kōjō (`trigger_permission` stays the org's)"
		}
		fmt.Fprintf(&b, "- `%s`: %s\n", p, what)
	}
	if len(mv.LeftAlone) > 0 {
		b.WriteString("\nLeft alone, as they are:\n\n")
		for _, p := range mv.LeftAlone {
			fmt.Fprintf(&b, "- `%s`\n", p)
		}
	}
	b.WriteString("\nMerging this makes these settings git-managed: later edits in kōjō open pull requests.\n")
	return b.String()
}
