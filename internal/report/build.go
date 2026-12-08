package report

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html/template"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
)

// Bounds of what a report shows.
const (
	// maxSteps is the most steps a report lists.
	maxSteps = 1000
	// maxField bounds one argument of a tool call.
	maxField = 600
	// maxOutput bounds one output of a step.
	maxOutput = 3000
	// maxText bounds the summary and the critic's report.
	maxText = 20000
)

// LeftOut lists what a report never shows, and why. The page and the docs
// say the same.
var LeftOut = []string{
	"What models wrote and read: prompts and their instructions, the orchestrator's and subagents' own text, and the tasks the orchestrator gave subagents. A model's text can repeat its instructions, and the conversation holds team memory and messages people sent.",
	"Team and personal memory: what memory_search found and what memory_save stored.",
	"Messages people sent the session while it worked, and who sent them.",
	"The request's text and who asked when it came from anywhere but the repository's own forge (chat, the dashboard, the CLI, MCP, a schedule).",
	"On GitLab, the output of the tools that read issues and comments (get_issue, list_issues, get_pr, get_review_comments): GitLab shows kōjō confidential issues and internal notes even of a public project.",
	"Sandbox details: images, egress lists, kit setup commands and their output (kits name credentials and registries), and the arguments and output of tools this page does not know.",
	"Of a coding-agent CLI's own tools, everything but the tool's name and the lines it wrote: its arguments, its output and its error come from the CLI, not from kōjō.",
	"Calls of MCP servers' tools, kōjō's and a coding-agent CLI's own: the step is not listed, because its name is the server's, and what it was given and what it answered belong to that server.",
	"The config the session ran with, the session's error detail, and error text of steps other than tool calls and checks: they can name credentials, hosts and internal services.",
	"In what is shown, the user and password part of URLs (a sandbox's proxy token) and the names in credential placeholders. Credentials themselves never reach a sandbox.",
}

// Report is what the page shows of one session.
type Report struct {
	ID      string
	Title   string
	Repo    string
	Status  string
	Outcome string
	Surface string
	Trigger string
	Actor   string
	// Target is the issue or pull request the request was about.
	Target string
	// Text is the request's text, when it came from the repository's own
	// forge; TextLeftOut says why it is not shown otherwise.
	Text        string
	TextLeftOut string
	DryRun      bool
	Failed      bool

	Summary      template.HTML
	CriticReport template.HTML
	Passed       bool
	Risk         *Risk
	PullRequests []PullRequest

	CostUSD   float64
	TokensIn  int64
	TokensOut int64
	Started   time.Time
	Ended     time.Time
	Duration  string

	Steps        []Step
	StepsLeftOut int
	// MCPStepsLeftOut counts the calls of MCP servers' tools, which are
	// not listed.
	MCPStepsLeftOut int

	Diff              []DiffFile
	DiffCut           bool
	ProvenanceMissing string

	// Expires is when the link the page was opened with stops working;
	// zero for a page written to a file.
	Expires time.Time
	// Dashboard is the session's page on the dashboard, for maintainers.
	Dashboard string
	LeftOut   []string
	Generated time.Time
}

// Risk is the merge policy's assessment.
type Risk struct {
	Level   string
	Score   float64
	Reasons []string
	// Pin places the score on the scale, in steps of 5%: 0 to 20.
	Pin int
}

// PullRequest is one pull request the session opened.
type PullRequest struct {
	Repo   string
	Number int
	URL    string
	Draft  bool
}

// Step is one recorded step, with only what the report may show.
type Step struct {
	Seq       int
	Depth     int
	Kind      string
	Name      string
	Failed    bool
	Running   bool
	Duration  string
	Model     string
	TokensIn  int64
	TokensOut int64
	CostUSD   float64
	Purpose   string
	Command   string
	Fields    []Field
	Outputs   []Field
	ExitCode  string
	Error     string
	// Note says what the report leaves out of this step.
	Note string
	// Lines are the lines of the session's change this step wrote.
	Lines []string
}

// Field is a named value of a step.
type Field struct {
	Key   string
	Value string
}

// Notes on what a step does not show.
const (
	noteModel   = "What the model read and wrote is not shown."
	noteMemory  = "Memory is not shown."
	noteFlag    = "A knowledge flag is not shown."
	noteMessage = "A message a person sent was read here. Its text and its author are not shown."
	noteKit     = "A kit's setup is not shown."
	noteTool    = "The arguments and output of this tool are not shown."
	noteCLITool = "A tool of the coding-agent CLI itself: only its name is shown."
	notePlugins = "kōjō loads the engine's plugins here. Its commands and their output are not shown."
	noteGitLab  = "Its output is not shown: GitLab shows kōjō confidential issues and internal notes, even of a public project."
)

// discussions are the forge tools whose output holds issues and comments.
// GitLab returns its confidential issues and internal notes to the bot, so
// on GitLab their output is left out.
var discussions = map[string]bool{
	skills.ToolGetIssue: true, skills.ToolListIssues: true, skills.ToolGetPR: true, skills.ToolReviewComments: true,
}

// shownArgs are the tool arguments a report shows, in this order. Others
// (a memory query, a memory's content) are left out.
var shownArgs = []string{"path", "start_line", "end_line", "dir", "glob", "pattern", "ignore_case", "content",
	"old_string", "new_string", "replace_all", "timeout_seconds", "name", "value", "number", "state", "since_hours",
	"limit", "sha", "failed_only", "body"}

// shownTools are the tools whose arguments and output a report shows: the
// workspace, the session's own forge, and recorded outputs.
var shownTools = map[string]bool{
	skills.ToolReadFile: true, skills.ToolWriteFile: true, skills.ToolEditFile: true, skills.ToolListFiles: true,
	skills.ToolSearch: true, skills.ToolExec: true, skills.ToolGitDiff: true, skills.ToolSetOutput: true,
	skills.ToolGetIssue: true, skills.ToolListIssues: true, skills.ToolListPRs: true, skills.ToolGetPR: true,
	skills.ToolGetPRDiff: true, skills.ToolComment: true, skills.ToolReviewComments: true, skills.ToolCheckRuns: true,
}

// cliOwn are the tools of kōjō's catalog that a coding-agent CLI's own tools
// replace: the bridge never offers them to a CLI (cliTools in
// internal/core; a test there keeps the two lists the same).
var cliOwn = []string{skills.ToolReadFile, skills.ToolListFiles, skills.ToolSearch,
	skills.ToolWriteFile, skills.ToolEditFile, skills.ToolExec, skills.ToolGitDiff}

// CLIOwnTools are the names of kōjō's tools the bridge never offers a CLI.
func CLIOwnTools() []string { return slices.Clone(cliOwn) }

// bridgedTools are kōjō's own tools a CLI can call through the bridge: the
// catalog of skills.Tools without cliOwn.
var bridgedTools = func() map[string]bool {
	m := map[string]bool{}
	for _, t := range skills.Tools {
		m[t.Name] = !slices.Contains(cliOwn, t.Name)
	}
	return m
}()

// mcpTool reports whether a step is a call of an MCP server's tool. parent
// is the kind of the step it is under. kōjō names an external server's tool
// <server>__<tool>, on its own agent and for a CLI through the bridge, and
// a CLI names its own servers' tools mcp__<server>__<tool>; no tool of
// kōjō's own, and no built-in tool of a CLI kōjō runs, has "__" in its
// name. Such a step is left out of a report whole: its name is the
// server's, which may be a private one.
//
// A tool step is such a call wherever it is. An exec step is one only
// under a CLI's run, where the stream names it: every other exec step is
// kōjō's own (a goal check, a kit's setup, a plugin's fetch), named by a
// skill's goals or by an admin, and never a call of anything.
func mcpTool(st *store.Step, parent store.StepKind) bool {
	if !strings.Contains(st.Name, "__") {
		return false
	}
	return st.Kind == store.StepTool || st.Kind == store.StepExec && parent == store.StepAgent
}

// cliTool reports whether a tool step is a coding-agent CLI's own tool: a
// tool or exec step under a CLI's run that is not a tool the bridge offers.
// Under a run step only those are kōjō's, called through the bridge and
// shown as on kōjō's agent. A step named read_file, write_file, edit_file,
// list_files, search, exec or git_diff there is the CLI's own tool of that
// name (Grok and agy have some), which is not kept to the workspace as
// kōjō's is: it can read the run's prompt. A report shows such a step's
// name and the lines it wrote, and nothing the CLI said about it.
func cliTool(st *store.Step, parent store.StepKind) bool {
	return parent == store.StepAgent && (st.Kind == store.StepTool || st.Kind == store.StepExec) && !bridgedTools[st.Name] &&
		!kojoUnderRun(st)
}

// kojoUnderRun reports whether a step under a CLI's run is kōjō's loading
// of the engine's plugins. It is told by its name, which a CLI's stream
// could give a tool of its own; a report shows the name and a fixed note
// either way, and nothing the step carries.
func kojoUnderRun(st *store.Step) bool {
	return st.Kind == store.StepExec && st.Name == store.StepPluginsLoad
}

// forgeSurface reports whether a request came from the forge that hosts
// the repository, whose issues and comments are as visible as the
// repository.
func forgeSurface(req *store.Request) bool {
	return req.Repo != "" && req.Surface != "" && strings.HasPrefix(req.Repo, req.Surface+"/")
}

// Build makes the report of a session from its record. Everything it keeps
// is plain text: the page escapes it.
func Build(ses *store.Session, steps []store.Step) *Report {
	req := &ses.Request
	rep := &Report{
		ID: ses.ID, Title: firstNonEmpty(ses.Title, req.Title, "Session "+ses.ID), Repo: ses.Repo, Status: string(ses.Status),
		Surface: ses.Surface, Trigger: ses.Trigger, DryRun: req.DryRun,
		Failed:  ses.Status == store.SessionFailed,
		CostUSD: ses.CostUSD, TokensIn: ses.TokensIn, TokensOut: ses.TokensOut, Started: ses.StartedAt, Ended: ses.EndedAt,
		LeftOut: LeftOut,
	}
	if req.Number > 0 {
		kind := "Issue"
		if req.IsPR {
			kind = "Pull request"
		}
		rep.Target = fmt.Sprintf("%s #%d", kind, req.Number)
	}
	switch {
	case forgeSurface(req):
		rep.Text, rep.Actor = clip(scrub(req.Text), maxText), req.Actor.ID
	case req.Surface != "":
		rep.TextLeftOut = "Asked through " + req.Surface + ": the text and who asked are not shown."
	}
	if !ses.StartedAt.IsZero() {
		end := ses.EndedAt
		if end.IsZero() {
			end = ses.UpdatedAt
		}
		rep.Duration = duration(end.Sub(ses.StartedAt))
	}
	if res := ses.Result; res != nil {
		rep.Outcome, rep.Passed = res.Outcome, res.Passed
		if s := strings.TrimSpace(res.Summary); s != "" {
			rep.Summary = markdown(clip(scrub(s), maxText))
		}
		if s := strings.TrimSpace(res.Report); s != "" {
			rep.CriticReport = markdown(clip(scrub(s), maxText))
		}
		if r := res.Risk; r != nil {
			score := min(max(r.Score, 0), 1)
			rep.Risk = &Risk{Level: r.Level, Score: score, Pin: int(score*20 + 0.5)}
			for _, reason := range r.Reasons {
				rep.Risk.Reasons = append(rep.Risk.Reasons, oneLine(scrub(reason), 300))
			}
		}
		for _, p := range res.PullRequests {
			rep.PullRequests = append(rep.PullRequests, PullRequest{Repo: p.Repo, Number: p.Number, URL: p.URL, Draft: p.Draft})
		}
		if len(rep.PullRequests) == 0 && res.PRURL != "" {
			rep.PullRequests = []PullRequest{{Repo: ses.Repo, Number: res.PRNumber, URL: res.PRURL}}
		}
		rep.Diff, rep.DiffCut = parseDiff(res.Diff, res.Provenance)
		if p := res.Provenance; p != nil {
			var missing []string
			if p.Missing != "" {
				missing = append(missing, p.Missing)
			}
			for _, rp := range p.Repos {
				if rp.Missing != "" {
					missing = append(missing, firstNonEmpty(rp.Repo, "repository")+": "+rp.Missing)
				}
			}
			rep.ProvenanceMissing = oneLine(scrub(strings.Join(missing, "; ")), 300)
		}
	}
	if !forgeSurface(req) && len(rep.PullRequests) == 0 {
		// A title from chat is the message itself; with a pull request
		// it is public already as the pull request's title.
		rep.Title = "Session " + ses.ID
	}
	rep.Steps, rep.StepsLeftOut, rep.MCPStepsLeftOut = buildSteps(steps, linesByStep(ses.Result), strings.HasPrefix(ses.Repo, "gitlab/"))
	return rep
}

// buildSteps keeps, of each step, what a report may show, in replay order
// with each step's depth in the tree. Calls of MCP servers' tools are not
// kept at all; mcp counts them. more counts the steps past maxSteps.
func buildSteps(steps []store.Step, lines map[string][]string, gitlab bool) (out []Step, more, mcp int) {
	parent, kinds := map[string]string{}, map[string]store.StepKind{}
	for _, st := range steps {
		parent[st.ID], kinds[st.ID] = st.ParentID, st.Kind
	}
	sorted := make([]store.Step, 0, len(steps))
	for i := range steps {
		if mcpTool(&steps[i], kinds[steps[i].ParentID]) {
			mcp++
			continue
		}
		sorted = append(sorted, steps[i])
	}
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Seq < sorted[j].Seq })
	depth := func(id string) int {
		d := 0
		for p := parent[id]; p != "" && p != id && d < 8; p = parent[p] {
			d++
		}
		return d
	}
	for i := range sorted {
		if len(out) == maxSteps {
			return out, len(sorted) - maxSteps, mcp
		}
		st := &sorted[i]
		s := Step{Seq: st.Seq, Depth: min(depth(st.ID), 6), Kind: string(st.Kind), Name: st.Name,
			Failed: st.Status == "failed", Running: st.Status == "running"}
		if !st.EndedAt.IsZero() && !st.StartedAt.IsZero() {
			s.Duration = duration(st.EndedAt.Sub(st.StartedAt))
		}
		if st.CostUSD > 0 || st.Model != "" {
			s.Model, s.TokensIn, s.TokensOut, s.CostUSD = st.Model, st.TokensIn, st.TokensOut, st.CostUSD
		}
		detail(&s, st, kinds[st.ParentID], gitlab)
		s.Lines = lines[st.ID]
		out = append(out, s)
	}
	return out, 0, mcp
}

// detail fills in what a step of each kind shows. parent is the kind of
// the step it is under. It is an allow-list: a kind or a tool with no case
// here shows its name and nothing of its input, output or error.
func detail(s *Step, st *store.Step, parent store.StepKind, gitlab bool) {
	in, out := object(st.Input), object(st.Output)
	showError := false
	switch st.Kind {
	case store.StepOrchestrator, store.StepModel:
		s.Note = noteModel
	case store.StepSubagent:
		if v, ok := out["passed"].(bool); ok {
			s.Outputs = append(s.Outputs, Field{"accepted by the goal critic", strconv.FormatBool(v)})
		}
		if v, ok := out["attempts"].(float64); ok {
			s.Outputs = append(s.Outputs, Field{"attempts", strconv.Itoa(int(v))})
		}
	case store.StepTool, store.StepExec:
		switch {
		case parent == store.StepAgent && kojoUnderRun(st):
			// Its commands name the plugins' directories and its
			// output and error are the CLI's.
			s.Note = notePlugins
		case cliTool(st, parent):
			// A coding-agent CLI's own tool: the name, and the lines it
			// wrote (buildSteps). Its input is the CLI's, with whatever
			// the model put there; so are its output and its error.
			s.Note = noteCLITool
		case st.Name == skills.ToolMemorySearch || st.Name == skills.ToolMemorySave:
			s.Note = noteMemory
		case st.Name == skills.ToolFlagKnowledge:
			// What a flag says, and whether it was recorded, are the
			// flag: the orchestrator's, a subagent's and a CLI's
			// through the bridge alike.
			s.Note = noteFlag
		case st.Name == "kit setup":
			s.Note = noteKit
		case st.Kind == store.StepExec && strings.HasPrefix(st.Name, "check: "):
			s.Command = clip(scrub(str(in["command"])), maxField)
			if v, ok := in["expect_failure"].(bool); ok && v {
				s.Fields = append(s.Fields, Field{"expect_failure", "true"})
			}
			if v, ok := out["exit_code"].(float64); ok {
				s.ExitCode = strconv.Itoa(int(v))
			}
			if v, ok := out["passed"].(bool); ok {
				s.Outputs = append(s.Outputs, Field{"passed", strconv.FormatBool(v)})
			}
			if o := str(out["output"]); o != "" {
				s.Outputs = append(s.Outputs, Field{"output", clip(scrub(o), maxOutput)})
			}
			showError = true
		case shownTools[st.Name]:
			s.Purpose = oneLine(scrub(str(in["purpose"])), 300)
			if st.Name == skills.ToolExec {
				s.Command = clip(scrub(str(in["command"])), maxOutput)
			}
			for _, k := range shownArgs {
				if v, ok := in[k]; ok {
					s.Fields = append(s.Fields, Field{k, clip(scrub(value(v)), maxField)})
				}
			}
			s.Outputs, s.ExitCode = outputs(out)
			if gitlab && discussions[st.Name] {
				s.Outputs, s.Note = nil, noteGitLab
			}
			showError = true
		default:
			s.Purpose = oneLine(scrub(str(in["purpose"])), 300)
			s.Note = noteTool
		}
	case store.StepCritic:
		if v, ok := out["passed"].(bool); ok {
			s.Outputs = append(s.Outputs, Field{"accepted", strconv.FormatBool(v)})
		}
		if list, ok := out["failures"].([]any); ok && len(list) > 0 {
			var lines []string
			for _, f := range list {
				lines = append(lines, "- "+oneLine(str(f), 400))
			}
			s.Outputs = append(s.Outputs, Field{"unmet", clip(scrub(strings.Join(lines, "\n")), maxOutput)})
		}
		if j := str(out["judge"]); j != "" {
			s.Outputs = append(s.Outputs, Field{"judge", clip(scrub(j), maxOutput)})
		}
		showError = true
	case store.StepMerge:
		for _, k := range []string{"mode", "files", "added", "removed", "repositories"} {
			if v, ok := in[k]; ok {
				s.Fields = append(s.Fields, Field{k, value(v)})
			}
		}
		if d, ok := out["decision"].(map[string]any); ok {
			s.Outputs = append(s.Outputs, Field{"decision", oneLine(scrub(str(d["action"])+": "+str(d["reason"])), 400)})
		}
	case store.StepMessage:
		// Its name carries the author.
		s.Name = "message"
		s.Note = noteMessage
	}
	if showError && st.Error != "" {
		s.Error = clip(scrub(st.Error), maxField)
	}
}

// outputs lays out a tool's output: exec's exit code, stdout and stderr; a
// text value as text; anything else as indented JSON.
func outputs(out map[string]any) (fields []Field, exit string) {
	if v, ok := out["exit_code"].(float64); ok {
		exit = strconv.Itoa(int(v))
	}
	keys := make([]string, 0, len(out))
	for k := range out {
		if k != "exit_code" {
			keys = append(keys, k)
		}
	}
	// What a command or a read printed comes first, the rest by name.
	first := map[string]int{"stdout": 1, "stderr": 2, "content": 3, "output": 4}
	sort.Slice(keys, func(i, j int) bool {
		a, b := first[keys[i]], first[keys[j]]
		switch {
		case a != b && a != 0 && b != 0:
			return a < b
		case a != b:
			return a > b
		}
		return keys[i] < keys[j]
	})
	for _, k := range keys {
		v := value(out[k])
		if v == "" {
			continue
		}
		fields = append(fields, Field{k, clip(scrub(v), maxOutput)})
	}
	return fields, exit
}

// object decodes a step's JSON input or output as an object; anything else
// is an object with one key, "value".
func object(raw json.RawMessage) map[string]any {
	if len(raw) == 0 {
		return map[string]any{}
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) == nil && m != nil {
		return m
	}
	var v any
	if json.Unmarshal(raw, &v) == nil && v != nil {
		return map[string]any{"value": v}
	}
	return map[string]any{}
}

// value is a JSON value as text: a string as it is, anything else as
// indented JSON.
func value(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if enc.Encode(v) != nil {
		return ""
	}
	return strings.TrimSpace(b.String())
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

// linesByStep lists, per step, the lines of the change it wrote.
func linesByStep(res *store.SessionResult) map[string][]string {
	out := map[string][]string{}
	if res == nil || res.Provenance == nil {
		return out
	}
	span := func(b store.LineBlock) string {
		if b.End > b.Start {
			return strconv.Itoa(b.Start) + "–" + strconv.Itoa(b.End)
		}
		return strconv.Itoa(b.Start)
	}
	for _, rp := range res.Provenance.Repos {
		for _, f := range rp.Files {
			path := f.Path
			if rp.Dir != "" {
				path = rp.Dir + "/" + f.Path
			}
			per := map[string][]string{}
			var order []string
			add := func(id, s string) {
				if id == "" {
					return
				}
				if _, ok := per[id]; !ok {
					order = append(order, id)
				}
				per[id] = append(per[id], s)
			}
			for _, b := range f.Added {
				add(b.Step, "+"+span(b))
			}
			for _, b := range f.Removed {
				add(b.Step, "−"+span(b))
			}
			if len(f.Added) == 0 && len(f.Removed) == 0 {
				add(f.Last, "the whole file")
			}
			for _, id := range order {
				out[id] = append(out[id], path+" "+strings.Join(per[id], ", "))
			}
		}
	}
	return out
}

// duration writes d as 1h2m, 3m4s or 5.2s.
func duration(d time.Duration) string {
	switch {
	case d <= 0:
		return "0s"
	case d < time.Minute:
		return strconv.FormatFloat(d.Seconds(), 'f', 1, 64) + "s"
	case d < time.Hour:
		return d.Truncate(time.Second).String()
	default:
		return d.Truncate(time.Minute).String()
	}
}

func firstNonEmpty(list ...string) string {
	for _, s := range list {
		if s != "" {
			return s
		}
	}
	return ""
}
