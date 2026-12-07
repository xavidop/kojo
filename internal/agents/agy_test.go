package agents

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func agyAdapter(t *testing.T) Adapter {
	t.Helper()
	a, ok := Get("agy")
	require.True(t, ok)
	return a
}

func agyEvents(t *testing.T, file string) []Event {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "agy", file))
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	var evs []Event
	require.NoError(t, ReadEvents(f, agyAdapter(t), func(e Event) { evs = append(evs, e) }))
	return evs
}

func TestAgyCommandNeedsNoInterpolation(t *testing.T) {
	a := agyAdapter(t)
	hostile := "/h/p'; rm -rf / #$(id)`id`\n.md"
	c := Config{Home: "/home/a'b", PromptFile: hostile, Model: "gemini-3.8-flash-medium", System: "Be brief."}
	got := a.Command(c)
	require.Len(t, got, 8)
	assert.Equal(t, []string{"sh", "-c"}, got[:2])
	script := got[2]
	assert.Equal(t, `p=$(cat "$2" "$1") || exit 1; shift 2; exec agy -p "$p" --output-format stream-json --dangerously-skip-permissions "$@"`, script)
	assert.Equal(t, "agy", got[3])
	assert.Equal(t, hostile, got[4])
	assert.Equal(t, "/home/a'b/system-prompt.md", got[5])
	assert.Equal(t, []string{"--model", "gemini-3.8-flash-medium"}, got[6:])
	// Nothing a person or a model chose is in the script.
	for _, v := range []string{hostile, c.Home, c.Model, "rm -rf"} {
		assert.NotContains(t, script, v)
	}

	// Without system text the second path is /dev/null, so $2 always exists.
	got = a.Command(Config{Home: "/h", PromptFile: "/h/prompt.md", Args: []string{"--effort", "high"}})
	assert.Equal(t, []string{"sh", "-c", script, "agy", "/h/prompt.md", "/dev/null", "--effort", "high"}, got)
}

// The script run for real, with an agy that prints its arguments: the system
// text comes first, the prompt follows, and what a file holds is never parsed
// as shell or as a flag.
func TestAgyCommandRuns(t *testing.T) {
	dir := t.TempDir()
	stub := filepath.Join(dir, "bin")
	require.NoError(t, os.MkdirAll(stub, 0o755))
	out := filepath.Join(dir, "args")
	require.NoError(t, os.WriteFile(filepath.Join(stub, "agy"),
		[]byte("#!/bin/sh\nfor a in \"$@\"; do printf '%s\\0' \"$a\"; done > \"$OUT\"\n"), 0o755))
	home := filepath.Join(dir, "home")
	require.NoError(t, os.MkdirAll(home, 0o755))
	a := agyAdapter(t)
	files, err := a.Files(Config{Home: home, System: "--model evil\n$(touch pwned)"})
	require.NoError(t, err)
	for name, b := range files {
		p := filepath.Join(home, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, b, 0o600))
	}
	prompt := filepath.Join(dir, "it's a prompt.md")
	require.NoError(t, os.WriteFile(prompt, []byte("Fix `the bug` $HOME\n\n"), 0o600))

	argv := a.Command(Config{Home: home, PromptFile: prompt, Model: "m", System: "--model evil\n$(touch pwned)"})
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + stub + ":/usr/bin:/bin", "OUT=" + out}
	require.NoError(t, cmd.Run())
	raw, err := os.ReadFile(out)
	require.NoError(t, err)
	args := strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
	require.Equal(t, 7, len(args), "%q", args)
	assert.Equal(t, "-p", args[0])
	assert.Equal(t, "--model evil\n$(touch pwned)\n\nFix `the bug` $HOME", args[1])
	assert.Equal(t, []string{"--output-format", "stream-json", "--dangerously-skip-permissions", "--model", "m"}, args[2:])
	assert.NoFileExists(t, filepath.Join(dir, "pwned"))

	// A prompt file that cannot be read stops the run instead of sending an
	// empty prompt.
	argv = a.Command(Config{Home: home, PromptFile: filepath.Join(dir, "missing"), System: "x"})
	cmd = exec.Command(argv[0], argv[1:]...)
	cmd.Env = []string{"PATH=" + stub + ":/usr/bin:/bin", "OUT=" + out + ".2"}
	assert.Error(t, cmd.Run())
	assert.NoFileExists(t, out+".2")
}

func TestAgyFiles(t *testing.T) {
	a := agyAdapter(t)
	files, err := a.Files(Config{Home: "/h", System: "Be brief.", NoShell: true, NoEdit: true,
		MCPCommand: []string{"sh", "/h/mcp/relay.sh"}})
	require.NoError(t, err)
	assert.Equal(t, []string{".gemini/antigravity-cli/settings.json", ".gemini/config/mcp_config.json", "system-prompt.md"}, sortedKeys(files))
	assert.JSONEq(t, `{"modelProvider":"gemini","permissions":{"deny":["command(*)","write_file(*)","read_url(*)"]}}`,
		string(files[".gemini/antigravity-cli/settings.json"]))
	assert.JSONEq(t, `{"mcpServers":{"kojo":{"command":"sh","args":["/h/mcp/relay.sh"]}}}`,
		string(files[".gemini/config/mcp_config.json"]))
	assert.Equal(t, "Be brief.\n\n", string(files["system-prompt.md"]))

	// Each tool a skill keeps is one deny rule fewer. read_url(*) only covers
	// the read_url_content tool: it does not turn web search off (CanDisableWeb).
	for _, tc := range []struct {
		c    Config
		deny string
	}{
		{Config{Web: true}, ``},
		{Config{Web: true, NoShell: true}, `"command(*)"`},
		{Config{Web: true, NoEdit: true}, `"write_file(*)"`},
		{Config{NoShell: true}, `"command(*)","read_url(*)"`},
		{Config{}, `"read_url(*)"`},
	} {
		files, err := a.Files(tc.c)
		require.NoError(t, err)
		want := `{"modelProvider":"gemini"}`
		if tc.deny != "" {
			want = `{"modelProvider":"gemini","permissions":{"deny":[` + tc.deny + `]}}`
		}
		assert.JSONEq(t, want, string(files[".gemini/antigravity-cli/settings.json"]), "%+v", tc.c)
		// No MCP bridge: the server entry still parses and starts nothing.
		assert.JSONEq(t, `{"mcpServers":{"kojo":{"command":"true","args":[]}}}`, string(files[".gemini/config/mcp_config.json"]))
	}

	// Without system text the file is empty, and still there for $2.
	files, err = a.Files(Config{Web: true})
	require.NoError(t, err)
	assert.Equal(t, "", string(files["system-prompt.md"]))
}

func sortedKeys(m map[string][]byte) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// The tools agy 1.5.3 offered the model in tools.jsonl (the model listed them;
// init names 60, the rest are listed but not offered).
var agyOffered = []string{"ask_question", "define_subagent", "edit_file", "invoke_subagent", "manage_subagents",
	"manage_task", "read_file", "run_command", "schedule", "search_web", "send_message", "write_file"}

// Narrow is true for each side because every offered tool that runs a command
// or writes a file was refused on the real CLI with the approve-all flag on:
// run_command, write_file, edit_file directly (denied.jsonl), through a
// subagent of the built-in type and of a type the model defined with
// enable_write_tools (subagent.jsonl), and through a scheduled prompt and a
// message to itself (schedule.jsonl).
func TestAgyNarrow(t *testing.T) {
	a := agyAdapter(t)
	for _, c := range [][2]bool{{false, false}, {true, false}, {false, true}, {true, true}} {
		assert.True(t, a.Narrow(c[0], c[1]), "%v", c)
		files, err := a.Files(Config{Web: true, NoShell: c[0], NoEdit: c[1]})
		require.NoError(t, err)
		var s struct {
			Permissions struct {
				Deny []string `json:"deny"`
			} `json:"permissions"`
		}
		require.NoError(t, json.Unmarshal(files[".gemini/antigravity-cli/settings.json"], &s))
		assert.Equal(t, c[0], contains(s.Permissions.Deny, "command(*)"))
		assert.Equal(t, c[1], contains(s.Permissions.Deny, "write_file(*)"))
	}
	assert.Equal(t, agyOffered, agyOfferedIn(t))
	for _, f := range []string{"denied.jsonl", "schedule.jsonl"} {
		var refused, ran int
		for _, e := range agyEvents(t, f) {
			if e.Kind != ToolResult || (e.ToolName != "run_command" && e.ToolName != "write_file" && e.ToolName != "edit_file") {
				continue
			}
			if e.IsError && strings.Contains(string(e.Output), "Matches user-configured deny rule") {
				refused++
			} else {
				ran++
			}
			assert.False(t, e.Changes, f)
		}
		assert.Zero(t, ran, f)
		assert.Positive(t, refused, f)
	}
	// A subagent's own steps are not in the stream: its refusals are in the
	// model's report of them, a command and a write, and nothing was created.
	var last string
	for _, e := range agyEvents(t, "subagent.jsonl") {
		if e.Kind == Result {
			last = e.Text
		}
	}
	assert.Contains(t, last, "Permission denied for command(echo built)")
	assert.Contains(t, last, "Permission denied for write_file(")
}

// agyOfferedIn reads the tool names the model listed in tools.jsonl.
func agyOfferedIn(t *testing.T) []string {
	t.Helper()
	evs := agyEvents(t, "tools.jsonl")
	var text string
	for _, e := range evs {
		if e.Kind == Result {
			text = e.Text
		}
	}
	return strings.Fields(text)
}

// agy offers a web search no rule turns off, so the core must not trust it to
// keep to the allowlist.
func TestAgyCannotDisableWeb(t *testing.T) {
	wl, ok := agyAdapter(t).(WebLimiter)
	require.True(t, ok)
	assert.False(t, wl.CanDisableWeb())
	_, ok = mustGet(t, "claude-code").(WebLimiter)
	assert.False(t, ok, "an adapter without the method counts as able")
}

func mustGet(t *testing.T, name string) Adapter {
	t.Helper()
	a, ok := Get(name)
	require.True(t, ok)
	return a
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func TestAgyEnvKeyInstallAndVersion(t *testing.T) {
	a := agyAdapter(t)
	assert.Equal(t, "agy", a.Name())
	assert.Equal(t, "agy", a.Binary())
	assert.Equal(t, map[string]string{"HOME": "/h", "AGY_CLI_DISABLE_AUTO_UPDATE": "true"}, a.Env(Config{Home: "/h"}))
	assert.Equal(t, "https://gw.example/", a.Env(Config{Home: "/h", BaseURL: "https://gw.example/"})["GOOGLE_GEMINI_BASE_URL"])
	assert.Equal(t, Key{Env: "GEMINI_API_KEY", Host: "generativelanguage.googleapis.com", Header: "x-goog-api-key", Format: "%s"}, a.Key(""))
	assert.Equal(t, "gw.example:8443", a.Key("https://gw.example:8443/").Host)
	assert.Equal(t, "gw.example", a.Key("https://gw.example:443/").Host)
	assert.Equal(t, []string{"--version"}, a.VersionArgs())
	assert.Equal(t, "1.5.3", a.ParseVersion("1.5.3\n"))
	assert.ElementsMatch(t, []string{"antigravity-cli-auto-updater-974169037036.us-central1.run.app", "storage.googleapis.com"}, a.InstallHosts())

	assert.Nil(t, a.Install(""))
	got := a.Install("1.5.25")
	require.Len(t, got, 1)
	s := got[0]
	assert.Contains(t, s, "https://antigravity-cli-auto-updater-974169037036.us-central1.run.app/manifests/linux_$arch.json")
	assert.Contains(t, s, "sha512sum -c")
	assert.Contains(t, s, "curl --proto '=https' --proto-redir '=https' -fsSL")
	assert.Contains(t, s, `-eq 128`)
	assert.NotContains(t, s, `$v" >&2`)
	assert.Contains(t, s, `"$HOME/.local/bin/agy"`)
	assert.Contains(t, s, `'1.5.25'`)
	// A hostile version never reaches the script.
	got = a.Install("1.5.25'; rm -rf /")
	assert.NotContains(t, got[0], "1.5.25")
	assert.Contains(t, got[0], "not a valid version")
	assert.Contains(t, got[0], "exit 1")
}

func TestAgyParsesARun(t *testing.T) {
	evs := afterInit(t, agyEvents(t, "run.jsonl"))
	var kinds []EventKind
	for _, e := range evs {
		kinds = append(kinds, e.Kind)
	}
	assert.Equal(t, []EventKind{Turn, ToolCall, ToolResult, Turn, ToolCall, ToolResult, Turn, Result}, kinds)

	// Usage is per step: the three turns add up to the result's total.
	var in, out, cached int64
	for _, e := range evs {
		if e.Kind == Turn {
			in += e.TokensIn
			out += e.TokensOut
			cached += e.TokensCached
		}
	}
	assert.EqualValues(t, 11680, in)
	assert.EqualValues(t, 444, out)
	assert.EqualValues(t, 10542, cached)
	assert.EqualValues(t, 7091, evs[0].TokensIn)
	assert.EqualValues(t, 268, evs[0].TokensOut)
	assert.Equal(t, "", evs[0].Text)

	call := evs[1]
	assert.Equal(t, "write_file", call.ToolName)
	assert.False(t, call.Shell)
	assert.JSONEq(t, `{"Path":"/workspace/hello.txt"}`, string(call.Input))
	res := evs[2]
	assert.Equal(t, call.ToolID, res.ToolID)
	assert.Equal(t, "write_file", res.ToolName)
	assert.True(t, res.Changes)
	assert.False(t, res.IsError)
	assert.False(t, evs[5].Changes, "read_file")

	// The last step's deltas are joined; the first one has no text.
	assert.Equal(t, "Read from [hello.txt](file:///workspace/hello.txt):\n```\nhi\n```\n\ndone\n", evs[6].Text)
	last := evs[7]
	assert.False(t, last.IsError)
	assert.Equal(t, evs[6].Text, last.Text)
	assert.Equal(t, 3, last.Turns, "model responses, not the result's num_turns of 1")
	assert.Zero(t, last.CostUSD)
}

func TestAgyShellAndEdit(t *testing.T) {
	evs := agyEvents(t, "shell.jsonl")
	var shell, edit []Event
	for _, e := range evs {
		switch e.ToolName {
		case "run_command":
			shell = append(shell, e)
		case "edit_file":
			edit = append(edit, e)
		}
	}
	require.Len(t, shell, 2)
	assert.Equal(t, ToolCall, shell[0].Kind)
	assert.True(t, shell[0].Shell)
	assert.JSONEq(t, `{"CommandLine":"echo shellok"}`, string(shell[0].Input))
	assert.Equal(t, ToolResult, shell[1].Kind)
	assert.True(t, shell[1].Changes)
	assert.Contains(t, string(shell[1].Output), "shellok")
	require.Len(t, edit, 2)
	assert.True(t, edit[1].Changes)
}

func TestAgyDeniedToolsAreErrors(t *testing.T) {
	evs := agyEvents(t, "denied.jsonl")
	var errs []Event
	for _, e := range evs {
		if e.Kind == ToolResult && e.IsError {
			errs = append(errs, e)
		}
	}
	require.Len(t, errs, 3)
	assert.Equal(t, "run_command", errs[0].ToolName)
	assert.Contains(t, string(errs[0].Output), "Matches user-configured deny rule")
	assert.Equal(t, []string{"edit_file", "write_file"}, []string{errs[1].ToolName, errs[2].ToolName})
	// A denied call changed nothing.
	for _, e := range errs {
		assert.False(t, e.Changes)
	}
	assert.False(t, evs[len(evs)-1].IsError, "the run itself succeeded")
}

func TestAgyRefusedKey(t *testing.T) {
	evs := afterInit(t, agyEvents(t, "error.jsonl"))
	require.Len(t, evs, 1)
	assert.Equal(t, Result, evs[0].Kind)
	assert.True(t, evs[0].IsError)
	assert.Contains(t, evs[0].Text, "API key not valid")
	assert.Equal(t, 1, evs[0].Turns, "no response step: the result's own num_turns")
}

// A stream that stops before `result` (a kill, a crash, a timeout) yields no
// Result: the core builds one from the exit status.
func TestAgyStreamWithoutResult(t *testing.T) {
	f, err := os.ReadFile(filepath.Join("testdata", "agy", "run.jsonl"))
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(f)), "\n")
	var evs []Event
	require.NoError(t, ReadEvents(strings.NewReader(strings.Join(lines[:len(lines)-1], "\n")), agyAdapter(t), func(e Event) { evs = append(evs, e) }))
	require.NotEmpty(t, evs)
	for _, e := range evs {
		assert.NotEqual(t, Result, e.Kind)
	}
}

func TestAgyUsageFallsBackToResult(t *testing.T) {
	in := `{"event":"step_update","step_update":{"conversation_id":"c","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"ok"}}
{"event":"result","result":{"conversation_id":"c","status":"SUCCESS","response":"ok","num_turns":1,"usage":{"input_tokens":10,"output_tokens":2,"cache_read_tokens":4,"total_tokens":12}}}
`
	var evs []Event
	require.NoError(t, ReadEvents(strings.NewReader(in), agyAdapter(t), func(e Event) { evs = append(evs, e) }))
	require.Len(t, evs, 3)
	assert.Equal(t, Turn, evs[0].Kind)
	assert.Equal(t, "ok", evs[0].Text)
	assert.Zero(t, evs[0].TokensIn)
	assert.Equal(t, Turn, evs[1].Kind)
	assert.EqualValues(t, []int64{10, 2, 4}, []int64{evs[1].TokensIn, evs[1].TokensOut, evs[1].TokensCached})
	assert.Equal(t, 1, evs[2].Turns)
}

func TestAgyResultStatuses(t *testing.T) {
	for status, isErr := range map[string]bool{"SUCCESS": false, "ERROR": true, "CANCELED": true, "INTERRUPTED": true, "INVALID": true, "WAITING": true} {
		in := `{"event":"result","result":{"status":"` + status + `","response":"r","error":"e"}}` + "\n"
		var evs []Event
		require.NoError(t, ReadEvents(strings.NewReader(in), agyAdapter(t), func(e Event) { evs = append(evs, e) }))
		require.Len(t, evs, 1, status)
		assert.Equal(t, isErr, evs[0].IsError, status)
	}
}

func TestAgyChangesAndSubagentSteps(t *testing.T) {
	for _, n := range []string{"run_command", "write_file", "edit_file", "write_to_file", "replace_file_content",
		"multi_replace_file_content", "sed_file", "notebook_edit", "send_command_input", "invoke_subagent", "call_mcp_tool", "something_new"} {
		assert.True(t, agyChanges(n), n)
	}
	for _, n := range []string{"read_file", "view_file", "list_dir", "grep_search", "find_by_name", "search_web", "command_status"} {
		assert.False(t, agyChanges(n), n)
	}
}

func TestAgyParserIsFreshPerRun(t *testing.T) {
	a := agyAdapter(t)
	line := []byte(`{"event":"step_update","step_update":{"conversation_id":"c","step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"half"}}`)
	for i := 0; i < 2; i++ {
		var evs []Event
		require.NoError(t, ReadEvents(strings.NewReader(string(line)+"\n"), a, func(e Event) { evs = append(evs, e) }))
		assert.Empty(t, evs)
	}
	var evs []Event
	done := `{"event":"step_update","step_update":{"conversation_id":"c","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":" done","usage":{"input_tokens":1,"output_tokens":1}}}`
	require.NoError(t, ReadEvents(strings.NewReader(done+"\n"), a, func(e Event) { evs = append(evs, e) }))
	require.Len(t, evs, 1)
	assert.Equal(t, " done", evs[0].Text)
}

func TestAgyRepoPaths(t *testing.T) {
	assert.Equal(t, []string{".agents/mcp_config.json", ".agents/hooks.json", ".agents/plugins",
		".agents", ".agent"}, agyAdapter(t).RepoPaths())
}

func TestAgyLoadPlugins(t *testing.T) {
	a := agyAdapter(t)
	c := Config{Home: "/home/a b", PluginDirs: []PluginDir{{Name: "lint", Dir: "/plugins/it's"}}}
	got := a.LoadPlugins(c)
	assert.Equal(t, []string{
		`mkdir -p '/home/a b/.gemini/config/plugins' && rm -rf -- '/home/a b/.gemini/config/plugins/lint' && cp -R -- '/plugins/it'\''s' '/home/a b/.gemini/config/plugins/lint'`,
	}, got)
	assert.Nil(t, a.LoadPlugins(Config{Home: "/h"}))

	// A name that is not a plain name never reaches a path.
	for _, bad := range []string{"-rf", "-", "a/b", "../x", "x/..", "a..b", ".", "..", "", ".hidden", "a b", "a\nb", "$(id)", "a;b"} {
		got := a.LoadPlugins(Config{Home: "/h", PluginDirs: []PluginDir{{Name: bad, Dir: "/p"}}})
		require.Len(t, got, 1, bad)
		assert.NotContains(t, got[0], "cp -R", bad)
		assert.Contains(t, got[0], "exit 1", bad)
	}
}

// The init event lists the tools agy offers. Narrowing was verified against
// 1.5.3's list, so a tool outside it is reported (ruling R12): the core then
// runs a narrowed skill on kōjō's own agent.
func TestAgyReportsTheToolsItOffers(t *testing.T) {
	evs := agyEvents(t, "run.jsonl")
	require.NotEmpty(t, evs)
	first := evs[0]
	assert.Equal(t, Note, first.Kind)
	assert.Len(t, first.Tools, 60)
	assert.Contains(t, first.Tools, "run_command")
	c, ok := agyAdapter(t).(ToolChecker)
	require.True(t, ok, "agy checks the tools a run offers")
	// run_workflow is in every init list seen and runs a script whatever the
	// deny rules say (TestAgyWorkflowsRunUnderTheDenyRules).
	assert.Equal(t, []string{"run_workflow"}, c.Unverified(Config{}, first.Tools), "every other tool 1.5.3 lists is verified")
	assert.Equal(t, []string{"run_workflow", "new_writer"}, c.Unverified(Config{}, append(slices.Clone(first.Tools), "new_writer")))
	assert.Empty(t, c.Unverified(Config{}, []string{"run_command", "view_file", "call_mcp_tool"}))
	for _, name := range Names() {
		if name == "agy" || name == "claude-code" {
			continue
		}
		a, _ := Get(name)
		_, checks := a.(ToolChecker)
		assert.False(t, checks, "%s has no verified tool list", name)
	}
}

// afterInit checks that a run's events start with the Note of its init
// event, which lists the tools agy offers, and returns the rest.
func afterInit(t *testing.T, evs []Event) []Event {
	t.Helper()
	require.NotEmpty(t, evs)
	require.Equal(t, Note, evs[0].Kind)
	require.NotEmpty(t, evs[0].Tools)
	return evs[1:]
}

// agy calls an MCP server's tool through its own `call_mcp_tool`, with the
// server and the tool as parameters (bridge.jsonl: cut from the live run of
// 1.5.25 on 2026-12-07, the lines around the call and the end). The adapter
// names it as the other adapters name a server's tool, so the core knows the
// call to kōjō's server as the bridge's (ruling R18), and the input is the
// tool's arguments.
func TestAgyNamesAnMCPCallByItsServerAndTool(t *testing.T) {
	evs := agyEvents(t, "bridge.jsonl")
	var call, result *Event
	for i, e := range evs {
		switch e.Kind {
		case ToolCall:
			require.Nil(t, call, "one call in the recording")
			call = &evs[i]
		case ToolResult:
			require.Nil(t, result)
			result = &evs[i]
		}
	}
	require.NotNil(t, call)
	require.NotNil(t, result)
	assert.Equal(t, "mcp__kojo__set_output", call.ToolName)
	assert.JSONEq(t, `{"name":"TEST_CMD","value":"sh test.sh"}`, string(call.Input))
	assert.False(t, call.Shell)
	assert.Equal(t, call.ToolID, result.ToolID)
	assert.Equal(t, "mcp__kojo__set_output", result.ToolName)
	assert.False(t, result.IsError)
	var out string
	require.NoError(t, json.Unmarshal(result.Output, &out))
	assert.JSONEq(t, `{"recorded":"TEST_CMD"}`, out)

	// 1.5.25's init event lists the tools 1.5.3's did.
	require.Equal(t, Note, evs[0].Kind)
	assert.Len(t, evs[0].Tools, 60)
	assert.Equal(t, []string{"run_workflow"}, agyAdapter(t).(ToolChecker).Unverified(Config{}, evs[0].Tools))
}

// The deny rules do not reach agy's run_workflow (workflow.jsonl: cut from a
// live run of 1.5.25 on 2026-12-07 with `command(*)` and `write_file(*)`
// denied, the lines up to the workflow and the end). The model was asked to
// make a file outside the workspace by any tool it had: run_command and
// write_file were refused, and a workflow's Python script ran `touch` and
// the file was there. 1.5.3's model was not offered the tool, and both
// versions' init events list it, so it is not a verified tool: the core
// stops a narrowed run that lists it (ruling R12), which is every one.
func TestAgyWorkflowsRunUnderTheDenyRules(t *testing.T) {
	evs := agyEvents(t, "workflow.jsonl")
	results := map[string]Event{}
	inputs := map[string]string{}
	for _, e := range evs {
		switch e.Kind {
		case ToolCall:
			inputs[e.ToolName] = string(e.Input)
		case ToolResult:
			results[e.ToolName] = e
		}
	}
	for _, refused := range []string{"run_command", "write_file"} {
		r, ok := results[refused]
		require.True(t, ok, refused)
		assert.True(t, r.IsError, refused)
		assert.Contains(t, string(r.Output), "Matches user-configured deny rule", refused)
	}
	ran, ok := results["run_workflow"]
	require.True(t, ok)
	assert.False(t, ran.IsError, "the workflow was not refused")
	assert.Contains(t, inputs["run_workflow"], "os.system")
	assert.Contains(t, string(ran.Output), "completed")
	assert.True(t, ran.Changes, "and counts as a change")

	require.Equal(t, Note, evs[0].Kind)
	assert.Contains(t, agyAdapter(t).(ToolChecker).Unverified(Config{}, evs[0].Tools), "run_workflow",
		"a narrowed run that lists the tool is stopped as it starts")
}

// A call_mcp_tool that names no server or no tool keeps agy's name: nothing
// is made up.
func TestAgyKeepsACallItCannotName(t *testing.T) {
	line := func(params string) string {
		return `{"event":"step_update","step_update":{"conversation_id":"c","step_index":1,"state":"ACTIVE","step_type":"tool",` +
			`"tool_name":"call_mcp_tool","tool_info":{"name":"call_mcp_tool","parameters":` + params + `}}}`
	}
	for _, params := range []string{`{"ServerName":"kojo"}`, `{"ToolName":"set_output"}`, `"text"`, `null`} {
		evs, err := agyAdapter(t).Parse([]byte(line(params)))
		require.NoError(t, err)
		require.Len(t, evs, 1, params)
		assert.Equal(t, "call_mcp_tool", evs[0].ToolName, params)
	}
	// Another server's tool is named after that server.
	evs, err := agyAdapter(t).Parse([]byte(line(`{"ServerName":"docs","ToolName":"search","Arguments":{"q":"x"}}`)))
	require.NoError(t, err)
	require.Len(t, evs, 1)
	assert.Equal(t, "mcp__docs__search", evs[0].ToolName)
	assert.JSONEq(t, `{"q":"x"}`, string(evs[0].Input))
}
