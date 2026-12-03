//go:build integration

package conformance_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/sandbox/docker"
	"github.com/xavidop/kojo/test/conformance"
)

// dockerHarness wires the docker driver to an in-process proxy on a network
// made for this test.
func dockerHarness(t *testing.T, internal bool) conformance.Harness {
	t.Helper()
	bin := conformance.RequireDocker(t)
	network := conformance.NewDockerNetwork(t, bin, internal)
	le := conformance.NewLocalEgress(t, conformance.LocalEgressOptions{
		Listen:      conformance.DockerListenHost(),
		DirectHosts: conformance.DockerHostNames(t, bin),
	})
	newDriver := func(t *testing.T) sandbox.Driver {
		d, err := docker.New(docker.Options{Binary: bin, Network: network, Proxy: le.Proxy, Credentials: le.Credentials})
		require.NoError(t, err)
		return d
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := newDriver(t).(*docker.Driver).Teardown(ctx); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})
	return conformance.Harness{
		NewDriver:    newDriver,
		Image:        conformance.DockerImage(),
		Capabilities: conformance.Capabilities{EgressEnforced: internal},
		Egress:       le.Egress,
		Reap: func(ctx context.Context, d sandbox.Driver) error {
			_, err := d.(*docker.Driver).Reap(ctx)
			return err
		},
	}
}

// TestDocker runs the suite against the docker driver the way `kojo serve`
// uses it on a developer's machine: sandboxes on an internal network, the
// proxy in this process on the host, a relay container between them.
func TestDocker(t *testing.T) {
	conformance.Run(t, dockerHarness(t, true))
}

// TestDockerUnenforced runs it on a network that is not internal: the
// driver's fallback. Health must admit that egress is not enforced, and the
// suite skips the direct-egress case for that stated reason.
func TestDockerUnenforced(t *testing.T) {
	conformance.Run(t, dockerHarness(t, false))
}
