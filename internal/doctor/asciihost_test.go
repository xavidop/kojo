package doctor_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/doctor"
)

// Doctor's probes send nothing to a host written outside ASCII, whatever
// the credential's hosts: strings.ToLower took evil.kojo-cİ.example for
// evil.kojo-ci.example, while net/http dials what IDNA makes of it,
// evil.xn--kojo-ci-die.example. The checks fail in the resolver's words.
// The context is cancelled before they run, so even a check that went on
// to its probe would open no connection (net/http dials nothing for a
// cancelled request): what fails each check here is the refusal.
func TestDoctorSendsNothingToAHostOutsideASCII(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	boot := devBoot(map[string]config.NamedCredential{
		"k":    {Value: testKey, Hosts: []string{"*.kojo-ci.example", "*.kojo-ki.example"}},
		"open": {Value: testKey},
	})
	for _, base := range []string{"https://evil.kojo-c%C4%B0.example", "https://evil.kojo-cİ.example", "https://evil.kojo-Ki.example"} {
		for _, cred := range []string{"k", "open"} {
			engine := config.EngineConfig{Credential: cred, Model: "claude-opus-5-5", BaseURL: base, Price: price, Version: "1.0.0"}
			s, d := doctor.CheckEngine(ctx, boot, "claude-code", engine)
			assert.Equal(t, doctor.Fail, s, "%s %s", base, cred)
			assert.Contains(t, d, "the credential "+cred+" is not sent to evil.kojo-", base)
			assert.Contains(t, d, "write an internationalized name in its xn-- form", base)
			assert.NotContains(t, d, "unreachable", "the probe did not run: %s", base)
			assert.NotContains(t, d, testKey)

			server := config.MCPServer{URL: base + "/mcp", Credential: cred, Tools: []string{"search"}}
			s, d = doctor.CheckMCPServer(ctx, doctor.MCPProbe{Boot: boot}, "docs", server)
			assert.Equal(t, doctor.Fail, s, "%s %s", base, cred)
			assert.Contains(t, d, "the url of the MCP server docs has the host evil.kojo-", base)
			assert.Contains(t, d, "write an internationalized name in its xn-- form", base)
			assert.NotContains(t, d, "cannot connect", "nothing was dialled: %s", base)
			assert.NotContains(t, d, testKey)
		}
	}

	// A command server's variable names the hosts kojo-proxy sets it on.
	cmd := config.MCPServer{Command: []string{"mcp-server"}, Tools: []string{"*"}, Egress: []string{"api.kojo-ci.example"},
		Env: map[string]config.MCPEnv{"TOKEN": {Credential: "k", Hosts: []string{"api.kojo-cİ.example"}}}}
	s, d := doctor.CheckMCPServer(ctx, doctor.MCPProbe{Boot: boot}, "local", cmd)
	assert.Equal(t, doctor.Fail, s)
	assert.Contains(t, d, "write an internationalized name in its xn-- form")
}
