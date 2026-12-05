package main

import (
	"context"
	"fmt"
	"path"
	"time"

	"github.com/xavidop/kojo/internal/store"
)

// seedWriteTests adds two write-tests sessions that auto.pr_opened started.
// In the first, the new tests pass and fail on the code from before the
// pull request, as they should. In the second, the pull request's merge
// base was not found, so that check is unverified and the pull request
// stays a draft.
func seedWriteTests(ctx context.Context, st store.Store, repo string, revisions map[string]string) error {
	const missing = "no merge base of the pull request and main within 200 commits"
	for _, d := range []struct {
		number     int
		title      string
		test       string
		run        string
		age        time.Duration
		unverified bool
	}{
		{436, "users: filter GET /users by role", "internal/users/filter_test.go", "TestFilterByRole", 5 * time.Hour, false},
		{439, "http: retry with jitter", "internal/httpx/retry_test.go", "TestRetryJitter", 90 * time.Minute, true},
	} {
		start := time.Now().Add(-d.age)
		ses, err := st.Enqueue(ctx, store.Request{Surface: "github", Kind: "pr_opened", Repo: repo, Number: d.number, IsPR: true,
			Title: d.title, Text: d.title, Skill: "write-tests", Actor: store.Actor{ID: "jlee", Trusted: true}})
		if err != nil {
			return err
		}
		pkg := "./" + path.Dir(d.test) + "/"
		newCmd := fmt.Sprintf("go test %s -run '%s'", pkg, d.run)
		seen := map[string]any{"name": "new tests see the change", "passed": true, "exit_code": 1, "seconds": 9, "on_base": true,
			"output": fmt.Sprintf("--- FAIL: %s (0.00s)\nFAIL", d.run)}
		third := "passed (on the code from before the pull request)"
		decision := map[string]string{"action": "draft_pr", "reason": "draft pull requests only"}
		var unverified []string
		if d.unverified {
			seen = map[string]any{"name": "new tests see the change", "unverified": true, "exit_code": -1, "on_base": true,
				"output": "unverified: " + missing}
			third = "unverified (on the code from before the pull request)"
			unverified = []string{`check "new tests see the change": unverified: ` + missing}
			decision = map[string]string{"action": "draft_pr", "reason": "a check of the goal critic could not be verified (" + unverified[0] + "), so the pull request stays a draft"}
		}
		ses.Status, ses.StartedAt, ses.EndedAt = store.SessionSucceeded, start, start.Add(9*time.Minute)
		ses.Revisions = revisions
		ses.CostUSD, ses.TokensIn, ses.TokensOut = 1.27, 228000, 11400
		ses.Result = &store.SessionResult{Outcome: "draft_pr_opened", Passed: true,
			Summary: fmt.Sprintf("Added %s for the lines pull request #%d changed. The new tests pass, and fail on the code from before the pull request.", d.test, d.number),
			Report:  fmt.Sprintf("✅ **write-tests** — 1 attempt(s), 1 file(s) changed (+46 −0)\n  - check `tests pass`: passed\n  - check `new tests pass`: passed\n  - check `new tests see the change`: %s", third),
			Risk:    &store.Risk{Score: 0.12, Level: "low", Reasons: []string{"46 changed lines, tests only"}},
			PRURL:   fmt.Sprintf("https://github.com/acme/api/pull/%d", d.number+10), PRNumber: d.number + 10,
			Branch: fmt.Sprintf("kojo/tests-for-%d", d.number)}
		if d.unverified {
			ses.Result.Summary = fmt.Sprintf("Added %s for the lines pull request #%d changed. The new tests pass; whether they fail without the change could not be checked, so the pull request is a draft.", d.test, d.number)
		}
		if err := st.UpdateSession(ctx, ses); err != nil {
			return err
		}
		step := func(parent string, kind store.StepKind, name string, in, out any, offset time.Duration, cost float64) string {
			s := &store.Step{SessionID: ses.ID, ParentID: parent, Kind: kind, Name: name, Status: "ok", Input: raw(in), Output: raw(out),
				StartedAt: start.Add(offset), EndedAt: start.Add(offset + 15*time.Second), CostUSD: cost}
			if cost > 0 {
				s.Model, s.TokensIn, s.TokensOut = "anthropic/claude-opus-5-5", int64(cost*150000), int64(cost*8000)
			}
			_ = st.AppendStep(ctx, s)
			return s.ID
		}
		sub := step("", store.StepSubagent, "write-tests", map[string]any{"task": fmt.Sprintf("Write tests for pull request #%d: %s", d.number, d.title), "layer": "builtin", "tier": "strong"},
			map[string]any{"skill": "write-tests", "passed": true, "attempts": 1, "summary": ses.Result.Summary}, 0, 0)
		base := map[string]any{"merge_base": "4c1d9e0b7a6f53e2d8c9b1a0f4e3d2c1b0a9f8e7"}
		if d.unverified {
			base = map[string]any{"missing": missing}
		}
		step(sub, store.StepExec, "find where the pull request starts", map[string]any{"number": d.number}, base, 20*time.Second, 0)
		step(sub, store.StepModel, "subagent:write-tests", map[string]any{"tier": "strong", "messages": 1},
			map[string]any{"text": "", "tool_calls": []map[string]any{{"name": "get_pr_diff", "input": map[string]int{"number": d.number}}}}, 40*time.Second, 0.21)
		step(sub, store.StepTool, "get_pr_diff", map[string]int{"number": d.number}, map[string]any{"files": 2, "bytes": 3812}, 55*time.Second, 0)
		step(sub, store.StepModel, "subagent:write-tests", map[string]any{"tier": "strong", "messages": 3},
			map[string]any{"text": "The change adds a branch the existing tests never reach.", "tool_calls": []map[string]any{{"name": "write_file", "input": map[string]string{"path": d.test}}}}, 2*time.Minute, 0.48)
		step(sub, store.StepTool, "write_file", map[string]string{"path": d.test, "purpose": "tests of the lines the pull request changed"}, map[string]any{"path": d.test, "bytes": 1840}, 150*time.Second, 0)
		step(sub, store.StepExec, "exec", map[string]string{"command": newCmd}, map[string]any{"exit_code": 0, "stdout": "ok", "stderr": "", "seconds": 8}, 3*time.Minute, 0)
		step(sub, store.StepTool, "set_output", map[string]string{"name": "TEST_CMD", "value": "go test " + pkg}, map[string]any{"ok": true}, 200*time.Second, 0)
		step(sub, store.StepTool, "set_output", map[string]string{"name": "NEW_TESTS_CMD", "value": newCmd}, map[string]any{"ok": true}, 205*time.Second, 0)
		crit := step(sub, store.StepCritic, "goal critic", map[string]any{"skill": "write-tests", "checks": 3, "judge": true},
			map[string]any{"passed": true, "unverified": unverified, "checks": []map[string]any{
				{"name": "tests pass", "passed": true, "exit_code": 0, "seconds": 14},
				{"name": "new tests pass", "passed": true, "exit_code": 0, "seconds": 8},
				seen,
			}}, 4*time.Minute, 0.06)
		step(crit, store.StepExec, "check: tests pass", map[string]any{"command": "go test " + pkg},
			map[string]any{"name": "tests pass", "passed": true, "exit_code": 0, "seconds": 14, "output": "ok"}, 250*time.Second, 0)
		step(crit, store.StepExec, "check: new tests pass", map[string]any{"command": newCmd},
			map[string]any{"name": "new tests pass", "passed": true, "exit_code": 0, "seconds": 8, "output": "ok"}, 270*time.Second, 0)
		if !d.unverified {
			step(crit, store.StepExec, "check: new tests see the change", map[string]any{"command": newCmd, "expect_failure": true, "on_base": true, "swapped": 1},
				seen, 290*time.Second, 0)
		}
		step("", store.StepMerge, "merge policy", map[string]any{"mode": "draft_only", "files": 1, "added": 46, "removed": 0},
			map[string]any{"decision": decision}, 8*time.Minute, 0)
		_ = st.AppendAudit(ctx, store.AuditEntry{Actor: "kojo", SessionID: ses.ID, Action: "session.start", Target: repo, At: start})
	}
	return nil
}
