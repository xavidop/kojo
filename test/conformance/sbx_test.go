//go:build integration

package conformance_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/sandbox/sbx"
	"github.com/xavidop/kojo/test/conformance"
)

// TestSBX runs the suite against the sbx driver on a machine with Docker
// Sandboxes: the sbx CLI (KOJO_SBX, or sbx on PATH), hardware virtualization,
// `sbx login` and `sbx policy init deny-all`.
//
// The egress and credential cases do not run here, and the suite reports
// them as skipped. On this driver the proxy is sbx's own, on the host: it
// only reaches upstreams the host resolves and whose certificates the host
// trusts, which the suite's throwaway upstream is not. The driver's egress
// allowlist, per-sandbox rules and credential injection are covered against
// a real sbx and public hosts by TestRealEgressAndCredentials in
// internal/sandbox/sbx.
func TestSBX(t *testing.T) {
	binary := os.Getenv("KOJO_SBX")
	if binary == "" {
		binary = "sbx"
	}
	if _, err := exec.LookPath(binary); err != nil {
		t.Skipf("missing capability: the sbx CLI is not installed (%v); the sbx conformance cases did not run", err)
	}

	// One kits directory for every driver instance: it is where the driver
	// keeps what a restarted kojo needs to find its sandboxes again.
	kitsDir := t.TempDir()
	newDriver := func(t *testing.T) sandbox.Driver {
		d, err := sbx.New(sbx.Options{Binary: binary, KitsDir: kitsDir})
		require.NoError(t, err)
		return d
	}

	// sbx keeps the image of every kit it built. The suite's kits go with
	// it: a Reap without retention removes them and their images.
	t.Cleanup(func() {
		d, err := sbx.New(sbx.Options{Binary: binary, KitsDir: kitsDir, KitRetention: time.Nanosecond})
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		_, err = d.Reap(ctx)
		require.NoError(t, err)
	})

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	h, err := newDriver(t).Health(ctx)
	if errors.Is(err, sandbox.ErrUnavailable) {
		t.Skipf("missing capability: the sbx driver is unavailable on this machine (%v); the sbx conformance cases did not run", err)
	}
	require.NoError(t, err)
	if !h.EgressEnforced {
		t.Logf("sbx does not enforce a deny-all network preset here: %s", h.Detail)
	}

	conformance.Run(t, conformance.Harness{
		NewDriver: newDriver,
		// Docker's shell template with an engine: the suite's NeedsDocker
		// case runs `docker version` in it.
		Image:        sbx.DefaultDockerImage,
		Capabilities: conformance.Capabilities{NeedsDocker: true, EgressEnforced: h.EgressEnforced},
		Reap: func(ctx context.Context, d sandbox.Driver) error {
			_, err := d.(*sbx.Driver).Reap(ctx)
			return err
		},
		// The first sandbox builds the kit and pulls its image.
		Timeout: 15 * time.Minute,
	})
}
