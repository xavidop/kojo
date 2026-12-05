package core

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// Follow-ups on kōjō's own pull requests.
//
// A request on a pull request kōjō opened (the store's record of it says so,
// never the branch name alone) continues that pull request: the session
// clones the pull request's branch at its current head, commits people
// pushed included, and adds a commit to the same branch through the forge's
// API, pinned to the head it started from. Nothing a person pushed in the
// meantime is overwritten: when the branch moved, nothing is pushed and the
// pull request says so. The description is written again with a record of
// the rounds, and the merge policy decides again on the whole pull request.
//
// Two things start a follow-up: a mention from someone with the
// repository's trigger permission while no session is working on the pull
// request (one that is gets the mention as a message, messages.go), and,
// where the repository opts in (repos.<id>.follow_up.checks), a failed
// check on the pull request's head. Review comments without a mention stay
// lessons (feedback.go): nothing is pushed that nobody asked for. Rounds
// are capped per pull request, counted across sessions in the store.

// Outcomes of a follow-up session, besides the ones every session has.
const (
	// outcomePushed: a commit was added to the pull request.
	outcomePushed = "pushed"
	// outcomeBranchMoved: the branch moved while the session worked, so
	// nothing was pushed.
	outcomeBranchMoved = "branch_moved"
	// outcomeRoundLimit: the pull request had all its rounds; the session
	// did nothing. It does not count as a round.
	outcomeRoundLimit = "round_limit"
)

// approvalPush asks before a follow-up pushes to its pull request: what the
// ask policy asks before a pull request is opened ready for review.
const approvalPush = "push"

// followUpTools are the tools every subagent of a follow-up session gets on
// top of its skill's: they only read the pull request's review and checks.
var followUpTools = []string{skills.ToolReviewComments, skills.ToolCheckRuns}

// prBaseDepth is how much of the base branch a follow-up fetches to find
// where its pull request started.
const prBaseDepth = 200

// followUpState is what a follow-up session knows about the pull request it
// continues, kept in its checkpoint.
type followUpState struct {
	Number int    `json:"number"`
	Branch string `json:"branch"`
	// Base is the branch the pull request goes into.
	Base  string `json:"base"`
	URL   string `json:"url,omitempty"`
	Title string `json:"title,omitempty"`
	// Draft is the pull request's draft state when the session started: a
	// follow-up never changes it.
	Draft bool `json:"draft,omitempty"`
	// Round is this session's number among the pull request's follow-ups,
	// from 1; Max the cap.
	Round int `json:"round"`
	Max   int `json:"max"`
	// Set is how many pull requests the change it belongs to has: more
	// than one for a change across linked repositories. Branches are the
	// branches of the others that are still open, by repository: where the
	// session clones its linked repositories from, read-only.
	Set      int               `json:"set,omitempty"`
	Branches map[string]string `json:"branches,omitempty"`
	// Alert is set when a production alert opened the pull request: kōjō
	// never merges it, nor asks to, whoever asks for more on it. Red, when
	// the fix of a red default branch did (branchred.go): the same holds.
	Alert bool `json:"alert,omitempty"`
	Red   bool `json:"red,omitempty"`
	// Commit is the commit the session added. Moved is where the branch
	// was when the push was refused because it had moved.
	Commit string `json:"commit,omitempty"`
	Moved  string `json:"moved,omitempty"`
	// Described is set once the description was written again.
	Described bool `json:"described,omitempty"`
	// Foreign is set when the pull request is a person's, not kōjō's: its
	// branch is theirs, and kōjō only adds commits to it (foreign.go).
	Foreign bool `json:"foreign,omitempty"`
}

// ---- Intake ----

// ownOpenPR returns the store's record of a pull request kōjō opened in
// repoID that is still open, or nil.
func (e *Engine) ownOpenPR(ctx context.Context, repoID string, number int) (*store.PullRequest, error) {
	pr, err := e.Store.GetPullRequest(ctx, repoID, number)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if pr.State != store.PROpen || pr.Branch == "" || pr.SessionID == "" {
		return nil, nil
	}
	return pr, nil
}

// followUps lists the follow-up sessions of a pull request, oldest first,
// without the ones that were refused because the pull request had all its
// rounds: what the cap counts.
func (e *Engine) followUps(ctx context.Context, repoID string, number int) ([]store.Session, error) {
	var out []store.Session
	f := store.SessionFilter{Repo: repoID, Number: number, IsPR: true, Limit: 200}
	for page := 0; page < 20; page++ {
		list, err := e.Store.ListSessions(ctx, f)
		if err != nil {
			return nil, err
		}
		for _, s := range list {
			if s.Request.FollowUp != nil && (s.Result == nil || s.Result.Outcome != outcomeRoundLimit) {
				out = append(out, s)
			}
		}
		if len(list) < f.Limit {
			break
		}
		f.Before = list[len(list)-1].ID
	}
	slices.Reverse(out)
	return out, nil
}

// roundsLeft says whether a pull request may have another follow-up, and
// how many it had.
func (e *Engine) roundsLeft(ctx context.Context, repoID string, number int, snap *config.Snapshot) (had, max int, err error) {
	list, err := e.followUps(ctx, repoID, number)
	if err != nil {
		return 0, 0, err
	}
	return len(list), snap.Repos.Repos[repoID].FollowUps().Rounds(), nil
}

// mentionFollowUp turns a trusted maintainer's mention on one of kōjō's
// open pull requests into a follow-up request. A pull request kōjō did not
// open goes to mentionForeign (foreign.go): its author's mention, or its
// label, commits to its branch; any other mention opens a pull request of
// its own on top of it, as before. Past the cap it answers on the pull
// request and refuses.
func (e *Engine) mentionFollowUp(ctx context.Context, f forge.Forge, ev *forge.Event, snap *config.Snapshot, req *store.Request) error {
	if !ev.IsPR || ev.Number <= 0 {
		return nil
	}
	pr, err := e.ownOpenPR(ctx, ev.Repo.String(), ev.Number)
	if err != nil {
		return err
	}
	if pr == nil {
		return e.mentionForeign(ctx, f, ev, snap, req)
	}
	if stop, err := e.followUpGate(ctx, f, ev, snap, pr.SessionID); stop || err != nil {
		return err
	}
	req.FollowUp = &store.FollowUp{Session: pr.SessionID, Branch: pr.Branch, Trigger: store.FollowUpMention, Thread: e.openerThread(ctx, pr.SessionID)}
	return nil
}

// followUpGate refuses a follow-up round while a session on the pull
// request is still open, and past the repository's cap on rounds, with an
// answer on the pull request. footerSession is the session the answer is
// signed with: the one that opened the pull request, or none.
func (e *Engine) followUpGate(ctx context.Context, f forge.Forge, ev *forge.Event, snap *config.Snapshot, footerSession string) (stop bool, err error) {
	repoID := ev.Repo.String()
	answer := func(text string) {
		foot := "<sub>Posted by kōjō</sub>"
		if footerSession != "" {
			foot = footer(footerSession)
		}
		if _, cerr := f.Comment(forge.WithPullRequest(ctx, true), ev.Repo, ev.Number, text+"\n\n"+foot); cerr != nil {
			e.Log.Warn("answer a mention on a pull request", "repo", repoID, "number", ev.Number, "err", cerr)
		}
	}
	// A session that took the mention as a message was found before this
	// (mentionToSession); one that is still open does not listen any more.
	open, err := e.Store.ListSessions(ctx, store.SessionFilter{Repo: repoID, Number: ev.Number, IsPR: true, Open: true, Limit: 1})
	if err != nil {
		return true, err
	}
	if len(open) > 0 {
		why := "it is finishing its work"
		if full, err := e.Store.GetSession(ctx, open[0].ID); err == nil {
			why = firstNonEmpty(MessagesClosed(full), why)
		}
		answer(fmt.Sprintf("kōjō is still busy with this pull request in session %s (%s). Mention it again once that session is over.", open[0].ID, why))
		return true, e.reject(ctx, ev.Actor, repoID, "a session is still busy with the pull request", map[string]any{"number": ev.Number, "session": open[0].ID})
	}
	had, max, err := e.roundsLeft(ctx, repoID, ev.Number, snap)
	if err != nil {
		return true, err
	}
	if had >= max {
		answer(fmt.Sprintf("kōjō has made %d follow-up rounds on this pull request, as many as this repository allows (repos.%s.follow_up.max_rounds is %d), so it makes no more changes here. Push the change yourself, or ask an operator to raise the cap.",
			had, repoID, max))
		return true, e.reject(ctx, ev.Actor, repoID, "the pull request had all its follow-up rounds",
			map[string]any{"number": ev.Number, "rounds": had, "max": max})
	}
	return false, nil
}

// openerThread is the chat thread of the session that opened a pull
// request, if it came from chat.
func (e *Engine) openerThread(ctx context.Context, sessionID string) *store.ThreadRef {
	ses, err := e.Store.GetSession(ctx, sessionID)
	if err != nil {
		return nil
	}
	return ses.Request.Thread
}

// checkFollowUp turns a failed check on one of kōjō's open pull requests
// into a follow-up, where the repository opts in. queued is false when the
// check is not about such a pull request, or the repository did not opt
// in: the event then goes the way it always went (repos.<id>.auto).
//
// Nobody asked for this work. It runs with the trust of whoever asked for
// the pull request, read again now (borrowTrust); without it, nothing runs:
// a session that cannot change code could only comment on a check nobody
// asked about.
func (e *Engine) checkFollowUp(ctx context.Context, f forge.Forge, ev *forge.Event, snap *config.Snapshot) (queued bool, err error) {
	repoID := ev.Repo.String()
	entry := snap.Repos.Repos[repoID]
	if !entry.FollowUps().Checks {
		return false, nil
	}
	pr, err := e.checkedPR(ctx, repoID, ev)
	if err != nil {
		return false, err
	}
	if pr == nil {
		// A person's pull request that carries the follow-up label
		// (foreign.go).
		return e.checkForeign(ctx, f, ev, snap)
	}
	reject := func(reason string, detail map[string]any) (bool, error) {
		if detail == nil {
			detail = map[string]any{}
		}
		detail["number"], detail["check"], detail["sha"] = pr.Number, ev.Title, ev.SHA
		return true, e.reject(ctx, ev.Actor, repoID, reason, detail)
	}
	live, err := f.GetPR(ctx, ev.Repo, pr.Number)
	if err != nil {
		return true, fmt.Errorf("read pull request #%d of %s: %w", pr.Number, repoID, err)
	}
	switch {
	case live.State != forge.PROpen:
		return reject("the pull request is not open", nil)
	case live.Head != pr.Branch:
		return reject("the pull request's branch is not the one kōjō recorded", map[string]any{"branch": live.Head})
	case ev.SHA != "" && live.HeadSHA != ev.SHA:
		// A later commit is on the way; its checks decide.
		return reject("the check ran on an earlier commit of the pull request", map[string]any{"head": live.HeadSHA})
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
		// The last round said so on the pull request already.
		return reject("the pull request had all its follow-up rounds", map[string]any{"rounds": had, "max": max})
	}
	opener, err := e.Store.GetSession(ctx, pr.SessionID)
	if err != nil {
		return true, fmt.Errorf("the session that opened pull request #%d: %w", pr.Number, err)
	}
	actor, why, err := e.borrowTrust(ctx, f, ev.Repo, opener.Request, snap)
	if err != nil {
		return true, err
	}
	if why != "" {
		return reject(why, map[string]any{"requester": opener.Request.Actor.ID})
	}
	text := fmt.Sprintf("Check failed: %s", firstNonEmpty(ev.Title, "a check"))
	if out := strings.TrimSpace(ev.Text); out != "" {
		text += "\n\n" + out
	}
	sha := firstNonEmpty(ev.SHA, live.HeadSHA)
	req := store.Request{
		Surface: f.Name(), Kind: store.KindCheckFailed, Repo: repoID, Number: pr.Number, IsPR: true, Title: live.Title,
		Text: text, Ref: pr.Branch, SHA: sha, Actor: actor, Skill: checkFailedSkill(entry),
		FollowUp: &store.FollowUp{Session: pr.SessionID, Branch: pr.Branch, Trigger: store.FollowUpCheckFailed,
			Check: &store.CheckRef{Name: clip(ev.Title, 200), SHA: sha, URL: ev.HTMLURL}, Thread: opener.Request.Thread},
		// One follow-up per commit, however many of its checks fail.
		DedupeKey: fmt.Sprintf("%s:follow-up:%s#%d@%s", f.Name(), repoID, pr.Number, sha),
	}
	_, err = e.Submit(ctx, req)
	if errors.Is(err, store.ErrDuplicate) {
		return true, fmt.Errorf("%w: a follow-up on the checks of %s is queued already", ErrRejected, clipSHA(sha))
	}
	return true, err
}

// checkedPR finds the pull request kōjō opened that a failed check is
// about: by its number when the event has one, otherwise by its branch
// among the open pull requests the store recorded.
func (e *Engine) checkedPR(ctx context.Context, repoID string, ev *forge.Event) (*store.PullRequest, error) {
	if ev.IsPR && ev.Number > 0 {
		return e.ownOpenPR(ctx, repoID, ev.Number)
	}
	branch := strings.TrimPrefix(ev.Ref, "refs/heads/")
	if branch == "" {
		return nil, nil
	}
	list, err := e.Store.ListPullRequests(ctx, store.PullRequestFilter{Repo: repoID})
	if err != nil {
		return nil, err
	}
	for i := range list {
		if list[i].Branch == branch && list[i].State == store.PROpen && list[i].SessionID != "" {
			return &list[i], nil
		}
	}
	return nil, nil
}

// borrowTrust decides whose trust a follow-up nobody asked for runs with:
// that of whoever asked for the pull request, if they could still ask for
// it now. An account on this forge must still have the repository's
// trigger permission; a person who asked in chat, the dashboard, the API,
// MCP or the CLI must still have the operator role in the rbac object, by
// email. Roles a chat surface vouched for once cannot be read again, and a
// schedule, an API token or a production alert is nobody: such pull
// requests get no follow-up from a check. why says why not; it is empty when actor may.
func (e *Engine) borrowTrust(ctx context.Context, f forge.Forge, repo forge.Repo, asked store.Request, snap *config.Snapshot) (actor store.Actor, why string, err error) {
	who := asked.Actor
	actor = store.Actor{ID: who.ID, Name: who.Name, Email: who.Email, Trusted: true}
	switch {
	case asked.Kind == store.KindAlert:
		return actor, "a production alert asked for the pull request, and its trust is not lent to work nobody asked for", nil
	case asked.Kind == store.KindBranchRed:
		return actor, "a failed check on the default branch asked for the pull request, and nobody's trust is lent to work nobody asked for", nil
	case !who.Trusted:
		return actor, "whoever asked for the pull request could not trigger write actions", nil
	case asked.Surface == f.Name() && who.ID != "":
		perm, err := f.Permission(ctx, repo, who.ID)
		if err != nil {
			return actor, "", fmt.Errorf("permission of %s on %s: %w", who.ID, repo, err)
		}
		if need := forge.Permission(snap.MergePolicy.TriggerPermission); !perm.AtLeast(need) {
			return actor, fmt.Sprintf("whoever asked for the pull request no longer has the %s permission", need), nil
		}
		return actor, "", nil
	case e.Forges[asked.Surface] != nil:
		return actor, "the pull request was asked for by an account on another forge, whose permission here is not known", nil
	case who.Email != "" && asked.Kind != store.KindSchedule:
		if !config.RoleAtLeast(snap.RBAC.RolesOf(who.Email), config.RoleOperator) {
			return actor, "whoever asked for the pull request no longer has the operator role", nil
		}
		return actor, "", nil
	}
	return actor, "who asked for the pull request cannot be checked again (" + asked.Surface + ")", nil
}

// ---- The session ----

// loadFollowUp checks the pull request a follow-up continues, once, when
// the session starts: it is still open, on the branch the store recorded,
// and the session's round is within the cap.
func (r *run) loadFollowUp(ctx context.Context) error {
	fu := r.ses.Request.FollowUp
	if fu == nil || r.st.FollowUp != nil {
		return nil
	}
	req := r.ses.Request
	if !req.IsPR || req.Number <= 0 || req.Repo == "" {
		return permanent("a follow-up needs a pull request")
	}
	if fu.Foreign {
		// A person's pull request: its own checks (foreign.go).
		return r.loadForeign(ctx)
	}
	if !strings.HasPrefix(fu.Branch, "kojo/") {
		return permanent("a follow-up only pushes to kojo/* branches, and %s is not one", fu.Branch)
	}
	rec, err := r.e.ownOpenPR(ctx, req.Repo, req.Number)
	if err != nil {
		return err
	}
	if rec == nil || rec.SessionID != fu.Session || rec.Branch != fu.Branch {
		return permanent("pull request #%d is no longer an open pull request of session %s on %s", req.Number, fu.Session, fu.Branch)
	}
	f, _ := r.forge()
	pr, err := f.GetPR(forge.WithPullRequest(ctx, true), r.repo(), req.Number)
	if err != nil {
		return fmt.Errorf("read pull request #%d: %w", req.Number, err)
	}
	if pr.State != forge.PROpen {
		return permanent("pull request #%d is %s: kōjō makes no follow-up on it", req.Number, pr.State)
	}
	if pr.Head != fu.Branch {
		return permanent("pull request #%d is on %s, not on %s where kōjō opened it", req.Number, pr.Head, fu.Branch)
	}
	st := &followUpState{Number: req.Number, Branch: fu.Branch, Base: pr.Base, URL: pr.HTMLURL, Title: pr.Title, Draft: pr.Draft,
		Max: r.snap.Repos.Repos[req.Repo].FollowUps().Rounds()}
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
	// The other pull requests of a change across linked repositories:
	// their branches are cloned, read-only, so the session sees the change
	// as a whole.
	opener, err := r.e.Store.GetSession(ctx, fu.Session)
	if err != nil {
		return fmt.Errorf("read session %s, which opened pull request #%d: %w", fu.Session, req.Number, err)
	}
	st.Alert = opener.Request.Kind == store.KindAlert
	st.Red = opener.Request.Kind == store.KindBranchRed
	if opener.Result != nil {
		st.Set = len(opener.Result.PullRequests)
		for _, p := range opener.Result.PullRequests {
			if p.Repo == req.Repo || p.Branch == "" {
				continue
			}
			if other, err := r.e.ownOpenPR(ctx, p.Repo, p.Number); err == nil && other != nil && other.Branch == p.Branch {
				if st.Branches == nil {
					st.Branches = map[string]string{}
				}
				st.Branches[p.Repo] = p.Branch
			}
		}
	}
	r.st.FollowUp = st
	// The pull request's branch, at its current head: the commits people
	// pushed to it are part of the work.
	r.st.Ref = "refs/heads/" + fu.Branch
	r.st.Title = pr.Title
	r.audit(ctx, "follow_up.start", fmt.Sprintf("%s#%d", req.Repo, req.Number), map[string]any{"trigger": fu.Trigger,
		"round": st.Round, "max": st.Max, "opened_by": fu.Session, "head": pr.HeadSHA})
	return nil
}

// refuseRound ends a follow-up that came past the cap: two that were
// queued at once, when only one round was left. It says so on the pull
// request and does nothing else.
func (r *run) refuseRound(ctx context.Context) error {
	fu := r.st.FollowUp
	r.ses.Result = &store.SessionResult{Outcome: outcomeRoundLimit, Passed: true, PRNumber: fu.Number, PRURL: fu.URL}
	r.st.WorkDone = true
	return r.deliver(ctx, fmt.Sprintf("kōjō has made %d follow-up rounds on this pull request, as many as this repository allows (repos.%s.follow_up.max_rounds is %d), so it makes no more changes here.%s",
		fu.Max, r.ses.Repo, fu.Max, r.sessionLink()))
}

// followUpNotes tells an agent of a follow-up session what it continues.
// Everything in it is the core's own: the check's name and output came from
// the forge, so they are only in the request, inside the untrusted fence.
func (r *run) followUpNotes() string {
	fu, req := r.st.FollowUp, r.ses.Request
	if fu == nil || req.FollowUp == nil {
		return ""
	}
	var b strings.Builder
	if fu.Foreign {
		// The branch name, the author and the title are the person's text:
		// they stay in the fenced request.
		fmt.Fprintf(&b, "- This session adds commits to a person's pull request #%d, on that pull request's own branch (follow-up round %d of at most %d). The workspace holds the pull request's current head: keep its author's work. What changes is committed to that pull request; kōjō does not open a pull request, merge it, or change its title, description or draft state.\n",
			fu.Number, fu.Round, fu.Max)
	} else {
		fmt.Fprintf(&b, "- This session continues pull request #%d, which kōjō opened on the branch %s (follow-up round %d of at most %d). The workspace holds the pull request's current head, including commits people pushed to it: keep their work. What changes is committed to that pull request; no new pull request is opened.\n",
			fu.Number, fu.Branch, fu.Round, fu.Max)
	}
	switch req.FollowUp.Trigger {
	case store.FollowUpCheckFailed:
		b.WriteString("- It was started because a check failed on the pull request's head. The request holds the check's name and what the forge reported with it; get_check_runs reads the checks with their output.\n")
	default:
		b.WriteString("- It was started by a maintainer's comment on the pull request: the request is that comment. get_review_comments reads the review of the pull request (comments on lines and review summaries); get_check_runs reads its checks.\n")
	}
	if fu.Set > 1 {
		fmt.Fprintf(&b, "- The pull request is part of a change across %d repositories. Only this repository's pull request is changed by this session; the others are read-only here.\n", fu.Set)
	}
	return b.String()
}

// askThread is where the merge policy asks: the request's chat thread, or
// for a follow-up the one the pull request was asked for in.
func (r *run) askThread() *store.ThreadRef {
	if th := r.chatThread(); th != nil {
		return th
	}
	if fu := r.ses.Request.FollowUp; fu != nil && fu.Thread != nil {
		if _, ok := r.e.Chats[fu.Thread.Surface]; ok {
			return fu.Thread
		}
	}
	return nil
}

// ---- Publishing ----

// finalizeFollowUp publishes a follow-up's change: the merge policy decides
// on the whole pull request, then the change is committed on top of the
// head the session started from, the description is written again, and a
// merge is asked for or waited on as the decision says.
func (r *run) finalizeFollowUp(ctx context.Context, sb sandbox.Sandbox, parts []repoChange, passed bool) error {
	fu, res := r.st.FollowUp, r.ses.Result
	if fu.Foreign {
		// A person's pull request: no merge policy, no description (foreign.go).
		return r.finalizeForeign(ctx, sb, parts, passed)
	}
	res.PRNumber, res.PRURL, res.Branch = fu.Number, fu.URL, fu.Branch

	policy := r.snap.MergePolicy
	whole, measured := r.wholePullRequest(ctx, sb, parts)
	st, done := r.step(ctx, "", store.StepMerge, "merge policy", map[string]any{"mode": policy.Mode, "follow_up": fu.Round,
		"files": len(whole.Files), "added": whole.Added, "removed": whole.Removed, "whole_pull_request": measured})
	risk := assessRisk(policy, []repoChange{{diff: whole}}, passed)
	raise := func(score float64, reason string) {
		risk.Reasons = append(risk.Reasons, reason)
		if score > risk.Score {
			risk.Score = score
			risk.Level = riskLevel(policy, score)
		}
	}
	if !measured {
		raise(spanRisk, fmt.Sprintf("the whole pull request could not be measured (its start is more than %d commits behind %s): this is the risk of this round's change, and kōjō does not merge it", prBaseDepth, fu.Base))
	}
	if fu.Set > 1 {
		raise(spanRisk, fmt.Sprintf("the pull request is part of a change across %d repositories, and merges cannot be made atomic across repositories: kōjō does not merge it", fu.Set))
	}
	if policy.Risk.Classifier && passed {
		r.classify(ctx, st.ID, risk, whole)
	}
	res.Risk = risk
	var prot *forge.Protection
	if policy.Mode == config.MergeAuto {
		f, _ := r.forge()
		var err error
		if prot, err = f.BranchProtection(ctx, r.repo(), fu.Base); err != nil {
			r.log.Warn("could not read branch protection; treating the branch as unprotected", "err", err)
			prot = nil
		}
	}
	dec := Decide(policy, risk, passed, r.askThread() != nil, prot)
	switch {
	case dec.Action != actAutoMerge && dec.Action != actAskMerge:
	case fu.Alert:
		// The cap of the alert that opened it (capForAlert) holds for the
		// whole pull request, whoever made it ready and asked for more.
		dec = decision{actReadyPR, "a production alert opened this pull request, so kōjō does not merge it: it is left for review"}
	case fu.Red:
		// So does the cap of a red default branch's fix (capForRed).
		dec = decision{actReadyPR, "a failed check on the default branch opened this pull request, so kōjō does not merge it: it is left for review"}
	case !measured || fu.Set > 1:
		dec = decision{actReadyPR, "kōjō does not merge this pull request (see the risk): it is left for review"}
	}
	var deadline time.Time
	if dec.Action == actAskOpen {
		now := r.e.now()
		var capped bool
		if deadline, capped = r.approvalDeadline(approvalPush, now); capped && deadline.Sub(now) < minApprovalWait {
			dec = decision{actDraftPR, "the policy asks a human first, but the session's sandbox expires before an answer could come"}
		}
	}
	done(map[string]any{"decision": dec, "risk": risk}, nil)
	r.audit(ctx, "merge.decide", r.ses.Repo, map[string]any{"action": dec.Action, "reason": dec.Reason, "risk": risk, "follow_up": fu.Round})

	switch {
	case !passed && !fu.Draft:
		// A rejected result is only ever published as a draft, and kōjō
		// cannot turn a pull request back into one.
		res.Outcome = outcomeFailedReport
		why := "the goal critic did not accept the change"
		if u := r.unverified(); len(u) > 0 && r.allPassed() {
			why = "a check of the goal critic could not be verified (" + u[0] + ")"
		}
		return r.deliver(ctx, r.followUpText(res, "Nothing was pushed: "+why+", and this pull request is ready for review, where kōjō only adds work that was accepted. The change is in the session."))
	case policy.Mode == config.MergeAsk && dec.Action != actAskOpen && !fu.Draft:
		// The ask policy wanted a person to answer, and nobody could be
		// asked: as with a question left unanswered, only a draft gets the
		// change.
		res.Outcome = outcomeDeclined
		return r.deliver(ctx, r.followUpText(res, fmt.Sprintf("Nothing was pushed: %s, and kōjō pushes unasked work only to a draft.", dec.Reason)))
	case dec.Action == actAskOpen:
		title := fmt.Sprintf("Push follow-up round %d to pull request #%d?", fu.Round, fu.Number)
		text := fmt.Sprintf("%s\n\n%s\nThis round: %d file(s), +%d −%d · the whole pull request: %d file(s), +%d −%d · risk **%s** (%.2f)\n%s",
			clip(r.st.Summary, 1500), fu.URL, len(combine(parts).Files), combine(parts).Added, combine(parts).Removed,
			len(whole.Files), whole.Added, whole.Removed, risk.Level, risk.Score, bullets(risk.Reasons))
		return r.ask(ctx, approvalPush, title, text, deadline)
	case !passed || dec.Action == actDraftPR || dec.Action == actReadyPR:
		return r.pushRound(ctx, sb, parts, dec, "")
	}
	// The merge policy goes on to the merge, for a pull request that is
	// ready for review: a draft stays a draft, and kōjō does not merge it.
	if err := r.pushRound(ctx, sb, parts, dec, ""); err != nil || fu.Commit == "" || fu.Draft {
		return err
	}
	switch dec.Action {
	case actAskMerge:
		deadline, _ := r.approvalDeadline(approvalMerge, r.e.now())
		return r.ask(ctx, approvalMerge, "Merge this pull request?",
			fmt.Sprintf("%s\nRisk **%s** (%.2f)\n%s\nIt merges at %s once the required checks are green.", fu.URL, risk.Level, risk.Score,
				bullets(risk.Reasons), clipSHA(fu.Commit)), deadline)
	case actAutoMerge:
		// mergeWhenGreen merges the commit just pushed, and only that one.
		r.st.Phase = phaseMergeWait
		return &waitError{status: store.SessionQueued, runAfter: time.Now().Add(time.Minute)}
	}
	return nil
}

// prBaseScript prints where the pull request a follow-up continues starts:
// the merge base of its base branch and the commit the session started
// from. The base branch is fetched next to the workspace's history; its
// name and the commit travel as environment.
const prBaseScript = `set -e
git fetch -q --depth "$KOJO_DEPTH" origin "refs/heads/$KOJO_PR_BASE"
git merge-base "$KOJO_START" FETCH_HEAD`

// wholePullRequest is the change of the whole pull request after this
// round: the workspace against where the pull request starts. measured is
// false when that start could not be found; the change of this round is
// returned then.
func (r *run) wholePullRequest(ctx context.Context, sb sandbox.Sandbox, parts []repoChange) (*diffInfo, bool) {
	round := combine(parts)
	fu := r.st.FollowUp
	if sb == nil || fu.Base == "" {
		return round, false
	}
	out, err := sh(ctx, sb, prBaseScript, map[string]string{"KOJO_PR_BASE": fu.Base, "KOJO_START": r.st.BaseSHA,
		"KOJO_DEPTH": strconv.Itoa(prBaseDepth)}, 0)
	start := lastLine(out)
	if err != nil || !shaRE.MatchString(start) {
		r.log.Warn("could not find where the pull request starts; measuring this round's change alone", "base", fu.Base, "err", err)
		return round, false
	}
	d, err := diffSince(ctx, sb, start, true)
	if err != nil {
		r.log.Warn("could not diff the whole pull request; measuring this round's change alone", "err", err)
		return round, false
	}
	return d, true
}

// commitRE is a commit ID a model may give, abbreviated.
var commitRE = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)

// pushRound commits the round's change to the pull request's branch on top
// of the commit the session started from, writes the description again
// and answers on the pull request. A branch that moved is not overwritten:
// nothing is pushed, and the pull request is told. why explains a push the
// merge policy did not decide on (an unanswered question).
func (r *run) pushRound(ctx context.Context, sb sandbox.Sandbox, parts []repoChange, dec decision, why string) error {
	fu, res := r.st.FollowUp, r.ses.Result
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
		return r.deliver(ctx, r.followUpText(res, fmt.Sprintf("Nothing was pushed: the branch `%s` moved from `%s`, where this session started, to `%s` while it worked, and kōjō does not overwrite commits people push. Mention kōjō again to start a new round from the new head.",
			fu.Branch, clipSHA(r.st.BaseSHA), clipSHA(fu.Moved))))
	}
	res.Outcome, res.Commit = outcomePushed, fu.Commit
	if !fu.Described {
		r.describeFollowUp(ctx, dec)
	}
	line := fmt.Sprintf("Pushed `%s` to this pull request: follow-up round %d of %d.", clipSHA(fu.Commit), fu.Round, fu.Max)
	if why != "" {
		line += " " + why + "."
	}
	switch {
	case fu.Draft:
		line += " It stays a draft."
	case dec.Action == actAutoMerge:
		line += " It merges once the required checks of this commit are green."
	case dec.Action == actAskMerge:
		line += " A person is asked in chat before it merges."
	}
	return r.deliver(ctx, r.followUpText(res, line))
}

// commitRound writes the commit, pinned to the head the session started
// from. A refused push records where the branch is instead.
func (r *run) commitRound(ctx context.Context, changes []forge.FileChange) error {
	fu := r.st.FollowUp
	f, _ := r.forge()
	repo := r.repo()
	message := clip(firstLine(firstNonEmpty(r.st.Summary, fmt.Sprintf("Follow-up round %d", fu.Round))), 100) +
		fmt.Sprintf("\n\nkōjō session %s, follow-up round %d on #%d", r.ses.ID, fu.Round, fu.Number)
	if fu.Alert || fu.Red {
		message = defuseClosing(message)
	}
	_, done := r.step(ctx, "", store.StepSurface, "push to pull request", map[string]any{"number": fu.Number, "branch": fu.Branch,
		"files": len(changes), "expected_head": r.st.BaseSHA})
	cctx := forge.WithExpectedHead(ctx, r.st.BaseSHA)
	if fu.Foreign {
		// The adapter writes a branch outside kojo/* only as the head of
		// the pull request named here, which it reads itself.
		cctx = forge.WithTargetPullRequest(cctx, fu.Number)
	}
	sha, err := f.CommitFiles(cctx, repo, fu.Branch, message, changes)
	if errors.Is(err, forge.ErrBranchRefused) {
		done(nil, err)
		return permanent("the forge refused the push to pull request #%d: %v", fu.Number, err)
	}
	if errors.Is(err, forge.ErrHeadMoved) {
		done(nil, err)
		head := "an unknown commit"
		if pr, gerr := f.GetPR(forge.WithPullRequest(ctx, true), repo, fu.Number); gerr == nil && pr.HeadSHA != "" {
			head = pr.HeadSHA
			if r.landed(ctx, f, head, changes) {
				// This session's own commit, pushed before a restart.
				fu.Commit = head
			}
		}
		if fu.Commit == "" {
			fu.Moved = head
			r.audit(ctx, "pr.push_refused", fmt.Sprintf("%s#%d", r.ses.Repo, fu.Number), map[string]any{"branch": fu.Branch,
				"started_at": r.st.BaseSHA, "head": head, "round": fu.Round})
			r.save(ctx)
			return nil
		}
	} else if err != nil {
		done(nil, err)
		return fmt.Errorf("push to %s: %w", fu.Branch, err)
	} else {
		done(map[string]any{"commit": sha}, nil)
		fu.Commit = sha
	}
	r.st.PR = &prRef{Number: fu.Number, URL: fu.URL, Branch: fu.Branch, HeadSHA: fu.Commit, Draft: fu.Draft}
	r.ses.Result.Commit = fu.Commit
	r.save(ctx)
	r.audit(ctx, "pr.push", fmt.Sprintf("%s#%d", r.ses.Repo, fu.Number), map[string]any{"branch": fu.Branch, "commit": fu.Commit,
		"round": fu.Round, "files": len(changes)})
	return nil
}

// landed reports whether the branch's head already holds exactly the
// change: the session's own commit, made before a restart cut it off.
func (r *run) landed(ctx context.Context, f forge.Forge, head string, changes []forge.FileChange) bool {
	for _, c := range changes {
		got, err := f.GetFile(ctx, r.repo(), head, c.Path)
		switch {
		case c.Delete && errors.Is(err, forge.ErrNotFound):
		case c.Delete, err != nil, string(got) != string(c.Content):
			return false
		}
	}
	return len(changes) > 0
}

// describeFollowUp writes the pull request's description again: what it is
// for, the record of its rounds, this round's report and the merge
// policy's view of the whole pull request. A failure is logged: the
// comment that follows says what happened either way.
func (r *run) describeFollowUp(ctx context.Context, dec decision) {
	fu := r.st.FollowUp
	f, _ := r.forge()
	_, done := r.step(ctx, "", store.StepSurface, "update pull request", map[string]any{"number": fu.Number})
	err := f.UpdatePR(ctx, r.repo(), fu.Number, "", r.followUpBody(ctx, dec))
	done(nil, err)
	if err != nil {
		r.log.Warn("could not write the pull request's description again", "number", fu.Number, "err", err)
		return
	}
	fu.Described = true
	r.save(ctx)
}

// followUpBody is the description of a pull request after a follow-up.
func (r *run) followUpBody(ctx context.Context, dec decision) string {
	r.prepareReport(ctx)
	fu, req := r.st.FollowUp, r.ses.Request
	opener, _ := r.e.Store.GetSession(ctx, req.FollowUp.Session)
	var b strings.Builder
	if opener != nil && opener.Result != nil && strings.TrimSpace(opener.Result.Summary) != "" {
		b.WriteString(strings.TrimSpace(opener.Result.Summary) + "\n\n")
	}
	b.WriteString("## Follow-ups\n\n")
	rounds, err := r.e.followUps(ctx, r.ses.Repo, fu.Number)
	if err != nil {
		r.log.Warn("could not list the pull request's follow-ups", "err", err)
	}
	if !slices.ContainsFunc(rounds, func(s store.Session) bool { return s.ID == r.ses.ID }) {
		rounds = append(rounds, *r.ses)
	}
	for i, s := range rounds {
		if s.ID == r.ses.ID {
			s = *r.ses
		}
		fmt.Fprintf(&b, "%d. %s\n", i+1, roundLine(&s))
	}
	b.WriteString("\n")
	fmt.Fprintf(&b, "## Round %d\n\n", fu.Round)
	if s := strings.TrimSpace(r.st.Summary); s != "" {
		b.WriteString(s + "\n\n")
	}
	if !r.allPassed() {
		b.WriteString("> [!WARNING]\n> This round did **not** meet all of its acceptance criteria. It was pushed because the pull request is a draft. Read the report before building on it.\n\n")
	}
	if rep := r.report(); rep != "" {
		b.WriteString("### Goal critic\n\n" + rep + "\n\n")
	}
	if risk := r.ses.Result.Risk; risk != nil {
		fmt.Fprintf(&b, "## Risk of the whole pull request\n\n**%s** (%.2f) — %s\n", risk.Level, risk.Score, dec.Reason)
		for _, reason := range risk.Reasons {
			b.WriteString("- " + reason + "\n")
		}
		b.WriteString("\n")
	}
	head := b.String()
	b.Reset()
	if opener != nil {
		b.WriteString(issueReference(&opener.Request, opener.Result, r.ses.Repo))
		fmt.Fprintf(&b, "Requested by %s via %s", opener.Request.Actor.ID, opener.Request.Surface)
		if r.e.PublicURL != "" {
			fmt.Fprintf(&b, " ([session %s](%s/sessions/%s))", opener.ID, strings.TrimSuffix(r.e.PublicURL, "/"), opener.ID)
		}
		b.WriteString(". ")
	}
	fmt.Fprintf(&b, "Round %d requested by %s via %s.%s\n\n%s", fu.Round, req.Actor.ID, req.Surface, r.sessionLinks(), footer(r.ses.ID))
	tail := b.String()
	if fu.Alert || fu.Red {
		// What the alert's or the red branch's session and the rounds
		// wrote (alerts.go, branchred.go).
		head, tail = defuseClosing(head), defuseClosing(tail)
	}
	return fitBody(head, tail)
}

// roundLine is one line of a pull request's record of rounds. A person's
// login is written without @, so the description notifies nobody.
func roundLine(s *store.Session) string {
	fu := s.Request.FollowUp
	what := "asked by " + strings.TrimPrefix(s.Request.Actor.ID, "@")
	if fu.Trigger == store.FollowUpCheckFailed {
		name := "a check"
		if fu.Check != nil && fu.Check.Name != "" {
			name = "`" + strings.ReplaceAll(clip(fu.Check.Name, 80), "`", "'") + "`"
		}
		what = "after the failed check " + name
	}
	res := s.Result
	var outcome string
	switch {
	case res == nil:
		outcome = "in progress"
	case res.Commit != "":
		outcome = "`" + clipSHA(res.Commit) + "`"
	case res.Outcome == outcomeBranchMoved:
		outcome = "nothing pushed: the branch moved"
	case res.Outcome == outcomeFailedReport:
		outcome = "nothing pushed: the goal critic did not accept it"
	case res.Outcome == outcomeDeclined:
		outcome = "nothing pushed: declined"
	default:
		outcome = "no change"
	}
	line := what + " — " + outcome
	if res != nil && res.Summary != "" {
		line += ": " + clip(firstLine(res.Summary), 160)
	}
	return line
}

// issueReference is the line of a pull request's description that refers
// to the issue its session worked on, as prBody wrote it when the pull
// request was opened: Fixes only for a passed change in one repository.
func issueReference(asked *store.Request, res *store.SessionResult, prRepo string) string {
	if asked.Number <= 0 || asked.IsPR || asked.Repo == "" {
		return ""
	}
	switch {
	case prRepo == asked.Repo:
		verb := "Refs"
		if res != nil && res.Passed && len(res.PullRequests) <= 1 {
			verb = "Fixes"
		}
		return fmt.Sprintf("%s #%d\n\n", verb, asked.Number)
	case strings.SplitN(prRepo, "/", 2)[0] == strings.SplitN(asked.Repo, "/", 2)[0]:
		_, path, _ := strings.Cut(asked.Repo, "/")
		return fmt.Sprintf("Refs %s#%d\n\n", path, asked.Number)
	}
	return fmt.Sprintf("Refs issue #%d of %s\n\n", asked.Number, asked.Repo)
}

// followUpText is the comment that closes a follow-up on its pull request.
func (r *run) followUpText(res *store.SessionResult, line string) string {
	var b strings.Builder
	if s := strings.TrimSpace(res.Summary); s != "" {
		b.WriteString(s + "\n\n")
	}
	b.WriteString(line)
	if !res.Passed && res.Report != "" {
		b.WriteString("\n\nThe result did not meet all acceptance criteria:\n\n" + res.Report)
	}
	b.WriteString(r.roundNote())
	b.WriteString(r.sessionLink())
	return strings.TrimSpace(b.String())
}

// roundNote says so when a follow-up was the last round of its pull
// request.
func (r *run) roundNote() string {
	fu := r.st.FollowUp
	if fu == nil || fu.Round < fu.Max {
		return ""
	}
	return fmt.Sprintf("\n\nThat was follow-up round %d of %d: kōjō makes no more changes to this pull request (repos.%s.follow_up.max_rounds).",
		fu.Round, fu.Max, r.ses.Repo)
}

// afterPushApproval continues a follow-up after the question whether to
// push it was answered, or closed unanswered. Unanswered, it goes ahead
// only on a pull request that is still a draft, as the ask policy publishes
// unanswered work as a draft.
func (r *run) afterPushApproval(ctx context.Context, a *store.Approval, res *store.SessionResult) error {
	fu := r.st.FollowUp
	if fu == nil {
		return permanent("approval %s asks to push a follow-up, and the session is none", a.ID)
	}
	var dec decision
	why := ""
	switch {
	case a.Status == approvalApproved:
		dec = decision{actReadyPR, "approved by " + a.DecidedBy}
	case a.Status == approvalExpired && fu.Draft:
		dec, why = decision{actDraftPR, "no one answered in chat"}, fmt.Sprintf("No one answered in chat within %s, and the pull request is a draft", waited(a))
	case a.Status == approvalExpired:
		res.Outcome = outcomeDeclined
		return r.deliver(ctx, r.followUpText(res, fmt.Sprintf("Nothing was pushed: no one answered in chat within %s, and kōjō pushes unanswered work only to a draft.", waited(a))))
	default:
		res.Outcome = outcomeDeclined
		return r.deliver(ctx, r.followUpText(res, fmt.Sprintf("Nothing was pushed: %s declined.", a.DecidedBy)))
	}
	sb, err := r.currentSandbox(ctx)
	if err != nil || sb == nil {
		if fu.Commit != "" || fu.Moved != "" {
			return r.pushRound(ctx, nil, nil, dec, why) // pushed before a restart
		}
		return permanent("the session's sandbox is gone, so its change cannot be pushed: %v", err)
	}
	parts, err := r.publishable(ctx, sb)
	if err != nil {
		return err
	}
	return r.pushRound(ctx, sb, parts, dec, why)
}

// ---- Tools ----

// Bounds of what the review and check tools return.
const (
	maxReviewListed = 100
	maxCheckOutput  = 8 << 10
	maxChecksListed = 40
)

// reviewTool runs get_review_comments and get_check_runs. Both only read,
// through the core's own forge client.
func (r *run) reviewTool(ctx context.Context, name string, in toolArgs) (any, error) {
	f, repo, err := r.toolForge()
	if err != nil {
		return nil, err
	}
	number := in.Number
	if number == 0 {
		if !r.ses.Request.IsPR || r.ses.Request.Number == 0 {
			return nil, errors.New("number is required: this session is not about a pull request")
		}
		number = r.ses.Request.Number
	}
	ctx = forge.WithPullRequest(ctx, true)
	if name == skills.ToolReviewComments {
		list, err := f.ListReviewComments(ctx, repo, number)
		if err != nil {
			return nil, err
		}
		omitted := 0
		if len(list) > maxReviewListed {
			omitted, list = len(list)-maxReviewListed, list[len(list)-maxReviewListed:]
		}
		out := make([]map[string]any, 0, len(list))
		for _, c := range list {
			item := map[string]any{"author": c.Author, "created_at": c.CreatedAt, "body": clip(c.Body, 4000)}
			if c.State != "" {
				item["review"] = c.State
			}
			if c.Path != "" {
				item["path"], item["line"] = c.Path, c.Line
				if c.DiffHunk != "" {
					item["diff_hunk"] = clipMiddle(c.DiffHunk, 2000)
				}
			}
			if c.Outdated {
				item["outdated"] = true
			}
			out = append(out, item)
		}
		result := map[string]any{"number": number, "comments": out}
		if omitted > 0 {
			result["omitted_older"] = omitted
		}
		return result, nil
	}

	sha := strings.TrimSpace(in.SHA)
	switch {
	case sha != "" && !commitRE.MatchString(sha):
		return nil, errors.New("sha must be a commit's hexadecimal ID")
	case sha == "" && r.st.FollowUp != nil && number == r.st.FollowUp.Number && r.st.BaseSHA != "":
		// The head the follow-up started from.
		sha = r.st.BaseSHA
	case sha == "":
		pr, err := f.GetPR(ctx, repo, number)
		if err != nil {
			return nil, err
		}
		sha = pr.HeadSHA
	}
	runs, err := f.CheckRuns(ctx, repo, sha)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(runs))
	for _, c := range runs {
		if in.FailedOnly && c.State != forge.ChecksFailure {
			continue
		}
		if len(out) == maxChecksListed {
			break
		}
		item := map[string]any{"name": c.Name, "state": c.State}
		if c.URL != "" {
			item["url"] = c.URL
		}
		if c.Output != "" {
			item["output"] = forge.Keep(c.Output, maxCheckOutput)
		}
		out = append(out, item)
	}
	return map[string]any{"sha": sha, "checks": out}, nil
}

// ---- The dashboard ----

// FollowUpRound is one follow-up session of one of kōjō's pull requests.
type FollowUpRound struct {
	Round     int                 `json:"round"`
	SessionID string              `json:"session_id"`
	Trigger   string              `json:"trigger"`
	Check     string              `json:"check,omitempty"`
	Actor     string              `json:"actor,omitempty"`
	Status    store.SessionStatus `json:"status"`
	Outcome   string              `json:"outcome,omitempty"`
	Commit    string              `json:"commit,omitempty"`
	CreatedAt time.Time           `json:"created_at"`
}

// PullRequestRounds are the follow-ups of one of kōjō's pull requests.
type PullRequestRounds struct {
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	URL    string `json:"url,omitempty"`
	Branch string `json:"branch,omitempty"`
	// OpenedBy is the session that opened the pull request; empty for a
	// person's pull request (Foreign), which kōjō did not open.
	OpenedBy  string          `json:"opened_by"`
	Foreign   bool            `json:"foreign,omitempty"`
	MaxRounds int             `json:"max_rounds"`
	Rounds    []FollowUpRound `json:"rounds"`
}

// Rounds returns the follow-ups of the pull requests a session is part of:
// for a follow-up session, the pull request it continued; for any other,
// each pull request it opened that had a follow-up.
func (e *Engine) Rounds(ctx context.Context, ses *store.Session) ([]PullRequestRounds, error) {
	e.init()
	type target struct {
		repo   string
		number int
	}
	if fu := ses.Request.FollowUp; fu != nil && fu.Foreign {
		return e.foreignRounds(ctx, ses)
	}
	var targets []target
	opener := ses.ID
	switch {
	case ses.Request.FollowUp != nil:
		targets, opener = []target{{ses.Repo, ses.Request.Number}}, ses.Request.FollowUp.Session
	case ses.Result != nil && len(ses.Result.PullRequests) > 0:
		for _, p := range ses.Result.PullRequests {
			targets = append(targets, target{p.Repo, p.Number})
		}
	case ses.Result != nil && ses.Result.PRNumber > 0 && ses.Repo != "":
		targets = []target{{ses.Repo, ses.Result.PRNumber}}
	}
	var out []PullRequestRounds
	for _, t := range targets {
		pr, err := e.Store.GetPullRequest(ctx, t.repo, t.number)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if pr.SessionID != opener {
			continue
		}
		list, err := e.followUps(ctx, t.repo, t.number)
		if err != nil {
			return nil, err
		}
		if len(list) == 0 && ses.Request.FollowUp == nil {
			continue
		}
		item := PullRequestRounds{Repo: t.repo, Number: t.number, URL: pr.URL, Branch: pr.Branch, OpenedBy: opener,
			MaxRounds: e.Config.Snapshot(t.repo).Repos.Repos[t.repo].FollowUps().Rounds(), Rounds: []FollowUpRound{}}
		for i, s := range list {
			fu := s.Request.FollowUp
			round := FollowUpRound{Round: i + 1, SessionID: s.ID, Trigger: fu.Trigger, Actor: s.Request.Actor.ID, Status: s.Status,
				CreatedAt: s.CreatedAt}
			if fu.Check != nil {
				round.Check = fu.Check.Name
			}
			if s.Result != nil {
				round.Outcome, round.Commit = s.Result.Outcome, s.Result.Commit
			}
			item.Rounds = append(item.Rounds, round)
		}
		out = append(out, item)
	}
	return out, nil
}
