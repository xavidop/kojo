package app_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/app"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/models"
	"github.com/xavidop/kojo/internal/sandbox/fake"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
	"github.com/xavidop/kojo/internal/surfaces/forge"
	"github.com/xavidop/kojo/internal/surfaces/forge/forgetest"
	builtin "github.com/xavidop/kojo/skills"
)

const token = "api-token-0123456789abcdef"

// newApp assembles an App by hand around a fake forge, the way Build does
// around the configured ones.
func newApp(t *testing.T) (*app.App, *forgetest.Fake, forge.Repo) {
	t.Helper()
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "r.yaml"), []byte("- purpose: orchestrator\n  turns:\n    - text: ok\n"), 0o644))
	tiers := map[string]config.Tier{"fast": {Provider: "mock", Model: "replay"}, "strong": {Provider: "mock", Model: "replay"}}
	boot := &config.Boot{Server: config.Server{PublicURL: "https://kojo.test", Auth: config.Auth{Tokens: []config.APIToken{{Name: "ci", Token: token, Role: config.RoleOperator}}}},
		Models: config.Models{Recordings: dir, Tiers: tiers}, Sandbox: config.Sandbox{Driver: config.DriverFake}}
	boot.ApplyDefaults()
	gw, err := models.New(ctx, models.Options{Config: boot.Models, Logger: log, Getenv: func(string) string { return "" }})
	require.NoError(t, err)
	st := memory.New()
	cfg := config.NewManager(st, log)
	require.NoError(t, cfg.Load(ctx))
	require.NoError(t, cfg.Seed(ctx, boot, nil))

	f := forgetest.New("forgejo")
	repo := f.AddRepo("acme/api", "main", map[string]string{"README.md": "api"})
	f.SetPermission(repo, "ana", forge.PermissionWrite)
	forges := map[string]forge.Forge{"forgejo": f}
	_, err = cfg.Put(ctx, store.ScopeOrg, config.ObjRepos, config.Repos{Repos: map[string]config.RepoEntry{repo.String(): {Enabled: true}}}, "test", "")
	require.NoError(t, err)
	resolver, err := skills.NewResolver(builtin.FS, cfg, func(name string) (skills.RepoReader, bool) {
		fg, ok := forges[name]
		return fg, ok
	})
	require.NoError(t, err)
	reg := prometheus.NewRegistry()
	engine := &core.Engine{Store: st, Config: cfg, Skills: resolver, Models: gw, Driver: fake.New(), Forges: forges, DefaultImage: "img",
		Log: log, Metrics: core.NewMetrics(reg)}
	return &app.App{Boot: boot, Log: log, Store: st, Config: cfg, Skills: resolver, Models: gw, Driver: engine.Driver,
		Forges: forges, Engine: engine, Registry: reg, Image: "img"}, f, repo
}

func TestHTTPSurface(t *testing.T) {
	a, f, repo := newApp(t)
	h, err := a.Handler(context.Background())
	require.NoError(t, err)
	do := func(r *http.Request) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}
	get := func(path string) *httptest.ResponseRecorder { return do(httptest.NewRequest("GET", path, nil)) }

	assert.Equal(t, http.StatusOK, get("/healthz").Code)
	assert.Equal(t, http.StatusOK, get("/readyz").Code)
	assert.Equal(t, http.StatusUnauthorized, get("/api/v1/sessions").Code)
	assert.Equal(t, http.StatusOK, get("/").Code, "the dashboard is served")

	// A verified mention from a maintainer becomes a queued session.
	issue := f.AddIssue(repo, forge.Issue{Title: "it is broken", Author: "ana"})
	ev := forge.Event{Kind: forge.EventMention, Repo: repo, Actor: "ana", Number: issue, Title: "it is broken", Text: "@kojo-bot fix this", DeliveryID: "d-1"}
	req, _ := f.WebhookRequest(ev)
	req.URL.Path = "/webhooks/forgejo"
	rec := do(req)
	assert.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "accepted")
	list, err := a.Store.ListSessions(context.Background(), store.SessionFilter{})
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, "forgejo", list[0].Surface)
	assert.True(t, list[0].Request.Actor.Trusted)

	// The same delivery again, and an event from someone without access, are
	// acknowledged (so the forge does not retry) and queue nothing.
	req, _ = f.WebhookRequest(ev)
	req.URL.Path = "/webhooks/forgejo"
	assert.Equal(t, http.StatusAccepted, do(req).Code)
	ev.Actor, ev.DeliveryID = "mallory", "d-2"
	req, _ = f.WebhookRequest(ev)
	req.URL.Path = "/webhooks/forgejo"
	rec = do(req)
	assert.Equal(t, http.StatusAccepted, rec.Code)
	assert.Contains(t, rec.Body.String(), "lacks the permission")
	list, _ = a.Store.ListSessions(context.Background(), store.SessionFilter{})
	assert.Len(t, list, 1)

	// A delivery whose signature does not verify is refused.
	req, body := f.WebhookRequest(ev)
	bad := httptest.NewRequest("POST", "/webhooks/forgejo", bytes.NewReader(body))
	bad.Header = req.Header.Clone()
	bad.Header.Set(forgetest.SecretHeader, "wrong")
	assert.Equal(t, http.StatusUnauthorized, do(bad).Code)
	assert.Equal(t, http.StatusMethodNotAllowed, do(httptest.NewRequest("POST", "/webhooks/github", strings.NewReader("{}"))).Code,
		"a forge that is not configured has no webhook endpoint")

	// Metrics count what happened. They are served by their own handler (the
	// metrics port); the main port answers 404 rather than the dashboard.
	mrec := httptest.NewRecorder()
	a.MetricsHandler().ServeHTTP(mrec, httptest.NewRequest("GET", "/metrics", nil))
	metrics := mrec.Body.String()
	assert.Contains(t, metrics, `kojo_requests_total{kind="mention",surface="forgejo"} 1`)
	assert.Contains(t, metrics, `kojo_requests_rejected_total`)
	onMain := get("/metrics")
	assert.Equal(t, http.StatusNotFound, onMain.Code)
	assert.Contains(t, onMain.Body.String(), "server.metrics_listen")

	// MCP needs a token, and lists the factory's tools with one.
	assert.Equal(t, http.StatusUnauthorized, do(httptest.NewRequest("POST", "/mcp", strings.NewReader("{}"))).Code)
	mcp := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	mcp.Header.Set("Authorization", "Bearer "+token)
	mcp.Header.Set("Content-Type", "application/json")
	mcp.Header.Set("Accept", "application/json, text/event-stream")
	rec = do(mcp)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	for _, tool := range []string{"kojo_run", "kojo_session", "kojo_sessions", "kojo_session_steps", "kojo_cancel", "kojo_skills"} {
		assert.Contains(t, rec.Body.String(), tool)
	}

	// An MCP tool call goes through the API with the caller's token.
	call := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"kojo_sessions","arguments":{"limit":5}}}`))
	call.Header = mcp.Header.Clone()
	rec = do(call)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), list[0].ID)
}

func TestDefaultImage(t *testing.T) {
	assert.Equal(t, "ghcr.io/xavidop/kojo-toolchain:latest", app.DefaultImage(), "a development build uses the latest toolchain image")
}
