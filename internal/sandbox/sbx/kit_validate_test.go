//go:build integration

package sbx

import (
	"context"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/sandbox"
)

// TestGeneratedKitsValidate hands the kits this driver generates to the real
// sbx's own validator. A generated kit is a v3 source kit, which sbx builds
// with its daemon's kit builder before validating, so the host has to be
// signed in (`sbx login`). `sbx kit validate --offline` only takes packed
// artifacts and refuses a source kit.
func TestGeneratedKitsValidate(t *testing.T) {
	bin, err := exec.LookPath("sbx")
	if err != nil {
		t.Skip("the sbx CLI is not installed: generated kits were not validated against it")
	}
	// Every capability the driver writes, on an image that exists: resources,
	// the Docker engine, an allowlist and credential routes.
	full := testSpec()
	full.Image = DefaultDockerImage
	specs := map[string]sandbox.SandboxSpec{
		"defaults": {},
		"full":     full,
		"docker": {Skill: "reproduce-bug", NeedsDocker: true,
			Resources: sandbox.Resources{CPU: "4", Memory: "8Gi", Disk: "40Gi"},
			Policy:    sandbox.Policy{EgressAllow: []string{"proxy.golang.org", "*.npmjs.org", "github.com"}}},
	}
	for name, spec := range specs {
		t.Run(name, func(t *testing.T) {
			kit, err := GenerateKit(spec, resolveAll(t, spec))
			require.NoError(t, err)
			dir, err := kit.Write(t.TempDir())
			require.NoError(t, err)
			out, err := exec.Command(bin, "--no-input", "kit", "validate", dir).CombinedOutput()
			if notSignedIn(string(out)) {
				t.Skipf("sbx is not signed in to Docker (run `sbx login`): the generated kit was not validated: %s", cliMessage(string(out)))
			}
			// Validating builds the kit, and sbx keeps the image.
			t.Cleanup(func() {
				d, err := New(Options{Binary: bin, KitsDir: t.TempDir()})
				require.NoError(t, err)
				require.NoError(t, d.removeKitTemplates(context.Background(), kit.Name))
			})
			// sbx exits 0 even when it prints an error, so the output decides.
			require.NoError(t, err, "sbx kit validate refused the generated kit:\n%s", out)
			require.NotContains(t, strings.ToLower(string(out)), "error:", "sbx kit validate refused the generated kit:\n%s", out)
			t.Logf("%s", out)
		})
	}

	// An image that breaks sbx's contract is refused when the kit is built,
	// with kōjō's own line saying what is missing.
	t.Run("image without the agent user", func(t *testing.T) {
		spec := sandbox.SandboxSpec{Skill: "no-agent", Image: "docker.io/library/debian:trixie-slim"}
		kit, err := GenerateKit(spec, nil)
		require.NoError(t, err)
		dir, err := kit.Write(t.TempDir())
		require.NoError(t, err)
		out, err := exec.Command(bin, "--no-input", "kit", "validate", dir).CombinedOutput()
		if notSignedIn(string(out)) {
			t.Skipf("sbx is not signed in to Docker (run `sbx login`): the generated kit was not validated: %s", cliMessage(string(out)))
		}
		require.Error(t, err, "sbx built a kit on an image without the agent user:\n%s", out)
		require.Contains(t, string(out), "has no 'agent' user", "%s", out)
	})
}
