// Package skills loads factory-as-code: the .factory/ files of a repository,
// the org's skills, and the built-in skills, layered in that order. A skill
// is a role for a subagent: instructions and tool limits (SKILL.md), what
// "done" means (goals.yaml) and the sandbox it runs in (kit.yaml).
package skills

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"go.yaml.in/yaml/v3"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/sandbox"
)

// File names of a skill.
const (
	FileSkill = "SKILL.md"
	FileGoals = "goals.yaml"
	FileKit   = "kit.yaml"
)

// Layers, in resolution order: a repository's .factory/ wins over the org's
// skills, which win over the built-in ones.
const (
	LayerRepo    = "repo"
	LayerOrg     = "org"
	LayerBuiltin = "builtin"
)

// Tools a skill may list. A subagent gets the tools its skill names, plus
// the two a follow-up session adds (ToolReviewComments, ToolCheckRuns).
// ToolFlagKnowledge is the core's to give or withhold, whatever the skill
// lists: a subagent of a trusted request gets it, unless the skill or the
// session is confidential, the session is a dry run, a history eval or one
// of kōjō's own feedback, improve and curate sessions, or settings/knowledge
// turns flags off (flagsOffered in internal/core). Listing it gives nothing
// the core withholds.
const (
	ToolReadFile     = "read_file"
	ToolWriteFile    = "write_file"
	ToolEditFile     = "edit_file"
	ToolListFiles    = "list_files"
	ToolSearch       = "search"
	ToolExec         = "exec"
	ToolGitDiff      = "git_diff"
	ToolSetOutput    = "set_output"
	ToolMemorySearch = "memory_search"
	ToolMemorySave   = "memory_save"
	ToolGetIssue     = "get_issue"
	ToolListIssues   = "list_issues"
	ToolListPRs      = "list_pull_requests"
	ToolGetPR        = "get_pr"
	ToolGetPRDiff    = "get_pr_diff"
	ToolComment      = "comment"
	// ToolReviewComments and ToolCheckRuns read the review and the checks
	// of a pull request. A follow-up session on one of kōjō's pull requests
	// gives them to every subagent, whatever its skill lists.
	ToolReviewComments = "get_review_comments"
	ToolCheckRuns      = "get_check_runs"
	// ToolFlagKnowledge records that some knowledge was missing, wrong or
	// outdated. It changes nothing a skill is judged on.
	ToolFlagKnowledge = "flag_knowledge"
)

// ToolInfo describes one tool for the dashboard's picker and the docs.
type ToolInfo struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	// Sandbox is true when the tool runs in the sandbox.
	Sandbox bool `json:"sandbox"`
	// Writes is true when the tool changes the workspace.
	Writes bool `json:"writes"`
}

// Tools is the catalog of tools, in display order.
var Tools = []ToolInfo{
	{ToolReadFile, "Read a file of the workspace, optionally a line range.", true, false},
	{ToolListFiles, "List files of the workspace under a directory, optionally by glob.", true, false},
	{ToolSearch, "Search the workspace for a regular expression.", true, false},
	{ToolWriteFile, "Create or overwrite a file of the workspace.", true, true},
	{ToolEditFile, "Replace one exact occurrence of a string in a file.", true, true},
	{ToolExec, "Run a shell command in the sandbox.", true, true},
	{ToolGitDiff, "Show the changes made to the workspace so far.", true, false},
	{ToolSetOutput, "Record a named result for later skills and for the goal checks.", false, false},
	{ToolMemorySearch, "Search team memory, and the personal memory of whoever asked, for conventions, preferences and past decisions.", false, false},
	{ToolMemorySave, "Save a durable fact about the repository to team memory, or a preference of whoever asked to their personal memory.", false, false},
	{ToolGetIssue, "Read an issue and its comments.", false, false},
	{ToolListIssues, "List the repository's issues.", false, false},
	{ToolListPRs, "List the repository's pull requests: open, closed, merged or all.", false, false},
	{ToolGetPR, "Read a pull request.", false, false},
	{ToolGetPRDiff, "Read the diff of a pull request.", false, false},
	{ToolReviewComments, "Read the review of a pull request: the comments on lines of its diff and the text of each review.", false, false},
	{ToolCheckRuns, "Read the checks of a pull request's head, or of a commit, with their output where the forge keeps it.", false, false},
	{ToolComment, "Post a comment on the issue or pull request being worked on.", false, false},
	{ToolFlagKnowledge, "Report knowledge that is missing, wrong or outdated: something you looked for and did not find, or that turned out not to be true. It records a note for the people who maintain the team's knowledge and changes nothing in this task.", false, false},
}

// ToolByName finds a tool in the catalog.
func ToolByName(name string) (ToolInfo, bool) {
	for _, t := range Tools {
		if t.Name == name {
			return t, true
		}
	}
	return ToolInfo{}, false
}

// Skill is one resolved skill.
type Skill struct {
	Meta
	// Instructions is the body of SKILL.md: the subagent's system prompt.
	Instructions string `json:"instructions"`
	Goals        Goals  `json:"goals"`
	Kit          Kit    `json:"kit"`

	// Layer says where the skill came from; Revision (dashboard) or SHA
	// (git) says which version.
	Layer    string `json:"layer"`
	Revision string `json:"revision,omitempty"`
	SHA      string `json:"sha,omitempty"`
	// Overrides lists the lower layers that define the same name.
	Overrides []string `json:"overrides,omitempty"`
	// Files are the raw files the skill was parsed from.
	Files map[string]string `json:"files"`
}

// FromFactory reports whether the skill comes from a repository's .factory
// directory: the repository's layer, and not a revision written in kōjō.
// Whoever can change that repository's default branch wrote it.
func (s *Skill) FromFactory() bool {
	return s.Layer == LayerRepo && s.Revision == ""
}

// MCPSkill is the skill as settings/mcp sees it. The core, when it gives a
// run its servers, and doctor, when it warns about a server a skill does
// not get, both ask config.MCPSettings with this.
func (s *Skill) MCPSkill() config.MCPSkill {
	return config.MCPSkill{Name: s.Name, Named: s.MCP, Factory: s.FromFactory()}
}

// Meta is the front matter of SKILL.md.
type Meta struct {
	Name        string `yaml:"name" json:"name"`
	Description string `yaml:"description" json:"description"`
	// ModelTier is the tier the subagent runs on. Default fast.
	ModelTier string `yaml:"model_tier,omitempty" json:"model_tier,omitempty"`
	// Tools are the only tools the subagent gets.
	Tools []string `yaml:"tools,omitempty" json:"tools,omitempty"`
	// Kit is the path of the kit file, relative to the skill. Default
	// ./kit.yaml.
	Kit string `yaml:"kit,omitempty" json:"kit,omitempty"`
	// Outputs names the values the skill must record with set_output.
	Outputs []string `yaml:"outputs,omitempty" json:"outputs,omitempty"`
	// MaxSteps bounds the model turns of each attempt. Default 40.
	MaxSteps int `yaml:"max_steps,omitempty" json:"max_steps,omitempty"`
	// Confidential keeps the skill's report off the forge: on a repository
	// that is not private the closing comment on the issue or pull request
	// is a pointer to the dashboard, not the report. Security audits set
	// it, so an unfixed vulnerability is not published. It does not cover a
	// chat thread the request came from (that is the team's own space), and
	// a confidential skill should not list the comment tool.
	Confidential bool `yaml:"confidential,omitempty" json:"confidential,omitempty"`
	// MCP names the MCP servers of settings/mcp the skill uses, besides
	// the ones whose own skills list names it. Naming a server gets it only
	// when the server has no skills list: a list is a limit.
	MCP []string `yaml:"mcp,omitempty" json:"mcp,omitempty"`
}

// Goals is goals.yaml: the acceptance criteria the goal critic enforces.
type Goals struct {
	// MaxAttempts is how many times the subagent may try. Default 3.
	MaxAttempts int `yaml:"max_attempts,omitempty" json:"max_attempts,omitempty"`
	// Checks are commands that must exit 0, run in order in the sandbox.
	Checks      []Check     `yaml:"checks,omitempty" json:"checks,omitempty"`
	Constraints Constraints `yaml:"constraints,omitempty" json:"constraints,omitempty"`
	// Judge is the rubric a model grades the result against, after the
	// deterministic checks passed.
	Judge *Judge `yaml:"judge,omitempty" json:"judge,omitempty"`
}

// Check is one deterministic check.
type Check struct {
	Name string `yaml:"name" json:"name"`
	// Run is a shell command. ${NAME} expands to a skill input or output.
	Run string `yaml:"run" json:"run"`
	// Timeout bounds the command. Default 10m.
	Timeout config.Duration `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	// ExpectFailure inverts the check: the command must exit non-zero (a
	// reproduction test must fail before the fix).
	ExpectFailure bool `yaml:"expect_failure,omitempty" json:"expect_failure,omitempty"`
	// SkipIfUnset skips the check while one of the ${NAME}s it uses has no
	// value, instead of failing it.
	SkipIfUnset bool `yaml:"skip_if_unset,omitempty" json:"skip_if_unset,omitempty"`
	// OnBase runs the check on the code from before the pull request, with
	// the session's changes on top: the files the pull request changed and
	// the session did not are put back at the merge base for the run. A
	// session without a pull request reports it skipped.
	OnBase bool `yaml:"on_base,omitempty" json:"on_base,omitempty"`
}

// HasOnBase reports whether a check of the skill runs on the code from
// before the pull request, so the session must find its merge base.
func (s *Skill) HasOnBase() bool {
	for _, c := range s.Goals.Checks {
		if c.OnBase {
			return true
		}
	}
	return false
}

// TestsPattern is the allowed_paths entry that matches test files, as
// internal/testpaths tells them.
const TestsPattern = "@tests"

// Constraints bound the diff a skill may produce.
type Constraints struct {
	// MaxChangedLines caps added plus removed lines. Zero means no cap.
	MaxChangedLines int `yaml:"max_changed_lines,omitempty" json:"max_changed_lines,omitempty"`
	// ForbiddenPaths are globs the skill must not change.
	ForbiddenPaths []string `yaml:"forbidden_paths,omitempty" json:"forbidden_paths,omitempty"`
	// RequiredPaths are globs of which at least one file must change.
	RequiredPaths []string `yaml:"required_paths,omitempty" json:"required_paths,omitempty"`
	// AllowedPaths are globs every changed path must match, or @tests for
	// test files (internal/testpaths). A deletion and both sides of a rename
	// count. An entry whose ${NAME} has no value matches nothing.
	AllowedPaths []string `yaml:"allowed_paths,omitempty" json:"allowed_paths,omitempty"`
	// NoChanges requires the workspace to be left untouched (reviews).
	NoChanges bool `yaml:"no_changes,omitempty" json:"no_changes,omitempty"`
}

// Judge is the rubric-based check.
type Judge struct {
	Rubric string `yaml:"rubric" json:"rubric"`
	// ModelTier is the tier of the judge. Default strong.
	ModelTier string `yaml:"model_tier,omitempty" json:"model_tier,omitempty"`
}

// Kit is kit.yaml: the sandbox a skill runs in.
type Kit struct {
	// Image is the container image. Empty means the deployment's default
	// toolchain image.
	Image       string            `yaml:"image,omitempty" json:"image,omitempty"`
	Resources   sandbox.Resources `yaml:"resources,omitempty" json:"resources,omitempty"`
	NeedsDocker bool              `yaml:"needs_docker,omitempty" json:"needs_docker,omitempty"`
	Egress      Egress            `yaml:"egress,omitempty" json:"egress,omitempty"`
	// Credentials name the credentials the proxy injects.
	Credentials []sandbox.CredentialRef `yaml:"credentials,omitempty" json:"credentials,omitempty"`
	// Setup are commands run in the sandbox before the skill's first run in
	// a session (install a toolchain, warm a cache). They run once per
	// skill and session, with the kit's egress allowlist in force.
	Setup []string `yaml:"setup,omitempty" json:"setup,omitempty"`
}

// Egress is the kit's allowlist. Everything else is denied.
type Egress struct {
	// Allow lists the hosts the sandbox may reach: "host" or "*.domain",
	// for ports 443 and 80, or "host:port" for another port.
	Allow []string `yaml:"allow,omitempty" json:"allow,omitempty"`
}

// NeedsSandbox reports whether any of the skill's tools runs in a sandbox,
// or its goals run commands there.
func (s *Skill) NeedsSandbox() bool {
	for _, name := range s.Tools {
		if t, ok := ToolByName(name); ok && t.Sandbox {
			return true
		}
	}
	return len(s.Goals.Checks) > 0
}

// Writes reports whether the skill can change the workspace. Requests from
// untrusted actors only ever reach skills that cannot.
func (s *Skill) Writes() bool {
	if s.Goals.Constraints.NoChanges {
		return false
	}
	for _, name := range s.Tools {
		if t, ok := ToolByName(name); ok && t.Writes {
			return true
		}
	}
	return false
}

// Tier returns the skill's model tier, defaulting to fast.
func (s *Skill) Tier() string {
	if s.ModelTier == "" {
		return "fast"
	}
	return s.ModelTier
}

// Attempts returns the number of attempts the critic allows.
func (s *Skill) Attempts() int {
	if s.Goals.MaxAttempts <= 0 {
		return 3
	}
	return s.Goals.MaxAttempts
}

// Steps returns the model turns one attempt may take.
func (s *Skill) Steps() int {
	if s.MaxSteps <= 0 {
		return 40
	}
	return s.MaxSteps
}

// Spec builds the sandbox spec of the skill.
func (s *Skill) Spec(sessionID, defaultImage string, ttl time.Duration) sandbox.SandboxSpec {
	image := s.Kit.Image
	if image == "" {
		image = defaultImage
	}
	return sandbox.SandboxSpec{
		SessionID:   sessionID,
		Skill:       s.Name,
		Image:       image,
		Resources:   s.Kit.Resources,
		Workspace:   sandbox.WorkspaceSpec{Path: sandbox.WorkspacePath, Size: s.Kit.Resources.Disk},
		Policy:      s.Policy(),
		NeedsDocker: s.Kit.NeedsDocker,
		TTL:         ttl,
	}
}

// Policy is the egress allowlist and credentials of the skill's kit.
func (s *Skill) Policy() sandbox.Policy {
	return sandbox.Policy{
		EgressAllow: slices.Clone(s.Kit.Egress.Allow),
		Credentials: slices.Clone(s.Kit.Credentials),
	}
}

var (
	nameRE   = config.SkillNameRE
	outputRE = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
	varRE    = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)
)

// Parse builds a skill from its files and validates it. files maps a file
// name (SKILL.md, goals.yaml, kit.yaml or the path the front matter's kit:
// names) to its content.
func Parse(files map[string]string) (*Skill, error) {
	raw, ok := files[FileSkill]
	if !ok || strings.TrimSpace(raw) == "" {
		return nil, errors.New("SKILL.md is missing")
	}
	front, body, err := splitFrontMatter(raw)
	if err != nil {
		return nil, fmt.Errorf("SKILL.md: %w", err)
	}
	s := &Skill{Files: files, Instructions: strings.TrimSpace(body)}
	if err := strictYAML([]byte(front), &s.Meta); err != nil {
		return nil, fmt.Errorf("SKILL.md front matter: %w", err)
	}
	if g, ok := files[FileGoals]; ok && strings.TrimSpace(g) != "" {
		if err := strictYAML([]byte(g), &s.Goals); err != nil {
			return nil, fmt.Errorf("goals.yaml: %w", err)
		}
	}
	kitFile := strings.TrimPrefix(s.Meta.Kit, "./")
	if kitFile == "" {
		kitFile = FileKit
	}
	if k, ok := files[kitFile]; ok && strings.TrimSpace(k) != "" {
		if err := strictYAML([]byte(k), &s.Kit); err != nil {
			return nil, fmt.Errorf("%s: %w", kitFile, err)
		}
	} else if s.Meta.Kit != "" {
		return nil, fmt.Errorf("kit %s named in SKILL.md is missing", s.Meta.Kit)
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	return s, nil
}

func strictYAML(b []byte, v any) error {
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	// An empty document decodes to io.EOF: that is an empty file, not an error.
	if err := dec.Decode(v); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// splitFrontMatter separates the YAML front matter from the Markdown body.
func splitFrontMatter(raw string) (front, body string, err error) {
	raw = strings.TrimPrefix(raw, "\xef\xbb\xbf")
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	if !strings.HasPrefix(raw, "---\n") {
		return "", "", errors.New("must start with a YAML front matter block (---)")
	}
	rest := raw[4:]
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return "", "", errors.New("front matter is not closed with ---")
	}
	after := rest[end+4:]
	if i := strings.IndexByte(after, '\n'); i >= 0 {
		after = after[i+1:]
	} else {
		after = ""
	}
	return rest[:end], after, nil
}

// Validate reports every problem of the skill at once.
func (s *Skill) Validate() error {
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	if !nameRE.MatchString(s.Name) {
		bad("name %q must be lowercase letters, digits and dashes", s.Name)
	}
	for i, n := range s.MCP {
		if !config.MCPNameRE.MatchString(n) {
			bad("mcp: %q is not an MCP server name (lowercase letters, digits and dashes, 1 to 20)", n)
		} else if slices.Contains(s.MCP[:i], n) {
			bad("mcp: %q is listed twice", n)
		}
	}
	if strings.TrimSpace(s.Description) == "" {
		bad("description is required: the orchestrator chooses skills by it")
	}
	if s.Instructions == "" {
		bad("SKILL.md has no instructions after the front matter")
	}
	seen := map[string]bool{}
	for _, t := range s.Tools {
		if _, ok := ToolByName(t); !ok {
			bad("unknown tool %q", t)
		}
		if seen[t] {
			bad("tool %q is listed twice", t)
		}
		seen[t] = true
	}
	for _, o := range s.Outputs {
		if !outputRE.MatchString(o) {
			bad("output %q must be UPPER_SNAKE_CASE", o)
		}
	}
	if len(s.Outputs) > 0 && !seen[ToolSetOutput] {
		bad("outputs are declared but the set_output tool is not listed")
	}
	if s.MaxSteps < 0 || s.MaxSteps > 200 {
		bad("max_steps must be between 1 and 200")
	}

	if s.Goals.MaxAttempts < 0 || s.Goals.MaxAttempts > 10 {
		bad("goals: max_attempts must be between 1 and 10")
	}
	names := map[string]bool{}
	for i, c := range s.Goals.Checks {
		switch {
		case c.Name == "":
			bad("goals: checks[%d] needs a name", i)
		case names[c.Name]:
			bad("goals: check %q is defined twice", c.Name)
		}
		names[c.Name] = true
		if strings.TrimSpace(c.Run) == "" {
			bad("goals: check %q needs a run command", c.Name)
		}
	}
	for _, list := range [][]string{s.Goals.Constraints.ForbiddenPaths, s.Goals.Constraints.RequiredPaths} {
		for _, g := range list {
			if !doublestar.ValidatePattern(g) {
				bad("goals: %q is not a valid glob", g)
			}
		}
	}
	for _, g := range s.Goals.Constraints.AllowedPaths {
		switch {
		case g == TestsPattern:
		case strings.HasPrefix(g, "@"):
			bad("goals: %q is neither a glob nor %s", g, TestsPattern)
		case !doublestar.ValidatePattern(g):
			bad("goals: %q is not a valid glob", g)
		}
	}
	if s.Goals.Constraints.MaxChangedLines < 0 {
		bad("goals: max_changed_lines cannot be negative")
	}
	if s.Goals.Constraints.NoChanges && (len(s.Goals.Constraints.RequiredPaths) > 0) {
		bad("goals: no_changes contradicts required_paths")
	}
	if j := s.Goals.Judge; j != nil && strings.TrimSpace(j.Rubric) == "" {
		bad("goals: judge needs a rubric")
	}

	for _, h := range s.Kit.Egress.Allow {
		if err := config.ValidHostPattern(h); err != nil {
			bad("kit: %w", err)
		}
	}
	creds := map[string]bool{}
	for _, c := range s.Kit.Credentials {
		if c.Name == "" {
			bad("kit: a credential needs a name")
			continue
		}
		if creds[c.Name] {
			bad("kit: credential %q is listed twice", c.Name)
		}
		creds[c.Name] = true
		for _, h := range c.Hosts {
			if !config.HostAllowed(s.Kit.Egress.Allow, h) {
				bad("kit: credential %s is for host %s, which is not in egress.allow", c.Name, h)
			}
		}
	}
	return errors.Join(errs...)
}

// CheckLimits verifies the kit stays inside what an admin allowed for the
// scope: a skill cannot widen egress or add credentials on its own.
func (s *Skill) CheckLimits(l config.EgressLimits) error {
	var errs []error
	for _, h := range s.Kit.Egress.Allow {
		if !hostWithin(l.AllowedHosts, h) {
			errs = append(errs, fmt.Errorf("egress host %s is not on the admin-approved allowlist", h))
		}
	}
	for _, c := range s.Kit.Credentials {
		if !slices.Contains(l.AllowedCredentials, c.Name) {
			errs = append(errs, fmt.Errorf("credential %s is not approved for this scope", c.Name))
		}
	}
	return errors.Join(errs...)
}

// hostWithin reports whether a kit's host pattern is covered by the limits:
// exactly listed, or inside an approved wildcard, for the same port. An
// entry without a port is for 443 and 80, so it neither covers nor is
// covered by one that names a port.
func hostWithin(allowed []string, h string) bool {
	if slices.Contains(allowed, h) {
		return true
	}
	host, port, _ := config.SplitHostPattern(h)
	if strings.HasPrefix(host, "*.") {
		// A wildcard is only covered by the same or a broader wildcard.
		for _, a := range allowed {
			ah, ap, _ := config.SplitHostPattern(a)
			if ap == port && strings.HasPrefix(ah, "*.") && strings.HasSuffix(host[1:], ah[1:]) {
				return true
			}
		}
		return false
	}
	return config.HostAllowed(allowed, h)
}

// Vars returns the ${NAME}s a check's command uses.
func (c Check) Vars() []string {
	var out []string
	for _, m := range varRE.FindAllStringSubmatch(c.Run, -1) {
		if !slices.Contains(out, m[1]) {
			out = append(out, m[1])
		}
	}
	return out
}

// Expand replaces ${NAME} in a check's command with shell-quoted values. It
// reports the names that have no value.
func (c Check) Expand(values map[string]string) (cmd string, unset []string) {
	cmd = varRE.ReplaceAllStringFunc(c.Run, func(m string) string {
		name := varRE.FindStringSubmatch(m)[1]
		v, ok := values[name]
		if !ok || v == "" {
			if !slices.Contains(unset, name) {
				unset = append(unset, name)
			}
			return "''"
		}
		return ShellQuote(v)
	})
	return cmd, unset
}

// ShellQuote quotes s for a POSIX shell. Values a model produced are data:
// they never become shell syntax.
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Set is the skills one repository resolves to.
type Set struct {
	Skills map[string]*Skill
	// RepoSHA is the commit the repository layer was read at.
	RepoSHA string
	// AgentsMD is the repository's AGENTS.md, when it has one.
	AgentsMD string
	// Knowledge is the seed knowledge under .factory/memory/, concatenated.
	Knowledge string
	// MemoryFiles are the files Knowledge was built from, by their path
	// under .factory/memory (RepoLayer.MemoryFiles).
	MemoryFiles map[string]string
	// Problems are skills that failed to load, by "layer/name". A broken
	// skill is skipped, so the next layer's version is used.
	Problems map[string]string
}

// Names returns the skill names, sorted.
func (s *Set) Names() []string {
	out := make([]string, 0, len(s.Skills))
	for n := range s.Skills {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
