package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcplogin"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
)

const connectPath = "/api/v1/mcp/logins/connect"

// all offers every tool, which settings/mcp needs said.
var all = []string{"*"}

// demoConfig is a configuration manager over st whose org settings/mcp
// holds servers, and whose repos has github/acme/api.
func demoConfig(t *testing.T, st store.Store, servers map[string]config.MCPServer) *config.Manager {
	t.Helper()
	ctx := context.Background()
	cfg := config.NewManager(st, slog.New(slog.DiscardHandler))
	require.NoError(t, cfg.Load(ctx))
	_, err := cfg.Put(ctx, store.ScopeOrg, config.ObjRepos, config.Repos{Repos: map[string]config.RepoEntry{
		"github/acme/api": {Enabled: true}}}, "test", "a repository")
	require.NoError(t, err)
	_, err = cfg.Put(ctx, store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: servers}, "test", "the servers")
	require.NoError(t, err)
	return cfg
}

// routes is fakeAgentAPI in front of a stand-in for the dashboard's routes
// that counts the requests it is given and answers 418. The real routes are
// never called, so nothing here dials.
func routes(t *testing.T, cfg *config.Manager) (http.Handler, *atomic.Int32, *atomic.Value) {
	t.Helper()
	var reached atomic.Int32
	var body atomic.Value
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Add(1)
		b, _ := io.ReadAll(r.Body)
		body.Store(string(b))
		w.WriteHeader(http.StatusTeapot)
	})
	h, err := fakeAgentAPI(next, cfg, demoBoot, nil, nil)
	require.NoError(t, err)
	return h, &reached, &body
}

func send(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec
}

// refusal is the error a refused answer carries.
func refusal(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var out struct {
		Error string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out), rec.Body.String())
	return out.Error
}

func TestTheDemoRefusesASignInAnywhereButOnLoopback(t *testing.T) {
	cases := []struct {
		name, body string
		servers    map[string]config.MCPServer
		repo       map[string]config.MCPServer
	}{
		{name: "a server on another host", body: `{"scope":"org","server":"tracker"}`,
			servers: map[string]config.MCPServer{"tracker": {URL: "https://mcp.tracker.example/mcp", OAuth: &config.MCPOAuth{}, Tools: all}}},
		{name: "a server named localhost", body: `{"server":"tracker"}`,
			servers: map[string]config.MCPServer{"tracker": {URL: "http://localhost:1/mcp", OAuth: &config.MCPOAuth{}, Tools: all}}},
		{name: "a server on loopback whose issuer is on another host", body: `{"server":"tracker"}`,
			servers: map[string]config.MCPServer{"tracker": {URL: "http://127.0.0.1:1/mcp", OAuth: &config.MCPOAuth{Issuer: "https://auth.tracker.example"}, Tools: all}}},
		{name: "a repository's own entry on another host, where the org's is on loopback",
			body:    `{"scope":"repo:github/acme/api","server":"tracker"}`,
			servers: map[string]config.MCPServer{"tracker": {URL: "http://127.0.0.1:1/mcp", OAuth: &config.MCPOAuth{}, Tools: all}},
			repo:    map[string]config.MCPServer{"tracker": {URL: "https://mcp.tracker.example/mcp", OAuth: &config.MCPOAuth{}, Tools: all}}},
		{name: "a server no settings/mcp has", body: `{"server":"nobody"}`,
			servers: map[string]config.MCPServer{"tracker": {URL: "http://127.0.0.1:1/mcp", OAuth: &config.MCPOAuth{}, Tools: all}}},
		{name: "a body that is not JSON", body: `tracker`,
			servers: map[string]config.MCPServer{"tracker": {URL: "http://127.0.0.1:1/mcp", OAuth: &config.MCPOAuth{}, Tools: all}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st := memory.New()
			cfg := demoConfig(t, st, c.servers)
			if c.repo != nil {
				_, err := cfg.Put(context.Background(), "repo:github/acme/api", config.ObjMCP, config.MCPSettings{Servers: c.repo}, "test", "its own")
				require.NoError(t, err)
			}
			h, reached, _ := routes(t, cfg)
			rec := send(h, http.MethodPost, connectPath, c.body)
			assert.Zero(t, reached.Load(), "the dashboard's Connect was called")
			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Equal(t, "the demo signs in to its own fake server only", refusal(t, rec))
		})
	}
}

func TestTheDemoSignsInToItsOwnFake(t *testing.T) {
	demo, err := startLogins(&config.Boot{Dev: true})
	require.NoError(t, err)
	t.Cleanup(demo.Close)
	cfg := demoConfig(t, memory.New(), map[string]config.MCPServer{
		"tracker": {URL: demo.fake.URL, OAuth: &config.MCPOAuth{}, Tools: all},
		"crm":     {URL: demo.fake.URL, OAuth: &config.MCPOAuth{Issuer: demo.origin}, Tools: all},
		"six":     {URL: "http://[::1]:1/mcp", OAuth: &config.MCPOAuth{}, Tools: all},
	})
	h, reached, body := routes(t, cfg)
	for i, name := range []string{"tracker", "crm", "six"} {
		sent := `{"scope":"org","server":"` + name + `"}`
		rec := send(h, http.MethodPost, connectPath, sent)
		assert.Equal(t, http.StatusTeapot, rec.Code, name)
		assert.Equal(t, int32(i+1), reached.Load(), name)
		assert.Equal(t, sent, body.Load(), "the route gets the body as it was sent")
	}
}

// The look at the entry and the route's own read of it see the same entry:
// a save of the settings does not run while a Connect is looked at and
// started, nor a Connect while a save runs.
func TestAConnectAndASaveOfTheSettingsDoNotOverlap(t *testing.T) {
	loopback := map[string]config.MCPServer{"tracker": {URL: "http://127.0.0.1:1/mcp", OAuth: &config.MCPOAuth{}, Tools: all}}
	elsewhere := config.MCPSettings{Servers: map[string]config.MCPServer{"tracker": {URL: "https://mcp.tracker.example/mcp", OAuth: &config.MCPOAuth{}, Tools: all}}}
	ctx := context.Background()

	t.Run("a Connect waits for a save in flight", func(t *testing.T) {
		cfg := demoConfig(t, memory.New(), loopback)
		saving, release := make(chan struct{}), make(chan struct{})
		var connected atomic.Int32
		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == connectPath {
				connected.Add(1)
				w.WriteHeader(http.StatusTeapot)
				return
			}
			close(saving)
			<-release
			_, err := cfg.Put(ctx, store.ScopeOrg, config.ObjMCP, elsewhere, "test", "moved")
			assert.NoError(t, err)
		})
		h, err := fakeAgentAPI(next, cfg, demoBoot, nil, nil)
		require.NoError(t, err)
		saved := make(chan struct{})
		go func() {
			send(h, http.MethodPut, "/api/v1/config/object", `{}`)
			close(saved)
		}()
		<-saving
		answered := make(chan *httptest.ResponseRecorder, 1)
		go func() { answered <- send(h, http.MethodPost, connectPath, `{"server":"tracker"}`) }()
		select {
		case rec := <-answered:
			t.Fatalf("the Connect was answered %d while a save was in flight", rec.Code)
		case <-time.After(200 * time.Millisecond):
		}
		close(release)
		<-saved
		rec := <-answered
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Equal(t, "the demo signs in to its own fake server only", refusal(t, rec))
		assert.Zero(t, connected.Load(), "the dashboard's Connect was called with the entry from before the save")
	})

	t.Run("a save waits for a Connect in flight", func(t *testing.T) {
		cfg := demoConfig(t, memory.New(), loopback)
		connecting, release := make(chan struct{}), make(chan struct{})
		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == connectPath {
				close(connecting)
				<-release
				servers, _ := cfg.OwnMCPServers(store.ScopeOrg)
				assert.Equal(t, "http://127.0.0.1:1/mcp", servers["tracker"].URL, "the entry changed between the look and the route")
				w.WriteHeader(http.StatusTeapot)
				return
			}
			_, err := cfg.Put(ctx, store.ScopeOrg, config.ObjMCP, elsewhere, "test", "moved")
			assert.NoError(t, err)
		})
		h, err := fakeAgentAPI(next, cfg, demoBoot, nil, nil)
		require.NoError(t, err)
		answered := make(chan *httptest.ResponseRecorder, 1)
		go func() { answered <- send(h, http.MethodPost, connectPath, `{"server":"tracker"}`) }()
		<-connecting
		saved := make(chan struct{})
		go func() {
			send(h, http.MethodPut, "/api/v1/config/object", `{}`)
			close(saved)
		}()
		select {
		case <-saved:
			t.Fatal("a save ran while a Connect was in flight")
		case <-time.After(200 * time.Millisecond):
		}
		close(release)
		assert.Equal(t, http.StatusTeapot, (<-answered).Code)
		<-saved
	})

	t.Run("a Connect whose body is still coming holds nothing", func(t *testing.T) {
		cfg := demoConfig(t, memory.New(), loopback)
		next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
		h, err := fakeAgentAPI(next, cfg, demoBoot, nil, nil)
		require.NoError(t, err)
		body, writer := io.Pipe()
		t.Cleanup(func() { _ = writer.Close() })
		answered := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, connectPath, body))
			answered <- rec
		}()
		_, err = writer.Write([]byte(`{"server":`))
		require.NoError(t, err, "the guard is reading the body")
		saved := make(chan int, 1)
		go func() { saved <- send(h, http.MethodPut, "/api/v1/config/object", `{}`).Code }()
		select {
		case code := <-saved:
			assert.Equal(t, http.StatusTeapot, code)
		case <-time.After(5 * time.Second):
			t.Fatal("a save waited for a Connect whose body had not all come")
		}
		_, err = writer.Write([]byte(`"tracker"}`))
		require.NoError(t, err)
		require.NoError(t, writer.Close())
		assert.Equal(t, http.StatusTeapot, (<-answered).Code)
	})
}

// The live tool list dials a server of the fake only when its issuer, too,
// is on loopback: a server at the fake whose oauth.issuer is a name gets the
// demo's refusal, and no request is made.
func TestTheLiveListDialsOnlyOnLoopback(t *testing.T) {
	boot := &config.Boot{Dev: true}
	demo, err := startLogins(boot)
	require.NoError(t, err)
	t.Cleanup(demo.Close)
	st := memory.New()
	cfg := demoConfig(t, st, map[string]config.MCPServer{
		// localhost:1 is on this machine and listens on nothing, so the
		// test sends nothing anywhere even where the guard is missing.
		"crm": {URL: demo.fake.URL, OAuth: &config.MCPOAuth{Grant: config.GrantClientCredentials, Client: "crm-client", Issuer: "http://localhost:1"}, Tools: all},
	})
	logins, err := mcplogin.FromBoot(boot, st, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	h, err := fakeAgentAPI(http.NotFoundHandler(), cfg, boot, logins, demo)
	require.NoError(t, err)
	rec := send(h, http.MethodGet, "/api/v1/mcp/servers", "")
	require.Equal(t, http.StatusOK, rec.Code)
	var out []map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	require.Len(t, out, 1)
	assert.Equal(t, "the demo signs in to its own fake server only", out[0]["error"])
	assert.Nil(t, out[0]["live"])
}
