package app_test

import (
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/app"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/doctor"
	"github.com/xavidop/kojo/internal/sandbox/e2b"
	"github.com/xavidop/kojo/internal/sandbox/e2b/e2btest"
)

// TestBuildWithTheE2BDriver builds the app from a kojo.yaml that selects the
// e2b driver, against an in-process E2B-compatible service: the driver gets
// the configured service, the embedded proxy and the template as its default
// image, and `kojo doctor` reports on it.
func TestBuildWithTheE2BDriver(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("the fake E2B service runs commands on this machine and needs sh; the e2b wiring was not tested")
	}
	svc := e2btest.New(t, e2btest.Options{})
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "r.yaml"), []byte("- purpose: orchestrator\n  turns:\n    - text: ok\n"), 0o644))
	doc := `
server: { public_url: https://kojo.test, auth: { tokens: [{ name: ci, token: api-token-0123456789abcdef }] } }
database: { url: postgres://unused/kojo }
models: { recordings: ` + dir + `, tiers: { fast: { provider: mock, model: replay }, strong: { provider: mock, model: replay } } }
sandbox:
  driver: e2b
  ttl: 30m
  e2b: { api_key: "${E2B_API_KEY}", api_url: "` + svc.URL + `", sandbox_url: "` + svc.URL + `", template: ` + e2btest.DefaultTemplate + ` }
  proxy: { listen: "127.0.0.1:0", advertise_url: "http://203.0.113.7:3128" }
`
	boot, err := config.Parse([]byte(doc), func(name string) (string, bool) {
		return svc.APIKey(), name == "E2B_API_KEY"
	})
	require.NoError(t, err)

	ctx := context.Background()
	a, err := app.Build(ctx, boot, app.Options{MemoryStore: true, NoSurfaces: true, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	require.NoError(t, err)
	t.Cleanup(a.Close)

	require.IsType(t, &e2b.Driver{}, a.Driver)
	assert.Equal(t, e2btest.DefaultTemplate, a.Image, "the template is the image of kits that name none")
	assert.NotNil(t, a.Proxy, "the e2b driver goes through kojo-proxy")
	require.NotNil(t, a.Engine.Reap, "the engine reaps this driver's sandboxes")
	require.NoError(t, a.Engine.Reap(ctx))

	rep := a.Doctor(ctx, true)
	var driver, egress doctor.Check
	for _, c := range rep.Checks {
		switch c.Name {
		case "sandbox driver":
			driver = c
		case "sandbox egress":
			egress = c
		}
	}
	assert.Equal(t, doctor.OK, driver.Status, driver.Detail)
	assert.Contains(t, driver.Detail, "sandboxes can only reach kojo-proxy at 203.0.113.7")
	assert.Equal(t, doctor.OK, egress.Status, egress.Detail)
	// The probe sandbox was created from the default template, with the
	// proxy's address as its only way out, and removed.
	assert.Empty(t, svc.Sandboxes())
}
