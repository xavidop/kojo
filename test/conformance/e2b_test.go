package conformance_test

import (
	"context"
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/sandbox/e2b"
	"github.com/xavidop/kojo/internal/sandbox/e2b/e2btest"
	"github.com/xavidop/kojo/test/conformance"
)

// TestFakeE2B runs the suite against the e2b driver and an in-process
// E2B-compatible service (e2btest), which runs a sandbox's commands on this
// machine. It is what the default build can say about the driver: the calls
// it makes, what it does with their answers, and the proxy wiring. A real
// service is TestE2B (tag integration).
//
// The service stores a sandbox's egress rules but cannot enforce them on
// processes of this machine, so it runs as a service that has no egress
// rules at all: the driver must then report that egress is not enforced,
// and the suite skips the direct-egress case for that stated reason. The
// driver's handling of a service that does restrict sandboxes is covered by
// its own tests (internal/sandbox/e2b).
func TestFakeE2B(t *testing.T) {
	for _, tool := range []string{"sh", "tar"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("missing capability: the fake E2B service runs commands on this machine and needs %s", tool)
		}
	}
	svc := e2btest.New(t, e2btest.Options{IgnoreNetwork: true})
	le := conformance.NewLocalEgress(t, conformance.LocalEgressOptions{DirectHosts: []string{"127.0.0.1"}})
	h := conformance.Harness{
		NewDriver: func(t *testing.T) sandbox.Driver {
			d, err := e2b.New(e2b.Options{
				APIKey: svc.APIKey(), APIURL: svc.URL, SandboxURL: svc.URL, Template: e2btest.DefaultTemplate,
				Proxy: le.Proxy, Credentials: le.Credentials, AllowOpenEgress: true,
			})
			require.NoError(t, err)
			return d
		},
		Image: e2btest.DefaultTemplate,
		Reap: func(ctx context.Context, d sandbox.Driver) error {
			_, err := d.(*e2b.Driver).Reap(ctx)
			return err
		},
	}
	// The egress cases run curl in the sandbox, and their control looks for
	// a string in /proc/<pid>/environ. Without either, the suite skips them
	// and says that the harness has no Egress.
	_, curlErr := exec.LookPath("curl")
	_, procErr := os.Stat("/proc/self/environ")
	if curlErr == nil && procErr == nil {
		h.Egress = le.Egress
		// A sandbox's /etc, /tmp and /home are directories under the
		// service's root on this machine.
		h.Egress.ScanPaths = []string{svc.Root()}
	} else {
		t.Logf("the egress cases need curl and /proc on this machine (curl: %v, /proc: %v)", curlErr, procErr)
	}
	conformance.Run(t, h)
}
