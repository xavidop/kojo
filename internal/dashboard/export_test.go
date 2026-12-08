package dashboard

import "time"

// SetProbeTimeout shortens the bound of one engine or server check for a
// test, and returns what puts it back.
func SetProbeTimeout(d time.Duration) (restore func()) {
	old := probeTimeout
	probeTimeout = d
	return func() { probeTimeout = old }
}

// MaxLiveTools and MaxLiveDescription are the bounds of GET /mcp/servers.
const (
	MaxLiveTools       = maxLiveTools
	MaxLiveDescription = maxLiveDescription
	ProbeWidth         = probeWidth
)
