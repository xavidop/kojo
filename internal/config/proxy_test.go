package config_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
)

func TestProxyReplicas(t *testing.T) {
	doc := func(proxy string) string {
		return `
server: { public_url: https://k.example, auth: { tokens: [{ name: ci, token: 0123456789abcdef0123 }] } }
database: { url: postgres://db/kojo }
models: { tiers: { fast: { provider: anthropic, model: a }, strong: { provider: anthropic, model: b } } }
sandbox: { driver: sbx, proxy: { mode: remote, admin_token: 0123456789abcdef0123, ` + proxy + ` } }
`
	}
	const ca = `ca_cert_file: /ca/tls.crt, ca_key_file: /ca/tls.key`

	b, err := config.Parse([]byte(doc(`admin_url: "http://kojo-proxy:3129"`)), lookup(nil))
	require.NoError(t, err, "one replica needs no CA file")
	assert.Equal(t, 30*time.Second, b.Sandbox.Proxy.SyncTimeout.D(), "the default sync timeout")
	assert.Empty(t, b.Sandbox.Proxy.AdminDiscovery)
	assert.Equal(t, 64, b.Sandbox.Proxy.MaxConnsPerSandbox, "the default connection cap")
	assert.Equal(t, 5*time.Minute, b.Sandbox.Proxy.IdleTimeout.D(), "the default idle timeout")

	b, err = config.Parse([]byte(doc(`admin_url: "http://kojo-proxy:3129", max_conns_per_sandbox: 200, idle_timeout: 90s`)), lookup(nil))
	require.NoError(t, err)
	assert.Equal(t, 200, b.Sandbox.Proxy.MaxConnsPerSandbox)
	assert.Equal(t, 90*time.Second, b.Sandbox.Proxy.IdleTimeout.D())
	for _, bad := range []string{`max_conns_per_sandbox: -1`, `idle_timeout: 500ms`, `idle_timeout: -1m`} {
		_, err = config.Parse([]byte(doc(`admin_url: "http://kojo-proxy:3129", `+bad)), lookup(nil))
		assert.Error(t, err, bad)
	}

	b, err = config.Parse([]byte(doc(`admin_url: "http://kojo-proxy-admin.kojo.svc:3129", admin_discovery: dns, sync_timeout: 1m, `+ca)), lookup(nil))
	require.NoError(t, err)
	assert.Equal(t, "dns", b.Sandbox.Proxy.AdminDiscovery)
	assert.Equal(t, time.Minute, b.Sandbox.Proxy.SyncTimeout.D())

	b, err = config.Parse([]byte(doc(`admin_urls: ["http://10.0.0.1:3129", "https://10.0.0.2:3129"], `+ca)), lookup(nil))
	require.NoError(t, err)
	assert.Len(t, b.Sandbox.Proxy.AdminURLs, 2)

	for name, proxy := range map[string]string{
		"dns without a CA":         `admin_url: "http://kojo-proxy-admin:3129", admin_discovery: dns`,
		"a list without a CA":      `admin_urls: ["http://10.0.0.1:3129", "http://10.0.0.2:3129"]`,
		"a URL and a list":         `admin_url: "http://kojo-proxy:3129", admin_urls: ["http://10.0.0.1:3129"], ` + ca,
		"dns without a URL":        `admin_urls: ["http://10.0.0.1:3129"], admin_discovery: dns, ` + ca,
		"an unknown discovery":     `admin_url: "http://kojo-proxy:3129", admin_discovery: consul, ` + ca,
		"a list entry not a URL":   `admin_urls: ["kojo-proxy:3129"]`,
		"no admin URL at all":      `allow_private: true`,
		"an admin URL not on http": `admin_url: "ftp://kojo-proxy:3129"`,
	} {
		_, err := config.Parse([]byte(doc(proxy)), lookup(nil))
		assert.Error(t, err, name)
	}
}

// A standalone kojo-proxy reads sandbox.proxy and nothing else, so the file
// it is given needs nothing else: on Kubernetes it gets one of its own,
// without the database URL, the session secret or any other credential.
func TestParseProxyNeedsOnlyTheProxySection(t *testing.T) {
	const proxyOnly = `
sandbox:
  proxy:
    mode: remote
    advertise_url: http://kojo-proxy.kojo.svc:3128
    admin_token: "${KOJO_PROXY_ADMIN_TOKEN}"
    ca_cert_file: /ca/tls.crt
    ca_key_file: /ca/tls.key
    allow_private: true
    private_hosts: [forgejo.kojo.svc]
`
	env := lookup(map[string]string{"KOJO_PROXY_ADMIN_TOKEN": "0123456789abcdef0123"})

	_, err := config.Parse([]byte(proxyOnly), env)
	require.Error(t, err, "kojo serve needs the rest of the file")

	b, err := config.ParseProxy([]byte(proxyOnly), env)
	require.NoError(t, err)
	p := b.Sandbox.Proxy
	assert.Equal(t, "remote", p.Mode)
	assert.Equal(t, ":3128", p.Listen, "defaults apply")
	assert.Equal(t, ":3129", p.AdminListen)
	assert.Equal(t, 30*time.Second, p.SyncTimeout.D())
	assert.Equal(t, "0123456789abcdef0123", p.AdminToken)
	assert.True(t, p.AllowPrivate)
	assert.Equal(t, []string{"forgejo.kojo.svc"}, p.PrivateHosts)
	assert.Equal(t, 64, p.MaxConnsPerSandbox)
	assert.Equal(t, 5*time.Minute, p.IdleTimeout.D())

	_, err = config.ParseProxy([]byte(proxyOnly), lookup(nil))
	require.Error(t, err, "a variable the file names must still be set")
	assert.Contains(t, err.Error(), "KOJO_PROXY_ADMIN_TOKEN")

	for name, doc := range map[string]string{
		"no admin token":     "sandbox: { proxy: { mode: remote } }",
		"half a CA":          "sandbox: { proxy: { mode: remote, admin_token: 0123456789abcdef0123, ca_cert_file: /ca/tls.crt } }",
		"an unknown key":     "sandbox: { proxy: { mode: remote, admin_token: 0123456789abcdef0123, admin_tokn: x } }",
		"a bad private host": `sandbox: { proxy: { mode: remote, admin_token: 0123456789abcdef0123, private_hosts: ["*"] } }`,
		// The checks of the proxy section are the ones kojo serve makes.
		"a private host with a port":     `sandbox: { proxy: { mode: remote, admin_token: 0123456789abcdef0123, private_hosts: ["forgejo:3000"] } }`,
		"a connection cap under 1":       "sandbox: { proxy: { mode: remote, admin_token: 0123456789abcdef0123, max_conns_per_sandbox: -1 } }",
		"an idle timeout under a second": "sandbox: { proxy: { mode: remote, admin_token: 0123456789abcdef0123, idle_timeout: 10ms } }",
	} {
		_, err := config.ParseProxy([]byte(doc), lookup(nil))
		assert.Error(t, err, name)
	}
}

// private_hosts names the hosts that may resolve to private addresses; each
// is a hostname or a "*.domain" pattern, as on an allowlist.
func TestProxyPrivateHosts(t *testing.T) {
	doc := func(hosts string) string {
		return `
server: { public_url: https://k.example, auth: { tokens: [{ name: ci, token: 0123456789abcdef0123 }] } }
database: { url: postgres://db/kojo }
models: { tiers: { fast: { provider: anthropic, model: a }, strong: { provider: anthropic, model: b } } }
sandbox: { driver: sbx, proxy: { mode: remote, admin_token: 0123456789abcdef0123, admin_url: "http://kojo-proxy:3129", private_hosts: ` + hosts + ` } }
`
	}
	b, err := config.Parse([]byte(doc(`[gitlab.corp.internal, "*.git.internal", forgejo]`)), lookup(nil))
	require.NoError(t, err)
	assert.Equal(t, []string{"gitlab.corp.internal", "*.git.internal", "forgejo"}, b.Sandbox.Proxy.PrivateHosts)
	assert.False(t, b.Sandbox.Proxy.AllowPrivate)

	for _, bad := range []string{`["*"]`, `["https://gitlab.corp.internal"]`, `["a.*.internal"]`, `[""]`, `["forgejo:3000"]`} {
		_, err := config.Parse([]byte(doc(bad)), lookup(nil))
		assert.ErrorContains(t, err, "sandbox.proxy.private_hosts", bad)
	}
}
