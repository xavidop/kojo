package store

import "time"

// An eval from a repository's own history (kojo eval --history) replays
// issues that merged pull requests fixed: the skill gets the issue at the
// commit before the fix, and its result is judged by the tests the fix
// added, which the skill never sees. Everything it records lives in the
// eval run's JSON, next to the fixture evals.

// History eval run states, in EvalRun.Status.
const (
	// EvalValidating: mining merged pull requests and checking each case
	// in a sandbox. No model is called.
	EvalValidating = "validating"
	// EvalValidated: the cases are checked and the cost bound is known;
	// the run waits for someone to confirm it.
	EvalValidated = "validated"
	EvalRunning   = "running"
	EvalDone      = "done"
	EvalFailed    = "failed"
)

// History case states, in HistoryCase.State.
const (
	// CasePending is a mined case not checked yet.
	CasePending = "pending"
	// CaseValid: the fix's tests fail without the fix and pass with it.
	CaseValid = "valid"
	// CaseInvalid: the check did not hold; Reason says why. An invalid case
	// costs no model call.
	CaseInvalid = "invalid"
	// CasePass and CaseFail: the skill ran and the fix's tests passed, or
	// did not, on its result.
	CasePass = "pass"
	CaseFail = "fail"
	// CaseError: the case could not be measured (the session or a check
	// failed for a reason of its own).
	CaseError = "error"
	// CaseSkipped: the case did not run (the daily budget was spent).
	CaseSkipped = "skipped"
)

// HistoryRun is what an eval from a repository's history was asked for and
// what it found before any model ran.
type HistoryRun struct {
	// Repo is forge/owner/name.
	Repo string `json:"repo"`
	// TestCmd is the operator's test command: trusted input, run only in
	// sandboxes, with the fix's test files in KOJO_HIDDEN_TESTS.
	TestCmd string `json:"test_cmd"`
	// Limit is the most cases the run takes.
	Limit int `json:"limit"`
	// Engine names the engine the cases' sessions run on; empty is what
	// settings/agents says.
	Engine string `json:"engine,omitempty"`
	// Since: only pull requests merged at or after it are mined.
	Since time.Time `json:"since"`
	// Scanned counts the merged pull requests mining looked at; Skipped
	// lists those it left out, with the reason.
	Scanned int           `json:"scanned"`
	Skipped []HistorySkip `json:"skipped,omitempty"`
	// Estimate is the cost bound reported once the cases are validated.
	Estimate *HistoryEstimate `json:"estimate,omitempty"`
	// ConfirmedBy and ConfirmedAt record who started the model runs.
	ConfirmedBy string    `json:"confirmed_by,omitempty"`
	ConfirmedAt time.Time `json:"confirmed_at,omitzero"`
	// Error is why the run stopped before its cases ran.
	Error string `json:"error,omitempty"`
}

// HistorySkip is a merged pull request mining left out.
type HistorySkip struct {
	PR     int    `json:"pr"`
	Title  string `json:"title,omitempty"`
	URL    string `json:"url,omitempty"`
	Reason string `json:"reason"`
}

// HistoryEstimate bounds what running the valid cases costs.
type HistoryEstimate struct {
	// Cases is how many cases would run: the valid ones.
	Cases int `json:"cases"`
	// PerSessionUSD is the per-session budget each case's session stops
	// at; MaxCostUSD is Cases times it.
	PerSessionUSD float64 `json:"per_session_usd"`
	MaxCostUSD    float64 `json:"max_cost_usd"`
	// DailyCapUSD and SpentTodayUSD are the daily budget and what the
	// install spent in the last 24 hours, when there is a daily budget.
	DailyCapUSD   float64 `json:"daily_cap_usd,omitempty"`
	SpentTodayUSD float64 `json:"spent_today_usd,omitempty"`
	// Problem says why the cost cannot be bounded (no per-session budget, a
	// tier without a price). The run cannot be confirmed while it is set.
	Problem string `json:"problem,omitempty"`
}

// HistoryCase is one issue of a history eval and what became of it.
type HistoryCase struct {
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
	// Issue is the issue the fix closed; PR is the fix.
	Issue      int       `json:"issue"`
	IssueTitle string    `json:"issue_title,omitempty"`
	IssueURL   string    `json:"issue_url,omitempty"`
	PR         int       `json:"pr"`
	PRTitle    string    `json:"pr_title,omitempty"`
	PRURL      string    `json:"pr_url,omitempty"`
	MergedAt   time.Time `json:"merged_at,omitzero"`
	// Cutoff: the forge tools of the case's session see nothing created at
	// or after it (when the fix was opened).
	Cutoff time.Time `json:"cutoff,omitzero"`
	// FixSHA is the commit the fix was merged as, BaseSHA the commit before
	// it the case runs at (found by the validation check), PRBaseSHA the
	// pull request's base as the forge reported it.
	FixSHA    string `json:"fix_sha,omitempty"`
	BaseSHA   string `json:"base_sha,omitempty"`
	PRBaseSHA string `json:"pr_base_sha,omitempty"`
	// Tests and Code are the files the fix changed: the hidden tests and the
	// rest.
	Tests []string `json:"tests,omitempty"`
	Code  []string `json:"code,omitempty"`
	// CheckSessionID is the session that validated the case; ScoreSessionID
	// the one that ran the fix's tests on the result.
	CheckSessionID string `json:"check_session_id,omitempty"`
	ScoreSessionID string `json:"score_session_id,omitempty"`
	// CriticPassed is the goal critic's verdict on the skill's result.
	CriticPassed *bool `json:"critic_passed,omitempty"`
	// Seconds is how long the skill's session took.
	Seconds float64 `json:"seconds,omitempty"`
	// Tests is the last run of the test command: on the result for a case
	// that ran, else the run that made the case invalid.
	TestRun *TestRun `json:"test_run,omitempty"`
}

// HistoryRequest is what a session of a history eval needs. The workspace
// is cloned at BaseSHA with nothing after it, the forge leaves the
// sandbox's egress once the clone is done, and the forge tools see the
// repository as it was at Cutoff, without the fix's pull request.
type HistoryRequest struct {
	// FixPR is the pull request that fixed the issue (the request's
	// Number) and FixSHA the commit it was merged as.
	FixPR  int    `json:"fix_pr"`
	FixSHA string `json:"fix_sha"`
	// BaseSHA is the commit before the fix. The check that validates a case
	// leaves it empty and works it out; PRBaseSHA, the pull request's base,
	// is its fallback.
	BaseSHA   string `json:"base_sha,omitempty"`
	PRBaseSHA string `json:"pr_base_sha,omitempty"`
	// Cutoff: the forge tools show nothing created at or after it.
	Cutoff time.Time `json:"cutoff"`
	// Check, when set, makes the session a check that calls no model.
	Check *HistoryCheck `json:"check,omitempty"`
}

// HistoryCheck is a check session of a history eval: it runs the
// operator's test command against the fix (validation, ResultOf empty) or
// against another session's change (scoring).
type HistoryCheck struct {
	// TestCmd is the operator's test command. It runs in the sandbox only.
	TestCmd string `json:"test_cmd"`
	// Tests and Code are the files the fix changed.
	Tests []string `json:"tests"`
	Code  []string `json:"code"`
	// ResultOf is the session whose change is scored.
	ResultOf string `json:"result_of,omitempty"`
}

// HistoryOutcome is what a history check found.
type HistoryOutcome struct {
	// BaseSHA is the commit before the fix the check settled on.
	BaseSHA string `json:"base_sha,omitempty"`
	// Runs are the runs of the test command, in order.
	Runs []TestRun `json:"runs,omitempty"`
}

// TestRun is one run of a history eval's test command.
type TestRun struct {
	// What says what the workspace held.
	What     string  `json:"what"`
	ExitCode int     `json:"exit_code"`
	TimedOut bool    `json:"timed_out,omitempty"`
	Seconds  float64 `json:"seconds"`
	// Output is the end of what the command printed.
	Output string `json:"output,omitempty"`
}
