//go:build integration

package docker_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/proxy"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/sandbox/docker"
	"github.com/xavidop/kojo/test/conformance"
)

// A running sandbox keeps its egress when kojo-proxy restarts: the proxy
// client notices the new instance and sends the sandbox's policy again,
// with its credential resolved again.
func TestProxyRestart(t *testing.T) {
	bin := conformance.RequireDocker(t)
	network := conformance.NewDockerNetwork(t, bin, true)
	listen := conformance.DockerListenHost()
	const upstreamHost = "allowed.restart.test"

	// The upstream records the credential header of each path.
	var mu sync.Mutex
	got := map[string]string{}
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got[r.URL.Path] = r.Header.Get("Authorization")
		mu.Unlock()
	}))
	upLn, err := net.Listen("tcp", net.JoinHostPort(listen, "0"))
	require.NoError(t, err)
	up.Listener = upLn
	up.Start()
	t.Cleanup(up.Close)
	_, upPort, err := net.SplitHostPort(upLn.Addr().String())
	require.NoError(t, err)
	received := func(path string) string {
		mu.Lock()
		defer mu.Unlock()
		return got[path]
	}

	// kojo-proxy, restartable behind the same proxy and admin addresses, with
	// a CA that survives the restart (the chart keeps it in a Secret).
	ca, err := proxy.LoadOrCreateCA("", "")
	require.NoError(t, err)
	proxyLn, err := net.Listen("tcp", net.JoinHostPort(listen, "0"))
	require.NoError(t, err)
	_, proxyPort, err := net.SplitHostPort(proxyLn.Addr().String())
	require.NoError(t, err)
	opts := proxy.Options{
		AdvertiseURL: "http://" + net.JoinHostPort("127.0.0.1", proxyPort),
		AllowPrivate: true, CA: ca, AdminToken: "admin-token",
		Resolver: func(ctx context.Context, host string) ([]net.IP, error) {
			if host == upstreamHost {
				return []net.IP{net.IPv4(127, 0, 0, 1)}, nil
			}
			return net.DefaultResolver.LookupIP(ctx, "ip", host)
		},
	}
	var current atomic.Pointer[proxy.Server]
	restart := func() {
		srv, err := proxy.New(opts)
		require.NoError(t, err)
		if old := current.Swap(srv); old != nil {
			_ = old.Close()
		}
	}
	restart()
	t.Cleanup(func() { _ = current.Load().Close() })
	ps := &http.Server{ReadHeaderTimeout: 30 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		current.Load().Handler().ServeHTTP(w, r)
	})}
	go func() { _ = ps.Serve(proxyLn) }()
	t.Cleanup(func() { _ = ps.Close() })
	admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h, err := current.Load().AdminHandler()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(admin.Close)

	client, err := proxy.NewClient(proxy.ClientOptions{URL: admin.URL, Token: "admin-token", CheckInterval: 100 * time.Millisecond})
	require.NoError(t, err)
	var resolutions atomic.Int32
	creds := sandbox.CredentialSourceFunc(func(_ context.Context, _ string, ref sandbox.CredentialRef) ([]sandbox.HostCredential, error) {
		n := resolutions.Add(1)
		return []sandbox.HostCredential{{Name: ref.Name, Host: net.JoinHostPort(upstreamHost, upPort), Header: "Authorization",
			Value: fmt.Sprintf("Bearer token-%d", n), Placeholder: sandbox.Placeholder(ref.Name)}}, nil
	})
	d, err := docker.New(docker.Options{Binary: bin, Network: network, Proxy: client, Credentials: creds})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		assert.NoError(t, d.Teardown(ctx))
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	sb, err := d.Create(ctx, sandbox.SandboxSpec{
		SessionID: "sess-restart", Skill: "fix-bug", Image: conformance.DockerImage(), TTL: time.Hour,
		Policy: sandbox.Policy{EgressAllow: []string{net.JoinHostPort(upstreamHost, upPort)}, Credentials: []sandbox.CredentialRef{{Name: "restart", Hosts: []string{net.JoinHostPort(upstreamHost, upPort)}}}},
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := d.Destroy(ctx, sb.ID()); err != nil && !errors.Is(err, sandbox.ErrNotFound) {
			t.Errorf("cleanup: %v", err)
		}
	})
	fetch := func(path string) string {
		res := sh(t, sb, `curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $KOJO_CRED_RESTART" http://`+upstreamHost+":"+upPort+path)
		return strings.TrimSpace(res.Stdout)
	}

	require.Equal(t, "200", fetch("/before"))
	first := received("/before")
	require.True(t, strings.HasPrefix(first, "Bearer token-"), "the proxy set the credential: %q", first)

	restart()
	assert.Equal(t, "407", fetch("/down"), "the restarted proxy does not know the sandbox")

	runCtx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = client.Run(runCtx)
	}()
	t.Cleanup(func() {
		stop()
		<-done
	})
	require.Eventually(t, func() bool { return fetch("/after") == "200" }, time.Minute, 200*time.Millisecond,
		"the sandbox's requests work again once the client has sent its policy again")
	after := received("/after")
	assert.True(t, strings.HasPrefix(after, "Bearer token-"), "the credential is set again: %q", after)
	assert.NotEqual(t, first, after, "with a value resolved again, not the one the first proxy held")
}
