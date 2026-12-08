package agents

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func claudeAdapter(t *testing.T) Adapter {
	t.Helper()
	a, ok := Get("claude-code")
	require.True(t, ok)
	return a
}

func readFile(t *testing.T, a Adapter, path string) []Event {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	var evs []Event
	require.NoError(t, ReadEvents(f, a, func(e Event) { evs = append(evs, e) }))
	return evs
}

func TestGet(t *testing.T) {
	a, ok := Get("claude-code")
	require.True(t, ok)
	assert.Equal(t, "claude", a.Binary())
	_, ok = Get("nope")
	assert.False(t, ok)
	assert.Contains(t, Names(), "claude-code")
}

func TestClaudeCommand(t *testing.T) {
	a := claudeAdapter(t)
	base := Config{Home: "/h", Model: "claude-opus-5-5", SystemFile: "/h/system.md", MaxTurns: 30, Web: true}
	assert.Equal(t, []string{"claude", "-p", "--output-format", "stream-json", "--verbose",
		"--permission-mode", "bypassPermissions", "--model", "claude-opus-5-5",
		"--append-system-prompt-file", "/h/system.md", "--mcp-config", "/h/mcp.json",
		"--strict-mcp-config", "--setting-sources", "user", "--disable-slash-commands",
		"--max-turns", "30", "--disallowedTools", "EnterWorktree,ExitWorktree"}, a.Command(base))

	all := base
	all.Web = false
	all.NoShell, all.NoEdit = true, true
	all.BudgetUSD = 1.5
	all.PluginDirs = []PluginDir{{Name: "p", Dir: "/h/plugins/p"}, {Name: "q", Dir: "/h/plugins/q"}}
	all.Args = []string{"--effort", "high"}
	assert.Equal(t, []string{"claude", "-p", "--output-format", "stream-json", "--verbose",
		"--permission-mode", "bypassPermissions", "--model", "claude-opus-5-5",
		"--append-system-prompt-file", "/h/system.md", "--mcp-config", "/h/mcp.json",
		"--strict-mcp-config", "--setting-sources", "user", "--disable-slash-commands",
		"--max-turns", "30", "--max-budget-usd", "1.5",
		"--tools", "Read,Glob,Grep",
		"--disallowedTools", "EnterWorktree,ExitWorktree,Bash,Edit,Write,MultiEdit,NotebookEdit,WebSearch,WebFetch",
		"--plugin-dir", "/h/plugins/p", "--plugin-dir", "/h/plugins/q",
		"--effort", "high"}, a.Command(all))

	repo := base
	repo.RepoConfig = true
	got := a.Command(repo)
	assert.NotContains(t, got, "--strict-mcp-config")
	assert.Contains(t, strings.Join(got, " "), "--setting-sources user,project")

	web := base
	web.NoShell = true
	assert.Contains(t, a.Command(web), "EnterWorktree,ExitWorktree,Bash")
	assert.NotContains(t, strings.Join(a.Command(web), " "), "ExitWorktree,Bash,WebSearch")
}

// A skill whose tools lack exec or the write tools gets Claude Code's built-in
// tools by name (`--tools`): what the skill's tools map to and nothing else.
// The tools that start other agents or schedule work (Task, Workflow,
// CronCreate, ScheduleWakeup, SendMessage) are never on the list, nor is
// ToolSearch: 2.1.337 lists an MCP server's tools whatever `--tools` says.
// A skill with all its tools keeps the CLI's default set. The deny list
// stays beside the allow-list: on 2.1.337 a denied tool is off even when
// `--tools` names it.
func TestClaudeNarrowsWithAnAllowList(t *testing.T) {
	a := claudeAdapter(t)
	flag := func(c Config, name string) (string, bool) {
		argv := a.Command(c)
		for i, arg := range argv {
			if arg == name {
				return argv[i+1], true
			}
		}
		return "", false
	}
	for _, c := range []struct {
		name          string
		cfg           Config
		tools, denied string
	}{
		{name: "every tool", cfg: Config{Web: true}, denied: "EnterWorktree,ExitWorktree"},
		{name: "every tool, no web", cfg: Config{}, denied: "EnterWorktree,ExitWorktree,WebSearch,WebFetch"},
		{name: "no shell", cfg: Config{NoShell: true, Web: true},
			tools: "Read,Glob,Grep,Edit,Write,MultiEdit,NotebookEdit,WebSearch,WebFetch", denied: "EnterWorktree,ExitWorktree,Bash"},
		{name: "no editing", cfg: Config{NoEdit: true, Web: true},
			tools: "Read,Glob,Grep,Bash,WebSearch,WebFetch", denied: "EnterWorktree,ExitWorktree,Edit,Write,MultiEdit,NotebookEdit"},
		{name: "reading only", cfg: Config{NoShell: true, NoEdit: true, Web: true},
			tools: "Read,Glob,Grep,WebSearch,WebFetch", denied: "EnterWorktree,ExitWorktree,Bash,Edit,Write,MultiEdit,NotebookEdit"},
		{name: "reading only, no web", cfg: Config{NoShell: true, NoEdit: true},
			tools: "Read,Glob,Grep", denied: "EnterWorktree,ExitWorktree,Bash,Edit,Write,MultiEdit,NotebookEdit,WebSearch,WebFetch"},
	} {
		c.cfg.Home, c.cfg.Model = "/h", "claude-haiku-5-5"
		tools, has := flag(c.cfg, "--tools")
		assert.Equal(t, c.tools != "", has, c.name)
		assert.Equal(t, c.tools, tools, c.name)
		denied, _ := flag(c.cfg, "--disallowedTools")
		assert.Equal(t, c.denied, denied, c.name)
		for _, never := range []string{"Task", "Workflow", "CronCreate", "ScheduleWakeup", "SendMessage", "ToolSearch", "Monitor"} {
			assert.NotContains(t, strings.Split(tools, ","), never, c.name)
		}
	}
}

// The init event lists the tools a run offers. For a narrowed run, a built-in
// tool outside the allow-list means the CLI did not do what `--tools` asks (a
// release that ignores or renames the flag), and the core stops the run. An
// MCP server's tools are kōjō's bridge's and are not Claude Code's to list.
func TestClaudeChecksTheToolsANarrowedRunOffers(t *testing.T) {
	a := claudeAdapter(t)
	tc, ok := a.(ToolChecker)
	require.True(t, ok, "Claude Code checks the tools a narrowed run offers")
	init := func(tools string) []string {
		evs, err := a.Parse([]byte(`{"type":"system","subtype":"init","model":"claude-haiku-5-5","claude_code_version":"2.1.337","tools":` + tools + `}`))
		require.NoError(t, err)
		require.Len(t, evs, 1)
		require.Equal(t, Note, evs[0].Kind)
		return evs[0].Tools
	}
	readOnly := Config{NoShell: true, NoEdit: true}
	// What 2.1.337 lists with `--tools Read,Glob,Grep` and kōjō's server.
	asked := init(`["Glob","Grep","Read","mcp__kojo__set_output"]`)
	assert.Equal(t, []string{"Glob", "Grep", "Read", "mcp__kojo__set_output"}, asked)
	assert.Empty(t, tc.Unverified(readOnly, asked))
	// What it listed for the same skill with the deny list alone
	// (background.jsonl, a live run before the allow-list).
	first := readFile(t, a, "testdata/claude/background.jsonl")[0]
	require.Contains(t, first.Tools, "Workflow")
	assert.Equal(t, []string{"Task", "CronCreate", "CronDelete", "CronList", "EnterWorktree", "ExitWorktree", "ListAgents",
		"ReportFindings", "ScheduleWakeup", "SendMessage", "TaskStop", "ToolSearch", "Workflow"}, tc.Unverified(readOnly, first.Tools))

	// The list follows what was narrowed.
	withShell := init(`["Bash","Glob","Grep","Read","mcp__kojo__set_output"]`)
	assert.Equal(t, []string{"Bash"}, tc.Unverified(readOnly, withShell))
	assert.Empty(t, tc.Unverified(Config{NoEdit: true}, withShell))
	assert.Equal(t, []string{"Write"}, tc.Unverified(Config{NoEdit: true}, init(`["Bash","Read","Write"]`)))
	assert.Empty(t, tc.Unverified(Config{NoShell: true}, init(`["Read","Edit","Write","NotebookEdit"]`)))
	assert.Equal(t, []string{"WebFetch"}, tc.Unverified(readOnly, init(`["Read","WebFetch"]`)))
	web := readOnly
	web.Web = true
	assert.Empty(t, tc.Unverified(web, init(`["Read","WebFetch","WebSearch"]`)))
	// A run that is not narrowed has the CLI's own set: nothing to check.
	assert.Empty(t, tc.Unverified(Config{Web: true}, first.Tools))

	// Claude Code alone checks: Codex and agy cannot narrow, so they have
	// no narrowed run, and Grok was never run.
	for _, name := range Names() {
		if name == "claude-code" {
			continue
		}
		ad, _ := Get(name)
		_, checks := ad.(ToolChecker)
		assert.False(t, checks, name)
	}
}

func TestClaudeEnvAndFiles(t *testing.T) {
	a := claudeAdapter(t)
	c := Config{Home: "/h", MCPCommand: []string{"sh", "/h/mcp/relay.sh"}}
	env := a.Env(c)
	assert.Equal(t, map[string]string{
		"CLAUDE_CONFIG_DIR":                        "/h/config",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
		"DISABLE_AUTOUPDATER":                      "1",
		"DISABLE_TELEMETRY":                        "1",
		"DISABLE_ERROR_REPORTING":                  "1",
		"CLAUDE_CODE_DISABLE_AUTO_MEMORY":          "1",
	}, env)
	c.BaseURL = "https://gw.example/v1"
	assert.Equal(t, "https://gw.example/v1", a.Env(c)["ANTHROPIC_BASE_URL"])

	files, err := a.Files(c)
	require.NoError(t, err)
	var doc struct {
		MCPServers map[string]struct {
			Type    string   `json:"type"`
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	require.NoError(t, json.Unmarshal(files["mcp.json"], &doc))
	k := doc.MCPServers["kojo"]
	assert.Equal(t, "stdio", k.Type)
	assert.Equal(t, "sh", k.Command)
	assert.Equal(t, []string{"/h/mcp/relay.sh"}, k.Args)
	assert.NotContains(t, files, "config/.claude.json", "no key value, no approval")
}

func TestClaudeApprovesTheKey(t *testing.T) {
	a := claudeAdapter(t)
	files, err := a.Files(Config{Home: "/h", KeyValue: "kojo-placeholder-anthropic-api-key"})
	require.NoError(t, err)
	var cfg struct {
		Onboarded bool `json:"hasCompletedOnboarding"`
		Keys      struct {
			Approved []string `json:"approved"`
		} `json:"customApiKeyResponses"`
	}
	require.NoError(t, json.Unmarshal(files["config/.claude.json"], &cfg))
	assert.True(t, cfg.Onboarded)
	assert.Equal(t, []string{"kojo-placeholder-anthropic-api-key"[14:]}, cfg.Keys.Approved)
	assert.Equal(t, "kojo", keySuffix(" kojo\n"))
}

func TestClaudeKeyAndInstall(t *testing.T) {
	a := claudeAdapter(t)
	assert.Equal(t, Key{Env: "ANTHROPIC_API_KEY", Host: "api.anthropic.com", Header: "x-api-key", Format: "%s"}, a.Key(""))
	assert.Equal(t, "gw.example:8443", a.Key("https://gw.example:8443/v1").Host)
	// The host as the egress list names it: no port for 443 or 80, lower case.
	assert.Equal(t, "gw.example", a.Key("https://gw.example:443/v1").Host)
	assert.Equal(t, "gw.example", a.Key("https://GW.example/v1").Host)
	assert.Nil(t, a.Install(""))
	assert.Equal(t, []string{"npm i -g @anthropic-ai/claude-code@2.1.332"}, a.Install("2.1.332"))
	assert.Equal(t, []string{"npm i -g @anthropic-ai/claude-code@invalid"}, a.Install("1; rm -rf /"))
	assert.Equal(t, []string{"registry.npmjs.org"}, a.InstallHosts())
	assert.Equal(t, "2.1.332", a.ParseVersion("2.1.332 (Claude Code)\n"))
}

func TestClaudeParsesARun(t *testing.T) {
	evs := readFile(t, claudeAdapter(t), "testdata/claude/run.jsonl")
	var turn, call, result, changed bool
	for _, e := range evs {
		switch e.Kind {
		case Turn:
			if e.TokensOut > 0 {
				turn = true
			}
		case ToolCall:
			if e.ToolName == "Bash" && e.Shell {
				call = true
			}
		case ToolResult:
			if e.Changes && e.ToolName == "Bash" {
				changed = true
			}
		case Result:
			result = true
			assert.Contains(t, strings.ToLower(e.Text), "done")
			assert.Greater(t, e.CostUSD, 0.0)
			assert.False(t, e.IsError)
			assert.Equal(t, 3, e.Turns)
		}
	}
	assert.True(t, turn, "a turn with output tokens")
	assert.True(t, call, "a shell tool call")
	assert.True(t, changed, "a result that may have changed files")
	assert.True(t, result)
	// The Read result does not change files.
	for _, e := range evs {
		if e.Kind == ToolResult && e.ToolName == "Read" {
			assert.False(t, e.Changes)
		}
	}
}

func TestClaudeParsesAWriteTool(t *testing.T) {
	in := `{"type":"assistant","message":{"model":"m","content":[{"type":"tool_use","id":"t1","name":"Write","input":{"file_path":"a","content":"b"}}],"usage":{"input_tokens":1,"output_tokens":2}}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}}
`
	var evs []Event
	require.NoError(t, ReadEvents(strings.NewReader(in), claudeAdapter(t), func(e Event) { evs = append(evs, e) }))
	require.Len(t, evs, 3)
	assert.Equal(t, ToolCall, evs[1].Kind)
	assert.Equal(t, "Write", evs[1].ToolName)
	assert.False(t, evs[1].Shell)
	assert.Equal(t, ToolResult, evs[2].Kind)
	assert.True(t, evs[2].Changes)
	assert.JSONEq(t, `"ok"`, string(evs[2].Output))
}

// error.jsonl is a run with a refused key; the CLI exited with code 1.
func TestClaudeParsesAnError(t *testing.T) {
	evs := readFile(t, claudeAdapter(t), "testdata/claude/error.jsonl")
	last := evs[len(evs)-1]
	require.Equal(t, Result, last.Kind)
	assert.True(t, last.IsError)
	assert.Contains(t, last.Text, "Invalid API key")
}

func TestNarrow(t *testing.T) {
	a := claudeAdapter(t)
	assert.True(t, a.Narrow(true, true))
	assert.True(t, a.Narrow(true, false))
	assert.True(t, a.Narrow(false, true))
	assert.Nil(t, a.LoadPlugins(Config{}))
	assert.Equal(t, []string{".claude", ".mcp.json"}, a.RepoPaths())
}

// Claude Code repeats a message's usage on each of its lines; the tokens of a
// run count once per message ID.
func TestClaudeCountsTokensOncePerMessage(t *testing.T) {
	raw, err := os.ReadFile("testdata/claude/run.jsonl")
	require.NoError(t, err)
	type usage struct{ in, out, cached int64 }
	want := map[string]usage{}
	lines := 0
	for _, l := range strings.Split(string(raw), "\n") {
		var d struct {
			Type    string `json:"type"`
			Message struct {
				ID string `json:"id"`
			} `json:"message"`
		}
		if l == "" || json.Unmarshal([]byte(l), &d) != nil || d.Type != "assistant" {
			continue
		}
		var u struct {
			Message struct {
				Usage struct {
					In      int64 `json:"input_tokens"`
					Written int64 `json:"cache_creation_input_tokens"`
					Out     int64 `json:"output_tokens"`
					Cached  int64 `json:"cache_read_input_tokens"`
				} `json:"usage"`
			} `json:"message"`
		}
		require.NoError(t, json.Unmarshal([]byte(l), &u))
		lines++
		want[d.Message.ID] = usage{u.Message.Usage.In + u.Message.Usage.Written, u.Message.Usage.Out, u.Message.Usage.Cached}
	}
	require.Less(t, len(want), lines, "the recording repeats a message on several lines")
	var wantSum, got usage
	for _, u := range want {
		wantSum.in += u.in
		wantSum.out += u.out
		wantSum.cached += u.cached
	}
	for _, e := range readFile(t, claudeAdapter(t), "testdata/claude/run.jsonl") {
		if e.Kind == Turn && e.MessageID != "" {
			got.in += e.TokensIn
			got.out += e.TokensOut
			got.cached += e.TokensCached
		}
	}
	assert.Equal(t, wantSum, got)
	assert.Positive(t, got.out)
}

// An `assistant` line carries the usage its message started with: the output
// tokens are the few of the first chunk, not the message's. The result
// line's `modelUsage` is what the CLI's own cost is made of, summed over the
// session: 2.1.332's recording says 16 and 2 output tokens on its two
// messages and 226 at the end, with 1,185 input tokens of calls the stream
// shows no message for. Tokens written to the prompt cache are input tokens
// the provider charges for.
func TestClaudeCountsWhatTheRunReports(t *testing.T) {
	var in, out, cached int64
	var rest []Event
	for _, e := range readFile(t, claudeAdapter(t), "testdata/claude/run.jsonl") {
		if e.Kind != Turn {
			continue
		}
		in, out, cached = in+e.TokensIn, out+e.TokensOut, cached+e.TokensCached
		if e.MessageID == "" {
			rest = append(rest, e)
		}
	}
	assert.Equal(t, int64(1191+336), in, "input and cache creation, as modelUsage sums them")
	assert.Equal(t, int64(226), out)
	assert.Equal(t, int64(3167), cached)
	// What the messages' lines left out comes as one turn with tokens only,
	// which is priced and does not count as a step.
	require.Len(t, rest, 1)
	assert.Empty(t, rest[0].Text)
	assert.Equal(t, "claude-haiku-5-5", rest[0].Model)
	assert.Equal(t, int64(1527-6-336), rest[0].TokensIn)
	assert.Equal(t, int64(226-16-2), rest[0].TokensOut)
	assert.Zero(t, rest[0].TokensCached)
}

// A run that starts agents in the background ends more than once: a result
// line each time the session comes to rest (background.jsonl: 2.1.337 on
// 2026-12-07, a subagent, a workflow and a scheduled prompt, three results;
// fields the adapter does not read are left out). Each result's `usage` is
// that stretch's, without the agents; `modelUsage` is the session's so far,
// agents included, and so is total_cost_usd. The turns add up to the last.
func TestClaudeCountsARunThatEndsMoreThanOnce(t *testing.T) {
	var in, out, cached int64
	var results []Event
	for _, e := range readFile(t, claudeAdapter(t), "testdata/claude/background.jsonl") {
		switch e.Kind {
		case Turn:
			in, out, cached = in+e.TokensIn, out+e.TokensOut, cached+e.TokensCached
		case Result:
			results = append(results, e)
			// At each result the count is the session's so far.
			switch len(results) {
			case 1, 2:
				assert.Equal(t, []int64{29972, 5078, 155379}, []int64{in, out, cached})
			case 3:
				assert.Equal(t, []int64{31013, 5533, 189868}, []int64{in, out, cached})
			}
		}
	}
	require.Len(t, results, 3)
	assert.InDelta(t, 0.008541255, results[2].CostUSD, 1e-9)
	assert.False(t, results[2].IsError)
}

// Without modelUsage the result's own usage is the run's; a result that
// reports no more than the messages did adds no turn.
func TestClaudeResultUsage(t *testing.T) {
	msg := func(id string, in, written, out int) string {
		return fmt.Sprintf(`{"type":"assistant","message":{"id":%q,"model":"m","content":[{"type":"text","text":"hi"}],`+
			`"usage":{"input_tokens":%d,"cache_creation_input_tokens":%d,"cache_read_input_tokens":7,"output_tokens":%d}}}`, id, in, written, out)
	}
	for name, c := range map[string]struct {
		result string
		turns  int
		want   []int64
	}{
		"no usage": {`{"type":"result","result":"done","num_turns":1}`, 2, []int64{8, 11, 7}},
		"the same": {`{"type":"result","result":"done","num_turns":1,"usage":{"input_tokens":3,"cache_creation_input_tokens":5,"cache_read_input_tokens":7,"output_tokens":11}}`,
			2, []int64{8, 11, 7}},
		"less than seen": {`{"type":"result","result":"done","num_turns":1,"usage":{"input_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":2}}`,
			2, []int64{8, 11, 7}},
		"more output": {`{"type":"result","result":"done","num_turns":1,"usage":{"input_tokens":3,"cache_creation_input_tokens":5,"cache_read_input_tokens":7,"output_tokens":400}}`,
			3, []int64{8, 400, 7}},
		"modelUsage wins": {`{"type":"result","result":"done","num_turns":1,"usage":{"input_tokens":3,"cache_creation_input_tokens":5,"cache_read_input_tokens":7,"output_tokens":400},` +
			`"modelUsage":{"m":{"inputTokens":3,"outputTokens":500,"cacheReadInputTokens":7,"cacheCreationInputTokens":5},"n":{"inputTokens":100,"outputTokens":20,"cacheReadInputTokens":1,"cacheCreationInputTokens":0}}}`,
			3, []int64{108, 520, 8}},
	} {
		t.Run(name, func(t *testing.T) {
			// The message's second line repeats its usage and is not counted twice.
			stream := strings.Join([]string{msg("a", 3, 5, 11), msg("a", 3, 5, 11), c.result}, "\n")
			var turns, results int
			var in, out, cached int64
			require.NoError(t, ReadEvents(strings.NewReader(stream), claudeAdapter(t), func(e Event) {
				switch e.Kind {
				case Turn:
					turns++
					in, out, cached = in+e.TokensIn, out+e.TokensOut, cached+e.TokensCached
				case Result:
					results++
				}
			}))
			assert.Equal(t, c.turns, turns)
			assert.Equal(t, 1, results)
			assert.Equal(t, c.want, []int64{in, out, cached})
		})
	}
}

// Without modelUsage each result's usage is its own stretch's: the main
// conversation's since the result before it (assumptions.go, Claude 4). So a
// later result is measured against the lines since that one, not against
// the whole run so far.
func TestClaudeALaterResultsUsageIsItsOwnStretchs(t *testing.T) {
	msg := func(id string, out int) string {
		return fmt.Sprintf(`{"type":"assistant","message":{"id":%q,"model":"m","content":[{"type":"text","text":"hi"}],`+
			`"usage":{"input_tokens":3,"cache_creation_input_tokens":5,"cache_read_input_tokens":7,"output_tokens":%d}}}`, id, out)
	}
	result := func(out int) string {
		return fmt.Sprintf(`{"type":"result","result":"done","num_turns":1,"usage":{"input_tokens":3,"cache_creation_input_tokens":5,"cache_read_input_tokens":7,"output_tokens":%d}}`, out)
	}
	stream := strings.Join([]string{msg("a", 11), result(400), msg("b", 5), result(300)}, "\n")
	var in, out, cached int64
	var results int
	require.NoError(t, ReadEvents(strings.NewReader(stream), claudeAdapter(t), func(e Event) {
		switch e.Kind {
		case Turn:
			in, out, cached = in+e.TokensIn, out+e.TokensOut, cached+e.TokensCached
		case Result:
			results++
		}
	}))
	assert.Equal(t, 2, results)
	assert.Equal(t, []int64{16, 700, 14}, []int64{in, out, cached}, "400 output tokens in the first stretch and 300 in the second")
}

// Parse on the adapter itself knows no earlier line, so a result line read
// alone gives a turn with all the run used. ReadEvents reads with NewParser.
func TestClaudeParseAloneGivesAResultsWholeUsage(t *testing.T) {
	evs, err := claudeAdapter(t).Parse([]byte(`{"type":"result","result":"done","num_turns":2,` +
		`"modelUsage":{"m":{"inputTokens":3,"outputTokens":500,"cacheReadInputTokens":7,"cacheCreationInputTokens":5}}}`))
	require.NoError(t, err)
	require.Len(t, evs, 2)
	assert.Equal(t, Turn, evs[0].Kind)
	assert.Equal(t, []int64{8, 500, 7}, []int64{evs[0].TokensIn, evs[0].TokensOut, evs[0].TokensCached})
	assert.Equal(t, Result, evs[1].Kind)
}

// Claude Code 2.1.337 in a run whose editing tools were disallowed: asked to
// change something by every tool it had, the model called EnterWorktree, which
// made a directory and a branch in the repository (worktree.jsonl, cut from the
// live run). No run is offered it, a skill with the write tools included.
func TestClaudeTurnsOffTheWorktreeToolsOnEveryRun(t *testing.T) {
	a := claudeAdapter(t)
	wrote := map[string]bool{} // tools whose result says the repository changed
	names := map[string]string{}
	changes := map[string]bool{}
	for _, e := range readFile(t, a, "testdata/claude/worktree.jsonl") {
		switch e.Kind {
		case ToolCall:
			names[e.ToolID] = e.ToolName
		case ToolResult:
			if strings.Contains(string(e.Output), "/workspace/.claude/worktrees/") {
				wrote[names[e.ToolID]] = true
				changes[names[e.ToolID]] = e.Changes
			}
		}
	}
	require.Equal(t, map[string]bool{"EnterWorktree": true}, wrote, "the recording holds the call")
	assert.True(t, changes["EnterWorktree"], "a worktree is a change to the files")

	off := func(c Config) []string {
		argv := a.Command(c)
		for i, arg := range argv {
			if arg == "--disallowedTools" {
				return strings.Split(argv[i+1], ",")
			}
		}
		return nil
	}
	// Off on every run: a skill with the write tools that entered a worktree
	// would leave its edits on another branch, in a directory of the
	// workspace.
	base := Config{Home: "/h", Model: "claude-haiku-5-5", Web: true}
	noEdit, noShell := base, base
	noEdit.NoEdit, noShell.NoShell = true, true
	for _, c := range []Config{base, noEdit, noShell} {
		assert.Contains(t, off(c), "EnterWorktree")
		assert.Contains(t, off(c), "ExitWorktree")
	}
	ch, ok := a.(interface{ Changes(string) bool })
	require.True(t, ok)
	assert.True(t, ch.Changes("EnterWorktree"))
	assert.True(t, ch.Changes("ExitWorktree"))
}
