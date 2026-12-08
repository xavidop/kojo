package dashboard_test

import (
	"bytes"
	"context"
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

// The servers of a scope are dialled eight at a time, and a server that
// does not answer costs the request its probe timeout, not more.
func TestServersAreDialledEightAtATimeAndBounded(t *testing.T) {
	defer dashboard.SetProbeTimeout(500 * time.Millisecond)()
	e := agentsEnv(t)
	var inFlight, most atomic.Int32
	release := make(chan struct{})
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The body is read first: until then the server does not watch
		// the connection, and a client that gave up would still count.
		body, _ := io.ReadAll(r.Body)
		if bytes.Contains(body, []byte("notifications/cancelled")) {
			// The client's notice that it gave up is taken at once: this
			// server hangs on calls only.
			w.WriteHeader(http.StatusAccepted)
			return
		}
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			m := most.Load()
			if n <= m || most.CompareAndSwap(m, n) {
				break
			}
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
	assert.Equal(t, int32(dashboard.ProbeWidth), most.Load(), "eight at a time")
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
