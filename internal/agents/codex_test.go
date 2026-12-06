package agents

import (
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func codexAdapter(t *testing.T) Adapter {
	t.Helper()
	a, ok := Get("codex")
	require.True(t, ok)
	return a
}

func TestCodexCommand(t *testing.T) {
	a := codexAdapter(t)
	c := Config{Home: "/h", Model: "gpt-6.2-astra", System: "Be brief.\nUse \"quotes\" and a \\ too."}
	assert.Equal(t, []string{"codex", "exec", "--json", "--dangerously-bypass-approvals-and-sandbox",
		"--skip-git-repo-check", "-m", "gpt-6.2-astra",
		"-c", `developer_instructions="Be brief.\nUse \"quotes\" and a \\ too."`,
		"-c", "analytics.enabled=false", "-c", "check_for_update_on_startup=false",
		"-c", `web_search="disabled"`, "-"}, a.Command(c))

	c.Web = true
	c.BaseURL = "https://gw.example/v1"
	c.Args = []string{"-c", "model_reasoning_effort=\"high\""}
	got := a.Command(c)
	assert.Contains(t, got, `openai_base_url="https://gw.example/v1"`)
	assert.NotContains(t, got, `web_search="disabled"`)
	assert.Equal(t, []string{"-c", `model_reasoning_effort="high"`, "-"}, got[len(got)-3:])

	// The system text is one argv element, whatever it holds.
	hostile := "x'; rm -rf / #\n$(id) `id`"
	got = a.Command(Config{System: hostile})
	var found int
	for _, g := range got {
		if strings.HasPrefix(g, "developer_instructions=") {
			found++
			var v struct {
				D string `toml:"developer_instructions"`
			}
			_, err := toml.Decode(g, &v)
			require.NoError(t, err)
			assert.Equal(t, hostile, v.D)
		}
	}
	assert.Equal(t, 1, found)
}

func TestCodexEnvFilesAndKey(t *testing.T) {
	a := codexAdapter(t)
	assert.Equal(t, map[string]string{"CODEX_HOME": "/h/config"}, a.Env(Config{Home: "/h"}))
	assert.Equal(t, Key{Env: "CODEX_API_KEY", Host: "api.openai.com", Header: "Authorization", Format: "Bearer %s"}, a.Key(""))
	assert.Equal(t, "gw.example:8443", a.Key("https://gw.example:8443/v1").Host)
	assert.Equal(t, "gw.example", a.Key("https://gw.example:443/v1").Host)
	assert.Equal(t, "gw.example", a.Key("https://GW.example/v1").Host)
	assert.Nil(t, a.Install(""))
	assert.Equal(t, []string{"npm i -g @openai/codex@0.174.0"}, a.Install("0.174.0"))
	assert.Equal(t, []string{"registry.npmjs.org"}, a.InstallHosts())
	assert.Equal(t, "0.174.0", a.ParseVersion("codex-cli 0.174.0\n"))
	assert.Equal(t, []string{"--version"}, a.VersionArgs())
}

func TestCodexConfigTOML(t *testing.T) {
	a := codexAdapter(t)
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
	require.True(t, ok, "names kojo")
	assert.Equal(t, "sh", k.Command)
	assert.Equal(t, []string{"/h/mcp/relay.sh", `a "b"`}, k.Args)

	_, err = a.Files(Config{System: strings.Repeat("x", MaxSystem+1)})
	assert.ErrorContains(t, err, "system text")
	_, err = a.Files(Config{System: strings.Repeat("x", MaxSystem)})
	assert.NoError(t, err)
}

func TestCodexParsesARun(t *testing.T) {
	evs := readFile(t, codexAdapter(t), "testdata/codex/run.jsonl")
	var call, result bool
	var in, out, cached int64
	for _, e := range evs {
		switch e.Kind {
		case Turn:
			in, out, cached = in+e.TokensIn, out+e.TokensOut, cached+e.TokensCached
		case ToolCall:
			assert.Equal(t, "shell", e.ToolName)
			assert.True(t, e.Shell)
			assert.Contains(t, string(e.Input), "hello.txt")
			call = true
		case ToolResult:
			assert.True(t, e.Changes)
			assert.False(t, e.IsError)
			assert.JSONEq(t, `"hi"`, string(e.Output))
		case Result:
			result = true
			assert.Equal(t, "done", e.Text)
			assert.False(t, e.IsError)
		}
	}
	assert.True(t, call)
	assert.True(t, result)
	// 31707 input tokens, of which 15795 were cached.
	assert.Equal(t, int64(31707-15795), in)
	assert.Equal(t, int64(15795), cached)
	assert.Equal(t, int64(59), out)
	assert.Equal(t, Result, evs[len(evs)-1].Kind)
}

func TestCodexParsesPatchAndMCP(t *testing.T) {
	evs := readFile(t, codexAdapter(t), "testdata/codex/patch.jsonl")
	var patch, shell int
	for _, e := range evs {
		if e.Kind == ToolResult && e.ToolName == "apply_patch" {
			patch++
			assert.True(t, e.Changes)
		}
		if e.Kind == ToolCall && e.Shell {
			shell++
		}
	}
	assert.Equal(t, 1, patch)
	assert.Equal(t, 2, shell)

	evs = readFile(t, codexAdapter(t), "testdata/codex/mcp.jsonl")
	var seen bool
	for _, e := range evs {
		if e.Kind == ToolResult {
			seen = true
			assert.Equal(t, "mcp__kojo__kojo_note", e.ToolName)
			assert.False(t, e.Changes)
			assert.False(t, e.IsError)
			assert.Contains(t, string(e.Output), "pineapple")
		}
	}
	assert.True(t, seen)
}

func TestCodexFailedCommand(t *testing.T) {
	in := `{"type":"item.completed","item":{"id":"i","type":"command_execution","command":"false","aggregated_output":"","exit_code":1,"status":"failed"}}` + "\n"
	var evs []Event
	require.NoError(t, ReadEvents(strings.NewReader(in), codexAdapter(t), func(e Event) { evs = append(evs, e) }))
	require.Len(t, evs, 2)
	assert.True(t, evs[1].IsError)
}

// error.jsonl is a run with a refused key: retries as `error` lines, then turn.failed.
func TestCodexParsesAnError(t *testing.T) {
	evs := readFile(t, codexAdapter(t), "testdata/codex/error.jsonl")
	var results int
	for _, e := range evs {
		if e.Kind == Result {
			results++
		}
	}
	assert.Equal(t, 1, results, "retries are notes, not results")
	last := evs[len(evs)-1]
	require.Equal(t, Result, last.Kind)
	assert.True(t, last.IsError)
	assert.Contains(t, last.Text, "401")
	assert.Contains(t, last.Text, "invalid_api_key")
}

func TestCodexCannotNarrow(t *testing.T) {
	a := codexAdapter(t)
	assert.True(t, a.Narrow(false, false))
	assert.False(t, a.Narrow(true, false))
	assert.False(t, a.Narrow(false, true))
	assert.False(t, a.Narrow(true, true))
}

func TestCodexPlugins(t *testing.T) {
	a := codexAdapter(t)
	assert.Nil(t, a.LoadPlugins(Config{}))
	assert.Equal(t, []string{
		"codex plugin marketplace add '/h/plugins/p'", "codex plugin add 'p'",
		"codex plugin marketplace add '/h/it'\\''s'", "codex plugin add 'q'",
	}, a.LoadPlugins(Config{PluginDirs: []PluginDir{{"p", "/h/plugins/p"}, {"q", "/h/it's"}}}))
	assert.Equal(t, []string{".codex"}, a.RepoPaths())
}

// Codex reports one usage line for the run, summed over its model calls
// (patch.jsonl has five): a cut-off run reports no tokens.
func TestCodexUsageIsOncePerRun(t *testing.T) {
	var turns int
	for _, e := range readFile(t, codexAdapter(t), "testdata/codex/patch.jsonl") {
		if e.Kind == Turn && e.TokensOut > 0 {
			turns++
			assert.Equal(t, int64(115), e.TokensOut)
		}
	}
	assert.Equal(t, 1, turns)
}
