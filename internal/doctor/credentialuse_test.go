package doctor_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/doctor"
	"github.com/xavidop/kojo/internal/mcplogin"
	"github.com/xavidop/kojo/internal/store"
)

// Doctor's checks ask the credential's type for who names it, as the core
// does and in its words, before anything is sent: an engine takes no cloud
// credential and no basic one, a command server's variable no cloud
// credential, and a url server no client certificate as its credential
// (a server names one as its client_cert).
func TestDoctorRefusesACredentialTypeForItsUse(t *testing.T) {
	var hits atomic.Int32
	prov := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer prov.Close()
	host := strings.TrimPrefix(prov.URL, "http://")
	ctx := context.Background()
	boot := devBoot(map[string]config.NamedCredential{
		"gateway": {Type: config.CredentialAWS, Region: "us-east-1", Service: "execute-api", Hosts: []string{host, "api.example.com"}},
		"wiki":    {Type: config.CredentialBasic, Username: "kojo", Value: testKey, Hosts: []string{host}},
		"internal": {Type: config.CredentialClientCert, CertFile: "/etc/kojo/tls/tls.crt", KeyFile: "/etc/kojo/tls/tls.key",
			Hosts: []string{host}},
	})

	engine := config.EngineConfig{Credential: "gateway", Model: "claude-opus-5-5", BaseURL: prov.URL, Price: price, Version: "1.0.0"}
	s, d := doctor.CheckEngine(ctx, boot, "claude-code", engine)
	assert.Equal(t, doctor.Fail, s)
	assert.Contains(t, d, "credential gateway is of type aws, which only a url MCP server can use, not an engine")
	assert.NotContains(t, d, "not one of kojo.yaml's credentials", "a credential with no value in kojo.yaml is held all the same")

	engine.Credential = "wiki"
	s, d = doctor.CheckEngine(ctx, boot, "claude-code", engine)
	assert.Equal(t, doctor.Fail, s)
	assert.Contains(t, d, "credential wiki is of type basic: an engine's key is one value, use a header credential")
	assert.NotContains(t, d, testKey)

	cmd := config.MCPServer{Command: []string{"mcp-server"}, Tools: []string{"*"}, Egress: []string{"api.example.com"},
		Env: map[string]config.MCPEnv{"TOKEN": {Credential: "gateway", Hosts: []string{"api.example.com"}}}}
	s, d = doctor.CheckMCPServer(ctx, doctor.MCPProbe{Boot: boot}, "local", cmd)
	assert.Equal(t, doctor.Fail, s)
	assert.Equal(t, "env TOKEN: credential gateway is of type aws, which only a url MCP server can use, not a command server's env", d)

	s, d = doctor.CheckMCPServer(ctx, doctor.MCPProbe{Boot: boot}, "docs", config.MCPServer{URL: prov.URL, Credential: "internal", Tools: []string{"*"}})
	assert.Equal(t, doctor.Fail, s)
	assert.Equal(t, "credential internal is of type client_cert: name it as the server's client_cert", d)

	assert.Equal(t, int32(0), hits.Load(), "nothing was sent")
}

// doctor.Deps.Logins is the resolver the checks of Run ask; nil is the
// resolver of Boot.
func TestDoctorAsksDepsLogins(t *testing.T) {
	ctx := context.Background()
	cfg := configWith(t, func(ctx context.Context, cfg *config.Manager) {
		_, err := cfg.Put(ctx, store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
			"local": {Command: []string{"mcp-server"}, Tools: []string{"*"}, Egress: []string{"api.example.com"},
				Env: map[string]config.MCPEnv{"TOKEN": {Credential: "env", Hosts: []string{"api.example.com"}}}},
		}}, "test", "")
		require.NoError(t, err)
	})
	boot := devBoot(map[string]config.NamedCredential{"env": {Value: testKey, Hosts: []string{"api.example.com"}}})

	r := doctor.Run(ctx, doctor.Deps{Boot: boot, Config: cfg})
	assert.Equal(t, "(missing)", status(r, "credential env"), "Boot's credential lists its hosts")

	logins := mcplogin.New(mcplogin.Deps{Credentials: map[string]config.NamedCredential{"env": {Value: testKey}}})
	r = doctor.Run(ctx, doctor.Deps{Boot: boot, Config: cfg, Logins: logins})
	assert.Equal(t, doctor.Warn, status(r, "credential env"), detail(r, "credential env"))
}
