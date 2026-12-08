package agents

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/xavidop/kojo/internal/sandbox"
)

func init() { register(grok{}) }

// grok is the xAI Grok Build CLI adapter.
type grok struct{}

func (grok) Name() string   { return "grok" }
func (grok) Binary() string { return "grok" }

func (grok) Install(version string) []string {
	if version == "" {
		return nil
	}
	return []string{"curl -fsSL https://x.ai/cli/install.sh | bash -s " + shellWord(version)}
}

func (grok) InstallHosts() []string { return []string{"x.ai", "storage.googleapis.com"} }

// Key is the host as the egress list names it (sandbox.EgressHost): no port
// for 443 and 80, so the credential's host agrees with the allowlist entry.
func (grok) Key(baseURL string) Key {
	host := "api.x.ai"
	if baseURL != "" {
		if u, err := url.Parse(baseURL); err == nil && u.Host != "" {
			host = sandbox.EgressHost(u)
		}
	}
	return Key{Env: "XAI_API_KEY", Host: host, Header: "Authorization", Format: "Bearer %s"}
}

func (grok) VersionArgs() []string { return []string{"--version"} }

func (grok) ParseVersion(out string) string { return versionRE.FindString(out) }

func (grok) Env(c Config) map[string]string {
	env := map[string]string{
		"GROK_HOME":                       c.Home + "/config",
		"GROK_TELEMETRY_ENABLED":          "0",
		"GROK_TELEMETRY_TRACE_UPLOAD":     "0",
		"GROK_TELEMETRY_MIXPANEL_ENABLED": "0",
		"GROK_FEEDBACK_ENABLED":           "0",
		"GROK_DISABLE_AUTOUPDATER":        "1",
		"GROK_MANAGED_MCPS_ENABLED":       "0",
	}
	if c.BaseURL != "" {
		env["GROK_XAI_API_BASE_URL"] = c.BaseURL
	}
	if !c.RepoConfig {
		for _, v := range []string{"CLAUDE", "CURSOR"} {
			for _, k := range []string{"AGENTS", "RULES", "SKILLS", "MCPS", "HOOKS"} {
				env["GROK_"+v+"_"+k+"_ENABLED"] = "0"
			}
		}
	}
	return env
}

// ConfigDir is GROK_HOME.
func (grok) ConfigDir() string { return "config" }

// Files checks the system text, which Command passes as one argv element
// (`--rules <text>`): argv carries the bytes as they are, so the limit is on
// them, and an argument cannot hold a NUL byte.
func (grok) Files(c Config) (map[string][]byte, error) {
	if len(c.System) > MaxSystem {
		return nil, fmt.Errorf("the system text is %d bytes; Grok takes it in its command line, which is limited to %d bytes", len(c.System), MaxSystem)
	}
	if strings.IndexByte(c.System, 0) >= 0 {
		return nil, fmt.Errorf("the system text holds a NUL byte, which a command line cannot carry")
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

// Tool IDs Grok's --disallowed-tools takes. The docs name the shell tool two
// ways, so both are listed (see assumptions.go).
var (
	grokShellTools = []string{"run_terminal_cmd", "run_terminal_command"}
	grokEditTools  = []string{"search_replace", "write_file"}
)

// Command has no `-p`: --prompt-file starts headless mode on its own. A
// plugin directory is joined to its flag with `=`, so a name that begins with
// `-` is a value, never a flag.
func (grok) Command(c Config) []string {
	args := []string{grok{}.Binary(), "--prompt-file", c.PromptFile, "--output-format", "streaming-json", "--yolo"}
	if c.Model != "" {
		args = append(args, "-m", c.Model)
	}
	args = append(args, "--no-auto-update")
	if c.System != "" {
		args = append(args, "--rules", c.System)
	}
	if c.MaxTurns > 0 {
		args = append(args, "--max-turns", strconv.Itoa(c.MaxTurns))
	}
	// Permission rules do not depend on a tool's ID and win over --yolo; the
	// tool IDs remove the tools as well.
	var tools []string
	if c.NoShell {
		args = append(args, "--deny", "Bash")
		tools = append(tools, grokShellTools...)
	}
	if c.NoEdit {
		args = append(args, "--deny", "Edit", "--deny", "Write")
		tools = append(tools, grokEditTools...)
	}
	if len(tools) > 0 {
		// A subagent could have the tools this run lacks.
		args = append(args, "--disallowed-tools", strings.Join(tools, ","), "--no-subagents")
	}
	if !c.Web {
		args = append(args, "--disable-web-search")
	}
	if c.RepoConfig {
		args = append(args, "--trust")
	}
	for _, p := range c.PluginDirs {
		args = append(args, "--plugin-dir="+p.Dir)
	}
	return append(args, c.Args...)
}

// Narrow: both are denied by permission rule and by tool ID, and subagents are
// off. What the docs leave open is in assumptions.go (14).
func (grok) Narrow(noShell, noEdit bool) bool { return true }

// RepoPaths: what Grok reads from a repository whatever the compat switches
// say that can add tools: .grok (config.toml may add MCP servers, plugins
// and permission rules) and the MCP files. Its rules files (AGENTS.md,
// CLAUDE.md and the like) are instructions only.
func (grok) RepoPaths() []string {
	return []string{".grok", ".mcp.json", ".cursor/mcp.json"}
}

// LoadPlugins runs nothing: a plugin is passed as --plugin-dir, which is not
// in the saved docs (see assumptions.go).
func (grok) LoadPlugins(Config) []string { return nil }

// Changes says whether a tool may have changed files. Grok's tool set is not
// listed in full, so a tool that is not known to only read counts as a change:
// the cost of a wrong yes is one provenance snapshot. spawn_subagent and
// use_tool count: subagents and MCP tools may write. This is the only source:
// the parser sets Changes from the name too.
func (grok) Changes(tool string) bool {
	switch tool {
	case "read_file", "grep", "list_dir", "web_search", "web_fetch", "todo_write",
		"memory_search", "search_tool":
		return false
	}
	return true
}

// Parse reads one line without state: text is not carried to the turn or the
// result. ReadEvents uses NewParser, which does.
func (g grok) Parse(line []byte) ([]Event, error) { return (&grokParser{}).Parse(line) }

// NewParser returns a parser that accumulates `text` until the response's
// `usage` line, and remembers each tool call's kind. What it keeps is
// bounded (see MaxID).
func (grok) NewParser() Adapter { return &grokParser{} }

type grokParser struct {
	grok
	text      gathered
	last      string
	calls     table[string] // a call's name by its ID
	resulted  table[struct{}]
	sawUsage  bool
	responses int
}

type grokUsage struct {
	In       int64 `json:"input_tokens"`
	Out      int64 `json:"output_tokens"`
	Cached   int64 `json:"cache_read_input_tokens"`
	Creation int64 `json:"cache_creation_input_tokens"`
}

func (u grokUsage) turn() Event {
	return Event{Kind: Turn, TokensIn: u.In + u.Creation, TokensOut: u.Out, TokensCached: u.Cached}
}

func (p *grokParser) Parse(line []byte) ([]Event, error) {
	var l struct {
		Type       string          `json:"type"`
		Data       string          `json:"data"`
		ID         string          `json:"toolCallId"`
		Title      string          `json:"title"`
		Kind       string          `json:"kind"`
		Status     string          `json:"status"`
		ToolName   string          `json:"toolName"`
		RawInput   json.RawMessage `json:"rawInput"`
		RawOutput  json.RawMessage `json:"rawOutput"`
		Content    json.RawMessage `json:"content"`
		MessageID  string          `json:"messageId"`
		StopReason string          `json:"stopReason"`
		Usage      *grokUsage      `json:"usage"`
		NumTurns   int             `json:"num_turns"`
		Cost       *float64        `json:"total_cost_usd"`
		Message    string          `json:"message"`
	}
	if err := json.Unmarshal(line, &l); err != nil {
		return nil, err
	}
	id := boundID(l.ID)
	switch l.Type {
	case "text":
		p.text.add(l.Data)
		return nil, nil
	case "usage":
		p.sawUsage = true
		p.responses++
		e := Event{Kind: Turn, MessageID: l.MessageID, Text: p.text.String()}
		if l.Usage != nil {
			t := l.Usage.turn()
			e.TokensIn, e.TokensOut, e.TokensCached = t.TokensIn, t.TokensOut, t.TokensCached
		}
		p.last = e.Text
		p.text.reset()
		return []Event{e}, nil
	case "tool_call":
		var evs []Event
		if !p.calls.has(id) {
			// A call that names no tool is not named by its `title`,
			// which is free text.
			name := clip(l.ToolName, MaxName)
			if name == "" {
				name = UnnamedTool
			}
			p.calls.set(id, name)
			evs = append(evs, Event{Kind: ToolCall, ToolID: id, ToolName: name, Input: l.RawInput, Shell: l.Kind == "execute"})
		}
		if grokFinal(l.Status) {
			if r := p.result(id, l.Status, l.RawOutput, l.Content); r.Kind != 0 {
				evs = append(evs, r)
			}
		}
		return evs, nil
	case "tool_call_update":
		if !grokFinal(l.Status) {
			return nil, nil
		}
		if r := p.result(id, l.Status, l.RawOutput, l.Content); r.Kind != 0 {
			return []Event{r}, nil
		}
		return nil, nil
	case "end":
		var evs []Event
		if !p.sawUsage && l.Usage != nil {
			// A backend that sent no per-response usage: take the total.
			evs = append(evs, l.Usage.turn())
		}
		text := p.text.String()
		if text == "" {
			text = p.last
		}
		r := Event{Kind: Result, Text: text, Turns: l.NumTurns, IsError: l.StopReason == "refusal" || l.StopReason == "cancelled"}
		if r.Turns == 0 {
			r.Turns = p.responses
		}
		if l.Cost != nil {
			r.CostUSD = *l.Cost
		}
		return append(evs, r), nil
	case "error":
		return []Event{{Kind: Result, Text: l.Message, IsError: true, Turns: p.responses}}, nil
	case "max_turns_reached":
		return []Event{{Kind: Note, Text: "Grok stopped at its turn limit"}}, nil
	}
	return nil, nil
}

func grokFinal(status string) bool { return status == "completed" || status == "failed" }

func (p *grokParser) result(id, status string, raw, content json.RawMessage) Event {
	if p.resulted.has(id) {
		return Event{}
	}
	p.resulted.set(id, struct{}{})
	name, _ := p.calls.get(id)
	out := raw
	if len(out) == 0 || string(out) == "null" {
		out = content
	}
	return Event{Kind: ToolResult, ToolID: id, ToolName: name, Output: out, IsError: status == "failed", Changes: p.Changes(name)}
}
