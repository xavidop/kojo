//go:build integration

package app_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/app"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcpclient"
	"github.com/xavidop/kojo/internal/mcplogin"
	"github.com/xavidop/kojo/internal/mcplogin/mcplogintest"
	"github.com/xavidop/kojo/internal/store"
)

// sharedPublicURL is server.public_url of both servers. Nothing listens
// there: requests go straight to each server's handler with its host, so
// dev mode's local admin is the person on both, and the redirect address
// the fake sends the browser to is the same for both.
const sharedPublicURL = "http://localhost:7380"

// twoServers is two kōjō servers, each an App built from its own kojo.yaml,
// on one schema of the database KOJO_TEST_DATABASE_URL names.
type twoServers struct {
	a, b *server
}

// server is one App and its HTTP handler.
type server struct {
	name string
	app  *app.App
	h    http.Handler
}

// newTwoServers builds A, which migrates a schema of its own in the
// database at dbURL, puts settings/mcp (tracker at the fake, signing in
// with oauth: {}) through A, then builds B on the same schema, which loads
// it at its start.
func newTwoServers(t *testing.T, dbURL string, fake *mcplogintest.Server) twoServers {
	t.Helper()
	ctx := context.Background()
	schema := "kojo_test_" + store.NewID("s")[2:]
	admin, err := pgx.Connect(ctx, dbURL)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	_, err = admin.Exec(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	sep := "?"
	if strings.Contains(dbURL, "?") {
		sep = "&"
	}
	env := map[string]string{
		"KOJO_DATABASE_URL": dbURL + sep + "search_path=" + schema + ",public",
		// The same secrets.key on both: either opens what the other sealed.
		"KOJO_SECRETS_KEY": strings.Repeat("two-servers-", 4),
	}
	recordings := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(recordings, "r.yaml"), []byte("- purpose: orchestrator\n  turns:\n    - text: ok\n"), 0o644))
	doc := `
dev: true
server: { public_url: "` + sharedPublicURL + `" }
database: { url: "${KOJO_DATABASE_URL}", max_conns: 8 }
secrets: { key: "${KOJO_SECRETS_KEY}" }
models: { recordings: "` + recordings + `", tiers: { fast: { provider: mock, model: replay }, strong: { provider: mock, model: replay } } }
sandbox: { driver: fake }
`
	build := func(name string) *server {
		t.Helper()
		boot, err := config.Parse([]byte(doc), func(k string) (string, bool) { v, ok := env[k]; return v, ok })
		require.NoError(t, err)
		a, err := app.Build(ctx, boot, app.Options{Migrate: true, NoSurfaces: true, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		require.NoError(t, err)
		t.Cleanup(a.Close)
		hctx, cancel := context.WithCancel(ctx)
		t.Cleanup(cancel)
		h, err := a.Handler(hctx)
		require.NoError(t, err)
		return &server{name: name, app: a, h: h}
	}

	s := twoServers{a: build("A")}
	_, err = s.a.app.Config.Put(ctx, store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
		"tracker": {URL: fake.URL, OAuth: &config.MCPOAuth{}, Tools: []string{"*"}},
	}}, "test", "")
	require.NoError(t, err)
	s.b = build("B")
	for _, srv := range []*server{s.a, s.b} {
		_, ok := srv.entry()
		require.True(t, ok, "server %s has tracker in settings/mcp", srv.name)
	}
	return s
}

// entry is the org's tracker as the server's settings/mcp has it.
func (s *server) entry() (config.MCPServer, bool) {
	e, ok := s.app.Config.Snapshot("").MCP.Servers["tracker"]
	return e, ok
}

// do sends a request to the server's handler as dev mode's local admin's
// browser at public_url: with the CSRF header on a request that changes
// something, and the cookie c when it is not nil.
func (s *server) do(t *testing.T, method, target string, body io.Reader, c *http.Cookie) *http.Response {
	t.Helper()
	if !strings.HasPrefix(target, "http") {
		target = sharedPublicURL + target
	}
	req := httptest.NewRequest(method, target, body)
	if method != http.MethodGet {
		req.Header.Set("X-Kojo-Csrf", "1")
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c != nil {
		req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	rec := httptest.NewRecorder()
	s.h.ServeHTTP(rec, req)
	return rec.Result()
}

// logins is GET /api/v1/mcp/logins on the server: the logins it lists.
func (s *server) logins(t *testing.T) []mcplogin.State {
	t.Helper()
	resp := s.do(t, http.MethodGet, "/api/v1/mcp/logins", nil, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, "GET /api/v1/mcp/logins on %s", s.name)
	var out struct {
		Logins []mcplogin.State `json:"logins"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	return out.Logins
}

// listTools does what a session's dial does on the server, the way the
// core does it: resolve the org's tracker login, put it on the options,
// dial, and list the tools. It returns the tools' names, sorted.
func (s *server) listTools(ctx context.Context) ([]string, error) {
	e, _ := s.entry()
	l, err := s.app.Engine.Logins.Server(ctx, store.ScopeOrg, "tracker", e)
	if err != nil {
		return nil, err
	}
	c, err := mcpclient.DialURL(ctx, e.URL, l.Apply(mcpclient.Options{Dev: true, Timeout: 10 * time.Second}))
	if err != nil {
		return nil, err
	}
	defer func() { _ = c.Close() }()
	tools, err := c.Tools(ctx)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(tools))
	for _, tl := range tools {
		names = append(names, tl.Name)
	}
	slices.Sort(names)
	return names, nil
}

// loginRefreshes is kojo_mcp_login_refresh_total in the server's registry,
// as "<server> <outcome>" to its value. Each App has a registry of its own.
func (s *server) loginRefreshes(t *testing.T) map[string]float64 {
	t.Helper()
	families, err := s.app.Registry.Gather()
	require.NoError(t, err)
	out := map[string]float64{}
	for _, f := range families {
		if f.GetName() != "kojo_mcp_login_refresh_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			out[labels["server"]+" "+labels["outcome"]] += m.GetCounter().GetValue()
		}
	}
	return out
}

// TestMCPLoginAcrossTwoServers: two kōjō servers on one Postgres share an
// MCP server's login. A sign-in started on A is finished on B; once the
// access token is due, twenty dials at once, ten on each server, refresh it
// once between them, under the login's row lock, so the provider never
// sees its refresh token twice; a login removed on A is gone on B.
func TestMCPLoginAcrossTwoServers(t *testing.T) {
	dbURL := os.Getenv("KOJO_TEST_DATABASE_URL")
	if dbURL == "" {
		t.Skip("KOJO_TEST_DATABASE_URL is not set: the test of two kōjō servers on one Postgres did not run")
	}
	fake := mcplogintest.New(t, mcplogintest.Options{AccessTTL: 3 * time.Second})
	s := newTwoServers(t, dbURL, fake)
	ctx := context.Background()

	// Connect on A: the flow cookie and the authorization address.
	resp := s.a.do(t, http.MethodPost, "/api/v1/mcp/logins/connect", strings.NewReader(`{"scope":"org","server":"tracker"}`), nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var started struct {
		AuthorizeURL string `json:"authorize_url"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&started))
	var flow *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == "kojo_mcp_oauth" && c.Value != "" {
			flow = c
		}
	}
	require.NotNil(t, flow, "Connect sets the flow cookie")

	// The person signs in at the fake, whose answer sends the browser back
	// to public_url, where B answers it with A's cookie.
	cb, err := fake.Approve(ctx, started.AuthorizeURL)
	require.NoError(t, err)
	require.Equal(t, sharedPublicURL+"/mcp/oauth/callback", cb.Scheme+"://"+cb.Host+cb.Path)
	resp = s.b.do(t, http.MethodGet, cb.String(), nil, flow)
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	back, err := url.Parse(resp.Header.Get("Location"))
	require.NoError(t, err)
	require.Equal(t, "connected", back.Query().Get("result"), "the callback on B finishes A's sign-in")

	var expiry time.Time
	for _, srv := range []*server{s.a, s.b} {
		got := srv.logins(t)
		require.Len(t, got, 1, "the logins %s lists", srv.name)
		assert.Equal(t, "tracker", got[0].Server, srv.name)
		assert.Equal(t, store.MCPLoginConnected, got[0].Status, "the login is connected on %s", srv.name)
		expiry = got[0].Expiry
	}
	require.False(t, expiry.IsZero(), "the login keeps its token's expiry")

	// After two seconds the 3-second token has less than half its lifetime
	// left, which is when mcplogin refreshes a token that lives under two
	// minutes (loginMargin): every dial's first request renews it first.
	time.Sleep(2 * time.Second)
	require.Less(t, time.Until(expiry), 1500*time.Millisecond, "the access token is due for a refresh (loginMargin)")
	// The refresh gives a token of an hour, which is not due again however
	// long the twenty dials take: one refresh is ever due.
	fake.SetAccessTTL(time.Hour)
	before := fake.Requests()
	// The token answer waits a quarter of a second, so the first refresh is
	// still at the fake while the other server's dials read the row: what
	// keeps them from sending the same refresh token is the row's lock and
	// nothing else. No assertion depends on how long the answer waits.
	fake.Delay("token", 250*time.Millisecond)

	type listing struct {
		server string
		tools  []string
		err    error
	}
	const perServer = 10
	results := make(chan listing, 2*perServer)
	start := make(chan struct{})
	var wg sync.WaitGroup
	dctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for _, srv := range []*server{s.a, s.b} {
		for range perServer {
			wg.Go(func() {
				<-start
				tools, err := srv.listTools(dctx)
				results <- listing{server: srv.name, tools: tools, err: err}
			})
		}
	}
	close(start)
	wg.Wait()
	close(results)
	fake.Delay("token", 0)
	listed := map[string]int{}
	for r := range results {
		if assert.NoError(t, r.err, "a dial on %s", r.server) {
			assert.Equal(t, []string{"echo", "whoami"}, r.tools, "the tools listed on %s", r.server)
			listed[r.server]++
		}
	}
	assert.Equal(t, map[string]int{"A": perServer, "B": perServer}, listed, "twenty listings, ten on each server")
	assert.Equal(t, 1, fake.Requests().Refresh-before.Refresh, "one refresh between the twenty dials")
	assert.False(t, fake.Revoked(), "no refresh token was sent twice")
	counted := map[string]float64{}
	for _, srv := range []*server{s.a, s.b} {
		for k, v := range srv.loginRefreshes(t) {
			counted[k] += v
		}
	}
	assert.Equal(t, map[string]float64{"tracker ok": 1}, counted, "kojo_mcp_login_refresh_total across both servers")

	// Disconnect on A: B finds no login, and asks the fake nothing.
	resp = s.a.do(t, http.MethodDelete, "/api/v1/mcp/logins?scope=org&server=tracker", nil, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	before = fake.Requests()
	_, err = s.b.listTools(ctx)
	require.Error(t, err)
	assert.Equal(t, mcplogin.NotConnected, mcplogin.KindOf(err), "a dial on B after the login was removed on A")
	assert.Equal(t, "not connected: an admin connects it in Settings › MCP", mcplogin.Message(err))
	assert.Equal(t, before, fake.Requests(), "B asks the fake nothing for a login that is gone")
}
