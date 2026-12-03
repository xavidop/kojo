package eval

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// Evals from a repository's own history. Merged pull requests that fixed
// an issue are mined (mine), each is checked in a sandbox without any model
// (the fix's tests fail without the fix and pass with it), and the cost of
// running the valid ones is bounded and reported. Nothing calls a model
// until someone confirms the run (ConfirmHistory). Then each case runs the
// skill as a dry run on the issue at the commit before the fix
// (internal/core/history.go keeps the fix out of its reach), and a check
// session runs the fix's tests on its result.

const (
	// MaxHistoryCases is the most cases one history eval takes: each runs
	// live models.
	MaxHistoryCases = 50
	// maxScanned is the most merged pull requests mining looks at.
	maxScanned = 300
	// DefaultHistoryDays is how far back mining looks when no date is given.
	DefaultHistoryDays = 90
)

// errRejected is returned (wrapped) for a history eval request that cannot
// be carried out as asked, with the reason: the API answers it as a bad
// request.
var errRejected = core.ErrRejected

// StartHistory begins an eval of a skill from a repository's history and
// returns the run's ID. Mining and validation continue in the background;
// the run then waits, validated, for ConfirmHistory. It implements
// dashboard.HistoryEvaluator.
func (r *Runner) StartHistory(ctx context.Context, skill string, spec store.HistoryRun, author string) (string, error) {
	spec.Repo, spec.TestCmd = strings.TrimSpace(spec.Repo), strings.TrimSpace(spec.TestCmd)
	switch {
	case skill == "":
		return "", fmt.Errorf("%w: name the skill to evaluate", errRejected)
	case spec.TestCmd == "":
		return "", fmt.Errorf("%w: the test command is required: it is what judges each case", errRejected)
	case spec.Limit <= 0:
		return "", fmt.Errorf("%w: the case limit is required (1 to %d): every case runs live models", errRejected, MaxHistoryCases)
	case spec.Limit > MaxHistoryCases:
		return "", fmt.Errorf("%w: at most %d cases per run, not %d", errRejected, MaxHistoryCases, spec.Limit)
	}
	if spec.Since.IsZero() {
		spec.Since = time.Now().UTC().AddDate(0, 0, -DefaultHistoryDays)
	}
	_, repo, err := r.historyForge(spec.Repo)
	if err != nil {
		return "", err
	}
	if _, err := r.historySkill(ctx, skill, spec.Repo); err != nil {
		return "", err
	}
	spec.Scanned, spec.Skipped, spec.Estimate, spec.ConfirmedBy, spec.ConfirmedAt, spec.Error = 0, nil, nil, "", time.Time{}, ""
	run := &store.EvalRun{Skill: skill, Status: store.EvalValidating, Author: author, Models: r.Models, History: &spec}
	if err := r.Store.PutEvalRun(ctx, run); err != nil {
		return "", err
	}
	go func() {
		// The run outlives the request that started it.
		if err := r.prepareHistory(context.WithoutCancel(ctx), run, repo); err != nil && r.Log != nil {
			r.Log.Error("history eval failed", "skill", skill, "repo", spec.Repo, "run", run.ID, "err", err)
		}
	}()
	return run.ID, nil
}

// historyForge finds the forge of an enabled repository.
func (r *Runner) historyForge(repoID string) (forge.Forge, forge.Repo, error) {
	repo, err := skills.ParseRepoID(repoID)
	if err != nil {
		return nil, forge.Repo{}, fmt.Errorf("%w: %v", errRejected, err)
	}
	if !r.Engine.Config.Snapshot(repoID).RepoEnabled(repoID) {
		return nil, forge.Repo{}, fmt.Errorf("%w: repository %s is not enabled", errRejected, repoID)
	}
	f, ok := r.Engine.Forges[repo.Forge]
	if !ok {
		return nil, forge.Repo{}, fmt.Errorf("%w: forge %s of repository %s is not configured", errRejected, repo.Forge, repoID)
	}
	return f, repo, nil
}

// historySkill resolves the skill as the repository's sessions would.
func (r *Runner) historySkill(ctx context.Context, skill, repoID string) (*skills.Skill, error) {
	set, err := r.Engine.Skills.Resolve(ctx, repoID, r.Engine.Config.Snapshot(repoID))
	if err != nil {
		return nil, err
	}
	sk, ok := set.Skills[skill]
	if !ok {
		return nil, fmt.Errorf("%w: skill %s is not available for %s", errRejected, skill, repoID)
	}
	if !sk.Writes() {
		return nil, fmt.Errorf("%w: skill %s does not change code, so the fix's tests have nothing to judge", errRejected, skill)
	}
	return sk, nil
}

// update changes a run under the runner's lock and saves it: cases of one
// run finish concurrently.
func (r *Runner) update(ctx context.Context, run *store.EvalRun, change func()) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	change()
	return r.Store.PutEvalRun(context.WithoutCancel(ctx), run)
}

// prepareHistory mines the cases, validates each, and bounds the cost.
func (r *Runner) prepareHistory(ctx context.Context, run *store.EvalRun, repo forge.Repo) error {
	f := r.Engine.Forges[repo.Forge]
	h := run.History
	cases, err := mine(ctx, f, repo, h)
	if err != nil {
		_ = r.update(ctx, run, func() {
			run.Status, run.Ended, h.Error = store.EvalFailed, time.Now().UTC(), "mining the pull requests failed: "+err.Error()
		})
		return err
	}
	if err := r.update(ctx, run, func() { run.Cases = cases }); err != nil {
		return err
	}
	r.forEachCase(ctx, run, func(i int) {
		r.validateCase(ctx, run, i)
	}, func(c store.EvalCase) bool { return c.History.State == store.CasePending })
	est := r.estimate(ctx, run)
	return r.update(ctx, run, func() { h.Estimate, run.Status = est, store.EvalValidated })
}

// forEachCase runs fn on the cases want selects, as many at a time as the
// engine has workers.
func (r *Runner) forEachCase(ctx context.Context, run *store.EvalRun, fn func(i int), want func(store.EvalCase) bool) {
	workers := r.Engine.Workers
	if workers <= 0 {
		workers = 4
	}
	r.mu.Lock()
	var todo []int
	for i, c := range run.Cases {
		if c.History != nil && want(c) {
			todo = append(todo, i)
		}
	}
	r.mu.Unlock()
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for _, i := range todo {
		if ctx.Err() != nil {
			break
		}
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-sem; wg.Done() }()
			fn(i)
		}()
	}
	wg.Wait()
}

// historyRequest is the request of a session of a case.
func historyRequest(run *store.EvalRun, c *store.HistoryCase, author string) store.Request {
	return store.Request{Surface: "eval", Kind: store.KindEval, Repo: run.History.Repo, Skill: run.Skill,
		Number: c.Issue, Title: c.IssueTitle, DryRun: true, Actor: store.Actor{ID: author, Trusted: true},
		History: &store.HistoryRequest{FixPR: c.PR, FixSHA: c.FixSHA, BaseSHA: c.BaseSHA, PRBaseSHA: c.PRBaseSHA, Cutoff: c.Cutoff}}
}

// validateCase runs the check session that finds the commit before the
// fix and checks the case.
func (r *Runner) validateCase(ctx context.Context, run *store.EvalRun, i int) {
	r.mu.Lock()
	c := *run.Cases[i].History
	r.mu.Unlock()
	req := historyRequest(run, &c, run.Author)
	req.Title = fmt.Sprintf("Eval check: #%d fixed by #%d", c.Issue, c.PR)
	req.Text = "Check that the tests of the fix fail without it and pass with it."
	req.History.BaseSHA = ""
	req.History.Check = &store.HistoryCheck{TestCmd: run.History.TestCmd, Tests: c.Tests, Code: c.Code}
	ses, err := r.submitAndWait(ctx, req, r.checkTimeout())
	_ = r.update(ctx, run, func() {
		hc := run.Cases[i].History
		if ses != nil {
			hc.CheckSessionID = ses.ID
		}
		switch {
		case err != nil:
			hc.State, hc.Reason = store.CaseInvalid, "the check could not run: "+err.Error()
		case ses.Result == nil || ses.Result.History == nil:
			hc.State, hc.Reason = store.CaseInvalid, "the check could not run: "+firstNonEmpty(ses.Error, string(ses.Status))
		default:
			out := ses.Result.History
			hc.BaseSHA = out.BaseSHA
			if n := len(out.Runs); n > 0 {
				hc.TestRun = &out.Runs[n-1]
			}
			if ses.Result.Passed {
				hc.State, hc.Reason = store.CaseValid, ""
			} else {
				hc.State, hc.Reason = store.CaseInvalid, firstNonEmpty(ses.Error, ses.Result.Summary)
			}
		}
		run.Cases[i].Detail = hc.Reason
	})
}

// submitAndWait enqueues a session and waits until it is over. A session
// still running at the timeout is cancelled.
func (r *Runner) submitAndWait(ctx context.Context, req store.Request, timeout time.Duration) (*store.Session, error) {
	ses, err := r.Engine.Submit(ctx, req)
	if err != nil {
		return nil, err
	}
	deadline := time.After(timeout)
	tick := time.NewTicker(r.poll())
	defer tick.Stop()
	for {
		cur, err := r.Store.GetSession(ctx, ses.ID)
		if err != nil {
			return ses, err
		}
		if cur.Status.Terminal() {
			return cur, nil
		}
		select {
		case <-ctx.Done():
			return cur, ctx.Err()
		case <-deadline:
			_ = r.Store.RequestCancel(context.WithoutCancel(ctx), ses.ID)
			return cur, fmt.Errorf("timed out after %s", timeout)
		case <-tick.C:
		}
	}
}

func (r *Runner) poll() time.Duration {
	if r.Poll > 0 {
		return r.Poll
	}
	return 500 * time.Millisecond
}

func (r *Runner) checkTimeout() time.Duration {
	if r.CheckTimeout > 0 {
		return r.CheckTimeout
	}
	return 90 * time.Minute
}

func (r *Runner) historyCaseTimeout() time.Duration {
	if r.HistoryCaseTimeout > 0 {
		return r.HistoryCaseTimeout
	}
	return 2 * time.Hour
}

// estimate bounds what running the valid cases costs: each case's session
// stops at the per-session budget, so the cases times that budget. It says
// why the cost cannot be bounded when a tier the skill uses has no price
// (its calls cost 0 and no budget stops them) or there is no per-session
// budget.
func (r *Runner) estimate(ctx context.Context, run *store.EvalRun) *store.HistoryEstimate {
	snap := r.Engine.Config.Snapshot(run.History.Repo)
	b := snap.Models.Budgets
	r.mu.Lock()
	valid := 0
	for _, c := range run.Cases {
		if c.History != nil && c.History.State == store.CaseValid {
			valid++
		}
	}
	r.mu.Unlock()
	est := &store.HistoryEstimate{Cases: valid, PerSessionUSD: b.PerSessionUSD, MaxCostUSD: float64(valid) * b.PerSessionUSD, DailyCapUSD: b.PerDayUSD}
	if b.PerDayUSD > 0 {
		if spent, err := r.Store.SpendSince(ctx, time.Now().Add(-24*time.Hour)); err == nil {
			est.SpentTodayUSD = spent
		}
	}
	if b.PerSessionUSD <= 0 {
		est.Problem = "settings/models sets no per-session budget (budgets.per_session_usd): without one nothing bounds what a case costs"
		return est
	}
	sk, err := r.historySkill(ctx, run.Skill, run.History.Repo)
	if err != nil {
		est.Problem = err.Error()
		return est
	}
	tiers := []string{sk.Tier()}
	if sk.Goals.Judge != nil {
		tiers = append(tiers, firstNonEmpty(sk.Goals.Judge.ModelTier, "strong"))
	}
	for _, name := range tiers {
		t, ok := snap.Models.Tiers[name]
		switch {
		case !ok:
			est.Problem = fmt.Sprintf("the skill uses the tier %s, which settings/models does not define", name)
			return est
		case t.Price == nil:
			est.Problem = fmt.Sprintf("the tier %s has no price: its calls cost 0, so the per-session budget does not bound them", name)
			return est
		}
	}
	return est
}

// ConfirmHistory starts the model runs of a validated history eval.
// maxCostUSD is the bound the person confirming saw: when the bound is now
// higher (the budget or the cases changed), nothing starts. It implements
// dashboard.HistoryEvaluator.
func (r *Runner) ConfirmHistory(ctx context.Context, id string, maxCostUSD float64, author string) (*store.EvalRun, error) {
	r.confirm.Lock()
	defer r.confirm.Unlock()
	run, err := r.Store.GetEvalRun(ctx, id)
	if err != nil {
		return nil, err
	}
	if run.History == nil {
		return nil, fmt.Errorf("%w: run %s is a fixture eval: there is nothing to confirm", errRejected, id)
	}
	if run.Status != store.EvalValidated {
		return nil, fmt.Errorf("%w: run %s is %s: only a validated run can be confirmed", errRejected, id, run.Status)
	}
	est := r.estimate(ctx, run)
	switch {
	case est.Problem != "":
		return nil, fmt.Errorf("%w: %s", errRejected, est.Problem)
	case est.Cases == 0:
		return nil, fmt.Errorf("%w: run %s has no valid case to run", errRejected, id)
	case maxCostUSD+1e-9 < est.MaxCostUSD:
		return nil, fmt.Errorf("%w: the run costs at most $%.2f now, more than the $%.2f confirmed", errRejected, est.MaxCostUSD, maxCostUSD)
	case est.DailyCapUSD > 0 && est.SpentTodayUSD >= est.DailyCapUSD:
		return nil, fmt.Errorf("%w: the daily budget of $%.2f is spent", errRejected, est.DailyCapUSD)
	}
	run.History.Estimate, run.Status = est, store.EvalRunning
	run.History.ConfirmedBy, run.History.ConfirmedAt = author, time.Now().UTC()
	if err := r.Store.PutEvalRun(ctx, run); err != nil {
		return nil, err
	}
	// The caller gets the stored copy: the run itself changes as its cases
	// finish.
	saved, err := r.Store.GetEvalRun(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	go func() {
		if err := r.runHistory(context.WithoutCancel(ctx), run, author); err != nil && r.Log != nil {
			r.Log.Error("history eval failed", "skill", run.Skill, "run", run.ID, "err", err)
		}
	}()
	return saved, nil
}

// runHistory runs every valid case and scores it.
func (r *Runner) runHistory(ctx context.Context, run *store.EvalRun, author string) error {
	r.mu.Lock()
	var prs []int
	for _, c := range run.Cases {
		if c.History != nil && c.History.State == store.CaseValid {
			prs = append(prs, c.History.PR)
		}
	}
	r.mu.Unlock()
	// The fix's diff, for the similarity of the result's non-test changes.
	prDiffs := map[int]string{}
	if f, repo, err := r.historyForge(run.History.Repo); err == nil {
		for _, n := range prs {
			if d, err := f.GetPRDiff(forge.WithPullRequest(ctx, true), repo, n); err == nil {
				prDiffs[n] = d
			}
		}
	}
	halt := "" // guarded by r.mu: once the daily budget is spent, no case starts
	r.forEachCase(ctx, run, func(i int) {
		r.mu.Lock()
		reason, pr := halt, run.Cases[i].History.PR
		r.mu.Unlock()
		if reason == "" {
			if reason = r.dailySpent(ctx, run.History.Repo); reason != "" {
				r.mu.Lock()
				halt = reason
				r.mu.Unlock()
			}
		}
		if reason != "" {
			_ = r.update(ctx, run, func() {
				ec := &run.Cases[i]
				ec.History.State, ec.History.Reason, ec.Detail = store.CaseSkipped, reason, reason
			})
			return
		}
		r.runHistoryCase(ctx, run, i, author, prDiffs[pr])
	}, func(c store.EvalCase) bool { return c.History.State == store.CaseValid })
	return r.update(ctx, run, func() {
		run.Status, run.Ended = store.EvalDone, time.Now().UTC()
		run.PassRate = historyPassRate(run.Cases)
		if ctx.Err() != nil {
			run.Status = store.EvalFailed
		}
	})
}

// dailySpent says why no further case may start, when the daily budget is
// spent.
func (r *Runner) dailySpent(ctx context.Context, repo string) string {
	capUSD := r.Engine.Config.Snapshot(repo).Models.Budgets.PerDayUSD
	if capUSD <= 0 {
		return ""
	}
	spent, err := r.Store.SpendSince(ctx, time.Now().Add(-24*time.Hour))
	if err != nil || spent < capUSD {
		return ""
	}
	return fmt.Sprintf("the daily budget of $%.2f was spent before this case started", capUSD)
}

// runHistoryCase runs the skill on one case and scores its result.
func (r *Runner) runHistoryCase(ctx context.Context, run *store.EvalRun, i int, author, prDiff string) {
	r.mu.Lock()
	c := *run.Cases[i].History
	r.mu.Unlock()
	req := historyRequest(run, &c, author)
	issue, err := r.issueText(ctx, run.History.Repo, c.Issue)
	if err != nil {
		r.caseError(ctx, run, i, "the issue could not be read: "+err.Error())
		return
	}
	req.Text = issue
	started := time.Now()
	ses, err := r.submitAndWait(ctx, req, r.historyCaseTimeout())
	_ = r.update(ctx, run, func() {
		ec := &run.Cases[i]
		if ses == nil {
			return
		}
		ec.SessionID, ec.CostUSD = ses.ID, ses.CostUSD
		ec.Attempts = attempts(ctx, r.Store, ses.ID)
		ec.History.Seconds = time.Since(started).Seconds()
		if !ses.StartedAt.IsZero() && !ses.EndedAt.IsZero() {
			ec.History.Seconds = ses.EndedAt.Sub(ses.StartedAt).Seconds()
		}
		run.CostUSD += ses.CostUSD
		if ses.Result != nil && ses.Result.Outcome != "failed" {
			passed := ses.Result.Passed
			ec.History.CriticPassed = &passed
			if prDiff != "" {
				code := func(p string) bool { return !IsTestPath(p) }
				ec.Similarity = Similarity(filterDiff(ses.Result.Diff, code), filterDiff(prDiff, code))
			}
		}
	})
	switch {
	case err != nil:
		r.caseError(ctx, run, i, "the session did not finish: "+err.Error())
		return
	case ses.Result == nil || ses.Result.Outcome == "failed":
		r.caseError(ctx, run, i, "the session failed: "+firstNonEmpty(ses.Error, string(ses.Status)))
		return
	}

	check := historyRequest(run, &c, author)
	check.Title = fmt.Sprintf("Eval score: #%d fixed by #%d", c.Issue, c.PR)
	check.Text = "Run the fix's tests on the result of session " + ses.ID + "."
	check.History.Check = &store.HistoryCheck{TestCmd: run.History.TestCmd, Tests: c.Tests, Code: c.Code, ResultOf: ses.ID}
	score, err := r.submitAndWait(ctx, check, r.checkTimeout())
	_ = r.update(ctx, run, func() {
		ec := &run.Cases[i]
		hc := ec.History
		if score != nil {
			hc.ScoreSessionID = score.ID
		}
		switch {
		case err != nil:
			hc.State, hc.Reason = store.CaseError, "the fix's tests could not run on the result: "+err.Error()
		case score.Result == nil || score.Result.History == nil:
			hc.State, hc.Reason = store.CaseError, "the fix's tests could not run on the result: "+firstNonEmpty(score.Error, string(score.Status))
		default:
			if n := len(score.Result.History.Runs); n > 0 {
				hc.TestRun = &score.Result.History.Runs[n-1]
			}
			if score.Result.Passed {
				hc.State, hc.Reason = store.CasePass, ""
			} else {
				hc.State, hc.Reason = store.CaseFail, firstNonEmpty(score.Error, score.Result.Summary)
			}
		}
		ec.Passed, ec.Detail = hc.State == store.CasePass, hc.Reason
		run.PassRate = historyPassRate(run.Cases)
	})
}

// issueText is the body of the issue as the task: the frozen view shows it
// with its title, which the request carries.
func (r *Runner) issueText(ctx context.Context, repoID string, number int) (string, error) {
	f, repo, err := r.historyForge(repoID)
	if err != nil {
		return "", err
	}
	is, err := f.GetIssue(forge.WithPullRequest(ctx, false), repo, number)
	if err != nil {
		return "", err
	}
	body := strings.TrimSpace(is.Body)
	if body == "" {
		body = strings.TrimSpace(is.Title)
	}
	return body, nil
}

func (r *Runner) caseError(ctx context.Context, run *store.EvalRun, i int, reason string) {
	_ = r.update(ctx, run, func() {
		ec := &run.Cases[i]
		ec.History.State, ec.History.Reason, ec.Passed, ec.Detail = store.CaseError, reason, false, reason
		run.PassRate = historyPassRate(run.Cases)
	})
}

// historyPassRate is the share of the cases that ran whose result passed
// the fix's tests. Invalid and skipped cases do not count.
func historyPassRate(cases []store.EvalCase) float64 {
	ran, passed := 0, 0
	for _, c := range cases {
		if c.History == nil {
			continue
		}
		switch c.History.State {
		case store.CasePass:
			ran++
			passed++
		case store.CaseFail, store.CaseError:
			ran++
		}
	}
	if ran == 0 {
		return 0
	}
	return float64(passed) / float64(ran)
}

// mine lists the pull requests merged since h.Since, newest merge first,
// and keeps those that can be cases: they close exactly one issue of the
// repository by the forge's closing keywords, and change at least one test
// file and one other file. The others are recorded in h.Skipped with why.
// It stops at h.Limit cases.
func mine(ctx context.Context, f forge.Forge, repo forge.Repo, h *store.HistoryRun) ([]store.EvalCase, error) {
	prs, err := f.ListPullRequests(ctx, repo, forge.ListPullRequestsOptions{State: forge.PRMerged, Since: h.Since,
		Limit: min(10*h.Limit, maxScanned), WithBaseSHA: true})
	if err != nil {
		return nil, err
	}
	// Listed because updated since: keep those merged since, newest first.
	prs = slices.DeleteFunc(prs, func(pr forge.PullRequest) bool { return !pr.Merged || pr.MergedAt.Before(h.Since) })
	slices.SortStableFunc(prs, func(a, b forge.PullRequest) int { return b.MergedAt.Compare(a.MergedAt) })

	var cases []store.EvalCase
	used := map[int]bool{}
	for _, pr := range prs {
		if len(cases) == h.Limit {
			break
		}
		h.Scanned++
		c, reason, err := mineOne(ctx, f, repo, pr, used)
		if err != nil {
			return nil, err
		}
		if reason != "" {
			h.Skipped = append(h.Skipped, store.HistorySkip{PR: pr.Number, Title: pr.Title, URL: pr.HTMLURL, Reason: reason})
			continue
		}
		used[c.Issue] = true
		cases = append(cases, store.EvalCase{Name: fmt.Sprintf("#%d", c.Issue), Similarity: -1, History: c})
	}
	return cases, nil
}

// mineOne makes a case of one merged pull request, or says why it cannot be
// one. An error is a forge failure that stops mining.
func mineOne(ctx context.Context, f forge.Forge, repo forge.Repo, pr forge.PullRequest, used map[int]bool) (*store.HistoryCase, string, error) {
	refs := ClosingIssues(f.Name(), repo.Path, pr.Body)
	switch {
	case len(refs) == 0:
		return nil, "its description closes no issue", nil
	case len(refs) > 1:
		return nil, fmt.Sprintf("its description closes %d issues", len(refs)), nil
	case refs[0].Repo != "":
		return nil, "it closes an issue of another repository", nil
	case used[refs[0].Number]:
		return nil, fmt.Sprintf("issue #%d is already a case, from a later fix", refs[0].Number), nil
	case pr.MergeCommitSHA == "":
		return nil, "the forge reports no merge commit for it", nil
	}
	n := refs[0].Number
	issue, err := f.GetIssue(forge.WithPullRequest(ctx, false), repo, n)
	switch {
	case errors.Is(err, forge.ErrNotFound):
		return nil, fmt.Sprintf("issue #%d does not exist", n), nil
	case err != nil:
		return nil, "", fmt.Errorf("issue #%d: %w", n, err)
	case issue.IsPR:
		return nil, fmt.Sprintf("#%d is a pull request, not an issue", n), nil
	}
	diff, err := f.GetPRDiff(forge.WithPullRequest(ctx, true), repo, pr.Number)
	if err != nil {
		if errors.Is(err, forge.ErrNotFound) {
			return nil, "its diff could not be read", nil
		}
		return nil, "", fmt.Errorf("the diff of #%d: %w", pr.Number, err)
	}
	var tests, code []string
	for _, p := range diffPaths(diff) {
		if !historyPath(p) {
			return nil, fmt.Sprintf("it changes %q, a path the checks cannot pass to git safely", p), nil
		}
		if IsTestPath(p) {
			tests = append(tests, p)
		} else {
			code = append(code, p)
		}
	}
	switch {
	case len(tests) == 0 && len(code) == 0:
		return nil, "its diff names no file", nil
	case len(tests) == 0:
		return nil, "it changes no test file", nil
	case len(code) == 0:
		return nil, "it changes only tests", nil
	}
	cutoff := pr.MergedAt
	if !pr.CreatedAt.IsZero() && pr.CreatedAt.Before(cutoff) {
		cutoff = pr.CreatedAt
	}
	return &store.HistoryCase{State: store.CasePending, Issue: n, IssueTitle: issue.Title, IssueURL: issue.HTMLURL,
		PR: pr.Number, PRTitle: pr.Title, PRURL: pr.HTMLURL, MergedAt: pr.MergedAt, Cutoff: cutoff,
		FixSHA: pr.MergeCommitSHA, PRBaseSHA: pr.BaseSHA, Tests: tests, Code: code}, "", nil
}

// historyPath reports whether a path can be handed to git one per line
// (internal/core checks it again).
func historyPath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "\"") || strings.ContainsAny(p, "\x00\n\r") {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." || seg == ".git" {
			return false
		}
	}
	return true
}
