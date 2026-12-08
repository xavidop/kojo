package agents

import (
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/xavidop/kojo/internal/sandbox"
)

func init() { register(claude{}) }

// claude is the Claude Code adapter.
type claude struct{}

func (claude) Name() string   { return "claude-code" }
func (claude) Binary() string { return "claude" }

func (claude) Install(version string) []string {
	if version == "" {
		return nil
	}
	return []string{"npm i -g @anthropic-ai/claude-code@" + shellWord(version)}
}

func (claude) InstallHosts() []string { return []string{"registry.npmjs.org"} }

// Key is the host as the egress list names it (sandbox.EgressHost): no port
// for 443 and 80, so the credential's host agrees with the allowlist entry.
func (claude) Key(baseURL string) Key {
	host := "api.anthropic.com"
	if baseURL != "" {
		if u, err := url.Parse(baseURL); err == nil && u.Host != "" {
			host = sandbox.EgressHost(u)
		}
	}
	return Key{Env: "ANTHROPIC_API_KEY", Host: host, Header: "x-api-key", Format: "%s"}
}

func (claude) VersionArgs() []string { return []string{"--version"} }

var versionRE = regexp.MustCompile(`\d+\.\d+\.\d+[0-9A-Za-z.+-]*`)

func (claude) ParseVersion(out string) string { return versionRE.FindString(out) }

func (claude) Env(c Config) map[string]string {
	env := map[string]string{
		"CLAUDE_CONFIG_DIR":                        c.Home + "/config",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
		"DISABLE_AUTOUPDATER":                      "1",
		"DISABLE_TELEMETRY":                        "1",
		"DISABLE_ERROR_REPORTING":                  "1",
		"CLAUDE_CODE_DISABLE_AUTO_MEMORY":          "1",
	}
	if c.BaseURL != "" {
		env["ANTHROPIC_BASE_URL"] = c.BaseURL
	}
	return env
}

// ConfigDir is CLAUDE_CONFIG_DIR: the CLI's user settings, its hooks included, and its sessions.
func (claude) ConfigDir() string { return "config" }

func (claude) Files(c Config) (map[string][]byte, error) {
	cmd := c.MCPCommand
	if len(cmd) == 0 {
		cmd = []string{"true"}
	}
	doc := map[string]any{"mcpServers": map[string]any{"kojo": map[string]any{
		"type":    "stdio",
		"command": cmd[0],
		"args":    append([]string{}, cmd[1:]...),
	}}}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{"mcp.json": append(b, '\n')}
	if c.KeyValue != "" {
		// Without this, -p does not take ANTHROPIC_API_KEY: the CLI uses a
		// key from the environment only once its last 20 characters are in
		// customApiKeyResponses.approved of <config dir>/.claude.json.
		cfg, err := json.MarshalIndent(map[string]any{
			"hasCompletedOnboarding": true,
			"customApiKeyResponses":  map[string]any{"approved": []string{keySuffix(c.KeyValue)}, "rejected": []string{}},
		}, "", "  ")
		if err != nil {
			return nil, err
		}
		files["config/.claude.json"] = append(cfg, '\n')
	}
	return files, nil
}

// keySuffix is what Claude Code remembers of an approved key: the last 20
// characters of the trimmed value.
func keySuffix(k string) string {
	k = strings.TrimSpace(k)
	if len(k) > 20 {
		k = k[len(k)-20:]
	}
	return k
}

func (claude) Command(c Config) []string {
	args := []string{claude{}.Binary(), "-p", "--output-format", "stream-json", "--verbose",
		"--permission-mode", "bypassPermissions"}
	if c.Model != "" {
		args = append(args, "--model", c.Model)
	}
	if c.SystemFile != "" {
		args = append(args, "--append-system-prompt-file", c.SystemFile)
	}
	args = append(args, "--mcp-config", c.Home+"/mcp.json")
	if c.RepoConfig {
		args = append(args, "--setting-sources", "user,project")
	} else {
		args = append(args, "--strict-mcp-config", "--setting-sources", "user")
	}
	args = append(args, "--disable-slash-commands")
	if c.MaxTurns > 0 {
		args = append(args, "--max-turns", strconv.Itoa(c.MaxTurns))
	}
	if c.BudgetUSD > 0 {
		args = append(args, "--max-budget-usd", strconv.FormatFloat(c.BudgetUSD, 'f', -1, 64))
	}
	if c.NoShell || c.NoEdit {
		args = append(args, "--tools", strings.Join(claudeAllowed(c), ","))
	}
	// The worktree tools are off on every run: EnterWorktree makes a
	// directory and a branch in the repository and moves the session there
	// (assumptions.go, Claude 9), so a skill's edits would land outside the
	// workspace kōjō reads. The rest of the deny list repeats what a
	// narrowed run's allow-list leaves out: a denied tool is off even when
	// `--tools` names it.
	off := []string{"EnterWorktree", "ExitWorktree"}
	if c.NoShell {
		off = append(off, claudeShellTools...)
	}
	if c.NoEdit {
		off = append(off, claudeEditTools...)
	}
	if !c.Web {
		off = append(off, claudeWebTools...)
	}
	args = append(args, "--disallowedTools", strings.Join(off, ","))
	for _, p := range c.PluginDirs {
		args = append(args, "--plugin-dir", p.Dir)
	}
	return append(args, c.Args...)
}

// Claude Code's built-in tools, by what a skill's tools map to. MultiEdit is
// from older versions; `--tools` ignores a name the CLI does not have.
var (
	claudeReadTools  = []string{"Read", "Glob", "Grep"}
	claudeShellTools = []string{"Bash"}
	claudeEditTools  = []string{"Edit", "Write", "MultiEdit", "NotebookEdit"}
	claudeWebTools   = []string{"WebSearch", "WebFetch"}
)

// claudeAllowed is the `--tools` list of a narrowed run: the reading tools,
// the shell when the skill has exec, the editing tools when it has the write
// tools, the web tools when the run may use them. Nothing else: not the
// tools that start other agents or schedule work (Task, Workflow, CronCreate,
// ScheduleWakeup, SendMessage, Monitor), whose agents a deny list has to be
// trusted to reach, and not ToolSearch, which a run needs only to load tools
// the CLI deferred; with `--tools` set, 2.1.337 offers an MCP server's tools
// directly (assumptions.go, Claude 10).
func claudeAllowed(c Config) []string {
	out := slices.Clone(claudeReadTools)
	if !c.NoShell {
		out = append(out, claudeShellTools...)
	}
	if !c.NoEdit {
		out = append(out, claudeEditTools...)
	}
	if c.Web {
		out = append(out, claudeWebTools...)
	}
	return out
}

// Narrow: a narrowed run names its built-in tools (claudeAllowed) and the
// core checks the run's first event against that list (Unverified).
func (claude) Narrow(noShell, noEdit bool) bool { return true }

// Unverified lists the built-in tools a narrowed run offers outside its
// allow-list: a Claude Code that ignored `--tools`, or knows it by another
// name. An MCP server's tools (`mcp__<server>__<tool>`) are not built in
// and are let through: a narrowed run has the servers kōjō's bridge serves
// and those of the plugins the engine's configuration names, and none from
// the repository (ruling R10: no repository configuration). A run
// that is not narrowed has the CLI's own set and nothing to check.
func (claude) Unverified(c Config, tools []string) []string {
	if !c.NoShell && !c.NoEdit {
		return nil
	}
	allowed := claudeAllowed(c)
	var out []string
	for _, t := range tools {
		if !strings.HasPrefix(t, "mcp__") && !slices.Contains(allowed, t) {
			out = append(out, t)
		}
	}
	return out
}

// RepoPaths: .claude (settings, hooks, agents, commands, skills) and
// .mcp.json. CLAUDE.md and CLAUDE.local.md are instructions only.
func (claude) RepoPaths() []string {
	return []string{".claude", ".mcp.json"}
}

func (claude) LoadPlugins(Config) []string { return nil }

var changingTools = map[string]bool{"Edit": true, "Write": true, "MultiEdit": true, "NotebookEdit": true, "EnterWorktree": true, "ExitWorktree": true, "Bash": true}

type claudeLine struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype"`
	Message struct {
		ID      string          `json:"id"`
		Model   string          `json:"model"`
		Content json.RawMessage `json:"content"`
		Usage   claudeUsage     `json:"usage"`
	} `json:"message"`
	// On a result line. Usage is the main conversation's since the last
	// result; ModelUsage is the session's so far by model, the agents it
	// started included, and what total_cost_usd is made of.
	Usage      claudeUsage `json:"usage"`
	ModelUsage map[string]struct {
		In      int64 `json:"inputTokens"`
		Written int64 `json:"cacheCreationInputTokens"`
		Out     int64 `json:"outputTokens"`
		Cached  int64 `json:"cacheReadInputTokens"`
	} `json:"modelUsage"`
	IsError  bool    `json:"is_error"`
	Result   string  `json:"result"`
	NumTurns int     `json:"num_turns"`
	Cost     float64 `json:"total_cost_usd"`
	Model    string  `json:"model"`
	Version  string  `json:"claude_code_version"`
	// Tools, on the init line: the tools the run offers its model.
	Tools []string `json:"tools"`
}

// claudeUsage is the API's usage object. The three input counts are
// disjoint: tokens written to the prompt cache are input the provider
// charges for, so they count as input; tokens read from it are the cached.
type claudeUsage struct {
	In      int64 `json:"input_tokens"`
	Written int64 `json:"cache_creation_input_tokens"`
	Out     int64 `json:"output_tokens"`
	Cached  int64 `json:"cache_read_input_tokens"`
}

func (u claudeUsage) in() int64 { return u.In + u.Written }

type claudeBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

// Parse reads one line with a parser of its own, which knows no earlier
// line: a message's tokens are not counted once across its lines, and a
// result line gives a turn with all the run used, not only what the
// messages' lines left out. ReadEvents uses NewParser, which remembers.
func (c claude) Parse(line []byte) ([]Event, error) { return (&claudeParser{}).Parse(line) }

// NewParser returns a parser that remembers the tokens it reported, so the
// result line's usage can make up the difference. What it keeps is bounded
// (see MaxID).
func (claude) NewParser() Adapter { return &claudeParser{} }

// claudeParser sums the usage of the messages it has reported, once per
// message ID as ReadEvents counts them. An `assistant` line carries the usage
// its message started with (see assumptions.go): the output tokens are the
// first chunk's, and some calls have no line at all. A result line says what
// the session used so far (modelUsage), and a run may have several. Without
// modelUsage it says what the main conversation used since the result
// before it (usage), so the lines since then are summed apart.
type claudeParser struct {
	claude
	seen            table[struct{}] // message IDs whose usage is in the sums
	in, out, cached int64           // reported so far in the run
	since           [3]int64        // of those, on the lines since the last result: in, out, cached
	model           string          // of the last message, for the turn the result adds
}

func (p *claudeParser) Parse(line []byte) ([]Event, error) {
	var l claudeLine
	if err := json.Unmarshal(line, &l); err != nil {
		return nil, err
	}
	switch l.Type {
	case "system":
		text := "system " + l.Subtype
		if l.Subtype == "init" && l.Model != "" {
			text = "claude " + l.Version + " started with " + l.Model
		}
		return []Event{{Kind: Note, Text: text, Model: l.Model, Tools: l.Tools}}, nil
	case "assistant":
		var blocks []claudeBlock
		_ = json.Unmarshal(l.Message.Content, &blocks)
		var text []string
		for _, b := range blocks {
			if b.Type == "text" {
				text = append(text, b.Text)
			}
		}
		u := l.Message.Usage
		if l.Message.Model != "" {
			p.model = clip(l.Message.Model, MaxName)
		}
		id := boundID(l.Message.ID)
		if id == "" || !p.seen.has(id) {
			if id != "" {
				p.seen.set(id, struct{}{})
			}
			// Counted as the core counts them (never below 0), so a line
			// that lies about its usage does not come back as a turn of
			// the difference at the result.
			in, out, cached := max(u.in(), 0), max(u.Out, 0), max(u.Cached, 0)
			p.in, p.out, p.cached = p.in+in, p.out+out, p.cached+cached
			p.since = [3]int64{p.since[0] + in, p.since[1] + out, p.since[2] + cached}
		}
		evs := []Event{{Kind: Turn, Model: l.Message.Model, MessageID: id, TokensIn: u.in(),
			TokensOut: u.Out, TokensCached: u.Cached,
			Text: strings.Join(text, "\n")}}
		for _, b := range blocks {
			if b.Type == "tool_use" {
				evs = append(evs, Event{Kind: ToolCall, ToolID: b.ID, ToolName: b.Name,
					Input: b.Input, Shell: b.Name == "Bash"})
			}
		}
		return evs, nil
	case "user":
		var blocks []claudeBlock
		if err := json.Unmarshal(l.Message.Content, &blocks); err != nil {
			return nil, nil // a plain-text user turn carries no tool result
		}
		var evs []Event
		for _, b := range blocks {
			if b.Type != "tool_result" {
				continue
			}
			// The result does not name its tool: ReadEvents sets ToolName and
			// Changes from the call with the same ID (see Changer).
			evs = append(evs, Event{Kind: ToolResult, ToolID: b.ToolUseID, Output: b.Content, IsError: b.IsError})
		}
		return evs, nil
	case "result":
		res := Event{Kind: Result, Text: l.Result, IsError: l.IsError, Turns: l.NumTurns, CostUSD: l.Cost}
		// What the run used beyond the messages' lines: a turn with tokens
		// only, which is priced and is no step of its own.
		// modelUsage is the run's so far and is measured against all the
		// parser reported; usage is this stretch's, against its own lines.
		in, out, cached := l.Usage.in(), l.Usage.Out, l.Usage.Cached
		seen := p.since
		if len(l.ModelUsage) > 0 {
			in, out, cached = 0, 0, 0
			for _, u := range l.ModelUsage {
				in, out, cached = in+u.In+u.Written, out+u.Out, cached+u.Cached
			}
			seen = [3]int64{p.in, p.out, p.cached}
		}
		rest := Event{Kind: Turn, Model: p.model,
			TokensIn:     max(in-seen[0], 0),
			TokensOut:    max(out-seen[1], 0),
			TokensCached: max(cached-seen[2], 0)}
		p.in, p.out, p.cached = p.in+rest.TokensIn, p.out+rest.TokensOut, p.cached+rest.TokensCached
		p.since = [3]int64{}
		if rest.TokensIn+rest.TokensOut+rest.TokensCached == 0 {
			return []Event{res}, nil
		}
		return []Event{rest, res}, nil
	}
	return nil, nil
}

// Changes says whether a tool may have changed files.
func (claude) Changes(tool string) bool { return changingTools[tool] }

// shellWord refuses anything but a version's characters.
func shellWord(s string) string {
	for _, r := range s {
		ok := r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '.' || r == '-' || r == '+' || r == '_'
		if !ok {
			return "invalid"
		}
	}
	return s
}
