package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
)

// Self-improvement. The factory sees how each of its skills does: the goal
// critic rejects some results and says why, maintainers leave review comments
// that become lessons, pull requests are closed unmerged or edited by a
// person before merging. When there is enough of that evidence for one skill
// in one scope, kōjō proposes a change to the skill's instructions or goals.
//
// A proposal is a skill draft whose author is kōjō. It is written by one
// model call from the evidence, checked in code against what a proposal may
// change (CompareSkills), measured by evals against the version in use, and
// then left for a person. Nothing in this package activates a draft: the
// only way a proposal becomes the skill in use is a person's approval in the
// dashboard.

// Evaluator runs skill evals. internal/eval implements it.
type Evaluator interface {
	// Start begins an eval of a draft of a skill and returns the run's ID
	// at once; the run continues in the background.
	Start(ctx context.Context, skill, draftID, author string) (string, error)
	// HasFixtures reports whether the skill has eval fixtures at all.
	HasFixtures(skill string) bool
}

// Triggers of a proposal.
const (
	TriggerSchedule = "schedule"
	TriggerManual   = "manual"
)

// BaselineAuthor is the author of the copy of the version in use that a
// proposal is measured against. Such a draft exists only while its eval
// runs; it is not a proposal and nobody edits or activates it.
const BaselineAuthor = store.ProposalAuthor + ":baseline"

const (
	// baselineMaxAge is how old an eval of the version in use may be for
	// the next proposal to compare itself with it instead of running it
	// again.
	baselineMaxAge = 7 * 24 * time.Hour
	// evalPatience is how long a proposal waits for its evals.
	evalPatience = 6 * time.Hour
	// improveEvery is how often the periodic check looks for skills with
	// enough evidence.
	improveEvery = 15 * time.Minute
)

// improvePoll is how often a proposal's session looks at its evals.
var improvePoll = 20 * time.Second

// skillInUse resolves the version of a skill a scope uses.
func (e *Engine) skillInUse(ctx context.Context, scope, name string) (*skills.Skill, *config.Snapshot, error) {
	repo := scopeRepo(scope)
	snap := e.Config.Snapshot(repo)
	set, err := e.Skills.Resolve(ctx, repo, snap)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve skills: %w", err)
	}
	sk, ok := set.Skills[name]
	if !ok {
		return nil, nil, fmt.Errorf("%w: %s does not resolve a skill named %s", ErrRejected, scope, name)
	}
	return sk, snap, nil
}

// evidenceWindow says where the evidence for the next proposal starts: at
// the beginning of the window, or when the last approved proposal was
// decided, because what came before was about the version it replaced.
// fresh is when the last proposal was made: the periodic check only acts on
// evidence newer than that.
func evidenceWindow(now time.Time, settings config.ImprovementSettings, earlier []store.Proposal) (from, fresh time.Time) {
	from = now.Add(-time.Duration(settings.WindowDays) * 24 * time.Hour)
	for _, p := range earlier {
		if p.Status == store.ProposalApproved && p.ClosedAt.After(from) {
			from = p.ClosedAt
			break
		}
	}
	fresh = from
	for _, p := range earlier {
		// A proposal whose session failed says nothing about the evidence.
		if p.Status != store.ProposalFailed {
			if p.CreatedAt.After(fresh) {
				fresh = p.CreatedAt
			}
			break
		}
	}
	return from, fresh
}

// StartImprovement queues the work of proposing a change to one skill of one
// scope, on behalf of someone who asked for it. It refuses when
// self-improvement is not turned on for the skill, when the evidence is
// below the threshold, and when the skill already has an open proposal.
func (e *Engine) StartImprovement(ctx context.Context, scope, skill, surface string, by store.Actor) (*store.Proposal, *store.Session, error) {
	e.init()
	settings := e.Config.Improvement(scope)
	if !settings.Covers(skill) {
		return nil, nil, fmt.Errorf("%w: self-improvement is not turned on for %s in %s: an admin enables it in the %s object of that scope",
			ErrRejected, skill, scope, config.ObjImprovement)
	}
	sk, snap, err := e.skillInUse(ctx, scope, skill)
	if err != nil {
		return nil, nil, err
	}
	if repo := scopeRepo(scope); repo != "" && !snap.RepoEnabled(repo) {
		return nil, nil, fmt.Errorf("%w: repository %s is not enabled", ErrRejected, repo)
	}
	now := time.Now().UTC()
	earlier, err := e.reapProposals(ctx, scope, skill)
	if err != nil {
		return nil, nil, err
	}
	if len(earlier) > 0 && store.ProposalOpen(earlier[0].Status) {
		return nil, nil, fmt.Errorf("%w: %s already has an open proposal in %s (%s, %s)", ErrRejected, skill, scope, earlier[0].ID, earlier[0].Status)
	}
	// Someone who asks by hand gets the whole window, not only what is new
	// since the last proposal: they may want another try after a rejection.
	from, _ := evidenceWindow(now, settings, earlier)
	runs, err := e.skillRuns(ctx, from)
	if err != nil {
		return nil, nil, err
	}
	ev, err := e.gather(ctx, runs, scope, sk, from, from, false)
	if err != nil {
		return nil, nil, err
	}
	if ev.Count < settings.MinEvidence {
		return nil, nil, fmt.Errorf("%w: not enough evidence to propose a change to %s: %d item(s) since %s, and %d are needed",
			ErrRejected, skill, ev.Count, from.Format("2006-01-02"), settings.MinEvidence)
	}
	return e.queueProposal(ctx, scope, skill, TriggerManual, surface, by, ev.Count)
}

// queueProposal records a proposal and enqueues the session that writes it.
func (e *Engine) queueProposal(ctx context.Context, scope, skill, trigger, surface string, by store.Actor, evidence int) (*store.Proposal, *store.Session, error) {
	p := &store.Proposal{Scope: scope, Skill: skill, Status: store.ProposalProposing, Trigger: trigger, RequestedBy: by.ID}
	if err := e.Store.PutProposal(ctx, p); err != nil {
		if errors.Is(err, store.ErrConflict) {
			return nil, nil, fmt.Errorf("%w: %s already has an open proposal in %s", ErrRejected, skill, scope)
		}
		return nil, nil, err
	}
	by.Trusted = true
	ses, err := e.Submit(ctx, store.Request{
		Surface: surface, Kind: store.KindImprove, Repo: scopeRepo(scope), ProposalID: p.ID, Actor: by,
		Title: "Improve the skill " + skill,
		Text:  fmt.Sprintf("Propose a change to the skill %s (%s) from %d piece(s) of evidence.", skill, scope, evidence),
	})
	if err != nil {
		p.Status, p.Note, p.ClosedAt = store.ProposalFailed, "the work could not be queued: "+err.Error(), time.Now().UTC()
		_ = e.Store.PutProposal(context.WithoutCancel(ctx), p)
		return nil, nil, err
	}
	p.SessionID = ses.ID
	if err := e.Store.PutProposal(ctx, p); err != nil {
		return nil, nil, err
	}
	e.Metrics.proposalStarted(scope, skill, trigger)
	e.auditProposal(ctx, by.ID, ses.ID, "skill.proposal.start", p, map[string]any{"trigger": trigger, "evidence": evidence})
	return p, ses, nil
}

// auditProposal writes an audit entry about a proposal. Its target is the
// skill, as for skill.activate, so the history of a skill reads in one place.
func (e *Engine) auditProposal(ctx context.Context, actor, sessionID, action string, p *store.Proposal, detail map[string]any) {
	if detail == nil {
		detail = map[string]any{}
	}
	detail["proposal"] = p.ID
	d, _ := json.Marshal(detail)
	err := e.Store.AppendAudit(context.WithoutCancel(ctx), store.AuditEntry{Actor: firstNonEmpty(actor, store.ProposalAuthor), SessionID: sessionID,
		Action: action, Target: p.Scope + "/" + p.Skill, Detail: d})
	if err != nil {
		e.Log.Error("audit write failed", "action", action, "err", err)
	}
}

// updateProposal applies change to a proposal and stores it, reading it
// again when someone else wrote it in between (a person deciding while the
// session measures). change returns false to leave the proposal as it is.
func (e *Engine) updateProposal(ctx context.Context, id string, change func(p *store.Proposal) bool) (*store.Proposal, error) {
	for try := 0; ; try++ {
		p, err := e.Store.GetProposal(ctx, id)
		if err != nil {
			return nil, err
		}
		if !change(p) {
			return p, nil
		}
		err = e.Store.PutProposal(ctx, p)
		if err == nil {
			return p, nil
		}
		if !errors.Is(err, store.ErrConflict) || try >= 3 {
			return nil, err
		}
	}
}

// dropDrafts deletes a proposal's draft and the copy of the version in use
// it was measured against.
func (e *Engine) dropDrafts(ctx context.Context, p *store.Proposal) {
	drafts, err := e.Store.ListDrafts(ctx, p.Scope)
	if err != nil {
		e.Log.Warn("list the drafts of a proposal", "proposal", p.ID, "err", err)
		return
	}
	for _, d := range drafts {
		if d.ProposalID != p.ID {
			continue
		}
		if err := e.Store.DeleteDraft(ctx, d.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
			e.Log.Warn("delete the draft of a proposal", "proposal", p.ID, "draft", d.ID, "err", err)
		}
	}
}

// closeProposal ends a proposal that is still open with a final status,
// removes its drafts, and records it. It returns the proposal as it is
// afterwards; one that was closed already is left alone.
func (e *Engine) closeProposal(ctx context.Context, id, status, note, actor, sessionID string, detail map[string]any) (*store.Proposal, error) {
	ctx = context.WithoutCancel(ctx)
	closed := false
	p, err := e.updateProposal(ctx, id, func(p *store.Proposal) bool {
		if !store.ProposalOpen(p.Status) {
			return false
		}
		p.Status, p.Note, p.DraftID, p.ClosedAt = status, note, "", time.Now().UTC()
		closed = true
		return true
	})
	if err != nil || !closed {
		return p, err
	}
	e.dropDrafts(ctx, p)
	e.Metrics.proposalOutcome(p.Scope, p.Skill, status)
	if detail == nil {
		detail = map[string]any{}
	}
	detail["status"], detail["note"] = status, note
	e.auditProposal(ctx, actor, sessionID, "skill.proposal.close", p, detail)
	return p, nil
}

// reapProposals returns the proposals of a skill in a scope, newest first,
// after closing an open one whose session is over: a session that was
// cancelled while queued never got to close its own proposal, and would
// otherwise block the skill for good.
func (e *Engine) reapProposals(ctx context.Context, scope, skill string) ([]store.Proposal, error) {
	list, err := e.Store.ListProposals(ctx, store.ProposalFilter{Scope: scope, Skill: skill, Limit: 20})
	if err != nil {
		return nil, err
	}
	for i := range list {
		p := &list[i]
		if p.Status != store.ProposalProposing && p.Status != store.ProposalEvaluating {
			continue
		}
		over := p.SessionID == "" && time.Since(p.CreatedAt) > time.Minute
		if p.SessionID != "" {
			ses, err := e.Store.GetSession(ctx, p.SessionID)
			over = errors.Is(err, store.ErrNotFound) || (err == nil && ses.Status.Terminal())
		}
		if !over {
			continue
		}
		closed, err := e.closeProposal(ctx, p.ID, store.ProposalFailed, "its session ended before the proposal was finished", "", p.SessionID, nil)
		if err != nil {
			return nil, err
		}
		list[i] = *closed
	}
	return list, nil
}

// ImproveTick is the periodic check: for every scope where self-improvement
// is on and every skill it covers, it queues a proposal when the skill has
// no open one, its cooldown has passed, and enough evidence has gathered
// since the last proposal. It returns how many it queued. It does nothing
// when another replica leads.
func (e *Engine) ImproveTick(ctx context.Context, now time.Time) (int, error) {
	e.init()
	scopes := e.Config.ImprovementScopes()
	if len(scopes) == 0 {
		return 0, nil
	}
	release, ok, err := e.Store.TryLead(ctx, "improve")
	if err != nil || !ok {
		return 0, err
	}
	defer release()

	queued := 0
	var errs []error
	// The skill runs are read once, for the longest window, and only when
	// some skill is past its cooldown.
	var runs []skillRun
	var runsSince time.Time
	for _, scope := range scopes {
		settings := e.Config.Improvement(scope)
		repo := scopeRepo(scope)
		snap := e.Config.Snapshot(repo)
		if repo != "" && !snap.RepoEnabled(repo) {
			continue
		}
		set, err := e.Skills.Resolve(ctx, repo, snap)
		if err != nil {
			errs = append(errs, fmt.Errorf("improve %s: %w", scope, err))
			continue
		}
		for _, name := range set.Names() {
			if !settings.Covers(name) {
				continue
			}
			earlier, err := e.reapProposals(ctx, scope, name)
			if err != nil {
				errs = append(errs, fmt.Errorf("improve %s/%s: %w", scope, name, err))
				continue
			}
			if len(earlier) > 0 && store.ProposalOpen(earlier[0].Status) {
				continue
			}
			from, fresh := evidenceWindow(now, settings, earlier)
			if last := lastCounted(earlier); last != nil && now.Sub(last.CreatedAt) < time.Duration(settings.CooldownDays)*24*time.Hour {
				continue
			}
			if runs == nil || from.Before(runsSince) {
				if runs, err = e.skillRuns(ctx, from); err != nil {
					return queued, err
				}
				runsSince = from
				if runs == nil {
					runs = []skillRun{}
				}
			}
			ev, err := e.gather(ctx, runs, scope, set.Skills[name], from, fresh, false)
			if err != nil {
				errs = append(errs, fmt.Errorf("improve %s/%s: %w", scope, name, err))
				continue
			}
			if ev.Fresh < settings.MinEvidence {
				continue
			}
			_, _, err = e.queueProposal(ctx, scope, name, TriggerSchedule, "schedule", store.Actor{ID: store.ProposalAuthor}, ev.Fresh)
			if err != nil && !errors.Is(err, ErrRejected) {
				errs = append(errs, fmt.Errorf("improve %s/%s: %w", scope, name, err))
				continue
			}
			if err == nil {
				queued++
			}
		}
	}
	if queued > 0 {
		e.Log.Info("self-improvement queued proposals", "proposals", queued)
	}
	return queued, errors.Join(errs...)
}

// lastCounted is the newest proposal that counts for the cooldown: one whose
// session failed before a result does not.
func lastCounted(earlier []store.Proposal) *store.Proposal {
	for i := range earlier {
		if earlier[i].Status != store.ProposalFailed {
			return &earlier[i]
		}
	}
	return nil
}

// improveWhenDue runs the periodic check every improveEvery. The scheduler
// loop calls it on each of its own ticks.
func (e *Engine) improveWhenDue(ctx context.Context, now time.Time) {
	if now.Before(e.improveNext) {
		return
	}
	e.improveNext = now.Add(improveEvery)
	if _, err := e.ImproveTick(ctx, now); err != nil && ctx.Err() == nil {
		e.Log.Error("self-improvement", "err", err)
	}
}

// CompareWithInUse compares skill files with the version of the skill a
// scope uses now. The dashboard calls it for a proposal's draft, so what the
// approver is told a proposal loosens, and the refusal of one that widens
// the skill, are about the draft as it is and the skill as it is.
func (e *Engine) CompareWithInUse(ctx context.Context, scope, name string, files map[string]string) (SkillChange, error) {
	cur, _, err := e.skillInUse(ctx, scope, name)
	if err != nil {
		return SkillChange{}, err
	}
	next, err := skills.Parse(files)
	if err != nil {
		return SkillChange{}, fmt.Errorf("%w: the proposal does not validate: %v", ErrRejected, err)
	}
	return CompareSkills(cur, next), nil
}

// ProposalEdited records that a person changed a proposal's draft: who, the
// files as they are now and what they loosen. What was measured was the
// earlier content, so the proposal's eval no longer stands: the comparison
// keeps the version in use's run, and the draft's next eval is the one
// shown against it.
func (e *Engine) ProposalEdited(ctx context.Context, id, by string, files map[string]string, change SkillChange) (*store.Proposal, error) {
	return e.updateProposal(ctx, id, func(p *store.Proposal) bool {
		if !store.ProposalOpen(p.Status) {
			return false
		}
		// Everyone who edited it, not only the last: none of them may
		// approve it under require_second_reviewer. A proposal edited
		// before editors were kept starts from its last editor.
		if len(p.Editors) == 0 && p.EditedBy != "" {
			p.Editors = []string{p.EditedBy}
		}
		if !slices.Contains(p.Editors, by) {
			p.Editors = append(p.Editors, by)
		}
		p.EditedBy, p.Files, p.Loosens = by, maps.Clone(files), change.Loosens
		p.EvalRunID, p.PassRate = "", 0
		p.Note = "Edited by " + by + " after it was written: what was measured is the earlier content."
		if p.Measured {
			p.Note += " Run an eval of the draft before approving it."
		}
		return true
	})
}

// ProposalApproved records that a person made a proposal's draft the skill
// in use. The dashboard calls it after the activation went through; nothing
// in the core does.
func (e *Engine) ProposalApproved(ctx context.Context, id, by string, detail map[string]any) (*store.Proposal, error) {
	ctx = context.WithoutCancel(ctx)
	done := false
	p, err := e.updateProposal(ctx, id, func(p *store.Proposal) bool {
		if !store.ProposalOpen(p.Status) {
			return false
		}
		p.Status, p.DecidedBy, p.DraftID, p.ClosedAt = store.ProposalApproved, by, "", time.Now().UTC()
		done = true
		return true
	})
	if err != nil || !done {
		return p, err
	}
	e.dropDrafts(ctx, p)
	e.useFlags(ctx, p, by)
	e.Metrics.proposalOutcome(p.Scope, p.Skill, store.ProposalApproved)
	e.auditProposal(ctx, by, "", "skill.proposal.approve", p, detail)
	return p, nil
}

// useFlags marks used, by an approved proposal, the flags of its evidence
// that its rationale cites. The others stay open for the next proposal. A
// failure is logged: the approval stands.
func (e *Engine) useFlags(ctx context.Context, p *store.Proposal, by string) {
	cited := map[string]bool{}
	for _, c := range p.Rationale {
		for _, ref := range c.Evidence {
			cited[ref] = true
		}
	}
	var ids []string
	for _, item := range p.Evidence {
		if item.Kind == store.EvidenceFlag && item.FlagID != "" && cited[item.Ref] {
			ids = append(ids, item.FlagID)
		}
	}
	if len(ids) == 0 {
		return
	}
	if _, err := e.Store.DecideFlags(ctx, ids, store.FlagUsed, by, p.ID, ""); err != nil {
		e.Log.Warn("mark the flags an approved proposal used", "proposal", p.ID, "err", err)
	}
}

// RejectProposal closes a proposal a person turned down and deletes its
// draft. The reason is kept on the proposal: the next proposal for the skill
// is shown it, and the same files are not proposed again.
func (e *Engine) RejectProposal(ctx context.Context, id, by, reason string) (*store.Proposal, error) {
	ctx = context.WithoutCancel(ctx)
	reason = clip(strings.TrimSpace(reason), 2000)
	done := false
	p, err := e.updateProposal(ctx, id, func(p *store.Proposal) bool {
		if !store.ProposalOpen(p.Status) {
			return false
		}
		p.Status, p.DecidedBy, p.Reason, p.DraftID, p.ClosedAt = store.ProposalRejected, by, reason, "", time.Now().UTC()
		done = true
		return true
	})
	if err != nil {
		return nil, err
	}
	if !done {
		return nil, fmt.Errorf("%w: the proposal is already %s", ErrRejected, strings.ReplaceAll(p.Status, "_", " "))
	}
	e.dropDrafts(ctx, p)
	e.Metrics.proposalOutcome(p.Scope, p.Skill, store.ProposalRejected)
	e.auditProposal(ctx, by, "", "skill.proposal.reject", p, map[string]any{"reason": reason})
	return p, nil
}
