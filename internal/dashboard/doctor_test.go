package dashboard_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/dashboard"
)

// GET /api/v1/doctor creates the probe sandbox unless the caller asks it not
// to: `kojo doctor --remote --skip-probe` sends skip_probe=1.
func TestDoctorSkipProbe(t *testing.T) {
	var skipped []bool
	e := newEnvWith(t, nil, func(d *dashboard.Deps) {
		d.Doctor = func(_ context.Context, skipProbe bool) any {
			skipped = append(skipped, skipProbe)
			return map[string]any{"ok": true}
		}
	})
	for _, path := range []string{"/api/v1/doctor", "/api/v1/doctor?skip_probe=1"} {
		require.Equal(t, http.StatusOK, e.call(operatorTok, "GET", path, nil, nil), path)
	}
	assert.Equal(t, []bool{false, true}, skipped)
}
