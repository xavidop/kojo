package report

import (
	"html"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/store"
)

// cliOwnSession is a session whose skill ran on engine, a CLI whose own
// tools are named like kōjō's: every tool the bridge never offers under the
// run step, two tools the bridge does offer beside them, and the same
// read_file on kōjō's own agent.
func cliOwnSession(engine string) (*store.Session, []store.Step) {
	diff := "diff --git a/lib/mean.sh b/lib/mean.sh\n--- a/lib/mean.sh\n+++ b/lib/mean.sh\n@@ -1,1 +1,2 @@\n one\n+two\n"
	ses := &store.Session{ID: "ses_4", Repo: "github/acme/api", Status: store.SessionSucceeded, Surface: "github",
		Request: store.Request{Surface: "github", Repo: "github/acme/api", Number: 7, Title: "Add the mean", Actor: store.Actor{ID: "ana"}},
		Result: &store.SessionResult{Outcome: "draft_pr_opened", Passed: true, Diff: diff, Provenance: &store.Provenance{
			Repos: []store.RepoProvenance{{Files: []store.FileProvenance{
				{Path: "lib/mean.sh", Status: "M", Added: []store.LineBlock{{Start: 2, End: 2, Step: "write_file"}}},
			}}},
			Steps: map[string]store.ProvenanceStep{"write_file": {Seq: 4, Tool: "write_file", Skill: "change"}},
		}}}
	own := func(seq int, kind store.StepKind, name string) store.Step {
		return store.Step{ID: name, Seq: seq, ParentID: "a", Kind: kind, Name: name, Status: "failed", Error: "CLI OWN ERROR",
			Input: raw(map[string]any{"path": "CLI OWN PATH/prompt.md", "purpose": "CLI OWN PURPOSE", "content": "CLI OWN CONTENT",
				"command": "CLI OWN COMMAND", "pattern": "CLI OWN PATTERN", "dir": "CLI OWN DIR", "old_string": "CLI OWN OLD", "new_string": "CLI OWN NEW"}),
			Output: raw(map[string]any{"content": "CLI OWN OUTPUT", "stdout": "CLI OWN STDOUT", "exit_code": 3})}
	}
	steps := []store.Step{
		{ID: "s", Seq: 1, Kind: store.StepSubagent, Name: "change", Status: "ok", Output: raw(map[string]any{"passed": true, "attempts": 1})},
		{ID: "a", Seq: 2, ParentID: "s", Kind: store.StepAgent, Name: engine + " run", Status: "ok",
			Input: raw(map[string]any{"engine": engine}), Output: raw(map[string]any{"outcome": "ok"})},
		own(3, store.StepTool, "read_file"),
		own(4, store.StepTool, "write_file"),
		own(5, store.StepTool, "edit_file"),
		own(6, store.StepTool, "list_files"),
		own(7, store.StepTool, "search"),
		own(8, store.StepExec, "exec"),
		own(9, store.StepTool, "git_diff"),
		// Each CLI's shell tool, as its adapter names it.
		own(10, store.StepExec, "Bash"),
		own(11, store.StepExec, "shell"),
		own(12, store.StepExec, "run_terminal_cmd"),
		own(13, store.StepExec, "run_command"),
		// A result whose call the stream did not show.
		own(14, store.StepTool, "tool"),
		// kōjō's own tools, called through the bridge.
		{ID: "o", Seq: 15, ParentID: "a", Kind: store.StepTool, Name: "set_output", Status: "ok",
			Input: raw(map[string]any{"name": "TEST_CMD", "value": "sh test.sh"}), Output: raw(map[string]any{"ok": true})},
		{ID: "i", Seq: 16, ParentID: "a", Kind: store.StepTool, Name: "get_issue", Status: "failed", Error: "BRIDGED ERROR",
			Input: raw(map[string]any{"number": 7, "purpose": "read the issue"}), Output: raw(map[string]any{"title": "BRIDGED TITLE"})},
		// kōjō's own agent.
		{ID: "s2", Seq: 17, Kind: store.StepSubagent, Name: "look", Status: "ok", Output: raw(map[string]any{"passed": true, "attempts": 1})},
		{ID: "r2", Seq: 18, ParentID: "s2", Kind: store.StepTool, Name: "read_file", Status: "failed", Error: "KOJO READ ERROR",
			Input: raw(map[string]any{"path": "lib/mean.sh", "purpose": "see the function"}), Output: raw(map[string]any{"content": "KOJO READ OUTPUT"})},
	}
	return ses, steps
}

// Final review F20 (ruling R41): under a CLI's run step only a tool the
// bridge offers is kōjō's. Grok's and agy's own tools are named like
// kōjō's workspace tools, which the bridge never offers, and a CLI's read
// tool is not kept to the workspace: such a step shows its name and the
// lines it wrote, as any other tool of the CLI.
func TestACLIsToolNamedLikeKojosShowsItsNameOnly(t *testing.T) {
	t.Parallel()
	for _, engine := range []string{"grok", "agy"} {
		t.Run(engine, func(t *testing.T) {
			t.Parallel()
			rep := Build(cliOwnSession(engine))
			page := render(t, rep)
			for _, s := range rep.Steps[2:14] {
				assert.Equal(t, noteCLITool, s.Note, s.Name)
				assert.Empty(t, s.Purpose, s.Name)
				assert.Empty(t, s.Command, s.Name)
				assert.Empty(t, s.Fields, s.Name)
				assert.Empty(t, s.Outputs, s.Name)
				assert.Empty(t, s.Error, s.Name)
				assert.Empty(t, s.ExitCode, s.Name)
			}
			assert.Equal(t, 0, strings.Count(page, "CLI OWN"), "nothing a CLI's own step carries is on the page")
			assert.Equal(t, 12, strings.Count(page, html.EscapeString(noteCLITool)))

			// The step stays, so the changed line's link to it lands.
			w := rep.Steps[3]
			require.Equal(t, "write_file", w.Name)
			assert.Equal(t, []string{"lib/mean.sh +2"}, w.Lines)
			assert.Contains(t, page, `<a href="#step-4"`)
			assert.Contains(t, page, `id="step-4"`)

			// A tool the bridge offers is shown as on kōjō's own agent.
			out := rep.Steps[14]
			require.Equal(t, "set_output", out.Name)
			assert.Empty(t, out.Note)
			assert.Contains(t, out.Fields, Field{"name", "TEST_CMD"})
			issue := rep.Steps[15]
			require.Equal(t, "get_issue", issue.Name)
			assert.Equal(t, "read the issue", issue.Purpose)
			assert.Contains(t, issue.Fields, Field{"number", "7"})
			assert.Equal(t, "BRIDGED ERROR", issue.Error)
			assert.Contains(t, page, "BRIDGED TITLE")

			// And read_file outside a CLI's run is kōjō's.
			read := rep.Steps[17]
			require.Equal(t, "read_file", read.Name)
			assert.Empty(t, read.Note)
			assert.Equal(t, "see the function", read.Purpose)
			assert.Contains(t, read.Fields, Field{"path", "lib/mean.sh"})
			assert.Equal(t, "KOJO READ ERROR", read.Error)
			assert.Contains(t, page, "KOJO READ OUTPUT")
		})
	}
}

// kojoStepsSession is a session with steps of kōjō's own whose names hold
// "__": a goal check, a plugin's fetch, and beside them a CLI's shell tool
// named like a goal check and kōjō's plugin loading under the run step.
func kojoStepsSession() (*store.Session, []store.Step) {
	ses := &store.Session{ID: "ses_5", Repo: "github/acme/api", Status: store.SessionSucceeded, Surface: "github",
		Request: store.Request{Surface: "github", Repo: "github/acme/api", Number: 7, Title: "Add the mean", Actor: store.Actor{ID: "ana"}},
		Result:  &store.SessionResult{Outcome: "draft_pr_opened", Passed: true}}
	steps := []store.Step{
		{ID: "s", Seq: 1, Kind: store.StepSubagent, Name: "change", Status: "ok", Output: raw(map[string]any{"passed": true, "attempts": 1})},
		{ID: "p", Seq: 2, ParentID: "s", Kind: store.StepExec, Name: "agent plugin review__tools", Status: "ok",
			Input: raw(map[string]any{"engine": "claude-code", "plugin": "review__tools"})},
		{ID: "a", Seq: 3, ParentID: "s", Kind: store.StepAgent, Name: "claude-code run", Status: "ok",
			Input: raw(map[string]any{"engine": "claude-code"}), Output: raw(map[string]any{"outcome": "ok"})},
		{ID: "l", Seq: 4, ParentID: "a", Kind: store.StepExec, Name: "agent plugins load", Status: "failed", Error: "LOAD ERROR",
			Input:  raw(map[string]any{"engine": "claude-code", "commands": []string{"LOAD COMMAND"}, "purpose": "LOAD PURPOSE"}),
			Output: raw([]map[string]any{{"stdout": "LOAD OUTPUT", "exit_code": 1}})},
		// The CLI's shell tool, named by the stream like a goal check
		// and like an MCP server's tool.
		{ID: "x", Seq: 5, ParentID: "a", Kind: store.StepExec, Name: "check: mcp__private-server__run", Status: "ok",
			Input: raw(map[string]any{"command": "SPOOFED COMMAND"}), Output: raw(map[string]any{"output": "SPOOFED OUTPUT", "exit_code": 0})},
		{ID: "c", Seq: 6, ParentID: "s", Kind: store.StepCritic, Name: "goal critic", Status: "ok", Output: raw(map[string]any{"passed": true})},
		{ID: "k", Seq: 7, ParentID: "c", Kind: store.StepExec, Name: "check: lint__all", Status: "ok",
			Input: raw(map[string]any{"command": "sh lint.sh"}), Output: raw(map[string]any{"exit_code": 0, "passed": true, "output": "lint ok"})},
	}
	return ses, steps
}

// Re-review item 3: a goal check's step is not an MCP call whatever its
// name holds. A check named with "__" is listed with its command, and so is
// every other exec step of kōjō's own; only under a CLI's run can an exec
// step be an MCP server's tool, since there the stream names it.
func TestAGoalCheckNamedWithTwoUnderscoresIsListed(t *testing.T) {
	t.Parallel()
	rep := Build(kojoStepsSession())
	page := render(t, rep)

	check := stepNamed(rep, "check: lint__all")
	require.NotNil(t, check, "the goal check is listed")
	assert.Equal(t, "sh lint.sh", check.Command)
	assert.Equal(t, "0", check.ExitCode)
	assert.Contains(t, check.Outputs, Field{"output", "lint ok"})
	assert.NotNil(t, stepNamed(rep, "agent plugin review__tools"), "kōjō's fetch of a plugin is listed")

	assert.Nil(t, stepNamed(rep, "check: mcp__private-server__run"), "a CLI's tool is what the stream names it")
	assert.Equal(t, 1, rep.MCPStepsLeftOut)
	for _, hidden := range []string{"private-server", "SPOOFED COMMAND", "SPOOFED OUTPUT"} {
		assert.NotContains(t, page, hidden)
	}
}

// kōjō's own step under a CLI's run, the loading of the engine's plugins, is
// not called a tool of the CLI. Nothing of it but its name is shown: the
// commands name the plugins' directories and their output is the CLI's.
func TestKojosPluginLoadingUnderARunIsNotTheCLIsTool(t *testing.T) {
	t.Parallel()
	rep := Build(kojoStepsSession())
	page := render(t, rep)
	load := stepNamed(rep, "agent plugins load")
	require.NotNil(t, load)
	assert.Equal(t, notePlugins, load.Note)
	assert.Empty(t, load.Purpose)
	assert.Empty(t, load.Command)
	assert.Empty(t, load.Fields)
	assert.Empty(t, load.Outputs)
	assert.Empty(t, load.Error)
	assert.NotContains(t, page, html.EscapeString(noteCLITool))
	for _, hidden := range []string{"LOAD COMMAND", "LOAD PURPOSE", "LOAD OUTPUT", "LOAD ERROR"} {
		assert.NotContains(t, page, hidden)
	}
}
