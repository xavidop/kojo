package core

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/xavidop/kojo/internal/mcpclient"
	"github.com/xavidop/kojo/internal/models"
	"github.com/xavidop/kojo/internal/skills"
)

// The bridge serves kōjō's tools to a coding-agent CLI (docs/design.md
// §17.10). The CLI sees one stdio MCP server, kojo, which it starts as
// sh <dir>/relay.sh: relay.sh copies the CLI's requests into the FIFO out,
// which kōjō reads with one long Exec, and kōjō's answers, which short
// Execs append to the FIFO in, back to the CLI (mcpclient.OpenRelayPipe).
// Behind it is an MCP server with the run's tools: the skill's kōjō tools
// apart from the workspace tools, which the CLI's own replace, and the
// tools of its MCP servers. Every call goes through a.call, so a CLI's
// calls make the steps, audit entries and metrics kōjō's model's make, and
// meet the same gating and dry-run rules.
//
// The far end of the pipe is untrusted: any process in the sandbox can
// write to out, and its calls cost it nothing. So the pipe bounds its lines
// lower than a server's pipe, the bridge refuses large params before the
// SDK decodes them (bridgeMaxParams), refuses large arguments to kōjō's
// tools (bridgeMaxArgs), refuses every call past a bound per run
// (bridgeCallsPerStep), and its calls' steps record their arguments and
// errors clipped (fromCLI).
//
// No handler ever calls the CLI back (roots, sampling, elicitation): while
// a handler waits, the pipe may be holding the CLI's messages behind it,
// the answer among them.
//
// The pipe confirms the CLI's notifications with pings of its own, whose
// IDs start kojo-pipe-probe-. The SDK answers them, as it answers the CLI's
// pings; neither reaches a.call, so neither makes a step, an audit entry or
// a metric.

// bridgeMaxParams bounds what a request from the CLI may carry in its params
// besides a tool call's arguments: _meta, a client's capabilities, a
// cursor. The SDK decodes those into maps and slices, which take many times
// their size and stay for the call (a call's _meta), or for the session (the
// capabilities of initialize). A CLI sends a few hundred bytes. A tool
// call's arguments stay raw until the tool reads them, so they are bounded
// by the pipe's line only.
const bridgeMaxParams = 64 << 10

// bridgeMaxArgs bounds a call's arguments to one of kōjō's tools. The
// largest they take is a comment's body, which the forges cap at 65,536
// characters; the others take a line or a sentence. A call over it is
// refused before it reaches the agent, so it makes no step. An MCP tool's
// arguments go to its server, and its step records them clipped.
const bridgeMaxArgs = 256 << 10

// bridgeCallsPerStep bounds how many tool calls a CLI makes through the
// bridge in one run: this many per step of the skill's max_steps, kōjō's
// tools and MCP tools together. Calls cost the sandbox nothing, and tools
// such as comment act outside it, so past the bound every call is refused
// and makes no step.
const bridgeCallsPerStep = 10

// cliTools are kōjō's tools that a CLI's own tools replace: the bridge never
// offers them.
var cliTools = []string{skills.ToolReadFile, skills.ToolListFiles, skills.ToolSearch,
	skills.ToolWriteFile, skills.ToolEditFile, skills.ToolExec, skills.ToolGitDiff}

// bridge is kōjō's MCP server for one CLI run.
type bridge struct {
	a    *agent
	dir  string
	pipe *mcpclient.Pipe
	ss   *sdk.ServerSession
	// tools are the names of the tools offered, in the order the run lists
	// them, for a CLI's configuration to allow by name; offered holds the
	// same names. Neither changes once open.
	tools   []string
	offered map[string]bool
	// turn is held by the call that is running. A CLI may make several at
	// once; they reach the agent one at a time, as kōjō's own loop makes
	// them, since the agent's tools keep state (outputs, the comment count)
	// without locks.
	turn chan struct{}
	// calls counts the calls that reached call, and maxCalls bounds them
	// (bridgeCallsPerStep). calls is changed only with turn held.
	calls, maxCalls int
	// unwatch stops closing the bridge when the opening context ends.
	unwatch func() bool
	once    sync.Once
}

// openBridge serves a's tools over FIFOs in dir, an absolute directory of
// a's sandbox, to a CLI that starts Command as its kojo server. The bridge
// closes when ctx ends, or at Close.
//
// The tools are listed first, the MCP servers' included, which starts the
// command servers: a CLI learns the tools when it connects, and the list
// cannot change after, since telling it would be a write. openBridge does
// not wait for the CLI and writes nothing to it: until the CLI starts
// relay.sh nothing reads in, and a write would wait in open(2).
func (r *run) openBridge(ctx context.Context, a *agent, dir string) (*bridge, error) {
	if a.sb == nil {
		return nil, fmt.Errorf("the %s skill has no sandbox to run a CLI in", a.sk.Name)
	}
	b := &bridge{a: a, dir: path.Clean(dir), offered: map[string]bool{}, turn: make(chan struct{}, 1),
		maxCalls: bridgeCallsPerStep * a.sk.Steps()}
	srv := sdk.NewServer(&sdk.Implementation{Name: "kojo", Version: "1"}, &sdk.ServerOptions{
		// Tools only, and no list_changed: the list is fixed. The default
		// capabilities would also announce logging.
		Capabilities: &sdk.ServerCapabilities{Tools: &sdk.ToolCapabilities{}},
	})
	for _, d := range a.toolDefs(ctx) {
		if slices.Contains(cliTools, d.Name) {
			continue
		}
		// A server whose schema is not an object's gets any object
		// (toolSchema), which the SDK needs written out.
		var schema any = d.Schema
		if d.Schema == nil {
			schema = map[string]any{"type": "object"}
		}
		srv.AddTool(&sdk.Tool{Name: d.Name, Description: d.Description, InputSchema: schema}, b.call)
		b.tools = append(b.tools, d.Name)
		b.offered[d.Name] = true
	}
	srv.AddReceivingMiddleware(b.offeredOnly)

	p, err := mcpclient.OpenRelayPipe(ctx, a.sb, b.dir)
	if err != nil {
		return nil, err
	}
	ss, err := srv.Connect(ctx, bridgeTransport{p.Transport()}, nil)
	if err != nil {
		_ = p.Close()
		return nil, fmt.Errorf("serve kōjō's tools to the CLI: %w", err)
	}
	b.pipe, b.ss = p, ss
	b.unwatch = context.AfterFunc(ctx, b.shut)
	return b, nil
}

// Command is the command line the CLI's MCP configuration gives its kojo
// server.
func (b *bridge) Command() []string { return []string{"sh", path.Join(b.dir, "relay.sh")} }

// Close ends the bridge: it cancels the reading Exec, removes the FIFOs and
// relay.sh, and cancels the calls in flight and waits for them, so no tool
// of the run is running once it returns. It does not wait for the CLI or
// for a relay.sh it started, which end with the CLI's process group.
//
// It says nothing about how the CLI ended, and nothing else of the bridge
// does: the session's Wait returns nil after the CLI exits, because the
// exit wraps io.EOF. The CLI's own Exec has its exit status.
//
// It is safe to call more than once.
func (b *bridge) Close() {
	b.unwatch()
	b.shut()
}

// shut is Close without stopping the watch on the opening context, which
// calls it.
func (b *bridge) shut() {
	b.once.Do(func() {
		// The pipe first: the session's Close waits for the calls in
		// flight, and for a CLI that has stopped reading only the pipe's
		// end cancels them.
		if err := b.pipe.Close(); err != nil {
			b.a.r.log.Warn("bridge: close the relay pipe", "skill", b.a.sk.Name, "err", err)
		}
		// Its error is the pipe's, logged above.
		_ = b.ss.Close()
	})
}

// call runs one of the CLI's tool calls through a.call. A tool's error is a
// result with isError and its message, as for kōjō's model a tool result
// with the error: the CLI goes on. So is a call past the run's bound
// (maxCalls), and a call to one of kōjō's tools with arguments over
// bridgeMaxArgs; neither reaches a.call, so neither makes a step.
func (b *bridge) call(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
	select {
	case b.turn <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-b.turn }()
	b.calls++
	if b.calls > b.maxCalls {
		return toolResult(fmt.Sprintf("too many calls: a CLI may make %d tool calls to kōjō in this run", b.maxCalls), true), nil
	}
	name, args := req.Params.Name, req.Params.Arguments
	if !isMCPTool(name) && len(args) > bridgeMaxArgs {
		return toolResult(fmt.Sprintf("refused: the arguments are over %d bytes", bridgeMaxArgs), true), nil
	}
	out, err := b.a.call(ctx, models.ToolCall{Name: name, Input: args}, fromCLI)
	if err != nil {
		return toolResult(err.Error(), true), nil
	}
	data, err := json.Marshal(out)
	if err != nil {
		return toolResult("the tool's answer could not be encoded as JSON", true), nil
	}
	return toolResult(string(data), false), nil
}

func toolResult(text string, isError bool) *sdk.CallToolResult {
	return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: text}}, IsError: isError}
}

// offeredOnly answers a call of a tool the run was not offered with "tool
// not found", before the SDK looks the name up: a workspace tool, a tool
// the skill does not list, or an MCP server's tool left out. Only tools
// offered reach a.call, whose own check knows the workspace tools as the
// skill's.
func (b *bridge) offeredOnly(next sdk.MethodHandler) sdk.MethodHandler {
	return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
		if p, ok := req.GetParams().(*sdk.CallToolParamsRaw); ok && (p == nil || !b.offered[p.Name]) {
			name := ""
			if p != nil {
				name = clipBytes(p.Name, 128)
			}
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "tool not found: " + name}
		}
		return next(ctx, method, req)
	}
}

// bridgeTransport is the relay pipe's transport, with the CLI's requests
// checked before the SDK decodes their params (bridgeMaxParams).
type bridgeTransport struct{ sdk.Transport }

func (t bridgeTransport) Connect(ctx context.Context) (sdk.Connection, error) {
	c, err := t.Transport.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return bridgeConn{c}, nil
}

type bridgeConn struct{ sdk.Connection }

// Read returns the CLI's next message. A call whose params are too large is
// answered with an error, and such a notification is dropped, without the
// SDK seeing either. The pipe holds a call in its budget until its answer
// is written, so the answer goes through the connection; a notification it
// releases at its next probe.
func (c bridgeConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	for {
		msg, err := c.Connection.Read(ctx)
		if err != nil {
			return nil, err
		}
		req, ok := msg.(*jsonrpc.Request)
		if !ok || !paramsTooLarge(req) {
			return msg, nil
		}
		if !req.IsCall() {
			continue
		}
		refused := &jsonrpc.Response{ID: req.ID, Error: &jsonrpc.Error{Code: jsonrpc.CodeInvalidRequest,
			Message: fmt.Sprintf("refused: the request's params other than a tool call's arguments are over %d bytes", bridgeMaxParams)}}
		if err := c.Write(ctx, refused); err != nil {
			return nil, err
		}
	}
}

// paramsTooLarge reports whether a request's params, other than a tool
// call's arguments, are over bridgeMaxParams. encoding/json matches the
// arguments key without case and keeps the last of repeated keys; the SDK
// matches it exactly and skips any other spelling unread, so what is not
// counted here is either the arguments or something the SDK skips.
func paramsTooLarge(req *jsonrpc.Request) bool {
	if len(req.Params) <= bridgeMaxParams {
		return false
	}
	if req.Method != "tools/call" {
		return true
	}
	var p struct {
		Arguments json.RawMessage `json:"arguments"`
	}
	if json.Unmarshal(req.Params, &p) != nil {
		return true
	}
	return len(req.Params)-len(p.Arguments) > bridgeMaxParams
}
