package doctor_test

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/doctor"
)

// Doctor's probes send nothing to a host written outside ASCII, whatever
// the credential's hosts: strings.ToLower took evil.kojo-cİ.example for
// evil.kojo-ci.example, while net/http dials what IDNA makes of it,
// evil.xn--kojo-ci-die.example. The checks fail in the resolver's words,
// and no name is looked up: both probes reach a host only through the
// address guard, which resolves a name with net.DefaultResolver, and the
// test's resolver records every name server it is asked to reach and
// refuses it, so nothing leaves the machine even when a check goes on.
func TestDoctorSendsNothingToAHostOutsideASCII(t *testing.T) {
	asked := recordLookups(t)
	ctx := context.Background()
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

	assert.Empty(t, asked(), "no name was looked up, so nothing was dialled")
}

// recordLookups makes net.DefaultResolver, for the test, Go's own resolver
// with a dial that records the name server it was asked to reach and
// refuses it: any name looked up shows there, and no query leaves the
// machine. It returns what was recorded. The doctor tests do not run in
// parallel, so no other test resolves through it meanwhile.
func recordLookups(t *testing.T) func() []string {
	var mu sync.Mutex
	var asked []string
	old := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(_ context.Context, network, address string) (net.Conn, error) {
		mu.Lock()
		asked = append(asked, network+" "+address)
		mu.Unlock()
		return nil, errors.New("the test reaches no name server")
	}}
	t.Cleanup(func() { net.DefaultResolver = old })
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), asked...)
	}
}
