package e2b

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/doctor"
	"github.com/xavidop/kojo/internal/sandbox/e2b/e2btest"
)

// TestDoctorReport pins what `kojo doctor` says about this driver. The
// egress probe is left out: against the fake service it would run on this
// machine, whose network nothing restricts.
func TestDoctorReport(t *testing.T) {
	check := func(r *doctor.Report, name string) doctor.Check {
		t.Helper()
		for _, c := range r.Checks {
			if c.Name == name {
				return c
			}
		}
		require.Failf(t, "missing check", "doctor did not report %q: %+v", name, r.Checks)
		return doctor.Check{}
	}

	t.Run("a service that restricts sandboxes", func(t *testing.T) {
		r := newRig(t, e2btest.Options{})
		rep := doctor.Run(ctxT(t), doctor.Deps{Driver: r.driver(t, nil), DefaultImage: e2btest.DefaultTemplate, SkipProbe: true})
		c := check(rep, "sandbox driver")
		assert.Equal(t, doctor.OK, c.Status)
		assert.Contains(t, c.Detail, "e2b envd "+e2btest.DefaultEnvdVersion)
		assert.Contains(t, c.Detail, "sandboxes can only reach kojo-proxy at "+proxyIP)
		assert.Equal(t, doctor.OK, check(rep, "sandbox isolation").Status)
		assert.Equal(t, doctor.OK, check(rep, "sandbox egress").Status)
		assert.Equal(t, doctor.Warn, check(rep, "sandbox docker").Status, "no Docker in a sandbox is a warning, not a failure")
	})

	t.Run("a service without egress rules", func(t *testing.T) {
		r := newRig(t, e2btest.Options{IgnoreNetwork: true})
		rep := doctor.Run(ctxT(t), doctor.Deps{Driver: r.driver(t, nil), DefaultImage: e2btest.DefaultTemplate, SkipProbe: true})
		assert.False(t, rep.OK)
		assert.Equal(t, doctor.Fail, check(rep, "sandbox egress").Status)
		assert.Contains(t, check(rep, "sandbox driver").Detail, "egress is not enforced: the service did not confirm",
			"the driver's line says why")
	})

	t.Run("a key the service refuses", func(t *testing.T) {
		r := newRig(t, e2btest.Options{})
		rep := doctor.Run(ctxT(t), doctor.Deps{Driver: r.driver(t, func(o *Options) { o.APIKey = "e2b_wrong" }), SkipProbe: true})
		c := check(rep, "sandbox driver")
		assert.Equal(t, doctor.Fail, c.Status)
		assert.Contains(t, c.Detail, "Invalid API key")
		assert.NotContains(t, c.Detail, "e2b_wrong", "the key itself is never printed")
	})
}
