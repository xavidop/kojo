package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/chat"
)

// Approval statuses. An approval is decided once: by a click, or by kōjō
// when its deadline passes first.
const (
	approvalPending  = "pending"
	approvalApproved = "approved"
	approvalDenied   = "denied"
	approvalExpired  = "expired"
)

const (
	// sandboxMargin is how long before the session's sandbox expires the
	// question to open a pull request closes. The change is read from the
	// sandbox when it is published, and the worker that publishes it may
	// only get to the session a while after the deadline.
	sandboxMargin = 30 * time.Minute
	// minApprovalWait is the shortest time a question is left open. When
	// the sandbox leaves less than that, the change is published as a
	// draft without asking.
	minApprovalWait = 10 * time.Minute
)

// now is the engine's time for approval deadlines.
func (e *Engine) now() time.Time {
	if e.clock != nil {
		return e.clock()
	}
	return time.Now()
}

// sandboxExpiry is when the sandbox that holds the latest state of the
// workspace reaches the end of its lifetime (sandbox.ttl), or zero when the
// session has none.
func (r *run) sandboxExpiry() time.Time {
	if r.st.Current == "" {
		return time.Time{}
	}
	// A sandbox recorded without its creation time was created after the
	// session started: counting from the start is on the safe side.
	created := r.ses.StartedAt
	for _, ref := range r.st.Sandboxes {
		if ref.ID == r.st.Current && !ref.Created.IsZero() {
			created = ref.Created
		}
	}
	if created.IsZero() {
		return time.Time{}
	}
	return created.Add(r.e.SandboxTTL)
}

// approvalDeadline is when a question of the given kind, asked at asked,
// closes without an answer: after the merge policy's approval_timeout. The
// question to open a pull request, or to push a follow-up, also closes
// sandboxMargin before the sandbox expires, because the change is published
// from there, and so does a plan whose session kept its sandbox (plan.go);
// capped says the sandbox set the deadline.
func (r *run) approvalDeadline(kind string, asked time.Time) (deadline time.Time, capped bool) {
	timeout := r.snap.MergePolicy.ApprovalTimeout.D()
	if timeout <= 0 {
		timeout = config.DefaultApprovalTimeout
	}
	deadline = asked.Add(timeout)
	if kind != approvalOpenPR && kind != approvalPush && kind != approvalPlan {
		return deadline, false
	}
	if exp := r.sandboxExpiry(); !exp.IsZero() && exp.Add(-sandboxMargin).Before(deadline) {
		return exp.Add(-sandboxMargin), true
	}
	return deadline, false
}

// untilLine closes the text of a question: what happens without an answer,
// and when.
func untilLine(kind string, deadline time.Time) string {
	switch kind {
	case approvalMerge:
		return fmt.Sprintf("Without an answer by %s, it is not merged and stays open for review.", deadlineText(deadline))
	case approvalPush:
		return fmt.Sprintf("Without an answer by %s, it is pushed only if the pull request is still a draft.", deadlineText(deadline))
	case approvalPlan:
		return fmt.Sprintf("Without an answer by %s, nothing is changed and the session ends.", deadlineText(deadline))
	}
	return fmt.Sprintf("Without an answer by %s, it is opened as a draft pull request.", deadlineText(deadline))
}

// deadlineText writes a deadline for people in any time zone.
func deadlineText(t time.Time) string {
	return t.UTC().Format("15:04 UTC on Jan 2")
}

// closedAt is when an approval closes without an answer: its deadline, or
// for one asked before approvals had deadlines, when it expired.
func closedAt(a *store.Approval) time.Time {
	if a.Deadline.IsZero() {
		return a.DecidedAt
	}
	return a.Deadline
}

// waited is how long a question stayed open, for messages: "2h", "1h20m".
func waited(a *store.Approval) string {
	d := closedAt(a).Sub(a.CreatedAt)
	if d < time.Minute {
		return d.Round(time.Second).String()
	}
	s := strings.TrimSuffix(d.Round(time.Minute).String(), "0s")
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// expireApproval closes an approval nobody decided before its deadline, in
// kōjō's name. A decision that came first stands, and the approval is
// returned as it is now. Whoever closes it replaces the buttons of its
// message, so that happens once.
func (e *Engine) expireApproval(ctx context.Context, ap *store.Approval) (*store.Approval, error) {
	decided, err := e.Store.DecideApproval(ctx, ap.ID, approvalExpired, "kojo")
	if errors.Is(err, store.ErrConflict) {
		return e.Store.GetApproval(ctx, ap.ID)
	}
	if err != nil {
		return nil, err
	}
	d, _ := json.Marshal(map[string]any{"kind": ap.Kind, "deadline": ap.Deadline})
	if err := e.Store.AppendAudit(context.WithoutCancel(ctx), store.AuditEntry{Actor: "kojo", SessionID: ap.SessionID,
		Action: "approval.expire", Target: ap.ID, Detail: d}); err != nil {
		e.Log.Error("audit write failed", "action", "approval.expire", "err", err)
	}
	if th := decided.Thread; th != nil && decided.MessageID != "" {
		if ad, ok := e.Chats[th.Surface]; ok {
			ref := chat.MessageRef{Thread: chatThread(th), MessageID: decided.MessageID}
			if err := ad.ResolveApproval(ctx, ref, chatApproval(decided), "No answer by "+deadlineText(closedAt(decided))); err != nil {
				e.Log.Warn("resolve approval message", "err", err)
			}
		}
	}
	// The session is queued again (or is the one running this).
	e.Wake()
	return decided, nil
}

// answerLate tells someone who clicked after the question closed that the
// click changed nothing, and what happened instead.
func (e *Engine) answerLate(ctx context.Context, ad chat.Adapter, a chat.Action, ap *store.Approval, who string) {
	d, _ := json.Marshal(map[string]any{"kind": ap.Kind, "value": a.Value, "deadline": ap.Deadline})
	_ = e.Store.AppendAudit(ctx, store.AuditEntry{Actor: who, SessionID: ap.SessionID, Action: "approval.late", Target: ap.ID, Detail: d})
	if ad == nil {
		return
	}
	instead := "the change is published as a draft pull request instead"
	switch ap.Kind {
	case approvalMerge:
		instead = "the pull request stays open for review and is not merged"
	case approvalPush:
		instead = "the change was pushed only if the pull request was still a draft"
	case approvalPlan:
		instead = "the session ended without changing anything"
	}
	text := fmt.Sprintf("Too late, %s: this question closed at %s without an answer, and %s. The click changed nothing.",
		firstNonEmpty(a.UserName, who), deadlineText(closedAt(ap)), instead)
	if _, err := ad.Post(ctx, a.Message.Thread, chat.Outgoing{Text: text}); err != nil {
		e.Log.Warn("answer a late click", "err", err)
	}
}

// publishUnanswered publishes a change nobody approved in time the way
// draft_only would: a draft pull request in every repository that changed.
func (r *run) publishUnanswered(ctx context.Context, a *store.Approval, res *store.SessionResult) error {
	sb, err := r.currentSandbox(ctx)
	if err != nil || sb == nil {
		return permanent("the session's sandbox is gone, so its change cannot be published: %v", err)
	}
	parts, err := r.publishable(ctx, sb)
	if err != nil {
		return err
	}
	why := fmt.Sprintf("no one answered the question in chat within %s, so it is published as a draft", waited(a))
	if err := r.publish(ctx, parts, true, decision{actDraftPR, why}); err != nil {
		return err
	}
	res.Outcome = outcomeDraftPR
	return r.deliver(ctx, fmt.Sprintf("No one answered within %s, so the change was opened as a draft pull request.\n\n%s", waited(a), r.finalText(res)))
}
