package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
)

// Provenance: which step of the session wrote each changed line.
//
// After each tool call that can change the workspace (write_file,
// edit_file, exec), the core snapshots every repository the session may
// publish as a commit on a scratch ref in the sandbox (refs/kojo/provenance)
// whose subject names the step. Before each attempt of a subagent it
// snapshots too, naming no step, so what changed in between (a kit's setup,
// the critic's checks, a workspace carried over) is not credited to the
// next tool call; the reference and linked clones happen before any
// snapshot. A snapshot whose tree did not change makes no commit.
//
// The commits are written with git commit-tree from an index of their own
// (.git/kojo-provenance-index): the working tree, the index the core's
// diffs stage into, HEAD and the branches stay as they are. The critic's
// diff and what is published are read from the working tree, so no scratch
// commit reaches either. The session's repository is snapshotted without
// .kojo/refs and .kojo/linked; each writable linked repository has a chain
// of its own, in its own .git.
//
// When the session ends with a change, git blame over base..head maps each
// added line of the final version to the snapshot that last wrote it, and
// git blame --reverse maps each removed line to the last snapshot that still
// had it: the snapshot after that one removed it. Both are cut to the line
// ranges of the published diff. The core holds each chain's head in its
// checkpoint and reads the step IDs from the commits that head reaches;
// an ID that is not a tool call of this session counts as no step.
//
// Provenance never fails a session. The first failure stops the recording,
// and the result says that provenance is missing and why.

const (
	provenanceRef   = "refs/kojo/provenance"
	provenanceIndex = "kojo-provenance-index"
	// rootChain names the session's own repository among the chains.
	rootChain = "."
	// noStep is the step a snapshot names when no tool call made it.
	noStep = "-"

	maxSnapshots      = 1000
	snapshotTimeout   = time.Minute
	analysisTimeout   = 2 * time.Minute
	maxAnalysisOutput = 4 << 20
	// maxBlocks bounds the blocks kept in a session's result; the files
	// past it are listed without blocks.
	maxBlocks      = 2000
	maxIntentRunes = 120
)

// provenanceState is the provenance part of a session's checkpoint.
type provenanceState struct {
	// Heads is the newest snapshot of each chain: "." for the session's
	// own repository, a linked repository's name otherwise.
	Heads map[string]string `json:"heads,omitempty"`
	// Trees are the heads' trees, so that a snapshot that changed
	// nothing needs no more than staging and writing the tree.
	Trees map[string]string `json:"trees,omitempty"`
	// Snapshots counts the snapshot commits, to bound them.
	Snapshots int `json:"snapshots,omitempty"`
	// Failed says why recording stopped.
	Failed string `json:"failed,omitempty"`
}

// purposeHelp describes the optional purpose argument of the tools that
// change the workspace: the intent a step's lines are shown with.
const purposeHelp = "Optional. One short line on why you make this change; reviewers see it next to the lines it wrote."

// changesWorkspace reports whether a tool can change the workspace, and so
// is followed by a snapshot.
func changesWorkspace(tool string) bool {
	return tool == skills.ToolWriteFile || tool == skills.ToolEditFile || tool == skills.ToolExec
}

type provChain struct{ name, dir, base string }

// provenanceChains are the repositories a snapshot covers: the session's
// own and each writable linked repository, the ones that can be published.
func (r *run) provenanceChains() []provChain {
	var out []provChain
	if r.st.BaseSHA != "" {
		out = append(out, provChain{rootChain, ".", r.st.BaseSHA})
	}
	for i := range r.st.Linked {
		if l := &r.st.Linked[i]; l.cloned() && l.Writable {
			out = append(out, provChain{l.Name, l.dir(), l.BaseSHA})
		}
	}
	return out
}

// snapshotScript commits the tree of each chain listed in KOJO_CHAINS (name,
// directory, parent and its tree or "-" for none yet, base; tab-separated,
// one per line) on top of its parent, unless the tree is the parent's. A
// parent the repository does not have (a sandbox that was replaced) starts
// the chain again from the base. It prints one line per chain: the name,
// then same or new with the head and its tree, gone, or error and why.
const snapshotScript = `ws=$(pwd)
fail() { printf '%s\terror\t%s\n' "$name" "$(printf '%s' "$1" | tr '\t\n' '  ' | cut -c1-300)"; }
printf '%s\n' "$KOJO_CHAINS" | while IFS='	' read -r name dir parent ptree base; do
  [ -n "$name" ] || continue
  gd="$ws/$dir/.git"
  if [ ! -d "$gd" ] || ! cd "$ws/$dir" 2>/dev/null; then printf '%s\tgone\n' "$name"; continue; fi
  export GIT_INDEX_FILE="$gd/` + provenanceIndex + `"
  [ -f "$GIT_INDEX_FILE" ] || cp "$gd/index" "$GIT_INDEX_FILE" 2>/dev/null || :
  out=$(git add -A . 2>&1) || { fail "git add: $out"; continue; }
  if [ "$dir" = . ] && [ -d "$KOJO_STATE_DIR" ]; then
    out=$(git rm -r -q --cached --ignore-unmatch -- "$KOJO_REFS_DIR" "$KOJO_LINKED_DIR" 2>&1) || { fail "git rm: $out"; continue; }
  fi
  tree=$(git write-tree 2>&1) || { fail "git write-tree: $tree"; continue; }
  reset=
  while :; do
    if [ "$parent" = - ]; then
      parent=$base
      ptree=$(git rev-parse -q --verify "$base^{tree}" 2>/dev/null) || { fail "the base commit is not in the repository"; break; }
    fi
    if [ "$tree" = "$ptree" ]; then printf '%s\tsame\t%s\t%s\t%s\n' "$name" "$parent" "$tree" "$reset"; break; fi
    if c=$(git commit-tree --no-gpg-sign "$tree" -p "$parent" -m "kojo-step $KOJO_STEP" 2>&1); then
      git -c core.hooksPath=/dev/null update-ref "$KOJO_REF" "$c" >/dev/null 2>&1 || :
      printf '%s\tnew\t%s\t%s\t%s\n' "$name" "$c" "$tree" "$reset"
      break
    fi
    [ -z "$reset" ] && [ "$parent" != "$base" ] || { fail "git commit-tree: $c"; break; }
    reset=reset
    parent=-
  done
done
`

var shaRE = regexp.MustCompile(`^[0-9a-f]{40,64}$`)

// recordProvenance snapshots the repositories the session may publish.
// step is the tool call that just ran, or empty for changes no tool call
// made. It never fails: the first error stops the recording, which the
// session's result reports.
func (r *run) recordProvenance(ctx context.Context, sb sandbox.Sandbox, step string) {
	if sb == nil || ctx.Err() != nil {
		return
	}
	ps := r.st.Provenance
	if ps == nil {
		ps = &provenanceState{}
		r.st.Provenance = ps
	}
	if ps.Failed != "" {
		return
	}
	chains := r.provenanceChains()
	if len(chains) == 0 {
		return
	}
	if ps.Snapshots >= maxSnapshots {
		ps.Failed = fmt.Sprintf("the session changed the workspace in more than %d steps; recording stopped there", maxSnapshots)
		r.log.Warn("provenance: recording stopped", "reason", ps.Failed)
		return
	}
	if ps.Heads == nil || ps.Trees == nil {
		ps.Heads, ps.Trees = map[string]string{}, map[string]string{}
	}
	var list strings.Builder
	for _, c := range chains {
		parent, tree := ps.Heads[c.name], ps.Trees[c.name]
		if parent == "" || tree == "" {
			parent, tree = "-", "-"
		}
		fmt.Fprintf(&list, "%s\t%s\t%s\t%s\t%s\n", c.name, c.dir, parent, tree, c.base)
	}
	env := withGitEnv(map[string]string{"KOJO_CHAINS": list.String(), "KOJO_STEP": firstNonEmpty(step, noStep),
		"KOJO_REF": provenanceRef, "KOJO_STATE_DIR": ".kojo", "KOJO_REFS_DIR": referencesDir, "KOJO_LINKED_DIR": linkedDir,
		"GIT_AUTHOR_NAME": "kojo", "GIT_AUTHOR_EMAIL": "kojo@users.noreply.invalid",
		"GIT_COMMITTER_NAME": "kojo", "GIT_COMMITTER_EMAIL": "kojo@users.noreply.invalid"})
	res, err := sb.Exec(ctx, sandbox.ExecRequest{Script: snapshotScript, Dir: sandbox.WorkspacePath, Env: env,
		Timeout: snapshotTimeout, MaxOutput: 64 << 10})
	switch {
	case err != nil:
		ps.Failed = "a snapshot of the workspace could not run: " + clip(err.Error(), 300)
	case res.TimedOut:
		ps.Failed = fmt.Sprintf("a snapshot of the workspace took longer than %s", snapshotTimeout)
	case res.ExitCode != 0:
		ps.Failed = fmt.Sprintf("a snapshot of the workspace failed (exit %d): %s", res.ExitCode, clip(strings.TrimSpace(res.Stderr+res.Stdout), 300))
	default:
		ps.Failed = ps.apply(res.Stdout, chains)
	}
	if ps.Failed != "" {
		r.log.Warn("provenance: recording stopped", "reason", ps.Failed)
	}
}

// apply reads the snapshot script's output into the heads. It returns why
// recording must stop, or "".
func (ps *provenanceState) apply(out string, chains []provChain) string {
	known := map[string]bool{}
	for _, c := range chains {
		known[c.name] = true
	}
	seen := 0
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		f := strings.Split(line, "\t")
		if len(f) < 2 || !known[f[0]] {
			continue
		}
		seen++
		switch f[1] {
		case "gone":
			// A linked repository a subagent removed: the critic fails
			// the run, and nothing of it is published.
		case "error":
			return fmt.Sprintf("a snapshot of %s failed: %s", chainLabel(f[0]), strings.Join(f[2:], " "))
		case "same", "new":
			if len(f) < 4 || !shaRE.MatchString(f[2]) || !shaRE.MatchString(f[3]) {
				return fmt.Sprintf("a snapshot of %s gave no commit", chainLabel(f[0]))
			}
			ps.Heads[f[0]], ps.Trees[f[0]] = f[2], f[3]
			if f[1] == "new" {
				ps.Snapshots++
			}
		}
	}
	if seen == 0 {
		return "a snapshot of the workspace reported nothing"
	}
	return ""
}

func chainLabel(name string) string {
	if name == rootChain {
		return "the session's repository"
	}
	return "the linked repository " + name
}

// analysisScript reads, for each file in KOJO_FILES (status, a tab, the
// path; one per line), the hunks of the diff from KOJO_BASE to KOJO_HEAD,
// the blame of its added lines, the reverse blame of its removed lines and
// the last snapshot that changed it, then the chain's commits. Sections
// start with a line \001 and a letter.
const analysisScript = `cd "$KOJO_DIR" || exit 3
export GIT_LITERAL_PATHSPECS=1
range="$KOJO_BASE..$KOJO_HEAD"
group='^[0-9a-f]{40,64} [0-9]+ [0-9]+ [0-9]+$'
printf '%s\n' "$KOJO_FILES" | while IFS= read -r line; do
  [ -n "$line" ] || continue
  st=${line%%	*}
  p=${line#*	}
  printf '\001F\n'
  git diff -U0 --no-color --no-ext-diff --no-textconv --no-renames "$KOJO_BASE" "$KOJO_HEAD" -- "$p" 2>/dev/null | grep '^@@ '
  printf '\001B\n'
  [ "$st" = D ] || git blame --incremental "$range" -- "$p" 2>/dev/null | grep -E "$group"
  printf '\001R\n'
  [ "$st" = A ] || git blame --incremental --reverse "$range" -- "$p" 2>/dev/null | grep -E "$group"
  printf '\001W\n'
  git log -1 --format=%H "$range" -- "$p" 2>/dev/null
done
printf '\001L\n'
git log --format='%H %P %s' "$range" || exit 4
printf '\001E\n'
`

// provenance works out where each changed line of parts came from. It
// never fails: what could not be worked out is reported in the result.
func (r *run) provenance(ctx context.Context, sb sandbox.Sandbox, parts []repoChange) *store.Provenance {
	if sb == nil || len(parts) == 0 {
		return nil
	}
	// What changed after the last tool call (the last checks of the goal
	// critic) belongs to no step.
	r.recordProvenance(ctx, sb, "")
	p := &store.Provenance{}
	ps := r.st.Provenance
	switch {
	case ps == nil || len(ps.Heads) == 0:
		p.Missing = "no snapshot of the workspace was recorded"
	case ps.Failed != "":
		p.Missing = ps.Failed
	}
	if p.Missing != "" {
		r.log.Warn("provenance is missing", "reason", p.Missing)
		return p
	}
	steps, err := r.e.Store.ListSteps(ctx, r.ses.ID)
	if err != nil {
		p.Missing = "the session's steps could not be read: " + clip(err.Error(), 300)
		r.log.Warn("provenance is missing", "reason", p.Missing)
		return p
	}
	idx := newStepIndex(steps)
	budget := maxBlocks
	used := map[string]bool{}
	for i := range parts {
		c := &parts[i]
		rp := store.RepoProvenance{Repo: c.repo(r)}
		name, base := rootChain, r.st.BaseSHA
		if c.linked != nil {
			rp.Dir, name, base = c.linked.dir(), c.linked.Name, c.linked.BaseSHA
		}
		head := ps.Heads[name]
		if head == "" || head == base {
			rp.Missing = "no snapshot of this repository was recorded"
		} else if err := r.analyse(ctx, sb, c, &rp, firstNonEmpty(rp.Dir, "."), base, head, idx, &budget, used); err != nil {
			rp.Files, rp.Missing = nil, err.Error()
		}
		if rp.Missing != "" {
			r.log.Warn("provenance is missing for a repository", "repo", rp.Repo, "reason", rp.Missing)
		}
		p.Repos = append(p.Repos, rp)
	}
	p.Truncated = budget < 0
	if len(used) > 0 {
		p.Steps = map[string]store.ProvenanceStep{}
		for id := range used {
			p.Steps[id] = idx.describe(id)
		}
	}
	return p
}

// fileTrace is what the analysis script reported for one file.
type fileTrace struct {
	hunks    []hunk
	fwd, rev []blameGroup
	last     string
}

type hunk struct{ oldStart, oldCount, newStart, newCount int }

// blameGroup is a run of lines of the blamed version, from one commit.
type blameGroup struct {
	sha         string
	line, count int
}

var (
	hunkRE  = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)
	groupRE = regexp.MustCompile(`^([0-9a-f]{40,64}) \d+ (\d+) (\d+)$`)
	chainRE = regexp.MustCompile(`^([0-9a-f]{40,64}) ([0-9a-f]{40,64}) kojo-step (\S+)$`)
)

// analyse fills rp with the provenance of one repository's change.
func (r *run) analyse(ctx context.Context, sb sandbox.Sandbox, c *repoChange, rp *store.RepoProvenance, dir, base, head string,
	idx *stepIndex, budget *int, used map[string]bool) error {
	var files []change
	var list strings.Builder
	for _, f := range c.diff.Files {
		if strings.ContainsAny(f.Path, "\n\t") {
			continue // cannot travel one per line; it is left out
		}
		files = append(files, f)
		fmt.Fprintf(&list, "%s\t%s\n", f.Status, f.Path)
	}
	if len(files) == 0 {
		return nil
	}
	res, err := sb.Exec(ctx, sandbox.ExecRequest{Script: analysisScript, Dir: sandbox.WorkspacePath,
		Env:     withGitEnv(map[string]string{"KOJO_DIR": dir, "KOJO_BASE": base, "KOJO_HEAD": head, "KOJO_FILES": list.String()}),
		Timeout: analysisTimeout, MaxOutput: maxAnalysisOutput})
	switch {
	case err != nil:
		return fmt.Errorf("the analysis could not run: %s", clip(err.Error(), 300))
	case res.TimedOut:
		return fmt.Errorf("the analysis took longer than %s", analysisTimeout)
	case res.ExitCode != 0:
		return fmt.Errorf("the analysis failed (exit %d): %s", res.ExitCode, clip(strings.TrimSpace(res.Stderr), 300))
	case len(res.Stdout) >= maxAnalysisOutput-4096:
		return fmt.Errorf("the analysis printed more than %d bytes", maxAnalysisOutput)
	}
	traces, chain, err := parseAnalysis(res.Stdout, len(files))
	if err != nil {
		return err
	}
	// The chain, oldest first: each commit's step, and the commit after it.
	stepOf, next := map[string]string{}, map[string]string{}
	for _, link := range chain {
		next[link.parent] = link.sha
		if idx.isToolCall(link.step) {
			stepOf[link.sha] = link.step
		}
	}
	for i, f := range files {
		t := traces[i]
		fp := store.FileProvenance{Path: f.Path, Status: f.Status, Last: stepOf[t.last]}
		if *budget >= 0 {
			fp.Added = blocks(addedLines(t.hunks), t.fwd, func(sha string) string { return stepOf[sha] })
			// A removed line last existed in sha: the snapshot after it
			// removed the line. The base itself is the parent of the
			// first snapshot.
			fp.Removed = blocks(removedLines(t.hunks), t.rev, func(sha string) string { return stepOf[next[sha]] })
			*budget -= len(fp.Added) + len(fp.Removed)
			if *budget < 0 {
				fp.Added, fp.Removed = nil, nil
			}
		}
		for _, b := range append(append([]store.LineBlock{}, fp.Added...), fp.Removed...) {
			if b.Step != "" {
				used[b.Step] = true
			}
		}
		if fp.Last != "" {
			used[fp.Last] = true
		}
		rp.Files = append(rp.Files, fp)
	}
	return nil
}

type chainLink struct{ sha, parent, step string }

// parseAnalysis reads the analysis script's output for n files.
func parseAnalysis(out string, n int) ([]fileTrace, []chainLink, error) {
	traces := make([]fileTrace, 0, n)
	var chain []chainLink
	section, ended := byte(0), false
	for _, line := range strings.Split(out, "\n") {
		if len(line) == 2 && line[0] == '\001' {
			section = line[1]
			switch section {
			case 'F':
				traces = append(traces, fileTrace{})
			case 'E':
				ended = true
			}
			continue
		}
		if section == 'L' {
			if m := chainRE.FindStringSubmatch(line); m != nil {
				chain = append(chain, chainLink{sha: m[1], parent: m[2], step: m[3]})
			}
			continue
		}
		if len(traces) == 0 {
			continue
		}
		t := &traces[len(traces)-1]
		switch section {
		case 'F':
			if m := hunkRE.FindStringSubmatch(line); m != nil {
				t.hunks = append(t.hunks, hunk{oldStart: atoi(m[1]), oldCount: count(m[2]), newStart: atoi(m[3]), newCount: count(m[4])})
			}
		case 'B', 'R':
			if m := groupRE.FindStringSubmatch(line); m != nil {
				g := blameGroup{sha: m[1], line: atoi(m[2]), count: atoi(m[3])}
				if section == 'B' {
					t.fwd = append(t.fwd, g)
				} else {
					t.rev = append(t.rev, g)
				}
			}
		case 'W':
			if shaRE.MatchString(line) {
				t.last = line
			}
		}
	}
	if !ended || len(traces) != n {
		return nil, nil, fmt.Errorf("the analysis output is incomplete (%d of %d files)", len(traces), n)
	}
	return traces, chain, nil
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

// count is a hunk header's line count: 1 when it is left out.
func count(s string) int {
	if s == "" {
		return 1
	}
	return atoi(s)
}

// addedLines and removedLines are the line numbers a diff's hunks add (in
// the new version) and remove (in the old one), in order.
func addedLines(hunks []hunk) []int {
	var out []int
	for _, h := range hunks {
		for l := h.newStart; l < h.newStart+h.newCount; l++ {
			out = append(out, l)
		}
	}
	return out
}

func removedLines(hunks []hunk) []int {
	var out []int
	for _, h := range hunks {
		for l := h.oldStart; l < h.oldStart+h.oldCount; l++ {
			out = append(out, l)
		}
	}
	return out
}

// blocks attributes each line to the step owner gives the commit that
// blamed it, and joins consecutive lines of one step into blocks.
func blocks(lines []int, groups []blameGroup, owner func(sha string) string) []store.LineBlock {
	if len(lines) == 0 {
		return nil
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i].line < groups[j].line })
	shaAt := func(l int) string {
		i := sort.Search(len(groups), func(i int) bool { return groups[i].line+groups[i].count > l })
		if i < len(groups) && groups[i].line <= l {
			return groups[i].sha
		}
		return ""
	}
	var out []store.LineBlock
	for _, l := range lines {
		step := owner(shaAt(l))
		if n := len(out); n > 0 && out[n-1].End == l-1 && out[n-1].Step == step {
			out[n-1].End = l
			continue
		}
		out = append(out, store.LineBlock{Start: l, End: l, Step: step})
	}
	return out
}

// stepIndex looks up the session's steps for provenance.
type stepIndex struct {
	byID  map[string]*store.Step
	steps []store.Step
}

func newStepIndex(steps []store.Step) *stepIndex {
	idx := &stepIndex{byID: map[string]*store.Step{}, steps: steps}
	for i := range steps {
		idx.byID[steps[i].ID] = &steps[i]
	}
	return idx
}

// isToolCall reports whether id is a tool call of the session that can
// change the workspace: one of kōjō's tools that can, or a tool of a
// coding-agent CLI's run, which is snapshotted only when its adapter says
// the tool may change files (agentrun.go).
func (x *stepIndex) isToolCall(id string) bool {
	s, ok := x.byID[id]
	if !ok || (s.Kind != store.StepTool && s.Kind != store.StepExec) {
		return false
	}
	return changesWorkspace(s.Name) || x.underAgent(s)
}

// underAgent reports whether s is a step of a coding-agent CLI's run.
func (x *stepIndex) underAgent(s *store.Step) bool {
	p := x.byID[s.ParentID]
	return p != nil && p.Kind == store.StepAgent
}

// describe is what provenance says about a step: its number, its tool,
// its skill and why it was made.
func (x *stepIndex) describe(id string) store.ProvenanceStep {
	s := x.byID[id]
	if s == nil {
		return store.ProvenanceStep{}
	}
	out := store.ProvenanceStep{Seq: s.Seq, Tool: s.Name}
	p := x.byID[s.ParentID]
	if p != nil && p.Kind == store.StepAgent {
		// A CLI's tool: its skill is the agent step's parent.
		p = x.byID[p.ParentID]
	}
	if p != nil && p.Kind == store.StepSubagent {
		out.Skill = p.Name
	}
	var in struct {
		Purpose string `json:"purpose"`
		Command string `json:"command"`
		Path    string `json:"path"`
		// A CLI's tools name the file file_path (Claude Code's Write and
		// Edit), and Claude Code's Bash says what a command is for in
		// description.
		FilePath    string `json:"file_path"`
		Description string `json:"description"`
	}
	_ = json.Unmarshal(s.Input, &in)
	intent := in.Purpose
	if strings.TrimSpace(intent) == "" {
		intent = x.modelText(s)
	}
	if strings.TrimSpace(intent) == "" {
		switch s.Name {
		case skills.ToolExec:
			intent = "ran " + firstLine(in.Command)
		case skills.ToolWriteFile:
			intent = "wrote " + in.Path
		case skills.ToolEditFile:
			intent = "edited " + in.Path
		default:
			// A CLI's tool.
			switch {
			case strings.TrimSpace(in.Description) != "":
				intent = in.Description
			case in.Command != "":
				intent = "ran " + firstLine(in.Command)
			case firstNonEmpty(in.FilePath, in.Path) != "":
				intent = s.Name + " " + firstNonEmpty(in.FilePath, in.Path)
			}
		}
	}
	out.Intent = plainLine(intent, maxIntentRunes)
	return out
}

// modelText is the first line of what the model said in the turn that
// asked for the tool call: the last model turn of the same subagent
// before it.
func (x *stepIndex) modelText(s *store.Step) string {
	var turn *store.Step
	for i := range x.steps {
		c := &x.steps[i]
		if c.Seq >= s.Seq {
			continue
		}
		if c.Kind == store.StepModel && c.ParentID == s.ParentID && (turn == nil || c.Seq > turn.Seq) {
			turn = c
		}
	}
	if turn == nil {
		return ""
	}
	var out struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(turn.Output, &out)
	for _, line := range strings.Split(out.Text, "\n") {
		if strings.TrimSpace(line) != "" {
			return line
		}
	}
	return ""
}

// plainLine makes text one line of at most n runes: control characters
// and runs of white space become one space, and format characters (bidi
// overrides, zero-width spaces) are dropped.
func plainLine(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
	s = strings.Join(strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	runes := []rune(s)
	return strings.TrimSpace(string(runes[:n-1])) + "…"
}

// provenanceTitle heads the section of a pull request's description that
// says where the changes came from.
const provenanceTitle = "## Where the changes came from\n\n"

// provenanceSection is the section of the description of the pull request
// on c that says which step wrote each block of changed lines, each linked
// to its step in the session's replay. It is at most budget bytes: the
// files that do not fit are counted, not listed, and nothing is written
// when not even that fits. It goes in the part of the description that is
// cut first.
func (r *run) provenanceSection(c *repoChange, budget int) string {
	res := r.ses.Result
	if res == nil || res.Provenance == nil || budget <= 0 {
		return ""
	}
	p := res.Provenance
	dir := ""
	if c.linked != nil {
		dir = c.linked.dir()
	}
	var rp *store.RepoProvenance
	for i := range p.Repos {
		if p.Repos[i].Dir == dir {
			rp = &p.Repos[i]
		}
	}
	var b strings.Builder
	b.WriteString(provenanceTitle)
	switch {
	case p.Missing != "":
		fmt.Fprintf(&b, "Not available for this change: %s.\n\n", mdText(plainLine(strings.TrimSuffix(p.Missing, "."), 300)))
	case rp == nil || len(rp.Files) == 0:
		return ""
	case rp.Missing != "":
		fmt.Fprintf(&b, "Not available for this change: %s.\n\n", mdText(plainLine(strings.TrimSuffix(rp.Missing, "."), 300)))
	}
	if p.Missing != "" || rp.Missing != "" {
		if b.Len() > budget {
			return ""
		}
		return b.String()
	}
	replay := "the session's replay"
	switch base := r.replayURL(""); {
	case r.reportURL() != "":
		replay = "[the session's report](" + base + ")"
	case base != "":
		replay = "[the session's replay](" + base + ")"
	}
	fmt.Fprintf(&b, "Each block of changed lines, by the step of %s that last wrote it: `+` are lines of the new version, `−` lines of the old version that were removed.\n\n", replay)
	more := func(n int) string {
		return fmt.Sprintf("- %d more file(s): the session's page lists them all.\n", n)
	}
	for i := range rp.Files {
		chunk := r.provenanceFile(p, &rp.Files[i])
		if b.Len()+len(chunk)+len(more(len(rp.Files)))+1 > budget {
			if b.Len()+len(more(len(rp.Files)))+1 > budget || i == 0 {
				return ""
			}
			b.WriteString(more(len(rp.Files) - i))
			break
		}
		b.WriteString(chunk)
	}
	b.WriteString("\n")
	return b.String()
}

// provenanceFile is one file of the section: its path, then one line per
// step with the line ranges it wrote and removed, in the order of the
// lines.
func (r *run) provenanceFile(p *store.Provenance, f *store.FileProvenance) string {
	var b strings.Builder
	b.WriteString("- " + codeSpan(f.Path))
	switch f.Status {
	case "A":
		b.WriteString(" (new)")
	case "D":
		b.WriteString(" (deleted)")
	}
	b.WriteString("\n")
	type ranges struct {
		step string
		list []string
	}
	var order []*ranges
	byStep := map[string]*ranges{}
	add := func(blocks []store.LineBlock, sign string) {
		for _, bl := range blocks {
			g := byStep[bl.Step]
			if g == nil {
				g = &ranges{step: bl.Step}
				byStep[bl.Step] = g
				order = append(order, g)
			}
			span := strconv.Itoa(bl.Start)
			if bl.End > bl.Start {
				span += "–" + strconv.Itoa(bl.End)
			}
			g.list = append(g.list, sign+span)
		}
	}
	add(f.Added, "+")
	add(f.Removed, "−")
	if len(order) == 0 {
		// No line blocks: a binary file, a mode change, or past the
		// bound on blocks.
		if f.Last == "" {
			return b.String()
		}
		return b.String() + "  - changed by " + r.stepRef(p, f.Last) + "\n"
	}
	for _, g := range order {
		fmt.Fprintf(&b, "  - %s: ", strings.Join(g.list, ", "))
		if g.step == "" {
			b.WriteString("not written by a tool call (a kit's setup or a check of the goal critic)\n")
			continue
		}
		b.WriteString(r.stepRef(p, g.step) + "\n")
	}
	return b.String()
}

// stepRef names a step, linked to it in the replay, with its tool, its
// skill and its intent.
func (r *run) stepRef(p *store.Provenance, id string) string {
	s := p.Steps[id]
	label := "step " + strconv.Itoa(s.Seq)
	if u := r.replayURL(id); u != "" {
		label = "[" + label + "](" + u + ")"
	}
	out := label + " · " + mdText(s.Tool)
	if s.Skill != "" {
		out += " in " + mdText(s.Skill)
	}
	if s.Intent != "" {
		out += " · " + mdText(s.Intent)
	}
	return out
}

// replayURL is the address of a step in the session's replay on the
// dashboard, or of the session's page for no step; empty without
// server.public_url. When the session has a shareable report, it is the
// step on the report instead, which needs no dashboard account.
func (r *run) replayURL(step string) string {
	if u := r.reportURL(); u != "" {
		return u + r.reportAnchor(step)
	}
	if r.e.PublicURL == "" {
		return ""
	}
	u := strings.TrimSuffix(r.e.PublicURL, "/") + "/sessions/" + url.PathEscape(r.ses.ID)
	if step != "" {
		u += "?step=" + url.QueryEscape(step)
	}
	return u
}

// mdText makes text a model or a sandbox produced inert in Markdown: its
// punctuation is escaped, and an @ cannot start a mention.
func mdText(s string) string {
	var b strings.Builder
	for _, c := range s {
		switch {
		case c == '@':
			b.WriteString("@\u200b")
		case strings.ContainsRune("\\`*_{}[]()<>#+-.!|~&:", c):
			b.WriteRune('\\')
			b.WriteRune(c)
		default:
			b.WriteRune(c)
		}
	}
	return b.String()
}

// codeSpan is s as Markdown inline code, whatever backticks it contains.
func codeSpan(s string) string {
	longest, run := 0, 0
	for _, c := range s {
		if c == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", longest+1)
	if strings.HasPrefix(s, "`") || strings.HasSuffix(s, "`") {
		s = " " + s + " "
	}
	return fence + s + fence
}
