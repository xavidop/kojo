package cli_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --skip-probe is the server's to honour when --remote asks it: the probe
// sandbox is created there.
func TestDoctorRemotePassesSkipProbe(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.RequestURI())
		_, _ = w.Write([]byte(`{"ok":true,"checks":[{"name":"database","status":"ok","detail":"connected"}]}`))
	}))
	t.Cleanup(srv.Close)

	code, out, _ := run(t, "--server", srv.URL, "--token", "t", "doctor", "--remote", "--skip-probe")
	require.Equal(t, 0, code)
	assert.Contains(t, out, "database")

	code, _, _ = run(t, "--server", srv.URL, "--token", "t", "doctor", "--remote")
	require.Equal(t, 0, code)
	assert.Equal(t, []string{"/api/v1/doctor?skip_probe=1", "/api/v1/doctor"}, seen)
}
