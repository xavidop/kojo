package main

import (
	"context"
	"strconv"
	"time"

	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
)

// seedFollowUps gives the pull request a demo session opened two follow-up
// rounds: one a reviewer asked for with a mention, one a failed check
// started. Each pushed a commit to the pull request's branch.
func seedFollowUps(ctx context.Context, st store.Store, opener *store.Session, start time.Time) error {
	res := opener.Result
	if err := st.RecordPullRequest(ctx, store.PullRequest{Repo: opener.Repo, Number: res.PRNumber, SessionID: opener.ID, Skill: "fix-bug",
		Skills: []string{"reproduce-bug", "fix-bug"}, Branch: res.Branch, URL: res.PRURL, State: store.PROpen, HumanEdited: true,
		OpenedAt: start.Add(5 * time.Minute)}); err != nil {
		return err
	}
	mem, _ := st.(*memory.Store)
	defer func() {
		if mem != nil {
			mem.SetClock(time.Now)
		}
	}()
	thread := opener.Request.Thread
	for i, r := range []struct {
		after   time.Duration
		trigger string
		actor   string
		text    string
		check   *store.CheckRef
		commit  string
		summary string
		risk    *store.Risk
	}{
		{3 * time.Hour, store.FollowUpMention, "bo", "@kojo the new test only covers page size 10: cover a page size that divides the total too",
			nil, "8d0c1f4e2a9b7c3d5e6f1a2b3c4d5e6f7a8b9c0d",
			"Added a case for a page size that divides the total exactly; the last page is no longer empty there.",
			&store.Risk{Score: 0.28, Level: "low", Reasons: []string{"38 changed lines"}}},
		{5 * time.Hour, store.FollowUpCheckFailed, "ana", "Check failed: lint\n\ninternal/users/list.go:57:2: ineffectual assignment to last (ineffassign)",
			&store.CheckRef{Name: "lint", SHA: "8d0c1f4e2a9b7c3d5e6f1a2b3c4d5e6f7a8b9c0d", URL: "https://github.com/acme/api/actions/runs/9112"},
			"3e71a0c9d4b25f8e6a1c7d0b9f2e4a6c8d1b3f50",
			"Removed the assignment lint flagged; the value was recomputed two lines later.",
			&store.Risk{Score: 0.28, Level: "low", Reasons: []string{"37 changed lines"}}},
	} {
		at := start.Add(r.after)
		if mem != nil {
			mem.SetClock(func() time.Time { return at })
		}
		kind := store.KindMention
		if r.trigger == store.FollowUpCheckFailed {
			kind = store.KindCheckFailed
		}
		ses, err := st.Enqueue(ctx, store.Request{Surface: "github", Kind: kind, Repo: opener.Repo, Number: res.PRNumber, IsPR: true,
			Title: opener.Request.Title, Text: r.text, Actor: store.Actor{ID: r.actor, Trusted: true},
			FollowUp: &store.FollowUp{Session: opener.ID, Branch: res.Branch, Trigger: r.trigger, Check: r.check, Thread: thread}})
		if err != nil {
			return err
		}
		ses.Status, ses.StartedAt, ses.EndedAt = store.SessionSucceeded, at, at.Add(6*time.Minute)
		ses.CostUSD, ses.TokensIn, ses.TokensOut = 0.62, 104000, 5200
		ses.Revisions = opener.Revisions
		ses.Result = &store.SessionResult{Outcome: "pushed", Passed: true, Summary: r.summary, Round: i + 1, Commit: r.commit,
			PRNumber: res.PRNumber, PRURL: res.PRURL, Branch: res.Branch, Risk: r.risk,
			Report: "✅ **fix-bug** — 1 attempt(s), 1 file(s) changed (+6 −1)\n  - check `package tests pass`: passed"}
		if err := st.UpdateSession(ctx, ses); err != nil {
			return err
		}
		add := func(kind store.StepKind, name string, in, out any, offset time.Duration, cost float64) {
			s := &store.Step{SessionID: ses.ID, Kind: kind, Name: name, Status: "ok", Input: raw(in), Output: raw(out),
				StartedAt: at.Add(offset), EndedAt: at.Add(offset + 15*time.Second), CostUSD: cost}
			if cost > 0 {
				s.Model, s.TokensIn, s.TokensOut = "anthropic/claude-opus-5-5", int64(cost*150000), int64(cost*8000)
			}
			_ = st.AppendStep(ctx, s)
		}
		add(store.StepOrchestrator, "orchestrator", map[string]any{"tier": "strong", "messages": 1},
			map[string]any{"text": "A follow-up on #" + itoa(res.PRNumber) + ".", "tool_calls": []map[string]any{{"name": "delegate", "input": map[string]string{"skill": "fix-bug"}}}}, 0, 0.09)
		add(store.StepSubagent, "fix-bug", map[string]any{"task": "Continue pull request #" + itoa(res.PRNumber) + ": " + r.text, "layer": "builtin", "tier": "strong"},
			map[string]any{"skill": "fix-bug", "passed": true, "attempts": 1, "summary": r.summary}, 20*time.Second, 0)
		if r.trigger == store.FollowUpCheckFailed {
			add(store.StepTool, "get_check_runs", map[string]any{"failed_only": true},
				map[string]any{"sha": r.check.SHA, "checks": []map[string]any{{"name": "lint", "state": "failure", "output": "internal/users/list.go:57:2: ineffectual assignment to last (ineffassign)"}}}, 40*time.Second, 0)
		} else {
			add(store.StepTool, "get_review_comments", map[string]any{},
				map[string]any{"number": res.PRNumber, "comments": []map[string]any{{"author": "bo", "path": "internal/users/list_test.go", "line": 88,
					"body": "This only covers a page size of 10."}}}, 40*time.Second, 0)
		}
		add(store.StepMerge, "merge policy", map[string]any{"mode": "draft_only", "follow_up": i + 1, "files": 2, "added": 31, "removed": 4, "whole_pull_request": true},
			map[string]any{"decision": map[string]string{"action": "draft_pr", "reason": "draft pull requests only"}, "risk": r.risk}, 5*time.Minute, 0)
		add(store.StepSurface, "push to pull request", map[string]any{"number": res.PRNumber, "branch": res.Branch, "files": 1},
			map[string]any{"commit": r.commit}, 5*time.Minute+20*time.Second, 0)
		_ = st.AppendAudit(ctx, store.AuditEntry{Actor: "kojo", SessionID: ses.ID, Action: "pr.push", Target: opener.Repo + "#" + itoa(res.PRNumber), At: at.Add(5 * time.Minute),
			Detail: raw(map[string]any{"branch": res.Branch, "commit": r.commit, "round": i + 1})})
	}
	return nil
}

func itoa(n int) string { return strconv.Itoa(n) }
