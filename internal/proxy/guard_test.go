package proxy

import (
	"context"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/sandbox"
)

func TestPublicIP(t *testing.T) {
	private := []string{
		"127.0.0.1", "127.8.8.8", "::1",
		"10.0.0.1", "172.16.5.4", "172.31.255.255", "192.168.1.1",
		"169.254.169.254", "169.254.0.1", "fe80::1",
		"100.64.0.1", "0.0.0.0", "::", "0.1.2.3",
		"224.0.0.1", "ff02::1", "255.255.255.255", "240.0.0.1",
		"fc00::1", "fd12:3456::1",
		"::ffff:127.0.0.1", "::ffff:10.1.2.3", "::ffff:169.254.169.254",
		"64:ff9b::7f00:1", "64:ff9b::a9fe:a9fe",
		"192.0.2.1", "198.51.100.7", "203.0.113.9", "198.18.0.1", "2001:db8::1",
	}
	for _, s := range private {
		assert.False(t, publicIP(net.ParseIP(s)), s)
	}
	public := []string{"1.1.1.1", "8.8.8.8", "140.82.112.3", "2606:4700:4700::1111", "172.32.0.1", "64:ff9b::808:808"}
	for _, s := range public {
		assert.True(t, publicIP(net.ParseIP(s)), s)
	}
}

func TestGuardRefusesPrivateDestinations(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.AllowPrivate = false })
	plain := f.newUpstream("internal.test", false)
	secure := f.newUpstream("secure.test", true)
	cred := f.newUpstream("api.forge.test", true)
	f.set(Policy{
		SandboxID: "sb1", Token: "tok",
		EgressAllow: []string{plain.Entry, secure.Entry, cred.Entry, "169.254.169.254", "127.0.0.1", "metadata.test"},
		Credentials: []sandbox.HostCredential{bearerCredential(cred.Entry)},
	})
	f.mu.Lock()
	f.names["metadata.test"] = net.ParseIP("169.254.169.254")
	f.mu.Unlock()
	c := f.client("sb1", "tok", true)

	// Plain HTTP to a name that resolves to loopback.
	status, body := get(t, c, plain.URL)
	assert.Equal(t, http.StatusForbidden, status)
	assert.Contains(t, body, "non-public")
	assert.Equal(t, ReasonBlockedAddress, f.lastDecision().Reason)
	assert.False(t, f.lastDecision().Allowed)

	// A blind tunnel to it.
	code, body := f.rawConnect("secure.test:"+secure.Port, "sb1", "tok")
	assert.Equal(t, http.StatusForbidden, code)
	assert.Contains(t, body, "non-public")
	assert.Equal(t, ReasonBlockedAddress, f.lastDecision().Reason)

	// An intercepted host: the tunnel opens, the request inside is refused.
	status, body = get(t, c, cred.URL)
	assert.Equal(t, http.StatusForbidden, status)
	assert.Contains(t, body, "non-public")
	assert.Equal(t, ReasonBlockedAddress, f.lastDecision().Reason)
	assert.Empty(t, f.lastDecision().Injected)

	// IP literals and the metadata address, even when allowlisted.
	for _, authority := range []string{"169.254.169.254:80", "127.0.0.1:" + plain.Port, "metadata.test:80", "[::1]:80"} {
		code, _ := f.rawConnect(authority, "sb1", "tok")
		assert.Equal(t, http.StatusForbidden, code, authority)
	}
	status, _ = get(t, c, "http://169.254.169.254/latest/meta-data/")
	assert.Equal(t, http.StatusForbidden, status)
	status, _ = get(t, c, "http://127.0.0.1:"+plain.Port+"/")
	assert.Equal(t, http.StatusForbidden, status)

	assert.Empty(t, plain.requests())
	assert.Empty(t, secure.requests())
	assert.Empty(t, cred.requests())
}

func TestGuardChecksEveryResolvedAddress(t *testing.T) {
	resolve := func(_ context.Context, host string) ([]net.IP, error) {
		switch host {
		case "mixed.test":
			return []net.IP{net.ParseIP("93.184.216.34"), net.ParseIP("10.0.0.5")}, nil
		case "empty.test":
			return nil, nil
		}
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	g := &guard{resolve: resolve, timeout: time.Second}

	_, err := g.DialContext(context.Background(), "tcp", "mixed.test:80")
	require.ErrorIs(t, err, ErrBlockedAddress, "one private address poisons the name")
	_, err = g.DialContext(context.Background(), "tcp", "empty.test:80")
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrBlockedAddress)
	_, err = g.DialContext(context.Background(), "tcp", "nxdomain.test:80")
	require.Error(t, err)
	_, err = g.DialContext(context.Background(), "tcp", "no-port")
	require.Error(t, err)
}

// The address the guard checks is the address it dials: a resolver that
// answers differently the second time is never asked a second time.
func TestGuardDialsTheAddressItChecked(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)

	calls := 0
	rebinding := func(context.Context, string) ([]net.IP, error) {
		calls++
		if calls == 1 {
			return []net.IP{net.ParseIP("93.184.216.34")}, nil
		}
		return []net.IP{net.ParseIP("127.0.0.1")}, nil
	}
	g := &guard{resolve: rebinding, timeout: 300 * time.Millisecond}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, err := g.DialContext(ctx, "tcp", "rebind.test:"+port)
	if err == nil {
		_ = conn.Close()
		assert.NotEqual(t, "127.0.0.1", conn.RemoteAddr().(*net.TCPAddr).IP.String(), "the guard connected to the rebound address")
	}
	assert.Equal(t, 1, calls, "the name is resolved once")

	// The socket-level check refuses a private address on its own.
	_, err = g.dialer(false).DialContext(ctx, "tcp", ln.Addr().String())
	require.ErrorIs(t, err, ErrBlockedAddress)
}

func TestGuardAllowPrivate(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	g := &guard{resolve: systemResolver, allowPrivate: true, timeout: time.Second}
	conn, err := g.DialContext(context.Background(), "tcp", ln.Addr().String())
	require.NoError(t, err)
	_ = conn.Close()
}

// PrivateHosts opens private addresses to the hosts it names and to no
// other: a sandbox allowed a public name that resolves to a private address
// (a wildcard whose subdomains someone else controls, a name pointed at the
// cluster) still gets nothing.
func TestGuardPrivateHosts(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	loopback := func(context.Context, string) ([]net.IP, error) { return []net.IP{net.ParseIP("127.0.0.1")}, nil }
	g := &guard{resolve: loopback, privateHosts: []string{"forge.internal", "*.corp.test"}, timeout: time.Second}

	for _, host := range []string{"forge.internal", "FORGE.internal.", "git.corp.test"} {
		conn, err := g.DialContext(context.Background(), "tcp", net.JoinHostPort(host, port))
		require.NoError(t, err, host)
		_ = conn.Close()
	}
	for _, host := range []string{"public.test", "forge.internal.evil.test", "corp.test", "127.0.0.1", "[::1]"} {
		_, err := g.DialContext(context.Background(), "tcp", net.JoinHostPort(strings.Trim(host, "[]"), port))
		require.ErrorIs(t, err, ErrBlockedAddress, host)
	}
}

// Through the proxy: the forge named in PrivateHosts is reached on its
// private address, with its credential; another allowlisted host on a
// private address is refused as before.
func TestPrivateHostsThroughTheProxy(t *testing.T) {
	f := newFixture(t, func(o *Options) {
		o.AllowPrivate = false
		o.PrivateHosts = []string{"API.forge.test."}
	})
	forge := f.newUpstream("api.forge.test", true)
	other := f.newUpstream("internal.test", false)
	f.set(Policy{
		SandboxID: "sb1", Token: "tok",
		EgressAllow: []string{forge.Entry, other.Entry},
		Credentials: []sandbox.HostCredential{bearerCredential(forge.Entry)},
	})
	c := f.client("sb1", "tok", true)

	status, body := get(t, c, forge.URL+"/repo")
	assert.Equal(t, http.StatusOK, status, body)
	assert.Equal(t, "Bearer "+testSecret, forge.last(t).Header.Get("Authorization"))

	status, body = get(t, c, other.URL)
	assert.Equal(t, http.StatusForbidden, status)
	assert.Contains(t, body, "non-public")
	assert.Equal(t, ReasonBlockedAddress, f.lastDecision().Reason)
	assert.Empty(t, other.requests())
}

func TestNewRefusesABadPrivateHost(t *testing.T) {
	for _, h := range []string{"*", "https://forge.internal", "a.*.test", " "} {
		_, err := New(Options{PrivateHosts: []string{h}})
		assert.Error(t, err, h)
	}
}

// Neither AllowPrivate nor a matching PrivateHosts entry opens the link-local
// and metadata addresses: the sandbox gets 403 and nothing is dialed.
func TestLinkLocalIsRefusedWhateverIsAllowed(t *testing.T) {
	for name, set := range map[string]func(*Options){
		"allow_private": func(o *Options) { o.AllowPrivate = true },
		"private_hosts": func(o *Options) {
			o.AllowPrivate = false
			o.PrivateHosts = []string{"metadata.test", "169.254.169.254", "100.100.100.200", "fd00:ec2::254"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, set)
			f.set(Policy{
				SandboxID: "sb1", Token: "tok",
				EgressAllow: []string{"169.254.169.254", "100.100.100.200", "fd00:ec2::254", "metadata.test"},
			})
			f.mu.Lock()
			f.names["metadata.test"] = net.ParseIP("169.254.169.254")
			f.mu.Unlock()
			c := f.client("sb1", "tok", true)
			for _, authority := range []string{"169.254.169.254:80", "100.100.100.200:80", "[fd00:ec2::254]:80", "[fe80::1]:80", "metadata.test:80"} {
				code, _ := f.rawConnect(authority, "sb1", "tok")
				assert.Equal(t, http.StatusForbidden, code, authority)
			}
			status, _ := get(t, c, "http://169.254.169.254/latest/meta-data/")
			assert.Equal(t, http.StatusForbidden, status)
			status, _ = get(t, c, "http://metadata.test/latest/meta-data/")
			assert.Equal(t, http.StatusForbidden, status)
			assert.Equal(t, ReasonBlockedAddress, f.lastDecision().Reason)
		})
	}
}
