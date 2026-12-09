package store

import (
	"errors"
	"fmt"
	"time"
)

// Flag statuses. A flag is open until a proposal uses it, someone dismisses
// it, or it expires.
const (
	FlagOpen      = "open"
	FlagUsed      = "used"
	FlagDismissed = "dismissed"
	FlagExpired   = "expired"
)

// FlagKinds are what a flag says of the knowledge it names.
var FlagKinds = []string{"missing", "wrong", "outdated"}

// What a flag is about.
const (
	FlagAboutSkill      = "skill"
	FlagAboutMemory     = "memory"
	FlagAboutRepository = "repository"
	FlagAboutSource     = "source"
	FlagAboutOther      = "other"
)

// FlagAbouts lists every value of Flag.About.
var FlagAbouts = []string{FlagAboutSkill, FlagAboutMemory, FlagAboutRepository, FlagAboutSource, FlagAboutOther}

// Flag is a skill run's note that some knowledge it was given is missing,
// wrong or outdated. Its text came from a model that read outside text: it
// is data, and reaches a model only inside the untrusted fence.
type Flag struct {
	ID string `json:"id"`
	// Repo is the repository of the session that raised the flag, empty
	// for a session without one.
	Repo string `json:"repo,omitempty"`
	// Skill is the skill whose run raised the flag, or, for a flag about a
	// skill that the orchestrator raised, the skill it names; empty for the
	// orchestrator's other flags. StepID says who raised it.
	Skill string `json:"skill,omitempty"`
	// Status is open, used, dismissed or expired.
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
	// Scope is whose flag it is: org or repo:<id>, the scope of what it
	// names, which may differ from Repo.
	Scope       string `json:"scope"`
	SessionID   string `json:"session_id,omitempty"`
	StepID      string `json:"step_id,omitempty"`
	RequestKind string `json:"request_kind,omitempty"`
	// Engine is the engine the skill ran on: kojo, or a coding-agent CLI.
	Engine string `json:"engine,omitempty"`
	// Kind is one of FlagKinds; About one of FlagAbouts.
	Kind  string `json:"kind"`
	About string `json:"about"`
	// Subject names what the flag is about: a skill, a memory's ID, a path,
	// a server.
	Subject    string `json:"subject,omitempty"`
	What       string `json:"what"`
	Correction string `json:"correction,omitempty"`
	HowKnown   string `json:"how_known,omitempty"`
	// UsedBy is the curator's or self-improvement's proposal that used the
	// flag.
	UsedBy string `json:"used_by,omitempty"`
	// DismissedBy dismissed it; Reason says why.
	DismissedBy string `json:"dismissed_by,omitempty"`
	Reason      string `json:"reason,omitempty"`
	// ReadBy is the curator's proposal whose pass first read the flag.
	ReadBy    string    `json:"read_by,omitempty"`
	DecidedAt time.Time `json:"decided_at,omitzero"`
}

// FlagFilter narrows ListFlags. Every field left empty matches all.
type FlagFilter struct {
	Scope     string
	Repo      string
	Skill     string
	Status    string
	About     string
	NotAbout  string
	SessionID string
	// Unread lists only the flags no curator's pass has read.
	Unread bool
	// Before is a flag ID: list flags older than it (paging).
	Before string
	Limit  int // default 100
}

// MaxMessageSessions is the most sessions ListSessionMessagesOf reads in one
// call.
const MaxMessageSessions = 500

// ErrTooManySessions is ListSessionMessagesOf's answer to more than
// MaxMessageSessions sessions.
var ErrTooManySessions = errors.New("store: too many sessions at once")

// Curation statuses. A curator's proposal is open while it is being
// written, waits for a person, or (in git mode) waits for its pull request;
// every other status is final.
const (
	// CurationProposing: queued, or the curator is writing it.
	CurationProposing = "proposing"
	// CurationReady: a person approves or rejects it.
	CurationReady = "ready"
	// CurationApproved: approved in git mode; its pull request is open.
	CurationApproved = "approved"
	// CurationApplied: every operation was applied.
	CurationApplied = "applied"
	// CurationPartlyApplied: some operations were declined.
	CurationPartlyApplied = "partly_applied"
	// CurationRejected: a person turned it down (Reason says why).
	CurationRejected = "rejected"
	// CurationNothing: the pass found nothing to propose.
	CurationNothing = "nothing_to_propose"
	// CurationFailed: its session failed before a result.
	CurationFailed = "failed"
	// CurationExpired: nobody decided it in time.
	CurationExpired = "expired"
)

// CurationOpen reports whether a curation status is not final.
func CurationOpen(status string) bool {
	return status == CurationProposing || status == CurationReady || status == CurationApproved
}

// Curation operations.
const (
	OpMerge      = "merge"
	OpRewrite    = "rewrite"
	OpRetire     = "retire"
	OpAdd        = "add"
	OpNote       = "note"
	OpDismiss    = "dismiss"
	OpForPeople  = "for_people"
	OpFile       = "file"
	OpRemoveFile = "remove_file"
)

// Decisions on a curation operation.
const (
	OpApproved = "approved"
	OpDeclined = "declined"
	OpApplied  = "applied"
)

// CurationOp is one change a curator's proposal makes to team memory.
type CurationOp struct {
	ID string `json:"id"`
	Op string `json:"op"`
	// IDs are the memories the operation replaces or retires.
	IDs     []string `json:"ids,omitempty"`
	Content string   `json:"content,omitempty"`
	Topic   string   `json:"topic,omitempty"`
	Kind    string   `json:"kind,omitempty"`
	Skill   string   `json:"skill,omitempty"`
	Server  string   `json:"server,omitempty"`
	URL     string   `json:"url,omitempty"`
	// Path is the .factory/memory file of a file or remove_file operation.
	Path string `json:"path,omitempty"`
	// Flag is the ID of the flag a dismiss or for_people operation decides.
	Flag   string `json:"flag,omitempty"`
	Reason string `json:"reason,omitempty"`
	// Origins are the sources and links of the memories the operation
	// replaces, kept on the memory it writes.
	Origins []MemoryOrigin `json:"origins,omitempty"`
	// Evidence are the Refs of the proposal's evidence the operation cites.
	Evidence []string `json:"evidence,omitempty"`
	// Decision is approved, declined or applied; Note says what changed
	// when an operation could not be applied.
	Decision string `json:"decision,omitempty"`
	Note     string `json:"note,omitempty"`
	// EditedBy changed the text or the topic before approving it.
	// Original is the curator's content, set when the edit changed the
	// content; OriginalTopic the curator's topic, set when it changed the
	// topic.
	EditedBy      string `json:"edited_by,omitempty"`
	Original      string `json:"original,omitempty"`
	OriginalTopic string `json:"original_topic,omitempty"`
	// New are the memories the operation added.
	New []string `json:"new,omitempty"`
}

// CurationPR is the pull request of a curator's proposal in git mode.
type CurationPR struct {
	Number  int    `json:"number"`
	URL     string `json:"url,omitempty"`
	Branch  string `json:"branch,omitempty"`
	HeadSHA string `json:"head_sha,omitempty"`
}

// CurationClaim is an approval at work on a git-mode proposal: kōjō writes
// to the forge for an approval only while it holds the proposal's claim
// (core's curate_claim.go). Token tells the approval that wrote it from
// any other; BaseSHA is the default branch's head the approval branches
// from, once it has read it.
type CurationClaim struct {
	By      string    `json:"by"`
	Token   string    `json:"token"`
	At      time.Time `json:"at"`
	BaseSHA string    `json:"base_sha,omitempty"`
}

// Curation is a curator's proposal for one scope's team memory: the record
// of the whole pass, from the moment it is queued to a person's decision.
type Curation struct {
	ID string `json:"id"`
	// Scope is org or repo:<forge/owner/name>.
	Scope  string `json:"scope"`
	Status string `json:"status"`
	// Version increases with every write; an update must name the version
	// it read.
	Version int `json:"version"`
	// Trigger is schedule or manual; Why is what started the pass: flag,
	// unreviewed, time or manual. RequestedBy started a manual one.
	Trigger     string `json:"trigger,omitempty"`
	Why         string `json:"why,omitempty"`
	RequestedBy string `json:"requested_by,omitempty"`
	// SessionID is the session that writes the proposal.
	SessionID string `json:"session_id,omitempty"`
	// Git says the proposal changes .factory/memory through a pull request.
	Git     bool   `json:"git"`
	Summary string `json:"summary,omitempty"`
	// Note says how the proposal ended, or what a person should know
	// before deciding.
	Note string `json:"note,omitempty"`
	// Reason is why a person rejected it; DecidedBy approved or rejected it.
	Reason    string `json:"reason,omitempty"`
	DecidedBy string `json:"decided_by,omitempty"`
	// WorkingSet are the memories the pass read, Flags the flags.
	WorkingSet []string     `json:"working_set,omitempty"`
	Flags      []string     `json:"flags,omitempty"`
	Evidence   []Evidence   `json:"evidence,omitempty"`
	Operations []CurationOp `json:"operations,omitempty"`
	// BaseSHA and BaseFiles are the default branch's commit and
	// .factory/memory files a git-mode proposal was written against.
	BaseSHA   string            `json:"base_sha,omitempty"`
	BaseFiles map[string]string `json:"base_files,omitempty"`
	// Approving is the claim of an approval at work, while the proposal is
	// ready; a decision clears it.
	Approving *CurationClaim `json:"approving,omitempty"`
	// PullRequest is a git-mode proposal's pull request. While the
	// proposal is ready it is what an approval that did not finish
	// recorded: the branch and kōjō's head on it, and the number once the
	// pull request opened.
	PullRequest *CurationPR `json:"pull_request,omitempty"`
	CreatedAt   time.Time   `json:"created_at"`
	UpdatedAt   time.Time   `json:"updated_at"`
	ReadyAt     time.Time   `json:"ready_at,omitzero"`
	ClosedAt    time.Time   `json:"closed_at,omitzero"`
}

// CurationFilter narrows ListCurations.
type CurationFilter struct {
	Scope  string
	Status string
	// Open lists only the proposals that are not final.
	Open  bool
	Limit int // default 50
}

// MemoryRetire is a memory to retire and what replaced it.
type MemoryRetire struct {
	ID           string
	SupersededBy string
}

// CurationApply is everything a decision on a curator's proposal writes,
// in one transaction (Store.ApplyCuration).
type CurationApply struct {
	// ID and Version are the proposal and the version the decision read.
	ID      string
	Version int
	// Status, DecidedBy, Operations and PullRequest are written to the
	// proposal; Operations and PullRequest only when set.
	Status      string
	DecidedBy   string
	Operations  []CurationOp
	PullRequest *CurationPR
	// Add are memories to add, their IDs assigned by the caller
	// (NewID("mem")). Retire are memories to retire.
	Add    []Memory
	Retire []MemoryRetire
	// Reviewed are memories to mark reviewed; Add's are marked too.
	Reviewed []string
	// FlagsUsed become used by the proposal; FlagsDismissed dismissed by
	// DecidedBy, with the reason of the dismiss operation that names them
	// (Dismissals). Flags that are no longer open are left as they are.
	FlagsUsed      []string
	FlagsDismissed []string
	// At is the time of the decision; now when zero.
	At time.Time
}

// DismissReason is the reason the dismiss operation of ops gives for the
// flag id, or "".
func DismissReason(ops []CurationOp, id string) string {
	for _, op := range ops {
		if op.Op == OpDismiss && op.Flag == id {
			return op.Reason
		}
	}
	return ""
}

// Dismissals says who dismisses each flag of a.FlagsDismissed and why, as
// the proposal c holds them once a is written: a's decider and the dismiss
// operation of a's operations, or c's where a leaves them out
// (ApplyCuration writes Operations only when set and DecidedBy only when
// not empty). A flag with nobody to name, or no dismiss operation that
// gives a reason, is an error: a dismissed flag always says who and why.
func (a CurationApply) Dismissals(c *Curation) (by string, reasons map[string]string, err error) {
	if len(a.FlagsDismissed) == 0 {
		return "", nil, nil
	}
	ops, by := a.Operations, a.DecidedBy
	if ops == nil {
		ops = c.Operations
	}
	if by == "" {
		by = c.DecidedBy
	}
	reasons = make(map[string]string, len(a.FlagsDismissed))
	for _, id := range a.FlagsDismissed {
		reason := DismissReason(ops, id)
		if by == "" || reason == "" {
			return "", nil, fmt.Errorf("store: flag %s would be dismissed without saying who dismissed it and why", id)
		}
		reasons[id] = reason
	}
	return by, reasons, nil
}
