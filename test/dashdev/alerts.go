package main

import (
	"context"
	"time"

	"github.com/xavidop/kojo/internal/store"
)

// seedAlert adds a session a Sentry alert started: the repos object maps
// the Sentry project api to github/acme/api (main.go), the alert's request
// carries the Sentry issue, and the session ended in a draft pull request
// whose description names the issue.
func seedAlert(ctx context.Context, st store.Store, repo string, revisions map[string]string) error {
	start := time.Now().Add(-47 * time.Minute)
	firstSeen := time.Now().Add(-3 * 24 * time.Hour).Truncate(time.Hour)
	const title = "runtime error: invalid memory address or nil pointer dereference"
	text := "sentry issue API-3F in project api: https://acme.sentry.io/issues/5123964221/\n" +
		"Title: " + title + "\n" +
		"Culprit: internal/billing.(*Invoice).Total\n" +
		"Level: fatal\n" +
		"Environment: production\n" +
		"Release: api@2.14.0\n" +
		"Transaction: GET /invoices/{id}\n" +
		"Alert rule: New errors in production\n" +
		"Events: 214, users: 38\n\n" +
		"runtime.Error: " + title + "\n" +
		"Stack trace, the frame that raised first:\n" +
		"  internal/billing/invoice.go:58 in (*Invoice).Total (application code)\n" +
		"    func (i *Invoice) Total() Money {\n" +
		"  >     rate := i.Customer.Plan.TaxRate\n" +
		"        return i.Subtotal().Add(i.Subtotal().Mul(rate))\n" +
		"  internal/http/invoices.go:91 in getInvoice (application code)\n" +
		"  net/http/server.go:2294 in HandlerFunc.ServeHTTP"
	ses, err := st.Enqueue(ctx, store.Request{Surface: "sentry", Kind: store.KindAlert, Repo: repo,
		Title: "API-3F: " + title, Text: text, DedupeKey: "alert:sentry:5123964221:1",
		Actor:  store.Actor{ID: "alert:sentry:api", Name: "Sentry alert", Trusted: true},
		Thread: &store.ThreadRef{Surface: "slack", Channel: "C0ENG"},
		Alert: &store.AlertRef{Source: "sentry", IssueID: "5123964221", ShortID: "API-3F", URL: "https://acme.sentry.io/issues/5123964221/",
			Project: "api", Environment: "production", Title: title, Count: 214, FirstSeen: firstSeen,
			Delivery: "6f1c2a9e-4b7d-4e15-9f0a-2c8d5b3e7a41"}})
	if err != nil {
		return err
	}
	ses.Status, ses.StartedAt, ses.EndedAt = store.SessionSucceeded, start, start.Add(11*time.Minute)
	ses.Revisions = revisions
	ses.CostUSD, ses.TokensIn, ses.TokensOut = 2.36, 412000, 21000
	ses.Result = &store.SessionResult{Outcome: "draft_pr_opened", Passed: true,
		Summary: "Invoices of customers without a plan panicked in `Total`, which read the tax rate through a nil `Plan`. " +
			"A customer with no plan now pays the default tax rate, as `billing.DefaultPlan` already says for new customers, " +
			"and a regression test builds an invoice for such a customer.",
		Report: "✅ **reproduce-bug** — 1 attempt(s), 1 file(s) changed (+31 −0)\n" +
			"  - check `reproduction fails before the fix`: passed\n" +
			"✅ **fix-bug** — 1 attempt(s), 2 file(s) changed (+12 −2)\n" +
			"  - check `reproduction passes`: passed\n  - check `package tests pass`: passed",
		Risk:  &store.Risk{Score: 0.22, Level: "low", Reasons: []string{"45 changed lines"}},
		PRURL: "https://github.com/acme/api/pull/431", PRNumber: 431, Branch: "kojo/api-3f-invoice-without-plan",
		URL: "https://acme.slack.com/archives/C0ENG/p1764930000000100"}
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
		map[string]any{"text": "A production error with an application frame: reproduce it, then fix it.",
			"tool_calls": []map[string]any{{"name": "delegate", "input": map[string]string{"skill": "reproduce-bug",
				"task": "Reproduce Sentry issue API-3F: Total panics for an invoice whose customer has no plan."}}}}, 0, 0.09)
	rep := step("", store.StepSubagent, "reproduce-bug", map[string]any{"task": "Reproduce Sentry issue API-3F.", "layer": "builtin", "tier": "strong"},
		map[string]any{"skill": "reproduce-bug", "passed": true, "attempts": 1, "summary": "Added TestTotalWithoutPlan; it panics with a nil pointer dereference."},
		30*time.Second, 0)
	step(rep, store.StepTool, "write_file", map[string]string{"path": "internal/billing/invoice_test.go", "purpose": "an invoice for a customer without a plan"},
		map[string]any{"path": "internal/billing/invoice_test.go", "bytes": 1180}, 2*time.Minute, 0)
	step(rep, store.StepExec, "exec", map[string]string{"command": "go test ./internal/billing/ -run TestTotalWithoutPlan"},
		map[string]any{"exit_code": 2, "stdout": "--- FAIL: TestTotalWithoutPlan (0.00s)\npanic: runtime error: invalid memory address or nil pointer dereference"},
		3*time.Minute, 0)
	fix := step("", store.StepSubagent, "fix-bug", map[string]any{"task": "Fix Sentry issue API-3F so that TestTotalWithoutPlan passes.", "layer": "builtin", "tier": "strong"},
		map[string]any{"skill": "fix-bug", "passed": true, "attempts": 1, "summary": "Total uses the default plan when the customer has none."},
		5*time.Minute, 0)
	step(fix, store.StepTool, "edit_file", map[string]string{"path": "internal/billing/invoice.go", "purpose": "fall back to the default plan's tax rate"},
		map[string]any{"path": "internal/billing/invoice.go", "replaced": 1}, 6*time.Minute, 0)
	step(fix, store.StepExec, "exec", map[string]string{"command": "go test ./internal/billing/"},
		map[string]any{"exit_code": 0, "stdout": "ok  \texample.com/acme/api/internal/billing\t0.231s"}, 8*time.Minute, 0)
	step("", store.StepMerge, "merge policy", map[string]any{"mode": "draft_only", "files": 3, "added": 43, "removed": 2},
		map[string]any{"decision": map[string]string{"action": "draft_pr", "reason": "draft pull requests only"}}, 10*time.Minute, 0)
	step("", store.StepSurface, "post", map[string]any{"surface": "slack", "channel": "C0ENG"}, map[string]any{"url": ses.Result.URL}, 11*time.Minute, 0)
	_ = st.AppendAudit(ctx, store.AuditEntry{Actor: "kojo", SessionID: ses.ID, Action: "session.start", Target: repo, At: start})
	return nil
}
