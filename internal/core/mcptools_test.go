package core_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/eval"
	"github.com/xavidop/kojo/internal/mcpclient"
	"github.com/xavidop/kojo/internal/models"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/store"
)

// linearSecret is the API key of the test's url server. It may reach the
// server and nothing else: no step, audit entry, log line or error.
const linearSecret = "lin_api_SECRET_7f3a9c"

// longTool makes linear__<longTool> 70 characters long: over the 64 the
// model providers take, though the tool's own name is not.
var longTool = "list_" + strings.Repeat("a", 70-len("linear__")-len("list_"))

// linearServer is an in-process MCP server over TLS, as a remote server
// such as Linear's would be.
type linearServer struct {
	srv      *httptest.Server
	handler  atomic.Pointer[http.Handler]
	requests atomic.Int32

	mu    sync.Mutex
	auth  []string
	calls map[string]int
	dials []mcpclient.Options
}

type issueArgs struct {
	Number int `json:"number"`
}

func newLinearServer(t *testing.T) *linearServer {
	t.Helper()
	l := &linearServer{calls: map[string]int{}}
	l.drop()
	l.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l.requests.Add(1)
		l.mu.Lock()
		l.auth = append(l.auth, r.Header.Get("Authorization"))
		l.mu.Unlock()
		(*l.handler.Load()).ServeHTTP(w, r)
	}))
	l.srv.StartTLS()
	t.Cleanup(l.srv.Close)
	return l
}

func (l *linearServer) count(tool string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls[tool]++
}

// drop replaces the server's handler with a new one, which knows no
// session: the next request of a connected client gets a 404 and the
// client's session ends.
func (l *linearServer) drop() {
	s := sdk.NewServer(&sdk.Implementation{Name: "linear", Version: "1"}, nil)
	sdk.AddTool(s, &sdk.Tool{Name: "get_issue", Description: "Reads an issue by number."},
		func(_ context.Context, _ *sdk.CallToolRequest, in issueArgs) (*sdk.CallToolResult, any, error) {
			l.count("get_issue")
			return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "Issue 7: the app crashes on save."}}}, nil, nil
		})
	sdk.AddTool(s, &sdk.Tool{Name: "delete_issue", Description: "Deletes an issue."},
		func(_ context.Context, _ *sdk.CallToolRequest, in issueArgs) (*sdk.CallToolResult, any, error) {
			l.count("delete_issue")
			return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "deleted"}}}, nil, nil
		})
	sdk.AddTool(s, &sdk.Tool{Name: longTool, Description: "A tool whose name is too long once prefixed."},
		func(context.Context, *sdk.CallToolRequest, struct{}) (*sdk.CallToolResult, any, error) {
			l.count(longTool)
			return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "long"}}}, nil, nil
		})
	var h http.Handler = sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return s }, nil)
	l.handler.Store(&h)
}

// dial is the engine's MCPDial for the test: it trusts the server's
// certificate and lets its loopback address through as a private host,
// and keeps the options it was given.
func (l *linearServer) dial(ctx context.Context, url string, o mcpclient.Options) (*mcpclient.Client, error) {
	l.mu.Lock()
	l.dials = append(l.dials, o)
	l.mu.Unlock()
	pool := x509.NewCertPool()
	pool.AddCert(l.srv.Certificate())
	o.TLSConfig = &tls.Config{RootCAs: pool}
	o.PrivateHosts = append(o.PrivateHosts, "127.0.0.1")
	return mcpclient.DialURL(ctx, url, o)
}

func (l *linearServer) called(tool string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.calls[tool]
}

const readLinearSkill = `---
name: read-linear
description: Read a Linear issue.
tools: [set_output]
---

Read the issue with linear__get_issue and say what it is about.
`

// mcpHarness is a harness whose org settings/mcp lists the server named
// linear at l, with the credential linear.
func mcpHarness(t *testing.T, recordings string, l *linearServer, srv config.MCPServer) (*harness, *watchedModels) {
	t.Helper()
	h := newHarness(t, recordings, nil, nil)
	h.putSkill("read-linear", map[string]string{"SKILL.md": readLinearSkill, "goals.yaml": "max_attempts: 1\n"})
	h.engine.NamedCredentials = map[string]config.NamedCredential{"linear": {Value: linearSecret}}
	h.engine.MCPDial = l.dial
	srv.URL, srv.Credential = l.srv.URL, "linear"
	_, err := h.cfg.Put(context.Background(), store.ScopeOrg, config.ObjMCP,
		config.MCPSettings{Servers: map[string]config.MCPServer{"linear": srv}}, "test", "")
	require.NoError(t, err)
	return h, watch(h)
}

func submitRead(t *testing.T, h *harness, trusted bool) string {
	t.Helper()
	ses, err := h.engine.Submit(context.Background(), store.Request{Surface: "cli", Kind: store.KindManual, Skill: "read-linear",
		Text: "What is issue 7 about?", Actor: store.Actor{ID: "ana", Trusted: trusted}})
	require.NoError(t, err)
	h.drain()
	return ses.ID
}

// toolStep returns the session's tool steps of that name.
func toolSteps(h *harness, sessionID, name string) []store.Step {
	var out []store.Step
	for _, s := range h.steps(sessionID) {
		if s.Kind == store.StepTool && s.Name == name {
			out = append(out, s)
		}
	}
	return out
}

func mcpAudit(t *testing.T, h *harness, sessionID string) []map[string]any {
	t.Helper()
	entries, err := h.store.ListAudit(context.Background(), store.AuditFilter{SessionID: sessionID})
	require.NoError(t, err)
	var out []map[string]any
	for _, e := range entries {
		if e.Action != "mcp.call" {
			continue
		}
		var d map[string]any
		require.NoError(t, json.Unmarshal(e.Detail, &d))
		d["target"] = e.Target
		out = append(out, d)
	}
	return out
}

// assertNoSecret checks that no step and no audit entry of the session holds
// the secret.
func assertNoSecret(t *testing.T, h *harness, sessionID, secret string) {
	t.Helper()
	for _, s := range h.steps(sessionID) {
		for _, part := range []string{string(s.Input), string(s.Output), s.Error} {
			assert.NotContains(t, part, secret, "step %s %s", s.Kind, s.Name)
		}
	}
	entries, err := h.store.ListAudit(context.Background(), store.AuditFilter{SessionID: sessionID})
	require.NoError(t, err)
	for _, e := range entries {
		assert.NotContains(t, string(e.Detail)+e.Target, secret, "audit %s", e.Action)
	}
}

// toolResult returns what a request tells the model a tool call gave.
func toolResult(req models.Request, name string) string {
	for _, m := range req.Messages {
		for _, r := range m.ToolResults {
			if r.Name == name {
				return string(r.Output)
			}
		}
	}
	return ""
}

const getIssueRecordings = `
- purpose: subagent:read-linear
  turns:
    - tool_calls:
        - { name: linear__get_issue, input: { number: 7 } }
    - text: "Issue 7 is a crash on save."
`

func TestSubagentCallsAnMCPTool(t *testing.T) {
	l := newLinearServer(t)
	h, mw := mcpHarness(t, getIssueRecordings, l, config.MCPServer{Tools: []string{"get_issue"}, Skills: []string{"*"}})
	reg := prometheus.NewRegistry()
	h.engine.Metrics = core.NewMetrics(reg)

	id := submitRead(t, h, true)
	got := h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)

	reqs := mw.requests("subagent:read-linear")
	require.Len(t, reqs, 2)
	assert.Contains(t, toolNames(reqs[0]), "linear__get_issue", "the listed tool is offered")
	assert.NotContains(t, toolNames(reqs[0]), "linear__delete_issue", "a tool outside the list is not")
	for _, d := range reqs[0].Tools {
		if d.Name == "linear__get_issue" {
			assert.Contains(t, d.Description, "Reads an issue by number.", "the server's description")
			assert.Contains(t, d.Description, "linear")
		}
	}
	assert.Contains(t, toolResult(reqs[1], "linear__get_issue"), "the app crashes on save", "the result reaches the model as a tool result")
	assert.Contains(t, reqs[0].System, "__", "the subagent is told what the MCP tools are")

	steps := toolSteps(h, id, "linear__get_issue")
	require.Len(t, steps, 1)
	assert.Equal(t, "ok", steps[0].Status, steps[0].Error)
	assert.JSONEq(t, `{"number":7}`, string(steps[0].Input))
	assert.Contains(t, string(steps[0].Output), "the app crashes on save")

	assert.Equal(t, 1, l.called("get_issue"))
	l.mu.Lock()
	auth := append([]string(nil), l.auth...)
	dials := append([]mcpclient.Options(nil), l.dials...)
	l.mu.Unlock()
	require.NotEmpty(t, auth)
	for _, a := range auth {
		assert.Equal(t, "Bearer "+linearSecret, a, "every request carries the credential")
	}
	require.Len(t, dials, 1, "one connection for the run")
	assert.Equal(t, "Authorization", dials[0].Header)

	audit := mcpAudit(t, h, id)
	require.Len(t, audit, 1)
	assert.Equal(t, map[string]any{"target": "linear__get_issue", "server": "linear", "tool": "get_issue", "skill": "read-linear",
		"outcome": "ok"}, audit[0], "no arguments in the audit log")
	assertNoSecret(t, h, id, linearSecret)

	assert.NoError(t, testutil.GatherAndCompare(reg, strings.NewReader(`
# HELP kojo_mcp_calls_total Calls of external MCP servers' tools, by server and outcome: ok, tool_error (the tool reported a failure), failed (no answer), refused (not listed for the server) or dry_run (answered without a server).
# TYPE kojo_mcp_calls_total counter
kojo_mcp_calls_total{outcome="ok",server="linear"} 1
`), "kojo_mcp_calls_total"))
}

func TestMCPToolOutsideTheListIsRefused(t *testing.T) {
	l := newLinearServer(t)
	h, mw := mcpHarness(t, `
- purpose: subagent:read-linear
  turns:
    - tool_calls:
        - { name: linear__delete_issue, input: { number: 7 } }
    - text: "I could not delete it."
`, l, config.MCPServer{Tools: []string{"get_issue"}, Skills: []string{"*"}})

	id := submitRead(t, h, true)
	got := h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)

	steps := toolSteps(h, id, "linear__delete_issue")
	require.Len(t, steps, 1)
	assert.Equal(t, "failed", steps[0].Status)
	assert.Contains(t, steps[0].Error, "not listed")
	reqs := mw.requests("subagent:read-linear")
	require.Len(t, reqs, 2)
	assert.Contains(t, toolResult(reqs[1], "linear__delete_issue"), "error", "the model gets a tool error")
	assert.Zero(t, l.called("delete_issue"), "the call never reaches the server")
	audit := mcpAudit(t, h, id)
	require.Len(t, audit, 1)
	assert.Equal(t, "refused", audit[0]["outcome"])
}

func TestMCPToolsNotOfferedToUntrusted(t *testing.T) {
	l := newLinearServer(t)
	h, mw := mcpHarness(t, `
- purpose: subagent:read-linear
  turns:
    - tool_calls:
        - { name: linear__get_issue, input: { number: 7 } }
    - text: "I cannot read it."
`, l, config.MCPServer{Tools: []string{"*"}, Skills: []string{"*"}})

	id := submitRead(t, h, false)
	got := h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)

	reqs := mw.requests("subagent:read-linear")
	require.NotEmpty(t, reqs)
	for _, req := range reqs {
		for _, name := range toolNames(req) {
			assert.NotContains(t, name, "__", "an untrusted request's subagent has no MCP tools")
		}
	}
	steps := toolSteps(h, id, "linear__get_issue")
	require.Len(t, steps, 1)
	assert.Equal(t, "failed", steps[0].Status, "a call it makes anyway is refused")
	assert.Zero(t, l.requests.Load(), "the server is never reached")
	assert.Empty(t, mcpAudit(t, h, id))
}

func TestDryRunAnswersFromTheFixture(t *testing.T) {
	l := newLinearServer(t)
	h, mw := mcpHarness(t, `
- purpose: subagent:read-linear
  turns:
    - tool_calls:
        - { name: linear__get_issue, input: { number: 7 } }
        - { name: linear__list_issues, input: {} }
    - text: "The fixture says seeded."
`, l, config.MCPServer{Tools: []string{"get_issue", "list_issues"}, Skills: []string{"*"}})
	fixtures := fstest.MapFS{
		"fixtures/read-linear/case/case.yaml":  {Data: []byte("task: What is issue 7 about?\nmcp:\n  linear:\n    get_issue: { text: seeded }\n")},
		"fixtures/read-linear/case/repo/x.txt": {Data: []byte("x\n")},
	}
	h.engine.FixtureMCP = eval.FixtureMCP(fixtures)

	ses, err := h.engine.Submit(context.Background(), store.Request{Surface: "eval", Kind: store.KindEval, Skill: "read-linear",
		Text: "What is issue 7 about?", DryRun: true, Inputs: map[string]string{"KOJO_FIXTURE": "read-linear/case"},
		Actor: store.Actor{ID: "ana", Trusted: true}})
	require.NoError(t, err)
	h.drain()
	got := h.session(ses.ID)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)

	reqs := mw.requests("subagent:read-linear")
	require.Len(t, reqs, 2)
	assert.Subset(t, toolNames(reqs[0]), []string{"linear__get_issue", "linear__list_issues"}, "the listed tools are offered")
	assert.Contains(t, toolResult(reqs[1], "linear__get_issue"), "seeded")
	assert.Contains(t, toolResult(reqs[1], "linear__list_issues"), "not available in a dry run")

	steps := toolSteps(h, ses.ID, "linear__get_issue")
	require.Len(t, steps, 1)
	assert.Equal(t, "ok", steps[0].Status)
	assert.Zero(t, l.requests.Load(), "a dry run never reaches the server")
	l.mu.Lock()
	assert.Empty(t, l.dials, "nor dials it")
	l.mu.Unlock()
	for _, a := range mcpAudit(t, h, ses.ID) {
		assert.Equal(t, "dry_run", a["outcome"])
	}
}

func TestLongToolNameLeftOut(t *testing.T) {
	l := newLinearServer(t)
	h, mw := mcpHarness(t, `
- purpose: subagent:read-linear
  turns:
    - text: "Nothing to do."
`, l, config.MCPServer{Tools: []string{"*"}, Skills: []string{"*"}})
	require.Len(t, "linear__"+longTool, 70)

	id := submitRead(t, h, true)
	got := h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)

	reqs := mw.requests("subagent:read-linear")
	require.Len(t, reqs, 1)
	names := toolNames(reqs[0])
	assert.Contains(t, names, "linear__get_issue")
	assert.Contains(t, names, "linear__delete_issue", `"*" offers every tool`)
	assert.NotContains(t, names, "linear__"+longTool)

	list := toolSteps(h, id, "mcp tools")
	require.Len(t, list, 1, "the listing is a step")
	assert.Contains(t, string(list[0].Output), "linear__"+longTool)
	assert.Contains(t, string(list[0].Output), "over 64 characters")
}

// A server that forgot the session answers the client's next request with
// a 404 (sdk.ErrSessionMissing), and the session stays unusable: the run's
// connection is made again once, and the call goes through.
func TestMCPRedialsWhenTheServerDropsTheSession(t *testing.T) {
	l := newLinearServer(t)
	h, mw := mcpHarness(t, `
- purpose: subagent:read-linear
  turns:
    - tool_calls:
        - { name: linear__get_issue, input: { number: 7 } }
    - tool_calls:
        - { name: linear__get_issue, input: { number: 7 } }
    - text: "Read it twice."
`, l, config.MCPServer{Tools: []string{"get_issue"}, Skills: []string{"*"}})
	mw.before = func(_ int, req models.Request) error {
		if req.Purpose == "subagent:read-linear" && len(mw.requests(req.Purpose)) == 2 {
			l.drop()
		}
		return nil
	}

	id := submitRead(t, h, true)
	got := h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)

	steps := toolSteps(h, id, "linear__get_issue")
	require.Len(t, steps, 2)
	for _, s := range steps {
		assert.Equal(t, "ok", s.Status, s.Error)
	}
	assert.Equal(t, 2, l.called("get_issue"))
	l.mu.Lock()
	assert.Len(t, l.dials, 2, "a second connection after the drop")
	l.mu.Unlock()
	for _, a := range mcpAudit(t, h, id) {
		assert.Equal(t, "ok", a["outcome"])
	}
}

const readFilesLocalSkill = `---
name: local-tools
description: Use a local MCP server.
tools: [read_file]
---

Use the local server's tools.
`

// localHarness is a harness whose org settings/mcp runs test/fakeagent's
// MCP server, named local, as a command server for the local-tools skill,
// with the credential local-key in its env as TOKEN.
func localHarness(t *testing.T, recordings, secret string) (*harness, *watchedModels) {
	t.Helper()
	for _, tool := range []string{"sh", "mkfifo", "cat"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("the MCP pipes need %s on the host: this test did not run", tool)
		}
	}
	bin := fakeagent(t)
	h := newHarness(t, recordings, nil, nil)
	mw := watch(h)
	h.putSkill("local-tools", map[string]string{"SKILL.md": readFilesLocalSkill, "goals.yaml": "max_attempts: 1\n"})
	h.engine.Fixtures = func(string) (fs.FS, error) { return adderFixture, nil }
	h.engine.NamedCredentials = map[string]config.NamedCredential{"local-key": {Value: secret}}
	_, err := h.cfg.Put(context.Background(), store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
		"local": {Command: []string{bin, "mcp-server"}, Env: map[string]config.MCPEnv{"TOKEN": {Credential: "local-key"}, "MODE": {Value: "test"}},
			Egress: []string{"api.example.com"}, Tools: []string{"*"}, Skills: []string{"local-tools"}},
	}}, "test", "")
	require.NoError(t, err)
	return h, mw
}

func submitLocal(t *testing.T, h *harness) string {
	t.Helper()
	ses, err := h.engine.Submit(context.Background(), store.Request{Surface: "cli", Kind: store.KindManual, Skill: "local-tools",
		Text: "Use it.", Inputs: map[string]string{"KOJO_FIXTURE": "adder"}, Actor: store.Actor{ID: "ana", Trusted: true}})
	require.NoError(t, err)
	h.drain()
	return ses.ID
}

func TestCommandServerRunsInTheSandbox(t *testing.T) {
	const secret = "local-key-SECRET-42"
	h, mw := localHarness(t, `
- purpose: subagent:local-tools
  turns:
    - tool_calls:
        - { name: local__env, input: { name: TOKEN } }
        - { name: local__echo, input: { text: hello } }
    - text: "The server sees a placeholder."
`, secret)
	id := submitLocal(t, h)
	got := h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)

	reqs := mw.requests("subagent:local-tools")
	require.Len(t, reqs, 2)
	assert.Subset(t, toolNames(reqs[0]), []string{"local__echo", "local__env", "local__fail"})
	assert.Contains(t, toolResult(reqs[1], "local__env"), sandbox.Placeholder("local-key"), "the sandbox sees the placeholder")
	assert.Contains(t, toolResult(reqs[1], "local__echo"), "hello")
	assertNoSecret(t, h, id, secret)

	// The server runs under the sandbox's home, its egress and credential
	// in the policy while the run lasts, and only then.
	var setup bool
	for _, e := range h.driver.Execs() {
		assert.NotContains(t, strings.Join(e.Request.Command, " "), secret)
		for _, v := range e.Request.Env {
			assert.NotContains(t, v, secret)
		}
		if strings.Contains(strings.Join(e.Request.Command, " "), "/.kojo/mcp/local") {
			setup = true
		}
	}
	assert.True(t, setup, "the server's pipe is under <home>/.kojo/mcp/local")
	var widened, after bool
	for _, p := range h.driver.Policies() {
		has := false
		for _, c := range p.Policy.Credentials {
			if c.Name == "local-key" {
				has = true
				assert.Equal(t, []string{"api.example.com"}, c.Hosts)
			}
		}
		if has {
			widened = true
			assert.Contains(t, p.Policy.EgressAllow, "api.example.com")
		} else if widened {
			after = true
		}
	}
	assert.True(t, widened, "the server's egress and credential were applied")
	assert.True(t, after, "and taken out after the run")
	audit := mcpAudit(t, h, id)
	require.Len(t, audit, 2)
	for _, a := range audit {
		assert.Equal(t, "ok", a["outcome"])
	}
}

// A command server that exits between two calls leaves its client closed
// for good (sdk.ErrConnectionClosed): the server is started again once and
// the call goes through.
func TestMCPRestartsACommandServerThatExited(t *testing.T) {
	h, mw := localHarness(t, `
- purpose: subagent:local-tools
  turns:
    - tool_calls:
        - { name: local__exit, input: {} }
    - tool_calls:
        - { name: local__echo, input: { text: again } }
    - text: "It came back."
`, "local-key-SECRET-42")
	servers := func() int {
		n := 0
		for _, e := range h.driver.Execs() {
			if slices.Contains(e.Request.Command, "mcp-server") {
				n++
			}
		}
		return n
	}
	mw.before = func(_ int, req models.Request) error {
		if req.Purpose == "subagent:local-tools" && len(mw.requests(req.Purpose)) == 2 {
			// The server's Exec is recorded once it has returned; the
			// client then reads the end of its stream.
			assert.Eventually(t, func() bool { return servers() == 1 }, 10*time.Second, 20*time.Millisecond, "the server exited")
			time.Sleep(200 * time.Millisecond)
		}
		return nil
	}

	id := submitLocal(t, h)
	got := h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)

	steps := toolSteps(h, id, "local__echo")
	require.Len(t, steps, 1)
	assert.Equal(t, "ok", steps[0].Status, steps[0].Error)
	assert.Contains(t, string(steps[0].Output), "again")
	assert.Equal(t, 2, servers(), "a second server after the first exited, and both ended with the run")
}
