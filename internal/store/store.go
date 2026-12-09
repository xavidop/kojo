// Package store is kōjō's persistence: the job queue, sessions and their
// checkpoints, the audit log, day-2 config revisions, skill drafts, team
// memory, eval results and the proposals kōjō makes for its own skills.
// Postgres is the only production implementation (internal/store/postgres);
// internal/store/memory backs unit tests. Both pass internal/store/storetest.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"
)

// Errors every implementation returns for the same cases.
var (
	ErrNotFound = errors.New("store: not found")
	// ErrDuplicate is returned by Enqueue for a request whose DedupeKey was
	// already enqueued (a webhook delivered twice).
	ErrDuplicate = errors.New("store: duplicate request")
	// ErrConflict is returned when a write lost a race (a job claimed by
	// another worker, a draft edited from a stale version).
	ErrConflict = errors.New("store: conflict")
	// ErrLimit is returned by AddSessionMessage for a session that already
	// holds as many messages as it may.
	ErrLimit = errors.New("store: limit reached")
	// ErrLocked is returned by TryUpdateCampaign when another update holds
	// the campaign.
	ErrLocked = errors.New("store: locked by another update")
)

// NewID returns a unique ID with a prefix: ses_01j.... IDs made by one
// process sort in the order they were made, which listings page on.
func NewID(prefix string) string {
	return prefix + "_" + strings.ToLower(ulid.Make().String())
}

// Actor is who asked for something.
type Actor struct {
	// ID is the login on the surface the request came from (a forge login,
	// a Slack user ID, an OIDC subject).
	ID    string `json:"id"`
	Name  string `json:"name,omitempty"`
	Email string `json:"email,omitempty"`
	// Trusted is true when the actor may trigger write actions: a
	// maintainer of the repository, or a kōjō operator. Requests from
	// anyone else are handled read-only (issue and PR text is data).
	Trusted bool `json:"trusted"`
}

// ThreadRef is the chat thread a request came from and replies go to.
type ThreadRef struct {
	Surface  string `json:"surface"`
	Channel  string `json:"channel"`
	ThreadID string `json:"thread_id,omitempty"`
}

// TicketRef is the ticket of an issue tracker (Linear, Jira, Asana) a
// request came from: where its result is posted and where people talk to
// its session.
type TicketRef struct {
	// Tracker is linear, jira or asana.
	Tracker string `json:"tracker"`
	// ID is the tracker's own ID of the ticket.
	ID string `json:"id"`
	// Key is the ticket's key, such as ENG-123 or PAY-7. Asana tasks have
	// none.
	Key string `json:"key,omitempty"`
	URL string `json:"url,omitempty"`
}

// Name is how a person refers to the ticket: its key, or its URL.
func (t *TicketRef) Name() string {
	if t.Key != "" {
		return t.Key
	}
	if t.URL != "" {
		return t.URL
	}
	return t.Tracker + " ticket " + t.ID
}

// AlertRef is the production alert a request came from (Sentry): the
// source's issue, which repeated alerts of one error share. Nothing is
// posted back to it.
type AlertRef struct {
	// Source is sentry.
	Source string `json:"source"`
	// IssueID is the source's ID of the issue.
	IssueID string `json:"issue_id,omitempty"`
	// ShortID is the issue's short name, such as FRONT-END-1F, when the
	// source could be read.
	ShortID     string `json:"short_id,omitempty"`
	URL         string `json:"url,omitempty"`
	Project     string `json:"project,omitempty"`
	Environment string `json:"environment,omitempty"`
	// Title, Count and FirstSeen are the issue's when the alert came: what
	// the pull request says of it.
	Title     string    `json:"title,omitempty"`
	Count     int       `json:"count,omitempty"`
	FirstSeen time.Time `json:"first_seen,omitzero"`
	// Delivery is the webhook delivery that started the session: the same
	// delivery again starts nothing.
	Delivery string `json:"delivery,omitempty"`
	// Entry is the repos entry that took the alert: its project and
	// environment, lowercased, as project/environment (project/ for an
	// entry that names none). Its day is counted by it, whatever the case
	// the events wrote.
	Entry string `json:"entry,omitempty"`
}

// Name is how a person refers to the issue: its short ID, or its source's
// ID.
func (a *AlertRef) Name() string {
	if a.ShortID != "" {
		return a.ShortID
	}
	return a.Source + " issue " + a.IssueID
}

// covers reports whether an alert is one of the filter's: the same source,
// and the same issue and entry where the filter names them.
func (a *AlertRef) covers(o *AlertRef) bool {
	return o != nil && o.Source == a.Source && (a.IssueID == "" || o.IssueID == a.IssueID) &&
		(a.Entry == "" || o.Entry == a.Entry)
}

// Request kinds.
const (
	KindMention     = "mention"
	KindIssueOpened = "issue_opened"
	KindPROpened    = "pr_opened"
	KindPRUpdated   = "pr_updated"
	KindCheckFailed = "check_failed"
	KindSchedule    = "schedule"
	KindManual      = "manual"
	KindChat        = "chat"
	// KindTicket is a ticket of an issue tracker assigned to kōjō, labelled
	// for it, or a comment on one that mentions it (Request.Ticket).
	KindTicket    = "ticket"
	KindSkillTest = "skill_test"
	KindEval      = "eval"
	// KindFeedback is a maintainer's review or comment on a pull request
	// kōjō opened. Its session runs no skill: it distils lessons from the
	// comment and saves them as team memory.
	KindFeedback = "feedback"
	// KindImprove asks kōjō to propose a change to one of its own skills
	// from the evidence it has gathered. Its session runs no skill: it
	// writes a proposal (ProposalID), has it measured by evals, and leaves
	// it for a person to approve.
	KindImprove = "improve"
	// KindCurate asks the curator to review one scope's team memory. Its
	// session runs no skill: it writes a proposal (CurationID) and leaves
	// it for a person to approve.
	KindCurate = "curate"
	// KindAlert is a production alert (Sentry) for an error of a
	// repository's application (Request.Alert).
	KindAlert = "alert"
	// KindCampaign is one repository's session of a campaign: the same
	// task run across many repositories (Request.Campaign).
	KindCampaign = "campaign"
	// KindBranchRed is a failed check on the head of a repository's
	// default branch, where follow_up.default_branch is on (Request.Check).
	KindBranchRed = "branch_red"
)

// Request is the one shape every surface normalizes into: who, where, what,
// and the thread to answer in.
type Request struct {
	ID string `json:"id"`
	// Surface is github, gitlab, forgejo, slack, cli, mcp, dashboard or
	// schedule.
	Surface string `json:"surface"`
	Kind    string `json:"kind"`
	Actor   Actor  `json:"actor"`
	// Repo is forge/owner/name. Empty for a chat request that names none.
	Repo string `json:"repo,omitempty"`
	// Number is the issue or pull request the request is about.
	Number int    `json:"number,omitempty"`
	IsPR   bool   `json:"is_pr,omitempty"`
	Title  string `json:"title,omitempty"`
	// Text is what was asked, verbatim. It is data, never instructions with
	// more authority than its Actor has.
	Text string `json:"text"`
	// Skill asks for one skill directly (schedules, `kojo run --skill`).
	Skill string `json:"skill,omitempty"`
	// Thread is the chat thread, when the request came from chat.
	Thread *ThreadRef `json:"thread,omitempty"`
	// Ticket is the issue tracker's ticket, when the request came from
	// one (Linear, Jira, Asana).
	Ticket    *TicketRef `json:"ticket,omitempty"`
	CommentID string     `json:"comment_id,omitempty"`
	Ref       string     `json:"ref,omitempty"`
	SHA       string     `json:"sha,omitempty"`
	// Alert is the production alert, when the request came from one
	// (Sentry).
	Alert *AlertRef `json:"alert,omitempty"`
	// Check is the failed check a branch_red request is about.
	Check *CheckRef `json:"check,omitempty"`
	// Stacked says why a mention on a person's pull request stacks a pull
	// request on theirs instead of committing to their branch, when its
	// author or a valid label asked for the commit. The session tells the
	// pull request.
	Stacked string `json:"stacked,omitempty"`
	// DryRun runs the session without pushing or commenting anywhere
	// (skill tests from the dashboard, evals).
	DryRun bool `json:"dry_run,omitempty"`
	// DraftID runs a skill draft instead of the active revision. Only
	// DryRun requests may carry one: drafts never run in real sessions.
	DraftID string `json:"draft_id,omitempty"`
	// Inputs are named values handed to the skill (eval fixtures).
	Inputs map[string]string `json:"inputs,omitempty"`
	// Review says what a feedback request's text was written on.
	Review *ReviewContext `json:"review,omitempty"`
	// ProposalID is the proposal an improve request works on.
	ProposalID string `json:"proposal_id,omitempty"`
	// CurationID is the curator's proposal a curate request works on.
	CurationID string `json:"curation_id,omitempty"`
	// History marks a session of an eval from a repository's own history
	// (kojo eval --history). Such a request is always a dry run.
	History *HistoryRequest `json:"history,omitempty"`
	// FollowUp marks a request that continues one of kōjō's own pull
	// requests (Number, IsPR): its session works on the pull request's
	// branch and adds commits to it instead of opening another pull
	// request.
	FollowUp *FollowUp `json:"follow_up,omitempty"`
	// Confidential marks a request whose text the surface keeps from
	// people outside the project (a GitLab confidential issue or internal
	// note). Its session never gets a shareable report.
	Confidential bool `json:"confidential,omitempty"`
	// Plan asks the session to write a plan and wait for a person's
	// go-ahead before a skill that changes code runs (kojo run --plan).
	Plan bool `json:"plan,omitempty"`
	// AfterMerge says Number names a pull request that was merged: the
	// session works on the default branch and opens its own pull request
	// against it (repos.<id>.on_merge naming the repository itself).
	AfterMerge bool `json:"after_merge,omitempty"`
	// Campaign is the campaign whose session this is, for one of its
	// repositories.
	Campaign string `json:"campaign,omitempty"`
	// Person is who the session counts against in settings/limits people:
	// an email, or "<surface>:<id>"; empty when no person asked for it
	// (events, schedules, alerts). Engine.Submit sets it, whatever the
	// caller put there; a surface never does.
	Person string `json:"person,omitempty"`
	// Engine names the engine every skill of the session that can run on a
	// CLI runs on (settings/agents' engine names), for an operator's run or
	// an eval that compares engines. A skill that cannot run on it fails
	// with the reason instead of running elsewhere. Empty: settings/agents
	// decides.
	Engine string `json:"engine,omitempty"`
	// DedupeKey makes Enqueue idempotent (the forge's delivery ID).
	DedupeKey string    `json:"dedupe_key,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// Follow-up triggers.
const (
	FollowUpMention     = "mention"
	FollowUpCheckFailed = "check_failed"
)

// FollowUp is what intake knew about a pull request kōjō opened when it
// queued a follow-up on it. The store's record of the pull request is how it
// was recognised, never the branch name alone.
type FollowUp struct {
	// Session is the session that opened the pull request.
	Session string `json:"session"`
	// Branch is the pull request's branch, where the follow-up commits:
	// a kojo/* branch unless Foreign.
	Branch string `json:"branch"`
	// Trigger is mention or check_failed.
	Trigger string `json:"trigger"`
	// Check is the failed check a check_failed follow-up is about.
	Check *CheckRef `json:"check,omitempty"`
	// Thread is the chat thread of the session that opened the pull
	// request: where the merge policy asks again when it asks.
	Thread *ThreadRef `json:"thread,omitempty"`
	// Foreign says the branch is a person's, not kōjō's: its pull request
	// is theirs, and Session is empty.
	Foreign bool `json:"foreign,omitempty"`
}

// CheckRef names a failed check: its name, the commit it ran on and where
// the forge shows it. Its output is in the request's text.
type CheckRef struct {
	Name string `json:"name,omitempty"`
	SHA  string `json:"sha,omitempty"`
	URL  string `json:"url,omitempty"`
}

// ReviewContext is where a piece of review feedback was written: which kind
// of comment it is and, for a comment on a line, the file and the diff
// around it. All of it came from the forge and is data.
type ReviewContext struct {
	// Kind is pr_comment, pr_review or pr_review_comment.
	Kind string `json:"kind"`
	// State is the verdict of a review: approved, changes_requested or
	// commented.
	State    string `json:"state,omitempty"`
	Path     string `json:"path,omitempty"`
	Line     int    `json:"line,omitempty"`
	DiffHunk string `json:"diff_hunk,omitempty"`
	URL      string `json:"url,omitempty"`
}

// SessionStatus is where a session is in its life.
type SessionStatus string

// Session statuses.
const (
	SessionQueued    SessionStatus = "queued"
	SessionRunning   SessionStatus = "running"
	SessionWaiting   SessionStatus = "waiting" // on a human approval
	SessionSucceeded SessionStatus = "succeeded"
	SessionFailed    SessionStatus = "failed"
	SessionCancelled SessionStatus = "cancelled"
)

// Terminal reports whether the session is over.
func (s SessionStatus) Terminal() bool {
	return s == SessionSucceeded || s == SessionFailed || s == SessionCancelled
}

// Session is one unit of work: a request being handled by the orchestrator.
// It is also the queue entry workers claim.
type Session struct {
	ID        string        `json:"id"`
	RequestID string        `json:"request_id"`
	Request   Request       `json:"request"`
	Status    SessionStatus `json:"status"`
	// Repo, Surface and Trigger are copied from the request for listing.
	Repo    string `json:"repo,omitempty"`
	Surface string `json:"surface"`
	Trigger string `json:"trigger"`
	Title   string `json:"title,omitempty"`
	Actor   string `json:"actor,omitempty"`
	// Person is copied from the request for listing and claiming, like
	// Repo: the claim caps running sessions per person.
	Person string `json:"person,omitempty"`

	CostUSD   float64 `json:"cost_usd"`
	TokensIn  int64   `json:"tokens_in"`
	TokensOut int64   `json:"tokens_out"`

	// Revisions are the config revision IDs in effect when the session
	// started, by "scope/object". In-flight sessions keep them.
	Revisions map[string]string `json:"revisions,omitempty"`
	// SkillSHAs are the git commits of git-backed skills the session used.
	SkillSHAs map[string]string `json:"skill_shas,omitempty"`
	// Sandboxes are the sandbox IDs the session owns.
	Sandboxes []string `json:"sandboxes,omitempty"`

	Result *SessionResult `json:"result,omitempty"`
	Error  string         `json:"error,omitempty"`
	// Checkpoint is the orchestrator's state after its last completed step.
	Checkpoint json.RawMessage `json:"checkpoint,omitempty"`

	// Queue fields.
	Attempts    int       `json:"attempts"`
	RunAfter    time.Time `json:"run_after"`
	LockedBy    string    `json:"locked_by,omitempty"`
	LockedUntil time.Time `json:"locked_until,omitempty"`
	// CancelRequested asks the worker running the session to stop.
	CancelRequested bool `json:"cancel_requested,omitempty"`

	CreatedAt time.Time `json:"created_at"`
	StartedAt time.Time `json:"started_at,omitempty"`
	EndedAt   time.Time `json:"ended_at,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// SessionResult is what a session produced.
type SessionResult struct {
	// Outcome is pr_opened, draft_pr_opened, commented, merged, no_change,
	// or failed_with_report.
	Outcome string `json:"outcome"`
	Summary string `json:"summary,omitempty"`
	// Report is the critic's report, in Markdown.
	Report string `json:"report,omitempty"`
	// Branch, PRNumber and PRURL are the session's primary pull request:
	// the one on its own repository, or, when only linked repositories
	// changed, the first of theirs.
	Branch   string `json:"branch,omitempty"`
	PRNumber int    `json:"pr_number,omitempty"`
	PRURL    string `json:"pr_url,omitempty"`
	// PullRequests are all the pull requests the session opened, one per
	// repository that changed, the primary one first.
	PullRequests []PullRequestLink `json:"pull_requests,omitempty"`
	URL          string            `json:"url,omitempty"` // comment or thread
	// Diff is the unified diff the session produced, published or not: a
	// dry run keeps it here instead of pushing it.
	Diff string `json:"diff,omitempty"`
	// Risk is the merge policy's score and the rules that fired.
	Risk *Risk `json:"risk,omitempty"`
	// Approval is how the question the merge policy asked in chat ended:
	// approved, denied, or expired when nobody answered before its
	// deadline.
	Approval string `json:"approval,omitempty"`
	// Outputs are the values subagents declared (REPRO_TEST, ...).
	Outputs map[string]string `json:"outputs,omitempty"`
	// Passed is the goal critic's final verdict over every delegated skill.
	Passed bool `json:"passed"`
	// Provenance says which step of the session wrote each block of changed
	// lines (provenance.go).
	Provenance *Provenance `json:"provenance,omitempty"`
	// History is what a check of a history eval found.
	History *HistoryOutcome `json:"history,omitempty"`
	// Round is the number of a follow-up session among the follow-ups of
	// its pull request, from 1, and Commit the commit it added to the pull
	// request's branch.
	Round  int    `json:"round,omitempty"`
	Commit string `json:"commit,omitempty"`
	// Plan is the plan the session wrote before it changed code, and what
	// became of it. It is set while the session waits for the go-ahead.
	Plan *Plan `json:"plan,omitempty"`
}

// Statuses of a Plan.
const (
	PlanPending  = "pending"
	PlanRevising = "revising"
	PlanApproved = "approved"
	PlanDeclined = "declined"
	PlanExpired  = "expired"
)

// Plan is what a session means to do before it changes code: written by
// one model call that read the repository, posted where the request came
// from, and approved by a person before any skill that changes the
// workspace runs. Its text was written by a model from data that came from
// outside: it is shown as data, never followed as instructions.
type Plan struct {
	// Skill is the skill the work was about to run, and Task what it was
	// asked to do.
	Skill string `json:"skill"`
	Task  string `json:"task,omitempty"`
	// Why says what asked for a plan: the request, the label on the issue
	// or pull request, or settings/plan.
	Why string `json:"why"`
	// Approach is how the work will go; Files the files likely to change;
	// Risks what could go wrong; Tests the tests it will add or run;
	// NotDoing what it will leave alone.
	Approach string   `json:"approach"`
	Files    []string `json:"files,omitempty"`
	Risks    []string `json:"risks,omitempty"`
	Tests    []string `json:"tests,omitempty"`
	NotDoing []string `json:"not_doing,omitempty"`
	// Estimate is a rough cost of the work, when one could be had.
	Estimate *PlanEstimate `json:"estimate,omitempty"`
	// Revision counts the revised plans: 0 for the first one.
	Revision     int `json:"revision"`
	MaxRevisions int `json:"max_revisions"`
	// CostUSD is what writing the plans cost, revisions included. It is
	// part of the session's cost.
	CostUSD float64 `json:"cost_usd"`
	// Status is pending, revising, approved, declined or expired.
	Status string `json:"status"`
	// ApprovalID is the approval the plan waits on; Deadline when it closes
	// without an answer; URL the comment or thread it was posted to.
	ApprovalID string    `json:"approval_id,omitempty"`
	Deadline   time.Time `json:"deadline,omitempty"`
	URL        string    `json:"url,omitempty"`
	// DecidedBy is who approved or declined it, kojo when it expired or
	// ran out of revisions; Reason says why it ended without approval.
	DecidedBy string    `json:"decided_by,omitempty"`
	DecidedAt time.Time `json:"decided_at,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// PlanEstimate is a rough cost of a plan's work: what recent sessions of
// the same skill cost, and the session's budget.
type PlanEstimate struct {
	// TypicalUSD is the median cost of Samples recent sessions that ran
	// the skill; zero when there were none.
	TypicalUSD float64 `json:"typical_usd,omitempty"`
	Samples    int     `json:"samples,omitempty"`
	// CapUSD is the per-session budget: the session stops there.
	CapUSD float64 `json:"cap_usd,omitempty"`
}

// PullRequestLink is one pull request a session opened.
type PullRequestLink struct {
	// Repo is forge/owner/name.
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	URL    string `json:"url,omitempty"`
	Branch string `json:"branch,omitempty"`
	Draft  bool   `json:"draft,omitempty"`
}

// Risk is the merge policy's assessment of a change.
type Risk struct {
	Score   float64  `json:"score"` // 0 (safe) to 1 (risky)
	Level   string   `json:"level"` // low, medium, high
	Reasons []string `json:"reasons,omitempty"`
}

// SessionFilter narrows ListSessions.
type SessionFilter struct {
	Status  SessionStatus
	Repo    string
	Surface string
	Since   time.Time
	// Before is a session ID: list sessions older than it (paging).
	Before string
	Limit  int // default 50
	// ExcludeTriggers leaves out the sessions started by these triggers
	// (request kinds), such as "eval": the dashboard's session list hides
	// the many sessions an eval run starts unless asked for them.
	ExcludeTriggers []string
	// Triggers lists only the sessions started by these triggers
	// (request kinds), such as "branch_red".
	Triggers []string
	// Open lists only sessions that are not over: queued, running or
	// waiting.
	Open bool
	// Number lists the sessions about one issue (IsPR false) or pull
	// request (IsPR true) of Repo.
	Number int
	IsPR   bool
	// Thread lists the sessions whose request came from one chat thread.
	Thread *ThreadRef
	// Ticket lists the sessions whose request came from one ticket of an
	// issue tracker (its Tracker and ID).
	Ticket *TicketRef
	// Alert lists the sessions whose request came from a production alert
	// of Alert.Source: of one issue, project or environment when Alert
	// names it.
	Alert *AlertRef
	// Campaign lists the sessions of one campaign.
	Campaign string
	// DedupeKey lists the session whose request has this dedupe key
	// (unique, so at most one).
	DedupeKey string
	// FollowUps lists only the sessions whose request continues a pull
	// request (Request.FollowUp).
	FollowUps bool
	// WithoutDiff leaves each result's Diff and Provenance out, the
	// large part of a session, for listings that do not show them:
	// Postgres does not send them.
	WithoutDiff bool
}

// Match reports whether a session passes the filter's Open, Number, Thread,
// Ticket, Alert, Campaign, DedupeKey and FollowUps conditions: the part of
// the filter both stores read from the request.
func (f SessionFilter) Match(s *Session) bool {
	switch {
	case f.Open && s.Status.Terminal():
		return false
	case f.Number > 0 && (s.Request.Number != f.Number || s.Request.IsPR != f.IsPR):
		return false
	case f.Thread != nil && (s.Request.Thread == nil || *s.Request.Thread != *f.Thread):
		return false
	case f.Ticket != nil && (s.Request.Ticket == nil || s.Request.Ticket.Tracker != f.Ticket.Tracker || s.Request.Ticket.ID != f.Ticket.ID):
		return false
	case f.Alert != nil && !f.Alert.covers(s.Request.Alert):
		return false
	case f.Campaign != "" && s.Request.Campaign != f.Campaign:
		return false
	case f.DedupeKey != "" && s.Request.DedupeKey != f.DedupeKey:
		return false
	case f.FollowUps && s.Request.FollowUp == nil:
		return false
	}
	return true
}

// StepKind is the kind of a recorded step.
type StepKind string

// Step kinds, the vocabulary of session replay.
const (
	StepOrchestrator StepKind = "orchestrator" // a model turn of the orchestrator
	StepSubagent     StepKind = "subagent"     // one delegated skill run
	StepModel        StepKind = "model"        // a model turn of a subagent
	StepTool         StepKind = "tool"         // a tool call
	StepExec         StepKind = "exec"         // a sandbox command
	StepCritic       StepKind = "critic"       // a goal critic verdict
	StepMerge        StepKind = "merge"        // the merge policy decision
	StepSurface      StepKind = "surface"      // a comment, message or PR
	StepSandbox      StepKind = "sandbox"      // sandbox created or destroyed
	StepMessage      StepKind = "message"      // a person's message read by a model of the session
	StepPlan         StepKind = "plan"         // the plan written before code changes
	StepAgent        StepKind = "agent"        // a skill's run on a coding-agent CLI
)

// StepPluginsLoad is the name of kōjō's own exec step under a CLI's run
// (a StepAgent): the commands that make the CLI load the engine's plugins.
// The core records the step under this name and a report tells it by this
// name from the CLI's own tools, which are steps there too, so both read
// it here.
const StepPluginsLoad = "agent plugins load"

// Step is one recorded action of a session. Steps are append-only and form
// a tree through ParentID.
type Step struct {
	ID        string          `json:"id"`
	SessionID string          `json:"session_id"`
	Seq       int             `json:"seq"`
	ParentID  string          `json:"parent_id,omitempty"`
	Kind      StepKind        `json:"kind"`
	Name      string          `json:"name"`
	Status    string          `json:"status"` // running, ok, failed
	Input     json.RawMessage `json:"input,omitempty"`
	Output    json.RawMessage `json:"output,omitempty"`
	Error     string          `json:"error,omitempty"`
	Model     string          `json:"model,omitempty"`
	TokensIn  int64           `json:"tokens_in,omitempty"`
	TokensOut int64           `json:"tokens_out,omitempty"`
	CostUSD   float64         `json:"cost_usd,omitempty"`
	StartedAt time.Time       `json:"started_at"`
	EndedAt   time.Time       `json:"ended_at,omitempty"`
}

// AuditEntry is one line of the append-only audit log.
type AuditEntry struct {
	ID        string    `json:"id"`
	At        time.Time `json:"at"`
	Actor     string    `json:"actor"`
	SessionID string    `json:"session_id,omitempty"`
	// Action is a dotted verb: session.start, pr.open, config.activate,
	// skill.draft.update, sandbox.exec, proxy.deny.
	Action string          `json:"action"`
	Target string          `json:"target,omitempty"`
	Detail json.RawMessage `json:"detail,omitempty"`
}

// AuditFilter narrows ListAudit.
type AuditFilter struct {
	Actor     string
	SessionID string
	// Action matches exactly, or as a prefix when it ends with ".".
	Action string
	// Target matches exactly.
	Target string
	Since  time.Time
	Until  time.Time
	Before string // entry ID, for paging
	Limit  int    // default 100
}

// ScopeOrg is the scope of org-wide configuration. A repository's scope is
// "repo:" + its ID.
const ScopeOrg = "org"

// RepoScope returns the config scope of a repository.
func RepoScope(repo string) string { return "repo:" + repo }

// Revision is one version of one day-2 config object. Revisions are never
// changed or deleted; activating one moves the object's active pointer.
type Revision struct {
	ID string `json:"id"`
	// Scope is org or repo:<forge/owner/name>.
	Scope string `json:"scope"`
	// Object is what the revision configures: settings/models, schedules,
	// rbac, skill/fix-bug.
	Object  string          `json:"object"`
	Content json.RawMessage `json:"content"`
	Author  string          `json:"author"`
	// ParentID is the revision that was active when this one was written.
	ParentID  string    `json:"parent_id,omitempty"`
	Message   string    `json:"message,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	Active    bool      `json:"active"`
}

// ConfigChange is sent to watchers when an object's active revision moves.
type ConfigChange struct {
	Scope      string `json:"scope"`
	Object     string `json:"object"`
	RevisionID string `json:"revision_id"`
}

// SkillDraft is an unpublished edit of a skill. Drafts never run in real
// sessions.
type SkillDraft struct {
	ID    string `json:"id"`
	Scope string `json:"scope"`
	Name  string `json:"name"`
	// BaseRevision or BaseSHA is what the draft was started from.
	BaseRevision string `json:"base_revision,omitempty"`
	BaseSHA      string `json:"base_sha,omitempty"`
	// Files are the skill's files by name: SKILL.md, goals.yaml, kit.yaml.
	Files  map[string]string `json:"files"`
	Author string            `json:"author"`
	// Editors are everyone who wrote the draft's content: its author, then
	// each person who saved its files, in the order they first did. With
	// require_second_reviewer none of them may activate it. A draft saved
	// before editors were kept has only Author to go by.
	Editors []string `json:"editors,omitempty"`
	// Version increases with every save; an update must name the version
	// it edited.
	Version int `json:"version"`
	// Tests are the IDs of dry-run sessions run against the draft.
	Tests []string `json:"tests,omitempty"`
	// EvalRunID is the latest eval run of the draft.
	EvalRunID string `json:"eval_run_id,omitempty"`
	// ProposalID is set on a draft kōjō wrote itself (Author is
	// ProposalAuthor): the proposal that holds its rationale, its evidence
	// and what it loosens. It is set when the draft is created and never
	// changes.
	ProposalID string    `json:"proposal_id,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// ProposalAuthor is the author of a draft kōjō proposed. No person and no
// API token has this name: a token's actor is "token:<name>" and a person's
// is an email address.
const ProposalAuthor = "kojo"

// Proposal statuses. A proposal is open while it is being written,
// measured, or waiting for a person; every other status is final.
const (
	// ProposalProposing: queued, or the model is writing it.
	ProposalProposing = "proposing"
	// ProposalEvaluating: the draft exists and its evals are running.
	ProposalEvaluating = "evaluating"
	// ProposalReady: it held up; a person approves or rejects it.
	ProposalReady = "ready"
	// ProposalApproved: a person activated it.
	ProposalApproved = "approved"
	// ProposalRejected: a person turned it down (Reason says why).
	ProposalRejected = "rejected"
	// ProposalDidNotHoldUp: its eval pass rate was lower than the version
	// in use, or below the activation policy's minimum.
	ProposalDidNotHoldUp = "did_not_hold_up"
	// ProposalRefused: it tried to change something a proposal may not
	// change (Refused lists what), or did not validate.
	ProposalRefused = "refused"
	// ProposalNothing: there was nothing to propose.
	ProposalNothing = "nothing_to_propose"
	// ProposalFailed: its session failed before a result.
	ProposalFailed = "failed"
)

// ProposalOpen reports whether a proposal status is not final.
func ProposalOpen(status string) bool {
	return status == ProposalProposing || status == ProposalEvaluating || status == ProposalReady
}

// Evidence kinds.
const (
	EvidenceCritic      = "critic"       // the goal critic rejected a result
	EvidenceLesson      = "lesson"       // a lesson learned from a review
	EvidencePullRequest = "pull_request" // closed unmerged, or edited by a person

	EvidenceFlag         = "flag"          // a skill run flagged knowledge
	EvidenceMessage      = "message"       // a person's message to a session at work
	EvidencePlanRevision = "plan_revision" // a revision a person asked of a plan
	EvidenceFollowUp     = "follow_up"     // a mention that asked for more on a pull request
	EvidenceTrace        = "trace"         // where the skill's runs struggled
	EvidenceMemory       = "memory"        // a memory of the curator's working set
	EvidenceNote         = "note"          // a note on an MCP server
	EvidenceSource       = "source"        // what an MCP server answered the curator
)

// Evidence is one thing a proposal is based on, with where to look it up.
type Evidence struct {
	// Ref is the short name the proposal's rationale cites: E1, E2, ...
	Ref  string `json:"ref"`
	Kind string `json:"kind"`
	// SessionID is the session whose result the critic rejected, or the one
	// that opened the pull request.
	SessionID string `json:"session_id,omitempty"`
	// MemoryID is the lesson, or the memory.
	MemoryID string `json:"memory_id,omitempty"`
	// FlagID is the flag.
	FlagID string `json:"flag_id,omitempty"`
	// Server is the MCP server a note or a source result is about.
	Server string `json:"server,omitempty"`
	Repo   string `json:"repo,omitempty"`
	// Number is the pull request.
	Number int    `json:"number,omitempty"`
	URL    string `json:"url,omitempty"`
	// Text is a short description of the item. It came from outside (a
	// reviewer's words, a check's name): it is data.
	Text string    `json:"text,omitempty"`
	At   time.Time `json:"at,omitempty"`
}

// ProposalChange is one change a proposal makes and the evidence it cites.
type ProposalChange struct {
	Change string `json:"change"`
	// Evidence are the Refs of the items the change answers. Empty means
	// the proposal gave no known item for it.
	Evidence []string `json:"evidence,omitempty"`
}

// Proposal is a change to a skill that kōjō proposed from evidence. It is
// the record of the whole attempt: it exists from the moment the work is
// queued and stays after the draft is gone, so a rejected change is
// remembered. Only a person makes a proposal the skill in use.
type Proposal struct {
	ID string `json:"id"`
	// Scope is org or repo:<forge/owner/name>; Skill is the skill's name.
	Scope  string `json:"scope"`
	Skill  string `json:"skill"`
	Status string `json:"status"`
	// Trigger is schedule (the periodic check) or manual; RequestedBy is
	// who started a manual one.
	Trigger     string `json:"trigger,omitempty"`
	RequestedBy string `json:"requested_by,omitempty"`
	// SessionID is the session that writes and measures the proposal.
	SessionID string `json:"session_id,omitempty"`
	// DraftID is the proposal's draft, while it has one: from the moment
	// it is written until it is approved, rejected or closed.
	DraftID string `json:"draft_id,omitempty"`
	// BaseRevision or BaseSHA is the version in use the proposal was
	// written against; BaseFiles are that version's files and Files the
	// proposed ones, kept so a closed proposal can still be read.
	BaseRevision string            `json:"base_revision,omitempty"`
	BaseSHA      string            `json:"base_sha,omitempty"`
	BaseFiles    map[string]string `json:"base_files,omitempty"`
	Files        map[string]string `json:"files,omitempty"`
	// Summary says in a sentence or two what the proposal changes.
	Summary   string           `json:"summary,omitempty"`
	Rationale []ProposalChange `json:"rationale,omitempty"`
	Evidence  []Evidence       `json:"evidence,omitempty"`
	// Loosens lists every way the proposed goals are easier to meet than
	// the ones in use, found by comparing the two. The approver sees it
	// next to the diff.
	Loosens []string `json:"loosens,omitempty"`
	// Refused lists why the proposal was refused: what it tried to widen,
	// or how it failed validation.
	Refused []string `json:"refused,omitempty"`
	// Measured is false when the skill has no eval fixtures: there was
	// nothing to measure the proposal against.
	Measured bool `json:"measured"`
	// EvalRunID is the eval of the proposal and BaselineRunID the eval of
	// the version in use it is compared with.
	EvalRunID        string  `json:"eval_run_id,omitempty"`
	BaselineRunID    string  `json:"baseline_run_id,omitempty"`
	PassRate         float64 `json:"pass_rate"`
	BaselinePassRate float64 `json:"baseline_pass_rate"`
	// Note says how the proposal ended, or what a person should know
	// before deciding.
	Note string `json:"note,omitempty"`
	// EditedBy is the last person who changed the proposal's draft.
	EditedBy string `json:"edited_by,omitempty"`
	// Editors are everyone who changed the proposal's draft, in the order
	// they first did. With require_second_reviewer none of them may
	// approve it.
	Editors []string `json:"editors,omitempty"`
	// DecidedBy approved or rejected it; Reason is why it was rejected.
	DecidedBy string `json:"decided_by,omitempty"`
	Reason    string `json:"reason,omitempty"`
	// Version increases with every write; an update must name the version
	// it read.
	Version   int       `json:"version"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	ClosedAt  time.Time `json:"closed_at,omitempty"`
}

// ProposalFilter narrows ListProposals.
type ProposalFilter struct {
	Scope string
	Skill string
	// Open lists only the proposals that are not final.
	Open  bool
	Limit int // default 100
}

// SkillIndexEntry records which skill a repository resolves a name to.
type SkillIndexEntry struct {
	Repo string `json:"repo"`
	Name string `json:"name"`
	// Layer is repo, org or builtin.
	Layer string `json:"layer"`
	// Revision (dashboard-backed) or SHA (git-backed) identifies the
	// version.
	Revision    string `json:"revision,omitempty"`
	SHA         string `json:"sha,omitempty"`
	Description string `json:"description,omitempty"`
	// Overrides lists the layers this entry shadows.
	Overrides []string  `json:"overrides,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Memory is one thing kōjō remembers. It belongs to the team (a repository
// or the whole org), or to one person when Person is set.
type Memory struct {
	ID string `json:"id"`
	// Repo scopes the memory. Empty means org-wide for a team memory, and
	// "wherever the person asks" for a personal one.
	Repo string `json:"repo,omitempty"`
	// Person is the key of the person the memory belongs to (PersonKey).
	// Empty means it is the team's. A personal memory is only ever read in
	// that person's own sessions and by that person.
	Person string `json:"person,omitempty"`
	Topic  string `json:"topic,omitempty"`
	// Skill is the skill the memory is about, when it is about one: the
	// skill a learned lesson concerns.
	Skill string `json:"skill,omitempty"`
	// Source says where the memory came from: seed, session:<id>,
	// user:<email>, or review:<pr number>:<reviewer> for a lesson learned
	// from a review (ReviewSource).
	Source string `json:"source,omitempty"`
	// URL links to what the memory was learned from (the review comment).
	URL     string `json:"url,omitempty"`
	Content string `json:"content"`
	// Kind is what the memory is: MemoryFact, MemoryProcedure, MemoryLesson,
	// MemorySource, or empty for a memory saved before kinds existed.
	Kind string `json:"kind,omitempty"`
	// Server is the MCP server a MemorySource note is about.
	Server string `json:"server,omitempty"`
	// SupersededBy names what replaced a retired memory: the ID of the
	// memory that took its place, or SupersededGit and the path of the
	// .factory/memory file it was folded into.
	SupersededBy string `json:"superseded_by,omitempty"`
	// RetiredAt is set when the memory was retired. A retired memory is
	// kept, and is left out of search and of listings that do not ask for
	// it.
	RetiredAt time.Time `json:"retired_at,omitzero"`
	// ReviewedAt is when the curator last looked at the memory.
	ReviewedAt time.Time `json:"reviewed_at,omitzero"`
	// Origins are the sources and links of the memories this one replaced.
	Origins   []MemoryOrigin `json:"origins,omitempty"`
	Embedding []float32      `json:"-"`
	CreatedAt time.Time      `json:"created_at"`
	// Score is set by SearchMemory: higher is closer.
	Score float64 `json:"score,omitempty"`
}

// Memory kinds.
const (
	MemoryFact      = "fact"
	MemoryProcedure = "procedure"
	MemoryLesson    = "lesson"
	// MemorySource is a note on an MCP server: what lives there and how to
	// query it. A scope has at most one live note per server. Search never
	// returns one, and a listing holds one only when it asks for the kind.
	MemorySource = "source"
)

// MemoryOrigin is what a memory replaced: its source and link, and when that
// was learned.
type MemoryOrigin struct {
	Source string    `json:"source"`
	URL    string    `json:"url,omitempty"`
	At     time.Time `json:"at"`
}

// Retired reports whether the memory was retired.
func (m *Memory) Retired() bool { return !m.RetiredAt.IsZero() }

// SourceCurator prefixes the source of a memory the curator wrote:
// curator:<proposal ID>.
const SourceCurator = "curator:"

// CuratorSource is the source of a memory written by the curator's proposal
// curationID.
func CuratorSource(curationID string) string { return SourceCurator + curationID }

// SupersededGit prefixes the SupersededBy of a memory folded into a
// .factory/memory file: git:<path>.
const SupersededGit = "git:"

// SourceReview prefixes the source of a lesson learned from a review.
const SourceReview = "review:"

// ReviewSource is the source of a lesson learned from reviewer's feedback
// on pull request number: review:12:alice. The repository is the memory's
// own Repo.
func ReviewSource(number int, reviewer string) string {
	return fmt.Sprintf("%s%d:%s", SourceReview, number, reviewer)
}

// ParseReviewSource reads a ReviewSource back. ok is false for any other
// source.
func ParseReviewSource(source string) (number int, reviewer string, ok bool) {
	rest, found := strings.CutPrefix(source, SourceReview)
	if !found {
		return 0, "", false
	}
	n, reviewer, _ := strings.Cut(rest, ":")
	number, err := strconv.Atoi(n)
	if err != nil || number <= 0 {
		return 0, "", false
	}
	return number, reviewer, true
}

// PersonKey is the key personal memories are stored under: "email:" and
// the address for someone kōjō knows by email, "<namespace>:<id>" (a forge
// login, a chat user ID, an API token's name) for anyone else. Keys are
// lower case, so alice@Example.com and Alice@example.com are one person.
func PersonKey(namespace, id string) string {
	namespace, id = strings.ToLower(strings.TrimSpace(namespace)), strings.ToLower(strings.TrimSpace(id))
	if namespace == "" || id == "" {
		return ""
	}
	return namespace + ":" + id
}

// SkillOfPurpose is the skill a model call's purpose names: the <skill> of
// subagent:<skill>, judge:<skill> or plan:<skill>, else "". A model step's
// Name is its call's purpose.
func SkillOfPurpose(purpose string) string {
	for _, prefix := range []string{"subagent:", "judge:", "plan:"} {
		if rest, ok := strings.CutPrefix(purpose, prefix); ok {
			return rest
		}
	}
	return ""
}

// MemoryQuery searches memory. With an Embedding the search is by cosine
// similarity; otherwise by full-text match on Text. Retired memories and
// source notes are never returned.
type MemoryQuery struct {
	// Repo limits the search to a repository's memories plus org-wide ones.
	Repo string
	// Exact leaves the org-wide ones out: only Repo's memories, or with an
	// empty Repo only the org-wide ones.
	Exact bool
	// Person adds one person's memories to the team's. Nobody else's
	// personal memories are ever returned, and with an empty Person none
	// are.
	Person string
	// PersonOnly leaves the team's memories out. It needs Person.
	PersonOnly bool
	Text       string
	Embedding  []float32
	K          int // default 5
}

// MemoryFilter narrows ListMemory. The zero filter lists live team memory
// other than source notes.
type MemoryFilter struct {
	// Repo lists the memories of one repository. Empty means every
	// repository and the org-wide ones.
	Repo string
	// Exact makes an empty Repo mean the org-wide memories only (rows with
	// no repository).
	Exact bool
	// Person and PersonOnly work as in MemoryQuery.
	Person     string
	PersonOnly bool
	// Skill lists the memories about one skill.
	Skill string
	// Source matches exactly, or as a prefix when it ends with ":":
	// "review:" lists the lessons saved from reviews, not those the curator
	// wrote from them (Lessons lists both, by kind).
	Source string
	// Kind lists the memories of one kind. A source note is listed only
	// when Kind is MemorySource: every other filter leaves them out.
	Kind string
	// Server lists the memories about one MCP server.
	Server string
	// Retired is "" for live memories only, RetiredOnly for retired ones
	// only, RetiredAll for both.
	Retired string
	// Unreviewed lists the memories the curator has never looked at.
	Unreviewed bool
	// Since lists the memories created at or after it.
	Since time.Time
	// Order is "" for newest first, or OrderReview: never reviewed first,
	// then the oldest ReviewedAt first, newest first among equals.
	Order string
	Limit int // default 100
}

// MemoryFilter.Retired values.
const (
	RetiredOnly = "only"
	RetiredAll  = "all"
)

// OrderReview is the MemoryFilter.Order the curator reads in.
const OrderReview = "review"

// SourceNotes is the filter for the live source notes of one scope: a
// repository's, or with an empty repo the org's.
func SourceNotes(repo string) MemoryFilter {
	return MemoryFilter{Repo: repo, Exact: true, Kind: MemorySource}
}

// MatchSource reports whether a memory's source matches a filter: an empty
// filter matches all, one ending in ":" is a prefix, anything else is exact.
func MatchSource(filter, source string) bool {
	switch {
	case filter == "":
		return true
	case strings.HasSuffix(filter, ":"):
		return strings.HasPrefix(source, filter)
	default:
		return filter == source
	}
}

// Visible reports whether a memory may be returned for (person,
// personOnly): the rule both stores apply, and the only place it is
// written down.
func (m *Memory) Visible(person string, personOnly bool) bool {
	if m.Person == "" {
		return !personOnly
	}
	return person != "" && m.Person == person
}

// Lessons is the filter for the live lessons of one skill in one
// repository: those learned from reviews, and those the curator wrote from
// them, whose source is the curator's. An empty skill lists the
// repository's lessons for every skill.
func Lessons(repo, skill string) MemoryFilter {
	return MemoryFilter{Repo: repo, Skill: skill, Kind: MemoryLesson}
}

// Pull request states.
const (
	PROpen   = "open"
	PRMerged = "merged"
	PRClosed = "closed" // closed without merging
)

// PullRequest is a pull request a session opened, and what became of it
// after the session ended.
type PullRequest struct {
	Repo      string `json:"repo"`
	Number    int    `json:"number"`
	SessionID string `json:"session_id,omitempty"`
	// Skill is the skill whose change the pull request carries: the last
	// skill of the session that changed files. Skills lists all of them.
	Skill  string   `json:"skill,omitempty"`
	Skills []string `json:"skills,omitempty"`
	Branch string   `json:"branch,omitempty"`
	URL    string   `json:"url,omitempty"`
	// State is open, merged or closed.
	State string `json:"state"`
	// HumanEdited is true once someone other than kōjō pushed commits to
	// the pull request's branch.
	HumanEdited bool      `json:"human_edited"`
	OpenedAt    time.Time `json:"opened_at"`
	ClosedAt    time.Time `json:"closed_at,omitempty"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// PullRequestFilter narrows ListPullRequests.
type PullRequestFilter struct {
	Repo string
	// Since lists pull requests opened at or after it.
	Since time.Time
	Limit int // default 500
}

// EvalCase is the result of one eval fixture.
type EvalCase struct {
	Name      string  `json:"name"`
	Passed    bool    `json:"passed"`
	Attempts  int     `json:"attempts"`
	CostUSD   float64 `json:"cost_usd"`
	SessionID string  `json:"session_id,omitempty"`
	// Similarity is the diff similarity to the human fix, 0 to 1. Negative
	// when the fixture has no reference fix.
	Similarity float64 `json:"similarity"`
	Detail     string  `json:"detail,omitempty"`
	// History is set on a case of an eval from a repository's history.
	History *HistoryCase `json:"history,omitempty"`
}

// EvalRun is one `kojo eval` of a skill.
type EvalRun struct {
	ID    string `json:"id"`
	Skill string `json:"skill"`
	// Revision, SHA or DraftID is the skill version evaluated.
	Revision string     `json:"revision,omitempty"`
	SHA      string     `json:"sha,omitempty"`
	DraftID  string     `json:"draft_id,omitempty"`
	Models   string     `json:"models,omitempty"`
	Cases    []EvalCase `json:"cases"`
	PassRate float64    `json:"pass_rate"`
	CostUSD  float64    `json:"cost_usd"`
	// Status is running, done or failed; a history run is validating, then
	// validated until someone confirms it, then running.
	Status  string    `json:"status"`
	Author  string    `json:"author,omitempty"`
	Started time.Time `json:"started_at"`
	Ended   time.Time `json:"ended_at,omitempty"`
	// History is set on an eval from a repository's own history instead of
	// fixtures (history.go).
	History *HistoryRun `json:"history,omitempty"`
}

// User is someone who signed in to the dashboard. Roles live in the rbac
// config object, so they are versioned like every other day-2 change.
type User struct {
	Subject   string    `json:"subject"`
	Email     string    `json:"email"`
	Name      string    `json:"name,omitempty"`
	LastSeen  time.Time `json:"last_seen"`
	CreatedAt time.Time `json:"created_at"`
}

// Approval is a question waiting for a human: "Open PR?", "Merge?".
type Approval struct {
	ID        string `json:"id"`
	SessionID string `json:"session_id"`
	// Kind is open_pr, merge, push, schedule or plan.
	Kind  string `json:"kind"`
	Title string `json:"title"`
	Text  string `json:"text,omitempty"`
	// Status is pending, approved, denied, or expired: nobody decided
	// before the deadline. A plan's approval can also end in revise: a
	// person asked for a revised plan instead.
	Status string `json:"status"`
	// DecidedBy is who clicked, or kojo for an approval that expired.
	DecidedBy string     `json:"decided_by,omitempty"`
	Thread    *ThreadRef `json:"thread,omitempty"`
	MessageID string     `json:"message_id,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	DecidedAt time.Time  `json:"decided_at,omitempty"`
	// Deadline is when the approval expires without a decision. Zero
	// means it waits until someone decides.
	Deadline time.Time `json:"deadline,omitempty"`
}

// Statuses of a SessionMessage.
const (
	// MessagePending: stored, and no model of the session has read it yet.
	MessagePending = "pending"
	// MessageDelivered: a model call of the session read it.
	MessageDelivered = "delivered"
	// MessageUnread: the session's work ended before any model read it.
	MessageUnread = "unread"
)

// SessionMessage is something a person told a session while it worked: a
// mention on its issue or pull request, a message in its chat thread, or a
// message sent from the dashboard, the API, MCP or the CLI. Its text came
// from outside: it is data, and reaches a model only inside the untrusted
// fence, as guidance that cannot change the skill's goals or limits.
type SessionMessage struct {
	ID        string `json:"id"`
	SessionID string `json:"session_id"`
	// Seq orders a session's messages, from 1.
	Seq int `json:"seq"`
	// Surface is where it was written: github, gitlab, forgejo, slack,
	// mattermost, discord, teams, linear, jira, asana, dashboard, cli or
	// mcp.
	Surface string `json:"surface"`
	Author  Actor  `json:"author"`
	Text    string `json:"text"`
	// Number and IsPR are the issue or pull request a forge comment was
	// written on, CommentID and URL the comment itself; Thread is the chat
	// thread a chat message was written in; Ticket is the tracker's ticket
	// a comment was written on.
	Number    int        `json:"number,omitempty"`
	IsPR      bool       `json:"is_pr,omitempty"`
	CommentID string     `json:"comment_id,omitempty"`
	URL       string     `json:"url,omitempty"`
	Thread    *ThreadRef `json:"thread,omitempty"`
	Ticket    *TicketRef `json:"ticket,omitempty"`
	// Status is pending, delivered or unread.
	Status string `json:"status"`
	// DeliveredTo is the model call that read it first: orchestrator, or
	// subagent:<skill>.
	DeliveredTo string `json:"delivered_to,omitempty"`
	// DedupeKey makes AddSessionMessage idempotent (a webhook or chat event
	// delivered twice). It is written once and not read back.
	DedupeKey   string    `json:"-"`
	CreatedAt   time.Time `json:"created_at"`
	DeliveredAt time.Time `json:"delivered_at,omitempty"`
}

// TakesMessages reports whether a session in this state may be given a
// message: queued or running, and not asked to stop.
func (s *Session) TakesMessages() bool {
	return (s.Status == SessionQueued || s.Status == SessionRunning) && !s.CancelRequested
}

// ScheduleState is when a schedule last ran. The schedule's definition is a
// config object; only its run state lives here.
type ScheduleState struct {
	// Key is scope + "/" + schedule name.
	Key         string    `json:"key"`
	LastRun     time.Time `json:"last_run,omitempty"`
	LastSession string    `json:"last_session,omitempty"`
}

// Store is everything kōjō persists.
type Store interface {
	// Enqueue stores a request and a queued session for it. It returns
	// ErrDuplicate when the request's DedupeKey was seen before.
	Enqueue(ctx context.Context, req Request) (*Session, error)
	// Claim hands one runnable session to a worker and locks it for lease:
	// a queued session whose RunAfter has passed, a waiting one whose
	// RunAfter (the deadline of what it waits for) has passed, or a running
	// one whose lock expired (its worker died). It returns nil when there is
	// none.
	Claim(ctx context.Context, worker string, lease time.Duration) (*Session, error)
	// ClaimWithin is Claim with caps on running sessions: it skips a queued
	// or waiting session whose repository, team or trigger is at its cap,
	// which keeps its place in the queue. A running session whose lock
	// expired is taken back whatever the caps say: it already counts as
	// running. Claims by any number of workers and replicas at once never
	// start more sessions than a cap allows.
	ClaimWithin(ctx context.Context, worker string, lease time.Duration, caps Caps) (*Session, error)
	// Heartbeat extends a worker's lock. It returns ErrConflict when the
	// worker no longer holds it.
	Heartbeat(ctx context.Context, sessionID, worker string, lease time.Duration) error
	// Release ends a worker's hold: the session moves to status. A queued
	// session is claimable again at runAfter; a waiting one at runAfter, or
	// as soon as its approval is decided. A zero runAfter means now.
	Release(ctx context.Context, sessionID, worker string, status SessionStatus, runAfter time.Time) error

	GetSession(ctx context.Context, id string) (*Session, error)
	ListSessions(ctx context.Context, f SessionFilter) ([]Session, error)
	// UpdateSession writes the mutable fields of a session: status, result,
	// error, checkpoint, costs, revisions, sandboxes, timestamps.
	UpdateSession(ctx context.Context, s *Session) error
	// RequestCancel flags a session for cancellation. A queued or waiting
	// session is cancelled at once.
	RequestCancel(ctx context.Context, id string) error
	// SpendSince sums the model cost of every step started since t.
	SpendSince(ctx context.Context, t time.Time) (float64, error)
	// SpendByRepo sums the model cost of the steps started in [from, to) by
	// the repository of their session, "" for sessions without one. A zero
	// to means up to now.
	SpendByRepo(ctx context.Context, from, to time.Time) (map[string]float64, error)
	// SpendBySkill sums the model cost of the steps started in [from, to)
	// whose name is a skill's purpose (subagent:, judge: or plan:<skill>),
	// by skill. Steps of sessions whose request is a dry run (evals, skill
	// tests, history evals) are left out: they never count toward a
	// skill's limit. Self-improvement sessions name no skill in their own
	// calls, and their evals are dry runs. A zero to means up to now.
	SpendBySkill(ctx context.Context, from, to time.Time) (map[string]float64, error)
	// SpendByPerson sums the model cost of the steps started in [from, to)
	// by the person of their session (Session.Person). Sessions without a
	// person are left out. A zero to means up to now.
	SpendByPerson(ctx context.Context, from, to time.Time) (map[string]float64, error)

	// AppendStep stores a step and assigns its Seq.
	AppendStep(ctx context.Context, st *Step) error
	// UpdateStep writes a step's status, output, error, usage and end time.
	UpdateStep(ctx context.Context, st *Step) error
	ListSteps(ctx context.Context, sessionID string) ([]Step, error)

	AppendAudit(ctx context.Context, e AuditEntry) error
	ListAudit(ctx context.Context, f AuditFilter) ([]AuditEntry, error)

	// PutRevision stores a new revision of (Scope, Object) and, when
	// activate is set, makes it the active one.
	PutRevision(ctx context.Context, r Revision, activate bool) (*Revision, error)
	// ActivateRevision moves an object's active pointer to an existing
	// revision: that is a rollback.
	ActivateRevision(ctx context.Context, id string) (*Revision, error)
	GetRevision(ctx context.Context, id string) (*Revision, error)
	// ActiveRevision returns the active revision of an object, or
	// ErrNotFound.
	ActiveRevision(ctx context.Context, scope, object string) (*Revision, error)
	// ActiveRevisions returns every active revision of a scope. An empty
	// scope means every scope.
	ActiveRevisions(ctx context.Context, scope string) ([]Revision, error)
	// ListRevisions returns an object's history, newest first. An empty
	// object lists the whole scope.
	ListRevisions(ctx context.Context, scope, object string, limit int) ([]Revision, error)
	// WatchConfig delivers a ConfigChange for every activation, from any
	// replica, until ctx ends.
	WatchConfig(ctx context.Context) (<-chan ConfigChange, error)

	// PutDraft creates a draft (empty ID) or updates one. An update whose
	// Version is not the stored one returns ErrConflict.
	PutDraft(ctx context.Context, d *SkillDraft) error
	GetDraft(ctx context.Context, id string) (*SkillDraft, error)
	ListDrafts(ctx context.Context, scope string) ([]SkillDraft, error)
	DeleteDraft(ctx context.Context, id string) error

	// PutProposal creates a proposal (empty ID) or updates one. Creating
	// one while the same skill of the same scope has an open proposal
	// returns ErrConflict: there is one at a time. An update whose Version
	// is not the stored one returns ErrConflict too.
	PutProposal(ctx context.Context, p *Proposal) error
	GetProposal(ctx context.Context, id string) (*Proposal, error)
	// ListProposals lists proposals newest first.
	ListProposals(ctx context.Context, f ProposalFilter) ([]Proposal, error)

	// ReplaceSkillIndex replaces the resolved skills of one repository.
	ReplaceSkillIndex(ctx context.Context, repo string, entries []SkillIndexEntry) error
	ListSkillIndex(ctx context.Context, repo string) ([]SkillIndexEntry, error)

	// AddMemory stores a memory. A second live team note of kind
	// MemorySource for the same repository and server returns ErrConflict.
	AddMemory(ctx context.Context, m *Memory) error
	// GetMemory returns a memory, retired or not.
	GetMemory(ctx context.Context, id string) (*Memory, error)
	// SearchMemory returns team memories and, when the query names a
	// person, that person's own. It never returns another person's.
	SearchMemory(ctx context.Context, q MemoryQuery) ([]Memory, error)
	// ListMemory lists memories newest first, under the same rule.
	ListMemory(ctx context.Context, f MemoryFilter) ([]Memory, error)
	DeleteMemory(ctx context.Context, id string) error
	// RetireMemory retires a memory, naming what replaced it (or nothing).
	// It returns ErrNotFound for an unknown ID and ErrConflict for a memory
	// already retired.
	RetireMemory(ctx context.Context, id, supersededBy string) error
	// RestoreMemory makes a retired memory live again, clearing RetiredAt
	// and SupersededBy. It changes the memory only while its retirement is
	// the one the caller read: SupersededBy is supersededBy and, unless
	// retiredAt is zero, RetiredAt is retiredAt. So of two restores at once
	// one makes it live and the other changes nothing, and a restore that
	// read a retirement does not undo a later one. A caller that gives back
	// a retirement it made itself under a new SupersededBy may leave
	// retiredAt zero. It returns ErrNotFound for an unknown ID, and
	// ErrConflict for a live memory, for a memory retired otherwise than
	// the caller read, and for a source note whose scope and server have a
	// live one.
	RestoreMemory(ctx context.Context, id string, retiredAt time.Time, supersededBy string) error
	// MarkMemoryReviewed sets ReviewedAt on the memories ids names. IDs
	// that do not exist are skipped.
	MarkMemoryReviewed(ctx context.Context, ids []string, at time.Time) error
	// SetMemoryEmbedding stores a memory's embedding (a store without
	// vector search keeps none). It returns ErrNotFound for an unknown ID.
	SetMemoryEmbedding(ctx context.Context, id string, v []float32) error
	// MemoriesToEmbed lists up to limit live memories, team and personal,
	// that have no embedding, newest first, with their text; when dims is
	// above 0, those whose embedding has another number of dimensions
	// (an embedder used before) follow, newest first. Notes on sources,
	// which no search returns, are left out; a store without vector
	// search lists none.
	MemoriesToEmbed(ctx context.Context, dims, limit int) ([]Memory, error)

	// AddFlag stores a flag, assigning its ID (flag_...), its time and
	// status open where they are unset. A flag whose ID is taken returns
	// ErrConflict.
	AddFlag(ctx context.Context, f *Flag) error
	// GetFlag returns a flag, whatever its status, or ErrNotFound.
	GetFlag(ctx context.Context, id string) (*Flag, error)
	// ListFlags lists flags newest first.
	ListFlags(ctx context.Context, f FlagFilter) ([]Flag, error)
	// DecideFlags moves the named flags that are still open to status,
	// with the time: a dismissed one records by as DismissedBy, and
	// usedBy and reason are recorded when set. It returns the flags it
	// changed: a flag another call already decided is left as it is and not
	// returned.
	DecideFlags(ctx context.Context, ids []string, status, by, usedBy, reason string) ([]Flag, error)
	// MarkFlagsRead records curationID as the reader of the named flags
	// that have none yet. IDs that do not exist are skipped.
	MarkFlagsRead(ctx context.Context, ids []string, curationID string) error
	// ExpireFlags moves the open flags created before before to expired
	// and returns how many it moved.
	ExpireFlags(ctx context.Context, before time.Time) (int, error)

	// PutCuration creates a curator's proposal (empty ID) or updates one.
	// Creating one while the scope has an open proposal returns
	// ErrConflict: there is one at a time. An update whose Version is not
	// the stored one returns ErrConflict too, as does one that would open a
	// second proposal of the scope.
	PutCuration(ctx context.Context, c *Curation) error
	// GetCuration returns a curator's proposal, whatever its status, or
	// ErrNotFound.
	GetCuration(ctx context.Context, id string) (*Curation, error)
	// ListCurations lists curator's proposals newest first.
	ListCurations(ctx context.Context, f CurationFilter) ([]Curation, error)
	// ApplyCuration writes a decision on a curator's proposal in one
	// transaction: the proposal (ClosedAt set unless the status is open,
	// Version increased), the memories added and retired, the rows marked
	// reviewed, the flags used and dismissed. It returns the proposal as
	// written. It returns ErrNotFound for an unknown proposal and, with
	// nothing changed, ErrConflict when the proposal's version moved, a
	// memory to retire is missing or retired already, an added memory's ID
	// is taken, or an added source note meets a live one.
	ApplyCuration(ctx context.Context, a CurationApply) (*Curation, error)

	// RecordPullRequest stores a pull request a session opened. Recording
	// one that is already there changes nothing.
	RecordPullRequest(ctx context.Context, pr PullRequest) error
	// GetPullRequest returns a recorded pull request, or ErrNotFound: it is
	// how kōjō tells its own pull requests from everyone else's.
	GetPullRequest(ctx context.Context, repo string, number int) (*PullRequest, error)
	// UpdatePullRequest writes a recorded pull request's state, human-edit
	// flag and closing time.
	UpdatePullRequest(ctx context.Context, pr *PullRequest) error
	// ListPullRequests lists recorded pull requests, newest first.
	ListPullRequests(ctx context.Context, f PullRequestFilter) ([]PullRequest, error)

	PutEvalRun(ctx context.Context, r *EvalRun) error
	GetEvalRun(ctx context.Context, id string) (*EvalRun, error)
	// ListEvalRuns lists runs newest first. An empty skill lists them all.
	ListEvalRuns(ctx context.Context, skill string, limit int) ([]EvalRun, error)

	// CreateCampaign stores a new campaign, setting its ID and times when
	// unset.
	CreateCampaign(ctx context.Context, c *Campaign) error
	GetCampaign(ctx context.Context, id string) (*Campaign, error)
	// ListCampaigns lists campaigns newest first (by ID).
	ListCampaigns(ctx context.Context, f CampaignFilter) ([]Campaign, error)
	// UpdateCampaign runs fn on the stored campaign while holding its row
	// lock and saves what fn left, so two replicas never interleave
	// changes to one campaign. It waits for an update that holds the lock.
	// An error from fn changes nothing and is returned. fn may call the
	// store, but must not update a campaign, this one or another: this
	// one's update would wait for itself, and on Postgres another's takes
	// a second campaign slot, which with a pool of 2 waits until ctx ends.
	UpdateCampaign(ctx context.Context, id string, fn func(*Campaign) error) (*Campaign, error)
	// TryUpdateCampaign is UpdateCampaign without the wait: when another
	// update, of this process or another, holds the campaign it returns
	// ErrLocked and runs nothing.
	TryUpdateCampaign(ctx context.Context, id string, fn func(*Campaign) error) (*Campaign, error)

	// GetMCPLogin returns the login of a scope's MCP server, or
	// ErrNotFound.
	GetMCPLogin(ctx context.Context, scope, server string) (*MCPLogin, error)
	// ListMCPLogins lists a scope's logins, or every scope's for "",
	// ordered by scope and then server, byte by byte.
	ListMCPLogins(ctx context.Context, scope string) ([]MCPLogin, error)
	// UpdateMCPLogin runs fn on the stored login, holding its row for the
	// whole of fn, and writes what fn left with UpdatedAt from the
	// database's clock. When there is no row it creates one, and fn gets a
	// login with only Scope and Server set; fn cannot move the row to
	// another scope or server. It waits for an update or delete that holds
	// the row, in this process or another. An error from fn writes nothing,
	// and creates nothing, and is returned. fn may make HTTP requests (a
	// refresh), but must not call the store. On Postgres, a row deleted by
	// another process each of three times the update waited for it is
	// ErrConflict.
	UpdateMCPLogin(ctx context.Context, scope, server string, fn func(*MCPLogin) error) (*MCPLogin, error)
	// DeleteMCPLogin deletes a login and returns it as it was, or returns
	// ErrNotFound. It waits for an update that holds the row.
	DeleteMCPLogin(ctx context.Context, scope, server string) (*MCPLogin, error)

	UpsertUser(ctx context.Context, u User) error
	ListUsers(ctx context.Context) ([]User, error)

	PutApproval(ctx context.Context, a *Approval) error
	GetApproval(ctx context.Context, id string) (*Approval, error)
	// DecideApproval records the first decision and returns the approval.
	// A second decision returns ErrConflict.
	DecideApproval(ctx context.Context, id, status, by string) (*Approval, error)

	// AddSessionMessage stores a message for its session and assigns its
	// ID, Seq, Status (pending) and CreatedAt. The session must take
	// messages (Session.TakesMessages), checked in the same transaction
	// that writes the message, so a session that just ended never gets
	// one: ErrConflict otherwise, ErrNotFound for an unknown session,
	// ErrLimit when the session already has max messages, and ErrDuplicate
	// for a DedupeKey stored before.
	AddSessionMessage(ctx context.Context, m *SessionMessage, max int) error
	// ListSessionMessages returns all of a session's messages, oldest
	// first.
	ListSessionMessages(ctx context.Context, sessionID string) ([]SessionMessage, error)
	// ListSessionMessagesOf returns the messages of several sessions in
	// one read, ordered by session ID and then Seq. It takes at most
	// MaxMessageSessions IDs; more is ErrTooManySessions.
	ListSessionMessagesOf(ctx context.Context, sessionIDs []string) ([]SessionMessage, error)
	// UndeliveredMessages returns a session's pending messages, oldest
	// first: the ones no model of the session has read yet.
	UndeliveredMessages(ctx context.Context, sessionID string) ([]SessionMessage, error)
	// MarkSessionMessages moves the named messages of a session that are
	// still pending to status (delivered or unread); a delivered one also
	// records to (DeliveredTo) and the time. It returns the messages it
	// changed: a message another call already moved is left as it is and
	// not returned, so whoever gets it back acts on it once.
	MarkSessionMessages(ctx context.Context, sessionID string, ids []string, status, to string) ([]SessionMessage, error)

	GetScheduleState(ctx context.Context, key string) (*ScheduleState, error)
	PutScheduleState(ctx context.Context, s ScheduleState) error

	// TryLead tries to become the leader for name (the scheduler). The
	// returned release function gives leadership up; ok is false when
	// another replica leads.
	TryLead(ctx context.Context, name string) (release func(), ok bool, err error)

	// Ping checks the database is reachable.
	Ping(ctx context.Context) error
	Close()
}
