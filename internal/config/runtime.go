package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/mail"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/xavidop/kojo/internal/netguard"
)

// Day-2 config objects. Each is stored as revisions of (scope, object) and is
// what the dashboard edits. Org-wide objects live in the "org" scope; a
// repository overrides some of them in its own scope.
const (
	// ObjModels is ModelSettings: tier to model mapping and budgets.
	ObjModels = "settings/models"
	// ObjMergePolicy is MergePolicy. A repository may override it.
	ObjMergePolicy = "settings/merge_policy"
	// ObjEgress is EgressLimits: what skills of a scope may reach and use.
	ObjEgress = "settings/egress"
	// ObjActivation is ActivationPolicy: the gate on activating a skill.
	ObjActivation = "settings/activation"
	// ObjSkillsSource is SkillsSourceSetting: dashboard or git.
	ObjSkillsSource = "settings/skills_source"
	// ObjRepos is Repos: which repositories are enabled.
	ObjRepos = "repos"
	// ObjRBAC is RBAC: users, roles and teams.
	ObjRBAC = "rbac"
	// ObjSchedules is Schedules: recurring jobs.
	ObjSchedules = "schedules"
	// ObjMemory is MemorySettings: what kōjō remembers and for whom. A
	// repository may override the learning switch.
	ObjMemory = "settings/memory"
	// ObjImprovement is ImprovementSettings: whether kōjō proposes changes
	// to the skills of a scope. Each scope has its own; a repository does
	// not inherit the org's.
	ObjImprovement = "settings/improvement"
	// ObjPlan is PlanSettings: when a session writes a plan and waits for a
	// person's go-ahead before it changes code. A repository's object
	// replaces the org's.
	ObjPlan = "settings/plan"
	// ObjSkillPrefix prefixes a skill's object name: skill/fix-bug holds a
	// SkillFiles.
	ObjSkillPrefix = "skill/"
)

// ModelSettings maps tiers to models and caps spend.
type ModelSettings struct {
	Tiers   map[string]Tier `json:"tiers" yaml:"tiers"`
	Budgets Budgets         `json:"budgets" yaml:"budgets"`
}

// MergePolicy decides what happens to a change the factory produced.
type MergePolicy struct {
	// Inherit, in a repository's scope, means "no override": the org's
	// policy applies. It is how an override is taken back.
	Inherit bool `json:"inherit,omitempty" yaml:"inherit,omitempty"`
	// Mode is draft_only (default): always a draft pull request; ask: a
	// human approves in chat before the pull request is opened ready for
	// review; auto_merge: low-risk changes merge once required checks are
	// green, medium-risk ones ask, high-risk ones stay drafts.
	Mode string `json:"mode" yaml:"mode"`
	// TriggerPermission is the forge permission a user needs for a request
	// to cause write actions: read, triage, write (default), maintain or
	// admin. Requests from anyone else are answered read-only.
	TriggerPermission string `json:"trigger_permission,omitempty" yaml:"trigger_permission,omitempty"`
	// MergeMethod is merge, squash (default) or rebase.
	MergeMethod string `json:"merge_method,omitempty" yaml:"merge_method,omitempty"`
	// ApprovalTimeout is how long a question the policy asks in chat stays
	// open: "Open a pull request?" (ask) and "Merge this pull request?"
	// (auto_merge, medium risk). Without an answer by then, the change is
	// opened as a draft pull request, or the pull request stays open
	// without a merge. Default 2h, at least 1m. "Open a pull request?"
	// closes no later than 30 minutes before the session's sandbox expires
	// (sandbox.ttl), because the change is read from the sandbox when it is
	// published.
	ApprovalTimeout Duration   `json:"approval_timeout,omitempty" yaml:"approval_timeout,omitempty"`
	Risk            RiskPolicy `json:"risk,omitempty" yaml:"risk,omitempty"`
}

// DefaultApprovalTimeout is how long a question of the merge policy waits
// for an answer when the policy does not say: half the default sandbox
// lifetime, so the change is still in its sandbox when the wait ends.
const DefaultApprovalTimeout = 2 * time.Hour

// MinApprovalTimeout is the shortest approval_timeout a policy may set.
const MinApprovalTimeout = time.Minute

// RiskPolicy holds the deterministic rules of the risk score.
type RiskPolicy struct {
	// MaxChangedLines is the diff size at which size alone is high risk.
	// Default 400.
	MaxChangedLines int `json:"max_changed_lines,omitempty" yaml:"max_changed_lines,omitempty"`
	// SensitivePaths are globs that make a change high risk when touched.
	// Default: CI config, deployment manifests, migrations, auth code.
	SensitivePaths []string `json:"sensitive_paths,omitempty" yaml:"sensitive_paths,omitempty"`
	// LowBelow and HighAbove split the score into low, medium and high.
	// Defaults 0.3 and 0.6.
	LowBelow  float64 `json:"low_below,omitempty" yaml:"low_below,omitempty"`
	HighAbove float64 `json:"high_above,omitempty" yaml:"high_above,omitempty"`
	// Classifier adds a fast-tier model's opinion to the rules.
	Classifier bool `json:"classifier,omitempty" yaml:"classifier,omitempty"`
}

// EgressLimits bound what a skill's kit may ask for. Drafts cannot widen
// egress or add credentials beyond them; only an admin edits them.
type EgressLimits struct {
	// AllowedHosts are hostnames ("*.example.com" matches subdomains). An
	// entry without a port allows 443 and 80; "host:8443" allows that port
	// only, and a kit has to name the same port to be inside it.
	AllowedHosts []string `json:"allowed_hosts" yaml:"allowed_hosts"`
	// AllowedCredentials are credential names: github, gitlab, forgejo,
	// bitbucket.
	AllowedCredentials []string `json:"allowed_credentials" yaml:"allowed_credentials"`
}

// ActivationPolicy gates a skill draft going live.
type ActivationPolicy struct {
	RequireEval     bool    `json:"require_eval" yaml:"require_eval"`
	MinEvalPassRate float64 `json:"min_eval_pass_rate" yaml:"min_eval_pass_rate"`
	// RequireSecondReviewer refuses activation by anyone who wrote the
	// draft: its author or anyone who edited it.
	RequireSecondReviewer bool `json:"require_second_reviewer" yaml:"require_second_reviewer"`
}

// SkillsSourceSetting says where each scope's skills are edited: dashboard
// (Postgres is the source of truth) or git (the repository is).
type SkillsSourceSetting struct {
	Org  string `json:"org" yaml:"org"`
	Repo string `json:"repo" yaml:"repo"`
	// SkillsRepo is the shared repository of org-level skills when Org is
	// git: forge/owner/name.
	SkillsRepo string `json:"skills_repo,omitempty" yaml:"skills_repo,omitempty"`
}

// Repos lists the repositories the factory works on.
type Repos struct {
	Repos map[string]RepoEntry `json:"repos" yaml:"repos"`
}

// RepoEntry is one repository's switch.
type RepoEntry struct {
	Enabled bool `json:"enabled" yaml:"enabled"`
	// Skills limits the repository to these skills. Empty means all.
	Skills []string `json:"skills,omitempty" yaml:"skills,omitempty"`
	// Auto runs a skill, or a list of skills, on a forge event without
	// anyone mentioning kōjō: issue_opened: triage, pr_opened: [review-pr,
	// docs-sync], pr_updated: review-pr, check_failed: fix-bug. Each skill
	// starts its own session. Empty means kōjō only acts when mentioned. A
	// skill that changes code only runs when whoever caused the event has
	// the repository's trigger permission: an outsider's pull request, or a
	// CI bot's failed check, never starts one.
	Auto map[string]SkillList `json:"auto,omitempty" yaml:"auto,omitempty"`
	// AllowAutoMerge lets this repository use the auto_merge policy. Only
	// an admin sets it: a repository's own factory.yaml cannot opt itself in.
	AllowAutoMerge bool `json:"allow_auto_merge,omitempty" yaml:"allow_auto_merge,omitempty"`
	// OnMerge starts work when a pull request is merged in this
	// repository. Each entry runs its skill on each of its repositories,
	// with the merged pull request attached as the reference repository
	// "source": the way a change to one SDK is ported to the others (skill
	// port-sdk). A target that is this repository itself runs on its
	// default branch after the merge, with no reference, and opens a pull
	// request of its own. The sessions may change code, as if an operator
	// had started them; a target that is not enabled is skipped.
	OnMerge []FollowUp `json:"on_merge,omitempty" yaml:"on_merge,omitempty"`
	// Linked are the other repositories of the same product, as
	// forge/owner/name: an API and its web client, a service and its SDKs.
	// Every session on this repository clones them next to the workspace
	// at .kojo/linked/<name> (<name> is the last path segment), may change
	// the ones the requester may change, and opens one pull request per
	// repository that changed. A linked repository that is not enabled is
	// left out. Only the repos object sets it: a repository's own
	// factory.yaml cannot give itself access to others.
	Linked []string `json:"linked,omitempty" yaml:"linked,omitempty"`
	// FollowUp says how kōjō continues its own pull requests here: a
	// mention on one adds commits to it instead of opening another pull
	// request, a failed check on one can too, and both stop after a number
	// of rounds.
	FollowUp *PRFollowUp `json:"follow_up,omitempty" yaml:"follow_up,omitempty"`
	// Tickets are the issue trackers' teams and projects whose tickets are
	// work on this repository (trackers.go). A ticket that matches the
	// sources of no repository, or of several, starts nothing: kōjō says
	// so on the ticket.
	Tickets []TicketSource `json:"tickets,omitempty" yaml:"tickets,omitempty"`
	// Alerts are the projects of production alert sources (Sentry projects,
	// Datadog services) whose errors are work on this repository
	// (alerts.go). An alert that matches
	// the sources of no repository, or of several, starts nothing.
	Alerts []AlertSource `json:"alerts,omitempty" yaml:"alerts,omitempty"`
}

// FollowUps is the repository's follow-up setting, the defaults when it has
// none.
func (e RepoEntry) FollowUps() PRFollowUp {
	if e.FollowUp == nil {
		return PRFollowUp{}
	}
	return *e.FollowUp
}

// PRFollowUp is how kōjō continues its own pull requests in a repository.
type PRFollowUp struct {
	// Checks lets a failed check on one of kōjō's open pull requests start
	// a follow-up that tries to fix it. Nobody asked for that one, so it is
	// off unless the repository opts in, and it runs only while whoever
	// asked for the pull request still has the trigger permission.
	Checks bool `json:"checks,omitempty" yaml:"checks,omitempty"`
	// MaxRounds is how many follow-ups one pull request gets, counted
	// across sessions. 0 means DefaultMaxRounds.
	MaxRounds int `json:"max_rounds,omitempty" yaml:"max_rounds,omitempty"`
	// DefaultBranch lets a failed check on the head of the default branch
	// start a draft fix, as if an operator asked (§17.6). Off by default,
	// so an upgrade changes nothing.
	DefaultBranch bool `json:"default_branch,omitempty" yaml:"default_branch,omitempty"`
	// Label lets kōjō commit to a person's pull request that carries it,
	// when someone with the trigger permission added it. Empty means
	// DefaultFollowUpLabel.
	Label string `json:"label,omitempty" yaml:"label,omitempty"`
}

// Bounds of PRFollowUp.MaxRounds.
const (
	DefaultMaxRounds  = 3
	MaxFollowUpRounds = 20
)

// DefaultFollowUpLabel is the label that lets kōjō commit to a person's pull
// request when the repository names no other.
const DefaultFollowUpLabel = "kojo:commit"

// LabelName is the label that lets kōjō commit to a person's pull request.
func (p PRFollowUp) LabelName() string {
	if p.Label == "" {
		return DefaultFollowUpLabel
	}
	return p.Label
}

// Rounds is the cap on follow-ups per pull request.
func (p PRFollowUp) Rounds() int {
	if p.MaxRounds <= 0 {
		return DefaultMaxRounds
	}
	return p.MaxRounds
}

// LinkedName is the directory a linked repository gets under .kojo/linked:
// the last segment of its forge/owner/name.
func LinkedName(repo string) string {
	return repo[strings.LastIndexByte(repo, '/')+1:]
}

// MaxLinked bounds the linked repositories of one session: the ones its
// repository configures and the ones the request names.
const MaxLinked = 8

// linkedRepoRE is a repository ID whose last segment is a usable directory
// name: a forge and at least two path segments, none starting with a dot or
// a dash.
var linkedRepoRE = regexp.MustCompile(`^[a-z]+(/[A-Za-z0-9_][A-Za-z0-9._-]*){2,}$`)

// ValidLinkedRepo reports whether repo can be a linked repository: a
// forge/owner/name whose segments are plain names.
func ValidLinkedRepo(repo string) bool {
	return linkedRepoRE.MatchString(repo) && !strings.Contains(repo, "..")
}

// validateLinked checks one repository's linked list: well-formed IDs, not
// the repository itself, no repository twice, and no two that would be
// cloned into the same directory.
func validateLinked(id string, linked []string) error {
	if len(linked) > MaxLinked {
		return fmt.Errorf("repository %s: at most %d linked repositories", id, MaxLinked)
	}
	dirs := map[string]string{}
	for _, l := range linked {
		switch {
		case !ValidLinkedRepo(l):
			return fmt.Errorf("repository %s: linked repository %q is not forge/owner/name", id, l)
		case l == id:
			return fmt.Errorf("repository %s: a repository cannot be linked to itself", id)
		}
		key := strings.ToLower(LinkedName(l))
		if other, ok := dirs[key]; ok {
			if other == l {
				return fmt.Errorf("repository %s: %s is linked twice", id, l)
			}
			return fmt.Errorf("repository %s: linked repositories %s and %s would both be cloned at .kojo/linked/%s", id, other, l, LinkedName(l))
		}
		dirs[key] = l
	}
	return nil
}

// FollowUp is work a merged pull request starts on other repositories.
type FollowUp struct {
	// Skill is the skill to run on each repository.
	Skill string `json:"skill" yaml:"skill"`
	// Repos are the repositories to run it on, as forge/owner/name.
	Repos []string `json:"repos" yaml:"repos"`
}

// RBAC maps people to roles.
type RBAC struct {
	// Users maps an email to its roles.
	Users map[string][]string `json:"users" yaml:"users"`
	Teams map[string]Team     `json:"teams,omitempty" yaml:"teams,omitempty"`
}

// Team is a named group of users sharing roles.
type Team struct {
	Members []string `json:"members" yaml:"members"`
	Roles   []string `json:"roles" yaml:"roles"`
	// Repos are the repositories the team owns, as forge/owner/name: their
	// sessions count against the team's limits in settings/limits. They do
	// not narrow the team's roles, which hold everywhere. A repository
	// belongs to one team at most.
	Repos []string `json:"repos,omitempty" yaml:"repos,omitempty"`
}

// MemorySettings controls what kōjō remembers on its own and whose memory a
// request reads. Only an admin edits it.
type MemorySettings struct {
	// LearnFromReviews turns learning from maintainer feedback on or off:
	// when on (the default), what a maintainer writes in a review of a pull
	// request kōjō opened is distilled into lessons, saved as team memory
	// of the repository. In a repository's scope it overrides the org's
	// value for that repository; unset there means "as the org".
	LearnFromReviews *bool `json:"learn_from_reviews,omitempty" yaml:"learn_from_reviews,omitempty"`
	// Personal turns per-person memory on or off (default on). When off,
	// sessions neither read nor save personal memories; the ones already
	// stored stay until their owners or an admin delete them. Read from the
	// org's object only.
	Personal *bool `json:"personal,omitempty" yaml:"personal,omitempty"`
	// Identities link a person's accounts on the forges and in chat to
	// their email, so their personal memory follows them from one surface
	// to another. Read from the org's object only.
	Identities []Identity `json:"identities,omitempty" yaml:"identities,omitempty"`
}

// Identity says that some accounts belong to the person with this email.
type Identity struct {
	Email string `json:"email" yaml:"email"`
	// Logins are accounts as surface:id: github:alice, gitlab:alice,
	// forgejo:alice, bitbucket:<Atlassian account ID>, slack:U02ABCDEF,
	// token:alice-laptop (an API token's name).
	Logins []string `json:"logins" yaml:"logins"`
}

// Learns reports whether lessons are learned from reviews.
func (m MemorySettings) Learns() bool { return m.LearnFromReviews == nil || *m.LearnFromReviews }

// PersonalOn reports whether per-person memory is in use.
func (m MemorySettings) PersonalOn() bool { return m.Personal == nil || *m.Personal }

// EmailOf returns the email an account (surface:id) is linked to, or "".
// Account names compare without case, as forges do.
func (m MemorySettings) EmailOf(login string) string {
	login = strings.ToLower(strings.TrimSpace(login))
	for _, id := range m.Identities {
		for _, l := range id.Logins {
			if strings.ToLower(l) == login {
				return strings.ToLower(id.Email)
			}
		}
	}
	return ""
}

// Validate checks the identity links: each names an email and accounts as
// surface:id, and no account belongs to two people.
func (m MemorySettings) Validate() error {
	var errs []error
	owner := map[string]string{}
	for i, id := range m.Identities {
		if _, err := mail.ParseAddress(id.Email); err != nil || strings.ContainsAny(id.Email, " <>") {
			errs = append(errs, fmt.Errorf("identities[%d]: %q is not an email address", i, id.Email))
			continue
		}
		if len(id.Logins) == 0 {
			errs = append(errs, fmt.Errorf("identity %s: at least one login is required", id.Email))
		}
		for _, l := range id.Logins {
			surface, name, ok := strings.Cut(l, ":")
			if !ok || surface == "" || name == "" || strings.ContainsAny(l, " \t") {
				errs = append(errs, fmt.Errorf("identity %s: login %q is not surface:id (github:alice)", id.Email, l))
				continue
			}
			if surface == "email" {
				errs = append(errs, fmt.Errorf("identity %s: login %q: an email is the person, not an account to link", id.Email, l))
				continue
			}
			key, email := strings.ToLower(l), strings.ToLower(id.Email)
			if prev, dup := owner[key]; dup && prev != email {
				errs = append(errs, fmt.Errorf("login %s is linked to both %s and %s", l, prev, email))
			}
			owner[key] = email
		}
	}
	return errors.Join(errs...)
}

// overlay applies a repository's memory settings over the org's: only the
// learning switch can be overridden.
func (m *MemorySettings) overlay(repo MemorySettings) {
	if repo.LearnFromReviews != nil {
		m.LearnFromReviews = repo.LearnFromReviews
	}
}

// ImprovementSettings turns self-improvement on for one scope: kōjō then
// proposes changes to that scope's skills from the evidence it gathers (the
// goal critic's rejections, lessons learned from reviews, pull requests
// closed unmerged or edited by a person). A proposal is a draft, measured by
// evals, that only a person can activate. It is off unless Enabled is set,
// because it spends model tokens and eval time. The org's object covers
// proposals for the org's skills, from every repository's evidence; a
// repository's object covers proposals for that repository alone. Only an
// admin edits it.
type ImprovementSettings struct {
	Enabled bool `json:"enabled" yaml:"enabled"`
	// Skills are the skills kōjō may propose changes to. Empty means every
	// skill the scope resolves.
	Skills []string `json:"skills,omitempty" yaml:"skills,omitempty"`
	// MinEvidence is how many pieces of evidence a proposal needs. Default
	// 3, and never less than 2: one data point is not a pattern.
	MinEvidence int `json:"min_evidence,omitempty" yaml:"min_evidence,omitempty"`
	// WindowDays is how far back evidence is read. Default 30.
	WindowDays int `json:"window_days,omitempty" yaml:"window_days,omitempty"`
	// CooldownDays is the least time between two proposals the periodic
	// check makes for one skill. Default 7.
	CooldownDays int `json:"cooldown_days,omitempty" yaml:"cooldown_days,omitempty"`
	// Notify is the chat channel told when a proposal is ready for review:
	// a channel ID, or surface:channel, as for a schedule.
	Notify string `json:"notify,omitempty" yaml:"notify,omitempty"`
}

// Defaults of ImprovementSettings.
const (
	DefaultMinEvidence  = 3
	DefaultWindowDays   = 30
	DefaultCooldownDays = 7
)

// ApplyDefaults fills the unset numbers.
func (i *ImprovementSettings) ApplyDefaults() {
	if i.MinEvidence == 0 {
		i.MinEvidence = DefaultMinEvidence
	}
	if i.WindowDays == 0 {
		i.WindowDays = DefaultWindowDays
	}
	if i.CooldownDays == 0 {
		i.CooldownDays = DefaultCooldownDays
	}
}

// Covers reports whether the settings let kōjō propose for a skill.
func (i ImprovementSettings) Covers(skill string) bool {
	return i.Enabled && (len(i.Skills) == 0 || slices.Contains(i.Skills, skill))
}

// Validate checks the numbers and the skill names.
func (i ImprovementSettings) Validate() error {
	var errs []error
	if i.MinEvidence != 0 && i.MinEvidence < 2 {
		errs = append(errs, errors.New("min_evidence must be at least 2: one data point is not a pattern"))
	}
	if i.MinEvidence > 1000 {
		errs = append(errs, errors.New("min_evidence must be at most 1000"))
	}
	if i.WindowDays < 0 || i.WindowDays > 365 {
		errs = append(errs, errors.New("window_days must be between 1 and 365"))
	}
	if i.CooldownDays < 0 || i.CooldownDays > 365 {
		errs = append(errs, errors.New("cooldown_days must be between 1 and 365"))
	}
	seen := map[string]bool{}
	for _, name := range i.Skills {
		switch {
		case name == "" || strings.ContainsAny(name, " \t/"):
			errs = append(errs, fmt.Errorf("skills: %q is not a skill name", name))
		case seen[name]:
			errs = append(errs, fmt.Errorf("skills: %s is listed twice", name))
		}
		seen[name] = true
	}
	if strings.ContainsAny(i.Notify, " \t\n") {
		errs = append(errs, fmt.Errorf("notify: %q is not a channel", i.Notify))
	}
	return errors.Join(errs...)
}

// Plan modes.
const (
	// PlanOff: only a request that asks for a plan (the request's plan
	// flag, or the label on its issue or pull request) gets one.
	PlanOff = "off"
	// PlanSkills: also every session about to run one of the listed
	// skills.
	PlanSkills = "skills"
	// PlanAlways: also every session about to run a skill that changes
	// code.
	PlanAlways = "always"
)

// Defaults of PlanSettings.
const (
	DefaultPlanLabel        = "kojo:plan"
	DefaultPlanMaxRevisions = 3
	// MaxPlanRevisions bounds max_revisions.
	MaxPlanRevisions = 10
)

// PlanSettings decides when a session writes a plan before it changes code
// and waits for a person's go-ahead. Whatever the mode, a request that asks
// for a plan gets one. Only a skill that can change the workspace is ever
// held back: a read-only session never waits.
type PlanSettings struct {
	// Mode is off (default), skills or always.
	Mode string `json:"mode,omitempty" yaml:"mode,omitempty"`
	// Skills are the skills that need a plan in mode skills.
	Skills []string `json:"skills,omitempty" yaml:"skills,omitempty"`
	// Label on an issue or pull request asks for a plan whatever the mode.
	// Default kojo:plan.
	Label string `json:"label,omitempty" yaml:"label,omitempty"`
	// MaxRevisions bounds the revised plans one session writes on request.
	// Default 3; 0 means the default, and at most 10.
	MaxRevisions int `json:"max_revisions,omitempty" yaml:"max_revisions,omitempty"`
}

// LabelName is the label that asks for a plan.
func (p PlanSettings) LabelName() string {
	if p.Label == "" {
		return DefaultPlanLabel
	}
	return p.Label
}

// Revisions is how many revised plans a session may write.
func (p PlanSettings) Revisions() int {
	if p.MaxRevisions <= 0 {
		return DefaultPlanMaxRevisions
	}
	return p.MaxRevisions
}

// Covers reports whether the mode asks for a plan before a skill that
// changes code.
func (p PlanSettings) Covers(skill string) bool {
	switch p.Mode {
	case PlanAlways:
		return true
	case PlanSkills:
		return slices.Contains(p.Skills, skill)
	}
	return false
}

// Validate checks the mode, the skill names, the label and the bound.
func (p PlanSettings) Validate() error {
	var errs []error
	switch p.Mode {
	case "", PlanOff, PlanAlways:
		if len(p.Skills) > 0 {
			errs = append(errs, fmt.Errorf("skills are only read in mode %s", PlanSkills))
		}
	case PlanSkills:
		if len(p.Skills) == 0 {
			errs = append(errs, fmt.Errorf("mode %s needs at least one skill", PlanSkills))
		}
	default:
		errs = append(errs, fmt.Errorf("mode %q is not %s, %s or %s", p.Mode, PlanOff, PlanSkills, PlanAlways))
	}
	seen := map[string]bool{}
	for _, name := range p.Skills {
		switch {
		case name == "" || strings.ContainsAny(name, " \t/"):
			errs = append(errs, fmt.Errorf("skills: %q is not a skill name", name))
		case seen[name]:
			errs = append(errs, fmt.Errorf("skills: %s is listed twice", name))
		}
		seen[name] = true
	}
	if strings.ContainsAny(p.Label, "\n\r") || len(p.Label) > 100 {
		errs = append(errs, fmt.Errorf("label: %q is not a label name", p.Label))
	}
	if p.MaxRevisions < 0 || p.MaxRevisions > MaxPlanRevisions {
		errs = append(errs, fmt.Errorf("max_revisions is %d; it is 1 to %d, or 0 for the default of %d",
			p.MaxRevisions, MaxPlanRevisions, DefaultPlanMaxRevisions))
	}
	return errors.Join(errs...)
}

// AutoEvents are the forge events a repository can run a skill on without
// being mentioned.
var AutoEvents = []string{"issue_opened", "pr_opened", "pr_updated", "check_failed"}

// RolesOf returns the roles of an email, directly and through teams.
func (r RBAC) RolesOf(email string) []string {
	email = strings.ToLower(email)
	var out []string
	add := func(roles []string) {
		for _, role := range roles {
			if !slices.Contains(out, role) {
				out = append(out, role)
			}
		}
	}
	for e, roles := range r.Users {
		if strings.ToLower(e) == email {
			add(roles)
		}
	}
	for _, t := range r.Teams {
		for _, m := range t.Members {
			if strings.ToLower(m) == email {
				add(t.Roles)
			}
		}
	}
	return out
}

// RoleAtLeast reports whether any of roles grants at least min.
func RoleAtLeast(roles []string, min string) bool {
	want := slices.Index(Roles, min)
	for _, r := range roles {
		if i := slices.Index(Roles, r); i >= 0 && i >= want {
			return true
		}
	}
	return false
}

// Schedules is a list of recurring jobs.
type Schedules struct {
	Schedules []Schedule `json:"schedules" yaml:"schedules"`
}

// Schedule is one recurring job.
type Schedule struct {
	Name string `json:"name" yaml:"name"`
	// Cron is a five-field cron expression, or @daily, @hourly, @weekly.
	Cron string `json:"cron" yaml:"cron"`
	// Timezone is an IANA zone. Default UTC, whatever zone the server runs in.
	Timezone string `json:"timezone,omitempty" yaml:"timezone,omitempty"`
	// Skill is the skill to run.
	Skill string `json:"skill" yaml:"skill"`
	// Prompt is extra instruction for the run.
	Prompt string `json:"prompt,omitempty" yaml:"prompt,omitempty"`
	// Repos are the repositories an org-level schedule runs on. Empty means
	// every enabled repository. Ignored in a repository's own schedules.
	Repos []string `json:"repos,omitempty" yaml:"repos,omitempty"`
	// Notify is the chat channel that gets the result: a channel ID, or
	// surface:channel (mattermost:town-square) when several chat surfaces
	// are configured.
	Notify  string `json:"notify,omitempty" yaml:"notify,omitempty"`
	Enabled *bool  `json:"enabled,omitempty" yaml:"enabled,omitempty"`
}

// IsEnabled reports whether the schedule runs. Unset means enabled.
func (s Schedule) IsEnabled() bool { return s.Enabled == nil || *s.Enabled }

// CronParser parses the cron syntax schedules use.
var CronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

// SkillFiles is the content of a skill/<name> object.
type SkillFiles struct {
	// Files are the skill's files by name: SKILL.md, goals.yaml, kit.yaml.
	Files map[string]string `json:"files" yaml:"files"`
	// Deleted marks the dashboard copy removed from this scope: resolution
	// uses the scope's git-backed skill of that name, if any, and otherwise
	// falls through to the next layer.
	Deleted bool `json:"deleted,omitempty" yaml:"deleted,omitempty"`
}

// ApplyDefaults fills a merge policy's unset fields.
func (m *MergePolicy) ApplyDefaults() {
	if m.Mode == "" {
		m.Mode = MergeDraftOnly
	}
	if m.TriggerPermission == "" {
		m.TriggerPermission = "write"
	}
	if m.MergeMethod == "" {
		m.MergeMethod = "squash"
	}
	if m.ApprovalTimeout <= 0 {
		m.ApprovalTimeout = Duration(DefaultApprovalTimeout)
	}
	if m.Risk.MaxChangedLines <= 0 {
		m.Risk.MaxChangedLines = 400
	}
	if m.Risk.SensitivePaths == nil {
		m.Risk.SensitivePaths = DefaultSensitivePaths()
	}
	if m.Risk.LowBelow <= 0 {
		m.Risk.LowBelow = 0.3
	}
	if m.Risk.HighAbove <= 0 {
		m.Risk.HighAbove = 0.6
	}
}

// DefaultSensitivePaths are the globs that make a change high risk.
func DefaultSensitivePaths() []string {
	return []string{
		".github/**", ".gitlab-ci.yml", ".forgejo/**", "bitbucket-pipelines.yml", ".factory/**",
		"**/Dockerfile", "**/*.tf", "deploy/**", "charts/**", "k8s/**",
		"**/migrations/**", "**/auth/**", "**/security/**", "**/*secret*",
		"go.mod", "go.sum", "package.json", "package-lock.json", "pnpm-lock.yaml",
		"requirements.txt", "Cargo.toml", "Cargo.lock",
	}
}

// DefaultEgress is the allowlist a new install starts with: the package
// registries and forges the built-in skills need.
func DefaultEgress(forgeHosts []string) EgressLimits {
	// Everything a built-in kit allows is here, so a built-in skill can be
	// customised without first widening the allowlist.
	hosts := []string{
		"proxy.golang.org", "sum.golang.org", "registry.npmjs.org", "pypi.org", "files.pythonhosted.org",
		"crates.io", "static.crates.io", "index.crates.io", "repo.maven.apache.org", "rubygems.org",
		"vuln.go.dev", "api.osv.dev",
	}
	for _, h := range forgeHosts {
		if !slices.Contains(hosts, h) {
			hosts = append(hosts, h)
		}
	}
	return EgressLimits{AllowedHosts: hosts, AllowedCredentials: []string{}}
}

// DecodeObject strictly decodes a config object's JSON into its type and
// validates it. Unknown objects are rejected.
func DecodeObject(object string, content []byte) (any, error) {
	strict := func(v any) error {
		dec := json.NewDecoder(bytes.NewReader(content))
		dec.DisallowUnknownFields()
		if err := dec.Decode(v); err != nil {
			return fmt.Errorf("%s: %w", object, err)
		}
		return nil
	}
	switch {
	case object == ObjModels:
		var v ModelSettings
		if err := strict(&v); err != nil {
			return nil, err
		}
		return v, v.Validate()
	case object == ObjMergePolicy:
		var v MergePolicy
		if err := strict(&v); err != nil {
			return nil, err
		}
		return v, v.Validate()
	case object == ObjEgress:
		var v EgressLimits
		if err := strict(&v); err != nil {
			return nil, err
		}
		return v, v.Validate()
	case object == ObjActivation:
		var v ActivationPolicy
		if err := strict(&v); err != nil {
			return nil, err
		}
		if v.MinEvalPassRate < 0 || v.MinEvalPassRate > 1 {
			return nil, errors.New("min_eval_pass_rate must be between 0 and 1")
		}
		return v, nil
	case object == ObjSkillsSource:
		var v SkillsSourceSetting
		if err := strict(&v); err != nil {
			return nil, err
		}
		for _, s := range []string{v.Org, v.Repo} {
			if s != "dashboard" && s != "git" {
				return nil, fmt.Errorf("skills source %q is not dashboard or git", s)
			}
		}
		if v.Org == "git" && v.SkillsRepo == "" {
			return nil, errors.New("skills_repo is required when the org source is git")
		}
		return v, nil
	case object == ObjRepos:
		var v Repos
		if err := strict(&v); err != nil {
			return nil, err
		}
		for id, e := range v.Repos {
			if strings.Count(id, "/") < 2 {
				return nil, fmt.Errorf("repository %q is not forge/owner/name", id)
			}
			for event, list := range e.Auto {
				if !slices.Contains(AutoEvents, event) {
					return nil, fmt.Errorf("repository %s: %q is not an event (one of %s)", id, event, strings.Join(AutoEvents, ", "))
				}
				if err := list.validate(id, event); err != nil {
					return nil, err
				}
			}
			for _, fu := range e.OnMerge {
				if fu.Skill == "" || len(fu.Repos) == 0 {
					return nil, fmt.Errorf("repository %s: an on_merge entry needs a skill and at least one repository", id)
				}
				for _, target := range fu.Repos {
					if strings.Count(target, "/") < 2 {
						return nil, fmt.Errorf("repository %s: on_merge target %q is not forge/owner/name", id, target)
					}
				}
			}
			if err := validateLinked(id, e.Linked); err != nil {
				return nil, err
			}
			if err := validateTickets(id, e.Tickets); err != nil {
				return nil, err
			}
			if err := validateAlertSources(id, e.Alerts); err != nil {
				return nil, err
			}
			if r := e.FollowUps().MaxRounds; r < 0 || r > MaxFollowUpRounds {
				return nil, fmt.Errorf("repository %s: follow_up.max_rounds is %d; it is 1 to %d, or 0 for the default of %d",
					id, r, MaxFollowUpRounds, DefaultMaxRounds)
			}
			if label := e.FollowUps().Label; strings.ContainsAny(label, "\n\r") || len(label) > 100 {
				return nil, fmt.Errorf("repository %s: follow_up.label: %q is not a label name", id, label)
			}
		}
		return v, nil
	case object == ObjRBAC:
		var v RBAC
		if err := strict(&v); err != nil {
			return nil, err
		}
		return v, v.Validate()
	case object == ObjSchedules:
		var v Schedules
		if err := strict(&v); err != nil {
			return nil, err
		}
		return v, v.Validate()
	case object == ObjMemory:
		var v MemorySettings
		if err := strict(&v); err != nil {
			return nil, err
		}
		return v, v.Validate()
	case object == ObjImprovement:
		var v ImprovementSettings
		if err := strict(&v); err != nil {
			return nil, err
		}
		return v, v.Validate()
	case object == ObjReports:
		var v ReportSettings
		if err := strict(&v); err != nil {
			return nil, err
		}
		return v, v.Validate()
	case object == ObjKnowledge:
		var v KnowledgeSettings
		if err := strict(&v); err != nil {
			return nil, err
		}
		return v, v.Validate()
	case object == ObjPlan:
		var v PlanSettings
		if err := strict(&v); err != nil {
			return nil, err
		}
		return v, v.Validate()
	case object == ObjAgents:
		var v AgentSettings
		if err := strict(&v); err != nil {
			return nil, err
		}
		return v, v.Validate()
	case object == ObjMCP:
		var v MCPSettings
		if err := strict(&v); err != nil {
			return nil, err
		}
		return v, v.Validate()
	case object == ObjLimits:
		var v Limits
		if err := strict(&v); err != nil {
			return nil, err
		}
		return v, v.Validate()
	case strings.HasPrefix(object, ObjSkillPrefix):
		var v SkillFiles
		if err := strict(&v); err != nil {
			return nil, err
		}
		if !v.Deleted && v.Files["SKILL.md"] == "" {
			return nil, errors.New("a skill needs a SKILL.md")
		}
		return v, nil
	}
	return nil, fmt.Errorf("unknown config object %q", object)
}

// Validate checks tiers and budgets.
func (m ModelSettings) Validate() error {
	var errs []error
	for _, name := range []string{"fast", "strong"} {
		if _, ok := m.Tiers[name]; !ok {
			errs = append(errs, fmt.Errorf("tier %s is required", name))
		}
	}
	for name, t := range m.Tiers {
		if t.Model == "" {
			errs = append(errs, fmt.Errorf("tier %s: model is required", name))
		}
	}
	if m.Budgets.PerSessionUSD < 0 || m.Budgets.PerDayUSD < 0 || m.Budgets.PerMonthUSD < 0 {
		errs = append(errs, errors.New("budgets cannot be negative"))
	}
	return errors.Join(errs...)
}

// Validate checks the mode and thresholds.
func (m MergePolicy) Validate() error {
	var errs []error
	if m.Inherit {
		return nil
	}
	if !slices.Contains([]string{MergeDraftOnly, MergeAsk, MergeAuto}, m.Mode) {
		errs = append(errs, fmt.Errorf("mode %q is not draft_only, ask or auto_merge", m.Mode))
	}
	if m.TriggerPermission != "" && !slices.Contains([]string{"read", "triage", "write", "maintain", "admin"}, m.TriggerPermission) {
		errs = append(errs, fmt.Errorf("trigger_permission %q is unknown", m.TriggerPermission))
	}
	if m.MergeMethod != "" && !slices.Contains([]string{"merge", "squash", "rebase"}, m.MergeMethod) {
		errs = append(errs, fmt.Errorf("merge_method %q is not merge, squash or rebase", m.MergeMethod))
	}
	if m.ApprovalTimeout != 0 && m.ApprovalTimeout.D() < MinApprovalTimeout {
		errs = append(errs, fmt.Errorf("approval_timeout %s is shorter than %s", m.ApprovalTimeout.D(), MinApprovalTimeout))
	}
	if m.Risk.LowBelow < 0 || m.Risk.HighAbove > 1 || (m.Risk.HighAbove > 0 && m.Risk.LowBelow > m.Risk.HighAbove) {
		errs = append(errs, errors.New("risk thresholds must satisfy 0 <= low_below <= high_above <= 1"))
	}
	return errors.Join(errs...)
}

// Validate checks host patterns.
func (e EgressLimits) Validate() error {
	for _, h := range e.AllowedHosts {
		if err := ValidHostPattern(h); err != nil {
			return err
		}
	}
	return nil
}

// ValidHostPattern accepts a hostname or "*.domain", with an optional
// ":port" (1 to 65535). Without a port an entry allows ports 443 and 80;
// any other port has to be named. Single-label names are hostnames too (a
// service name on a compose or cluster network). A bare "*" would turn
// deny-all into allow-all and is refused.
func ValidHostPattern(h string) error {
	host, port, hasPort := SplitHostPattern(h)
	if hasPort {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
			return fmt.Errorf("egress host %q: the port must be a number from 1 to 65535", h)
		}
	}
	rest := strings.TrimPrefix(host, "*.")
	if rest == "" || strings.ContainsAny(rest, "*/:@[] \t") || strings.HasPrefix(rest, ".") || strings.HasSuffix(rest, ".") {
		return fmt.Errorf("egress host %q is not a hostname or *.domain pattern, with an optional :port", h)
	}
	if !netguard.ASCIIHost(rest) {
		return fmt.Errorf("egress host %q holds a byte outside ASCII or a percent-escape: %s", h, netguard.XNForm)
	}
	return nil
}

// asciiURLHost refuses a URL whose host, as url.Parse gives it (escapes
// decoded), holds a byte outside ASCII or a '%': net/http dials what IDNA
// makes of such a host, which is not the name the allowlist and a
// credential's hosts are matched against. A URL that does not parse is left
// to the caller's own check.
func asciiURLHost(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || netguard.ASCIIHost(u.Hostname()) {
		return nil
	}
	return errors.New("its host holds a byte outside ASCII or a percent-escape: " + netguard.XNForm)
}

// HostAllowed reports whether host, an egress entry with or without a
// port, matches one of the patterns: the same port, or neither has one,
// and the same host or one under a "*.domain" pattern. Host and patterns
// are compared as written with A to Z lower-cased (netguard.LowerASCII,
// never Unicode's case rules), and a host that holds a byte outside ASCII
// or a '%' matches nothing.
func HostAllowed(patterns []string, host string) bool {
	host, port, _ := SplitHostPattern(netguard.LowerASCII(host))
	host = strings.TrimSuffix(host, ".")
	if !netguard.ASCIIHost(host) {
		return false
	}
	for _, p := range patterns {
		ph, pp, _ := SplitHostPattern(netguard.LowerASCII(p))
		if pp != port {
			continue
		}
		if ph == host {
			return true
		}
		if strings.HasPrefix(ph, "*.") && strings.HasSuffix(host, ph[1:]) {
			return true
		}
	}
	return false
}

// SplitHostPattern splits an egress entry into its host pattern and its
// port. hasPort is true when the entry has a ":", even with nothing after
// it, which ValidHostPattern refuses.
func SplitHostPattern(entry string) (host, port string, hasPort bool) {
	if h, p, err := net.SplitHostPort(entry); err == nil {
		return h, p, true
	}
	return entry, "", false
}

// Validate checks emails and role names.
func (r RBAC) Validate() error {
	var errs []error
	checkRoles := func(where string, roles []string) {
		for _, role := range roles {
			if !slices.Contains(Roles, role) {
				errs = append(errs, fmt.Errorf("%s: unknown role %q (one of %s)", where, role, strings.Join(Roles, ", ")))
			}
		}
	}
	for email, roles := range r.Users {
		if _, err := mail.ParseAddress(email); err != nil {
			errs = append(errs, fmt.Errorf("user %q is not an email address", email))
		}
		checkRoles("user "+email, roles)
	}
	for name, t := range r.Teams {
		checkRoles("team "+name, t.Roles)
	}
	if err := r.validateTeamRepos(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Validate checks names, cron expressions and time zones.
func (s Schedules) Validate() error {
	var errs []error
	seen := map[string]bool{}
	for i, sc := range s.Schedules {
		switch {
		case sc.Name == "":
			errs = append(errs, fmt.Errorf("schedules[%d]: name is required", i))
			continue
		case seen[sc.Name]:
			errs = append(errs, fmt.Errorf("schedule %s is defined twice", sc.Name))
		case sc.Skill == "":
			errs = append(errs, fmt.Errorf("schedule %s: skill is required", sc.Name))
		}
		seen[sc.Name] = true
		if _, err := ParseCron(sc.Cron, sc.Timezone); err != nil {
			errs = append(errs, fmt.Errorf("schedule %s: %w", sc.Name, err))
		}
	}
	return errors.Join(errs...)
}

// ParseCron parses a schedule's cron expression in its time zone.
func ParseCron(expr, tz string) (cron.Schedule, error) {
	if expr == "" {
		return nil, errors.New("cron is required")
	}
	if !strings.HasPrefix(expr, "TZ=") && !strings.HasPrefix(expr, "CRON_TZ=") {
		if tz == "" {
			tz = "UTC" // not the server's local zone: replicas may differ
		}
		expr = "CRON_TZ=" + tz + " " + expr
	}
	sched, err := CronParser.Parse(expr)
	if err != nil {
		return nil, fmt.Errorf("cron %q: %w", expr, err)
	}
	return sched, nil
}
