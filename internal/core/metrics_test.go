package core_test

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"

	"github.com/xavidop/kojo/internal/core"
)

// The refreshes of stored MCP logins are counted by server and outcome,
// and a nil Metrics counts nothing.
func TestLoginRefreshCounter(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := core.NewMetrics(reg)
	m.LoginRefresh("tracker", "ok")
	m.LoginRefresh("tracker", "ok")
	m.LoginRefresh("tracker", "lost")
	m.LoginRefresh("wiki", "failed")
	var none *core.Metrics
	assert.NotPanics(t, func() { none.LoginRefresh("tracker", "ok") })

	assert.NoError(t, testutil.GatherAndCompare(reg, strings.NewReader(`
# HELP kojo_mcp_login_refresh_total Refreshes of the stored logins of MCP servers, by server and outcome (ok, failed, lost).
# TYPE kojo_mcp_login_refresh_total counter
kojo_mcp_login_refresh_total{outcome="lost",server="tracker"} 1
kojo_mcp_login_refresh_total{outcome="ok",server="tracker"} 2
kojo_mcp_login_refresh_total{outcome="failed",server="wiki"} 1
`), "kojo_mcp_login_refresh_total"))
}
