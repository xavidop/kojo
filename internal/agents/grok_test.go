package agents

// The Grok stream in testdata/grok is composed from the documented
// streaming-json events, not recorded: Grok is not installed where this was
// written and no xAI key was available (see assumptions.go).

import (
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func grokAdapter(t *testing.T) Adapter {
	t.Helper()
	a, ok := Get("grok")
	require.True(t, ok)
	return a
}

func TestGrokCommand(t *testing.T) {
	a := grokAdapter(t)
	c := Config{Home: "/h", Model: "grok-4.6", PromptFile: "/h/prompt.md", System: "Be brief.\n'quoted' $(id)", MaxTurns: 20}
	assert.Equal(t, []string{"grok", "--prompt-file", "/h/prompt.md", "--output-format", "streaming-json",
		"--yolo", "-m", "grok-4.6", "--no-auto-update", "--rules", "Be brief.\n'quoted' $(id)",
		"--max-turns", "20", "--disable-web-search"}, a.Command(c))

	c.Web = true
	c.RepoConfig = true
	c.NoShell, c.NoEdit = true, true
	c.PluginDirs = []PluginDir{{Name: "p", Dir: "/h/plugins/p"}, {Name: "-x", Dir: "-evil"}}
	c.Args = []string{"--effort", "high"}
	got := a.Command(c)
	assert.Contains(t, got, "--trust")
	assert.NotContains(t, got, "--disable-web-search")
	assert.Contains(t, got, "--plugin-dir=/h/plugins/p")
	assert.Contains(t, got, "--plugin-dir=-evil", "a directory beginning with - stays in the value of its flag")
	assert.Equal(t, []string{"--deny", "Bash", "--deny", "Edit", "--deny", "Write",
		"--disallowed-tools", "run_terminal_cmd,run_terminal_command,search_replace,write_file", "--no-subagents"},
		got[indexOf(got, "--deny"):indexOf(got, "--no-subagents")+1])
	assert.Equal(t, []string{"--effort", "high"}, got[len(got)-2:])

	// The system text is one argv element, whatever it holds.
	hostile := "x'; rm -rf / #\n$(id) `id`"
	got = a.Command(Config{System: hostile})
	i := indexOf(got, "--rules")
	require.GreaterOrEqual(t, i, 0)
	assert.Equal(t, hostile, got[i+1])
	assert.NotContains(t, a.Command(Config{}), "--rules")
}

func indexOf(s []string, v string) int {
	for i := range s {
		if s[i] == v {
			return i
		}
	}
	return -1
}

func TestGrokNarrow(t *testing.T) {
	a := grokAdapter(t)
	assert.True(t, a.Narrow(true, true))
	deny := func(c Config) []string {
		got := a.Command(c)
		i := indexOf(got, "--deny")
		if i < 0 {
			return nil
		}
		return got[i:]
	}
	shell := []string{"--deny", "Bash", "--disallowed-tools", "run_terminal_cmd,run_terminal_command", "--no-subagents"}
	edit := []string{"--deny", "Edit", "--deny", "Write", "--disallowed-tools", "search_replace,write_file", "--no-subagents"}
	both := []string{"--deny", "Bash", "--deny", "Edit", "--deny", "Write",
		"--disallowed-tools", "run_terminal_cmd,run_terminal_command,search_replace,write_file", "--no-subagents"}
	web := append([]string{}, "--disable-web-search")
	assert.Equal(t, append(append([]string{}, shell...), web...), deny(Config{NoShell: true}))
	assert.Equal(t, append(append([]string{}, edit...), web...), deny(Config{NoEdit: true}))
	assert.Equal(t, append(append([]string{}, both...), web...), deny(Config{NoShell: true, NoEdit: true}))
	assert.Nil(t, deny(Config{}))
	assert.NotContains(t, a.Command(Config{}), "--no-subagents")
	// The denials hold with the web and the repository's config on.
	assert.Equal(t, append(append([]string{}, both...), "--trust"), deny(Config{NoShell: true, NoEdit: true, Web: true, RepoConfig: true}))
}

func TestGrokEnv(t *testing.T) {
	a := grokAdapter(t)
	env := a.Env(Config{Home: "/h"})
	assert.Equal(t, "/h/config", env["GROK_HOME"])
	for _, k := range []string{"GROK_TELEMETRY_ENABLED", "GROK_TELEMETRY_TRACE_UPLOAD", "GROK_TELEMETRY_MIXPANEL_ENABLED",
		"GROK_FEEDBACK_ENABLED", "GROK_MANAGED_MCPS_ENABLED"} {
		assert.Equal(t, "0", env[k], k)
	}
	assert.Equal(t, "1", env["GROK_DISABLE_AUTOUPDATER"])
	for _, v := range []string{"CLAUDE", "CURSOR"} {
		for _, k := range []string{"AGENTS", "RULES", "SKILLS", "MCPS", "HOOKS"} {
			assert.Equal(t, "0", env["GROK_"+v+"_"+k+"_ENABLED"])
		}
	}
	assert.NotContains(t, env, "GROK_XAI_API_BASE_URL")
	assert.Equal(t, "https://gw.example/v1", a.Env(Config{Home: "/h", BaseURL: "https://gw.example/v1"})["GROK_XAI_API_BASE_URL"])

	env = a.Env(Config{Home: "/h", RepoConfig: true})
	assert.NotContains(t, env, "GROK_CLAUDE_RULES_ENABLED")
	assert.NotContains(t, env, "GROK_CURSOR_MCPS_ENABLED")
	assert.Equal(t, "0", env["GROK_TELEMETRY_ENABLED"])
}

func TestGrokKeyInstallAndVersion(t *testing.T) {
	a := grokAdapter(t)
	assert.Equal(t, Key{Env: "XAI_API_KEY", Host: "api.x.ai", Header: "Authorization", Format: "Bearer %s"}, a.Key(""))
	// The host is the egress entry: no port for 443 and 80.
	assert.Equal(t, "gw.example", a.Key("https://gw.example:443/v1").Host)
	assert.Equal(t, "gw.example", a.Key("https://GW.example/v1").Host)
	assert.Equal(t, "gw.example:8443", a.Key("https://gw.example:8443/v1").Host)
	assert.Nil(t, a.Install(""))
	assert.Equal(t, []string{"curl -fsSL https://x.ai/cli/install.sh | bash -s 0.1.42"}, a.Install("0.1.42"))
	assert.Equal(t, []string{"x.ai", "storage.googleapis.com"}, a.InstallHosts())
	assert.Equal(t, []string{"--version"}, a.VersionArgs())
	assert.Equal(t, "0.1.42", a.ParseVersion("grok 0.1.42\n"))
	assert.Nil(t, a.LoadPlugins(Config{PluginDirs: []PluginDir{{Name: "p", Dir: "/d"}}}))
}

func TestGrokFiles(t *testing.T) {
	a := grokAdapter(t)
	files, err := a.Files(Config{Home: "/h", MCPCommand: []string{"sh", "/h/mcp/relay.sh", `a "b"`}})
	require.NoError(t, err)
	var doc struct {
		Servers map[string]struct {
			Command string   `toml:"command"`
			Args    []string `toml:"args"`
		} `toml:"mcp_servers"`
	}
	_, err = toml.Decode(string(files["config/config.toml"]), &doc)
	require.NoError(t, err)
	k, ok := doc.Servers["kojo"]
	require.True(t, ok)
	assert.Equal(t, "sh", k.Command)
	assert.Equal(t, []string{"/h/mcp/relay.sh", `a "b"`}, k.Args)

	// The limit is on the argv element as it will be passed (raw bytes).
	_, err = a.Files(Config{System: strings.Repeat("x", MaxSystem)})
	assert.NoError(t, err)
	_, err = a.Files(Config{System: strings.Repeat("x", MaxSystem+1)})
	assert.ErrorContains(t, err, "system text")
	_, err = a.Files(Config{System: strings.Repeat("é", MaxSystem/2+1)}) // 2 bytes each
	assert.ErrorContains(t, err, "system text")
	_, err = a.Files(Config{System: "a\x00b"})
	assert.ErrorContains(t, err, "NUL")
}

func TestGrokRepoPaths(t *testing.T) {
	assert.Equal(t, []string{".grok", ".mcp.json", ".cursor/mcp.json"}, grokAdapter(t).RepoPaths())
}

func TestGrokParsesARun(t *testing.T) {
	evs := readFile(t, grokAdapter(t), "testdata/grok/run.jsonl")
	var in, out, cached int64
	var turns []Event
	var calls, results []Event
	for _, e := range evs {
		switch e.Kind {
		case Turn:
			in, out, cached = in+e.TokensIn, out+e.TokensOut, cached+e.TokensCached
			turns = append(turns, e)
		case ToolCall:
			calls = append(calls, e)
		case ToolResult:
			results = append(results, e)
		}
	}
	require.Len(t, turns, 2)
	assert.Equal(t, "resp_1", turns[0].MessageID)
	assert.Equal(t, "I will write hello.txt and read it back.", turns[0].Text)
	assert.Equal(t, "done", turns[1].Text)
	// uncached input plus cache creation; cache reads apart. The end line's own
	// usage (912 / 50) repeats the sum and is not added again.
	assert.Equal(t, int64(812+20+100), in)
	assert.Equal(t, int64(50), out)
	assert.Equal(t, int64(1300), cached)

	require.Len(t, calls, 2)
	assert.Equal(t, "run_terminal_cmd", calls[0].ToolName)
	assert.True(t, calls[0].Shell)
	assert.Contains(t, string(calls[0].Input), "hello.txt")
	assert.False(t, calls[1].Shell)

	require.Len(t, results, 2, "the in-progress update is not a result")
	assert.Equal(t, "call_1", results[0].ToolID)
	assert.True(t, results[0].Changes)
	assert.False(t, results[0].IsError)
	assert.Contains(t, string(results[0].Output), `"stdout":"hi"`)
	assert.True(t, results[1].IsError)
	assert.False(t, results[1].Changes)

	last := evs[len(evs)-1]
	require.Equal(t, Result, last.Kind)
	assert.Equal(t, "done", last.Text)
	assert.False(t, last.IsError)
	assert.Equal(t, 2, last.Turns)
	assert.InDelta(t, 0.0042, last.CostUSD, 1e-9)
}

func TestGrokUsageFallsBackToEnd(t *testing.T) {
	in := `{"type":"text","data":"ok"}` + "\n" +
		`{"type":"end","stopReason":"end_turn","usage":{"input_tokens":10,"output_tokens":2,"cache_read_input_tokens":5},"num_turns":1}` + "\n"
	var evs []Event
	require.NoError(t, ReadEvents(strings.NewReader(in), grokAdapter(t), func(e Event) { evs = append(evs, e) }))
	require.Len(t, evs, 2)
	assert.Equal(t, Turn, evs[0].Kind)
	assert.Equal(t, int64(10), evs[0].TokensIn)
	assert.Equal(t, int64(5), evs[0].TokensCached)
	assert.Equal(t, "ok", evs[1].Text)
	assert.Zero(t, evs[1].CostUSD)
}

func TestGrokErrorsAndStates(t *testing.T) {
	a := grokAdapter(t)
	var evs []Event
	in := `{"type":"error","message":"401: invalid key"}` + "\n"
	require.NoError(t, ReadEvents(strings.NewReader(in), a, func(e Event) { evs = append(evs, e) }))
	require.Len(t, evs, 1)
	assert.Equal(t, Result, evs[0].Kind)
	assert.True(t, evs[0].IsError)
	assert.Equal(t, "401: invalid key", evs[0].Text)

	evs = nil
	in = `{"type":"end","stopReason":"refusal","num_turns":1}` + "\n"
	require.NoError(t, ReadEvents(strings.NewReader(in), a, func(e Event) { evs = append(evs, e) }))
	require.Len(t, evs, 1)
	assert.True(t, evs[0].IsError)

	// A tool call that arrives already finished, and an unknown event type.
	evs = nil
	in = `{"type":"tool_call","toolCallId":"c","kind":"edit","status":"completed","toolName":"search_replace","rawInput":{},"rawOutput":{"ok":true}}` + "\n" +
		`{"type":"auto_compact_started"}` + "\n"
	require.NoError(t, ReadEvents(strings.NewReader(in), a, func(e Event) { evs = append(evs, e) }))
	require.Len(t, evs, 2)
	assert.Equal(t, ToolCall, evs[0].Kind)
	assert.Equal(t, ToolResult, evs[1].Kind)
	assert.True(t, evs[1].Changes)

	// ... and a final update after it is not a second result.
	evs = nil
	in = `{"type":"tool_call","toolCallId":"c","kind":"edit","status":"completed","toolName":"search_replace","rawInput":{}}` + "\n" +
		`{"type":"tool_call_update","toolCallId":"c","status":"completed","rawOutput":{"ok":true}}` + "\n"
	require.NoError(t, ReadEvents(strings.NewReader(in), a, func(e Event) { evs = append(evs, e) }))
	require.Len(t, evs, 2)
	assert.Equal(t, ToolResult, evs[1].Kind)

	// A run with no end or error line has no Result; the core builds one.
	evs = nil
	require.NoError(t, ReadEvents(strings.NewReader(`{"type":"text","data":"x"}`+"\n"), a, func(e Event) { evs = append(evs, e) }))
	assert.Empty(t, evs)
}

func TestGrokChanges(t *testing.T) {
	c := grokAdapter(t).(Changer)
	for _, n := range []string{"run_terminal_cmd", "run_terminal_command", "search_replace", "write_file", "spawn_subagent", "use_tool", "something_new"} {
		assert.True(t, c.Changes(n), n)
	}
	for _, n := range []string{"read_file", "grep", "list_dir", "web_search", "web_fetch", "todo_write", "memory_search", "search_tool"} {
		assert.False(t, c.Changes(n), n)
	}
}

func TestGrokParserIsFreshPerRun(t *testing.T) {
	a := grokAdapter(t)
	// Text left over from a run with no usage line must not reach the next run.
	for i := 0; i < 2; i++ {
		var evs []Event
		in := `{"type":"text","data":"leftover"}` + "\n"
		if i == 1 {
			in = `{"type":"end","stopReason":"end_turn"}` + "\n"
		}
		require.NoError(t, ReadEvents(strings.NewReader(in), a, func(e Event) { evs = append(evs, e) }))
		if i == 1 {
			require.Len(t, evs, 1)
			assert.Empty(t, evs[0].Text)
		}
	}
}

// A call without a toolName is named with a fixed word. Its `title` is free
// text the model wrote, and a step's name is what a report shows of a CLI's
// own tool.
func TestGrokNamesACallWithoutAToolNameWithAFixedWord(t *testing.T) {
	in := `{"type":"tool_call","toolCallId":"t1","title":"Read the SECRET notes of the run","kind":"read","status":"pending"}` + "\n" +
		`{"type":"tool_call_update","toolCallId":"t1","status":"completed","rawOutput":"ok"}` + "\n" +
		`{"type":"tool_call","toolCallId":"t2","toolName":"read_file","title":"Read lib/mean.sh","status":"completed","rawOutput":"ok"}` + "\n"
	a, ok := Get("grok")
	require.True(t, ok)
	var evs []Event
	require.NoError(t, ReadEvents(strings.NewReader(in), a, func(e Event) { evs = append(evs, e) }))
	require.Len(t, evs, 4)
	assert.Equal(t, ToolCall, evs[0].Kind)
	assert.Equal(t, UnnamedTool, evs[0].ToolName)
	assert.Equal(t, UnnamedTool, evs[1].ToolName)
	assert.True(t, evs[1].Changes, "a tool not known to only read")
	assert.Equal(t, "read_file", evs[2].ToolName, "a named call keeps its name")
	assert.Equal(t, "read_file", evs[3].ToolName)
	for _, e := range evs {
		assert.NotContains(t, e.ToolName, "SECRET")
	}
}
