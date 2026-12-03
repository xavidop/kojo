//go:build integration

package conformance_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/proxy"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/sandbox/e2b"
	"github.com/xavidop/kojo/test/conformance"
)

// e2bDirectURLs are hosts a sandbox with a route out would reach without
// the proxy. A sandbox of this driver may connect to the proxy's address and
// to nothing else, so the suite's own upstream, which shares that address,
// cannot stand for "the outside" here.
var e2bDirectURLs = []string{"https://example.com", "http://example.com"}

// TestE2B runs the suite against a real E2B-compatible service: E2B Cloud,
// a self-hosted E2B or CubeSandbox. It reads the variables the E2B SDKs
// read, and three of its own:
//
//	E2B_API_KEY          the API key. Without it the test is skipped.
//	E2B_DOMAIN           the service's domain (default e2b.app)
//	E2B_API_URL          the control API (default https://api.<domain>)
//	E2B_SANDBOX_URL      one fixed sandbox URL, for a service that routes by header
//	KOJO_E2B_TEMPLATE    the template of the suite's sandboxes (default "base").
//	                     It needs sh, cat, printf, sleep, wc, kill, grep, tr,
//	                     env and tar, and curl for the egress cases.
//	KOJO_E2B_PROXY_HOST  the address under which the service's sandboxes
//	                     reach this machine: the suite's kojo-proxy listens
//	                     here, on all interfaces and a free port. Without it
//	                     the egress and credential cases are skipped.
//	KOJO_E2B_OPEN_EGRESS set to 1 to run against a service that does not
//	                     restrict a sandbox's network (the driver then says
//	                     so, and the direct-egress case is skipped).
func TestE2B(t *testing.T) {
	key := os.Getenv("E2B_API_KEY")
	if key == "" {
		t.Skip("missing capability: E2B_API_KEY is not set, so there is no E2B-compatible service to run against; the e2b conformance cases did not run")
	}
	template := os.Getenv("KOJO_E2B_TEMPLATE")
	if template == "" {
		template = "base"
	}
	opts := e2b.Options{
		APIKey:          key,
		APIURL:          os.Getenv("E2B_API_URL"),
		Domain:          os.Getenv("E2B_DOMAIN"),
		SandboxURL:      os.Getenv("E2B_SANDBOX_URL"),
		Template:        template,
		AllowOpenEgress: os.Getenv("KOJO_E2B_OPEN_EGRESS") == "1",
	}

	var egress *conformance.Egress
	if host := os.Getenv("KOJO_E2B_PROXY_HOST"); host != "" {
		le := conformance.NewLocalEgress(t, conformance.LocalEgressOptions{Listen: "0.0.0.0", AdvertiseHost: host})
		opts.Proxy, opts.Credentials = le.Proxy, le.Credentials
		egress = le.Egress
		egress.DirectURLs = e2bDirectURLs
	} else {
		// The driver still needs a proxy to create a sandbox for: one that
		// nothing reaches. Every case but the egress ones runs.
		t.Log("KOJO_E2B_PROXY_HOST is not set: sandboxes are created for a proxy they cannot reach, and the egress cases are skipped")
		srv, err := proxy.New(proxy.Options{AdvertiseURL: "http://192.0.2.1:3128"})
		require.NoError(t, err)
		t.Cleanup(func() { _ = srv.Close() })
		opts.Proxy = srv
	}
	newDriver := func(t *testing.T) sandbox.Driver {
		d, err := e2b.New(opts)
		require.NoError(t, err)
		return d
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h, err := newDriver(t).Health(ctx)
	if errors.Is(err, sandbox.ErrUnavailable) {
		t.Fatalf("the service does not accept E2B_API_KEY or cannot be reached: %v", err)
	}
	require.NoError(t, err)
	t.Logf("e2b: %s %s", h.Version, h.Detail)

	conformance.Run(t, conformance.Harness{
		NewDriver:    newDriver,
		Image:        template,
		Capabilities: conformance.Capabilities{EgressEnforced: h.EgressEnforced},
		Egress:       egress,
		Reap: func(ctx context.Context, d sandbox.Driver) error {
			_, err := d.(*e2b.Driver).Reap(ctx)
			return err
		},
		Timeout: 15 * time.Minute,
	})
}
