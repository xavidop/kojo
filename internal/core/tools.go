package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bmatcuk/doublestar/v4"

	"github.com/xavidop/kojo/internal/models"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// Bounds on what one tool call returns to a model.
const (
	toolOutputBytes = 24 << 10
	maxListed       = 500
	maxComments     = 3
)

func integer(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}

// toolSchemas are the argument schemas of the tools in skills.Tools.
var toolSchemas = map[string]map[string]any{
	skills.ToolReadFile: obj(map[string]any{"path": str("File path, relative to the repository root."),
		"start_line": integer("First line to return, 1-based. Optional."), "end_line": integer("Last line to return. Optional.")}, "path"),
	skills.ToolListFiles: obj(map[string]any{"dir": str("Directory to list. Default: the repository root."),
		"glob": str("Only paths matching this glob, e.g. **/*_test.go. Optional.")}),
	skills.ToolSearch: obj(map[string]any{"pattern": str("Extended regular expression."),
		"path": str("Directory or file to search. Default: the whole repository."), "ignore_case": map[string]any{"type": "boolean"}}, "pattern"),
	skills.ToolWriteFile: obj(map[string]any{"path": str("File path, relative to the repository root."),
		"content": str("The whole new content of the file."), "purpose": str(purposeHelp)}, "path", "content"),
	skills.ToolEditFile: obj(map[string]any{"path": str("File path, relative to the repository root."),
		"old_string": str("Exact text to replace. It must occur exactly once unless replace_all is set."),
		"new_string": str("The replacement."), "replace_all": map[string]any{"type": "boolean"}, "purpose": str(purposeHelp)}, "path", "old_string", "new_string"),
	skills.ToolExec: obj(map[string]any{"command": str("Shell command, run with sh from the repository root."),
		"timeout_seconds": integer("Kill the command after this long. Default 600, at most 3600."), "purpose": str(purposeHelp)}, "command"),
	skills.ToolGitDiff: obj(map[string]any{}),
	skills.ToolSetOutput: obj(map[string]any{"name": str("UPPER_SNAKE_CASE name."),
		"value": str("The value. One line.")}, "name", "value"),
	skills.ToolMemorySearch: obj(map[string]any{"query": str("What to look for.")}, "query"),
	skills.ToolMemorySave: obj(map[string]any{"topic": str("One or two words: testing, style, release-watch."),
		"content": str("One durable fact, in a sentence or two."),
		"scope": map[string]any{"type": "string", "enum": []string{scopeTeam, scopePersonal},
			"description": "Whose memory this is. team (default): a fact about this repository, for every later session. personal: a preference or context of the person who asked, seen only in their own later requests."}}, "content"),
	skills.ToolGetIssue: obj(map[string]any{"number": integer("Issue number.")}, "number"),
	skills.ToolListIssues: obj(map[string]any{"state": str("open (default), closed or all."),
		"since_hours": integer("Only issues updated in the last N hours. Optional."), "limit": integer("At most this many. Default 30.")}),
	skills.ToolListPRs: obj(map[string]any{"state": str("open (default), closed (closed without merging), merged or all."),
		"since_hours": integer("Only pull requests updated in the last N hours; a merge counts as an update. Optional."),
		"limit":       integer("At most this many, the most recently updated first. Default 30.")}),
	skills.ToolGetPR:     obj(map[string]any{"number": integer("Pull request number.")}, "number"),
	skills.ToolGetPRDiff: obj(map[string]any{"number": integer("Pull request number.")}, "number"),
	skills.ToolComment:   obj(map[string]any{"body": str("The comment, in Markdown.")}, "body"),
	skills.ToolReviewComments: obj(map[string]any{
		"number": integer("Pull request number. Default: the pull request this session is about.")}),
	skills.ToolCheckRuns: obj(map[string]any{
		"number":      integer("Pull request whose head commit to read. Default: the pull request this session is about."),
		"sha":         str("A commit to read instead of a pull request's head. Optional."),
		"failed_only": map[string]any{"type": "boolean", "description": "Only the checks that failed."}}),
	skills.ToolFlagKnowledge: obj(map[string]any{
		"kind": map[string]any{"type": "string", "enum": store.FlagKinds,
			"description": "missing: you looked for it and did not find it. wrong: it is not true. outdated: it was true once."},
		"about": map[string]any{"type": "string", "enum": store.FlagAbouts,
			"description": "Where the knowledge is: skill (your skill's instructions; with no skill of your own, those of the skill subject names), memory (team memory), repository (AGENTS.md, .factory/memory or another file), source (an MCP server) or other."},
		"subject":    str("What it names, when it names one: a skill's name, a memory's id, a file's path, a server's name. At most 200 characters."),
		"what":       str("What you looked for and did not find, or what is wrong. At most 600 characters."),
		"correction": str("What turned out to be right, when you know it. At most 1000 characters."),
		"how_known":  str("How you know: the command that failed, the file that says otherwise. At most 300 characters."),
	}, "kind", "about", "what"),
}

// tools are the tools this subagent has: the ones its skill lists, in a
// follow-up session the two that read the pull request's review and checks
// (followup.go), and flag_knowledge when the core offers it (flags.go),
// whether or not the skill lists it.
func (a *agent) tools() []string {
	out := make([]string, 0, len(a.sk.Tools)+len(followUpTools)+1)
	for _, t := range a.sk.Tools {
		if t != skills.ToolFlagKnowledge {
			out = append(out, t)
		}
	}
	if a.r.ses.Request.FollowUp != nil {
		for _, t := range followUpTools {
			if !contains(out, t) {
				out = append(out, t)
			}
		}
	}
	if a.r.flagsOffered(a.sk) {
		out = append(out, skills.ToolFlagKnowledge)
	}
	return out
}

// toolDefs are the tools this subagent has: kōjō's, then its MCP servers'
// (mcptools.go).
func (a *agent) toolDefs(ctx context.Context) []models.ToolDef {
	var out []models.ToolDef
	for _, name := range a.tools() {
		info, ok := skills.ToolByName(name)
		if !ok {
			continue
		}
		out = append(out, models.ToolDef{Name: name, Description: info.Description, Schema: toolSchemas[name]})
	}
	return append(out, a.mcpDefs(ctx)...)
}

type toolArgs struct {
	Path           string `json:"path"`
	StartLine      int    `json:"start_line"`
	EndLine        int    `json:"end_line"`
	Dir            string `json:"dir"`
	Glob           string `json:"glob"`
	Pattern        string `json:"pattern"`
	IgnoreCase     bool   `json:"ignore_case"`
	Content        string `json:"content"`
	OldString      string `json:"old_string"`
	NewString      string `json:"new_string"`
	ReplaceAll     bool   `json:"replace_all"`
	Command        string `json:"command"`
	TimeoutSeconds int    `json:"timeout_seconds"`
	Name           string `json:"name"`
	Value          string `json:"value"`
	Query          string `json:"query"`
	Topic          string `json:"topic"`
	Scope          string `json:"scope"`
	Number         int    `json:"number"`
	State          string `json:"state"`
	SinceHours     int    `json:"since_hours"`
	Limit          int    `json:"limit"`
	Body           string `json:"body"`
	SHA            string `json:"sha"`
	FailedOnly     bool   `json:"failed_only"`
}

// caller says where a tool call came from.
type caller int

const (
	// fromModel is kōjō's own model, in a subagent's or the planner's loop.
	fromModel caller = iota
	// fromCLI is a coding-agent CLI, through the bridge (bridge.go). Any
	// process in the sandbox can write such a call, at no cost to it, so
	// its step records the arguments and an error clipped, as an MCP
	// tool's are (stepInput, clipStep).
	fromCLI
)

// call runs one tool call and records it as a step. A failing tool is an
// answer for the model (answer), or for a CLI a result with isError
// (bridge.go), not a failure of the session.
func (a *agent) call(ctx context.Context, tc models.ToolCall, from caller) (any, error) {
	if a.mcp != nil && isMCPTool(tc.Name) {
		// The MCP set records the call's step itself, clipped
		// (mcptools.go).
		return a.dispatch(ctx, tc)
	}
	kind := store.StepTool
	if tc.Name == skills.ToolExec {
		kind = store.StepExec
	}
	var input any = json.RawMessage(tc.Input)
	if from == fromCLI {
		input = stepInput(tc.Input)
	}
	st, done := a.r.step(ctx, a.step, kind, tc.Name, input)
	a.callStep = st.ID
	out, err := a.dispatch(ctx, tc)
	// A call that can change the workspace is followed by a snapshot that
	// names its step (provenance.go). A write or an edit that failed
	// changed nothing.
	if changesWorkspace(tc.Name) && (err == nil || tc.Name == skills.ToolExec) {
		defer a.r.recordProvenance(ctx, a.sb, st.ID)
	}
	if err != nil {
		recorded := err
		if from == fromCLI {
			// A tool's error can quote its arguments (set_output's name).
			recorded = errors.New(clipStep(err.Error()))
		}
		done(nil, recorded)
		return nil, err
	}
	done(out, nil)
	return out, nil
}

// answer is what kōjō's model gets for a tool call: its output, or
// {"error": ...} when it failed.
func answer(out any, err error) any {
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	return out
}

func (a *agent) dispatch(ctx context.Context, tc models.ToolCall) (any, error) {
	// An MCP server's tool: the set checks that the skill may use it and
	// that settings/mcp lists it.
	if a.mcp != nil && isMCPTool(tc.Name) {
		return a.mcp.call(ctx, a.step, tc.Name, tc.Input)
	}
	// The model only ever sees its skill's tools, but a model can name
	// anything: the limit is enforced here.
	if !contains(a.tools(), tc.Name) {
		return nil, fmt.Errorf("tool %s is not available to the %s skill", tc.Name, a.sk.Name)
	}
	var in toolArgs
	if len(tc.Input) > 0 {
		if err := json.Unmarshal(tc.Input, &in); err != nil {
			return nil, fmt.Errorf("invalid arguments: %w", err)
		}
	}
	info, _ := skills.ToolByName(tc.Name)
	if info.Sandbox && a.sb == nil {
		return nil, errors.New("this skill has no sandbox")
	}
	switch tc.Name {
	case skills.ToolReadFile:
		return a.readFile(ctx, in)
	case skills.ToolListFiles:
		return a.listFiles(ctx, in)
	case skills.ToolSearch:
		return a.search(ctx, in)
	case skills.ToolWriteFile:
		return a.writeFile(ctx, in)
	case skills.ToolEditFile:
		return a.editFile(ctx, in)
	case skills.ToolExec:
		return a.exec(ctx, in)
	case skills.ToolGitDiff:
		d, err := a.r.sessionChange(ctx, a.sb)
		if err != nil {
			return nil, err
		}
		return map[string]any{"files": d.paths(), "added": d.Added, "removed": d.Removed, "diff": clipMiddle(d.Patch, toolOutputBytes)}, nil
	case skills.ToolSetOutput:
		return a.setOutput(in)
	case skills.ToolMemorySearch:
		return a.r.memorySearch(ctx, in.Query)
	case skills.ToolMemorySave:
		return a.memorySave(ctx, in)
	case skills.ToolGetIssue, skills.ToolListIssues, skills.ToolListPRs, skills.ToolGetPR, skills.ToolGetPRDiff, skills.ToolComment:
		return a.forgeTool(ctx, tc.Name, in)
	case skills.ToolReviewComments, skills.ToolCheckRuns:
		return a.r.reviewTool(ctx, tc.Name, in)
	case skills.ToolFlagKnowledge:
		by := flagCaller{skill: a.sk.Name, engine: a.engine, step: a.callStep, made: &a.flags}
		if a.engine != "" {
			// While a CLI runs, only the bridge calls the run's tools, on
			// the bridge's goroutine (flagCaller.pending).
			by.pending = &a.flagKeys
		}
		return a.r.flagKnowledge(ctx, by, tc.Input)
	}
	return nil, fmt.Errorf("unknown tool %q", tc.Name)
}

// clipMiddle keeps the start and the end of a long text.
func clipMiddle(s string, n int) string {
	if len(s) <= n {
		return s
	}
	half := n / 2
	head, tail := s[:half], s[len(s)-half:]
	for !utf8.ValidString(head) && len(head) > 0 {
		head = head[:len(head)-1]
	}
	for !utf8.ValidString(tail) && len(tail) > 0 {
		tail = tail[1:]
	}
	return head + fmt.Sprintf("\n… [%d bytes omitted] …\n", len(s)-len(head)-len(tail)) + tail
}

func (a *agent) readFile(ctx context.Context, in toolArgs) (any, error) {
	rel, err := cleanRel(in.Path)
	if err != nil {
		return nil, err
	}
	b, _, err := readFile(ctx, a.sb, rel, maxFileBytes)
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(b) {
		return nil, fmt.Errorf("%s is a binary file (%d bytes)", rel, len(b))
	}
	lines := strings.SplitAfter(string(b), "\n")
	total := len(lines)
	if total > 0 && lines[total-1] == "" {
		total--
	}
	start, end := 1, total
	if in.StartLine > 0 {
		start = in.StartLine
	}
	if in.EndLine > 0 && in.EndLine < end {
		end = in.EndLine
	}
	if start > end {
		return map[string]any{"path": rel, "total_lines": total, "content": ""}, nil
	}
	var sb strings.Builder
	for i := start; i <= end; i++ {
		if sb.Len() >= toolOutputBytes {
			return map[string]any{"path": rel, "total_lines": total, "start_line": start, "end_line": i - 1, "content": sb.String(),
				"truncated": fmt.Sprintf("output stops at line %d of %d; read the rest with start_line", i-1, total)}, nil
		}
		fmt.Fprintf(&sb, "%d\t%s", i, lines[i-1])
	}
	return map[string]any{"path": rel, "total_lines": total, "start_line": start, "end_line": end, "content": sb.String()}, nil
}

func (a *agent) listFiles(ctx context.Context, in toolArgs) (any, error) {
	rel, err := cleanRel(in.Dir)
	if err != nil {
		return nil, err
	}
	if in.Glob != "" && !doublestar.ValidatePattern(in.Glob) {
		return nil, fmt.Errorf("%q is not a valid glob", in.Glob)
	}
	// Tracked and untracked files, minus what .gitignore hides. A linked
	// repository is a git repository of its own: it is listed by its own
	// git, and its paths are given as the workspace has them.
	script, env, prefix := `git ls-files -z --cached --others --exclude-standard -- "$KOJO_DIR"`, map[string]string{"KOJO_DIR": rel}, ""
	if l, inner := a.r.linkedAt(rel); l != nil {
		script = `cd "$KOJO_REPO" && git ls-files -z --cached --others --exclude-standard -- "$KOJO_DIR"`
		env, prefix = map[string]string{"KOJO_REPO": l.dir(), "KOJO_DIR": inner}, l.dir()+"/"
	}
	out, err := sh(ctx, a.sb, script, env, 4<<20)
	if err != nil {
		return nil, err
	}
	var files []string
	more := 0
	for _, f := range strings.Split(out, "\x00") {
		if f == "" {
			continue
		}
		f = prefix + f
		if in.Glob != "" {
			if ok, _ := doublestar.Match(in.Glob, f); !ok {
				if ok, _ = doublestar.Match(in.Glob, path.Base(f)); !ok {
					continue
				}
			}
		}
		if len(files) >= maxListed {
			more++
			continue
		}
		files = append(files, f)
	}
	res := map[string]any{"files": files}
	if more > 0 {
		res["truncated"] = fmt.Sprintf("%d more files; narrow the listing with dir or glob", more)
	}
	return res, nil
}

func (a *agent) search(ctx context.Context, in toolArgs) (any, error) {
	if in.Pattern == "" {
		return nil, errors.New("pattern is required")
	}
	if _, err := regexp.Compile(in.Pattern); err != nil {
		return nil, fmt.Errorf("pattern: %w", err)
	}
	rel, err := cleanRel(in.Path)
	if err != nil {
		return nil, err
	}
	flags := "-n -I -E --untracked"
	if in.IgnoreCase {
		flags += " -i"
	}
	// git grep exits 1 when nothing matches: that is an answer, not an error.
	// A linked repository is searched by its own git, from inside it.
	dir, prefix := sandbox.WorkspacePath, ""
	if l, inner := a.r.linkedAt(rel); l != nil {
		dir, rel, prefix = path.Join(sandbox.WorkspacePath, l.dir()), inner, l.dir()+"/"
	}
	res, err := a.sb.Exec(ctx, sandbox.ExecRequest{
		Script: `git grep ` + flags + ` -e "$KOJO_PATTERN" -- "$KOJO_PATH"`, Dir: dir,
		Env: withGitEnv(map[string]string{"KOJO_PATTERN": in.Pattern, "KOJO_PATH": rel}), Timeout: 2 * time.Minute, MaxOutput: 1 << 20})
	if err != nil {
		return nil, err
	}
	if prefix != "" && res.Stdout != "" {
		res.Stdout = prefix + strings.ReplaceAll(strings.TrimRight(res.Stdout, "\n"), "\n", "\n"+prefix) + "\n"
	}
	if res.ExitCode > 1 {
		return nil, fmt.Errorf("search failed: %s", clip(strings.TrimSpace(res.Stderr), 500))
	}
	lines := strings.Split(strings.TrimRight(res.Stdout, "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		lines = nil
	}
	out := map[string]any{"matches": len(lines)}
	const maxLines = 200
	if len(lines) > maxLines {
		out["truncated"] = fmt.Sprintf("showing %d of %d matching lines; narrow the search", maxLines, len(lines))
		lines = lines[:maxLines]
	}
	for i, l := range lines {
		lines[i] = clip(l, 400)
	}
	out["lines"] = lines
	return out, nil
}

func withGitEnv(env map[string]string) map[string]string {
	for k, v := range gitEnv {
		env[k] = v
	}
	return env
}

func (a *agent) writeFile(ctx context.Context, in toolArgs) (any, error) {
	rel, err := cleanRel(in.Path)
	if err != nil {
		return nil, err
	}
	if rel == "." {
		return nil, errors.New("path is required")
	}
	if err := a.r.checkLinkedWrite(rel); err != nil {
		return nil, err
	}
	if len(in.Content) > maxFileBytes {
		return nil, fmt.Errorf("content is %d bytes, the limit is %d", len(in.Content), maxFileBytes)
	}
	mode := int64(0o644)
	if _, m, err := readFile(ctx, a.sb, rel, maxFileBytes); err == nil && m == "100755" {
		mode = 0o755 // keep an existing file's executable bit
	}
	if err := a.sb.CopyIn(ctx, sandbox.WorkspacePath, tarFile(rel, []byte(in.Content), mode)); err != nil {
		return nil, err
	}
	return map[string]any{"path": rel, "bytes": len(in.Content)}, nil
}

func (a *agent) editFile(ctx context.Context, in toolArgs) (any, error) {
	rel, err := cleanRel(in.Path)
	if err != nil {
		return nil, err
	}
	if err := a.r.checkLinkedWrite(rel); err != nil {
		return nil, err
	}
	if in.OldString == "" {
		return nil, errors.New("old_string is required; use write_file to create a file")
	}
	if in.OldString == in.NewString {
		return nil, errors.New("old_string and new_string are the same")
	}
	b, gitMode, err := readFile(ctx, a.sb, rel, maxFileBytes)
	if err != nil {
		return nil, err
	}
	text := string(b)
	n := strings.Count(text, in.OldString)
	switch {
	case n == 0:
		return nil, fmt.Errorf("old_string was not found in %s; read the file and copy the text exactly, including whitespace", rel)
	case n > 1 && !in.ReplaceAll:
		return nil, fmt.Errorf("old_string occurs %d times in %s; include more surrounding text to make it unique, or set replace_all", n, rel)
	}
	if in.ReplaceAll {
		text = strings.ReplaceAll(text, in.OldString, in.NewString)
	} else {
		text = strings.Replace(text, in.OldString, in.NewString, 1)
	}
	mode := int64(0o644)
	if gitMode == "100755" {
		mode = 0o755
	}
	if err := a.sb.CopyIn(ctx, sandbox.WorkspacePath, tarFile(rel, []byte(text), mode)); err != nil {
		return nil, err
	}
	return map[string]any{"path": rel, "replacements": n}, nil
}

func (a *agent) exec(ctx context.Context, in toolArgs) (any, error) {
	if strings.TrimSpace(in.Command) == "" {
		return nil, errors.New("command is required")
	}
	timeout := 10 * time.Minute
	if in.TimeoutSeconds > 0 {
		timeout = time.Duration(min(in.TimeoutSeconds, 3600)) * time.Second
	}
	res, err := a.sb.Exec(ctx, sandbox.ExecRequest{Script: in.Command, Dir: sandbox.WorkspacePath, Env: a.r.execEnv(false), Timeout: timeout, MaxOutput: toolOutputBytes})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"exit_code": res.ExitCode, "stdout": res.Stdout, "stderr": res.Stderr, "seconds": int(res.Duration.Seconds())}
	if res.TimedOut {
		out["timed_out"] = fmt.Sprintf("killed after %s", timeout)
	}
	return out, nil
}

var outputNameRE = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

func (a *agent) setOutput(in toolArgs) (any, error) {
	if !outputNameRE.MatchString(in.Name) || strings.HasPrefix(in.Name, "KOJO_") {
		return nil, fmt.Errorf("name %q must be UPPER_SNAKE_CASE and not start with KOJO_", in.Name)
	}
	v := strings.TrimSpace(in.Value)
	if v == "" || len(v) > 2000 || strings.ContainsAny(v, "\n\r\x00") {
		return nil, errors.New("value must be one non-empty line of at most 2000 characters")
	}
	a.outputs[in.Name] = v
	return map[string]any{"recorded": in.Name}, nil
}

func (a *agent) memorySave(ctx context.Context, in toolArgs) (any, error) {
	return a.r.saveMemory(ctx, in.Scope, in.Topic, in.Content, a.sk.Name)
}

// forgeTool runs the tools that read the forge, and comment. They go
// through the core's own forge client: the sandbox is not involved.
func (a *agent) forgeTool(ctx context.Context, name string, in toolArgs) (any, error) {
	r := a.r
	f, repo, err := r.toolForge()
	if err != nil {
		return nil, err
	}
	number := in.Number
	if number == 0 || number == r.ses.Request.Number {
		// The session's own issue or pull request: its kind is known.
		number = r.ses.Request.Number
		ctx = forge.WithPullRequest(ctx, r.ses.Request.IsPR)
	}
	switch name {
	case skills.ToolGetPR, skills.ToolGetPRDiff:
		ctx = forge.WithPullRequest(ctx, true)
	}
	switch name {
	case skills.ToolGetIssue:
		if number == 0 {
			return nil, errors.New("number is required")
		}
		is, err := f.GetIssue(ctx, repo, number)
		if err != nil {
			return nil, err
		}
		comments, err := f.ListComments(ctx, repo, number)
		if err != nil {
			return nil, err
		}
		cs := make([]map[string]any, 0, len(comments))
		for _, c := range comments {
			cs = append(cs, map[string]any{"author": c.Author, "created_at": c.CreatedAt, "body": clip(c.Body, 4000)})
		}
		return map[string]any{"number": is.Number, "title": is.Title, "state": is.State, "author": is.Author, "labels": is.Labels,
			"is_pull_request": is.IsPR, "created_at": is.CreatedAt, "updated_at": is.UpdatedAt, "url": is.HTMLURL,
			"body": clip(is.Body, 12000), "comments": cs}, nil
	case skills.ToolListIssues:
		opts := forge.ListIssuesOptions{State: in.State, Limit: in.Limit}
		if opts.Limit <= 0 || opts.Limit > 100 {
			opts.Limit = 30
		}
		if in.SinceHours > 0 {
			opts.Since = time.Now().Add(-time.Duration(in.SinceHours) * time.Hour)
		}
		issues, err := f.ListIssues(ctx, repo, opts)
		if err != nil {
			return nil, err
		}
		out := make([]map[string]any, 0, len(issues))
		for _, is := range issues {
			out = append(out, map[string]any{"number": is.Number, "title": is.Title, "state": is.State, "author": is.Author,
				"labels": is.Labels, "is_pull_request": is.IsPR, "created_at": is.CreatedAt, "updated_at": is.UpdatedAt})
		}
		return map[string]any{"issues": out}, nil
	case skills.ToolListPRs:
		// Each body is clipped so that a full list stays readable; get_pr
		// reads one whole.
		const listedBody = 1000
		opts := forge.ListPullRequestsOptions{State: in.State, Limit: in.Limit}
		if opts.Limit <= 0 || opts.Limit > 100 {
			opts.Limit = 30
		}
		if in.SinceHours > 0 {
			opts.Since = time.Now().Add(-time.Duration(in.SinceHours) * time.Hour)
		}
		prs, err := f.ListPullRequests(ctx, repo, opts)
		if err != nil {
			return nil, err
		}
		out := make([]map[string]any, 0, len(prs))
		for _, pr := range prs {
			item := map[string]any{"number": pr.Number, "title": pr.Title, "state": pr.State, "draft": pr.Draft,
				"author": pr.Author, "head": pr.Head, "base": pr.Base, "created_at": pr.CreatedAt, "updated_at": pr.UpdatedAt,
				"url": pr.HTMLURL, "body": clip(pr.Body, listedBody)}
			if pr.Merged {
				item["merged_at"] = pr.MergedAt
			}
			out = append(out, item)
		}
		return map[string]any{"pull_requests": out}, nil
	case skills.ToolGetPR:
		if number == 0 {
			return nil, errors.New("number is required")
		}
		pr, err := f.GetPR(ctx, repo, number)
		if err != nil {
			return nil, err
		}
		return map[string]any{"number": pr.Number, "title": pr.Title, "state": pr.State, "draft": pr.Draft, "author": pr.Author,
			"head": pr.Head, "base": pr.Base, "url": pr.HTMLURL, "body": clip(pr.Body, 12000)}, nil
	case skills.ToolGetPRDiff:
		if number == 0 {
			return nil, errors.New("number is required")
		}
		diff, err := f.GetPRDiff(ctx, repo, number)
		if err != nil {
			return nil, err
		}
		return map[string]any{"number": number, "diff": clipMiddle(diff, 4*toolOutputBytes)}, nil
	case skills.ToolComment:
		body := strings.TrimSpace(in.Body)
		if body == "" {
			return nil, errors.New("body is required")
		}
		// A subagent comments only where the session's request points.
		target := r.ses.Request.Number
		if target == 0 {
			return nil, errors.New("this session is not about an issue or pull request: put the text in your final report instead")
		}
		if a.comments >= maxComments {
			return nil, fmt.Errorf("at most %d comments per skill run", maxComments)
		}
		a.comments++
		if r.ses.Request.DryRun {
			return map[string]any{"posted": false, "note": "dry run: the comment was recorded, not posted"}, nil
		}
		_, done := r.step(ctx, a.step, store.StepSurface, "comment", map[string]any{"number": target})
		c, err := f.Comment(forge.WithPullRequest(ctx, r.ses.Request.IsPR), repo, target, body+"\n\n"+footer(r.ses.ID))
		if err != nil {
			done(nil, err)
			return nil, err
		}
		done(map[string]any{"url": c.HTMLURL}, nil)
		r.audit(ctx, "comment.post", fmt.Sprintf("%s#%d", r.ses.Repo, target), map[string]any{"skill": a.sk.Name, "url": c.HTMLURL})
		return map[string]any{"posted": true, "url": c.HTMLURL}, nil
	}
	return nil, fmt.Errorf("unknown tool %q", name)
}

// toolForge is the forge the forge tools work on: the forge of the
// session's repository, or, for an eval session, the in-memory forge its
// fixture seeds. Only the tools use the latter, and an eval is a dry run:
// nothing is ever published to it.
func (r *run) toolForge() (forge.Forge, forge.Repo, error) {
	if f, ok := r.forge(); ok {
		// A history eval session sees the forge as it was (history.go).
		return r.frozen(f), r.repo(), nil
	}
	noForge := errors.New("this session has no repository on a forge")
	fixture := r.ses.Request.Inputs["KOJO_FIXTURE"]
	if r.ses.Repo != "" || fixture == "" || r.e.FixtureForge == nil {
		return nil, forge.Repo{}, noForge
	}
	if r.fixtureForge == nil {
		f, repo, err := r.e.FixtureForge(fixture)
		switch {
		case errors.Is(err, forge.ErrNotFound):
			return nil, forge.Repo{}, noForge
		case err != nil:
			return nil, forge.Repo{}, err
		}
		r.fixtureForge = &openedForge{f: f, repo: repo}
	}
	return r.fixtureForge.f, r.fixtureForge.repo, nil
}

// footer marks what kōjō wrote on a forge.
func footer(sessionID string) string {
	return "<sub>Posted by kōjō · session `" + sessionID + "`</sub>"
}
