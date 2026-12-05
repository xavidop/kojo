package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// A person's pull request (§17.6): one kōjō did not open. A trusted mention
// on it commits to its branch when the pull request's author asked, or when
// it carries the follow-up label (default kojo:commit) added by someone who
// may trigger work, and the branch is one kōjō may write to. Any other
// mention opens a pull request of kōjō's own on top of it, as before.

// Why a branch that was asked for is not written to. The texts reach the
// pull request in the stacked session's first comment, and the audit.
const (
	whyNotOpen    = "the pull request is not open"
	whyFork       = "it comes from a fork, and kōjō does not push to a fork's branch"
	whyDefault    = "its branch is the repository's default branch"
	whyBaseOf     = "its branch is the base of pull request #%d"
	whyProtected  = "its branch is protected"
	maxBaseListed = 100
)

// foreignRoute is where a mention on a person's pull request goes.
type foreignRoute struct {
	PR *forge.PullRequest
	// Commit is set when the branch takes the commits.
	Commit bool
	// Labeler is who added the label, when the label is why.
	Labeler string
	// Why is set when the author or a valid label asked, but the branch is
	// not one kōjō writes to: the session stacks and says so.
	Why string
}

// routeForeign decides whether a mention by asker on a person's pull
// request commits to its branch.
func (e *Engine) routeForeign(ctx context.Context, f forge.Forge, repo forge.Repo, number int, asker string, snap *config.Snapshot) (foreignRoute, error) {
	pr, err := f.GetPR(ctx, repo, number)
	if err != nil {
		return foreignRoute{}, fmt.Errorf("read pull request %s#%d: %w", repo, number, err)
	}
	route := foreignRoute{PR: pr}
	if !strings.EqualFold(asker, pr.Author) {
		labeler, _, err := e.labeledBy(ctx, f, repo, number, snap)
		if err != nil {
			return foreignRoute{}, err
		}
		if labeler == "" {
			return route, nil
		}
		route.Labeler = labeler
	}
	why, err := e.eligibleBranch(ctx, f, repo, pr)
	if err != nil {
		return foreignRoute{}, err
	}
	route.Why, route.Commit = why, why == ""
	return route, nil
}

// labeledBy reads whether a pull request carries the repository's
// follow-up label and who added it. labeler is empty unless that person
// has trigger_permission now: on GitHub triage access is enough to add a
// label, on GitLab a Reporter's.
func (e *Engine) labeledBy(ctx context.Context, f forge.Forge, repo forge.Repo, number int, snap *config.Snapshot) (labeler string, present bool, err error) {
	name := snap.Repos.Repos[repo.String()].FollowUps().LabelName()
	pctx := forge.WithPullRequest(ctx, true)
	is, err := f.GetIssue(pctx, repo, number)
	if err != nil {
		return "", false, fmt.Errorf("read the labels of %s#%d: %w", repo, number, err)
	}
	for _, l := range is.Labels {
		if strings.EqualFold(l, name) {
			present = true
			break
		}
	}
	if !present {
		return "", false, nil
	}
	by, err := f.LabelAddedBy(pctx, repo, number, name)
	if err != nil {
		return "", true, fmt.Errorf("read who labeled %s#%d: %w", repo, number, err)
	}
	if by == "" {
		return "", true, nil
	}
	perm, err := f.Permission(ctx, repo, by)
	if err != nil {
		return "", true, fmt.Errorf("permission of %s on %s: %w", by, repo, err)
	}
	if !perm.AtLeast(forge.Permission(snap.MergePolicy.TriggerPermission)) {
		return "", true, nil
	}
	return by, true, nil
}

// eligibleBranch says why kōjō does not write to a pull request's branch,
// or "" when it may. The forge adapters check the first three again before
// every write (forge.CheckPullRequestBranch); the last two are the core's.
// A pull request kōjō opened on top of the branch (an earlier mention that
// stacked) does not make it a base: committing there is what its author
// asks for instead.
func (e *Engine) eligibleBranch(ctx context.Context, f forge.Forge, repo forge.Repo, pr *forge.PullRequest) (string, error) {
	info, err := f.GetRepo(ctx, repo)
	if err != nil {
		return "", fmt.Errorf("read repository %s: %w", repo, err)
	}
	switch {
	case pr.State != forge.PROpen:
		return whyNotOpen, nil
	case pr.Fork || pr.HeadRepo == "" || !strings.EqualFold(pr.HeadRepo, repo.Path):
		return whyFork, nil
	case pr.Head == info.DefaultBranch:
		return whyDefault, nil
	}
	if err := forge.CheckPullRequestBranch(repo, info.DefaultBranch, pr, pr.Head); err != nil {
		return err.Error(), nil
	}
	open, err := f.ListPullRequests(ctx, repo, forge.ListPullRequestsOptions{State: forge.PROpen, Limit: maxBaseListed})
	if err != nil {
		return "", fmt.Errorf("list the open pull requests of %s: %w", repo, err)
	}
	for _, o := range open {
		if o.Number == pr.Number || o.Base != pr.Head {
			continue
		}
		own, err := e.ownOpenPR(ctx, repo.String(), o.Number)
		if err != nil {
			return "", err
		}
		if own == nil {
			return fmt.Sprintf(whyBaseOf, o.Number), nil
		}
	}
	prot, err := f.BranchProtection(ctx, repo, pr.Head)
	if err != nil {
		return "", fmt.Errorf("protection of %s on %s: %w", pr.Head, repo, err)
	}
	if prot != nil && prot.Protected {
		return whyProtected, nil
	}
	return "", nil
}

// mentionForeign routes a trusted mention on a pull request kōjō did not
// open: to its branch, as a follow-up marked Foreign, or on top of it with
// the reason it does not commit there.
func (e *Engine) mentionForeign(ctx context.Context, f forge.Forge, ev *forge.Event, snap *config.Snapshot, req *store.Request) error {
	if !ev.IsPR || ev.Number <= 0 {
		return nil
	}
	route, err := e.routeForeign(ctx, f, ev.Repo, ev.Number, ev.Actor, snap)
	if err != nil {
		return err
	}
	if route.Why != "" {
		req.Stacked = route.Why
		return nil
	}
	if !route.Commit {
		return nil
	}
	if stop, err := e.followUpGate(ctx, f, ev, snap, ""); stop || err != nil {
		return err
	}
	req.FollowUp = &store.FollowUp{Trigger: store.FollowUpMention, Branch: route.PR.Head, Foreign: true}
	askedBy := "author"
	if route.Labeler != "" {
		askedBy = "label"
	}
	d, _ := json.Marshal(map[string]any{"number": ev.Number, "branch": route.PR.Head, "asked_by": askedBy, "labeler": route.Labeler})
	if err := e.Store.AppendAudit(context.WithoutCancel(ctx), store.AuditEntry{Actor: ev.Actor, Action: "follow_up.route",
		Target: ev.Repo.String(), Detail: d}); err != nil {
		e.Log.Error("audit write failed", "action", "follow_up.route", "err", err)
	}
	return nil
}

// announceStack tells a person's pull request, once, why kōjō opens a pull
// request on top of it when its author or the label asked for commits to
// its branch. The reason is the core's own text.
func (r *run) announceStack(ctx context.Context) {
	why := r.ses.Request.Stacked
	if why == "" || r.st.StackAnnounced {
		return
	}
	if err := r.deliver(ctx, "kōjō opens a pull request on top of this one instead of committing to its branch: "+why+"."); err != nil {
		r.log.Warn("say why the session stacks", "err", err)
	}
	r.st.StackAnnounced = true
	r.save(ctx)
}

// ---- Failed checks ----

// checkFailedSkill is the skill a repository runs on a failed check
// (repos.<id>.auto.check_failed), or "" for the orchestrator. auto's values
// are lists (§17.7); a follow-up round and a red default branch's fix run
// the first skill, as a follow-up on kōjō's own pull request does.
func checkFailedSkill(entry config.RepoEntry) string {
	return entry.Auto[string(forge.EventCheckFailed)].First()
}

// checkForeign turns a failed check on a person's pull request into a
// round, as for kōjō's own, when the pull request carries the follow-up
// label added by someone who may trigger work, and the repository opted in
// to check rounds (checkFollowUp read that). The round runs with the
// labeler's trust, read again now. queued is false when the check is not
// about such a pull request: the event then goes the way it always went.
// An author's own mention does not turn check rounds on.
func (e *Engine) checkForeign(ctx context.Context, f forge.Forge, ev *forge.Event, snap *config.Snapshot) (queued bool, err error) {
	repoID := ev.Repo.String()
	pr, err := checkedForeignPR(ctx, f, ev)
	if err != nil || pr == nil {
		return false, err
	}
	info, err := f.GetRepo(ctx, ev.Repo)
	if err != nil {
		return false, fmt.Errorf("read repository %s: %w", repoID, err)
	}
	if pr.Head == info.DefaultBranch {
		// A red default branch is not a pull request's round.
		return false, nil
	}
	labeler, present, err := e.labeledBy(ctx, f, ev.Repo, pr.Number, snap)
	if err != nil || !present {
		return false, err
	}
	reject := func(reason string, detail map[string]any) (bool, error) {
		if detail == nil {
			detail = map[string]any{}
		}
		detail["number"], detail["check"], detail["sha"], detail["labeler"] = pr.Number, ev.Title, ev.SHA, labeler
		return true, e.reject(ctx, ev.Actor, repoID, reason, detail)
	}
	if labeler == "" {
		return reject("the label was not added by someone with the trigger permission", nil)
	}
	why, err := e.eligibleBranch(ctx, f, ev.Repo, pr)
	if err != nil {
		return true, err
	}
	if why != "" {
		return reject(why, nil)
	}
	if ev.SHA != "" && pr.HeadSHA != ev.SHA {
		// A later commit is on the way; its checks decide.
		return reject("the check ran on an earlier commit of the pull request", map[string]any{"head": pr.HeadSHA})
	}
	if open, err := e.Store.ListSessions(ctx, store.SessionFilter{Repo: repoID, Number: pr.Number, IsPR: true, Open: true, Limit: 1}); err != nil {
		return true, err
	} else if len(open) > 0 {
		return reject("a session is working on the pull request", map[string]any{"session": open[0].ID})
	}
	had, max, err := e.roundsLeft(ctx, repoID, pr.Number, snap)
	if err != nil {
		return true, err
	}
	if had >= max {
		return reject("the pull request had all its follow-up rounds", map[string]any{"rounds": had, "max": max})
	}
	text := fmt.Sprintf("Check failed: %s", firstNonEmpty(ev.Title, "a check"))
	if out := strings.TrimSpace(ev.Text); out != "" {
		text += "\n\n" + out
	}
	sha := firstNonEmpty(ev.SHA, pr.HeadSHA)
	req := store.Request{
		Surface: f.Name(), Kind: store.KindCheckFailed, Repo: repoID, Number: pr.Number, IsPR: true, Title: pr.Title,
		Text: text, Ref: pr.Head, SHA: sha, Actor: store.Actor{ID: labeler, Trusted: true}, Skill: checkFailedSkill(snap.Repos.Repos[repoID]),
		FollowUp: &store.FollowUp{Branch: pr.Head, Trigger: store.FollowUpCheckFailed, Foreign: true,
			Check: &store.CheckRef{Name: clip(ev.Title, 200), SHA: sha, URL: ev.HTMLURL}},
		// One round per commit, however many of its checks fail.
		DedupeKey: fmt.Sprintf("%s:follow-up:%s#%d@%s", f.Name(), repoID, pr.Number, sha),
	}
	_, err = e.Submit(ctx, req)
	if errors.Is(err, store.ErrDuplicate) {
		return true, fmt.Errorf("%w: a follow-up on the checks of %s is queued already", ErrRejected, clipSHA(sha))
	}
	return true, err
}

// checkedForeignPR finds the pull request a failed check is about on the
// forge: by its number when the event has one, otherwise the open pull
// request of this repository whose head is the event's branch.
func checkedForeignPR(ctx context.Context, f forge.Forge, ev *forge.Event) (*forge.PullRequest, error) {
	if ev.IsPR && ev.Number > 0 {
		pr, err := f.GetPR(ctx, ev.Repo, ev.Number)
		if err != nil {
			return nil, fmt.Errorf("read pull request #%d of %s: %w", ev.Number, ev.Repo, err)
		}
		return pr, nil
	}
	branch := strings.TrimPrefix(ev.Ref, "refs/heads/")
	if branch == "" {
		return nil, nil
	}
	open, err := f.ListPullRequests(ctx, ev.Repo, forge.ListPullRequestsOptions{State: forge.PROpen, Limit: maxBaseListed})
	if err != nil {
		return nil, fmt.Errorf("list the open pull requests of %s: %w", ev.Repo, err)
	}
	for i := range open {
		p := &open[i]
		if p.Head == branch && !p.Fork && strings.EqualFold(p.HeadRepo, ev.Repo.Path) {
			// The list may leave fields out: read the pull request itself.
			return f.GetPR(ctx, ev.Repo, p.Number)
		}
	}
	return nil, nil
}

// ---- The session ----

// loadForeign checks a person's pull request when a session that commits
// to it starts: it is still on the branch it was asked on, and that branch
// is still one kōjō writes to. Things change between a mention and a free
// worker.
func (r *run) loadForeign(ctx context.Context) error {
	fu, req := r.ses.Request.FollowUp, r.ses.Request
	f, _ := r.forge()
	pr, err := f.GetPR(forge.WithPullRequest(ctx, true), r.repo(), req.Number)
	if err != nil {
		return fmt.Errorf("read pull request #%d: %w", req.Number, err)
	}
	if pr.Head != fu.Branch {
		return permanent("pull request #%d is no longer on the branch it was on when kōjō was asked", req.Number)
	}
	why, err := r.e.eligibleBranch(ctx, f, r.repo(), pr)
	if err != nil {
		return err
	}
	if why != "" {
		return permanent("pull request #%d: kōjō does not commit to it now: %s", req.Number, why)
	}
	st := &followUpState{Number: req.Number, Branch: fu.Branch, Base: pr.Base, URL: pr.HTMLURL, Title: pr.Title, Draft: pr.Draft,
		Max: r.snap.Repos.Repos[req.Repo].FollowUps().Rounds(), Foreign: true}
	earlier, err := r.e.followUps(ctx, req.Repo, req.Number)
	if err != nil {
		return err
	}
	st.Round = 1
	for _, s := range earlier {
		if s.ID < r.ses.ID {
			st.Round++
		}
	}
	r.st.FollowUp = st
	// The pull request's branch at its current head: the person's work.
	r.st.Ref = "refs/heads/" + fu.Branch
	r.st.Title = pr.Title
	r.audit(ctx, "follow_up.start", fmt.Sprintf("%s#%d", req.Repo, req.Number), map[string]any{"trigger": fu.Trigger,
		"round": st.Round, "max": st.Max, "foreign": true, "head": pr.HeadSHA})
	return nil
}

// noMergeOnForeign is why the merge policy decides nothing on a person's
// pull request.
const noMergeOnForeign = "kōjō never merges or marks ready a person's pull request"

// finalizeForeign publishes a round on a person's pull request: a commit
// on its branch when the goal critic accepted the change, and a comment.
// The merge policy only measures the risk, for the comment: the author
// asked, or someone allowed to trigger work added the label, and the pull
// request's own review still applies. kōjō never asks, merges, marks it
// ready, or edits its title or description.
func (r *run) finalizeForeign(ctx context.Context, sb sandbox.Sandbox, parts []repoChange, passed bool) error {
	fu, res := r.st.FollowUp, r.ses.Result
	res.PRNumber, res.PRURL, res.Branch = fu.Number, fu.URL, fu.Branch

	policy := r.snap.MergePolicy
	whole, measured := r.wholePullRequest(ctx, sb, parts)
	_, done := r.step(ctx, "", store.StepMerge, "merge policy", map[string]any{"mode": policy.Mode, "follow_up": fu.Round,
		"foreign": true, "files": len(whole.Files), "added": whole.Added, "removed": whole.Removed, "whole_pull_request": measured})
	risk := assessRisk(policy, []repoChange{{diff: whole}}, passed)
	if !measured {
		risk.Reasons = append(risk.Reasons, fmt.Sprintf("the whole pull request could not be measured (its start is more than %d commits behind %s): this is the risk of this round's change", prBaseDepth, fu.Base))
	}
	res.Risk = risk
	dec := decision{Action: "none", Reason: noMergeOnForeign}
	done(map[string]any{"decision": dec, "risk": risk}, nil)
	r.audit(ctx, "merge.decide", r.ses.Repo, map[string]any{"action": dec.Action, "reason": dec.Reason, "risk": risk,
		"follow_up": fu.Round, "foreign": true})

	if !passed {
		// Only accepted work goes to a person's branch, draft or not. finalize
		// passes a round with a check that could not be verified as not
		// accepted too: a person's branch has no draft to fall back to.
		res.Outcome = outcomeFailedReport
		why := "the goal critic did not accept the change, and kōjō commits to a person's branch only work that was accepted"
		if u := r.unverified(); len(u) > 0 && r.allPassed() {
			why = fmt.Sprintf("a check of the goal critic could not be verified (%s), and kōjō commits to a person's branch only work whose checks ran", u[0])
		}
		return r.deliver(ctx, r.followUpText(res, "Nothing was pushed: "+why+". What was tried is above; the change is in the session."))
	}
	if fu.Commit == "" && fu.Moved == "" {
		if sb == nil {
			return permanent("the session's sandbox is gone, so its change cannot be pushed")
		}
		changes, err := r.readChanges(ctx, sb, parts)
		if err != nil {
			return err
		}
		if err := r.commitRound(ctx, changes[0]); err != nil {
			return err
		}
	}
	if fu.Moved != "" {
		res.Outcome = outcomeBranchMoved
		return r.deliver(ctx, r.followUpText(res, fmt.Sprintf("Nothing was pushed: this pull request's branch moved from `%s`, where this session started, to `%s` while it worked, and kōjō does not overwrite commits people push. Mention kōjō again to start a new round from the new head.",
			clipSHA(r.st.BaseSHA), clipSHA(fu.Moved))))
	}
	res.Outcome, res.Commit = outcomePushed, fu.Commit
	line := fmt.Sprintf("Pushed `%s` to this pull request: follow-up round %d of %d. Goal critic: accepted. Risk **%s** (%.2f)",
		clipSHA(fu.Commit), fu.Round, fu.Max, risk.Level, risk.Score)
	if len(risk.Reasons) > 0 {
		line += ":\n" + bullets(risk.Reasons)
	} else {
		line += "."
	}
	return r.deliver(ctx, r.followUpText(res, line))
}

// foreignRounds is the dashboard's view of the follow-ups of a person's
// pull request: kōjō did not open it, so there is no store record of it,
// and the session's own request says which it is.
func (e *Engine) foreignRounds(ctx context.Context, ses *store.Session) ([]PullRequestRounds, error) {
	fu := ses.Request.FollowUp
	list, err := e.followUps(ctx, ses.Repo, ses.Request.Number)
	if err != nil {
		return nil, err
	}
	item := PullRequestRounds{Repo: ses.Repo, Number: ses.Request.Number, Branch: fu.Branch, Foreign: true,
		MaxRounds: e.Config.Snapshot(ses.Repo).Repos.Repos[ses.Repo].FollowUps().Rounds(), Rounds: []FollowUpRound{}}
	if ses.Result != nil {
		item.URL = ses.Result.PRURL
	}
	for _, s := range list {
		sfu := s.Request.FollowUp
		if !sfu.Foreign {
			continue
		}
		round := FollowUpRound{Round: len(item.Rounds) + 1, SessionID: s.ID, Trigger: sfu.Trigger, Actor: s.Request.Actor.ID, Status: s.Status,
			CreatedAt: s.CreatedAt}
		if sfu.Check != nil {
			round.Check = sfu.Check.Name
		}
		if s.Result != nil {
			round.Outcome, round.Commit = s.Result.Outcome, s.Result.Commit
			if item.URL == "" {
				item.URL = s.Result.PRURL
			}
		}
		item.Rounds = append(item.Rounds, round)
	}
	return []PullRequestRounds{item}, nil
}
