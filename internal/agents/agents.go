// Package agents holds one adapter per coding-agent CLI that kōjō can run
// inside a sandbox in place of its own subagent loop: how to install it, the
// argv, the environment, the files it needs, and a parser for its event
// stream. The package knows nothing of the core; the core drives it.
package agents

import (
	"encoding/json"
	"sort"
)

// Config is everything an adapter needs to build a run.
type Config struct {
	Home       string // the agent's home in the sandbox, e.g. /home/agent/.kojo/agents/claude-code
	Workspace  string
	Model      string
	BaseURL    string
	KeyEnv     string // set by the adapter's Key(); the run fills its value with the placeholder
	KeyValue   string // what the sandbox sees in KeyEnv: the placeholder; adapters that must approve the key write it into their config
	System     string // the system text itself, for adapters that take it in argv
	SystemFile string // path in the sandbox
	PromptFile string
	MCPCommand []string // the bridge relay: sh <home>/mcp/relay.sh
	MaxTurns   int
	BudgetUSD  float64 // 0 = none
	NoShell    bool    // the skill lacks exec
	NoEdit     bool    // the skill lacks write_file and edit_file
	Web        bool
	PluginDirs []PluginDir // fetched plugins
	RepoConfig bool        // repository_plugins in force
	Args       []string    // the admin's extra flags, appended last
}

// PluginDir is a fetched plugin: its name and the directory it was put in.
type PluginDir struct{ Name, Dir string }

// Key says how the CLI authenticates: the environment variable it reads, the
// host and header kojo-proxy sets the real value on, and the header's format
// ("%s" or "Bearer %s").
type Key struct{ Env, Host, Header, Format string }

// EventKind is the kind of an Event.
type EventKind int

const (
	Turn EventKind = iota + 1
	ToolCall
	ToolResult
	Result
	Note
)

func (k EventKind) String() string {
	switch k {
	case Turn:
		return "turn"
	case ToolCall:
		return "tool_call"
	case ToolResult:
		return "tool_result"
	case Result:
		return "result"
	case Note:
		return "note"
	}
	return "unknown"
}

// Event is one thing a CLI's stream said.
type Event struct {
	Kind                              EventKind
	Model                             string
	MessageID                         string // Turn: the CLI's message ID; ReadEvents counts a repeated ID's tokens once
	TokensIn, TokensOut, TokensCached int64
	CostUSD                           float64 // only when the CLI reports one
	Text                              string
	ToolID, ToolName                  string
	Input, Output                     json.RawMessage
	IsError                           bool
	Shell                             bool // ToolCall: the CLI's shell tool (exec step)
	Changes                           bool // ToolResult: may have changed files (provenance)
	Turns                             int  // Result
	// Tools are the tools the CLI offers its model, on the Note of a run's
	// start, when its stream lists them (see ToolChecker).
	Tools []string
}

// InstructionFiles are the names of the files coding-agent CLIs read as
// instructions. They carry text, not tools, hooks, MCP servers, plugins or
// settings, and whoever can change them can change the code the CLI already
// runs with its key usable, so they are not repository agent configuration
// (ruling R20): RepoPaths never names one, and a directory RepoPaths names
// counts only for what it holds besides them at its top (.claude/CLAUDE.md,
// .agents/AGENTS.md).
var InstructionFiles = []string{"AGENTS.md", "Agents.md", "AGENT.md", "CLAUDE.md", "CLAUDE.local.md", "Claude.md", "GEMINI.md"}

// Adapter is one coding-agent CLI.
//
// RepoPaths are the paths of a repository the CLI loads whatever kōjō
// passes it that can add tools, hooks, MCP servers, plugins or settings: a
// skill on a repository that has one falls back to kōjō's own agent unless
// the repository's object allows them. They are not InstructionFiles.
//
// Parse reads one line and remembers nothing of the lines before it. What
// needs more than one line is ReadEvents' work, which is what callers use:
// it counts the tokens of a message once however many lines repeat them
// (Event.MessageID), names a result after its call (Changer), and reads
// with the adapter's own parser when it has one (Streamer).
type Adapter interface {
	Name() string                              // "claude-code"
	Binary() string                            // "claude"
	Install(version string) []string           // sh commands; nil when version is ""
	InstallHosts() []string                    // hosts the install reaches
	Key(baseURL string) Key                    // how the CLI authenticates
	VersionArgs() []string                     // e.g. ["--version"]
	ParseVersion(out string) string            // the version out of VersionArgs' output
	Env(c Config) map[string]string            // config home, telemetry and update switches; not the key
	ConfigDir() string                         // its own configuration's directory, relative to c.Home: made again before each run
	Files(c Config) (map[string][]byte, error) // relative to c.Home
	Command(c Config) []string                 // argv; prompt and system read from the files
	Parse(line []byte) ([]Event, error)        // one line of the event stream
	Narrow(noShell, noEdit bool) bool          // false when it cannot turn those tools off
	RepoPaths() []string                       // configuration it loads regardless; not instruction files
	LoadPlugins(c Config) []string             // sh commands to run before the first run, or nil
}

// UnnamedTool names a tool call whose line names no tool. It is a fixed
// word: a step is named after its tool, and a report shows that name.
const UnnamedTool = "tool"

// Changer is implemented by an adapter whose results do not name their tool:
// ReadEvents remembers each call's name by ID and sets ToolName and Changes
// on the result that answers it. A result that names no tool and whose call
// ReadEvents does not hold (see MaxID) may have changed files: its Changes
// is true.
type Changer interface {
	Changes(tool string) bool
}

// Streamer is implemented by an adapter whose parser keeps state across the
// lines of one run (Codex reports its final message and its usage on
// different lines). ReadEvents asks for a fresh parser per call, so the
// registered adapter stays shared and stateless. The parser's Changes is the
// Changer's, when the adapter has one.
type Streamer interface {
	NewParser() Adapter
}

var registry = map[string]Adapter{}

func register(a Adapter) { registry[a.Name()] = a }

// Get returns the adapter of an engine name.
func Get(name string) (Adapter, bool) {
	a, ok := registry[name]
	return a, ok
}

// Names lists the registered engines, sorted.
func Names() []string {
	out := make([]string, 0, len(registry))
	for n := range registry {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// WebLimiter is implemented by an adapter that may be unable to turn the
// CLI's own web access off. The core runs an engine whose adapter answers
// false only when the engine is configured with web: true, and otherwise falls
// back to kōjō's own agent (§17.10, ruling R11). An adapter that does not
// implement it counts as able.
type WebLimiter interface {
	CanDisableWeb() bool
}

// ToolChecker is implemented by an adapter that can tell, from the tools a
// run offers, that its narrowing did not take. Its parser reports the tools
// on a Note with Tools set; Unverified returns those a run with c's NoShell,
// NoEdit and Web should not have, in the order given. The core stops a
// narrowed run that offers one when that Note arrives, and one that reaches
// a turn or a tool call before any list was seen and passed, and runs the
// skill on kōjō's own agent instead (fallback `unverified_tools`). The CLI
// has had its prompt since it started, so a request it sent before the stop
// is not held back, and the core neither prices nor records it.
type ToolChecker interface {
	Unverified(c Config, tools []string) []string
}
