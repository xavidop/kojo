package main

import (
	"context"
	"time"

	"github.com/xavidop/kojo/internal/store"
)

// seedDatadogAlert adds a session a Datadog Error Tracking monitor started:
// the repos object maps the Datadog service web-ssr in prod to
// github/acme/web (main.go), the alert's request carries the issue, and
// the session ended in a draft pull request whose description names it.
func seedDatadogAlert(ctx context.Context, st store.Store, repo string, revisions map[string]string) error {
	start := time.Now().Add(-26 * time.Minute)
	firstSeen := time.Now().Add(-5 * time.Hour).Truncate(time.Minute)
	const (
		issueID = "4f0b9d2e-8c1a-11f0-9a3e-da7ad0900002"
		monitor = "https://app.datadoghq.com/monitors/48213377"
		title   = "TypeError: Cannot read properties of undefined (reading 'currency')"
	)
	text := "datadog issue 4f0b9d2e in service web-ssr: " + monitor + "\n" +
		"Title: " + title + "\n" +
		"Culprit: formatPrice in src/lib/money.ts\n" +
		"Environment: prod\n" +
		"Release: web@5.8.2\n" +
		"Alert rule: monitor 48213377\n" +
		"First seen: " + firstSeen.UTC().Format(time.RFC3339) + ", last seen: " + time.Now().Add(-28*time.Minute).UTC().Format(time.RFC3339) + "\n\n" +
		"TypeError: Cannot read properties of undefined (reading 'currency')\n" +
		"Stack trace, the frame that raised first:\n" +
		"  src/lib/money.ts:14 in formatPrice (application code)\n" +
		"    export function formatPrice(price: Price, locale: string): string {\n" +
		"  >   return new Intl.NumberFormat(locale, { style: 'currency', currency: price.money.currency })\n" +
		"        .format(price.money.amount / 100)\n" +
		"  src/routes/product/[slug]/+page.server.ts:41 in load (application code)\n" +
		"  node_modules/@sveltejs/kit/src/runtime/server/page/load_data.js:212 in load_server_data"
	ses, err := st.Enqueue(ctx, store.Request{Surface: "datadog", Kind: store.KindAlert, Repo: repo,
		Title: "4f0b9d2e: " + title, Text: text, DedupeKey: "alert:datadog:" + issueID + ":1",
		Actor: store.Actor{ID: "alert:datadog:web-ssr", Name: "Datadog alert", Trusted: true},
		Alert: &store.AlertRef{Source: "datadog", IssueID: issueID, ShortID: "4f0b9d2e", URL: monitor,
			Project: "web-ssr", Environment: "prod", Title: title, FirstSeen: firstSeen,
			Delivery: "7412589630", Entry: "web-ssr/prod"}})
	if err != nil {
		return err
	}
	ses.Status, ses.StartedAt, ses.EndedAt = store.SessionSucceeded, start, start.Add(9*time.Minute)
	ses.Revisions = revisions
	ses.CostUSD, ses.TokensIn, ses.TokensOut = 1.74, 318000, 15000
	ses.Result = &store.SessionResult{Outcome: "draft_pr_opened", Passed: true,
		Summary: "Product pages of bundles crashed in `formatPrice`, which read `price.money` that bundle prices do not have: " +
			"they carry `parts`. `formatPrice` now sums a bundle's parts, and a test renders the price of a bundle.",
		Report: "✅ **reproduce-bug** — 1 attempt(s), 1 file(s) changed (+24 −0)\n" +
			"  - check `reproduction fails before the fix`: passed\n" +
			"✅ **fix-bug** — 1 attempt(s), 2 file(s) changed (+9 −1)\n" +
			"  - check `reproduction passes`: passed\n  - check `package tests pass`: passed",
		Risk:  &store.Risk{Score: 0.18, Level: "low", Reasons: []string{"34 changed lines"}},
		PRURL: "https://github.com/acme/web/pull/241", PRNumber: 241, Branch: "kojo/4f0b9d2e-bundle-price"}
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
		map[string]any{"text": "A production error in an application frame: reproduce it, then fix it.",
			"tool_calls": []map[string]any{{"name": "delegate", "input": map[string]string{"skill": "reproduce-bug",
				"task": "Reproduce Datadog issue 4f0b9d2e: formatPrice fails for a bundle's price."}}}}, 0, 0.07)
	rep := step("", store.StepSubagent, "reproduce-bug", map[string]any{"task": "Reproduce Datadog issue 4f0b9d2e.", "layer": "builtin", "tier": "strong"},
		map[string]any{"skill": "reproduce-bug", "passed": true, "attempts": 1, "summary": "Added a test that formats a bundle's price; it throws the TypeError."},
		30*time.Second, 0)
	step(rep, store.StepTool, "write_file", map[string]string{"path": "src/lib/money.test.ts", "purpose": "a bundle's price"},
		map[string]any{"path": "src/lib/money.test.ts", "bytes": 860}, 2*time.Minute, 0)
	step(rep, store.StepExec, "exec", map[string]string{"command": "npx vitest run src/lib/money.test.ts"},
		map[string]any{"exit_code": 1, "stdout": "FAIL src/lib/money.test.ts > formatPrice > formats a bundle\nTypeError: Cannot read properties of undefined (reading 'currency')"},
		3*time.Minute, 0)
	fix := step("", store.StepSubagent, "fix-bug", map[string]any{"task": "Fix Datadog issue 4f0b9d2e so that the bundle test passes.", "layer": "builtin", "tier": "strong"},
		map[string]any{"skill": "fix-bug", "passed": true, "attempts": 1, "summary": "formatPrice sums the parts of a bundle."},
		4*time.Minute, 0)
	step(fix, store.StepTool, "edit_file", map[string]string{"path": "src/lib/money.ts", "purpose": "sum a bundle's parts"},
		map[string]any{"path": "src/lib/money.ts", "replaced": 1}, 5*time.Minute, 0)
	step(fix, store.StepExec, "exec", map[string]string{"command": "npx vitest run src/lib/"},
		map[string]any{"exit_code": 0, "stdout": "Test Files  6 passed (6)\n     Tests  41 passed (41)"}, 7*time.Minute, 0)
	step("", store.StepMerge, "merge policy", map[string]any{"mode": "draft_only", "files": 3, "added": 33, "removed": 1},
		map[string]any{"decision": map[string]string{"action": "draft_pr", "reason": "draft pull requests only"}}, 8*time.Minute, 0)
	_ = st.AppendAudit(ctx, store.AuditEntry{Actor: "kojo", SessionID: ses.ID, Action: "session.start", Target: repo, At: start})
	return nil
}
