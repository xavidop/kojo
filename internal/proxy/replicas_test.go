package proxy

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/sandbox"
)

// node is one proxy replica: a Server behind its own admin API on
// loopback. restart replaces the Server behind the same address, and while
// down the admin API drops every connection, as an unreachable pod would.
type node struct {
	t     *testing.T
	opts  Options
	mu    sync.Mutex
	srv   *Server
	admin *httptest.Server
	down  atomic.Bool
}

func (n *node) current() *Server {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.srv
}

func (n *node) restart() {
	n.t.Helper()
	srv, err := New(n.opts)
	require.NoError(n.t, err)
	n.mu.Lock()
	old := n.srv
	n.srv = srv
	n.mu.Unlock()
	_ = old.Close()
}

// holds reports whether the replica holds a policy for id that allows host,
// "name" on 443 or "name:port".
func (n *node) holds(id, host string) bool {
	port := "443"
	if h, p, err := net.SplitHostPort(host); err == nil {
		host, port = h, p
	}
	p := n.current().policy(id)
	return p != nil && p.allows(host, port)
}

func (n *node) addr() string { return strings.TrimPrefix(n.admin.URL, "http://") }

// replicaSet is several replicas with one CA, as the chart runs them.
type replicaSet struct {
	t     *testing.T
	nodes []*node
}

func newReplicaSet(t *testing.T, n int, tweak func(*Options)) *replicaSet {
	t.Helper()
	ca, err := LoadOrCreateCA("", "")
	require.NoError(t, err)
	rs := &replicaSet{t: t}
	for range n {
		rs.add(ca, tweak)
	}
	return rs
}

func (rs *replicaSet) add(ca *CA, tweak func(*Options)) *node {
	rs.t.Helper()
	opts := Options{AdminToken: "admin-secret", AdvertiseURL: "http://kojo-proxy.test:3128", CA: ca, AllowPrivate: true,
		Resolver: func(context.Context, string) ([]net.IP, error) { return []net.IP{net.IPv4(127, 0, 0, 1)}, nil }}
	if tweak != nil {
		tweak(&opts)
	}
	srv, err := New(opts)
	require.NoError(rs.t, err)
	n := &node{t: rs.t, opts: opts, srv: srv}
	n.admin = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.down.Load() {
			panic(http.ErrAbortHandler) // the connection is dropped
		}
		h, err := n.current().AdminHandler()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		h.ServeHTTP(w, r)
	}))
	// The dropped connections of a down replica are expected noise.
	n.admin.Config.ErrorLog = nil
	rs.t.Cleanup(func() {
		n.admin.Close()
		_ = n.current().Close()
	})
	rs.nodes = append(rs.nodes, n)
	return n
}

func (rs *replicaSet) urls() []string {
	var out []string
	for _, n := range rs.nodes {
		out = append(out, n.admin.URL)
	}
	return out
}

// client is a Client of every replica, by a fixed list.
func (rs *replicaSet) client(reg prometheus.Registerer) *Client {
	rs.t.Helper()
	c, err := NewClient(ClientOptions{URLs: rs.urls(), Token: "admin-secret", CheckInterval: 10 * time.Millisecond, Registerer: reg})
	require.NoError(rs.t, err)
	return c
}

// resentTo reads kojo_proxy_policies_resent_total{replica=addr}.
func resentTo(t *testing.T, reg *prometheus.Registry, addr string) float64 {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	for _, mf := range families {
		if mf.GetName() != "kojo_proxy_policies_resent_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "replica" && l.GetValue() == addr {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

func pol(id, host string) Policy {
	return Policy{SandboxID: id, Token: "tok-" + id, EgressAllow: []string{host}}
}

func TestSetAndDeleteReachEveryReplica(t *testing.T) {
	rs := newReplicaSet(t, 3, nil)
	c := rs.client(nil)
	ctx := context.Background()

	require.NoError(t, c.Set(ctx, pol("sb1", "a.test")))
	for i, n := range rs.nodes {
		assert.True(t, n.holds("sb1", "a.test"), "replica %d", i)
	}
	require.NoError(t, c.Set(ctx, pol("sb1", "b.test")))
	for i, n := range rs.nodes {
		assert.True(t, n.holds("sb1", "b.test"), "replica %d has the replacement", i)
		assert.False(t, n.holds("sb1", "a.test"), "replica %d", i)
	}

	ep, err := c.Endpoint(ctx)
	require.NoError(t, err)
	assert.Equal(t, "http://kojo-proxy.test:3128", ep.URL)
	assert.Equal(t, rs.nodes[0].current().CA().CertPEM(), ep.CACertPEM, "the CA every replica shares")

	require.NoError(t, c.Delete(ctx, "sb1"))
	for i, n := range rs.nodes {
		assert.Nil(t, n.current().policy("sb1"), "replica %d", i)
	}
	assert.False(t, c.remembers("sb1"))
}

// sandboxTraffic is a Service in front of the replicas: each request to
// the proxy port goes to the next replica.
func sandboxTraffic(t *testing.T, rs *replicaSet) (proxyURL string) {
	t.Helper()
	var next atomic.Uint64
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := rs.nodes[int(next.Add(1)-1)%len(rs.nodes)]
		n.current().Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	return front.URL
}

// statuses fetches url through the proxy as sb1, n times on fresh
// connections, and returns the status codes.
func statuses(t *testing.T, proxyURL, target string, n int) []int {
	t.Helper()
	pu, err := url.Parse(proxyURL)
	require.NoError(t, err)
	pu.User = url.UserPassword("sb1", "tok-sb1")
	var out []int
	for range n {
		tr := &http.Transport{Proxy: http.ProxyURL(pu), DisableKeepAlives: true}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
		require.NoError(t, err)
		resp, err := (&http.Client{Transport: tr}).Do(req)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		out = append(out, resp.StatusCode)
	}
	return out
}

func TestAReplicaDownDuringASetIsCaughtUp(t *testing.T) {
	rs := newReplicaSet(t, 2, nil)
	reg := prometheus.NewRegistry()
	c := rs.client(reg)
	ctx := context.Background()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }))
	t.Cleanup(up.Close)
	_, port, err := net.SplitHostPort(strings.TrimPrefix(up.URL, "http://"))
	require.NoError(t, err)
	front := sandboxTraffic(t, rs)

	// Both replicas hold the first policy, which allows wide.test.
	wide, narrow := net.JoinHostPort("wide.test", port), net.JoinHostPort("narrow.test", port)
	require.NoError(t, c.Set(ctx, pol("sb1", wide)))
	laggard := rs.nodes[1]
	laggard.down.Store(true)

	// The narrower policy reaches one replica: the Set still succeeds.
	require.NoError(t, c.Set(ctx, pol("sb1", narrow)))
	assert.True(t, rs.nodes[0].holds("sb1", narrow))
	assert.True(t, laggard.holds("sb1", wide), "the replica that was down still has what it had")
	assert.Contains(t, statuses(t, front, "http://narrow.test:"+port+"/", 2), http.StatusForbidden,
		"until it is caught up, the laggard refuses what the new policy allows")

	laggard.down.Store(false)
	runClient(t, c)
	require.Eventually(t, func() bool { return laggard.holds("sb1", narrow) }, waitFor, tick, "Run sends the laggard the policy it missed")
	assert.False(t, laggard.holds("sb1", wide), "the newer policy replaced the older one there")
	assert.Equal(t, []int{200, 200, 200, 200}, statuses(t, front, "http://narrow.test:"+port+"/", 4), "every replica serves the sandbox")
	assert.Equal(t, 1.0, resentTo(t, reg, laggard.addr()))
	assert.Equal(t, 0.0, resentTo(t, reg, rs.nodes[0].addr()), "the replica that took the Set is not sent it again")

	// No replica answers: the Set fails and nothing is remembered; the
	// Delete fails too, and lands on both once they answer.
	for _, n := range rs.nodes {
		n.down.Store(true)
	}
	require.Error(t, c.Set(ctx, pol("sb2", "a.test")))
	assert.False(t, c.remembers("sb2"))
	require.Error(t, c.Delete(ctx, "sb1"))
	for _, n := range rs.nodes {
		n.down.Store(false)
	}
	for i, n := range rs.nodes {
		require.Eventually(t, func() bool { return n.current().policy("sb1") == nil }, waitFor, tick, "replica %d", i)
	}
}

func TestARefusedSetFails(t *testing.T) {
	rs := newReplicaSet(t, 2, nil)
	c := rs.client(nil)
	err := c.Set(context.Background(), Policy{SandboxID: "sb1"})
	require.ErrorContains(t, err, "token", "the replicas' reason reaches the caller")
	assert.False(t, c.remembers("sb1"))
}

// statusOf is n's entry in a report.
func statusOf(t *testing.T, report ReplicaReport, n *node) ReplicaStatus {
	t.Helper()
	addr := n.admin.Listener.Addr().String()
	for _, r := range report.Replicas {
		if r.Address == addr {
			return r
		}
	}
	t.Fatalf("no replica %s in the report", addr)
	return ReplicaStatus{}
}

func TestADeleteIsRetriedUntilItLands(t *testing.T) {
	rs := newReplicaSet(t, 2, nil)
	c := rs.client(nil)
	ctx := context.Background()
	require.NoError(t, c.Set(ctx, pol("sb1", "a.test")))
	require.NoError(t, c.Set(ctx, pol("sb2", "a.test")))

	laggard := rs.nodes[1]
	laggard.down.Store(true)
	require.NoError(t, c.Delete(ctx, "sb1"), "one replica took the delete")
	assert.Nil(t, rs.nodes[0].current().policy("sb1"))
	assert.NotNil(t, laggard.current().policy("sb1"), "the replica that was down still holds the sandbox")

	runClient(t, c)
	assert.Never(t, func() bool { return laggard.current().policy("sb1") == nil }, 50*time.Millisecond, tick, "not while it is down")
	report, err := c.Report(ctx)
	require.NoError(t, err)
	// The report lists replicas by address, and the test servers' ports are
	// random: find the laggard by its address, not its place.
	assert.Equal(t, 1, statusOf(t, report, laggard).PendingDeletes)
	require.Error(t, statusOf(t, report, laggard).Err)

	laggard.down.Store(false)
	require.Eventually(t, func() bool { return laggard.current().policy("sb1") == nil }, waitFor, tick, "the delete lands once the replica answers")
	assert.NotNil(t, laggard.current().policy("sb2"), "and only that one")
	report, err = c.Report(ctx)
	require.NoError(t, err)
	assert.Zero(t, statusOf(t, report, laggard).PendingDeletes)

	// A replica that restarts while a delete is pending holds nothing:
	// the delete is dropped, and the sandbox is not sent back to it.
	laggard.down.Store(true)
	require.NoError(t, c.Delete(ctx, "sb2"))
	laggard.restart()
	laggard.down.Store(false)
	require.Eventually(t, func() bool { return laggard.current().Status().Synced }, waitFor, tick)
	assert.Nil(t, laggard.current().policy("sb2"))
	c.mu.Lock()
	for _, r := range c.replicas {
		assert.Empty(t, r.deletes)
	}
	c.mu.Unlock()
}

func TestARestartedReplicaGetsThePoliciesAgain(t *testing.T) {
	rs := newReplicaSet(t, 2, nil)
	reg := prometheus.NewRegistry()
	c := rs.client(reg)
	ctx := context.Background()
	require.NoError(t, c.Set(ctx, pol("sb1", "a.test")))
	require.NoError(t, c.Set(ctx, pol("sb2", "b.test")))
	runClient(t, c)
	for _, n := range rs.nodes {
		require.Eventually(t, func() bool { return n.current().Status().Synced }, waitFor, tick)
	}

	restarted := rs.nodes[0]
	before := restarted.current().Instance()
	restarted.restart()
	require.NotEqual(t, before, restarted.current().Instance())
	require.Eventually(t, func() bool { return restarted.holds("sb1", "a.test") && restarted.holds("sb2", "b.test") }, waitFor, tick)
	require.Eventually(t, func() bool { return restarted.current().Status().Synced }, waitFor, tick, "and is told it holds everything")
	assert.Equal(t, 2.0, resentTo(t, reg, restarted.addr()))
	assert.Equal(t, 0.0, resentTo(t, reg, rs.nodes[1].addr()), "the other replica kept its policies")
}

// dnsReplicas serves rs under one name: lookups answer the addresses
// listed in names, and the client's dialer sends each of those addresses
// to the replica's real listener.
type dnsReplicas struct {
	mu      sync.Mutex
	names   []string          // the addresses the name resolves to
	targets map[string]string // address:3129 -> the replica's listener
	fail    bool
	lookups atomic.Int32
}

func (d *dnsReplicas) set(names ...string) {
	d.mu.Lock()
	d.names = names
	d.mu.Unlock()
}

func (d *dnsReplicas) lookup(_ context.Context, host string) ([]string, error) {
	d.lookups.Add(1)
	d.mu.Lock()
	defer d.mu.Unlock()
	if host != "kojo-proxy-admin.kojo.svc" {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	if d.fail {
		return nil, &net.DNSError{Err: "server misbehaving", Name: host, IsTemporary: true}
	}
	return append([]string(nil), d.names...), nil
}

func (d *dnsReplicas) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	d.mu.Lock()
	target, ok := d.targets[addr]
	d.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("no replica at %s", addr)
	}
	var dialer net.Dialer
	return dialer.DialContext(ctx, network, target)
}

func newDNSClient(t *testing.T, rs *replicaSet, reg prometheus.Registerer) (*Client, *dnsReplicas) {
	t.Helper()
	d := &dnsReplicas{targets: map[string]string{}}
	for i, n := range rs.nodes {
		d.targets[fmt.Sprintf("10.0.0.%d:3129", i+1)] = n.addr()
	}
	hc := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DialContext: d.dial}}
	c, err := NewClient(ClientOptions{URL: "http://kojo-proxy-admin.kojo.svc:3129", DiscoverDNS: true, LookupHost: d.lookup,
		HTTPClient: hc, Token: "admin-secret", CheckInterval: 10 * time.Millisecond, ResolveInterval: 20 * time.Millisecond, Registerer: reg})
	require.NoError(t, err)
	return c, d
}

func knownReplicas(c *Client) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, r := range c.sortedReplicas() {
		out = append(out, r.addr)
	}
	return out
}

func TestDNSDiscovery(t *testing.T) {
	rs := newReplicaSet(t, 2, nil)
	c, d := newDNSClient(t, rs, nil)
	ctx := context.Background()
	d.set("10.0.0.1", "10.0.0.2")

	// The first call resolves the name: each address is a replica.
	require.NoError(t, c.Set(ctx, pol("sb1", "a.test")))
	assert.Equal(t, []string{"10.0.0.1:3129", "10.0.0.2:3129"}, knownReplicas(c))
	for _, n := range rs.nodes {
		assert.True(t, n.holds("sb1", "a.test"))
	}

	// A lookup that fails keeps the replicas known.
	d.mu.Lock()
	d.fail = true
	d.mu.Unlock()
	require.Error(t, c.resolve(ctx))
	assert.Len(t, knownReplicas(c), 2)
	_, err := c.Report(ctx)
	require.Error(t, err, "a report resolves first, and says when it cannot")
	d.mu.Lock()
	d.fail = false
	d.mu.Unlock()

	// Run resolves again on its own.
	runClient(t, c)
	n := d.lookups.Load()
	require.Eventually(t, func() bool { return d.lookups.Load() > n+2 }, waitFor, tick)

	// A name that does not resolve is an error from the first call.
	bad, err := NewClient(ClientOptions{URL: "http://nowhere.kojo.svc:3129", DiscoverDNS: true, LookupHost: d.lookup, Token: "t"})
	require.NoError(t, err)
	require.ErrorContains(t, bad.Set(ctx, pol("sb1", "a.test")), "nowhere.kojo.svc")
}

func TestAReplicaAddedIsSyncedBeforeItIsReady(t *testing.T) {
	// Replicas wait an hour for a sync, so only a sync makes them ready.
	rs := newReplicaSet(t, 2, func(o *Options) { o.SyncTimeout = time.Hour })
	c, d := newDNSClient(t, rs, nil)
	ctx := context.Background()
	d.set("10.0.0.1")
	require.NoError(t, c.Set(ctx, pol("sb1", "a.test")))
	require.NoError(t, c.Set(ctx, pol("sb2", "b.test")))
	first, added := rs.nodes[0], rs.nodes[1]
	assert.Nil(t, added.current().policy("sb1"), "the second replica is not known yet")
	assert.False(t, added.current().Ready())

	runClient(t, c)
	require.Eventually(t, func() bool { return first.current().Ready() }, waitFor, tick, "the first replica is synced")
	assert.False(t, added.current().Ready(), "nobody has synced the second one")

	d.set("10.0.0.1", "10.0.0.2")
	require.Eventually(t, func() bool { return added.current().Ready() }, waitFor, tick, "a replica that appears is synced")
	assert.True(t, added.holds("sb1", "a.test"), "it got every policy before it was told it is synced")
	assert.True(t, added.holds("sb2", "b.test"))

	report, err := c.Report(ctx)
	require.NoError(t, err)
	require.Len(t, report.Replicas, 2)
	assert.Equal(t, 2, report.Remembered)
	for _, r := range report.Replicas {
		require.NoError(t, r.Err)
		assert.True(t, r.Ready, r.Address)
		assert.True(t, r.Synced, r.Address)
		assert.Equal(t, 2, r.Policies, r.Address)
		assert.Zero(t, r.Missing, r.Address)
		assert.Equal(t, report.Replicas[0].CA, r.CA, "one CA")
		assert.False(t, r.Shared)
	}
}

func TestAReplicaRemovedIsForgotten(t *testing.T) {
	rs := newReplicaSet(t, 2, nil)
	reg := prometheus.NewRegistry()
	c, d := newDNSClient(t, rs, reg)
	ctx := context.Background()
	d.set("10.0.0.1", "10.0.0.2")
	require.NoError(t, c.Set(ctx, pol("sb1", "a.test")))

	// The second replica goes away with a delete still pending on it.
	rs.nodes[1].down.Store(true)
	require.NoError(t, c.Delete(ctx, "sb1"))
	rs.nodes[1].restart()
	require.NoError(t, c.Set(ctx, pol("sb2", "a.test")))
	d.set("10.0.0.1")
	runClient(t, c)
	require.Eventually(t, func() bool { return len(knownReplicas(c)) == 1 }, waitFor, tick)
	assert.Equal(t, []string{"10.0.0.1:3129"}, knownReplicas(c))

	// Nothing is owed to it any more, and calls no longer go there.
	report, err := c.Report(ctx)
	require.NoError(t, err)
	require.Len(t, report.Replicas, 1)
	assert.Zero(t, report.Replicas[0].PendingDeletes)
	require.NoError(t, c.Delete(ctx, "sb2"))
	c.mu.Lock()
	for _, r := range c.policies {
		assert.Len(t, r.held, 1, "only the instance still known")
	}
	c.mu.Unlock()
}

func TestReplicasWithDifferentCAs(t *testing.T) {
	rs := newReplicaSet(t, 1, nil)
	other, err := LoadOrCreateCA("", "")
	require.NoError(t, err)
	rs.add(other, nil)
	c := rs.client(nil)

	_, err = c.Endpoint(context.Background())
	require.ErrorContains(t, err, "different CAs")
	require.ErrorContains(t, err, "ca_cert_file")
	report, err := c.Report(context.Background())
	require.NoError(t, err)
	assert.NotEqual(t, report.Replicas[0].CA, report.Replicas[1].CA)
}

func TestAnAddressThatAnswersForSeveralReplicasIsReported(t *testing.T) {
	rs := newReplicaSet(t, 2, nil)
	// One address in front of both replicas, as a ClusterIP Service would
	// be: each request goes to the next replica.
	var next atomic.Uint64
	lb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := rs.nodes[int(next.Add(1)-1)%2]
		h, err := n.current().AdminHandler()
		require.NoError(t, err)
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(lb.Close)
	c, err := NewClient(ClientOptions{URL: lb.URL, Token: "admin-secret"})
	require.NoError(t, err)
	ctx := context.Background()
	for range 3 {
		_, err := c.Endpoint(ctx)
		require.NoError(t, err)
	}
	report, err := c.Report(ctx)
	require.NoError(t, err)
	require.Len(t, report.Replicas, 1)
	assert.True(t, report.Replicas[0].Shared)
}

func TestClientOptions(t *testing.T) {
	for name, o := range map[string]ClientOptions{
		"no URL":           {Token: "t"},
		"URL and URLs":     {Token: "t", URL: "http://a:3129", URLs: []string{"http://b:3129"}},
		"DNS with URLs":    {Token: "t", URLs: []string{"http://b:3129"}, DiscoverDNS: true},
		"not http":         {Token: "t", URLs: []string{"http://a:3129", "kojo-proxy:3129"}},
		"no admin token":   {URL: "http://a:3129"},
		"no host in a URL": {Token: "t", URLs: []string{"http://"}},
	} {
		_, err := NewClient(o)
		assert.Error(t, err, name)
	}
	c, err := NewClient(ClientOptions{Token: "t", URL: "https://kojo-proxy-admin.kojo.svc:3129", DiscoverDNS: true})
	require.NoError(t, err)
	tr, ok := c.hc.Transport.(*http.Transport)
	require.True(t, ok)
	assert.Equal(t, "kojo-proxy-admin.kojo.svc", tr.TLSClientConfig.ServerName, "a replica's certificate is checked against the name")
}

func TestServerReadiness(t *testing.T) {
	clock := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	newServer := func(timeout, settle time.Duration) *Server {
		srv, err := New(Options{AdminToken: "admin-secret", SyncTimeout: timeout, SyncSettle: settle})
		require.NoError(t, err)
		srv.started = clock
		srv.now = func() time.Time { return clock }
		return srv
	}

	srv := newServer(0, 0)
	assert.True(t, srv.Ready(), "without a sync timeout a proxy is ready at once")

	srv = newServer(30*time.Second, 10*time.Second)
	assert.False(t, srv.Ready(), "a new replica waits for a kōjō server")
	require.Error(t, srv.MarkSynced("another-instance"), "a sync of another instance does not count")
	clock = clock.Add(5 * time.Second)
	require.NoError(t, srv.MarkSynced(srv.Instance()))
	assert.False(t, srv.Ready(), "it waits for the other kōjō servers to sync it too")
	clock = clock.Add(10 * time.Second)
	assert.True(t, srv.Ready())
	assert.True(t, srv.Status().Synced)

	srv = newServer(30*time.Second, 10*time.Second)
	clock = clock.Add(29 * time.Second)
	assert.False(t, srv.Ready())
	clock = clock.Add(time.Second)
	assert.True(t, srv.Ready(), "no kōjō server came: it is ready after the timeout, holding nothing")
	assert.False(t, srv.Status().Synced)
}

func TestAdminAPIReadinessAndSync(t *testing.T) {
	srv, err := New(Options{AdminToken: "admin-secret", SyncTimeout: time.Hour})
	require.NoError(t, err)
	h, err := srv.AdminHandler()
	require.NoError(t, err)
	admin := httptest.NewServer(h)
	t.Cleanup(admin.Close)
	do := func(method, path, token, body string) (int, string) {
		req, err := http.NewRequestWithContext(t.Context(), method, admin.URL+path, strings.NewReader(body))
		require.NoError(t, err)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, string(data)
	}

	status, body := do(http.MethodGet, "/readyz", "", "")
	assert.Equal(t, http.StatusServiceUnavailable, status, "no authentication, and not ready before a sync")
	assert.Equal(t, NotReadyBody, body)
	status, body = do(http.MethodGet, "/v1/status", "admin-secret", "")
	assert.Equal(t, http.StatusOK, status)
	assert.JSONEq(t, `{"instance":"`+srv.Instance()+`","ready":false,"synced":false,"policies":0}`, body)

	status, _ = do(http.MethodPost, "/v1/synced", "", `{"instance":"`+srv.Instance()+`"}`)
	assert.Equal(t, http.StatusUnauthorized, status)
	status, _ = do(http.MethodPost, "/v1/synced", "admin-secret", `{}`)
	assert.Equal(t, http.StatusBadRequest, status)
	status, body = do(http.MethodPost, "/v1/synced", "admin-secret", `{"instance":"an-old-one"}`)
	assert.Equal(t, http.StatusConflict, status)
	assert.Contains(t, body, srv.Instance())
	status, _ = do(http.MethodPost, "/v1/synced", "admin-secret", `{"instance":"`+srv.Instance()+`"}`)
	assert.Equal(t, http.StatusNoContent, status)
	status, body = do(http.MethodGet, "/readyz", "", "")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, ReadyBody, body)

	// set_at records when the client set a policy: an older restore does
	// not replace it, a newer one does.
	status, _ = do(http.MethodPut, "/v1/policies/sb1?set_at=2026-12-03T10:00:00Z", "admin-secret", `{"token":"t","egress_allow":["set.test"]}`)
	assert.Equal(t, http.StatusNoContent, status)
	status, _ = do(http.MethodPut, "/v1/policies/sb1?restore=2026-12-03T09:00:00Z", "admin-secret", `{"token":"t","egress_allow":["older.test"]}`)
	assert.Equal(t, http.StatusConflict, status)
	assert.True(t, srv.policy("sb1").allows("set.test", "443"))
	status, _ = do(http.MethodPut, "/v1/policies/sb1?restore=2026-12-03T11:00:00Z", "admin-secret", `{"token":"t","egress_allow":["newer.test"]}`)
	assert.Equal(t, http.StatusNoContent, status)
	assert.True(t, srv.policy("sb1").allows("newer.test", "443"))
	status, body = do(http.MethodPut, "/v1/policies/sb1?set_at=soon", "admin-secret", `{"token":"t"}`)
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Contains(t, body, "RFC 3339")
	status, body = do(http.MethodGet, "/v1/status", "admin-secret", "")
	assert.Equal(t, http.StatusOK, status)
	assert.Contains(t, body, `"policies":1`)
}

func TestAProxyFromBeforeReplicasStillGetsPoliciesBack(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.AdminToken = "admin-secret" })
	// The admin API of a proxy without /v1/status and /v1/synced, as one
	// that has not been upgraded yet.
	admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/status" || r.URL.Path == "/v1/synced" {
			http.NotFound(w, r)
			return
		}
		f.serveAdmin(w, r)
	}))
	t.Cleanup(admin.Close)
	c := recoveryClient(t, admin.URL, nil)
	require.NoError(t, c.Set(context.Background(), pol("sb1", "a.test")))
	f.restart()
	runClient(t, c)
	require.Eventually(t, held(f, "sb1"), waitFor, tick, "the instance comes from /v1/instance")
}

// A proxy from before git_fetch refuses the field, as its admin API refuses
// every unknown one. The client sends the policy again without it, so
// sandboxes keep starting while the proxy is upgraded (that proxy applies
// its own read-only rule meanwhile).
func TestAProxyFromBeforeGitFetchStillGetsThePolicy(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.AdminToken = "admin-secret" })
	var refusedBodies atomic.Int32
	admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			body, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			if bytes.Contains(body, []byte(`"git_fetch"`)) {
				refusedBodies.Add(1)
				adminError(w, http.StatusBadRequest, `invalid policy JSON: json: unknown field "git_fetch"`)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		f.serveAdmin(w, r)
	}))
	t.Cleanup(admin.Close)
	var logs bytes.Buffer
	c, err := NewClient(ClientOptions{URL: admin.URL, Token: "admin-secret", CheckInterval: 10 * time.Millisecond,
		Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	require.NoError(t, err)

	cred := bearerCredential("a.test")
	cred.ReadOnly, cred.GitFetch = true, true
	p := pol("sb1", "a.test")
	p.Credentials = []sandbox.HostCredential{cred}
	require.NoError(t, c.Set(context.Background(), p))
	got := f.current().policy("sb1").credentialsFor("a.test", "443", time.Now())
	require.Len(t, got, 1)
	assert.True(t, got[0].ReadOnly)
	assert.False(t, got[0].GitFetch, "sent without the field")
	assert.EqualValues(t, 1, refusedBodies.Load())
	assert.Contains(t, logs.String(), "older read-only rule", "not silently")
	assert.Contains(t, logs.String(), "replica="+strings.TrimPrefix(admin.URL, "http://"))

	f.restart()
	runClient(t, c)
	require.Eventually(t, held(f, "sb1"), waitFor, tick, "a restore goes without it too")
	assert.EqualValues(t, 2, refusedBodies.Load())
}
