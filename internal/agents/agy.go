package agents

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/xavidop/kojo/internal/sandbox"
)

func init() { register(agy{}) }

// agy is Google's Antigravity CLI adapter.
type agy struct{}

const (
	agyManifestHost = "antigravity-cli-auto-updater-974169037036.us-central1.run.app"
	agySystemFile   = "system-prompt.md"
)

func (agy) Name() string   { return "agy" }
func (agy) Binary() string { return "agy" }

// Install reads the newest linux build from the updater's manifest (version,
// url, sha512), refuses a version other than the pinned one and a tarball
// that is not on storage.googleapis.com, checks the digest, and installs the
// one file in the tarball (named `antigravity`) as `agy`. The manifest names
// only the newest build, so a pin of an older version fails here. The version
// is the only value in the script; one with other characters than a
// version's makes the command fail without it.
func (agy) Install(version string) []string {
	if version == "" {
		return nil
	}
	if shellWord(version) != version {
		return []string{`echo "agy: the pinned version is not a valid version" >&2; exit 1`}
	}
	return []string{`set -eu
case "$(uname -m)" in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) echo "agy: no Linux build for $(uname -m)" >&2; exit 1 ;;
esac
m=$(curl --proto '=https' --proto-redir '=https' -fsSL "https://` + agyManifestHost + `/manifests/linux_$arch.json")
field() { printf '%s\n' "$m" | sed -n 's/.*"'"$1"'": *"\([^"]*\)".*/\1/p' | head -n 1; }
v=$(field version); u=$(field url); s=$(field sha512)
[ "$v" = ` + shQuote(version) + ` ] || { echo "agy: the updater serves another version than the one pinned" >&2; exit 1; }
case "$u" in https://storage.googleapis.com/*) ;; *) echo "agy: the updater named a download outside storage.googleapis.com" >&2; exit 1 ;; esac
case "$s" in *[!0-9a-f]*) s= ;; esac
[ "${#s}" -eq 128 ] || { echo "agy: the updater gave no valid sha512" >&2; exit 1; }
d=$(mktemp -d)
trap 'rm -rf "$d"' EXIT
curl --proto '=https' --proto-redir '=https' -fsSL -o "$d/agy.tar.gz" "$u"
printf '%s  %s\n' "$s" "$d/agy.tar.gz" | sha512sum -c -
tar -xzf "$d/agy.tar.gz" -C "$d" antigravity
mkdir -p "$HOME/.local/bin"
install -m 0755 "$d/antigravity" "$HOME/.local/bin/agy"`}
}

func (agy) InstallHosts() []string { return []string{agyManifestHost, "storage.googleapis.com"} }

// Key is the host as the egress list names it (sandbox.EgressHost).
func (agy) Key(baseURL string) Key {
	host := "generativelanguage.googleapis.com"
	if baseURL != "" {
		if u, err := url.Parse(baseURL); err == nil && u.Host != "" {
			host = sandbox.EgressHost(u)
		}
	}
	return Key{Env: "GEMINI_API_KEY", Host: host, Header: "x-goog-api-key", Format: "%s"}
}

func (agy) VersionArgs() []string { return []string{"--version"} }

func (agy) ParseVersion(out string) string { return versionRE.FindString(out) }

func (agy) Env(c Config) map[string]string {
	env := map[string]string{"HOME": c.Home, "AGY_CLI_DISABLE_AUTO_UPDATE": "true"}
	if c.BaseURL != "" {
		env["GOOGLE_GEMINI_BASE_URL"] = c.BaseURL
	}
	return env
}

// ConfigDir is the settings, the MCP config and the plugins under the run's HOME.
func (agy) ConfigDir() string { return ".gemini" }

// Files writes, under the agent's HOME: settings.json (the Gemini API key
// provider and, for an engine without web, one deny rule), the MCP config,
// and the system text, which Command puts in front of the prompt because
// agy has no system flag. The rule is `read_url(*)`: it denies the
// read_url_content tool when agy offers it, and does not reach search_web,
// which nothing turns off (CanDisableWeb). The adapter writes no rule for
// commands or files (`command(*)`, `write_file(*)`): they stop run_command,
// write_file and edit_file, in subagents too (testdata/agy/denied.jsonl),
// but not a workflow's script (workflow.jsonl), so agy does not narrow.
func (agy) Files(c Config) (map[string][]byte, error) {
	settings := map[string]any{"modelProvider": "gemini"}
	// No rule for a skill without the shell or the edit tools: agy is not
	// run for one (Narrow).
	if !c.Web {
		settings["permissions"] = map[string]any{"deny": []string{"read_url(*)"}}
	}
	sb, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return nil, err
	}
	cmd := c.MCPCommand
	if len(cmd) == 0 {
		cmd = []string{"true"}
	}
	mcp := map[string]any{"mcpServers": map[string]any{"kojo": map[string]any{
		"command": cmd[0],
		"args":    append([]string{}, cmd[1:]...),
	}}}
	mb, err := json.MarshalIndent(mcp, "", "  ")
	if err != nil {
		return nil, err
	}
	sys := ""
	if c.System != "" {
		sys = c.System + "\n\n"
	}
	return map[string][]byte{
		".gemini/antigravity-cli/settings.json": append(sb, '\n'),
		".gemini/config/mcp_config.json":        append(mb, '\n'),
		agySystemFile:                           []byte(sys),
	}, nil
}

// agyScript reads the system file and the prompt file into one prompt, so
// that neither a path nor any text is part of the script: they are $2, $1 and
// the arguments after them. A file that cannot be read stops the run.
const agyScript = `p=$(cat "$2" "$1") || exit 1; shift 2; exec agy -p "$p" --output-format stream-json --dangerously-skip-permissions "$@"`

// Command runs agy under sh -c because agy takes its prompt as an argument.
// A prompt that starts with `--` is still the value of -p (checked).
func (agy) Command(c Config) []string {
	sys := "/dev/null"
	if c.System != "" {
		sys = c.Home + "/" + agySystemFile
	}
	argv := []string{"sh", "-c", agyScript, "agy", c.PromptFile, sys}
	if c.Model != "" {
		argv = append(argv, "--model", c.Model)
	}
	return append(argv, c.Args...)
}

// Narrow is false for a skill without the shell or the edit tools: agy's
// deny rules do not reach every tool it has. On 1.5.3 the `command(*)` and
// `write_file(*)` rules refused every tool the model was offered that runs a
// command or writes a file; 1.5.25 offers `run_workflow`, and a workflow's
// script ran a command with both rules set (testdata/agy/workflow.jsonl;
// assumptions.go, agy 4 and 14). A list of tools known to be covered would
// have to be kept true against every release, and the init event does not
// say which of the tools it lists the model is offered. So such a skill
// runs on kōjō's own agent, before the CLI starts.
func (agy) Narrow(noShell, noEdit bool) bool { return !noShell && !noEdit }

// CanDisableWeb is false: agy's search_web ran under every deny rule, mode and
// setting tried (assumptions.go, agy 5), and runs on Google's side, outside
// the sandbox's egress allowlist. The core runs agy only for an engine with
// `web: true` and otherwise uses kōjō's own agent (ruling R11).
func (agy) CanDisableWeb() bool { return false }

// RepoPaths: what agy loads from a workspace whatever kōjō says. `.agents`
// holds the workspace MCP config, hooks (which run commands), plugins, rules,
// rules.json (which may point outside the repository) and skills; `.agent` is
// the legacy rules directory. AGENTS.md and GEMINI.md at the root are
// always-on rules, instructions only.
func (agy) RepoPaths() []string {
	return []string{".agents/mcp_config.json", ".agents/hooks.json", ".agents/plugins",
		".agents", ".agent"}
}

var agyPluginName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// LoadPlugins copies each plugin directory into HOME/.gemini/config/plugins.
// A name that is not a plain name (a leading `-` or `.`, a `/`, a `..`, a
// space) fails the run instead of reaching a path.
func (agy) LoadPlugins(c Config) []string {
	var out []string
	dest := c.Home + "/.gemini/config/plugins"
	for _, p := range c.PluginDirs {
		if !agyPluginName.MatchString(p.Name) || strings.Contains(p.Name, "..") {
			out = append(out, "echo 'agy: a plugin name must be letters, digits, dots, dashes and underscores' >&2; exit 1")
			continue
		}
		to := dest + "/" + p.Name
		out = append(out, "mkdir -p "+shQuote(dest)+" && rm -rf -- "+shQuote(to)+" && cp -R -- "+shQuote(p.Dir)+" "+shQuote(to))
	}
	return out
}

// toolChanges says whether a tool may have changed files. agy's tool set is
// larger than what the recordings used (init lists 60 tools), so a tool not
// known to only read counts as a change: the cost of a wrong yes is one
// provenance snapshot. It is not a Changer: ReadEvents would then set Changes
// on a denied call too, and the parser sets it itself.
func agyChanges(tool string) bool {
	switch tool {
	case "read_file", "view_file", "list_dir", "find_by_name", "grep_search", "search_web",
		"read_url_content", "command_status", "list_permissions", "list_resources", "read_resource",
		"manage_subagents", "wait", "wait_5_seconds":
		return false
	}
	return true
}

// Parse reads one line without state: text is not carried to the turn.
// ReadEvents uses NewParser, which does.
func (a agy) Parse(line []byte) ([]Event, error) { return newAgyParser().Parse(line) }

// NewParser returns a parser that joins a response step's `text_delta`s until
// its DONE line and remembers which tool steps it has reported. What it
// keeps is bounded (see MaxID).
func (agy) NewParser() Adapter { return newAgyParser() }

func newAgyParser() *agyParser { return &agyParser{text: table[*gathered]{size: openTexts}} }

type agyParser struct {
	agy
	model     string
	text      table[*gathered] // of the responses whose DONE line has not come
	calls     table[string]    // a tool step's name by its ID
	resulted  table[struct{}]
	last      string
	sawUsage  bool
	responses int
}

type agyUsage struct {
	In       int64 `json:"input_tokens"`
	Out      int64 `json:"output_tokens"`
	Thinking int64 `json:"thinking_tokens"`
	Cached   int64 `json:"cache_read_tokens"`
}

// turn: output_tokens already holds the thinking tokens (the recordings'
// total_tokens is input + output), and input_tokens leaves out the cache.
func (u agyUsage) turn() Event {
	return Event{Kind: Turn, TokensIn: u.In, TokensOut: u.Out, TokensCached: u.Cached}
}

func (p *agyParser) Parse(line []byte) ([]Event, error) {
	var l struct {
		Event string `json:"event"`
		Init  struct {
			Model string   `json:"model"`
			Tools []string `json:"tools"`
		} `json:"init"`
		Step   agyStep `json:"step_update"`
		Result struct {
			Status   string    `json:"status"`
			Response string    `json:"response"`
			Error    string    `json:"error"`
			NumTurns int       `json:"num_turns"`
			Usage    *agyUsage `json:"usage"`
		} `json:"result"`
	}
	if err := json.Unmarshal(line, &l); err != nil {
		return nil, err
	}
	switch l.Event {
	case "init":
		p.model = clip(l.Init.Model, MaxName)
		return []Event{{Kind: Note, Model: l.Init.Model, Text: "agy started with " + l.Init.Model, Tools: l.Init.Tools}}, nil
	case "step_update":
		return p.step(&l.Step), nil
	case "result":
		var evs []Event
		if u := l.Result.Usage; !p.sawUsage && u != nil && (u.In != 0 || u.Out != 0 || u.Cached != 0) {
			// No step carried usage: take the run's total.
			t := l.Result.Usage.turn()
			t.Model = p.model
			evs = append(evs, t)
		}
		r := Event{Kind: Result, Text: l.Result.Response, IsError: l.Result.Status != "SUCCESS", Turns: p.responses}
		if r.IsError && l.Result.Error != "" {
			r.Text = l.Result.Error
		}
		if r.Text == "" && !r.IsError {
			r.Text = p.last
		}
		if r.Turns == 0 {
			r.Turns = l.Result.NumTurns
		}
		return append(evs, r), nil
	}
	return nil, nil
}

// agyMCPTool is the one tool through which agy calls every MCP server.
const agyMCPTool = "call_mcp_tool"

// agyMCPCall reads a call_mcp_tool step: the server, the tool and the tool's
// arguments. The adapter names such a call `mcp__<server>__<tool>`, as
// Claude Code names it and the Codex adapter does, so the core knows a call
// to kōjō's server by its name (assumptions.go, agy 10).
func agyMCPCall(tool string, params json.RawMessage) (server, name string, args json.RawMessage, ok bool) {
	if tool != agyMCPTool {
		return "", "", nil, false
	}
	var p struct {
		Server string          `json:"ServerName"`
		Tool   string          `json:"ToolName"`
		Args   json.RawMessage `json:"Arguments"`
	}
	if json.Unmarshal(params, &p) != nil || p.Server == "" || p.Tool == "" {
		return "", "", nil, false
	}
	if len(p.Args) == 0 {
		p.Args = json.RawMessage(`{}`)
	}
	return p.Server, p.Tool, p.Args, true
}

// agyStep is one `step_update`.
type agyStep struct {
	Conv      string          `json:"conversation_id"`
	Index     int             `json:"step_index"`
	State     string          `json:"state"`
	Type      string          `json:"step_type"`
	Tool      string          `json:"tool_name"`
	TextDelta string          `json:"text_delta"`
	Usage     *agyUsage       `json:"usage"`
	Info      *agyToolInfo    `json:"tool_info"`
	Subagents json.RawMessage `json:"subagent_info"`
}

type agyToolInfo struct {
	Params json.RawMessage `json:"parameters"`
	Output *string         `json:"output"`
	Error  json.RawMessage `json:"error"`
}

func (p *agyParser) step(s *agyStep) []Event {
	id := boundID(s.Conv + ":" + strconv.Itoa(s.Index))
	switch {
	case s.Type == "agent_response":
		b, open := p.text.get(id)
		if !open {
			b = &gathered{}
		}
		b.add(s.TextDelta)
		if s.State != "DONE" {
			if !open {
				p.text.set(id, b)
			}
			return nil
		}
		e := Event{Kind: Turn, Model: p.model, MessageID: id, Text: b.String()}
		p.text.del(id)
		p.responses++
		if s.Usage != nil {
			p.sawUsage = true
			t := s.Usage.turn()
			e.TokensIn, e.TokensOut, e.TokensCached = t.TokensIn, t.TokensOut, t.TokensCached
		}
		if e.Text != "" {
			p.last = e.Text
		}
		return []Event{e}
	case s.Type == "tool" || s.Tool != "":
		name := s.Tool
		var input json.RawMessage
		if s.Info != nil {
			input = s.Info.Params
		}
		if len(input) == 0 {
			input = s.Subagents
		}
		if server, tool, args, ok := agyMCPCall(s.Tool, input); ok {
			name, input = "mcp__"+server+"__"+tool, args
		}
		name = clip(name, MaxName)
		var evs []Event
		if !p.calls.has(id) {
			p.calls.set(id, name)
			evs = append(evs, Event{Kind: ToolCall, ToolID: id, ToolName: name, Input: input, Shell: name == "run_command"})
		}
		// The name the call went out under, should a later line of the step
		// leave its parameters out.
		name, _ = p.calls.get(id)
		if s.State != "DONE" && s.State != "ERROR" || p.resulted.has(id) {
			return evs
		}
		p.resulted.set(id, struct{}{})
		r := Event{Kind: ToolResult, ToolID: id, ToolName: name, IsError: s.State == "ERROR"}
		if s.Info != nil {
			switch {
			case len(s.Info.Error) > 0 && string(s.Info.Error) != "null":
				r.IsError = true
				r.Output = s.Info.Error
			case s.Info.Output != nil:
				r.Output, _ = json.Marshal(*s.Info.Output)
			}
		}
		if len(r.Output) == 0 && len(s.Subagents) > 0 {
			r.Output = s.Subagents
		}
		r.Changes = !r.IsError && agyChanges(name)
		return append(evs, r)
	}
	return nil
}
