package report

import (
	"bytes"
	"encoding/json"
	"html"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/store"
)

func raw(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// hostile is text an attacker could get into a session: an issue body, a
// file in the repository, a command's output, a model's answer.
const hostile = `<script>alert(1)</script><img src=x onerror=alert(2)>" onmouseover="alert(3)" x='</style><a href="javascript:alert(4)">x</a> [click](javascript:alert(5)) ![i](https://evil.test/p.png) <svg onload=alert(6)>`

// hostileSession is a session where every field that came from outside or
// from a model holds hostile text.
func hostileSession() (*store.Session, []store.Step) {
	t0 := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	diff := "diff --git a/" + "x\"><script>alert(7)</script>.go b/x\"><script>alert(7)</script>.go\n" +
		"--- a/x.go\n+++ b/x.go\n@@ -1,2 +1,2 @@\n-old <script>alert(8)</script>\n+new <img src=x onerror=alert(9)>\n same\n"
	ses := &store.Session{
		ID: "ses_1", Repo: "github/acme/api", Status: store.SessionSucceeded, Surface: "github", Trigger: "mention",
		Title:     hostile,
		Request:   store.Request{Surface: "github", Repo: "github/acme/api", Number: 7, Title: hostile, Text: hostile, Actor: store.Actor{ID: hostile}},
		StartedAt: t0, EndedAt: t0.Add(3 * time.Minute),
		Result: &store.SessionResult{Outcome: "draft_pr_opened", Passed: true, Summary: hostile, Report: "## " + hostile + "\n- " + hostile + "\n```\n" + hostile + "\n```",
			Risk:         &store.Risk{Score: 0.4, Level: "medium\"><script>", Reasons: []string{hostile}},
			PullRequests: []store.PullRequestLink{{Repo: "github/acme/api", Number: 9, URL: "javascript:alert(10)"}},
			Diff:         diff,
			Provenance: &store.Provenance{Steps: map[string]store.ProvenanceStep{"stp_w": {Seq: 4, Tool: "write_file", Intent: hostile}},
				Repos: []store.RepoProvenance{{Files: []store.FileProvenance{{Path: "x\"><script>alert(7)</script>.go", Status: "M",
					Added: []store.LineBlock{{Start: 1, End: 1, Step: "stp_w"}}}}}}}},
	}
	steps := []store.Step{
		{ID: "stp_e", Seq: 3, Kind: store.StepExec, Name: "exec", Status: "ok",
			Input:  raw(map[string]any{"command": hostile, "purpose": hostile}),
			Output: raw(map[string]any{"exit_code": 0, "stdout": hostile, "stderr": hostile})},
		{ID: "stp_w", Seq: 4, Kind: store.StepTool, Name: "write_file", Status: "failed", Error: hostile,
			Input: raw(map[string]any{"path": hostile, "content": hostile, "purpose": hostile})},
	}
	return ses, steps
}

func render(t *testing.T, rep *Report) string {
	t.Helper()
	var b bytes.Buffer
	require.NoError(t, Render(&b, rep))
	return b.String()
}

var hrefs = regexp.MustCompile(`(?i)\s(?:href|src|action|formaction)="([^"]*)"`)

// attributeNames lists the names of the attributes of every tag of a page,
// reading a quoted value as a value, the way a browser does.
func attributeNames(page string) []string {
	var names []string
	for i := 0; i < len(page); i++ {
		if page[i] != '<' || i+1 >= len(page) || !isLetter(page[i+1]) {
			continue
		}
		j := i + 1
		for j < len(page) && isLetter(page[j]) {
			j++
		}
		for j < len(page) && page[j] != '>' {
			switch page[j] {
			case ' ', '\n', '\t', '/':
				j++
			default:
				start := j
				for j < len(page) && !strings.ContainsRune(" \n\t=>/", rune(page[j])) {
					j++
				}
				names = append(names, strings.ToLower(page[start:j]))
				if j < len(page) && page[j] == '=' {
					j++
					if q := page[j]; q == '"' || q == '\'' {
						end := strings.IndexByte(page[j+1:], q)
						j += end + 2
					} else {
						for j < len(page) && !strings.ContainsRune(" \n\t>", rune(page[j])) {
							j++
						}
					}
				}
			}
		}
		i = j
	}
	return names
}

func isLetter(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

// Every piece of text from outside or from a model is escaped: no element,
// attribute or link of it reaches the page.
func TestRenderEscapesHostileInput(t *testing.T) {
	t.Parallel()
	ses, steps := hostileSession()
	rep := Build(ses, steps)
	rep.Dashboard, rep.Expires, rep.Generated = "https://kojo.test/sessions/ses_1", time.Now().Add(time.Hour), time.Now()
	page := render(t, rep)

	assert.NotContains(t, strings.ToLower(page), "<script", "no script element, inline or from the input")
	assert.NotContains(t, strings.ToLower(page), "<img")
	assert.NotContains(t, strings.ToLower(page), "<svg onload")
	names := attributeNames(page)
	assert.Contains(t, names, "href", "the attribute reader works")
	for _, name := range names {
		assert.False(t, strings.HasPrefix(name, "on"), "an event handler attribute: %s", name)
	}
	assert.Equal(t, 1, strings.Count(page, "</style>"), "the input cannot close the style element")
	for _, m := range hrefs.FindAllStringSubmatch(page, -1) {
		u := m[1]
		ok := u == "data:," || u == "#ZgotmplZ" || regexp.MustCompile(`^#step-\d+$`).MatchString(u) || u == "https://kojo.test/sessions/ses_1"
		assert.True(t, ok, "unexpected link %q", u)
	}
	assert.NotContains(t, page, `href="javascript:`)
	assert.Contains(t, page, `href="#ZgotmplZ"`, "a javascript: URL of a pull request is neutralised")
	assert.Contains(t, page, "&lt;script&gt;alert(1)&lt;/script&gt;", "the text is shown, escaped")
	assert.Contains(t, page, "[click](javascript:alert(5))", "a Markdown link stays text")
	assert.Contains(t, page, `href="#step-4"`, "the diff's line links its step")
}

func TestMarkdownIsEscaped(t *testing.T) {
	t.Parallel()
	got := string(markdown("# T <b>\n\nA **bold** and `<code>` [l](javascript:x)\n- one\n  - two <i>\n1. first\n> quote <q>\n```\n<script>\n```"))
	assert.Equal(t, "<h3>T &lt;b&gt;</h3>\n"+
		"<p>A <strong>bold</strong> and <code>&lt;code&gt;</code> [l](javascript:x)</p>\n"+
		"<ul>\n<li>one</li>\n<li class=\"sub\">two &lt;i&gt;</li>\n</ul>\n"+
		"<ol>\n<li>first</li>\n</ol>\n"+
		"<blockquote>quote &lt;q&gt;</blockquote>\n"+
		"<pre><code>&lt;script&gt;\n</code></pre>\n", got)
	assert.Equal(t, "<pre><code>open\n</code></pre>\n", string(markdown("```\nopen")), "a fence left open is closed")
}

// What a report leaves out of each kind of step.
func TestBuildLeavesOut(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	ses := &store.Session{ID: "ses_2", Repo: "github/acme/api", Status: store.SessionFailed, Surface: "slack",
		Title:   "the private channel's message",
		Request: store.Request{Surface: "slack", Repo: "github/acme/api", Text: "please fix the thing customer X reported", Actor: store.Actor{ID: "U0PRIVATE"}},
		Error:   "create sandbox: credential npm-internal is not allowed", StartedAt: t0}
	at := func(i int) time.Time { return t0.Add(time.Duration(i) * time.Second) }
	steps := []store.Step{
		{ID: "o", Seq: 1, Kind: store.StepOrchestrator, Name: "orchestrator", Status: "ok", Model: "anthropic/claude-opus-5-5", CostUSD: 0.2,
			Input: raw(map[string]any{"tier": "strong", "messages": 2}), Output: raw(map[string]any{"text": "SYSTEM PROMPT ECHO", "tool_calls": []any{}}), StartedAt: at(0), EndedAt: at(2)},
		{ID: "s", Seq: 2, Kind: store.StepSubagent, Name: "fix-bug", Status: "ok", Input: raw(map[string]any{"task": "TASK TEXT"}),
			Output: raw(map[string]any{"passed": true, "attempts": 2, "summary": "SUBAGENT SUMMARY"})},
		{ID: "sb", Seq: 3, ParentID: "s", Kind: store.StepSandbox, Name: "create sandbox", Status: "failed", Error: "image ghcr.io/internal/img",
			Input: raw(map[string]any{"image": "ghcr.io/internal/img", "egress": []string{"registry.internal"}})},
		{ID: "k", Seq: 4, ParentID: "s", Kind: store.StepExec, Name: "kit setup", Status: "ok",
			Input: raw(map[string]any{"command": "npm config set //r/:_authToken $NPM_TOKEN"}), Output: raw(map[string]any{"stdout": "KIT OUTPUT"})},
		{ID: "m", Seq: 5, ParentID: "s", Kind: store.StepTool, Name: "memory_search", Status: "ok",
			Input: raw(map[string]any{"query": "MEMORY QUERY"}), Output: raw(map[string]any{"memories": []string{"TEAM MEMORY"}})},
		{ID: "msg", Seq: 6, ParentID: "s", Kind: store.StepMessage, Name: "message from ana@acme.test", Status: "ok",
			Input: raw(map[string]any{"text": "MESSAGE TEXT"})},
		{ID: "x", Seq: 7, ParentID: "s", Kind: store.StepExec, Name: "exec", Status: "ok",
			Input:  raw(map[string]any{"command": "env | grep -i proxy", "purpose": "see the proxy"}),
			Output: raw(map[string]any{"exit_code": 0, "stdout": "HTTPS_PROXY=http://sbx_1:s3cr3t-token@proxy:3128\nNPM_TOKEN=kojo-placeholder-npm-internal\n"})},
		{ID: "u", Seq: 8, ParentID: "s", Kind: store.StepTool, Name: "tracker_get_ticket", Status: "ok",
			Input: raw(map[string]any{"id": "LIN-1", "purpose": "read the ticket"}), Output: raw(map[string]any{"body": "PRIVATE TICKET"})},
		{ID: "c", Seq: 9, ParentID: "s", Kind: store.StepCritic, Name: "goal critic", Status: "ok",
			Output: raw(map[string]any{"passed": false, "failures": []string{"check \"tests\" failed"}, "judge": "the fix is partial"})},
		{ID: "ch", Seq: 10, Kind: store.StepSurface, Name: "chat message", Status: "ok", Input: raw(map[string]any{"channel": "C0PRIVATE"})},
	}
	rep := Build(ses, steps)
	page := render(t, rep)
	for _, secret := range []string{"SYSTEM PROMPT ECHO", "TASK TEXT", "SUBAGENT SUMMARY", "ghcr.io/internal/img", "registry.internal",
		"_authToken", "KIT OUTPUT", "MEMORY QUERY", "TEAM MEMORY", "ana@acme.test", "MESSAGE TEXT", "s3cr3t-token", "npm-internal",
		"PRIVATE TICKET", "LIN-1", "C0PRIVATE", "customer X", "the private channel", "credential npm-internal", "U0PRIVATE"} {
		assert.NotContains(t, page, secret)
	}
	assert.Contains(t, page, "Asked through slack: the text and who asked are not shown.")
	assert.Contains(t, page, "Session ses_2", "a title from chat is replaced")
	assert.Contains(t, page, "http://[redacted]@proxy:3128")
	assert.Contains(t, page, "kojo-placeholder-[redacted]")
	assert.Contains(t, page, "see the proxy", "a tool call's purpose is shown")
	assert.Contains(t, page, "read the ticket", "even for a tool whose input and output are not")
	assert.Contains(t, page, "the fix is partial", "the critic's verdict is shown")
	assert.Contains(t, page, "anthropic/claude-opus-5-5")
	for _, note := range []string{noteMessage, noteKit, noteMemory, noteTool} {
		assert.Contains(t, page, html.EscapeString(note))
	}
	assert.Equal(t, "message", rep.Steps[5].Name, "a message step's name carries its author")
	assert.Equal(t, 1, rep.Steps[2].Depth)
}

// GitLab returns confidential issues and internal notes to the bot, even on
// a public project: the tools that read discussions show no output there.
func TestBuildOnGitLab(t *testing.T) {
	t.Parallel()
	step := store.Step{ID: "i", Seq: 1, Kind: store.StepTool, Name: "list_issues", Status: "ok",
		Input: raw(map[string]any{"state": "open", "purpose": "find stale issues"}), Output: raw(map[string]any{"issues": []string{"CONFIDENTIAL ISSUE"}})}
	diff := store.Step{ID: "d", Seq: 2, Kind: store.StepTool, Name: "get_pr_diff", Status: "ok",
		Input: raw(map[string]any{"number": 3}), Output: raw(map[string]any{"diff": "a diff line"})}
	for repo, shown := range map[string]bool{"gitlab/acme/api": false, "github/acme/api": true, "forgejo/acme/api": true} {
		rep := Build(&store.Session{ID: "ses_3", Repo: repo, Request: store.Request{Repo: repo}}, []store.Step{step, diff})
		page := render(t, rep)
		assert.Equal(t, shown, strings.Contains(page, "CONFIDENTIAL ISSUE"), repo)
		assert.Contains(t, page, "find stale issues", "the purpose and the arguments stay, %s", repo)
		assert.Contains(t, page, "a diff line", "a diff is not a discussion, %s", repo)
	}
}

func TestBuildFromTheForge(t *testing.T) {
	t.Parallel()
	ses, _ := hostileSession()
	ses.Request.Text, ses.Request.Title, ses.Title = "The last page repeats items.", "Pagination", "Pagination"
	rep := Build(ses, nil)
	assert.Equal(t, "The last page repeats items.", rep.Text, "an issue's text is as visible as its repository")
	assert.Equal(t, "Pagination", rep.Title)
	assert.Equal(t, "Issue #7", rep.Target)
	assert.Equal(t, hostile, rep.Actor, "the login of an issue's author is public")
	require.Len(t, rep.Diff, 1)
	assert.Equal(t, 1, rep.Diff[0].Added)
	assert.Equal(t, 4, rep.Diff[0].Rows[2].Step, "the added line is the write's")
	assert.Equal(t, 8, rep.Risk.Pin, "0.4 sits at 40%")
}

func TestScrub(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "HTTPS_PROXY=http://[redacted]@kojo-proxy:3128 git clone https://[redacted]@github.com/a/b",
		scrub("HTTPS_PROXY=http://sbx_9:tok-123@kojo-proxy:3128 git clone https://x-access-token:kojo-placeholder-github@github.com/a/b"))
	assert.Equal(t, "TOKEN=kojo-placeholder-[redacted] other", scrub("TOKEN=kojo-placeholder-npm.internal other"))
	assert.Equal(t, "mail ana@acme.test and see https://example.com/a@b", scrub("mail ana@acme.test and see https://example.com/a@b"),
		"an address with @ in its path, and an email, are left alone")
}

func TestClip(t *testing.T) {
	t.Parallel()
	s := strings.Repeat("ü", 3000)
	got := clip(s, 1000)
	assert.Less(t, len(got), 1100)
	assert.Contains(t, got, "bytes not shown")
	assert.True(t, strings.HasPrefix(got, "ü") && strings.HasSuffix(got, "ü"))
	assert.Equal(t, "short", clip("short", 10))
}

// agentSession is a session whose skill ran on a coding-agent CLI: the
// CLI's own tools, kōjō's tools through the bridge, and MCP tools of every
// kind, with a change the CLI's Write wrote.
func agentSession() (*store.Session, []store.Step) {
	diff := "diff --git a/lib/mean.sh b/lib/mean.sh\n--- a/lib/mean.sh\n+++ b/lib/mean.sh\n@@ -1,1 +1,2 @@\n one\n+two\n" +
		"diff --git a/notes.md b/notes.md\n--- a/notes.md\n+++ b/notes.md\n@@ -1,1 +1,2 @@\n one\n+note\n"
	ses := &store.Session{ID: "ses_3", Repo: "github/acme/api", Status: store.SessionSucceeded, Surface: "github",
		Request: store.Request{Surface: "github", Repo: "github/acme/api", Number: 7, Title: "Add the mean", Actor: store.Actor{ID: "ana"}},
		Result: &store.SessionResult{Outcome: "draft_pr_opened", Passed: true, Diff: diff, Provenance: &store.Provenance{
			Repos: []store.RepoProvenance{{Files: []store.FileProvenance{
				{Path: "lib/mean.sh", Status: "M", Added: []store.LineBlock{{Start: 2, End: 2, Step: "w"}}},
				{Path: "notes.md", Status: "M", Added: []store.LineBlock{{Start: 2, End: 2, Step: "pm"}}},
			}}},
			Steps: map[string]store.ProvenanceStep{
				"w":  {Seq: 4, Tool: "Write", Skill: "change"},
				"pm": {Seq: 7, Tool: "mcp__notes-internal__append", Skill: "change"},
			}}}}
	steps := []store.Step{
		{ID: "s", Seq: 1, Kind: store.StepSubagent, Name: "change", Status: "ok", Output: raw(map[string]any{"passed": true, "attempts": 1})},
		{ID: "a", Seq: 2, ParentID: "s", Kind: store.StepAgent, Name: "claude-code run", Status: "ok",
			Input:  raw(map[string]any{"engine": "claude-code", "model": "claude-opus-5-5"}),
			Output: raw(map[string]any{"outcome": "ok", "result": "CLI RESULT TEXT"})},
		{ID: "m", Seq: 3, ParentID: "a", Kind: store.StepModel, Name: "subagent:change", Status: "ok", Model: "claude-opus-5-5",
			Output: raw(map[string]any{"text": "CLI MODEL TEXT"})},
		// The CLI's own tools.
		{ID: "w", Seq: 4, ParentID: "a", Kind: store.StepTool, Name: "Write", Status: "failed", Error: "CLI TOOL ERROR",
			Input:  raw(map[string]any{"file_path": "lib/mean.sh", "content": "CLI WRITE CONTENT", "purpose": "CLI WRITE PURPOSE", "path": "CLI WRITE PATH"}),
			Output: raw("CLI WRITE OUTPUT")},
		{ID: "b", Seq: 5, ParentID: "a", Kind: store.StepExec, Name: "Bash", Status: "ok",
			Input:  raw(map[string]any{"command": "CLI BASH COMMAND", "description": "CLI BASH DESCRIPTION"}),
			Output: raw(map[string]any{"stdout": "CLI BASH OUTPUT", "exit_code": 0})},
		// The CLI's own MCP server's tool (a plugin's), then the same by
		// its result alone, then an MCP tool kōjō called for the CLI
		// through the bridge.
		{ID: "pm0", Seq: 6, ParentID: "a", Kind: store.StepTool, Name: "mcp__plugin-private__lookup", Status: "ok",
			Input: raw(map[string]any{"purpose": "PLUGIN PURPOSE", "query": "PLUGIN QUERY"}), Output: raw("PLUGIN OUTPUT")},
		{ID: "pm", Seq: 7, ParentID: "a", Kind: store.StepTool, Name: "mcp__notes-internal__append", Status: "ok",
			Input: raw(map[string]any{"text": "NOTES TEXT"}), Output: raw("NOTES OUTPUT")},
		{ID: "bm", Seq: 8, ParentID: "a", Kind: store.StepTool, Name: "linear-internal__get_issue", Status: "ok",
			Input: raw(map[string]any{"purpose": "BRIDGED PURPOSE", "number": 7}), Output: raw(map[string]any{"text": "BRIDGED OUTPUT"})},
		// kōjō's own tool, called through the bridge.
		{ID: "o", Seq: 9, ParentID: "a", Kind: store.StepTool, Name: "set_output", Status: "ok",
			Input: raw(map[string]any{"name": "TEST_CMD", "value": "sh test.sh"}), Output: raw(map[string]any{"ok": true})},
		// An MCP tool on kōjō's own agent.
		{ID: "s2", Seq: 10, Kind: store.StepSubagent, Name: "triage", Status: "ok", Output: raw(map[string]any{"passed": true, "attempts": 1})},
		{ID: "km", Seq: 11, ParentID: "s2", Kind: store.StepTool, Name: "wiki-internal__search", Status: "failed", Error: "WIKI ERROR",
			Input: raw(map[string]any{"purpose": "WIKI PURPOSE", "pattern": "WIKI PATTERN"}), Output: raw(map[string]any{"text": "WIKI OUTPUT"})},
		{ID: "x", Seq: 12, ParentID: "s2", Kind: store.StepExec, Name: "exec", Status: "ok",
			Input: raw(map[string]any{"command": "sh test.sh", "purpose": "run the tests"}), Output: raw(map[string]any{"exit_code": 0, "stdout": "ok"})},
	}
	return ses, steps
}

func stepNamed(rep *Report, name string) *Step {
	for i := range rep.Steps {
		if rep.Steps[i].Name == name {
			return &rep.Steps[i]
		}
	}
	return nil
}

// A coding-agent CLI's own tool step shows the tool's name and the lines it
// wrote, and nothing else: its arguments, its output, its error and what
// the model said it was for come from the CLI. The step stays, so a changed
// line's link to it lands.
func TestACLIsOwnToolShowsItsNameOnly(t *testing.T) {
	t.Parallel()
	rep := Build(agentSession())
	page := render(t, rep)
	for _, name := range []string{"Write", "Bash"} {
		s := stepNamed(rep, name)
		require.NotNil(t, s, "%s is listed", name)
		assert.Equal(t, noteCLITool, s.Note)
		assert.Empty(t, s.Purpose)
		assert.Empty(t, s.Command)
		assert.Empty(t, s.Fields)
		assert.Empty(t, s.Outputs)
		assert.Empty(t, s.Error)
		assert.Empty(t, s.ExitCode)
	}
	for _, hidden := range []string{"CLI WRITE CONTENT", "CLI WRITE PURPOSE", "CLI WRITE PATH", "CLI WRITE OUTPUT", "CLI TOOL ERROR",
		"CLI BASH COMMAND", "CLI BASH DESCRIPTION", "CLI BASH OUTPUT", "CLI RESULT TEXT", "CLI MODEL TEXT"} {
		assert.NotContains(t, page, hidden)
	}
	assert.Contains(t, page, html.EscapeString(noteCLITool))
	assert.Equal(t, []string{"lib/mean.sh +2"}, stepNamed(rep, "Write").Lines, "the lines it wrote are the change, which is shown")
	assert.Contains(t, page, `<a href="#step-4"`, "the changed line links to the step")
	assert.Contains(t, page, `id="step-4"`, "which is on the page")

	// kōjō's own tools are shown as on its own agent, through the bridge
	// too.
	out := stepNamed(rep, "set_output")
	require.NotNil(t, out)
	assert.Contains(t, out.Fields, Field{"name", "TEST_CMD"})
	x := stepNamed(rep, "exec")
	require.NotNil(t, x)
	assert.Equal(t, "sh test.sh", x.Command)
	assert.Equal(t, "run the tests", x.Purpose)
}

// An MCP tool's step is not on the page at all: its name is the server's,
// and an MCP server can be a private one. That holds for kōjō's call on its
// own agent, its call for a CLI through the bridge, and a CLI's call of its
// own server.
func TestAnMCPToolStepIsLeftOut(t *testing.T) {
	t.Parallel()
	rep := Build(agentSession())
	page := render(t, rep)
	for _, name := range []string{"mcp__plugin-private__lookup", "mcp__notes-internal__append", "linear-internal__get_issue", "wiki-internal__search"} {
		assert.Nil(t, stepNamed(rep, name), name)
	}
	for _, hidden := range []string{"plugin-private", "notes-internal", "linear-internal", "wiki-internal", "PLUGIN PURPOSE", "PLUGIN QUERY",
		"PLUGIN OUTPUT", "NOTES TEXT", "NOTES OUTPUT", "BRIDGED PURPOSE", "BRIDGED OUTPUT", "WIKI PURPOSE", "WIKI PATTERN", "WIKI OUTPUT", "WIKI ERROR"} {
		assert.NotContains(t, page, hidden)
	}
	assert.Equal(t, 4, rep.MCPStepsLeftOut)
	assert.Contains(t, page, "4 calls of MCP servers' tools are not listed")
	// A line such a step wrote links to nothing and names no tool.
	assert.NotContains(t, page, `href="#step-7"`)
	assert.NotContains(t, page, `id="step-7"`)
	assert.Len(t, rep.Steps, 8, "every other step is listed")
}

// A knowledge flag's step shows its name and a note, and nothing it carries:
// its kind, subject, text and answer are the flag, which a report never
// shows. That holds for the orchestrator's flag, a subagent's on kōjō's
// agent, and a coding-agent CLI's, which comes through the bridge.
func TestAKnowledgeFlagIsNotShown(t *testing.T) {
	t.Parallel()
	ses := &store.Session{ID: "ses_7", Repo: "github/acme/api", Status: store.SessionSucceeded, Surface: "github",
		Request: store.Request{Surface: "github", Repo: "github/acme/api", Number: 7, Title: "Add the mean", Actor: store.Actor{ID: "ana"}},
		Result:  &store.SessionResult{Outcome: "draft_pr_opened", Passed: true}}
	flag := func(id string, seq int, parent string) store.Step {
		return store.Step{ID: id, Seq: seq, ParentID: parent, Kind: store.StepTool, Name: "flag_knowledge", Status: "failed", Error: "FLAG ERROR",
			Input: raw(map[string]any{"kind": "wrong", "about": "memory", "subject": "FLAG SUBJECT", "what": "FLAG WHAT",
				"correction": "FLAG CORRECTION", "how_known": "FLAG HOW", "purpose": "FLAG PURPOSE", "name": "FLAG NAME", "body": "FLAG BODY"}),
			Output: raw(map[string]any{"flagged": false, "note": "FLAG NOTE", "content": "FLAG CONTENT"})}
	}
	steps := []store.Step{
		flag("f0", 1, ""),
		{ID: "s", Seq: 2, Kind: store.StepSubagent, Name: "change", Status: "ok", Output: raw(map[string]any{"passed": true, "attempts": 1})},
		flag("f1", 3, "s"),
		{ID: "a", Seq: 4, ParentID: "s", Kind: store.StepAgent, Name: "claude-code run", Status: "ok",
			Input: raw(map[string]any{"engine": "claude-code"}), Output: raw(map[string]any{"outcome": "ok"})},
		flag("f2", 5, "a"),
	}
	rep := Build(ses, steps)
	page := render(t, rep)
	n := 0
	for _, s := range rep.Steps {
		if s.Name != "flag_knowledge" {
			continue
		}
		n++
		assert.Equal(t, noteFlag, s.Note)
		assert.Empty(t, s.Purpose)
		assert.Empty(t, s.Command)
		assert.Empty(t, s.Fields)
		assert.Empty(t, s.Outputs)
		assert.Empty(t, s.Error)
		assert.Empty(t, s.ExitCode)
	}
	assert.Equal(t, 3, n, "each flag's step is listed")
	assert.Zero(t, rep.MCPStepsLeftOut)
	assert.Equal(t, 0, strings.Count(page, "FLAG "), "nothing a flag's step carries is on the page")
	assert.Equal(t, 3, strings.Count(page, html.EscapeString(noteFlag)))
}
