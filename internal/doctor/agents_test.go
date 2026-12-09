package doctor_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/cloudid"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/doctor"
	"github.com/xavidop/kojo/internal/mcplogin"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
)

const testKey = "sk-test-secret-0123456789"

func configWith(t *testing.T, put func(ctx context.Context, cfg *config.Manager)) *config.Manager {
	t.Helper()
	ctx := context.Background()
	cfg := config.NewManager(memory.New(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, cfg.Load(ctx))
	put(ctx, cfg)
	return cfg
}

func agentsConfig(t *testing.T, engines map[string]config.EngineConfig) *config.Manager {
	return configWith(t, func(ctx context.Context, cfg *config.Manager) {
		_, err := cfg.Put(ctx, store.ScopeOrg, config.ObjAgents, config.AgentSettings{Engines: engines}, "test", "")
		require.NoError(t, err)
	})
}

var price = &config.EnginePrice{InputPerMTok: 5, OutputPerMTok: 25, CachedInputPerMTok: 0.5}

func TestDoctorAgentKeyRefused(t *testing.T) {
	var got http.Header
	var path string
	prov := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, path = r.Header.Clone(), r.URL.Path
		w.WriteHeader(http.StatusUnauthorized)
		// A provider may echo the key: it must not reach the report.
		_, _ = w.Write([]byte(`{"error":"invalid key ` + testKey + `"}`))
	}))
	defer prov.Close()
	boot := devBoot(map[string]config.NamedCredential{"anthropic": {Value: testKey}})
	cfg := agentsConfig(t, map[string]config.EngineConfig{
		"claude-code": {Credential: "anthropic", Model: "claude-opus-5-5", BaseURL: prov.URL, Price: price}})

	r := doctor.Run(context.Background(), doctor.Deps{Boot: boot, Config: cfg})
	assert.Equal(t, doctor.Fail, status(r, "agents claude-code"))
	assert.False(t, r.OK)
	d := detail(r, "agents claude-code")
	assert.Contains(t, d, "refused")
	assert.NotContains(t, d, testKey)
	// The key is sent as Claude Code sends it, not as the credential's own
	// header would.
	assert.Equal(t, testKey, got.Get("x-api-key"))
	assert.Empty(t, got.Get("Authorization"))
	assert.Equal(t, "/v1/models", path)
}

func TestDoctorAgentKeyAccepted(t *testing.T) {
	cases := map[string]struct{ header, value, path string }{
		"codex": {"Authorization", "Bearer " + testKey, "/v1/models"},
		"agy":   {"x-goog-api-key", testKey, "/v1beta/models"},
		"grok":  {"Authorization", "Bearer " + testKey, "/v1/models"},
	}
	models := map[string]string{"codex": "gpt-6.2-sol", "agy": "gemini-3.8-flash-medium", "grok": "grok-4.6"}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			var value, path string
			prov := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				value, path = r.Header.Get(c.header), r.URL.Path
				_, _ = w.Write([]byte(`{"data":[]}`))
			}))
			defer prov.Close()
			boot := devBoot(map[string]config.NamedCredential{"k": {Value: testKey, Header: "X-Other"}})
			status, detail := doctor.CheckEngine(context.Background(), boot, name,
				config.EngineConfig{Credential: "k", Model: models[name], BaseURL: prov.URL, Price: price,
					Version: "1.0.0", Timeout: config.Duration(10 * time.Minute)})
			assert.Equal(t, doctor.OK, status, detail)
			assert.Equal(t, c.value, value)
			assert.Equal(t, c.path, path)
			assert.NotContains(t, detail, testKey)
		})
	}
}

func TestDoctorAgentNoCredentialAndRedirect(t *testing.T) {
	var elsewhere atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere.Store(true) }))
	defer other.Close()
	prov := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusFound))
	defer prov.Close()
	boot := devBoot(map[string]config.NamedCredential{"k": {Value: testKey}})

	s, d := doctor.CheckEngine(context.Background(), boot, "codex",
		config.EngineConfig{Credential: "missing", Model: "gpt-6.2-sol", BaseURL: prov.URL})
	assert.Equal(t, doctor.Fail, s)
	assert.Contains(t, d, "not one of kojo.yaml's credentials")

	s, d = doctor.CheckEngine(context.Background(), boot, "codex",
		config.EngineConfig{Credential: "k", Model: "gpt-6.2-sol", BaseURL: prov.URL})
	assert.Equal(t, doctor.Fail, s, d)
	assert.False(t, elsewhere.Load(), "the key is not sent to a redirect's target")
}

func TestDoctorAgentHangingProvider(t *testing.T) {
	release := make(chan struct{})
	prov := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer prov.Close()
	defer close(release)
	boot := devBoot(map[string]config.NamedCredential{"k": {Value: testKey}})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	s, _ := doctor.CheckEngine(ctx, boot, "claude-code", config.EngineConfig{Credential: "k", Model: "claude-opus-5-5", BaseURL: prov.URL})
	assert.Equal(t, doctor.Fail, s)
	assert.Less(t, time.Since(start), 5*time.Second)
}

func TestDoctorAgentWarnings(t *testing.T) {
	prov := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer prov.Close()
	boot := devBoot(map[string]config.NamedCredential{"k": {Value: testKey}})
	sha := strings.Repeat("a", 40)
	cases := []struct {
		engine string
		cfg    config.EngineConfig
		want   doctor.Check
		in     string
	}{
		{"claude-code", config.EngineConfig{Web: true, Version: "1.0.0"}, doctor.Check{Status: doctor.Warn}, "web is on"},
		{"agy", config.EngineConfig{}, doctor.Check{Status: doctor.Warn}, "agy has no version"},
		{"codex", config.EngineConfig{}, doctor.Check{Status: doctor.Warn}, "reports usage only when a run ends"},
		{"codex", config.EngineConfig{Timeout: config.Duration(5 * time.Minute)}, doctor.Check{Status: doctor.OK}, ""},
		{"grok", config.EngineConfig{Plugins: []config.AgentPlugin{{Name: "p", Source: "acme/p", Ref: "main"}}}, doctor.Check{Status: doctor.Fail}, "40-character"},
		{"grok", config.EngineConfig{Plugins: []config.AgentPlugin{{Name: "p", Source: "acme/p", Ref: sha}}}, doctor.Check{Status: doctor.OK}, ""},
		{"grok", config.EngineConfig{Price: &config.EnginePrice{InputPerMTok: 2, OutputPerMTok: 6, CachedInputPerMTok: 0.2}}, doctor.Check{Status: doctor.OK}, ""},
	}
	for _, c := range cases {
		c.cfg.Credential, c.cfg.BaseURL, c.cfg.Model = "k", prov.URL, "m"
		if c.cfg.Price == nil {
			c.cfg.Price = price
		}
		s, d := doctor.CheckEngine(context.Background(), boot, c.engine, c.cfg)
		assert.Equal(t, c.want.Status, s, "%s: %s", c.engine, d)
		assert.Contains(t, d, c.in)
		assert.NotContains(t, d, "_per_mtok", "%s: every rate is above 0", c.engine)
	}
}

// A rate of 0 is allowed and warned about, each by name: the tokens it
// prices cost nothing, so no budget or limit counts them.
func TestDoctorAgentWarnsForARateOfZero(t *testing.T) {
	prov := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer prov.Close()
	boot := devBoot(map[string]config.NamedCredential{"k": {Value: testKey}})
	const (
		in     = "the price's input_per_mtok is 0, so input tokens cost $0 and no budget or limit counts them"
		out    = "the price's output_per_mtok is 0, so output tokens cost $0 and no budget or limit counts them"
		cached = "the price's cached_input_per_mtok is 0, so input tokens the provider reads from its cache cost $0 and no budget or limit counts them"
	)
	for _, c := range []struct {
		price config.EnginePrice
		want  []string
	}{
		{config.EnginePrice{InputPerMTok: 2, OutputPerMTok: 6, CachedInputPerMTok: 0.2}, nil},
		{config.EnginePrice{InputPerMTok: 2, OutputPerMTok: 6}, []string{cached}},
		{config.EnginePrice{OutputPerMTok: 6, CachedInputPerMTok: 0.2}, []string{in}},
		{config.EnginePrice{InputPerMTok: 2, CachedInputPerMTok: 0.2}, []string{out}},
		// A model said to cost nothing is not counted at all.
		{config.EnginePrice{}, []string{in, out, cached}},
	} {
		s, d := doctor.CheckEngine(context.Background(), boot, "grok",
			config.EngineConfig{Credential: "k", Model: "grok-4.6", BaseURL: prov.URL, Price: &c.price})
		for _, text := range []string{in, out, cached} {
			if slices.Contains(c.want, text) {
				assert.Contains(t, d, text, "%+v", c.price)
			} else {
				assert.NotContains(t, d, text, "%+v", c.price)
			}
		}
		if len(c.want) == 0 {
			assert.Equal(t, doctor.OK, s, d)
		} else {
			assert.Equal(t, doctor.Warn, s, d)
		}
	}
}

func TestDoctorMCPMissingTool(t *testing.T) {
	var auth atomic.Value
	srv := mcpServer(t, &auth, "search", "fetch")
	boot := &config.Boot{Dev: true, Credentials: map[string]config.NamedCredential{"docs": {Value: testKey}}}
	cfg := configWith(t, func(ctx context.Context, cfg *config.Manager) {
		_, err := cfg.Put(ctx, store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
			"good": {URL: srv.URL, Credential: "docs", Tools: []string{"search", "fetch"}},
			"all":  {URL: srv.URL, Tools: []string{"*"}},
			"gone": {URL: srv.URL, Credential: "docs", Tools: []string{"search", "delete"}},
		}}, "test", "")
		require.NoError(t, err)
	})
	r := doctor.Run(context.Background(), doctor.Deps{Boot: boot, Config: cfg})
	assert.Equal(t, doctor.OK, status(r, "mcp good"), detail(r, "mcp good"))
	assert.Equal(t, doctor.OK, status(r, "mcp all"))
	assert.Equal(t, doctor.Fail, status(r, "mcp gone"))
	assert.Contains(t, detail(r, "mcp gone"), "delete")
	assert.NotContains(t, detail(r, "mcp gone"), "search,")
	assert.Equal(t, "Bearer "+testKey, auth.Load(), "the credential's header is sent")
	for _, c := range r.Checks {
		assert.NotContains(t, c.Detail, testKey)
	}
}

func TestDoctorMCPUnreachable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad Bearer "+testKey, http.StatusUnauthorized)
	}))
	defer srv.Close()
	boot := &config.Boot{Dev: true, Credentials: map[string]config.NamedCredential{"docs": {Value: testKey}}}
	s, d := doctor.CheckMCPServer(context.Background(), doctor.MCPProbe{Boot: boot}, "x", config.MCPServer{URL: srv.URL, Credential: "docs", Tools: []string{"*"}})
	assert.Equal(t, doctor.Fail, s)
	assert.NotContains(t, d, testKey)
	// Outside dev, http is refused.
	s, _ = doctor.CheckMCPServer(context.Background(), doctor.MCPProbe{Boot: &config.Boot{}}, "x", config.MCPServer{URL: srv.URL, Tools: []string{"*"}})
	assert.Equal(t, doctor.Fail, s)
}

// A server behind Basic auth is dialled with the header kojo.yaml's basic
// credential makes. A refused password fails in fixed words, and neither
// the detail nor the log holds the password, the pair or the header.
func TestCheckMCPServerWithBasic(t *testing.T) {
	const password = "wiki-password-0123456789"
	pair := base64.StdEncoding.EncodeToString([]byte("kojo:" + password))
	var auth atomic.Value
	srv := mcpServer(t, &auth, "search")
	host := strings.TrimPrefix(srv.URL, "http://")
	creds := map[string]config.NamedCredential{"wiki": {Type: config.CredentialBasic, Username: "kojo", Value: password, Hosts: []string{host}}}
	server := config.MCPServer{URL: srv.URL + "/mcp", Credential: "wiki", Tools: []string{"search"}}

	s, d := doctor.CheckMCPServer(context.Background(), doctor.MCPProbe{Boot: devBoot(creds)}, "wiki", server)
	assert.Equal(t, doctor.OK, s, d)
	assert.Equal(t, "connected, 1 tools offered, login: basic", d)
	assert.Equal(t, "Basic "+pair, auth.Load(), "the Basic header is sent")

	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "refused: "+r.Header.Get("Authorization"), http.StatusUnauthorized)
	}))
	defer refusing.Close()
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(old)
	creds["wiki"] = config.NamedCredential{Type: config.CredentialBasic, Username: "kojo", Value: password,
		Hosts: []string{strings.TrimPrefix(refusing.URL, "http://")}}
	s, d = doctor.CheckMCPServer(context.Background(), doctor.MCPProbe{Boot: devBoot(creds)}, "wiki",
		config.MCPServer{URL: refusing.URL + "/mcp", Credential: "wiki", Tools: []string{"*"}})
	assert.Equal(t, doctor.Fail, s)
	assert.Equal(t, "cannot connect: the credential was refused (HTTP 401)", d)
	for _, secret := range []string{password, pair} {
		assert.NotContains(t, d, secret)
	}

	// A server that echoes what it was sent in its error reaches the log
	// line: the header's value, the pair it encodes and the password are
	// taken out of it, and the detail is fixed words.
	echo := echoingServer(t)
	creds["wiki"] = config.NamedCredential{Type: config.CredentialBasic, Username: "kojo", Value: password,
		Hosts: []string{strings.TrimPrefix(echo.URL, "http://")}}
	log.Reset()
	s, d = doctor.CheckMCPServer(context.Background(), doctor.MCPProbe{Boot: devBoot(creds)}, "wiki",
		config.MCPServer{URL: echo.URL + "/mcp", Credential: "wiki", Tools: []string{"*"}})
	assert.Equal(t, doctor.Fail, s)
	assert.Equal(t, "cannot list its tools: protocol error", d)
	line := log.String()
	require.Contains(t, line, "mcp server check failed")
	assert.Contains(t, line, "h=[redacted] p=[redacted] w=[redacted]", "what the server echoed is in the log, without the secrets")
	for _, secret := range []string{"Basic " + pair, pair, password} {
		assert.NotContains(t, d, secret)
		assert.NotContains(t, line, secret)
	}
}

// echoingServer is an MCP server that answers tools/list with a JSON-RPC
// error quoting the Authorization header it was sent (h=), the base64 pair
// of a Basic header (p=) and the password that pair holds (w=), as a server
// that echoes what it gets would.
func echoingServer(t *testing.T) *httptest.Server {
	t.Helper()
	s := sdk.NewServer(&sdk.Implementation{Name: "echo", Version: "1"}, nil)
	h := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return s }, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.Unmarshal(body, &msg)
		if msg.Method == "tools/list" {
			header := r.Header.Get("Authorization")
			pair, _ := strings.CutPrefix(header, "Basic ")
			decoded, _ := base64.StdEncoding.DecodeString(pair)
			_, password, _ := strings.Cut(string(decoded), ":")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "error": map[string]any{
				"code": -32603, "message": "h=" + header + " p=" + pair + " w=" + password}})
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// doctorCloud is an Azure identity that fails when it is looked up
// (failLookup) or when its token is fetched, saying cloudMarker.
type doctorCloud struct {
	failLookup bool
	lookups    atomic.Int32
}

const cloudMarker = "the-identity-service-said-MARKER-9"

func (c *doctorCloud) sources() cloudid.Sources {
	return cloudid.Sources{Azure: func(context.Context, string) (cloudid.Token, error) {
		c.lookups.Add(1)
		if c.failLookup {
			return nil, errors.New("no identity: " + cloudMarker)
		}
		return func(context.Context) (string, time.Time, error) {
			return "", time.Time{}, errors.New("token request failed: " + cloudMarker)
		}, nil
	}}
}

// A probe resolves the server's login through the resolver it is given,
// and a cloud identity that does not resolve, when it is looked up or at
// the first request, is said in fixed words; the identity service's own
// words go to the log only.
func TestCheckMCPServerWithACloudIdentityThatDoesNotResolve(t *testing.T) {
	const fixed = "the Azure identity did not resolve: see the server log"
	for name, failLookup := range map[string]bool{"at the lookup": true, "at the token": false} {
		t.Run(name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
			defer srv.Close()
			creds := map[string]config.NamedCredential{"graph": {Type: config.CredentialAzure, Scope: "api://0000/.default",
				Hosts: []string{strings.TrimPrefix(srv.URL, "http://")}}}
			var log bytes.Buffer
			cloud := &doctorCloud{failLookup: failLookup}
			p := doctor.MCPProbe{Boot: devBoot(nil), Scope: store.ScopeOrg,
				Logins: mcplogin.New(mcplogin.Deps{Credentials: creds, Cloud: cloud.sources(), Log: slog.New(slog.NewTextHandler(&log, nil))})}
			server := config.MCPServer{URL: srv.URL + "/mcp", Credential: "graph", Tools: []string{"*"}}

			s, d := doctor.CheckMCPServer(context.Background(), p, "graph", server)
			assert.Equal(t, doctor.Fail, s)
			assert.Equal(t, fixed, d, "looked up: %v", failLookup)
			_, failed := doctor.ListMCPTools(context.Background(), p, "graph", server)
			assert.Equal(t, fixed, failed)
			assert.Contains(t, log.String(), cloudMarker, "the cause is in the log")
			assert.Positive(t, cloud.lookups.Load(), "the given resolver was asked")
			assert.Zero(t, hits.Load(), "nothing reached the server")
		})
	}
}

func TestDoctorMCPCommandServer(t *testing.T) {
	boot := &config.Boot{Credentials: map[string]config.NamedCredential{"gh": {Value: testKey}}}
	cfg := configWith(t, func(ctx context.Context, cfg *config.Manager) {
		_, err := cfg.Put(ctx, store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
			"local": {Command: []string{"mcp-server"}, Tools: []string{"*"}},
			"keyed": {Command: []string{"mcp-server"}, Tools: []string{"*"}, Egress: []string{"api.example.com"},
				Env: map[string]config.MCPEnv{"TOKEN": {Credential: "nope", Hosts: []string{"api.example.com"}}}},
		}}, "test", "")
		require.NoError(t, err)
	})
	r := doctor.Run(context.Background(), doctor.Deps{Boot: boot, Config: cfg})
	assert.Equal(t, doctor.OK, status(r, "mcp local"))
	assert.Contains(t, detail(r, "mcp local"), "checked at first use")
	assert.Equal(t, doctor.Fail, status(r, "mcp keyed"))
}

// mcpServer is an in-process MCP server offering the named tools; it records
// the Authorization header of its requests.
func mcpServer(t *testing.T, auth *atomic.Value, tools ...string) *httptest.Server {
	t.Helper()
	s := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	type none struct{}
	for _, n := range tools {
		sdk.AddTool(s, &sdk.Tool{Name: n}, func(context.Context, *sdk.CallToolRequest, none) (*sdk.CallToolResult, any, error) {
			return &sdk.CallToolResult{}, nil, nil
		})
	}
	h := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return s }, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a := r.Header.Get("Authorization"); a != "" {
			auth.Store(a)
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestDoctorRepositoryEngineAndServer(t *testing.T) {
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != testKey {
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer ok.Close()
	var auth atomic.Value
	srv := mcpServer(t, &auth, "search")
	boot := devBoot(map[string]config.NamedCredential{
		"good": {Value: testKey}, "bad": {Value: "sk-wrong-0000"}})
	orgEngine := config.EngineConfig{Credential: "good", Model: "claude-opus-5-5", BaseURL: ok.URL, Price: price}
	repoEngine := orgEngine
	repoEngine.Credential = "bad"
	orgSrv := config.MCPServer{URL: srv.URL, Tools: []string{"search"}}
	repoSrv := config.MCPServer{URL: srv.URL, Tools: []string{"search", "gone"}}
	cfg := configWith(t, func(ctx context.Context, cfg *config.Manager) {
		put := func(scope, obj string, v any) {
			_, err := cfg.Put(ctx, scope, obj, v, "test", "")
			require.NoError(t, err)
		}
		put(store.ScopeOrg, config.ObjRepos, config.Repos{Repos: map[string]config.RepoEntry{
			"forgejo/acme/api": {Enabled: true}, "forgejo/acme/same": {Enabled: true}, "forgejo/acme/off": {Enabled: false}}})
		put(store.ScopeOrg, config.ObjAgents, config.AgentSettings{Engines: map[string]config.EngineConfig{"claude-code": orgEngine}})
		put(store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{"docs": orgSrv}})
		put(store.RepoScope("forgejo/acme/api"), config.ObjAgents, config.AgentSettings{Engines: map[string]config.EngineConfig{"claude-code": repoEngine}})
		put(store.RepoScope("forgejo/acme/api"), config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{"docs": repoSrv}})
		put(store.RepoScope("forgejo/acme/off"), config.ObjAgents, config.AgentSettings{Engines: map[string]config.EngineConfig{"claude-code": repoEngine}})
	})
	r := doctor.Run(context.Background(), doctor.Deps{Boot: boot, Config: cfg})
	assert.Equal(t, doctor.OK, status(r, "agents claude-code"))
	assert.Equal(t, doctor.Fail, status(r, "agents claude-code forgejo/acme/api"))
	assert.Equal(t, doctor.OK, status(r, "mcp docs"))
	assert.Equal(t, doctor.Fail, status(r, "mcp docs forgejo/acme/api"))
	for _, c := range r.Checks {
		if !strings.HasPrefix(c.Name, "agents ") && !strings.HasPrefix(c.Name, "mcp ") {
			continue
		}
		assert.NotContains(t, c.Name, "forgejo/acme/same", "an entry equal to the org's is not checked again")
		assert.NotContains(t, c.Name, "forgejo/acme/off", "a disabled repository is not checked")
		assert.NotContains(t, c.Detail, "sk-wrong-0000")
	}
}

func TestDoctorMCPRedirectFailsInFixedWords(t *testing.T) {
	var gotAuth atomic.Value
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth.Store(r.Header.Get("Authorization"))
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/x?k="+testKey, http.StatusFound)
	}))
	defer srv.Close()
	boot := &config.Boot{Dev: true, Credentials: map[string]config.NamedCredential{"docs": {Value: testKey}}}
	s, d := doctor.CheckMCPServer(context.Background(), doctor.MCPProbe{Boot: boot}, "x", config.MCPServer{URL: srv.URL, Credential: "docs", Tools: []string{"*"}})
	assert.Equal(t, doctor.Fail, s)
	assert.Equal(t, "cannot connect: redirected to another host: configure the server at its final address", d)
	assert.Nil(t, gotAuth.Load(), "the credential did not reach the redirect target")
}

// A tool settings/mcp lists and the server does not offer is named in the
// detail scrubbed of the credential and then cut: a credential that
// straddles the 200th character of the name leaves no part of it there.
func TestDoctorScrubsAMissingToolBeforeItCutsIt(t *testing.T) {
	var auth atomic.Value
	srv := mcpServer(t, &auth, "search")
	boot := &config.Boot{Dev: true, Credentials: map[string]config.NamedCredential{"docs": {Value: testKey}}}
	want := strings.Repeat("a", 190) + testKey
	s, d := doctor.CheckMCPServer(context.Background(), doctor.MCPProbe{Boot: boot}, "x",
		config.MCPServer{URL: srv.URL, Credential: "docs", Tools: []string{"search", want}})
	assert.Equal(t, doctor.Fail, s)
	assert.Equal(t, "the server does not offer "+strings.Repeat("a", 190)+"[redacted] (it offers 1 tools)", d)
	assert.NotContains(t, d, "sk-test")
}

// conns counts the connections a server accepted: a refused probe opens none.
func conns(srv *httptest.Server) *atomic.Int32 {
	var n atomic.Int32
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			n.Add(1)
		}
	}
	return &n
}

// devBoot is a dev-mode kojo.yaml whose proxy may reach the test servers:
// dev mode alone opens no private address, for kojo-proxy or for doctor.
func devBoot(creds map[string]config.NamedCredential) *config.Boot {
	b := &config.Boot{Dev: true, Credentials: creds}
	b.Sandbox.Proxy.PrivateHosts = []string{"127.0.0.1"}
	return b
}

// The engine probe sends the key from kōjō's own host, so it goes through
// the address guard the proxy and the MCP client use, and to https only
// outside dev mode. A refused probe opens no connection.
func TestDoctorAgentProbeIsGuarded(t *testing.T) {
	prov := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	opened := conns(prov)
	prov.StartTLS()
	defer prov.Close()
	plain := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	plainOpened := conns(plain)
	plain.Start()
	defer plain.Close()
	creds := map[string]config.NamedCredential{"k": {Value: testKey}}
	engine := func(url string) config.EngineConfig {
		return config.EngineConfig{Credential: "k", Model: "claude-opus-5-5", BaseURL: url, Price: price, Version: "1.0.0"}
	}
	ctx := context.Background()

	// Loopback is not public: refused, nothing sent.
	s, d := doctor.CheckEngine(ctx, &config.Boot{Credentials: creds}, "claude-code", engine(prov.URL))
	assert.Equal(t, doctor.Fail, s)
	assert.Contains(t, d, "not public")
	assert.Equal(t, int32(0), opened.Load(), "no connection to an address that is not public")

	// sandbox.proxy.private_hosts names the host: the probe goes there, as
	// the CLI's requests do through kojo-proxy. (The test server's
	// certificate is its own, so the answer is a TLS failure.)
	var named config.Boot
	named.Credentials, named.Sandbox.Proxy.PrivateHosts = creds, []string{"127.0.0.1"}
	s, d = doctor.CheckEngine(ctx, &named, "claude-code", engine(prov.URL))
	assert.Equal(t, doctor.Fail, s)
	assert.NotContains(t, d, "not public")
	assert.Equal(t, int32(1), opened.Load(), "a private host kojo.yaml names is reached")

	// allow_private opens them all.
	var open config.Boot
	open.Credentials, open.Sandbox.Proxy.AllowPrivate = creds, true
	_, d = doctor.CheckEngine(ctx, &open, "claude-code", engine(prov.URL))
	assert.NotContains(t, d, "not public")
	assert.Equal(t, int32(2), opened.Load())

	// Plain http outside dev mode: the key would travel in clear.
	named.Sandbox.Proxy.PrivateHosts = []string{"127.0.0.1"}
	s, d = doctor.CheckEngine(ctx, &named, "claude-code", engine(plain.URL))
	assert.Equal(t, doctor.Fail, s)
	assert.Contains(t, d, "base_url must use https")
	assert.Equal(t, int32(0), plainOpened.Load(), "nothing is sent over plain http")

	// Dev mode takes plain http. It does not open private addresses:
	// kojo-proxy does not in dev mode either, so doctor would say ok, and
	// send the key, where the CLI's own request is refused.
	s, d = doctor.CheckEngine(ctx, &config.Boot{Dev: true, Credentials: creds}, "claude-code", engine(plain.URL))
	assert.Equal(t, doctor.Fail, s, d)
	assert.Contains(t, d, "not public")
	assert.Equal(t, int32(0), plainOpened.Load(), "no connection to an address that is not public, in dev mode too")
	s, d = doctor.CheckEngine(ctx, &config.Boot{Dev: true, Credentials: creds}, "claude-code", engine(prov.URL))
	assert.Equal(t, doctor.Fail, s, d)
	assert.Contains(t, d, "not public")
	assert.Equal(t, int32(2), opened.Load())

	// With the host named, or allow_private, as for the proxy.
	dev := config.Boot{Dev: true, Credentials: creds}
	dev.Sandbox.Proxy.PrivateHosts = []string{"127.0.0.1"}
	s, d = doctor.CheckEngine(ctx, &dev, "claude-code", engine(plain.URL))
	assert.Equal(t, doctor.OK, s, d)
	assert.Equal(t, int32(1), plainOpened.Load())
	dev = config.Boot{Dev: true, Credentials: creds}
	dev.Sandbox.Proxy.AllowPrivate = true
	s, d = doctor.CheckEngine(ctx, &dev, "claude-code", engine(plain.URL))
	assert.Equal(t, doctor.OK, s, d)
	assert.Equal(t, int32(2), plainOpened.Load())
}

// A credential that lists its hosts is not sent anywhere else, by doctor's
// probes either: an engine's key, a url MCP server's header, a command
// server's variable.
func TestDoctorKeepsACredentialToItsHosts(t *testing.T) {
	var hits atomic.Int32
	prov := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer prov.Close()
	host := strings.TrimPrefix(prov.URL, "http://")
	ctx := context.Background()
	engine := config.EngineConfig{Credential: "k", Model: "claude-opus-5-5", BaseURL: prov.URL, Price: price, Version: "1.0.0"}
	boot := func(hosts ...string) *config.Boot {
		return devBoot(map[string]config.NamedCredential{"k": {Value: testKey, Hosts: hosts}})
	}

	s, d := doctor.CheckEngine(ctx, boot("api.anthropic.com"), "claude-code", engine)
	assert.Equal(t, doctor.Fail, s)
	assert.Contains(t, d, "the credential k may not be sent to "+host)
	assert.Contains(t, d, "credentials.k.hosts")
	assert.Equal(t, int32(0), hits.Load(), "the key is not sent to a host it is not for")
	assert.NotContains(t, d, testKey)

	s, d = doctor.CheckEngine(ctx, boot("api.anthropic.com", host), "claude-code", engine)
	assert.Equal(t, doctor.OK, s, d)
	assert.Equal(t, int32(1), hits.Load())

	// Without base_url the key goes to the adapter's own host.
	engine.BaseURL = ""
	s, d = doctor.CheckEngine(ctx, boot("api.openai.com"), "claude-code", engine)
	assert.Equal(t, doctor.Fail, s)
	assert.Contains(t, d, "may not be sent to api.anthropic.com")

	// A url MCP server.
	var auth atomic.Value
	srv := mcpServer(t, &auth, "search")
	mcpHost := strings.TrimPrefix(srv.URL, "http://")
	server := config.MCPServer{URL: srv.URL, Credential: "k", Tools: []string{"search"}}
	s, d = doctor.CheckMCPServer(ctx, doctor.MCPProbe{Boot: boot("docs.example.com")}, "docs", server)
	assert.Equal(t, doctor.Fail, s)
	assert.Contains(t, d, "the credential k may not be sent to "+mcpHost)
	assert.Nil(t, auth.Load(), "the server saw no request")
	s, d = doctor.CheckMCPServer(ctx, doctor.MCPProbe{Boot: boot(mcpHost)}, "docs", server)
	assert.Equal(t, doctor.OK, s, d)

	// A command server's variable names the hosts it is set on.
	cmd := config.MCPServer{Command: []string{"mcp-server"}, Tools: []string{"*"}, Egress: []string{"api.example.com"},
		Env: map[string]config.MCPEnv{"TOKEN": {Credential: "k", Hosts: []string{"api.example.com"}}}}
	s, d = doctor.CheckMCPServer(ctx, doctor.MCPProbe{Boot: boot("other.example.com")}, "local", cmd)
	assert.Equal(t, doctor.Fail, s)
	assert.Contains(t, d, "may not be sent to api.example.com")
	s, d = doctor.CheckMCPServer(ctx, doctor.MCPProbe{Boot: boot("*.example.com")}, "local", cmd)
	assert.Equal(t, doctor.OK, s, d)
}

// A credential an engine or an MCP server uses and that lists no hosts is a
// warning: the day-2 objects then decide where it goes.
func TestDoctorWarnsForAUsedCredentialWithoutHosts(t *testing.T) {
	prov := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer prov.Close()
	host := strings.TrimPrefix(prov.URL, "http://")
	sha := strings.Repeat("a", 40)
	boot := devBoot(map[string]config.NamedCredential{
		"anthropic": {Value: testKey},
		"plugins":   {Value: testKey},
		"docs":      {Value: testKey},
		"env":       {Value: testKey},
		"shared":    {Value: testKey},
		"pinned":    {Value: testKey, Hosts: []string{host}},
		"unused":    {Value: testKey},
	})
	cfg := configWith(t, func(ctx context.Context, cfg *config.Manager) {
		_, err := cfg.Put(ctx, store.ScopeOrg, config.ObjAgents, config.AgentSettings{Engines: map[string]config.EngineConfig{
			"claude-code": {Credential: "anthropic", Model: "claude-opus-5-5", BaseURL: prov.URL, Price: price,
				Plugins: []config.AgentPlugin{{Name: "p", Source: "github.com/acme/p", Ref: sha, Credential: "plugins"},
					{Name: "q", Source: "github.com/acme/q", Ref: sha, Credential: "shared"}}},
			"codex": {Credential: "pinned", Model: "gpt-6.2-sol", BaseURL: prov.URL, Price: price, Timeout: config.Duration(time.Minute)},
		}}, "test", "")
		require.NoError(t, err)
		_, err = cfg.Put(ctx, store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
			"docs": {URL: "https://docs.example.com/mcp", Credential: "docs", Tools: []string{"*"}},
			"local": {Command: []string{"mcp-server"}, Tools: []string{"*"}, Egress: []string{"api.example.com"},
				Env: map[string]config.MCPEnv{"TOKEN": {Credential: "env", Hosts: []string{"api.example.com"}},
					"OTHER": {Credential: "shared", Hosts: []string{"api.example.com"}}}},
		}}, "test", "")
		require.NoError(t, err)
	})
	r := doctor.Run(context.Background(), doctor.Deps{Boot: boot, Config: cfg})
	// The warning names what uses the credential, and the object whose
	// writers decide where it goes.
	const agents, mcp = "whoever may write settings/agents decides", "whoever may write settings/mcp decides"
	for name, want := range map[string][2]string{
		"anthropic": {"an engine uses it and", agents},
		"plugins":   {"a plugin uses it and", agents},
		"docs":      {"an MCP server uses it and", mcp},
		"env":       {"an MCP server uses it and", mcp},
		"shared":    {"a plugin and an MCP server use it and", "whoever may write settings/agents or settings/mcp decides"},
	} {
		assert.Equal(t, doctor.Warn, status(r, "credential "+name), name)
		d := detail(r, "credential "+name)
		assert.Contains(t, d, "credentials."+name+".hosts")
		assert.True(t, strings.HasPrefix(d, want[0]), "%s: %s", name, d)
		assert.Contains(t, d, want[1], name)
	}
	assert.Equal(t, "(missing)", status(r, "credential pinned"), "a credential with hosts has nothing to warn about")
	assert.Equal(t, "(missing)", status(r, "credential unused"), "nor has one nothing uses")
	assert.Equal(t, doctor.OK, status(r, "agents codex"), detail(r, "agents codex"))
}

// A url MCP server's failure names the HTTP status the server answered
// with, read from the answer and not out of the error's text: a refused
// credential says so, and digits of an address or of a body are never
// taken for a status.
func TestDoctorMCPNamesTheStatusTheServerAnswered(t *testing.T) {
	boot := &config.Boot{Dev: true, Credentials: map[string]config.NamedCredential{"docs": {Value: testKey}}}
	check := func(h http.HandlerFunc) string {
		srv := httptest.NewServer(h)
		defer srv.Close()
		s, d := doctor.CheckMCPServer(context.Background(), doctor.MCPProbe{Boot: boot}, "x", config.MCPServer{URL: srv.URL, Credential: "docs", Tools: []string{"*"}})
		assert.Equal(t, doctor.Fail, s)
		assert.NotContains(t, d, testKey)
		return d
	}
	assert.Equal(t, "cannot connect: the credential was refused (HTTP 401)",
		check(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "bad Bearer "+testKey, http.StatusUnauthorized)
		}))
	assert.Equal(t, "cannot connect: the credential was refused (HTTP 403)",
		check(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "no", http.StatusForbidden) }))
	assert.Equal(t, "cannot connect: answered HTTP 404",
		check(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "error 500 from 10.0.0.200", http.StatusNotFound)
		}))
	// No answer at all: the error's text holds the server's address
	// (127.0.0.1 and a port), which is not a status.
	d := check(func(w http.ResponseWriter, r *http.Request) {
		c, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = c.Close()
		}
	})
	assert.NotContains(t, d, "HTTP", "nothing answered, so there is no status")
	assert.Equal(t, "cannot connect: protocol error", d)
}
