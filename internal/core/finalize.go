package core

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/chat"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// Session outcomes.
const (
	outcomeDraftPR      = "draft_pr_opened"
	outcomePR           = "pr_opened"
	outcomeMerged       = "merged"
	outcomeAnswered     = "answered"
	outcomeNoChange     = "no_change"
	outcomeDryRun       = "dry_run"
	outcomeDeclined     = "declined"
	outcomeFailedReport = "failed_with_report"
)

// Approval kinds.
const (
	approvalOpenPR   = "open_pr"
	approvalMerge    = "merge"
	approvalSchedule = "schedule"
)

// openOutcome is the outcome of a session whose pull request stays open
// after the merge policy's last word: the one it opened, or the one a
// follow-up pushed to.
func (r *run) openOutcome() string {
	if r.st.FollowUp != nil {
		return outcomePushed
	}
	return outcomePR
}

// mergeWaitChecks bounds how long a session waits for green checks: one
// look a minute.
const mergeWaitChecks = 120

func (r *run) allPassed() bool {
	if r.st.Failure != "" {
		return false
	}
	for _, res := range r.st.Results {
		if !res.Passed {
			return false
		}
	}
	return true
}

// unverified lists the checks of the session's skill runs that could not
// be verified (an on_base check without a merge base), in order.
func (r *run) unverified() []string {
	var out []string
	for _, res := range r.st.Results {
		out = append(out, res.Unverified...)
	}
	return out
}

// capForUnverified publishes a result with an unverified check only as a
// draft, as when the critic rejects: a person reads why first.
func capForUnverified(dec decision, reasons []string) decision {
	if dec.Action == actDraftPR {
		return dec
	}
	return decision{actDraftPR, "a check of the goal critic could not be verified (" + reasons[0] + "), so the pull request stays a draft"}
}

// report is the goal critic's report over every delegated skill, in
// Markdown. It goes into the pull request and the dashboard.
func (r *run) report() string {
	if len(r.st.Results) == 0 && r.st.Failure == "" {
		return ""
	}
	var b strings.Builder
	if r.st.Failure != "" {
		fmt.Fprintf(&b, "**The session stopped early:** %s\n\n", r.st.Failure)
	}
	for _, res := range r.st.Results {
		mark := "✅"
		if !res.Passed {
			mark = "❌"
		}
		fmt.Fprintf(&b, "%s **%s** — %d attempt(s)", mark, res.Skill, res.Attempts)
		if n := len(res.ChangedFiles); n > 0 {
			fmt.Fprintf(&b, ", %d file(s) changed (+%d −%d)", n, res.Added, res.Removed)
		}
		b.WriteString("\n")
		if res.Stopped != "" {
			fmt.Fprintf(&b, "  - stopped: %s\n", res.Stopped)
		}
		for _, c := range res.Checks {
			state := c.state()
			if !c.Passed && !c.Skipped && !c.Unverified {
				state = fmt.Sprintf("failed (exit %d)", c.ExitCode)
			}
			if c.OnBase {
				state += " (on the code from before the pull request)"
			}
			fmt.Fprintf(&b, "  - check `%s`: %s\n", c.Name, state)
		}
		for _, f := range res.Failures {
			fmt.Fprintf(&b, "  - unmet: %s\n", f)
		}
	}
	return strings.TrimSpace(b.String())
}

// finalize turns the session's work into its outcome: nothing, an answer, or
// a pull request as the merge policy allows. Failed work is still delivered,
// as a draft with a report.
func (r *run) finalize(ctx context.Context) error {
	// A CLI's run the checkpoint still names may be changing the workspace:
	// nothing is read out of a sandbox, let alone published, until a skill's
	// next start kills it. runAgent and runSkill end the session before
	// this; it is the backstop (ruling R22).
	if r.st.AgentRun != "" {
		return fmt.Errorf("%w: the coding-agent CLI's run %s may still be running, so nothing is published", errCleanup, r.st.AgentRun)
	}
	req := r.ses.Request
	passed := r.allPassed()
	res := &store.SessionResult{Summary: r.st.Summary, Report: r.report(), Outputs: r.st.Outputs, Passed: passed, Plan: r.currentPlan()}
	if fu := r.st.FollowUp; fu != nil {
		res.Round = fu.Round
	}
	r.ses.Result = res

	sb, err := r.currentSandbox(ctx)
	if err != nil {
		return err
	}
	// The change of the session's repository and of each linked repository
	// it may publish to: one part per repository that changed.
	var parts []repoChange
	if sb != nil && r.st.BaseSHA != "" {
		if parts, err = r.publishable(ctx, sb); err != nil {
			return err
		}
	}
	d := combine(parts)
	changed := len(d.Files) > 0
	if changed {
		// The dashboard shows the change with the step that wrote each
		// block of it, published or not.
		res.Diff = d.Patch
		res.Provenance = r.provenance(ctx, sb, parts)
	}

	switch {
	case req.DryRun:
		res.Outcome = outcomeDryRun
		return nil
	case !changed || req.Repo == "" || !req.Actor.Trusted:
		// Nothing to publish: answer where the request came from.
		res.Outcome = outcomeAnswered
		if !passed {
			res.Outcome = outcomeFailedReport
		} else if len(r.st.Results) == 0 && r.st.Summary == "" {
			res.Outcome = outcomeNoChange
		}
		return r.deliver(ctx, r.finalText(res))
	}
	if r.st.FollowUp != nil {
		// A follow-up commits to the pull request it continues. A round
		// with a check that could not be verified is treated as one the
		// critic rejected: it goes only to a draft.
		return r.finalizeFollowUp(ctx, sb, parts, passed && len(r.unverified()) == 0)
	}

	// There is a change to publish: ask the merge policy. A change across
	// repositories gets one decision for all of its pull requests.
	policy, loweredBy := r.setPolicy(parts)
	st, done := r.step(ctx, "", store.StepMerge, "merge policy", map[string]any{"mode": policy.Mode,
		"files": len(d.Files), "added": d.Added, "removed": d.Removed, "repositories": len(parts)})
	risk := assessRisk(policy, parts, passed)
	if policy.Risk.Classifier && passed {
		r.classify(ctx, st.ID, risk, d)
	}
	res.Risk = risk
	var prot *forge.Protection
	if policy.Mode == "auto_merge" {
		f, _ := r.forge()
		if prot, err = f.BranchProtection(ctx, r.repo(), r.targetBranch(ctx)); err != nil {
			r.log.Warn("could not read branch protection; treating the branch as unprotected", "err", err)
			prot = nil
		}
	}
	dec := capForSet(parts, Decide(policy, risk, passed, r.chatThread() != nil, prot))
	if req.Kind == store.KindAlert {
		// A production alert's change is always a draft (alerts.go).
		dec = capForAlert(dec)
	}
	if req.Kind == store.KindBranchRed {
		// So is a red default branch's fix (branchred.go).
		dec = capForRed(dec)
	}
	if r.onFork(ctx) {
		// And a pull request stacked on a fork's, which carries the fork's
		// commits: the risk above measured this session's change only.
		dec = capForFork(dec, req.Number)
	}
	if u := r.unverified(); len(u) > 0 {
		dec = capForUnverified(dec, u)
	}
	if loweredBy != "" && passed {
		dec.Reason += fmt.Sprintf(" (the policy of %s, which the change spans, is %s)", loweredBy, policy.Mode)
	}
	// The question to open a pull request closes before the sandbox that
	// holds the change expires. When that leaves too little time to answer,
	// nobody is asked.
	var deadline time.Time
	if dec.Action == actAskOpen {
		now := r.e.now()
		var capped bool
		if deadline, capped = r.approvalDeadline(approvalOpenPR, now); capped && deadline.Sub(now) < minApprovalWait {
			dec = decision{actDraftPR, "the policy asks a human first, but the session's sandbox expires before an answer could come, so it is published as a draft"}
		}
	}
	done(map[string]any{"decision": dec, "risk": risk}, nil)
	r.audit(ctx, "merge.decide", r.ses.Repo, map[string]any{"action": dec.Action, "reason": dec.Reason, "risk": risk})

	switch dec.Action {
	case actAskOpen:
		title, text := "Open a pull request?", fmt.Sprintf("%s\n\n%d file(s), +%d −%d · risk **%s** (%.2f)\n%s", clip(r.st.Summary, 1500),
			len(d.Files), d.Added, d.Removed, risk.Level, risk.Score, bullets(risk.Reasons))
		if len(parts) > 1 {
			title = fmt.Sprintf("Open pull requests in %d repositories?", len(parts))
			var per strings.Builder
			for i := range parts {
				fmt.Fprintf(&per, "• %s: %d file(s), +%d −%d\n", parts[i].repo(r), len(parts[i].diff.Files), parts[i].diff.Added, parts[i].diff.Removed)
			}
			text = fmt.Sprintf("%s\n\n%s\nRisk **%s** (%.2f)\n%s", clip(r.st.Summary, 1500), per.String(), risk.Level, risk.Score, bullets(risk.Reasons))
		}
		return r.ask(ctx, approvalOpenPR, title, text, deadline)
	case actDraftPR:
		if err := r.publish(ctx, parts, true, dec); err != nil {
			return err
		}
		res.Outcome = outcomeDraftPR
		if !passed {
			res.Outcome = outcomeFailedReport
		}
		return r.deliver(ctx, r.finalText(res))
	default:
		if err := r.publish(ctx, parts, false, dec); err != nil {
			return err
		}
		res.Outcome = outcomePR
		if err := r.deliver(ctx, r.finalText(res)); err != nil {
			return err
		}
		switch dec.Action {
		case actAskMerge:
			deadline, _ := r.approvalDeadline(approvalMerge, r.e.now())
			return r.ask(ctx, approvalMerge, "Merge this pull request?",
				fmt.Sprintf("%s\nRisk **%s** (%.2f)\n%s\nIt merges once the required checks are green.", r.st.PR.URL, risk.Level, risk.Score, bullets(risk.Reasons)), deadline)
		case actAutoMerge:
			r.st.Phase = phaseMergeWait
			return &waitError{status: store.SessionQueued, runAfter: time.Now().Add(time.Minute)}
		}
		return nil
	}
}

func bullets(list []string) string {
	var b strings.Builder
	for _, s := range list {
		b.WriteString("• " + s + "\n")
	}
	return b.String()
}

// finalText is the message that closes the session where it was asked.
func (r *run) finalText(res *store.SessionResult) string {
	var b strings.Builder
	if s := strings.TrimSpace(res.Summary); s != "" {
		b.WriteString(s)
	} else if r.st.Failure == "" {
		b.WriteString("Done.")
	}
	draft := (len(res.PullRequests) > 0 && res.PullRequests[0].Draft) || (r.st.PR != nil && r.st.PR.Draft)
	switch {
	case len(res.PullRequests) > 1:
		// A change across repositories: every pull request, by repository.
		kind := "Pull requests"
		if draft {
			kind = "Draft pull requests"
		}
		fmt.Fprintf(&b, "\n\n%s:", kind)
		for _, p := range res.PullRequests {
			fmt.Fprintf(&b, "\n- %s: %s", p.Repo, p.URL)
		}
	case res.PRURL != "":
		kind := "Pull request"
		if draft {
			kind = "Draft pull request"
		}
		fmt.Fprintf(&b, "\n\n%s: %s", kind, res.PRURL)
	}
	if !res.Passed && res.Report != "" {
		b.WriteString("\n\nThe result did not meet all acceptance criteria:\n\n" + res.Report)
	}
	b.WriteString(r.linkedSkipNotes())
	b.WriteString(r.roundNote())
	b.WriteString(r.sessionLink())
	return strings.TrimSpace(b.String())
}

// chatThread is the chat thread of the request, when it has one on a
// configured surface.
func (r *run) chatThread() *store.ThreadRef {
	th := r.ses.Request.Thread
	if th == nil {
		return nil
	}
	if _, ok := r.e.Chats[th.Surface]; !ok {
		return nil
	}
	return th
}

func chatThread(t *store.ThreadRef) chat.Thread {
	return chat.Thread{Surface: t.Surface, Channel: t.Channel, ThreadID: t.ThreadID}
}

func chatApproval(a *store.Approval) chat.Approval {
	return chat.Approval{ID: a.ID, Title: a.Title, Text: a.Text, Options: []chat.Option{
		{Value: "approve", Label: "Approve", Style: "primary"}, {Value: "deny", Label: "Deny", Style: "danger"}}}
}

// confidential reports whether the session ran a skill whose report must
// not be published.
func (r *run) confidential() bool {
	for _, res := range r.st.Results {
		if sk, ok := r.set.Skills[res.Skill]; ok && sk.Confidential {
			return true
		}
	}
	return false
}

// deliver posts a message where the request came from: its chat thread, or
// the issue or pull request it is about. Requests from the CLI, the
// dashboard and MCP read the result from the session instead.
func (r *run) deliver(ctx context.Context, text string) error {
	req := r.ses.Request
	if req.DryRun || strings.TrimSpace(text) == "" {
		return nil
	}
	if t, tk := r.ticket(); t != nil {
		return r.deliverTicket(ctx, t, tk, text) // tickets.go
	}
	if th := r.chatThread(); th != nil {
		_, done := r.step(ctx, "", store.StepSurface, "chat message", map[string]any{"surface": th.Surface, "channel": th.Channel})
		ref, err := r.e.Chats[th.Surface].Post(ctx, chatThread(th), chat.Outgoing{Text: text})
		done(map[string]any{"message": ref.MessageID}, err)
		if err != nil {
			return fmt.Errorf("post to %s: %w", th.Surface, err)
		}
		if r.ses.Result != nil && r.ses.Result.URL == "" {
			r.ses.Result.URL = th.Surface + ":" + th.Channel
		}
		return nil
	}
	f, ok := r.forge()
	if !ok || req.Number == 0 {
		return nil
	}
	if r.confidential() && !r.st.Private {
		// The report of a confidential skill (a security audit) is not
		// published on a repository anyone can read.
		text = "The report of this run is confidential and was not posted here. Maintainers can read it in the kōjō dashboard." + r.sessionLink()
	}
	_, done := r.step(ctx, "", store.StepSurface, "comment", map[string]any{"number": req.Number})
	c, err := f.Comment(forge.WithPullRequest(ctx, req.IsPR), r.repo(), req.Number, text+"\n\n"+footer(r.ses.ID))
	if err != nil {
		done(nil, err)
		return fmt.Errorf("comment on %s#%d: %w", r.ses.Repo, req.Number, err)
	}
	done(map[string]any{"url": c.HTMLURL}, nil)
	if r.ses.Result != nil && r.ses.Result.URL == "" {
		r.ses.Result.URL = c.HTMLURL
	}
	r.audit(ctx, "comment.post", fmt.Sprintf("%s#%d", r.ses.Repo, req.Number), map[string]any{"url": c.HTMLURL})
	return nil
}

// ask posts an approval request and parks the session until someone decides
// or the deadline passes. The session is claimed again at the deadline, by
// whichever worker of whichever replica gets it first.
func (r *run) ask(ctx context.Context, kind, title, text string, deadline time.Time) error {
	th := r.askThread()
	a := &store.Approval{SessionID: r.ses.ID, Kind: kind, Title: title, Text: text + "\n\n" + untilLine(kind, deadline), Thread: th,
		Deadline: deadline}
	if err := r.e.Store.PutApproval(ctx, a); err != nil {
		return err
	}
	ref, err := r.e.Chats[th.Surface].AskApproval(ctx, chatThread(th), chatApproval(a))
	if err != nil {
		return fmt.Errorf("ask for approval: %w", err)
	}
	// Where the message is, as the surface named it: what replacing its
	// buttons needs when the question expires.
	a.MessageID = ref.MessageID
	if ref.Thread.Channel != "" {
		a.Thread = &store.ThreadRef{Surface: th.Surface, Channel: ref.Thread.Channel, ThreadID: ref.Thread.ThreadID}
	}
	if err := r.e.Store.PutApproval(ctx, a); err != nil {
		return err
	}
	r.st.Phase, r.st.ApprovalID = phaseApproval, a.ID
	r.audit(ctx, "approval.ask", a.ID, map[string]any{"kind": kind, "deadline": deadline})
	if kind == approvalMerge {
		// The pull request is open: nothing that follows needs the sandbox,
		// so it goes now instead of idling until the answer.
		r.cleanup(ctx)
	}
	return &waitError{status: store.SessionWaiting, runAfter: deadline}
}

// afterApproval continues a session whose approval was decided, or whose
// approval's deadline passed with no decision.
func (r *run) afterApproval(ctx context.Context) error {
	a, err := r.e.Store.GetApproval(ctx, r.st.ApprovalID)
	if err != nil {
		return permanent("approval %s: %w", r.st.ApprovalID, err)
	}
	res := r.ses.Result
	if res == nil {
		res = &store.SessionResult{Summary: r.st.Summary, Report: r.report(), Outputs: r.st.Outputs, Passed: r.allPassed()}
		r.ses.Result = res
	}
	if a.Status == approvalPending {
		if a.Deadline.IsZero() {
			// Asked before approvals had a deadline: it counts from then.
			a.Deadline, _ = r.approvalDeadline(a.Kind, a.CreatedAt)
		}
		if r.e.now().Before(a.Deadline) {
			// Claimed early: a restart, or a lost lease.
			return &waitError{status: store.SessionWaiting, runAfter: a.Deadline}
		}
		if a, err = r.e.expireApproval(ctx, a); err != nil {
			return err
		}
	}
	res.Approval = a.Status
	switch {
	case a.Kind == approvalPush:
		return r.afterPushApproval(ctx, a, res)
	case a.Kind == approvalOpenPR && a.Status == approvalExpired:
		return r.publishUnanswered(ctx, a, res)
	case a.Kind == approvalMerge && a.Status == approvalExpired:
		res.Outcome = r.openOutcome()
		return r.deliver(ctx, fmt.Sprintf("No one answered within %s whether to merge %s, so it was not merged. It stays open for review.", waited(a), r.st.PR.URL))
	case a.Kind == approvalOpenPR && a.Status == approvalApproved:
		sb, err := r.currentSandbox(ctx)
		if err != nil || sb == nil {
			return permanent("the session's sandbox is gone, so its change cannot be published: %v", err)
		}
		// One approval covers every pull request of a change across
		// repositories.
		parts, err := r.publishable(ctx, sb)
		if err != nil {
			return err
		}
		if err := r.publish(ctx, parts, false, decision{actReadyPR, "approved by " + a.DecidedBy}); err != nil {
			return err
		}
		res.Outcome = outcomePR
		return r.deliver(ctx, r.finalText(res))
	case a.Kind == approvalOpenPR:
		res.Outcome = outcomeDeclined
		return r.deliver(ctx, fmt.Sprintf("No pull request was opened: %s declined.%s", a.DecidedBy, r.sessionLink()))
	case a.Kind == approvalMerge && a.Status == approvalApproved:
		r.st.Phase = phaseMergeWait
		r.save(ctx)
		return r.mergeWhenGreen(ctx)
	default:
		res.Outcome = r.openOutcome()
		return r.deliver(ctx, fmt.Sprintf("The pull request stays open for review: %s declined the merge.", a.DecidedBy))
	}
}

// mergeWhenGreen merges the session's pull request once its checks pass. It
// never merges on anything but a success: red checks leave the pull request
// open, and checks that never finish time out.
func (r *run) mergeWhenGreen(ctx context.Context) error {
	f, ok := r.forge()
	if !ok || r.st.PR == nil {
		return permanent("there is no pull request to merge")
	}
	res := r.ses.Result
	if res == nil {
		res = &store.SessionResult{Summary: r.st.Summary, Report: r.report(), Passed: r.allPassed(), PRURL: r.st.PR.URL, PRNumber: r.st.PR.Number}
		r.ses.Result = res
	}
	state, err := f.ChecksStatus(ctx, r.repo(), r.st.PR.HeadSHA)
	if err != nil {
		return err
	}
	switch state {
	case forge.ChecksSuccess:
		_, done := r.step(ctx, "", store.StepSurface, "merge pull request", map[string]any{"number": r.st.PR.Number})
		// Pinned to the commit whose checks were just read: a commit pushed
		// to the branch since the pull request was opened has no verdict.
		err := f.MergePR(ctx, r.repo(), r.st.PR.Number, r.snap.MergePolicy.MergeMethod, r.st.PR.HeadSHA)
		done(nil, err)
		if errors.Is(err, forge.ErrHeadMoved) {
			res.Outcome = r.openOutcome()
			return r.deliver(ctx, fmt.Sprintf("The checks of %s are green at %s, but the pull request has newer commits, so it was not merged. It stays open.", r.st.PR.URL, clipSHA(r.st.PR.HeadSHA)))
		}
		if err != nil {
			res.Outcome = r.openOutcome()
			return r.deliver(ctx, fmt.Sprintf("The checks are green but %s could not be merged: %v. It stays open.", r.st.PR.URL, err))
		}
		res.Outcome = outcomeMerged
		r.audit(ctx, "pr.merge", fmt.Sprintf("%s#%d", r.ses.Repo, r.st.PR.Number), map[string]any{"method": r.snap.MergePolicy.MergeMethod})
		r.e.Metrics.prMerged()
		// The forge reports the merge too; whichever comes first counts.
		_ = r.e.pullRequestClosed(context.WithoutCancel(ctx), r.ses.Repo, r.st.PR.Number, true, "kojo")
		return r.deliver(ctx, fmt.Sprintf("Merged %s after its required checks passed.", r.st.PR.URL))
	case forge.ChecksFailure:
		res.Outcome = r.openOutcome()
		return r.deliver(ctx, fmt.Sprintf("The checks of %s failed, so it was not merged. It stays open for a maintainer.", r.st.PR.URL))
	}
	r.st.MergeChecks++
	if r.st.MergeChecks > mergeWaitChecks {
		res.Outcome = r.openOutcome()
		return r.deliver(ctx, fmt.Sprintf("The checks of %s did not finish in time, so it was not merged. It stays open.", r.st.PR.URL))
	}
	return &waitError{status: store.SessionQueued, runAfter: time.Now().Add(time.Minute)}
}

// targetBranch is the branch the session's pull request goes against: the
// default branch, or, for work on a pull request, that pull request's own
// branch. A fork's branch name means nothing in the base repository, so
// work on a fork's pull request goes against that pull request's base. It
// is empty when the pull request cannot be read.
func (r *run) targetBranch(ctx context.Context) string {
	req := r.ses.Request
	if !req.IsPR || req.Number == 0 || req.AfterMerge {
		return r.st.BaseBranch
	}
	f, ok := r.forge()
	if !ok {
		return ""
	}
	pr, err := f.GetPR(ctx, r.repo(), req.Number)
	if err != nil {
		return ""
	}
	if pr.Fork {
		return pr.Base
	}
	return pr.Head
}

// onFork reports whether the session works on a fork's pull request, so
// that its own pull request goes against that pull request's base and
// carries the fork's commits. A pull request that cannot be read counts
// as one: publishing it is refused at targetBranch anyway.
func (r *run) onFork(ctx context.Context) bool {
	req := r.ses.Request
	if !req.IsPR || req.Number == 0 || req.FollowUp != nil {
		return false
	}
	f, ok := r.forge()
	if !ok {
		return false
	}
	pr, err := f.GetPR(ctx, r.repo(), req.Number)
	return err != nil || pr.Fork
}

// holdsForkCode reports whether the session's workspace holds code from a
// fork: it works at the head of a fork's pull request (refs/pull/<n>/head),
// as onFork says, rather than on the default branch after that pull request
// merged. A pull request that cannot be read counts as a fork's. Nothing
// that puts a secret within reach of every process in the sandbox may run
// there, because the fork's code runs there too: a command MCP server
// whose env names a credential (mcptools.go), or an engine's key
// (docs/design.md §17.10).
func (r *run) holdsForkCode(ctx context.Context) bool {
	if r.ses.Request.AfterMerge {
		return false
	}
	return r.onFork(ctx)
}

// capForFork keeps a pull request stacked on a fork's a draft that kōjō
// never merges or asks about: it carries commits from outside the
// repository that no risk rule looked at.
func capForFork(dec decision, number int) decision {
	if dec.Action == actDraftPR {
		return dec
	}
	return decision{actDraftPR, fmt.Sprintf("the session worked on pull request #%d from a fork, so its pull request carries that fork's commits, which the risk score did not measure: it stays a draft for a person to review", number)}
}

var slugRE = regexp.MustCompile(`[^a-z0-9]+`)

// branchName is the branch a session pushes to. Pushes only ever go to
// kojo/* branches.
func (r *run) branchName() string {
	slug := strings.Trim(slugRE.ReplaceAllString(strings.ToLower(r.ses.Title), "-"), "-")
	if len(slug) > 40 {
		slug = strings.Trim(slug[:40], "-")
	}
	id := r.ses.ID
	if len(id) > 8 {
		id = id[len(id)-8:]
	}
	if slug == "" {
		return "kojo/" + id
	}
	return "kojo/" + slug + "-" + id
}

// publish pushes the session's change to a kojo/* branch and opens a pull
// request: one per repository that changed, the session's own first, each
// through its own forge. The core does this through the forge's API with
// its own short-lived token: the sandbox never holds a credential that can
// write. The bounds on what is published hold for the change as a whole.
func (r *run) publish(ctx context.Context, parts []repoChange, draft bool, dec decision) error {
	r.prepareReport(ctx)
	if _, ok := r.forge(); !ok {
		return permanent("forge of %s is not configured", r.ses.Repo)
	}
	sb, err := r.currentSandbox(ctx)
	if err != nil || sb == nil {
		if r.allPublished(parts) {
			return nil // published before a restart
		}
		return permanent("the session's sandbox is gone, so its change cannot be published: %v", err)
	}
	changes, err := r.readChanges(ctx, sb, parts)
	if err != nil {
		return err
	}

	req := r.ses.Request
	branch := r.branchName()
	title := clip(firstLine(firstNonEmpty(req.Title, r.st.Title, r.ses.Title)), 100)
	if title == "" {
		title = "Changes from kōjō session " + r.ses.ID
	}
	if req.Kind == store.KindAlert || req.Kind == store.KindBranchRed {
		title = defuseClosing(title)
	}
	for i := range parts {
		c := &parts[i]
		if r.prOf(c) != nil {
			continue // published before a restart
		}
		repoID := c.repo(r)
		repo, _ := skills.ParseRepoID(repoID)
		f, ok := r.e.Forges[repo.Forge]
		if !ok {
			return permanent("forge of %s is not configured", repoID)
		}
		base, baseSHA := r.targetBranch(ctx), r.st.BaseSHA
		if c.linked != nil {
			base, baseSHA = c.linked.BaseBranch, c.linked.BaseSHA
		}
		if base == "" {
			return fmt.Errorf("read pull request #%d to find its branch", req.Number)
		}
		_, done := r.step(ctx, "", store.StepSurface, "open pull request", map[string]any{"repo": repoID, "branch": branch, "base": base,
			"draft": draft, "files": len(changes[i])})
		pr, err := r.push(ctx, f, repo, branch, base, baseSHA, title, draft, changes[i], r.prBody(dec, parts, i))
		if err != nil {
			done(nil, err)
			return err
		}
		done(map[string]any{"number": pr.Number, "url": pr.HTMLURL}, nil)
		ref := &prRef{Number: pr.Number, URL: pr.HTMLURL, Branch: branch, HeadSHA: pr.HeadSHA, Draft: draft}
		inRepo := func(p string) bool { return !isLinkedPath(p) }
		if c.linked == nil {
			r.st.PR = ref
		} else {
			c.linked.PR = ref
			dir := c.linked.dir() + "/"
			inRepo = func(p string) bool { return strings.HasPrefix(p, dir) }
		}
		r.ses.Result.PullRequests = r.pullRequests()
		primary := r.ses.Result.PullRequests[0]
		r.ses.Result.Branch, r.ses.Result.PRNumber, r.ses.Result.PRURL = primary.Branch, primary.Number, primary.URL
		r.save(ctx)
		r.audit(ctx, "pr.open", fmt.Sprintf("%s#%d", repoID, pr.Number), map[string]any{"branch": branch, "draft": draft, "files": len(changes[i]), "url": pr.HTMLURL})
		r.e.Metrics.prOpened(draft)
		r.recordPullRequest(ctx, repoID, ref, inRepo)
	}
	r.listPullRequests(ctx, parts, dec)
	return nil
}

// readChanges reads the files of a change out of the sandbox, one list per
// part, within the bounds of what one session publishes.
func (r *run) readChanges(ctx context.Context, sb sandbox.Sandbox, parts []repoChange) ([][]forge.FileChange, error) {
	if n := len(combine(parts).Files); n > maxPushedFiles {
		return nil, permanent("the change touches %d files; at most %d are published by one session", n, maxPushedFiles)
	}
	changes := make([][]forge.FileChange, len(parts))
	total := 0
	for i := range parts {
		for _, c := range parts[i].diff.Files {
			if c.Status == "D" {
				changes[i] = append(changes[i], forge.FileChange{Path: c.Path, Delete: true})
				continue
			}
			b, mode, err := readFile(ctx, sb, parts[i].wsPath(c.Path), maxFileBytes)
			if err != nil {
				if errors.Is(err, errTooLarge) {
					return nil, permanent("cannot publish the change: %w", err)
				}
				return nil, fmt.Errorf("read %s from the sandbox: %w", parts[i].wsPath(c.Path), err)
			}
			if total += len(b); total > maxPushBytes {
				return nil, permanent("the change is larger than %d bytes; one session does not publish that much", maxPushBytes)
			}
			changes[i] = append(changes[i], forge.FileChange{Path: c.Path, Content: b, Mode: mode})
		}
	}
	return changes, nil
}

// prOf is the pull request the session opened for one part of its change.
func (r *run) prOf(c *repoChange) *prRef {
	if c.linked == nil {
		return r.st.PR
	}
	return c.linked.PR
}

func (r *run) allPublished(parts []repoChange) bool {
	for i := range parts {
		if r.prOf(&parts[i]) == nil {
			return false
		}
	}
	return len(parts) > 0
}

// pullRequests are the pull requests the session opened: on its own
// repository first, then on its linked repositories.
func (r *run) pullRequests() []store.PullRequestLink {
	var out []store.PullRequestLink
	if p := r.st.PR; p != nil {
		out = append(out, store.PullRequestLink{Repo: r.ses.Repo, Number: p.Number, URL: p.URL, Branch: p.Branch, Draft: p.Draft})
	}
	for _, l := range r.st.Linked {
		if p := l.PR; p != nil {
			out = append(out, store.PullRequestLink{Repo: l.Repo, Number: p.Number, URL: p.URL, Branch: p.Branch, Draft: p.Draft})
		}
	}
	return out
}

// listPullRequests makes each pull request of a change across repositories
// link all the others. A description is written before the pull requests
// opened after it exist, so only the last one opened links them all; once
// all are open, the description of each earlier one is written again with
// every link. When that fails, a comment on the pull request carries the
// links instead, so they are not lost, and the failure is logged. A comment
// that fails too is logged: the pull requests are open, and the answer to
// the request names them all.
func (r *run) listPullRequests(ctx context.Context, parts []repoChange, dec decision) {
	r.prepareReport(ctx)
	all := r.pullRequests()
	if len(parts) < 2 || len(all) < 2 {
		return
	}
	for i := range parts[:len(parts)-1] {
		c := &parts[i]
		ref := r.prOf(c)
		if ref == nil || ref.Listed {
			continue
		}
		repoID := c.repo(r)
		repo, _ := skills.ParseRepoID(repoID)
		f := r.e.Forges[repo.Forge]
		_, done := r.step(ctx, "", store.StepSurface, "update pull request", map[string]any{"repo": repoID, "number": ref.Number})
		err := f.UpdatePR(ctx, repo, ref.Number, "", r.prBody(dec, parts, i))
		if err == nil {
			done(map[string]any{"url": ref.URL}, nil)
			ref.Listed = true
			r.save(ctx)
			continue
		}
		done(nil, err)
		r.log.Warn("could not rewrite a pull request's description to link the others; commenting the links instead",
			"repo", repoID, "number", ref.Number, "err", err)
		var b strings.Builder
		fmt.Fprintf(&b, "This pull request is part of a change across %d repositories, made by one kōjō session. Its pull requests:\n\n", len(all))
		for _, p := range all {
			fmt.Fprintf(&b, "- %s: %s", p.Repo, p.URL)
			if p.Repo == repoID {
				b.WriteString(" (this one)")
			}
			b.WriteString("\n")
		}
		_, done = r.step(ctx, "", store.StepSurface, "comment", map[string]any{"repo": repoID, "number": ref.Number})
		cm, err := f.Comment(forge.WithPullRequest(ctx, true), repo, ref.Number, b.String()+"\n"+footer(r.ses.ID))
		if err != nil {
			done(nil, err)
			r.log.Warn("could not list the other pull requests on one of them", "repo", repoID, "number", ref.Number, "err", err)
			continue
		}
		done(map[string]any{"url": cm.HTMLURL}, nil)
		ref.Listed = true
		r.save(ctx)
	}
}

func (r *run) push(ctx context.Context, f forge.Forge, repo forge.Repo, branch, base, baseSHA, title string, draft bool, changes []forge.FileChange, body string) (*forge.PullRequest, error) {
	if err := f.CreateBranch(ctx, repo, branch, baseSHA); err != nil {
		return nil, fmt.Errorf("create branch %s: %w", branch, err)
	}
	message := title + "\n\nkōjō session " + r.ses.ID
	if req := r.ses.Request; req.Kind == store.KindAlert && req.Alert != nil {
		message = alertCommitMessage(req.Alert) + "\n\nkōjō session " + r.ses.ID
	}
	sha, err := f.CommitFiles(ctx, repo, branch, message, changes)
	if err != nil {
		return nil, fmt.Errorf("commit to %s: %w", branch, err)
	}
	pr, err := f.OpenPR(ctx, repo, forge.PRRequest{Head: branch, Base: base, Title: title, Body: body, Draft: draft})
	if err != nil {
		return nil, fmt.Errorf("open pull request: %w", err)
	}
	if pr.HeadSHA == "" {
		pr.HeadSHA = sha
	}
	return pr, nil
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// prBody is the description of the pull request on parts[i]: what was done,
// the goal critic's report, the risk assessment, the step that wrote each
// block of the change, the other pull requests of a change across
// repositories, and who asked for it.
func (r *run) prBody(dec decision, parts []repoChange, i int) string {
	req := r.ses.Request
	var b strings.Builder
	if s := strings.TrimSpace(r.st.Summary); s != "" {
		b.WriteString(s + "\n\n")
	}
	if !r.allPassed() {
		b.WriteString("> [!WARNING]\n> This change did **not** meet all of its acceptance criteria. It is published as a draft so the work and the reasons are not lost. Read the report before building on it.\n\n")
	}
	if u := r.unverified(); len(u) > 0 {
		b.WriteString("> [!WARNING]\n> A check could not be verified, so this pull request is a draft: " + strings.Join(u, "; ") + ".\n\n")
	}
	if rep := r.report(); rep != "" {
		b.WriteString("## Goal critic\n\n" + rep + "\n\n")
	}
	if risk := r.ses.Result.Risk; risk != nil {
		fmt.Fprintf(&b, "## Risk\n\n**%s** (%.2f) — %s\n", risk.Level, risk.Score, dec.Reason)
		for _, reason := range risk.Reasons {
			b.WriteString("- " + reason + "\n")
		}
		b.WriteString("\n")
	}
	// The plan a person approved before the work (plan.go).
	b.WriteString(r.planSection())
	// What follows is short and stays whole when the description is cut
	// to fit maxPRBody: the issue, the other pull requests, the footer.
	head := b.String()
	b.Reset()
	// The merged pull request a session after a merge follows (on_merge).
	if req.AfterMerge && req.Number > 0 {
		if parts[i].linked == nil {
			fmt.Fprintf(&b, "Follows #%d.\n\n", req.Number)
		} else {
			fmt.Fprintf(&b, "Follows %s#%d.\n\n", r.repo().Path, req.Number)
		}
	}
	if req.Number > 0 && !req.IsPR {
		switch c := parts[i]; {
		case c.linked == nil:
			// Across repositories no one pull request completes the
			// issue: merging one must not close it.
			verb := "Refs"
			if r.allPassed() && len(parts) == 1 {
				verb = "Fixes"
			}
			fmt.Fprintf(&b, "%s #%d\n\n", verb, req.Number)
		case strings.HasPrefix(c.linked.Repo, r.repo().Forge+"/"):
			// The issue is in another repository of the same forge:
			// a cross-repository reference, which never closes it.
			fmt.Fprintf(&b, "Refs %s#%d\n\n", r.repo().Path, req.Number)
		default:
			fmt.Fprintf(&b, "Refs issue #%d of %s\n\n", req.Number, r.ses.Repo)
		}
	}
	// The tracker's ticket the request came from (tickets.go).
	b.WriteString(ticketLines(req.Ticket, r.allPassed() && len(parts) == 1))
	// The production alert the request came from (alerts.go).
	b.WriteString(alertLines(req.Alert))
	// The failed check of a red default branch (branchred.go).
	b.WriteString(redLines(req))
	// The campaign the session is part of (campaign_run.go).
	b.WriteString(r.campaignLine())
	b.WriteString(r.changeSet(parts, i))
	b.WriteString(r.referenceLinks())
	fmt.Fprintf(&b, "Requested by %s via %s.%s\n\n%s", req.Actor.ID, req.Surface, r.sessionLinks(), footer(r.ses.ID))
	// Where each block of the change came from closes the part that can be
	// cut, in the room the rest leaves.
	tail := b.String()
	cuttable := head + r.provenanceSection(&parts[i], maxPRBody-len(head)-len(tail))
	if req.Kind == store.KindAlert || req.Kind == store.KindBranchRed {
		// The check's name and output, and what models wrote after
		// reading them, close no issue when this merges.
		cuttable, tail = defuseClosing(cuttable), defuseClosing(tail)
	}
	return fitBody(cuttable, tail)
}

// maxPRBody bounds a pull request's description, in bytes. GitHub refuses a
// description longer than 65,536 characters, the smallest limit of the
// forges kōjō supports (GitLab's is 1,048,576 characters; Forgejo and Gitea
// set none). A character is at least one byte, so the bound holds on all.
const maxPRBody = 65536

// shortened marks where fitBody cut a description.
const shortened = "\n\n*This description was shortened to fit the forge's limit.*\n\n"

// fitBody joins the two parts of a description and keeps the result within
// maxPRBody: it cuts the end of head (the summary, the critic's report, the
// risk), at a character boundary and closing a code block it cut open, and
// keeps tail whole.
func fitBody(head, tail string) string {
	if len(head)+len(tail) <= maxPRBody {
		return head + tail
	}
	n := maxPRBody - len(tail) - len(shortened) - len("\n```")
	if n < 0 {
		// tail is a few short lines; this only guards the bound.
		return cutAt(tail, maxPRBody)
	}
	cut := cutAt(head, n)
	if strings.Count(cut, "```")%2 == 1 {
		cut += "\n```"
	}
	return cut + shortened + tail
}

// cutAt cuts s to at most n bytes, at a character boundary.
func cutAt(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// changeSet is the section of a pull request's description that lists the
// other pull requests of a change across repositories. The ones opened
// before parts[i] are linked; the ones after it are named by their branch,
// and listPullRequests writes the description again with their links once
// they exist.
func (r *run) changeSet(parts []repoChange, i int) string {
	if len(parts) < 2 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "## Part of a change across %d repositories\n\nOne kōjō session changed these repositories together. Review and merge them together: kōjō does not merge a change that spans repositories.\n\n", len(parts))
	for j := range parts {
		c := &parts[j]
		fmt.Fprintf(&b, "- `%s`: ", c.repo(r))
		switch ref := r.prOf(c); {
		case j == i:
			b.WriteString("this pull request")
		case ref != nil:
			fmt.Fprintf(&b, "#%d — %s", ref.Number, ref.URL)
		default:
			fmt.Fprintf(&b, "branch `%s`, whose pull request is opened after this one", r.branchName())
		}
		b.WriteString("\n")
	}
	b.WriteString("\n")
	return b.String()
}
