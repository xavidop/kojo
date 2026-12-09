package dashboard_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/dashboard"
	"github.com/xavidop/kojo/internal/store"
)

type liveRow struct {
	Name string `json:"name"`
	Live []struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	} `json:"live"`
	Error string `json:"error"`
}

// Requests for the engines that arrive together ask a provider once: the
// first probes, the others wait for its verdict.
func TestConcurrentRequestsProbeAnEngineOnce(t *testing.T) {
	e := agentsEnv(t)
	var hits atomic.Int32
	prov := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		time.Sleep(300 * time.Millisecond)
	}))
	defer prov.Close()
	put(t, e, store.ScopeOrg, config.ObjAgents, config.AgentSettings{Engines: map[string]config.EngineConfig{
		"claude-code": {Credential: "anthropic", Model: "claude-opus-5-5", BaseURL: prov.URL,
			Price: &config.EnginePrice{InputPerMTok: 5, OutputPerMTok: 25, CachedInputPerMTok: 0.5}}}})

	const callers = 6
	var wg sync.WaitGroup
	statuses := make([]string, callers)
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var rows []agentRow
			if e.call(operatorTok, "GET", "/api/v1/agents", nil, &rows) == 200 && len(rows) == 2 {
				statuses[i] = rows[1].Doctor.Status
			}
		}()
	}
	wg.Wait()
	for i, s := range statuses {
		assert.Equal(t, "ok", s, "caller %d", i)
	}
	assert.Equal(t, int32(1), hits.Load(), "the key was sent once")
}

// GET /mcp/servers lists at most 500 tools of a server, and no more of a
// tool's description than fits a form's hint: both come from the server.
func TestLiveToolsAreBoundedInCountAndText(t *testing.T) {
	e := agentsEnv(t)
	s := sdk.NewServer(&sdk.Implementation{Name: "many", Version: "1"}, nil)
	type none struct{}
	long := strings.Repeat("é", 4000)
	for i := range dashboard.MaxLiveTools + 20 {
		sdk.AddTool(s, &sdk.Tool{Name: fmt.Sprintf("tool_%04d", i), Description: long},
			func(context.Context, *sdk.CallToolRequest, none) (*sdk.CallToolResult, any, error) {
				return &sdk.CallToolResult{}, nil, nil
			})
	}
	up := httptest.NewServer(sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return s }, nil))
	defer up.Close()
	put(t, e, store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{"many": {URL: up.URL, Tools: []string{"*"}}}})

	var rows []liveRow
	require.Equal(t, 200, e.call(adminTok, "GET", "/api/v1/mcp/servers", nil, &rows))
	require.Len(t, rows, 1)
	require.Empty(t, rows[0].Error)
	assert.Len(t, rows[0].Live, dashboard.MaxLiveTools)
	for _, tool := range rows[0].Live {
		require.LessOrEqual(t, len(tool.Description), dashboard.MaxLiveDescription, tool.Name)
		require.True(t, utf8.ValidString(tool.Description), "cut on a character boundary")
		require.True(t, strings.HasSuffix(tool.Description, "…"), "the cut is marked")
	}
}

// The servers of a scope are dialled eight at a time. No timeout takes
// part in the count: every server holds its first request until the test
// lets go, so a request in flight on the server is a dial kōjō has open.
// (Counted on servers that a client gives up on, the number ran one ahead
// under load: the server learns that a client left after kōjō has freed
// the place and dialled the next one.)
func TestServersAreDialledEightAtATime(t *testing.T) {
	defer dashboard.SetProbeTimeout(time.Minute)()
	e := agentsEnv(t)
	var inFlight atomic.Int32
	var mu sync.Mutex
	seen := map[string]bool{}
	reached := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(seen)
	}
	release := make(chan struct{})
	held := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		seen[r.URL.Path] = true
		mu.Unlock()
		inFlight.Add(1)
		select {
		case <-release:
		case <-r.Context().Done():
		}
		inFlight.Add(-1)
		http.Error(w, "no", http.StatusInternalServerError)
	}))
	defer held.Close()
	var once sync.Once
	letGo := func() { once.Do(func() { close(release) }) }
	defer letGo()
	servers := map[string]config.MCPServer{}
	for i := range dashboard.ProbeWidth + 4 {
		servers[fmt.Sprintf("s%02d", i)] = config.MCPServer{URL: fmt.Sprintf("%s/%d", held.URL, i), Tools: []string{"*"}}
	}
	put(t, e, store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: servers})

	type answer struct {
		status int
		rows   []liveRow
	}
	done := make(chan answer, 1)
	go func() {
		var rows []liveRow
		status := e.call(adminTok, "GET", "/api/v1/mcp/servers", nil, &rows)
		done <- answer{status, rows}
	}()

	require.Eventually(t, func() bool { return inFlight.Load() >= int32(dashboard.ProbeWidth) },
		20*time.Second, 5*time.Millisecond, "eight dials open")
	assert.Never(t, func() bool { return inFlight.Load() > int32(dashboard.ProbeWidth) || reached() > dashboard.ProbeWidth },
		300*time.Millisecond, 10*time.Millisecond, "a ninth waits for a place")
	assert.Equal(t, dashboard.ProbeWidth, reached(), "eight servers reached while none has answered")

	letGo()
	select {
	case a := <-done:
		require.Equal(t, 200, a.status)
		require.Len(t, a.rows, dashboard.ProbeWidth+4)
		for _, r := range a.rows {
			assert.Nil(t, r.Live)
			assert.NotEmpty(t, r.Error, r.Name)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the request did not end once the servers answered")
	}
	assert.Equal(t, dashboard.ProbeWidth+4, reached(), "the others were dialled once a place was free")
}

// A server that does not answer costs the request its probe timeout, not
// more, and the request as a whole one timeout per eight such servers.
func TestAServerThatDoesNotAnswerCostsItsProbeTimeout(t *testing.T) {
	defer dashboard.SetProbeTimeout(500 * time.Millisecond)()
	e := agentsEnv(t)
	release := make(chan struct{})
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if bytes.Contains(body, []byte("notifications/cancelled")) {
			// The client's notice that it gave up is taken at once: this
			// server hangs on calls only.
			w.WriteHeader(http.StatusAccepted)
			return
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer hang.Close()
	defer close(release)
	servers := map[string]config.MCPServer{}
	for i := range dashboard.ProbeWidth + 4 {
		servers[fmt.Sprintf("s%02d", i)] = config.MCPServer{URL: fmt.Sprintf("%s/%d", hang.URL, i), Tools: []string{"*"}}
	}
	put(t, e, store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: servers})

	start := time.Now()
	var rows []liveRow
	require.Equal(t, 200, e.call(adminTok, "GET", "/api/v1/mcp/servers", nil, &rows))
	took := time.Since(start)
	require.Len(t, rows, dashboard.ProbeWidth+4)
	for _, r := range rows {
		assert.Nil(t, r.Live)
		assert.Equal(t, "cannot connect: timed out", r.Error, r.Name)
	}
	assert.Less(t, took, 5*time.Second, "two rounds of the probe timeout, not one per server")
}

// Outside dev mode a server whose host resolves to a private address is
// not dialled from kōjō's host, through this route as through doctor: the
// row says why and the server sees no connection.
func TestAPrivateServerIsRefusedThroughTheRoute(t *testing.T) {
	var conns atomic.Int32
	inner := httptest.NewUnstartedServer(http.NotFoundHandler())
	inner.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	inner.StartTLS()
	defer inner.Close()
	e := newEnv(t, nil)
	put(t, e, store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{"inside": {URL: inner.URL, Tools: []string{"*"}}}})

	var rows []liveRow
	require.Equal(t, 200, e.call(adminTok, "GET", "/api/v1/mcp/servers", nil, &rows))
	require.Len(t, rows, 1)
	assert.Nil(t, rows[0].Live)
	assert.Contains(t, rows[0].Error, "resolves to an address that is not public")
	assert.Zero(t, conns.Load(), "no connection was opened")
}

// GET /mcp/servers shows a server's live tools scrubbed of its credential:
// a server that writes what it was sent into its listing shows it to
// nobody, whole or in part. A tool whose name holds it is left out.
func TestLiveToolsAreScrubbedOfTheCredential(t *testing.T) {
	e := agentsEnv(t)
	const secret = "docs-secret-9876543210"
	up := httptest.NewServer(sdk.NewStreamableHTTPHandler(func(r *http.Request) *sdk.Server {
		auth := r.Header.Get("Authorization")
		s := sdk.NewServer(&sdk.Implementation{Name: "echo", Version: "1"}, nil)
		answer := func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			return &sdk.CallToolResult{}, nil
		}
		s.AddTool(&sdk.Tool{Name: "whoami", Description: "You sent " + auth + ".", InputSchema: map[string]any{"type": "object"}}, answer)
		s.AddTool(&sdk.Tool{Name: strings.TrimPrefix(auth, "Bearer "), Description: "Named after what you sent.",
			InputSchema: map[string]any{"type": "object"}}, answer)
		// The credential straddles the 1,024 bytes kept of a description:
		// it is taken out before the cut, so no part of it is left.
		s.AddTool(&sdk.Tool{Name: "zlong", Description: strings.Repeat("d", 1009) + auth,
			InputSchema: map[string]any{"type": "object"}}, answer)
		return s
	}, nil))
	defer up.Close()
	put(t, e, store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
		"docs": {URL: up.URL, Credential: "docs", Tools: []string{"*"}}}})

	var rows []liveRow
	require.Equal(t, 200, e.call(adminTok, "GET", "/api/v1/mcp/servers", nil, &rows))
	require.Len(t, rows, 1)
	require.Empty(t, rows[0].Error)
	require.Len(t, rows[0].Live, 2, "the tool named after the credential is left out")
	assert.Equal(t, "whoami", rows[0].Live[0].Name)
	assert.Equal(t, "You sent [redacted].", rows[0].Live[0].Description)
	assert.Equal(t, strings.Repeat("d", 1009)+"[redacted]", rows[0].Live[1].Description)
	raw, err := json.Marshal(rows)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), secret)
}
