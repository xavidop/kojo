package main

import (
	"context"
	"fmt"
	"time"

	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/store"
)

// demoHistory stands in for the eval runner: the demo stack has no forge
// and no sandbox, so it cannot mine or run anything. Confirming a validated
// run marks it running, so the screen's flow can be followed.
type demoHistory struct{ st store.Store }

func (d demoHistory) StartHistory(context.Context, string, store.HistoryRun, string) (string, error) {
	return "", fmt.Errorf("%w: the demo stack has no forge to mine: see the seeded runs", core.ErrRejected)
}

func (d demoHistory) ConfirmHistory(ctx context.Context, id string, maxCostUSD float64, author string) (*store.EvalRun, error) {
	run, err := d.st.GetEvalRun(ctx, id)
	if err != nil {
		return nil, err
	}
	if run.History == nil || run.Status != store.EvalValidated {
		return nil, fmt.Errorf("%w: only a validated history eval can be confirmed", core.ErrRejected)
	}
	run.Status, run.History.ConfirmedBy, run.History.ConfirmedAt = store.EvalRunning, author, time.Now().UTC()
	return run, d.st.PutEvalRun(ctx, run)
}

// seedHistory adds two evals from a repository's history: one that ran,
// and one waiting for its confirmation.
func seedHistory(ctx context.Context, st store.Store) error {
	type demoCase struct {
		issue, pr int
		title     string
		state     string
		reason    string
		critic    *bool
		sim, cost float64
		minutes   float64
	}
	yes, no := true, false
	repo := "github/acme/api"
	since := time.Now().AddDate(0, 0, -90).UTC().Truncate(24 * time.Hour)
	started := time.Now().Add(-5 * time.Hour)
	run := &store.EvalRun{Skill: "fix-bug", Status: store.EvalDone, Author: "ana@acme.test", Models: "strong=anthropic/claude-opus-5-5",
		Started: started, Ended: started.Add(48 * time.Minute),
		History: &store.HistoryRun{Repo: repo, TestCmd: "go test $(dirname $KOJO_HIDDEN_TESTS | sort -u | sed 's|^|./|')",
			Limit: 10, Since: since, Scanned: 14,
			Skipped: []store.HistorySkip{
				{PR: 404, Title: "Bump pgx to v5.13", Reason: "its description closes no issue"},
				{PR: 397, Title: "Fix login redirect and session TTL", Reason: "its description closes 2 issues"},
				{PR: 390, Title: "Fix typo in README", Reason: "it changes no test file"},
				{PR: 386, Title: "Deflake TestExport", Reason: "it changes only tests"},
				{PR: 371, Title: "Handle empty CSV export", Reason: "issue #366 is already a case, from a later fix"},
			},
			Estimate:    &store.HistoryEstimate{Cases: 4, PerSessionUSD: 5, MaxCostUSD: 20, DailyCapUSD: 150, SpentTodayUSD: 11.4},
			ConfirmedBy: "ana@acme.test", ConfirmedAt: started.Add(6 * time.Minute)}}
	cases := []demoCase{
		{412, 419, "Pagination returns duplicates on the last page", store.CasePass, "", &yes, 0.71, 1.84, 9},
		{398, 403, "Token refresh races with logout", store.CaseFail, "the fix's tests fail on the result (exit 1)", &yes, 0.22, 2.61, 14},
		{377, 381, "CSV export drops the header row", store.CasePass, "", &yes, 0.88, 1.12, 6},
		{366, 375, "Empty filter returns every user", store.CaseFail, "the fix's tests fail on the result (exit 1)", &no, 0.35, 3.05, 17},
		{361, 364, "Time zone shifts due dates by a day", store.CaseInvalid, "the fix's tests pass without the fix", nil, -1, 0, 0},
		{352, 356, "Rate limiter ignores the burst setting", store.CaseInvalid, "the fix's tests do not pass with the whole fix (exit 2)", nil, -1, 0, 0},
	}
	passed, ran := 0, 0
	for _, c := range cases {
		hc := &store.HistoryCase{State: c.state, Reason: c.reason, Issue: c.issue, IssueTitle: c.title,
			IssueURL: fmt.Sprintf("https://github.com/acme/api/issues/%d", c.issue), PR: c.pr, PRTitle: "Fix: " + c.title,
			PRURL: fmt.Sprintf("https://github.com/acme/api/pull/%d", c.pr), MergedAt: started.AddDate(0, 0, -c.issue/20),
			FixSHA: fmt.Sprintf("%040x", c.pr*7919), BaseSHA: fmt.Sprintf("%040x", c.pr*104729), Tests: []string{"internal/users/list_test.go"},
			Code: []string{"internal/users/list.go"}, CriticPassed: c.critic, Seconds: c.minutes * 60}
		ec := store.EvalCase{Name: fmt.Sprintf("#%d", c.issue), Passed: c.state == store.CasePass, Similarity: c.sim, Detail: c.reason, History: hc}
		check, err := demoSession(ctx, st, repo, c.issue, "Eval check: #"+fmt.Sprint(c.issue)+" fixed by #"+fmt.Sprint(c.pr), 0, c.state != store.CaseInvalid, c.minutes)
		if err != nil {
			return err
		}
		hc.CheckSessionID = check
		if c.state == store.CasePass || c.state == store.CaseFail {
			ran++
			if c.state == store.CasePass {
				passed++
			}
			id, err := demoSession(ctx, st, repo, c.issue, c.title, c.cost, *c.critic, c.minutes)
			if err != nil {
				return err
			}
			score, err := demoSession(ctx, st, repo, c.issue, "Eval score: #"+fmt.Sprint(c.issue)+" fixed by #"+fmt.Sprint(c.pr), 0, c.state == store.CasePass, 2)
			if err != nil {
				return err
			}
			ec.SessionID, ec.CostUSD, ec.Attempts, hc.ScoreSessionID = id, c.cost, 1, score
			run.CostUSD += c.cost
		}
		run.Cases = append(run.Cases, ec)
	}
	run.PassRate = float64(passed) / float64(ran)
	if err := st.PutEvalRun(ctx, run); err != nil {
		return err
	}

	waiting := &store.EvalRun{Skill: "build-feature", Status: store.EvalValidated, Author: "bo@acme.test", Models: "strong=anthropic/claude-opus-5-5",
		Started: time.Now().Add(-25 * time.Minute),
		History: &store.HistoryRun{Repo: "github/acme/web", TestCmd: "npm test -- $KOJO_HIDDEN_TESTS", Limit: 5, Since: since, Scanned: 9,
			Skipped:  []store.HistorySkip{{PR: 88, Title: "Upgrade Vite", Reason: "its description closes no issue"}},
			Estimate: &store.HistoryEstimate{Cases: 3, PerSessionUSD: 5, MaxCostUSD: 15, DailyCapUSD: 150, SpentTodayUSD: 11.4}}}
	for i, c := range []demoCase{
		{71, 74, "Add a dark mode toggle", store.CaseValid, "", nil, -1, 0, 0},
		{66, 69, "Show the user's role on the profile page", store.CaseValid, "", nil, -1, 0, 0},
		{58, 63, "Paginate the audit table", store.CaseValid, "", nil, -1, 0, 0},
		{52, 55, "Copy button for API tokens", store.CaseInvalid, "the fix's tests pass without the fix", nil, -1, 0, 0},
	} {
		waiting.Cases = append(waiting.Cases, store.EvalCase{Name: fmt.Sprintf("#%d", c.issue), Similarity: -1, Detail: c.reason,
			History: &store.HistoryCase{State: c.state, Reason: c.reason, Issue: c.issue, IssueTitle: c.title,
				IssueURL: fmt.Sprintf("https://github.com/acme/web/issues/%d", c.issue), PR: c.pr,
				PRURL: fmt.Sprintf("https://github.com/acme/web/pull/%d", c.pr), FixSHA: fmt.Sprintf("%040x", (i+1)*7919)}})
	}
	return st.PutEvalRun(ctx, waiting)
}

// demoSession records an ended dry-run session of a history eval.
func demoSession(ctx context.Context, st store.Store, repo string, issue int, title string, cost float64, ok bool, minutes float64) (string, error) {
	ses, err := st.Enqueue(ctx, store.Request{Surface: "eval", Kind: store.KindEval, Repo: repo, Skill: "fix-bug", Number: issue,
		Title: title, Text: title, DryRun: true, Actor: store.Actor{ID: "ana@acme.test", Trusted: true}})
	if err != nil {
		return "", err
	}
	start := time.Now().Add(-4 * time.Hour)
	ses.Status, ses.CostUSD, ses.StartedAt = store.SessionSucceeded, cost, start
	ses.EndedAt = start.Add(time.Duration(minutes * float64(time.Minute)))
	ses.Result = &store.SessionResult{Outcome: "dry_run", Passed: ok}
	if !ok {
		ses.Status, ses.Error = store.SessionFailed, "the fix's tests fail on the result (exit 1)"
	}
	return ses.ID, st.UpdateSession(ctx, ses)
}
