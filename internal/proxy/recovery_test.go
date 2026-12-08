package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/sandbox"
)

const (
	waitFor = 5 * time.Second
	tick    = 5 * time.Millisecond
)

// recoveryClient is a Client of the fixture's admin API that checks the
// proxy's instance every 10ms.
func recoveryClient(t *testing.T, adminURL string, reg prometheus.Registerer) *Client {
	t.Helper()
	c, err := NewClient(ClientOptions{URL: adminURL, Token: "admin-secret", CheckInterval: 10 * time.Millisecond, Registerer: reg})
	require.NoError(t, err)
	return c
}

// runClient runs c.Run until the test ends.
func runClient(t *testing.T, c *Client) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		assert.NoError(t, c.Run(ctx))
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

// resentTotal reads kojo_proxy_policies_resent_total from reg.
func resentTotal(t *testing.T, reg *prometheus.Registry) float64 {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	total := 0.0
	for _, mf := range families {
		if mf.GetName() == "kojo_proxy_policies_resent_total" {
			for _, m := range mf.GetMetric() {
				total += m.GetCounter().GetValue()
			}
		}
	}
	return total
}

// held reports whether the fixture's current proxy holds a policy for id.
func held(f *fixture, id string) func() bool {
	return func() bool { return f.current().policy(id) != nil }
}

func TestClientSendsPoliciesAgainAfterARestart(t *testing.T) {
	f, _, adminURL := adminFixture(t)
	reg := prometheus.NewRegistry()
	c := recoveryClient(t, adminURL, reg)
	ctx := context.Background()
	up := f.newUpstream("api.forge.test", true)

	require.NoError(t, c.Set(ctx, Policy{
		SandboxID: "sb1", Token: "tok",
		EgressAllow: []string{up.Entry},
		Credentials: []sandbox.HostCredential{bearerCredential(up.Entry)},
	}))
	status, _ := get(t, f.client("sb1", "tok", false), up.URL, "Authorization", "Bearer "+testPlaceholder)
	require.Equal(t, http.StatusOK, status)

	first := f.srv.Instance()
	f.restart()
	require.NotEqual(t, first, f.srv.Instance(), "a restarted proxy names a new instance")
	code, _ := f.rawConnect("api.forge.test:"+up.Port, "sb1", "tok")
	require.Equal(t, http.StatusProxyAuthRequired, code, "the new proxy does not know the sandbox")

	runClient(t, c)
	require.Eventually(t, held(f, "sb1"), waitFor, tick, "the client noticed the restart and sent the policy again")
	status, _ = get(t, f.client("sb1", "tok", false), up.URL, "Authorization", "Bearer "+testPlaceholder)
	assert.Equal(t, http.StatusOK, status, "the sandbox's requests work again")
	assert.Equal(t, "Bearer "+testSecret, up.last(t).Header.Get("Authorization"), "with its credential")
	code, _ = f.rawConnect("elsewhere.test:443", "sb1", "tok")
	assert.Equal(t, http.StatusForbidden, code, "and with its allowlist, nothing more")
	assert.Equal(t, 1.0, resentTotal(t, reg))

	// Nothing is sent again while the proxy keeps running.
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, 1.0, resentTotal(t, reg))
	c.mu.Lock()
	assert.Empty(t, c.locks, "no per-sandbox lock outlives its call")
	c.mu.Unlock()
}

func TestClientDoesNotBringBackADeletedSandbox(t *testing.T) {
	f, _, adminURL := adminFixture(t)
	c := recoveryClient(t, adminURL, nil)
	ctx := context.Background()

	require.NoError(t, c.Set(ctx, Policy{SandboxID: "sb1", Token: "t1", EgressAllow: []string{"a.test"}}))
	require.NoError(t, c.Set(ctx, Policy{SandboxID: "sb2", Token: "t2", EgressAllow: []string{"a.test"}}))
	require.NoError(t, c.Delete(ctx, "sb2"))
	assert.False(t, c.remembers("sb2"))

	f.restart()
	runClient(t, c)
	require.Eventually(t, held(f, "sb1"), waitFor, tick)
	assert.Never(t, held(f, "sb2"), 100*time.Millisecond, tick, "a deleted sandbox stays deleted")
}

// blockingRefresh returns a Refresh that blocks until release is called,
// and a channel closed when it is first entered.
func blockingRefresh() (refresh func(context.Context) ([]sandbox.HostCredential, error), entered <-chan struct{}, release func()) {
	var once sync.Once
	in, out := make(chan struct{}), make(chan struct{})
	refresh = func(context.Context) ([]sandbox.HostCredential, error) {
		once.Do(func() { close(in) })
		<-out
		return nil, nil
	}
	return refresh, in, func() { close(out) }
}

func TestASetOrDeleteDuringAResendWins(t *testing.T) {
	f, _, adminURL := adminFixture(t)
	c := recoveryClient(t, adminURL, nil)
	ctx := context.Background()

	// Refresh blocks until the test has set the sandbox's policy again.
	refresh, entered, release := blockingRefresh()
	require.NoError(t, c.Set(ctx, Policy{SandboxID: "sb1", Token: "t1", EgressAllow: []string{"old.test"}, Refresh: refresh}))
	f.restart()
	runClient(t, c)
	<-entered
	require.NoError(t, c.Set(ctx, Policy{SandboxID: "sb1", Token: "t1", EgressAllow: []string{"new.test"}}))
	release()
	assert.Never(t, func() bool {
		p := f.current().policy("sb1")
		return p == nil || !p.allows("new.test", "443") || p.allows("old.test", "443")
	}, 100*time.Millisecond, tick, "the policy being sent again does not replace the one set meanwhile")

	// The same with a delete.
	refresh, entered, release = blockingRefresh()
	require.NoError(t, c.Set(ctx, Policy{SandboxID: "sb2", Token: "t2", EgressAllow: []string{"a.test"}, Refresh: refresh}))
	f.restart()
	<-entered
	require.NoError(t, c.Delete(ctx, "sb2"))
	release()
	require.Eventually(t, held(f, "sb1"), waitFor, tick)
	assert.Never(t, held(f, "sb2"), 100*time.Millisecond, tick, "a sandbox deleted while its policy was being sent again stays deleted")
}

func TestClientResolvesCredentialsAgain(t *testing.T) {
	f, _, adminURL := adminFixture(t)
	reg := prometheus.NewRegistry()
	c := recoveryClient(t, adminURL, reg)
	up := f.newUpstream("api.forge.test", true)

	// Set ran on behalf of a request: its context carries a value the
	// credential source reads, and it has ended by the time of the restart.
	type refKey struct{}
	setCtx, cancel := context.WithCancel(context.WithValue(context.Background(), refKey{}, "reference-repo"))
	stale := bearerCredential(up.Entry)
	stale.Value, stale.Expires = "Bearer stale-token", time.Now().Add(time.Hour)
	refresh := func(ctx context.Context) ([]sandbox.HostCredential, error) {
		if ctx.Value(refKey{}) != "reference-repo" {
			return nil, errors.New("refresh lost the values of the context Set got")
		}
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("refresh got an ended context: %w", err)
		}
		fresh := bearerCredential(up.Entry)
		fresh.Value, fresh.Expires = "Bearer fresh-token", time.Now().Add(time.Hour)
		return []sandbox.HostCredential{fresh}, nil
	}
	require.NoError(t, c.Set(setCtx, Policy{
		SandboxID: "sb1", Token: "tok", EgressAllow: []string{up.Entry},
		Credentials: []sandbox.HostCredential{stale}, Refresh: refresh,
	}))
	cancel()

	f.restart()
	runClient(t, c)
	require.Eventually(t, held(f, "sb1"), waitFor, tick)
	status, _ := get(t, f.client("sb1", "tok", false), up.URL, "Authorization", "Bearer "+testPlaceholder)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, "Bearer fresh-token", up.last(t).Header.Get("Authorization"), "the re-sent policy carries the value resolved again")

	// The fresh value is what the client remembers: a second restart whose
	// Refresh fails still sends it, not the stale one.
	c.mu.Lock()
	c.policies["sb1"].policy.Refresh = func(context.Context) ([]sandbox.HostCredential, error) {
		return nil, errors.New("the forge is down")
	}
	c.mu.Unlock()
	f.restart()
	require.Eventually(t, held(f, "sb1"), waitFor, tick)
	status, _ = get(t, f.client("sb1", "tok", false), up.URL, "Authorization", "Bearer "+testPlaceholder)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, "Bearer fresh-token", up.last(t).Header.Get("Authorization"))
	assert.Equal(t, 2.0, resentTotal(t, reg))
}

func TestClientNeverResendsAnExpiredValue(t *testing.T) {
	f, _, adminURL := adminFixture(t)
	c := recoveryClient(t, adminURL, nil)
	ctx := context.Background()

	lasting := bearerCredential("api.forge.test")
	expired := bearerCredential("git.forge.test")
	expired.Name, expired.Expires = "git", time.Now().Add(-time.Minute)
	creds := []sandbox.HostCredential{lasting, expired}
	failing := func(context.Context) ([]sandbox.HostCredential, error) { return nil, errors.New("the forge is down") }
	// sb1 has no Refresh; sb2's fails. Both keep what has not expired.
	require.NoError(t, c.Set(ctx, Policy{SandboxID: "sb1", Token: "t", EgressAllow: []string{"*.forge.test"}, Credentials: creds}))
	require.NoError(t, c.Set(ctx, Policy{SandboxID: "sb2", Token: "t", EgressAllow: []string{"*.forge.test"}, Credentials: creds, Refresh: failing}))

	f.restart()
	runClient(t, c)
	for _, id := range []string{"sb1", "sb2"} {
		require.Eventually(t, held(f, id), waitFor, tick, id)
		p := f.current().policy(id)
		require.Len(t, p.creds, 1, id)
		assert.Equal(t, "github", p.creds[0].Name, "%s: the expired credential is left out", id)
		assert.True(t, p.allows("git.forge.test", "443"), "%s: the allowlist is whole", id)
	}
}

func TestClientForgetsASandboxThatIsGone(t *testing.T) {
	f, _, adminURL := adminFixture(t)
	c := recoveryClient(t, adminURL, nil)
	ctx := context.Background()

	gone := func(context.Context) ([]sandbox.HostCredential, error) {
		return nil, fmt.Errorf("docker: %w", sandbox.ErrNotFound)
	}
	require.NoError(t, c.Set(ctx, Policy{SandboxID: "sb1", Token: "t", EgressAllow: []string{"a.test"}, Refresh: gone}))
	require.NoError(t, c.Set(ctx, Policy{SandboxID: "sb2", Token: "t", EgressAllow: []string{"a.test"}}))

	f.restart()
	runClient(t, c)
	require.Eventually(t, held(f, "sb2"), waitFor, tick)
	require.Eventually(t, func() bool { return !c.remembers("sb1") }, waitFor, tick, "a sandbox the driver no longer finds is forgotten")
	assert.Nil(t, f.current().policy("sb1"), "and its policy is not sent")
}

func TestAnyAnswerFromANewInstanceStartsTheResend(t *testing.T) {
	f, _, adminURL := adminFixture(t)
	// The periodic check is out of the picture.
	c, err := NewClient(ClientOptions{URL: adminURL, Token: "admin-secret", CheckInterval: time.Hour})
	require.NoError(t, err)
	ctx := context.Background()

	require.NoError(t, c.Set(ctx, Policy{SandboxID: "sb1", Token: "t", EgressAllow: []string{"a.test"}}))
	// Set's answer named an instance, which wakes Run; that wake-up is not
	// the one under test. It is taken here, before Run starts: nothing else
	// can take it yet, and nothing sends another until an answer names a
	// new instance. Taken after Run's first check, as this test did, it may
	// already be Run's: the check it starts then runs after the restart
	// below and sends the policy with nothing having told the client.
	select {
	case <-c.wake:
	default:
		require.FailNow(t, "Set's answer named an instance and did not wake Run")
	}
	runClient(t, c)
	// Run's first check finds the proxy holding everything and says so. It
	// is the check's last request, so Run then waits.
	require.Eventually(t, func() bool { return f.current().Status().Synced }, waitFor, tick)
	f.restart()
	assert.Never(t, held(f, "sb1"), 100*time.Millisecond, tick, "nothing has told the client yet")

	_, err = c.Endpoint(ctx)
	require.NoError(t, err)
	require.Eventually(t, held(f, "sb1"), waitFor, tick, "the endpoint's answer named a new instance")
}

func TestTwoReplicasEndWithTheNewerPolicy(t *testing.T) {
	for _, order := range []string{"older first", "newer first"} {
		t.Run(order, func(t *testing.T) {
			f, _, adminURL := adminFixture(t)
			ctx := context.Background()
			// Replica a set the sandbox's policy, then its session moved to
			// replica b, which set it again. Both remember it.
			a, b := recoveryClient(t, adminURL, nil), recoveryClient(t, adminURL, nil)
			require.NoError(t, a.Set(ctx, Policy{SandboxID: "sb1", Token: "t", EgressAllow: []string{"a.test"}}))
			require.NoError(t, b.Set(ctx, Policy{SandboxID: "sb1", Token: "t", EgressAllow: []string{"b.test"}}))

			f.restart()
			first, second := a, b
			if order == "newer first" {
				first, second = b, a
			}
			runClient(t, first)
			require.Eventually(t, held(f, "sb1"), waitFor, tick)
			runClient(t, second)
			require.Eventually(t, func() bool {
				p := f.current().policy("sb1")
				return p != nil && p.allows("b.test", "443") && !p.allows("a.test", "443")
			}, waitFor, tick, "the policy replica b set wins")
			if order == "newer first" {
				require.Eventually(t, func() bool { return !a.remembers("sb1") }, waitFor, tick,
					"replica a learns that the sandbox is no longer its own")
			}
		})
	}
}

func TestServerRestore(t *testing.T) {
	srv, err := New(Options{})
	require.NoError(t, err)
	ctx := context.Background()
	pol := func(host string) Policy { return Policy{SandboxID: "sb1", Token: "t", EgressAllow: []string{host}} }
	t1 := time.Now()
	t2, t3 := t1.Add(time.Second), t1.Add(2*time.Second)

	_, err = srv.Restore(ctx, pol("a.test"), time.Time{})
	require.Error(t, err, "a restore names when the policy was set")
	_, err = srv.Restore(ctx, Policy{SandboxID: "sb1"}, t1)
	require.Error(t, err, "a restored policy is checked like any other")

	applied, err := srv.Restore(ctx, pol("two.test"), t2)
	require.NoError(t, err)
	assert.True(t, applied, "nothing held")
	applied, _ = srv.Restore(ctx, pol("one.test"), t1)
	assert.False(t, applied, "an older restore does not replace a newer one")
	assert.True(t, srv.policy("sb1").allows("two.test", "443"))
	applied, _ = srv.Restore(ctx, pol("two-again.test"), t2)
	assert.True(t, applied, "the same policy sent again, with fresh credentials, applies")
	applied, _ = srv.Restore(ctx, pol("three.test"), t3)
	assert.True(t, applied)

	require.NoError(t, srv.Set(ctx, pol("set.test")))
	applied, _ = srv.Restore(ctx, pol("later.test"), time.Now().Add(time.Hour))
	assert.False(t, applied, "a policy set on this instance is never replaced by a restore")
	assert.True(t, srv.policy("sb1").allows("set.test", "443"))

	other, err := New(Options{})
	require.NoError(t, err)
	assert.NotEqual(t, srv.Instance(), other.Instance())
	assert.Len(t, srv.Instance(), 24)
}

func TestAdminAPIInstanceAndRestore(t *testing.T) {
	f, _, adminURL := adminFixture(t)
	do := func(method, path, token, body string) (*http.Response, string) {
		req, err := http.NewRequestWithContext(t.Context(), method, adminURL+path, strings.NewReader(body))
		require.NoError(t, err)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp, string(data)
	}
	instance := f.srv.Instance()

	resp, body := do(http.MethodGet, "/v1/instance", "admin-secret", "")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.JSONEq(t, `{"instance":"`+instance+`"}`, body)
	assert.Equal(t, instance, resp.Header.Get(InstanceHeader))
	resp, _ = do(http.MethodGet, "/v1/endpoint", "admin-secret", "")
	assert.Equal(t, instance, resp.Header.Get(InstanceHeader), "every authenticated answer names the instance")

	resp, _ = do(http.MethodGet, "/v1/instance", "", "")
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Empty(t, resp.Header.Get(InstanceHeader), "an unauthenticated answer does not")
	resp, _ = do(http.MethodGet, "/healthz", "", "")
	assert.Empty(t, resp.Header.Get(InstanceHeader))

	setAt := "2026-12-03T10:00:00.123456789Z"
	resp, _ = do(http.MethodPut, "/v1/policies/sb1?restore="+setAt, "admin-secret", `{"token":"t","egress_allow":["a.test"]}`)
	assert.Equal(t, http.StatusNoContent, resp.StatusCode)
	assert.True(t, f.srv.policy("sb1").allows("a.test", "443"))
	resp, _ = do(http.MethodPut, "/v1/policies/sb1?restore=2026-12-03T09:00:00Z", "admin-secret", `{"token":"t","egress_allow":["older.test"]}`)
	assert.Equal(t, http.StatusConflict, resp.StatusCode)
	resp, body = do(http.MethodPut, "/v1/policies/sb1?restore=yesterday", "admin-secret", `{"token":"t"}`)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Contains(t, body, "RFC 3339")
	resp, _ = do(http.MethodPut, "/v1/policies/sb1?restore=", "admin-secret", `{"token":"t"}`)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

	resp, _ = do(http.MethodPut, "/v1/policies/sb1", "admin-secret", `{"token":"t","egress_allow":["set.test"]}`)
	assert.Equal(t, http.StatusNoContent, resp.StatusCode)
	resp, body = do(http.MethodPut, "/v1/policies/sb1?restore=2030-01-01T00:00:00Z", "admin-secret", `{"token":"t"}`)
	assert.Equal(t, http.StatusConflict, resp.StatusCode)
	assert.Contains(t, body, "newer policy")
	assert.True(t, f.srv.policy("sb1").allows("set.test", "443"))
}

func TestClientReport(t *testing.T) {
	f, c, _ := adminFixture(t)
	rep, err := c.Report(context.Background())
	require.NoError(t, err)
	require.Len(t, rep.Replicas, 1)
	assert.Equal(t, f.srv.Instance(), rep.Replicas[0].Instance)
	f.restart()
	rep, err = c.Report(context.Background())
	require.NoError(t, err)
	assert.Equal(t, f.srv.Instance(), rep.Replicas[0].Instance)

	_, err = NewClient(ClientOptions{URL: "http://127.0.0.1:1", Token: "t", Registerer: prometheus.NewRegistry()})
	require.NoError(t, err)
	reg := prometheus.NewRegistry()
	_, err = NewClient(ClientOptions{URL: "http://127.0.0.1:1", Token: "t", Registerer: reg})
	require.NoError(t, err)
	_, err = NewClient(ClientOptions{URL: "http://127.0.0.1:1", Token: "t", Registerer: reg})
	require.NoError(t, err, "a second client on the same registry shares the counter")
}
