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
	"github.com/xavidop/kojo/internal/mcpclient"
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
