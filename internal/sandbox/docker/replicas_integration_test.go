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

// A sandbox behind two kojo-proxy replicas, which share one address as a
// Service would: every request may land on either, so both hold its
// policy. When one restarts it gets the policy back from the client, with
// the credential resolved again.
func TestProxyReplicas(t *testing.T) {
	bin := conformance.RequireDocker(t)
	network := conformance.NewDockerNetwork(t, bin, true)
	listen := conformance.DockerListenHost()
	const upstreamHost = "allowed.replicas.test"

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

	// Two replicas with one CA, each with its own admin API.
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
	replicas := make([]atomic.Pointer[proxy.Server], 2)
	restart := func(i int) {
		srv, err := proxy.New(opts)
		require.NoError(t, err)
		if old := replicas[i].Swap(srv); old != nil {
			_ = old.Close()
		}
	}
	var adminURLs []string
	for i := range replicas {
		restart(i)
		t.Cleanup(func() { _ = replicas[i].Load().Close() })
		admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h, err := replicas[i].Load().AdminHandler()
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			h.ServeHTTP(w, r)
		}))
		t.Cleanup(admin.Close)
		adminURLs = append(adminURLs, admin.URL)
	}
	// The sandboxes' address: requests take turns between the replicas.
	var next atomic.Uint64
	ps := &http.Server{ReadHeaderTimeout: 30 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		replicas[next.Add(1)%2].Load().Handler().ServeHTTP(w, r)
	})}
	go func() { _ = ps.Serve(proxyLn) }()
	t.Cleanup(func() { _ = ps.Close() })

	client, err := proxy.NewClient(proxy.ClientOptions{URLs: adminURLs, Token: "admin-token", CheckInterval: 100 * time.Millisecond})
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
		SessionID: "sess-replicas", Skill: "fix-bug", Image: conformance.DockerImage(), TTL: time.Hour,
		Policy: sandbox.Policy{EgressAllow: []string{net.JoinHostPort(upstreamHost, upPort)}, Credentials: []sandbox.CredentialRef{{Name: "replicas", Hosts: []string{net.JoinHostPort(upstreamHost, upPort)}}}},
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := d.Destroy(ctx, sb.ID()); err != nil && !errors.Is(err, sandbox.ErrNotFound) {
			t.Errorf("cleanup: %v", err)
		}
	})
	// fetch makes four requests, two per replica, and returns their codes.
	fetch := func(path string) string {
		res := sh(t, sb, `for i in 1 2 3 4; do curl -s -o /dev/null -w '%{http_code} ' -H "Authorization: Bearer $KOJO_CRED_REPLICAS" http://`+upstreamHost+":"+upPort+path+`; done`)
		return strings.TrimSpace(res.Stdout)
	}
	received := func(path string) string {
		mu.Lock()
		defer mu.Unlock()
		return got[path]
	}

	require.Equal(t, "200 200 200 200", fetch("/both"), "both replicas hold the sandbox's policy")
	require.True(t, strings.HasPrefix(received("/both"), "Bearer token-"), "with its credential: %q", received("/both"))

	restart(1)
	assert.Contains(t, fetch("/one-down"), "407", "the restarted replica does not know the sandbox")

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
	require.Eventually(t, func() bool { return fetch("/after") == "200 200 200 200" }, time.Minute, 200*time.Millisecond,
		"the client sent the restarted replica the policy again")
	assert.True(t, replicas[1].Load().Status().Synced, "and told it it holds everything")
	assert.True(t, strings.HasPrefix(received("/after"), "Bearer token-"), "the credential is set on both: %q", received("/after"))

	// Destroying the sandbox deletes its policy on both replicas.
	require.NoError(t, d.Destroy(ctx, sb.ID()))
	for i := range replicas {
		assert.Zero(t, replicas[i].Load().Status().Policies, "replica %d", i)
	}
}
