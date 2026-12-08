package agents

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/xavidop/kojo/internal/sandbox"
)

func init() { register(codex{}) }

// MaxSystem is the longest system text Codex takes: it travels in argv, as
// `-c developer_instructions=<the text as a TOML string>`, and the limit is
// on the string's bytes between its quotes. Grok's and agy's travel as they
// are and are limited on their own bytes.
const MaxSystem = 120 << 10

// codex is the OpenAI Codex CLI adapter.
type codex struct{}

func (codex) Name() string   { return "codex" }
func (codex) Binary() string { return "codex" }

func (codex) Install(version string) []string {
	if version == "" {
		return nil
	}
	return []string{"npm i -g @openai/codex@" + shellWord(version)}
}

func (codex) InstallHosts() []string { return []string{"registry.npmjs.org"} }

// Key is the host as the egress list names it (sandbox.EgressHost): no port
// for 443 and 80, so the credential's host agrees with the allowlist entry.
func (codex) Key(baseURL string) Key {
	host := "api.openai.com"
	if baseURL != "" {
		if u, err := url.Parse(baseURL); err == nil && u.Host != "" {
			host = sandbox.EgressHost(u)
		}
	}
	return Key{Env: "CODEX_API_KEY", Host: host, Header: "Authorization", Format: "Bearer %s"}
}

func (codex) VersionArgs() []string { return []string{"--version"} }

func (codex) ParseVersion(out string) string { return versionRE.FindString(out) }

// Env does not set CODEX_CA_CERTIFICATE: the value is the sandbox's own
// SSL_CERT_FILE, which only the run can read, so the run adds it (Codex also
// falls back to SSL_CERT_FILE on its own).
func (codex) Env(c Config) map[string]string {
	return map[string]string{"CODEX_HOME": c.Home + "/config"}
}

// ConfigDir is CODEX_HOME.
func (codex) ConfigDir() string { return "config" }

func (codex) Files(c Config) (map[string][]byte, error) {
	// The command line carries the text as a TOML string (Command), which
	// is longer than the text when it holds quotes, backslashes or control
	// characters; the limit is on that.
	if n := len(tomlString(c.System)) - 2; n > MaxSystem {
		return nil, fmt.Errorf("the system text is %d bytes as a TOML string; Codex takes it in its command line, which is limited to %d bytes", n, MaxSystem)
	}
	cmd := c.MCPCommand
	if len(cmd) == 0 {
		cmd = []string{"true"}
	}
	args := make([]string, 0, len(cmd))
	for _, a := range cmd[1:] {
		args = append(args, tomlString(a))
	}
	var b strings.Builder
	b.WriteString("[mcp_servers.kojo]\n")
	b.WriteString("command = " + tomlString(cmd[0]) + "\n")
	b.WriteString("args = [" + strings.Join(args, ", ") + "]\n")
	return map[string][]byte{"config/config.toml": []byte(b.String())}, nil
}

// tomlString is s as a TOML basic string.
func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\r':
			b.WriteString(`\r`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\u%04X`, r)
		case r == utf8.RuneError:
			b.WriteString(`�`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func (codex) Command(c Config) []string {
	args := []string{codex{}.Binary(), "exec", "--json", "--dangerously-bypass-approvals-and-sandbox", "--skip-git-repo-check"}
	if c.Model != "" {
		args = append(args, "-m", c.Model)
	}
	if c.System != "" {
		args = append(args, "-c", "developer_instructions="+tomlString(c.System))
	}
	if c.BaseURL != "" {
		args = append(args, "-c", "openai_base_url="+tomlString(c.BaseURL))
	}
	args = append(args, "-c", "analytics.enabled=false", "-c", "check_for_update_on_startup=false")
	if !c.Web {
		args = append(args, "-c", `web_search="disabled"`)
	}
	args = append(args, c.Args...)
	return append(args, "-") // the prompt is on stdin
}

// Narrow: Codex has no switch for its shell or its patch tool.
func (codex) Narrow(noShell, noEdit bool) bool { return !noShell && !noEdit }

// RepoPaths: .codex (a project config.toml may add MCP servers and
// settings). AGENTS.md is instructions only.
func (codex) RepoPaths() []string { return []string{".codex"} }

// LoadPlugins adds each plugin's directory as a marketplace and installs
// the plugin from it. `codex plugin add` wants the marketplace's name, which
// is the one in the marketplace's own manifest: `marketplace add --json`
// prints it, and it goes on as a quoted variable, never as shell text. Both
// commands change nothing the second time (see assumptions.go).
func (codex) LoadPlugins(c Config) []string {
	var out []string
	for _, p := range c.PluginDirs {
		out = append(out, "m=$(codex plugin marketplace add --json "+shQuote(p.Dir)+") || exit\n"+
			`m=$(printf '%s\n' "$m" | sed -n 's/^ *"marketplaceName": *"\(.*\)",\{0,1\} *$/\1/p' | head -n 1)`+"\n"+
			`[ -n "$m" ] || { echo "codex did not name the marketplace it added" >&2; exit 1; }`+"\n"+
			"codex plugin add "+shQuote(p.Name)+` --marketplace "$m"`)
	}
	return out
}

// shQuote single-quotes s for sh.
func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// Tool names Codex's items are reported under.
const (
	codexShell = "shell"
	codexPatch = "apply_patch"
)

// Changes says whether a tool may have changed files.
func (codex) Changes(tool string) bool { return tool == codexShell || tool == codexPatch }

// Parse reads one line without state: the final message is not carried to the
// Result. ReadEvents uses NewParser, which does.
func (c codex) Parse(line []byte) ([]Event, error) { return (&codexParser{}).Parse(line) }

// NewParser returns a parser that remembers the last agent message, up to a
// report's size (MaxText).
func (codex) NewParser() Adapter { return &codexParser{} }

type codexParser struct {
	codex
	last  string
	calls int
}

func (p *codexParser) Parse(line []byte) ([]Event, error) {
	var l struct {
		Type string `json:"type"`
		Item struct {
			ID       string          `json:"id"`
			Type     string          `json:"type"`
			Text     string          `json:"text"`
			Command  string          `json:"command"`
			Output   string          `json:"aggregated_output"`
			ExitCode *int            `json:"exit_code"`
			Status   string          `json:"status"`
			Changes  json.RawMessage `json:"changes"`
			Server   string          `json:"server"`
			Tool     string          `json:"tool"`
			Args     json.RawMessage `json:"arguments"`
			Result   json.RawMessage `json:"result"`
			Error    json.RawMessage `json:"error"`
			Message  string          `json:"message"`
		} `json:"item"`
		Usage struct {
			In     int64 `json:"input_tokens"`
			Cached int64 `json:"cached_input_tokens"`
			Out    int64 `json:"output_tokens"`
		} `json:"usage"`
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(line, &l); err != nil {
		return nil, err
	}
	it := l.Item
	switch l.Type {
	case "thread.started", "turn.started":
		return nil, nil
	case "item.completed":
		switch it.Type {
		case "agent_message":
			p.last = kept(it.Text)
			return []Event{{Kind: Turn, Text: it.Text}}, nil
		case "command_execution":
			p.calls++
			in, _ := json.Marshal(map[string]string{"command": it.Command})
			out, _ := json.Marshal(it.Output)
			failed := it.Status == "failed" || it.ExitCode != nil && *it.ExitCode != 0
			return []Event{
				{Kind: ToolCall, ToolID: it.ID, ToolName: codexShell, Input: in, Shell: true},
				{Kind: ToolResult, ToolID: it.ID, ToolName: codexShell, Output: out, IsError: failed, Changes: true},
			}, nil
		case "file_change":
			p.calls++
			out, _ := json.Marshal(it.Status)
			return []Event{
				{Kind: ToolCall, ToolID: it.ID, ToolName: codexPatch, Input: it.Changes},
				{Kind: ToolResult, ToolID: it.ID, ToolName: codexPatch, Output: out, IsError: it.Status == "failed", Changes: true},
			}, nil
		case "mcp_tool_call":
			p.calls++
			name := "mcp__" + it.Server + "__" + it.Tool
			out := it.Result
			hasErr := len(it.Error) > 0 && string(it.Error) != "null"
			if hasErr {
				out = it.Error
			}
			return []Event{
				{Kind: ToolCall, ToolID: it.ID, ToolName: name, Input: it.Args},
				{Kind: ToolResult, ToolID: it.ID, ToolName: name, Output: out, IsError: hasErr || it.Status == "failed"},
			}, nil
		case "error":
			return []Event{{Kind: Note, Text: it.Message, IsError: true}}, nil
		}
		return nil, nil
	case "turn.completed":
		// One usage for the whole run, summed over its model calls (see
		// assumptions.go). OpenAI counts cached tokens inside input_tokens.
		in := l.Usage.In - l.Usage.Cached
		if in < 0 {
			in = 0
		}
		return []Event{
			{Kind: Turn, TokensIn: in, TokensOut: l.Usage.Out, TokensCached: l.Usage.Cached},
			{Kind: Result, Text: p.last, Turns: p.calls + 1},
		}, nil
	case "turn.failed":
		return []Event{{Kind: Result, Text: l.Error.Message, IsError: true, Turns: p.calls + 1}}, nil
	case "error":
		// Codex reports each retry ("Reconnecting... 2/5") as an error and
		// ends a failed run with turn.failed, which is the Result.
		return []Event{{Kind: Note, Text: l.Message, IsError: true}}, nil
	}
	return nil, nil
}
