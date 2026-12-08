package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.yaml.in/yaml/v3"
)

// The cli mode stands in for a coding-agent CLI:
//
//	fakeagent cli --format claude|codex|grok|agy [the CLI's own arguments]
//
// It reads the prompt the way that CLI does (stdin for claude and codex,
// --prompt-file for grok, -p for agy), finds the kojo MCP server in the
// configuration kōjō wrote for that CLI, and then does what the script
// $FAKEAGENT_SCRIPT says. The script is YAML: either a list of operations,
// done on every run, or {runs: [[...], [...]]}, one list per run; a run
// past the last list does the last one. Runs are counted in
// $FAKEAGENT_SCRIPT.run, so a retried attempt or a restarted session gets
// the next one. Operations:
//
//	emit: <line>              writes the line to stdout (the CLI's event stream)
//	write: {path, content}    writes a file, relative to the working directory
//	call: {tool, args}        calls a tool of the kojo server and logs the answer
//	request: {url, header, env}  sends a GET with the value of the variable env in
//	                          the header, as a CLI sends its API key, and logs the status
//	sleep: 100ms              waits
//	child: [argv...]          starts a process and waits for it to end, as a CLI
//	                          waits for a command its tool runs; the process is the
//	                          fake CLI's child and nothing but a kill from outside
//	                          ends it early
//	stderr: <text>            writes the text to stderr
//	exit: <code>              ends the run with that code
//
// With $FAKEAGENT_LOG set it appends to that file the run's number, its
// arguments, the API key variables it sees, its prompt, and each call's
// answer. A key variable's value is logged only when it is a sandbox
// placeholder (kojo-placeholder-<name>); any other value is never written,
// on the key's line or anywhere else in the log. With --version it prints a
// version line and exits.

// cliVersions are the version lines each format prints for --version.
var cliVersions = map[string]string{
	"claude": "2.1.332 (Claude Code)",
	"codex":  "codex-cli 0.174.0",
	"grok":   "grok 1.0.0",
	"agy":    "1.5.3",
}

// keyVars are the API key variables the formats read.
var keyVars = []string{"ANTHROPIC_API_KEY", "CODEX_API_KEY", "XAI_API_KEY", "GEMINI_API_KEY"}

// scrubVars are the variables whose value never leaves this program
// unless it is a placeholder: the ones the formats read, and the one a
// developer keeps an OpenAI key in, which no format reads but the live
// test of the engines does.
var scrubVars = append(append([]string{}, keyVars...), "OPENAI_API_KEY")

type cliScript struct {
	Runs [][]cliOp `yaml:"runs"`
}

type cliOp struct {
	Emit    string      `yaml:"emit"`
	Write   *cliWrite   `yaml:"write"`
	Call    *cliCall    `yaml:"call"`
	Request *cliRequest `yaml:"request"`
	Sleep   string      `yaml:"sleep"`
	Child   []string    `yaml:"child"`
	Stderr  string      `yaml:"stderr"`
	Exit    *int        `yaml:"exit"`
}

type cliWrite struct {
	Path    string `yaml:"path"`
	Content string `yaml:"content"`
}

// cliRequest is a GET of URL with the value of the variable Env in Header.
type cliRequest struct {
	URL    string `yaml:"url"`
	Header string `yaml:"header"`
	Env    string `yaml:"env"`
}

type cliCall struct {
	Tool string         `yaml:"tool"`
	Args map[string]any `yaml:"args"`
}

// runCLI is the cli mode. It returns the exit code.
func runCLI(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) < 2 || args[0] != "--format" || cliVersions[args[1]] == "" {
		_, _ = fmt.Fprintln(stderr, "usage: fakeagent cli --format claude|codex|grok|agy [args]")
		return 2
	}
	format, rest := args[1], args[2:]
	if slices.Contains(rest, "--version") {
		_, _ = fmt.Fprintln(stdout, cliVersions[format])
		return 0
	}
	c := &cli{format: format, args: rest, stdout: stdout, stderr: stderr}
	code, err := c.run(ctx, stdin)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "fakeagent cli:", err)
		return 1
	}
	return code
}

type cli struct {
	format string
	args   []string
	stdout io.Writer
	stderr io.Writer
	log    io.Writer
	kojo   *sdk.ClientSession
}

func (c *cli) run(ctx context.Context, stdin io.Reader) (int, error) {
	ops, n, err := loadScript(os.Getenv("FAKEAGENT_SCRIPT"))
	if err != nil {
		return 0, err
	}
	c.log = io.Discard
	if p := os.Getenv("FAKEAGENT_LOG"); p != "" {
		f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return 0, err
		}
		defer func() { _ = f.Close() }()
		c.log = f
	}
	prompt, err := c.prompt(stdin)
	if err != nil {
		return 0, err
	}
	argv, _ := json.Marshal(c.args)
	c.logf("run %d %s\nargv: %s\n", n, c.format, argv)
	for _, k := range keyVars {
		v, ok := os.LookupEnv(k)
		switch {
		case !ok:
		case v == "" || placeholder.MatchString(v):
			c.logf("key %s=%s\n", k, v)
		default:
			c.logf("key %s is set and is not a placeholder\n", k)
		}
	}
	c.logf("prompt:\n%s\n---\n", prompt)
	defer func() {
		if c.kojo != nil {
			_ = c.kojo.Close()
		}
	}()
	for _, op := range ops {
		if code, done, err := c.do(ctx, op); err != nil || done {
			return code, err
		}
	}
	return 0, nil
}

// loadScript reads the script and picks this run's operations; n counts
// the runs from 1.
func loadScript(p string) ([]cliOp, int, error) {
	if p == "" {
		return nil, 0, errors.New("FAKEAGENT_SCRIPT is not set")
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, 0, err
	}
	var runs [][]cliOp
	var list []cliOp
	if err := yaml.Unmarshal(data, &list); err == nil {
		runs = [][]cliOp{list}
	} else {
		var s cliScript
		if err := yaml.Unmarshal(data, &s); err != nil {
			return nil, 0, fmt.Errorf("read %s: %w", p, err)
		}
		runs = s.Runs
	}
	if len(runs) == 0 {
		return nil, 0, fmt.Errorf("%s has no runs", p)
	}
	counter := p + ".run"
	n := 0
	if b, err := os.ReadFile(counter); err == nil {
		n, _ = strconv.Atoi(strings.TrimSpace(string(b)))
	}
	n++
	if err := os.WriteFile(counter, []byte(strconv.Itoa(n)), 0o600); err != nil {
		return nil, 0, err
	}
	return runs[min(n, len(runs))-1], n, nil
}

// placeholder is what a key variable holds in a sandbox: the name kojo-proxy
// swaps for the credential (sandbox.Placeholder). It is the only value of a
// key variable the log may hold.
var placeholder = regexp.MustCompile(`^kojo-placeholder-[A-Za-z0-9._-]+$`)

// logf appends to the log. The fake CLI runs wherever a test starts it, the
// developer's own environment included, and a failed assertion prints the
// log: so whatever a key variable holds that is not a placeholder is cut
// out of every line (the arguments, the prompt and a tool's answer too) and
// the variable's name stands in its place.
func (c *cli) logf(format string, a ...any) {
	_, _ = io.WriteString(c.log, scrub(fmt.Sprintf(format, a...)))
}

// scrub replaces each key variable's value that is not a placeholder with
// the variable's name: the value as it is, and as JSON and Go's %q write
// it, which is how the arguments and an error reach the log.
func scrub(s string) string {
	for _, k := range scrubVars {
		v := os.Getenv(k)
		if v == "" || placeholder.MatchString(v) {
			continue
		}
		for _, form := range written(v) {
			s = strings.ReplaceAll(s, form, "["+k+"]")
		}
	}
	return s
}

// written is v and the other ways a log line may hold it: inside a JSON
// string, with <, > and & escaped (json.Marshal) and not, and inside a Go
// quoted string.
func written(v string) []string {
	forms := []string{v}
	add := func(f string) {
		if f != "" && !slices.Contains(forms, f) {
			forms = append(forms, f)
		}
	}
	if b, err := json.Marshal(v); err == nil {
		add(strings.Trim(string(b), `"`))
	}
	var plain bytes.Buffer
	enc := json.NewEncoder(&plain)
	enc.SetEscapeHTML(false)
	if enc.Encode(v) == nil {
		add(strings.Trim(strings.TrimSpace(plain.String()), `"`))
	}
	q := strconv.Quote(v)
	add(q[1 : len(q)-1])
	return forms
}

// prompt reads the prompt where the format's CLI takes it.
func (c *cli) prompt(stdin io.Reader) (string, error) {
	switch c.format {
	case "claude", "codex":
		b, err := io.ReadAll(stdin)
		return string(b), err
	case "grok":
		p := c.flag("--prompt-file")
		if p == "" {
			return "", errors.New("grok: no --prompt-file")
		}
		b, err := os.ReadFile(p)
		return string(b), err
	default:
		return c.flag("-p"), nil
	}
}

// flag returns the value after the first argument equal to name.
func (c *cli) flag(name string) string {
	for i, a := range c.args {
		if a == name && i+1 < len(c.args) {
			return c.args[i+1]
		}
	}
	return ""
}

// do runs one operation. done says the run ends with code.
func (c *cli) do(ctx context.Context, op cliOp) (code int, done bool, err error) {
	switch {
	case op.Emit != "":
		_, err = fmt.Fprintln(c.stdout, op.Emit)
	case op.Write != nil:
		if err = os.MkdirAll(filepath.Dir(op.Write.Path), 0o755); err == nil {
			err = os.WriteFile(op.Write.Path, []byte(op.Write.Content), 0o644)
		}
	case op.Call != nil:
		err = c.call(ctx, op.Call)
	case op.Request != nil:
		c.request(ctx, op.Request)
	case op.Sleep != "":
		var d time.Duration
		if d, err = time.ParseDuration(op.Sleep); err == nil {
			select {
			case <-time.After(d):
			case <-ctx.Done():
				err = ctx.Err()
			}
		}
	case len(op.Child) > 0:
		// Not bound to ctx: what ends the child early is the kill of the
		// run, which is what a test of that kill needs to see.
		cmd := exec.Command(op.Child[0], op.Child[1:]...)
		if err = cmd.Start(); err == nil {
			c.logf("child %d started: %s\n", cmd.Process.Pid, strings.Join(op.Child, " "))
			c.logf("child %d ended: %v\n", cmd.Process.Pid, cmd.Wait())
		}
	case op.Stderr != "":
		_, err = fmt.Fprintln(c.stderr, op.Stderr)
	case op.Exit != nil:
		return *op.Exit, true, nil
	}
	return 0, false, err
}

// call calls a tool of the kojo server, starting the server on the first
// call, and logs the answer.
func (c *cli) call(ctx context.Context, call *cliCall) error {
	if c.kojo == nil {
		argv, err := c.kojoCommand()
		if err != nil {
			return err
		}
		cl := sdk.NewClient(&sdk.Implementation{Name: "fakeagent-cli", Version: "1"}, nil)
		cs, err := cl.Connect(ctx, &sdk.CommandTransport{Command: exec.Command(argv[0], argv[1:]...)}, nil)
		if err != nil {
			return fmt.Errorf("start the kojo server: %w", err)
		}
		c.kojo = cs
	}
	res, err := c.kojo.CallTool(ctx, &sdk.CallToolParams{Name: call.Tool, Arguments: call.Args})
	if err != nil {
		c.logf("call %s failed: %v\n", call.Tool, err)
		return nil
	}
	var text []string
	for _, ct := range res.Content {
		if t, ok := ct.(*sdk.TextContent); ok {
			text = append(text, t.Text)
		}
	}
	c.logf("call %s (error %t): %s\n", call.Tool, res.IsError, strings.Join(text, "\n"))
	return nil
}

// requestTimeout bounds one request of the script.
const requestTimeout = 30 * time.Second

// request sends the GET and logs its status, or why it failed. It goes the
// way a CLI's own requests go: through the proxy and with the CA bundle the
// environment names. The header's value is never logged.
func (c *cli) request(ctx context.Context, r *cliRequest) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.URL, nil)
	if err != nil {
		c.logf("request %s failed: %v\n", r.URL, err)
		return
	}
	req.Header.Set(r.Header, os.Getenv(r.Env))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		c.logf("request %s failed: %v\n", r.URL, err)
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20))
	_ = res.Body.Close()
	c.logf("request %s: %d\n", r.URL, res.StatusCode)
}

// kojoCommand finds the command of the MCP server named kojo in the
// configuration the format's CLI reads.
func (c *cli) kojoCommand() ([]string, error) {
	switch c.format {
	case "claude":
		return jsonServer(c.flag("--mcp-config"))
	case "codex":
		return tomlServer(filepath.Join(os.Getenv("CODEX_HOME"), "config.toml"))
	case "grok":
		return tomlServer(filepath.Join(os.Getenv("GROK_HOME"), "config.toml"))
	default:
		return jsonServer(filepath.Join(os.Getenv("HOME"), ".gemini", "config", "mcp_config.json"))
	}
}

// jsonServer reads {"mcpServers": {"kojo": {"command", "args"}}}.
func jsonServer(p string) ([]string, error) {
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Servers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("read %s: %w", p, err)
	}
	s, ok := doc.Servers["kojo"]
	if !ok || s.Command == "" {
		return nil, fmt.Errorf("%s names no kojo server", p)
	}
	return append([]string{s.Command}, s.Args...), nil
}

// tomlServer reads the command and args of [mcp_servers.kojo]. Its basic
// strings, as kōjō writes them, are JSON strings, and its array of them a
// JSON array.
func tomlServer(p string) ([]string, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var cmd string
	var args []string
	in := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "[") && !strings.HasPrefix(line, "[[") && strings.HasSuffix(line, "]") && !strings.Contains(line, "=") {
			in = line == "[mcp_servers.kojo]"
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !in || !ok {
			continue
		}
		switch strings.TrimSpace(k) {
		case "command":
			if err := json.Unmarshal([]byte(strings.TrimSpace(v)), &cmd); err != nil {
				return nil, fmt.Errorf("read %s: command: %w", p, err)
			}
		case "args":
			if err := json.Unmarshal([]byte(strings.TrimSpace(v)), &args); err != nil {
				return nil, fmt.Errorf("read %s: args: %w", p, err)
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if cmd == "" {
		return nil, fmt.Errorf("%s names no kojo server", p)
	}
	return append([]string{cmd}, args...), nil
}
