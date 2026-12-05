package main

import (
	"context"
	"time"

	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
)

// seedRedCI seeds what fixes red CI beyond kōjō's own pull requests: two
// sessions a failed check on the head of github/acme/web's default branch
// started (one opened a draft fix, one found the branch green again), and
// a follow-up round its author asked for on a person's pull request in
// github/acme/api, pushed to that pull request's own branch.
func seedRedCI(ctx context.Context, st store.Store, revisions map[string]string) error {
	mem, _ := st.(*memory.Store)
	defer func() {
		if mem != nil {
			mem.SetClock(time.Now)
		}
	}()
	at := func(t time.Time) {
		if mem != nil {
			mem.SetClock(func() time.Time { return t })
		}
	}
	if err := seedRedFix(ctx, st, revisions, at); err != nil {
		return err
	}
	if err := seedRedGreen(ctx, st, revisions, at); err != nil {
		return err
	}
	return seedForeignRound(ctx, st, revisions, at)
}

const redRepo = "github/acme/web"

func seedRedFix(ctx context.Context, st store.Store, revisions map[string]string, at func(time.Time)) error {
	start := time.Now().Add(-95 * time.Minute)
	at(start)
	const sha = "5b2e9c0d7a41f3e86c1d0b9a2f4e7c3d8a6b1e05"
	check := &store.CheckRef{Name: "unit", SHA: sha, URL: "https://github.com/acme/web/actions/runs/9214/job/25120"}
	text := "Check failed: unit\n" + check.URL + "\n\n" +
		"FAIL src/format/price.test.ts\n" +
		"  ● formatPrice › rounds half-cent amounts up\n\n" +
		"    expect(received).toBe(expected) // Object.is equality\n\n" +
		"    Expected: \"€10.01\"\n" +
		"    Received: \"€10.00\"\n\n" +
		"      14 |   it('rounds half-cent amounts up', () => {\n" +
		"    > 15 |     expect(formatPrice(10.005, 'EUR')).toBe('€10.01');\n" +
		"         |                                        ^\n\n" +
		"Tests:       1 failed, 212 passed, 213 total"
	ses, err := st.Enqueue(ctx, store.Request{Surface: "github", Kind: store.KindBranchRed, Repo: redRepo, Ref: "main", SHA: sha,
		Title: "Fix failing checks on main", Text: text, Check: check, DedupeKey: "branch_red:" + redRepo + "@" + sha,
		Actor: store.Actor{ID: "ci:main", Trusted: true}})
	if err != nil {
		return err
	}
	ses.Status, ses.StartedAt, ses.EndedAt = store.SessionSucceeded, start, start.Add(9*time.Minute)
	ses.Revisions = revisions
	ses.CostUSD, ses.TokensIn, ses.TokensOut = 1.27, 231000, 11800
	ses.Result = &store.SessionResult{Outcome: "draft_pr_opened", Passed: true,
		Summary: "`formatPrice` rounded the float amount, and 10.005 is stored as 10.00499…, so half-cent amounts rounded down. " +
			"It now rounds the amount in cents with `Math.round(amount * 100 + Number.EPSILON)`, which the failing test and the other 212 pass with.",
		Report: "✅ **fix-bug** — 1 attempt(s), 1 file(s) changed (+2 −1)\n" +
			"  - check `package tests pass`: passed",
		Risk:  &store.Risk{Score: 0.12, Level: "low", Reasons: []string{"3 changed lines"}},
		PRURL: "https://github.com/acme/web/pull/233", PRNumber: 233, Branch: "kojo/fix-main-unit-5b2e9c0"}
	if err := st.UpdateSession(ctx, ses); err != nil {
		return err
	}
	step := func(parent string, kind store.StepKind, name string, in, out any, offset time.Duration, cost float64) string {
		s := &store.Step{SessionID: ses.ID, ParentID: parent, Kind: kind, Name: name, Status: "ok", Input: raw(in), Output: raw(out),
			StartedAt: start.Add(offset), EndedAt: start.Add(offset + 20*time.Second), CostUSD: cost}
		if cost > 0 {
			s.Model, s.TokensIn, s.TokensOut = "anthropic/claude-opus-5-5", int64(cost*150000), int64(cost*8000)
		}
		_ = st.AppendStep(ctx, s)
		return s.ID
	}
	step("", store.StepOrchestrator, "orchestrator", map[string]any{"tier": "strong", "messages": 1},
		map[string]any{"text": "A unit test fails on main: fix the rounding it reports.",
			"tool_calls": []map[string]any{{"name": "delegate", "input": map[string]string{"skill": "fix-bug",
				"task": "The unit check fails on main at 5b2e9c0: formatPrice(10.005, 'EUR') gives €10.00, the test expects €10.01."}}}}, 0, 0.08)
	fix := step("", store.StepSubagent, "fix-bug", map[string]any{"task": "Make the failing unit check on main pass.", "layer": "builtin", "tier": "strong"},
		map[string]any{"skill": "fix-bug", "passed": true, "attempts": 1, "summary": "formatPrice rounds the amount in cents."},
		30*time.Second, 0)
	step(fix, store.StepTool, "edit_file", map[string]string{"path": "src/format/price.ts", "purpose": "round the amount in cents"},
		map[string]any{"path": "src/format/price.ts", "replaced": 1}, 3*time.Minute, 0)
	step(fix, store.StepExec, "exec", map[string]string{"command": "npm test"},
		map[string]any{"exit_code": 0, "stdout": "Tests:       213 passed, 213 total"}, 5*time.Minute, 0)
	step("", store.StepMerge, "merge policy", map[string]any{"mode": "auto_merge", "files": 1, "added": 2, "removed": 1},
		map[string]any{"decision": map[string]string{"action": "draft_pr",
			"reason": "a failed check on the default branch started the session, so its pull request stays a draft for a person to review"},
			"risk": ses.Result.Risk}, 8*time.Minute, 0)
	step("", store.StepSurface, "open pull request", map[string]any{"branch": ses.Result.Branch, "draft": true},
		map[string]any{"number": 233, "url": ses.Result.PRURL}, 8*time.Minute+30*time.Second, 0)
	_ = st.AppendAudit(ctx, store.AuditEntry{Actor: "kojo", SessionID: ses.ID, Action: "red.start", Target: redRepo, At: start,
		Detail: raw(map[string]any{"head": sha, "green": false, "red_commit": sha})})
	return st.RecordPullRequest(ctx, store.PullRequest{Repo: redRepo, Number: 233, SessionID: ses.ID, Skill: "fix-bug", Skills: []string{"fix-bug"},
		Branch: ses.Result.Branch, URL: ses.Result.PRURL, State: store.PROpen, OpenedAt: start.Add(8 * time.Minute)})
}

// A check failed on an earlier head of main, and by the time the session
// started a newer commit had made every check pass.
func seedRedGreen(ctx context.Context, st store.Store, revisions map[string]string, at func(time.Time)) error {
	start := time.Now().Add(-29 * time.Hour)
	at(start)
	const sha, head = "c41d7e2a9b0f5c3e8d6a1b4f7e2c9d0a3b5e8f16", "e07b3c9d1a5f8e2c4b6d0a9f3e7c1b5d8a2f4e60"
	check := &store.CheckRef{Name: "e2e", SHA: sha, URL: "https://github.com/acme/web/actions/runs/9188/job/25004"}
	ses, err := st.Enqueue(ctx, store.Request{Surface: "github", Kind: store.KindBranchRed, Repo: redRepo, Ref: "main", SHA: sha,
		Title: "Fix failing checks on main", Text: "Check failed: e2e\n" + check.URL + "\n\nTimed out waiting for http://localhost:3000 after 120000ms",
		Check: check, DedupeKey: "branch_red:" + redRepo + "@" + sha, Actor: store.Actor{ID: "ci:main", Trusted: true}})
	if err != nil {
		return err
	}
	ses.Status, ses.StartedAt, ses.EndedAt = store.SessionSucceeded, start, start.Add(40*time.Second)
	ses.Revisions = revisions
	ses.Result = &store.SessionResult{Outcome: "already_green", Passed: true,
		Summary: "No check of main at e07b3c9d1a5f fails any more: nothing to fix."}
	if err := st.UpdateSession(ctx, ses); err != nil {
		return err
	}
	return st.AppendAudit(ctx, store.AuditEntry{Actor: "kojo", SessionID: ses.ID, Action: "red.start", Target: redRepo, At: start,
		Detail: raw(map[string]any{"head": head, "green": true, "red_commit": sha})})
}

// Carla asked for a fix on her own pull request, so the round was
// committed to her branch: kōjō did not open the pull request and leaves
// its title, description and draft state to her.
func seedForeignRound(ctx context.Context, st store.Store, revisions map[string]string, at func(time.Time)) error {
	const repo, number, branch = "github/acme/api", 427, "carla/csv-export-quoting"
	const url = "https://github.com/acme/api/pull/427"
	const commit = "9a0c2e4f6b8d1a3c5e7f9b0d2a4c6e8f1b3d5a70"
	start := time.Now().Add(-70 * time.Minute)
	at(start)
	ses, err := st.Enqueue(ctx, store.Request{Surface: "github", Kind: store.KindMention, Repo: repo, Number: number, IsPR: true,
		Title: "Export users as CSV with quoted fields", Text: "@kojo the export test fails when a name has a comma in it, fix it on this branch",
		Actor:    store.Actor{ID: "carla", Trusted: true},
		FollowUp: &store.FollowUp{Branch: branch, Trigger: store.FollowUpMention, Foreign: true}})
	if err != nil {
		return err
	}
	ses.Status, ses.StartedAt, ses.EndedAt = store.SessionSucceeded, start, start.Add(7*time.Minute)
	ses.Revisions = revisions
	ses.CostUSD, ses.TokensIn, ses.TokensOut = 0.94, 168000, 7400
	risk := &store.Risk{Score: 0.24, Level: "low", Reasons: []string{"61 changed lines in the whole pull request"}}
	ses.Result = &store.SessionResult{Outcome: "pushed", Passed: true, Round: 1, Commit: commit,
		Summary: "Fields are now written with `encoding/csv`, which quotes a name that has a comma or a quote in it; the export test passes.",
		Report:  "✅ **fix-bug** — 1 attempt(s), 1 file(s) changed (+9 −14)\n  - check `package tests pass`: passed",
		Risk:    risk, PRNumber: number, PRURL: url, Branch: branch}
	if err := st.UpdateSession(ctx, ses); err != nil {
		return err
	}
	add := func(kind store.StepKind, name string, in, out any, offset time.Duration, cost float64) {
		s := &store.Step{SessionID: ses.ID, Kind: kind, Name: name, Status: "ok", Input: raw(in), Output: raw(out),
			StartedAt: start.Add(offset), EndedAt: start.Add(offset + 15*time.Second), CostUSD: cost}
		if cost > 0 {
			s.Model, s.TokensIn, s.TokensOut = "anthropic/claude-opus-5-5", int64(cost*150000), int64(cost*8000)
		}
		_ = st.AppendStep(ctx, s)
	}
	add(store.StepOrchestrator, "orchestrator", map[string]any{"tier": "strong", "messages": 1},
		map[string]any{"text": "A fix on the author's own pull request.", "tool_calls": []map[string]any{{"name": "delegate", "input": map[string]string{"skill": "fix-bug"}}}}, 0, 0.07)
	add(store.StepSubagent, "fix-bug", map[string]any{"task": "Make the CSV export test pass on pull request #427.", "layer": "builtin", "tier": "strong"},
		map[string]any{"skill": "fix-bug", "passed": true, "attempts": 1, "summary": "The export writes through encoding/csv."}, 20*time.Second, 0)
	add(store.StepMerge, "merge policy", map[string]any{"mode": "draft_only", "follow_up": 1, "foreign": true, "files": 2, "added": 47, "removed": 14, "whole_pull_request": true},
		map[string]any{"decision": map[string]string{"action": "none", "reason": "kōjō never merges or marks ready a person's pull request"}, "risk": risk}, 6*time.Minute, 0)
	add(store.StepSurface, "push to pull request", map[string]any{"number": number, "branch": branch, "files": 1},
		map[string]any{"commit": commit}, 6*time.Minute+20*time.Second, 0)
	for _, a := range []store.AuditEntry{
		{Actor: "carla", Action: "follow_up.route", Target: "github/acme/api#427", At: start.Add(-5 * time.Second),
			Detail: raw(map[string]any{"number": number, "branch": branch, "asked_by": "carla"})},
		{Actor: "kojo", SessionID: ses.ID, Action: "follow_up.start", Target: "github/acme/api#427", At: start,
			Detail: raw(map[string]any{"trigger": "mention", "round": 1, "max": 3, "foreign": true, "head": "41f7a2c9e0b3d5f8a1c6e9b2d4f7a0c3e5b8d1f2"})},
		{Actor: "kojo", SessionID: ses.ID, Action: "pr.push", Target: "github/acme/api#427", At: start.Add(6 * time.Minute),
			Detail: raw(map[string]any{"branch": branch, "commit": commit, "round": 1})},
	} {
		_ = st.AppendAudit(ctx, a)
	}
	return nil
}
