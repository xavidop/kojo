package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMain lets the test binary stand in for fakeagent itself: with
// FAKEAGENT_AS_MAIN=1 in its environment it runs the mode its arguments
// name, which is how a cli test starts mcp-server as its kojo server.
func TestMain(m *testing.M) {
	if os.Getenv("FAKEAGENT_AS_MAIN") == "1" {
		os.Exit(run(context.Background(), os.Args[1:], os.Stderr))
	}
	os.Exit(m.Run())
}

// script writes a script and points FAKEAGENT_SCRIPT and FAKEAGENT_LOG at
// it and a log next to it. It returns the log's path. It also empties the
// API key variables the fake CLI logs: these tests run it in this process,
// with the developer's environment, and a real key there would reach the
// log and, through a failed assertion, the test's output.
func script(t *testing.T, yaml string) string {
	t.Helper()
	for _, k := range keyVars {
		t.Setenv(k, "")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "script.yaml")
	require.NoError(t, os.WriteFile(p, []byte(yaml), 0o600))
	t.Setenv("FAKEAGENT_SCRIPT", p)
	log := filepath.Join(dir, "log")
	t.Setenv("FAKEAGENT_LOG", log)
	return log
}

func readLog(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	require.NoError(t, err)
	return string(b)
}

func runCLIIn(t *testing.T, dir string, stdin string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	wd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { _ = os.Chdir(wd) })
	var out, errb bytes.Buffer
	code = runCLI(context.Background(), args, strings.NewReader(stdin), &out, &errb)
	return code, out.String(), errb.String()
}

func TestCLIUsageAndVersion(t *testing.T) {
	var out, errb bytes.Buffer
	assert.Equal(t, 2, runCLI(context.Background(), []string{"--format", "nope"}, nil, &out, &errb))
	assert.Contains(t, errb.String(), "usage")
	for format, want := range cliVersions {
		out.Reset()
		assert.Equal(t, 0, runCLI(context.Background(), []string{"--format", format, "--version"}, nil, &out, &errb))
		assert.Equal(t, want+"\n", out.String())
	}
}

func TestCLIFollowsTheScriptRunByRun(t *testing.T) {
	log := script(t, `
runs:
  - - emit: '{"type":"system","subtype":"init"}'
    - write: { path: lib/mean.sh, content: "echo 3\n" }
    - sleep: 1ms
    - stderr: "401 Unauthorized"
    - exit: 1
    - emit: "never"
  - - emit: second
`)
	t.Setenv("ANTHROPIC_API_KEY", "kojo-placeholder-anthropic")
	dir := t.TempDir()
	code, stdout, stderr := runCLIIn(t, dir, "the prompt", "--format", "claude", "-p")
	assert.Equal(t, 1, code)
	assert.Equal(t, "{\"type\":\"system\",\"subtype\":\"init\"}\n", stdout)
	assert.Equal(t, "401 Unauthorized\n", stderr)
	b, err := os.ReadFile(filepath.Join(dir, "lib", "mean.sh"))
	require.NoError(t, err)
	assert.Equal(t, "echo 3\n", string(b))

	code, stdout, _ = runCLIIn(t, dir, "again", "--format", "claude")
	assert.Equal(t, 0, code)
	assert.Equal(t, "second\n", stdout)
	code, stdout, _ = runCLIIn(t, dir, "a third time", "--format", "claude")
	assert.Equal(t, 0, code)
	assert.Equal(t, "second\n", stdout, "a run past the last list does the last one")

	l := readLog(t, log)
	assert.Contains(t, l, "run 1 claude\n")
	assert.Contains(t, l, "key ANTHROPIC_API_KEY=kojo-placeholder-anthropic\n")
	assert.Contains(t, l, "prompt:\nthe prompt\n---\n")
	assert.Contains(t, l, "run 3 claude\n")
}

func TestCLIReadsThePromptWhereEachCLIDoes(t *testing.T) {
	log := script(t, "- emit: x\n")
	dir := t.TempDir()
	pf := filepath.Join(dir, "prompt.md")
	require.NoError(t, os.WriteFile(pf, []byte("from the file"), 0o600))
	runCLIIn(t, dir, "from stdin", "--format", "codex", "exec", "-")
	runCLIIn(t, dir, "", "--format", "grok", "--prompt-file", pf)
	runCLIIn(t, dir, "", "--format", "agy", "-p", "from the argument")
	l := readLog(t, log)
	assert.Contains(t, l, "prompt:\nfrom stdin\n")
	assert.Contains(t, l, "prompt:\nfrom the file\n")
	assert.Contains(t, l, "prompt:\nfrom the argument\n")
}

// Each format finds the kojo server in its own configuration, and a call
// reaches it: here the test binary as fakeagent mcp-server.
func TestCLICallsTheKojoServer(t *testing.T) {
	self, err := os.Executable()
	require.NoError(t, err)
	t.Setenv("FAKEAGENT_AS_MAIN", "1")
	server := []string{self, "mcp-server"}
	quoted, _ := json.Marshal(server[0])
	toml := "[other]\ncommand = \"no\"\n\n[mcp_servers.kojo]\ncommand = " + string(quoted) + "\nargs = [\"mcp-server\"]\n"
	mcpJSON, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{"kojo": map[string]any{"command": server[0], "args": server[1:]}}})

	for _, format := range []string{"claude", "codex", "grok", "agy"} {
		t.Run(format, func(t *testing.T) {
			log := script(t, "- call: { tool: echo, args: { text: hello } }\n- call: { tool: fail }\n")
			home := t.TempDir()
			args := []string{"--format", format}
			switch format {
			case "claude":
				p := filepath.Join(home, "mcp.json")
				require.NoError(t, os.WriteFile(p, mcpJSON, 0o600))
				args = append(args, "--mcp-config", p)
			case "codex", "grok":
				require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(toml), 0o600))
				t.Setenv(strings.ToUpper(format)+"_HOME", home)
				if format == "grok" {
					pf := filepath.Join(home, "prompt.md")
					require.NoError(t, os.WriteFile(pf, []byte("go"), 0o600))
					args = append(args, "--prompt-file", pf)
				}
			case "agy":
				p := filepath.Join(home, ".gemini", "config", "mcp_config.json")
				require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o700))
				require.NoError(t, os.WriteFile(p, mcpJSON, 0o600))
				t.Setenv("HOME", home)
				args = append(args, "-p", "go")
			}
			code, _, stderr := runCLIIn(t, t.TempDir(), "", args...)
			require.Equal(t, 0, code, stderr)
			l := readLog(t, log)
			assert.Contains(t, l, "call echo (error false): hello\n")
			assert.Contains(t, l, "call fail (error true): failed on purpose\n")
		})
	}
}

// A request carries the value of the variable the script names in the
// header it names, as a CLI sends its API key, and the log has the status
// and never the value.
func TestCLISendsARequestWithItsKey(t *testing.T) {
	var got, path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, path = r.Header.Get("x-api-key"), r.URL.Path
		w.WriteHeader(http.StatusTeapot)
	}))
	defer srv.Close()
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("http_proxy", "")
	t.Setenv("NO_PROXY", "*")
	t.Setenv("FAKE_KEY", "kojo-placeholder-anthropic")
	log := script(t, "- request: { url: \""+srv.URL+"/v1/messages\", header: x-api-key, env: FAKE_KEY }\n"+
		"- request: { url: \"http://127.0.0.1:1/none\", header: x-api-key, env: FAKE_KEY }\n")
	code, _, stderr := runCLIIn(t, t.TempDir(), "", "--format", "claude")
	require.Equal(t, 0, code, stderr)
	assert.Equal(t, "kojo-placeholder-anthropic", got)
	assert.Equal(t, "/v1/messages", path)
	l := readLog(t, log)
	assert.Contains(t, l, "request "+srv.URL+"/v1/messages: 418\n")
	assert.Contains(t, l, "request http://127.0.0.1:1/none failed: ")
	// Not NotContains: a failure would print the log.
	assert.False(t, strings.Contains(l, "kojo-placeholder-anthropic"), "the log holds the value the request carried")
}

func TestCLIRefusesAScriptItCannotRead(t *testing.T) {
	script(t, "runs: {}\n")
	code, _, stderr := runCLIIn(t, t.TempDir(), "", "--format", "claude")
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr, "fakeagent cli:")
}
