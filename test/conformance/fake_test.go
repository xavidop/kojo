package conformance_test

import (
	"context"
	"os/exec"
	"testing"

	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/sandbox/fake"
	"github.com/xavidop/kojo/test/conformance"
)

// TestFakeLocal runs the suite against the local fake driver, which runs
// commands on the host. It has no proxy in front of it, so the egress and
// credential cases are skipped, and reported as such.
func TestFakeLocal(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("missing capability: the local fake driver needs sh on the host")
	}
	root := t.TempDir()
	conformance.Run(t, conformance.Harness{
		NewDriver: func(*testing.T) sandbox.Driver { return fake.NewLocal(root) },
		Reap: func(ctx context.Context, d sandbox.Driver) error {
			_, err := d.(*fake.Driver).Reap(ctx)
			return err
		},
	})
}
