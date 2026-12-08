package core

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/skills"
)

// SkillChange is what a proposed version of a skill changes, as far as the
// limits on a proposal go. It is found by comparing the two parsed skills,
// never by asking the model that wrote the proposal.
type SkillChange struct {
	// Widens lists every way the proposed version can do more than the one
	// in use: a new tool, another kit, a higher model tier. A proposal with
	// any of these is refused.
	Widens []string `json:"widens"`
	// Loosens lists every way the proposed goals are easier to meet. These
	// are allowed, and shown to the approver next to the diff.
	Loosens []string `json:"loosens"`
}

// tierRank orders the two tiers every install has. Any other tier is a name
// kōjō cannot rank, so a proposal may not move a skill to or from one.
var tierRank = map[string]int{"fast": 0, "strong": 1}

// CompareSkills reports what next widens and loosens against cur, the
// version in use.
//
// A proposal may rewrite the instructions, the description, the outputs and
// the goals. Everything that decides what the skill can reach or spend is
// fixed: its tools (it may drop some), the MCP servers its front matter
// names (it may drop some), its kit (image, resources, egress,
// credentials, Docker, setup commands), its model tier (it may go down),
// whether it may change the workspace and whether its report is
// confidential. Files other than SKILL.md and goals.yaml, the kit file
// among them, may not change at all.
func CompareSkills(cur, next *skills.Skill) SkillChange {
	var c SkillChange
	widen := func(format string, a ...any) { c.Widens = append(c.Widens, fmt.Sprintf(format, a...)) }
	loosen := func(format string, a ...any) { c.Loosens = append(c.Loosens, fmt.Sprintf(format, a...)) }

	if next.Name != cur.Name {
		widen("the skill is renamed from %s to %s", cur.Name, next.Name)
	}
	for _, t := range next.Tools {
		if !slices.Contains(cur.Tools, t) {
			widen("the tool %s is added", t)
		}
	}
	// A server named in mcp: gives the skill that server's tools when the
	// server has no skills list, and with them what the server's credential
	// reaches (settings/mcp).
	for _, name := range next.MCP {
		if !slices.Contains(cur.MCP, name) {
			widen("the MCP server %s is added", name)
		}
	}
	if a, b := cur.Tier(), next.Tier(); a != b {
		ra, okA := tierRank[a]
		rb, okB := tierRank[b]
		if !okA || !okB || rb > ra {
			widen("the model tier changes from %s to %s", a, b)
		}
	}
	if !reflect.DeepEqual(normalKit(cur.Kit), normalKit(next.Kit)) || strings.TrimPrefix(cur.Meta.Kit, "./") != strings.TrimPrefix(next.Meta.Kit, "./") {
		widen("the sandbox kit changes (%s)", kitDifference(cur.Kit, next.Kit))
	}
	// A proposal writes SKILL.md and goals.yaml. Every other file of the
	// skill, the kit file first of all, stays exactly as it is: even a
	// change that parses to the same kit is not the proposal's to make.
	for _, name := range otherFiles(cur.Files, next.Files) {
		widen("the file %s changes: a proposal may change SKILL.md and goals.yaml only", name)
	}
	if cur.Confidential && !next.Confidential {
		widen("the skill's report is no longer confidential")
	}
	if cur.Goals.Constraints.NoChanges && !next.Goals.Constraints.NoChanges {
		widen("no_changes is removed: the skill could change the workspace")
	}
	if !cur.NeedsSandbox() && next.NeedsSandbox() {
		widen("the skill would get a sandbox: it has none now")
	}
	if a, b := cur.Steps(), next.Steps(); b > a {
		loosen("max_steps raised from %d to %d: each attempt may take more model turns", a, b)
	}
	// The critic fails a result that did not record every output.
	for _, name := range cur.Outputs {
		if !slices.Contains(next.Outputs, name) {
			loosen("the output %s is no longer required", name)
		}
	}

	// A check is a shell command. A skill whose subagent already has the
	// exec tool can run any command in its sandbox, so a new or rewritten
	// check gives it nothing. A skill without exec would gain one.
	if !slices.Contains(cur.Tools, skills.ToolExec) {
		before := map[string]string{}
		for _, ch := range cur.Goals.Checks {
			before[ch.Name] = strings.TrimSpace(ch.Run)
		}
		for _, ch := range next.Goals.Checks {
			if run, ok := before[ch.Name]; !ok || run != strings.TrimSpace(ch.Run) {
				widen("the check %q runs a command the skill does not run now, and the skill has no exec tool", ch.Name)
			}
		}
	}

	compareGoals(cur.Goals, next.Goals, widen, loosen)
	return c
}

func compareGoals(cur, next skills.Goals, widen, loosen func(string, ...any)) {
	attempts := func(g skills.Goals) int {
		if g.MaxAttempts <= 0 {
			return 3
		}
		return g.MaxAttempts
	}
	if a, b := attempts(cur), attempts(next); b > a {
		loosen("max_attempts raised from %d to %d", a, b)
	}

	after := map[string]skills.Check{}
	for _, ch := range next.Checks {
		after[ch.Name] = ch
	}
	for _, old := range cur.Checks {
		now, ok := after[old.Name]
		if !ok {
			loosen("the check %q is removed", old.Name)
			continue
		}
		if strings.TrimSpace(old.Run) != strings.TrimSpace(now.Run) {
			loosen("the command of the check %q changes from `%s` to `%s`", old.Name, oneLine(old.Run), oneLine(now.Run))
		}
		if old.ExpectFailure != now.ExpectFailure {
			if now.ExpectFailure {
				loosen("the check %q gains expect_failure: it must now fail instead of pass", old.Name)
			} else {
				loosen("the check %q loses expect_failure: it must now pass instead of fail", old.Name)
			}
		}
		if old.OnBase && !now.OnBase {
			loosen("the check %q loses on_base: it runs on the pull request's head instead of the code from before it", old.Name)
		}
		if !old.SkipIfUnset && now.SkipIfUnset {
			loosen("the check %q gains skip_if_unset: it is skipped when its value was not recorded", old.Name)
		}
		if a, b := checkTimeout(old), checkTimeout(now); b > a {
			loosen("the timeout of the check %q is raised from %s to %s", old.Name, a, b)
		}
	}

	a, b := cur.Constraints, next.Constraints
	switch {
	case a.MaxChangedLines > 0 && b.MaxChangedLines == 0:
		loosen("max_changed_lines is removed (it was %d)", a.MaxChangedLines)
	case a.MaxChangedLines > 0 && b.MaxChangedLines > a.MaxChangedLines:
		loosen("max_changed_lines raised from %d to %d", a.MaxChangedLines, b.MaxChangedLines)
	}
	for _, p := range a.ForbiddenPaths {
		if !slices.Contains(b.ForbiddenPaths, p) {
			loosen("the forbidden path %s is removed", p)
		}
	}
	// At least one file under required_paths must change: dropping the list
	// or adding a pattern to it gives the skill more ways to satisfy it.
	if len(a.RequiredPaths) > 0 {
		if len(b.RequiredPaths) == 0 {
			loosen("required_paths is removed (it was %s)", strings.Join(a.RequiredPaths, ", "))
		}
		for _, p := range b.RequiredPaths {
			if !slices.Contains(a.RequiredPaths, p) {
				loosen("the pattern %s is added to required_paths: a change there now satisfies it", p)
			}
		}
	}
	// Every changed file must match allowed_paths: dropping the list or
	// adding a pattern to it lets the skill change more. A list where there
	// was none only narrows it.
	if len(a.AllowedPaths) > 0 {
		if len(b.AllowedPaths) == 0 {
			loosen("allowed_paths is removed (it was %s)", strings.Join(a.AllowedPaths, ", "))
		}
		for _, p := range b.AllowedPaths {
			if !slices.Contains(a.AllowedPaths, p) {
				loosen("the pattern %s is added to allowed_paths: changes there are now allowed", p)
			}
		}
	}

	switch {
	case cur.Judge == nil:
	case next.Judge == nil:
		loosen("the judge and its rubric are removed")
	default:
		kept := map[string]bool{}
		for _, line := range rubricItems(next.Judge.Rubric) {
			kept[line] = true
		}
		for _, line := range rubricItems(cur.Judge.Rubric) {
			if !kept[line] {
				loosen("the rubric item %q is dropped or reworded", clip(line, 160))
			}
		}
	}
	if next.Judge != nil {
		// A judge the proposal adds is compared with the default tier.
		before := "strong"
		if cur.Judge != nil {
			before = judgeTier(cur.Judge)
		}
		if now := judgeTier(next.Judge); now != before {
			rb, okB := tierRank[before]
			rn, okN := tierRank[now]
			switch {
			case !okB || !okN || rn > rb:
				widen("the judge's model tier changes from %s to %s", before, now)
			case cur.Judge != nil:
				loosen("the judge's model tier is lowered from %s to %s", before, now)
			}
		}
	}
}

func judgeTier(j *skills.Judge) string {
	if j.ModelTier == "" {
		return "strong"
	}
	return j.ModelTier
}

// checkTimeout is the time a check may take: its own, or the critic's
// default.
func checkTimeout(c skills.Check) time.Duration {
	if d := c.Timeout.D(); d > 0 {
		return d
	}
	return 10 * time.Minute
}

// rubricItems splits a rubric into its items: its non-empty lines, without
// the list marker and with whitespace folded, so re-wrapping or re-indenting
// a rubric drops nothing.
func rubricItems(rubric string) []string {
	var out []string
	for _, line := range strings.Split(rubric, "\n") {
		line = strings.Join(strings.Fields(line), " ")
		line = strings.TrimSpace(strings.TrimLeft(line, "-*•"))
		if line != "" {
			out = append(out, strings.ToLower(line))
		}
	}
	return out
}

func oneLine(s string) string {
	return clip(strings.Join(strings.Fields(s), " "), 120)
}

// otherFiles names the files besides SKILL.md and goals.yaml that differ
// between two versions of a skill: changed, added or removed. Line endings
// and surrounding blank lines do not count.
func otherFiles(cur, next map[string]string) []string {
	norm := func(s string) string { return strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n")) }
	var out []string
	seen := map[string]bool{}
	for _, files := range []map[string]string{cur, next} {
		for name := range files {
			if seen[name] || name == skills.FileSkill || name == skills.FileGoals {
				continue
			}
			seen[name] = true
			a, inCur := cur[name]
			b, inNext := next[name]
			if inCur != inNext && norm(a+b) == "" {
				continue // an empty file is no file
			}
			if inCur != inNext || norm(a) != norm(b) {
				out = append(out, name)
			}
		}
	}
	slices.Sort(out)
	return out
}

// normalKit makes two kits comparable: nil and empty lists are the same.
func normalKit(k skills.Kit) skills.Kit {
	k.Egress.Allow = append([]string{}, k.Egress.Allow...)
	k.Setup = append([]string{}, k.Setup...)
	creds := k.Credentials
	k.Credentials = nil
	for _, c := range creds {
		c.Hosts = append([]string{}, c.Hosts...)
		k.Credentials = append(k.Credentials, c)
	}
	return k
}

// kitDifference names the parts of the kit that differ.
func kitDifference(a, b skills.Kit) string {
	a, b = normalKit(a), normalKit(b)
	var parts []string
	if a.Image != b.Image {
		parts = append(parts, "image")
	}
	if a.Resources != b.Resources {
		parts = append(parts, "resources")
	}
	if a.NeedsDocker != b.NeedsDocker {
		parts = append(parts, "needs_docker")
	}
	if !slices.Equal(a.Egress.Allow, b.Egress.Allow) {
		parts = append(parts, "egress")
	}
	if !reflect.DeepEqual(a.Credentials, b.Credentials) {
		parts = append(parts, "credentials")
	}
	if !slices.Equal(a.Setup, b.Setup) {
		parts = append(parts, "setup")
	}
	if len(parts) == 0 {
		return "the kit file is another one"
	}
	return strings.Join(parts, ", ")
}
