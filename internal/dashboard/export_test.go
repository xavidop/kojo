package dashboard

import (
	"context"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/doctor"
	"github.com/xavidop/kojo/internal/mcpclient"
	"github.com/xavidop/kojo/internal/mcplogin"
)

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

// SetProbes puts other checks behind GET /agents and GET /mcp/servers for
// a test (nil keeps the real one), and returns what puts them back.
func SetProbes(engine func(context.Context, *config.Boot, string, config.EngineConfig) (string, string),
	tools func(context.Context, doctor.MCPProbe, string, config.MCPServer) ([]mcpclient.Tool, string)) (restore func()) {
	oldEngine, oldTools := checkEngine, listMCPTools
	if engine != nil {
		checkEngine = func(ctx context.Context, boot *config.Boot, _ *mcplogin.Resolver, name string, cfg config.EngineConfig) (string, string) {
			return engine(ctx, boot, name, cfg)
		}
	}
	if tools != nil {
		listMCPTools = tools
	}
	return func() { checkEngine, listMCPTools = oldEngine, oldTools }
}
