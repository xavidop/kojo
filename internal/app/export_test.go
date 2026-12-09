package app

import (
	"context"
	"testing"
	"time"

	"github.com/xavidop/kojo/internal/proxy"
)

// WaitAlerts waits for the alerts handed to the engine behind a webhook's
// answer, and keeps taking new ones.
func (a *App) WaitAlerts() { a.alertWork.Wait() }

// SetAlertTimeout sets the bound on the work on one alert for one test.
func SetAlertTimeout(t *testing.T, d time.Duration) {
	old := alertTimeout
	alertTimeout = d
	t.Cleanup(func() { alertTimeout = old })
}

// SetAlertReadTimeout sets the bound on reading a delivery's issues before
// the answer for one test.
func SetAlertReadTimeout(t *testing.T, d time.Duration) {
	old := alertReadTimeout
	alertReadTimeout = d
	t.Cleanup(func() { alertReadTimeout = old })
}

// BuildAlerts is buildAlerts, which Build calls with the other surfaces.
func (a *App) BuildAlerts() error { return a.buildAlerts() }

// SetInboundLimits sets how long a delivery's body may take and how many
// deliveries are taken at once, for one test. Handler reads them.
func SetInboundLimits(t *testing.T, timeout time.Duration, max int) {
	oldTimeout, oldMax := inboundReadTimeout, maxInbound
	inboundReadTimeout, maxInbound = timeout, max
	t.Cleanup(func() { inboundReadTimeout, maxInbound = oldTimeout, oldMax })
}

// ProxyAudit is proxyAudit, which Build gives the embedded kojo-proxy as
// its OnDecision.
func (a *App) ProxyAudit(d proxy.Decision) { a.proxyAudit(d) }

// ResealLogins is resealLogins, the routine Serve starts as "secrets".
func (a *App) ResealLogins(ctx context.Context) error { return a.resealLogins(ctx) }

// SetResealTimeout sets the bound on one pass of resealLogins for one test.
func SetResealTimeout(t *testing.T, d time.Duration) {
	old := resealTimeout
	resealTimeout = d
	t.Cleanup(func() { resealTimeout = old })
}
