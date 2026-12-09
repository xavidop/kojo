package app_test

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/app"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/doctor"
	"github.com/xavidop/kojo/internal/mcpclient"
	"github.com/xavidop/kojo/internal/mcplogin"
	"github.com/xavidop/kojo/internal/store"
)

// The engine gets what kojo.yaml allows MCP servers (mcp.private_hosts and
// dev) and reads eval fixtures' canned MCP answers from the fixtures it
// runs.
func TestBuildPassesMCPSettings(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "r.yaml"), []byte("- purpose: orchestrator\n  turns:\n    - text: ok\n"), 0o644))
	doc := `
dev: true
server: { public_url: https://kojo.test, auth: { tokens: [{ name: ci, token: api-token-0123456789abcdef }] } }
database: { url: postgres://unused/kojo }
models: { recordings: ` + dir + `, tiers: { fast: { provider: mock, model: replay }, strong: { provider: mock, model: replay } } }
sandbox: { driver: fake }
mcp: { private_hosts: [mcp.internal.example, "*.svc.cluster.local"] }
`
	boot, err := config.Parse([]byte(doc), func(string) (string, bool) { return "", false })
	require.NoError(t, err)
	fixtures := fstest.MapFS{
		"fixtures/triage/x/case.yaml":  {Data: []byte("task: t\nmcp:\n  linear:\n    get_issue: { text: seeded }\n")},
		"fixtures/triage/x/repo/x.txt": {Data: []byte("x\n")},
	}
	a, err := app.Build(context.Background(), boot, app.Options{MemoryStore: true, NoSurfaces: true, Fixtures: fixtures,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	require.NoError(t, err)
	t.Cleanup(a.Close)

	assert.Equal(t, []string{"mcp.internal.example", "*.svc.cluster.local"}, a.Engine.MCPPrivateHosts)
	assert.True(t, a.Engine.Dev)
	require.NotNil(t, a.Engine.FixtureMCP)
	got, err := a.Engine.FixtureMCP("triage/x")
	require.NoError(t, err)
	assert.Equal(t, map[string]map[string]mcpclient.Canned{"linear": {"get_issue": {Text: "seeded"}}}, got)
}

// Build gives the engine one resolver of named credentials, and Doctor
// hands the doctor that resolver, not one of its own from kojo.yaml: a
// resolver put in the engine's place is what doctor's credential check
// reads.
func TestDoctorAsksTheEnginesResolver(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "r.yaml"), []byte("- purpose: orchestrator\n  turns:\n    - text: ok\n"), 0o644))
	const value = "env-credential-0123456789"
	doc := `
dev: true
server: { public_url: https://kojo.test, auth: { tokens: [{ name: ci, token: api-token-0123456789abcdef }] } }
database: { url: postgres://unused/kojo }
models: { recordings: ` + dir + `, tiers: { fast: { provider: mock, model: replay }, strong: { provider: mock, model: replay } } }
sandbox: { driver: fake }
credentials: { env: { value: ` + value + `, hosts: [api.example.com] } }
`
	boot, err := config.Parse([]byte(doc), func(string) (string, bool) { return "", false })
	require.NoError(t, err)
	ctx := context.Background()
	a, err := app.Build(ctx, boot, app.Options{MemoryStore: true, NoSurfaces: true, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	require.NoError(t, err)
	t.Cleanup(a.Close)
	require.NotNil(t, a.Engine.Logins, "Build sets the engine's resolver")
	assert.True(t, a.Engine.Logins.Has("env"))

	_, err = a.Config.Put(ctx, store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
		"local": {Command: []string{"mcp-server"}, Tools: []string{"*"}, Egress: []string{"api.example.com"},
			Env: map[string]config.MCPEnv{"TOKEN": {Credential: "env", Hosts: []string{"api.example.com"}}}},
	}}, "test", "")
	require.NoError(t, err)
	check := func(r *doctor.Report) *doctor.Check {
		for i := range r.Checks {
			if r.Checks[i].Name == "credential env" {
				return &r.Checks[i]
			}
		}
		return nil
	}
	assert.Nil(t, check(a.Doctor(ctx, true)), "kojo.yaml's credential lists its hosts")

	a.Engine.Logins = mcplogin.New(mcplogin.Deps{Credentials: map[string]config.NamedCredential{"env": {Value: value}}})
	c := check(a.Doctor(ctx, true))
	require.NotNil(t, c, "the engine's resolver holds the credential without hosts")
	assert.Equal(t, doctor.Warn, c.Status, c.Detail)
}
