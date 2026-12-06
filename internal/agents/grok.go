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

// Tool IDs Grok's --disallowed-tools takes.
const (
	grokShell = "run_terminal_cmd"
	grokEdit  = "search_replace"
)

// Command has no `-p`: --prompt-file starts headless mode on its own. A
// plugin directory is joined to its flag with `=`, so a name that begins with
// `-` is a value, never a flag.
func (grok) Command(c Config) []string {
	args := []string{"grok", "--prompt-file", c.PromptFile, "--output-format", "streaming-json", "--yolo"}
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
	var deny []string
	if c.NoShell {
		deny = append(deny, grokShell)
	}
	if c.NoEdit {
		deny = append(deny, grokEdit)
	}
	if len(deny) > 0 {
		args = append(args, "--disallowed-tools", strings.Join(deny, ","))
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

// Narrow: the shell and `search_replace` can be denied; whether Grok has
// another tool that edits files is not documented (see assumptions.go).
func (grok) Narrow(noShell, noEdit bool) bool { return true }

func (grok) RepoPaths() []string { return []string{".mcp.json", ".cursor/mcp.json"} }

// LoadPlugins: Grok loads a plugin from --plugin-dir at start, nothing to run.
func (grok) LoadPlugins(Config) []string { return nil }

// Changes says whether a tool may have changed files. Grok's tool set is not
// listed in full, so a tool that is not known to only read counts as a change:
// the cost of a wrong yes is one provenance snapshot.
func (grok) Changes(tool string) bool {
	switch tool {
	case "read_file", "grep", "list_dir", "web_search", "web_fetch", "todo_write",
		"memory_search", "search_tool", "use_tool", "spawn_subagent":
		return false
	}
	return true
}

// Parse reads one line without state: text is not carried to the turn or the
// result. ReadEvents uses NewParser, which does.
func (g grok) Parse(line []byte) ([]Event, error) { return (&grokParser{}).Parse(line) }

// NewParser returns a parser that accumulates `text` until the response's
// `usage` line, and remembers each tool call's kind.
func (grok) NewParser() Adapter { return &grokParser{} }

type grokParser struct {
	grok
	text      strings.Builder
	last      string
	kinds     map[string]string
	started   map[string]bool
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
	switch l.Type {
	case "text":
		p.text.WriteString(l.Data)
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
		p.text.Reset()
		return []Event{e}, nil
	case "tool_call":
		if p.kinds == nil {
			p.kinds, p.started = map[string]string{}, map[string]bool{}
		}
		p.kinds[l.ID] = l.Kind
		var evs []Event
		if !p.started[l.ID] {
			p.started[l.ID] = true
			name := l.ToolName
			if name == "" {
				name = l.Title
			}
			evs = append(evs, Event{Kind: ToolCall, ToolID: l.ID, ToolName: name, Input: l.RawInput, Shell: l.Kind == "execute"})
		}
		if grokFinal(l.Status) {
			evs = append(evs, p.result(l.ID, l.ToolName, l.Status, l.RawOutput, l.Content))
		}
		return evs, nil
	case "tool_call_update":
		if !grokFinal(l.Status) {
			return nil, nil
		}
		return []Event{p.result(l.ID, l.ToolName, l.Status, l.RawOutput, l.Content)}, nil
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

func (p *grokParser) result(id, name, status string, raw, content json.RawMessage) Event {
	out := raw
	if len(out) == 0 || string(out) == "null" {
		out = content
	}
	switch p.kinds[id] {
	case "edit", "execute", "delete", "move":
		return Event{Kind: ToolResult, ToolID: id, ToolName: name, Output: out, IsError: status == "failed", Changes: true}
	}
	return Event{Kind: ToolResult, ToolID: id, ToolName: name, Output: out, IsError: status == "failed"}
}
