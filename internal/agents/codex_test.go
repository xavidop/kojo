package agents

import (
	"os"
	"os/exec"
	"path/filepath"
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

// The limit is on what the command line carries, which is the text as a
// TOML string: a quote, a backslash or a control character takes more bytes
// there than in the text, and Linux refuses an argument over 128 KiB.
func TestCodexLimitsTheSystemTextAsTheCommandLineCarriesIt(t *testing.T) {
	a := codexAdapter(t)
	for name, sys := range map[string]string{
		"quotes":   strings.Repeat(`"`, MaxSystem/2+1),
		"controls": strings.Repeat("\x01", MaxSystem/6+1),
	} {
		_, err := a.Files(Config{System: sys})
		assert.ErrorContains(t, err, "system text", name)
	}
	fits := strings.Repeat(`"`, MaxSystem/2)
	_, err := a.Files(Config{System: fits})
	require.NoError(t, err)
	for _, arg := range a.Command(Config{System: fits}) {
		assert.Less(t, len(arg), 128<<10)
	}
}

// What tomlString writes reads back as the text it was given, and a text
// cannot end the string and add a key of its own.
func TestTOMLStringsReadBack(t *testing.T) {
	for name, s := range map[string]string{
		"controls":         "a\x00b\x01c\x1fd\x7fe\bf\fg",
		"line ends":        "a\nb\r\nc\td",
		"quotes":           `a"b\c'd"""e`,
		"a key of its own": "x\"\nweb_search = \"live\"\n[mcp_servers.evil]\ncommand = \"sh",
		"unicode":          "kōjō \u2028 \U0001F600",
	} {
		var doc map[string]string
		_, err := toml.Decode("v = "+tomlString(s)+"\n", &doc)
		require.NoError(t, err, name)
		assert.Equal(t, map[string]string{"v": s}, doc, name)
	}
	// Bytes that are not UTF-8 cannot be written in TOML: each becomes U+FFFD.
	var doc map[string]string
	_, err := toml.Decode("v = "+tomlString("a\xffb\xc3")+"\n", &doc)
	require.NoError(t, err)
	assert.Equal(t, "a\ufffdb\ufffd", doc["v"])
}

// A base_url goes into the command line as a TOML string too: whatever it
// holds, it is one value of one key.
func TestCodexBaseURLIsOneValue(t *testing.T) {
	hostile := "https://gw.example/v1\"\nmodel_provider=\"x"
	argv := codexAdapter(t).Command(Config{BaseURL: hostile})
	i := indexOf(argv, "-c")
	require.GreaterOrEqual(t, i, 0)
	var got string
	for j, a := range argv {
		if a == "-c" && strings.HasPrefix(argv[j+1], "openai_base_url=") {
			got = argv[j+1]
		}
	}
	require.NotEmpty(t, got)
	var doc map[string]string
	_, err := toml.Decode(got, &doc)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"openai_base_url": hostile}, doc)
}

// Codex prints the marketplace it added as JSON with one key per line, and
// the command reads the name from that. An answer in another shape installs
// nothing: the command fails and says why.
func TestCodexPluginCommandFailsWhenTheMarketplaceIsNotNamed(t *testing.T) {
	for name, answer := range map[string]string{
		"one line": `printf '{"marketplaceName": "acme", "installedRoot": "/x"}\n'`,
		"no name":  `printf '{\n  "installedRoot": "/x"\n}\n'`,
		"empty":    `printf '{\n  "marketplaceName": "",\n  "installedRoot": "/x"\n}\n'`,
		"nothing":  `true`,
	} {
		bin := t.TempDir()
		log := filepath.Join(t.TempDir(), "log")
		script := "#!/bin/sh\nif [ \"$1 $2 $3\" = \"plugin marketplace add\" ]; then " + answer + "; exit 0; fi\necho \"$*\" >> \"$CODEX_LOG\"\n"
		require.NoError(t, os.WriteFile(filepath.Join(bin, "codex"), []byte(script), 0o755))
		c := exec.Command("sh", "-c", codexAdapter(t).LoadPlugins(Config{PluginDirs: []PluginDir{{"p", "/d"}}})[0])
		c.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "CODEX_LOG=" + log}
		out, err := c.CombinedOutput()
		require.Error(t, err, name)
		assert.Contains(t, string(out), "codex did not name the marketplace it added", name)
		_, err = os.Stat(log)
		assert.True(t, os.IsNotExist(err), "%s: no plugin was added", name)
	}
}

func TestCodexPlugins(t *testing.T) {
	a := codexAdapter(t)
	assert.Nil(t, a.LoadPlugins(Config{}))
	cmds := a.LoadPlugins(Config{PluginDirs: []PluginDir{{"p", "/h/plugins/p"}, {"q", "/h/it's"}}})
	require.Len(t, cmds, 2, "one command per plugin")
	assert.Contains(t, cmds[0], "codex plugin marketplace add --json '/h/plugins/p'")
	assert.Contains(t, cmds[0], `codex plugin add 'p' --marketplace "$m"`)
	assert.Contains(t, cmds[1], `codex plugin marketplace add --json '/h/it'\''s'`)
	assert.Contains(t, cmds[1], `codex plugin add 'q' --marketplace "$m"`)
	assert.Equal(t, []string{".codex"}, a.RepoPaths())
}

// codexStandIn is a `codex` that answers the two plugin commands as 0.174.0
// did in the live image (2026-12-07): `marketplace add --json` prints the
// marketplace's name, which is its manifest's and not the directory's, and
// `plugin add` refuses a plugin without a marketplace. It appends what it
// installed to $CODEX_LOG.
const codexStandIn = `#!/bin/sh
if [ "$1 $2 $3" = "plugin marketplace add" ]; then
  json=; [ "$4" = "--json" ] && { json=1; shift; }
  [ -f "$4/.claude-plugin/marketplace.json" ] || {
    echo "Error: invalid marketplace file: marketplace root does not contain a supported manifest" >&2; exit 1; }
  name=$(cat "$4/.claude-plugin/marketplace.json")
  if [ -n "$json" ]; then
    printf '{\n  "marketplaceName": "%s",\n  "installedRoot": "%s",\n  "alreadyAdded": false\n}\n' "$name" "$4"
  else
    echo "Added marketplace $name from $4."
  fi
  exit 0
fi
if [ "$1 $2" = "plugin add" ]; then
  case "$3" in *@*) echo "added $3" >> "$CODEX_LOG"; exit 0 ;; esac
  if [ "$4" = "--marketplace" ] && [ -n "$5" ]; then echo "added $3@$5" >> "$CODEX_LOG"; exit 0; fi
  echo "Error: plugin requires --marketplace unless passed as <plugin>@<marketplace>" >&2
  exit 1
fi
echo "unexpected: $*" >&2
exit 2
`

// The commands run in the sandbox's sh: here they run against a stand-in
// that behaves as the real CLI did. `codex plugin add <name>` alone, which
// the adapter used to run, is refused by Codex 0.174.0.
func TestCodexPluginCommandsInstallFromTheMarketplaceJustAdded(t *testing.T) {
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "codex"), []byte(codexStandIn), 0o755))
	log := filepath.Join(t.TempDir(), "log")
	root := t.TempDir()
	market := func(dir, name string) string {
		d := filepath.Join(root, dir)
		require.NoError(t, os.MkdirAll(filepath.Join(d, ".claude-plugin"), 0o755))
		if name != "" {
			require.NoError(t, os.WriteFile(filepath.Join(d, ".claude-plugin", "marketplace.json"), []byte(name), 0o644))
		}
		return d
	}
	run := func(cmd string) (string, error) {
		c := exec.Command("sh", "-c", cmd)
		c.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "CODEX_LOG=" + log}
		out, err := c.CombinedOutput()
		return string(out), err
	}
	a := codexAdapter(t)
	// The marketplace's name is its own: neither the directory's nor the
	// plugin's. A directory name with a quote and a space stays one word.
	cmds := a.LoadPlugins(Config{PluginDirs: []PluginDir{
		{"notes", market("notes", "team-tools")},
		{"lint", market("it's here", "acme")},
	}})
	for range 2 { // before every run: a second time changes nothing
		for _, cmd := range cmds {
			out, err := run(cmd)
			require.NoError(t, err, out)
		}
	}
	got, err := os.ReadFile(log)
	require.NoError(t, err)
	assert.Equal(t, "added notes@team-tools\nadded lint@acme\nadded notes@team-tools\nadded lint@acme\n", string(got))

	// A directory that is no marketplace fails the command with Codex's words.
	out, err := run(a.LoadPlugins(Config{PluginDirs: []PluginDir{{"x", market("empty", "")}}})[0])
	require.Error(t, err)
	assert.Contains(t, out, "does not contain a supported manifest")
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
