package agents

import (
	"encoding/json"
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
		"--max-turns", "30"}, a.Command(base))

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
		"--disallowedTools", "Bash,Edit,Write,MultiEdit,NotebookEdit,WebSearch,WebFetch",
		"--plugin-dir", "/h/plugins/p", "--plugin-dir", "/h/plugins/q",
		"--effort", "high"}, a.Command(all))

	repo := base
	repo.RepoConfig = true
	got := a.Command(repo)
	assert.NotContains(t, got, "--strict-mcp-config")
	assert.Contains(t, strings.Join(got, " "), "--setting-sources user,project")

	web := base
	web.NoShell = true
	assert.Contains(t, a.Command(web), "Bash")
	assert.NotContains(t, a.Command(web), "WebSearch,WebFetch")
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
					In     int64 `json:"input_tokens"`
					Out    int64 `json:"output_tokens"`
					Cached int64 `json:"cache_read_input_tokens"`
				} `json:"usage"`
			} `json:"message"`
		}
		require.NoError(t, json.Unmarshal([]byte(l), &u))
		lines++
		want[d.Message.ID] = usage{u.Message.Usage.In, u.Message.Usage.Out, u.Message.Usage.Cached}
	}
	require.Less(t, len(want), lines, "the recording repeats a message on several lines")
	var wantSum, got usage
	for _, u := range want {
		wantSum.in += u.in
		wantSum.out += u.out
		wantSum.cached += u.cached
	}
	for _, e := range readFile(t, claudeAdapter(t), "testdata/claude/run.jsonl") {
		if e.Kind == Turn {
			got.in += e.TokensIn
			got.out += e.TokensOut
			got.cached += e.TokensCached
		}
	}
	assert.Equal(t, wantSum, got)
	assert.Positive(t, got.out)
}
