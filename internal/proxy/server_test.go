package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	testSecret      = "ghs_REAL-secret-value"
	testPlaceholder = "kojo-placeholder-github"
)

func bearerCredential(host string) sandbox.HostCredential {
	return sandbox.HostCredential{
		Name: "github", Host: host, Header: "Authorization",
		Value: "Bearer " + testSecret, Placeholder: testPlaceholder,
	}
}

func TestPlainHTTPAllowAndDeny(t *testing.T) {
	f := newFixture(t, nil)
	allowed := f.newUpstream("allowed.test", false)
	denied := f.newUpstream("denied.test", false)
	f.set(Policy{SandboxID: "sb1", Token: "tok", EgressAllow: []string{allowed.Entry}})
	c := f.client("sb1", "tok", false)

	status, body := get(t, c, allowed.URL+"/hello")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, "upstream allowed.test /hello ", body)
	d := f.lastDecision()
	assert.True(t, d.Allowed)
	assert.Equal(t, ReasonAllowed, d.Reason)
	assert.Equal(t, "sb1", d.SandboxID)
	assert.Equal(t, "allowed.test", d.Host)
	assert.Equal(t, http.MethodGet, d.Method)
	assert.False(t, d.Time.IsZero())
	assert.Empty(t, allowed.last(t).Header.Get("Proxy-Authorization"), "proxy credentials must not reach the upstream")

	status, body = get(t, c, denied.URL+"/hello")
	assert.Equal(t, http.StatusForbidden, status)
	assert.Contains(t, body, `"`+denied.Entry+`"`)
	assert.Contains(t, body, "not allowed")
	assert.Empty(t, denied.requests(), "a denied request must not reach the upstream")
	d = f.lastDecision()
	assert.False(t, d.Allowed)
	assert.Equal(t, ReasonDeniedHost, d.Reason)
}

func TestDenyAllIsTheDefault(t *testing.T) {
	f := newFixture(t, nil)
	up := f.newUpstream("anything.test", false)
	f.set(Policy{SandboxID: "sb1", Token: "tok"})
	status, _ := get(t, f.client("sb1", "tok", false), up.URL)
	assert.Equal(t, http.StatusForbidden, status)

	code, body := f.rawConnect("anything.test:443", "sb1", "tok")
	assert.Equal(t, http.StatusForbidden, code)
	assert.Contains(t, body, `"anything.test:443"`)
	assert.Empty(t, up.requests())
}

func TestWildcardAndCaseAndPort(t *testing.T) {
	f := newFixture(t, nil)
	sub := f.newUpstream("api.Wild.test", false)
	deep := f.newUpstream("a.b.wild.test", false)
	apex := f.newUpstream("wild.test", false)
	lookalike := f.newUpstream("notwild.test", false)
	// Each upstream listens on a port of its own, which the wildcard names.
	var allow []string
	for _, u := range []*upstream{sub, deep, apex, lookalike} {
		allow = append(allow, "*.WILD.test:"+u.Port)
	}
	f.set(Policy{SandboxID: "sb1", Token: "tok", EgressAllow: allow})
	c := f.client("sb1", "tok", false)

	for _, u := range []*upstream{sub, deep} {
		status, _ := get(t, c, u.URL)
		assert.Equal(t, http.StatusOK, status, u.URL)
	}
	for _, u := range []*upstream{apex, lookalike} {
		status, _ := get(t, c, u.URL)
		assert.Equal(t, http.StatusForbidden, status, u.URL)
	}
}

// TestPortsInTheAllowlist: an entry without a port allows 443 and 80 only,
// "host:port" allows that port only, and a credential is set only on the
// ports its own host entry names.
func TestPortsInTheAllowlist(t *testing.T) {
	f := newFixture(t, nil)
	plain := f.newUpstream("ports.test", false)
	other := "1"
	if plain.Port == other {
		other = "2"
	}
	c := f.client("sb1", "tok", false)

	f.set(Policy{SandboxID: "sb1", Token: "tok", EgressAllow: []string{"ports.test", "ports.test:" + other}})
	status, body := get(t, c, plain.URL)
	assert.Equal(t, http.StatusForbidden, status, "an entry without a port does not allow %s", plain.Port)
	assert.Contains(t, body, `"`+plain.Entry+`"`)
	assert.Empty(t, plain.requests())
	code, _ := f.rawConnect("ports.test:22", "sb1", "tok")
	assert.Equal(t, http.StatusForbidden, code, "nor a CONNECT to another port")
	code, _ = f.rawConnect("ports.test:443", "sb1", "tok")
	assert.NotEqual(t, http.StatusForbidden, code, "it allows 443 (nothing listens there: not a refusal)")
	code, _ = f.rawConnect("ports.test:80", "sb1", "tok")
	assert.NotEqual(t, http.StatusForbidden, code, "and 80")

	f.set(Policy{SandboxID: "sb1", Token: "tok", EgressAllow: []string{plain.Entry}})
	status, _ = get(t, c, plain.URL)
	assert.Equal(t, http.StatusOK, status, "host:port allows that port")
	code, _ = f.rawConnect("ports.test:443", "sb1", "tok")
	assert.Equal(t, http.StatusForbidden, code, "and only that port")

	// A credential for the host without a port is not set on another port,
	// even when the allowlist names that port.
	api := f.newUpstream("api.ports.test", true)
	f.set(Policy{
		SandboxID: "sb1", Token: "tok",
		EgressAllow: []string{api.Entry},
		Credentials: []sandbox.HostCredential{bearerCredential("api.ports.test")},
	})
	status, _ = get(t, f.client("sb1", "tok", true), api.URL)
	require.Equal(t, http.StatusOK, status)
	assert.Empty(t, api.last(t).Header.Get("Authorization"), "the credential is for 443 and 80")
	assert.Empty(t, f.lastDecision().Injected)

	f.set(Policy{
		SandboxID: "sb1", Token: "tok",
		EgressAllow: []string{api.Entry},
		Credentials: []sandbox.HostCredential{bearerCredential(api.Entry)},
	})
	status, _ = get(t, f.client("sb1", "tok", false), api.URL)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, "Bearer "+testSecret, api.last(t).Header.Get("Authorization"), "a credential for host:port is set there")

	// And one for host:port is set nowhere else.
	r, err := compile(Policy{SandboxID: "sb1", Token: "tok", Credentials: []sandbox.HostCredential{bearerCredential("forge.test:3000")}})
	require.NoError(t, err)
	now := time.Now()
	assert.Len(t, r.credentialsFor("forge.test", "3000", now), 1)
	assert.Empty(t, r.credentialsFor("forge.test", "443", now))
	assert.Empty(t, r.credentialsFor("forge.test", "80", now))
	assert.False(t, r.intercepts("forge.test", "443"))
	assert.True(t, r.intercepts("forge.test", "3000"))
}

func TestMatchHost(t *testing.T) {
	cases := []struct {
		pattern, host string
		want          bool
	}{
		{"example.com", "example.com", true},
		{"example.com", "api.example.com", false},
		{"*.example.com", "api.example.com", true},
		{"*.example.com", "a.b.example.com", true},
		{"*.example.com", "example.com", false},
		{"*.example.com", "badexample.com", false},
		{"*.example.com", ".example.com", false},
		{"10.0.0.1", "10.0.0.1", true},
		// A request's host as the sandbox wrote it, normalized: ASCII
		// letters lower-cased, nothing else. strings.ToLower took U+0130
		// for i and the Kelvin sign for k.
		{"*.kojo-ci.example", normalizeHost("EVIL.KOJO-CI.EXAMPLE"), true},
		{"*.kojo-ci.example", normalizeHost("evil.kojo-cİ.example"), false},
		{"*.kojo-ki.example", normalizeHost("evil.kojo-Ki.example"), false},
		{"*.kojo-ci.example", normalizeHost("a%b.kojo-ci.example"), false},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, matchHost(tc.pattern, tc.host), "%s vs %s", tc.pattern, tc.host)
	}
	// An entry is normalized the same way: one written outside ASCII
	// matches nothing.
	e, err := parseEntry("*.KOJO-Cİ.example")
	require.NoError(t, err)
	assert.Equal(t, "*.kojo-cİ.example", e.host)
	assert.False(t, e.matches(normalizeHost("evil.kojo-cİ.example"), "443"))
	assert.False(t, e.matches("evil.kojo-ci.example", "443"))
}

func TestCompileRefusesBadPolicies(t *testing.T) {
	good := Policy{SandboxID: "sb1", Token: "tok", EgressAllow: []string{"Example.com:443", "*.example.org.", "forge.test:3000"}}
	r, err := compile(good)
	require.NoError(t, err)
	assert.Equal(t, []entry{{host: "example.com", port: "443"}, {host: "*.example.org"}, {host: "forge.test", port: "3000"}}, r.allow)

	bad := map[string]Policy{
		"no sandbox ID":       {Token: "t"},
		"colon in sandbox ID": {SandboxID: "a:b", Token: "t"},
		"no token":            {SandboxID: "sb"},
		"URL as a host":       {SandboxID: "sb", Token: "t", EgressAllow: []string{"https://example.com"}},
		"inner wildcard":      {SandboxID: "sb", Token: "t", EgressAllow: []string{"api.*.example.com"}},
		"bare wildcard":       {SandboxID: "sb", Token: "t", EgressAllow: []string{"*"}},
		"empty host":          {SandboxID: "sb", Token: "t", EgressAllow: []string{" "}},
		"port zero":           {SandboxID: "sb", Token: "t", EgressAllow: []string{"example.com:0"}},
		"port too high":       {SandboxID: "sb", Token: "t", EgressAllow: []string{"example.com:65536"}},
		"port by name":        {SandboxID: "sb", Token: "t", EgressAllow: []string{"example.com:https"}},
		"empty port":          {SandboxID: "sb", Token: "t", EgressAllow: []string{"example.com:"}},
		"port with a zero":    {SandboxID: "sb", Token: "t", EgressAllow: []string{"example.com:0443"}},
		"no host before port": {SandboxID: "sb", Token: "t", EgressAllow: []string{":443"}},
		"credential port":     {SandboxID: "sb", Token: "t", Credentials: []sandbox.HostCredential{{Name: "x", Host: "example.com:99999", Value: "v"}}},
		"header injection": {SandboxID: "sb", Token: "t", Credentials: []sandbox.HostCredential{
			{Name: "x", Host: "example.com", Value: "Bearer a\r\nX-Evil: 1"}}},
		"bad header name": {SandboxID: "sb", Token: "t", Credentials: []sandbox.HostCredential{
			{Name: "x", Host: "example.com", Header: "Bad Header", Value: "v"}}},
		"empty value": {SandboxID: "sb", Token: "t", Credentials: []sandbox.HostCredential{
			{Name: "x", Host: "example.com"}}},
	}
	for name, p := range bad {
		_, err := compile(p)
		assert.Error(t, err, name)
	}
}

func TestProxyAuthenticationRequired(t *testing.T) {
	f := newFixture(t, nil)
	up := f.newUpstream("allowed.test", false)
	f.set(Policy{SandboxID: "sb1", Token: "tok", EgressAllow: []string{up.Entry}})

	cases := map[string]*http.Client{
		"no credentials":  f.client("", "", false),
		"wrong token":     f.client("sb1", "nope", false),
		"unknown sandbox": f.client("ghost", "tok", false),
	}
	for name, c := range cases {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, up.URL, nil)
		require.NoError(t, err)
		resp, err := c.Do(req)
		require.NoError(t, err, name)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusProxyAuthRequired, resp.StatusCode, name)
		assert.Contains(t, resp.Header.Get("Proxy-Authenticate"), "Basic", name)
		assert.Equal(t, ReasonUnauthenticated, f.lastDecision().Reason, name)
	}
	assert.Empty(t, up.requests())

	code, _ := f.rawConnect("allowed.test:443", "", "")
	assert.Equal(t, http.StatusProxyAuthRequired, code)
	code, _ = f.rawConnect("allowed.test:443", "sb1", "wrong")
	assert.Equal(t, http.StatusProxyAuthRequired, code)
}

func TestBlindTunnelWhenNoCredential(t *testing.T) {
	f := newFixture(t, nil)
	up := f.newUpstream("plain.test", true)
	f.set(Policy{SandboxID: "sb1", Token: "tok", EgressAllow: []string{up.Entry}})
	c := f.client("sb1", "tok", true)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, up.URL+"/x", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+testPlaceholder)
	resp, err := c.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NotNil(t, resp.TLS)
	issuer := resp.TLS.PeerCertificates[0].Issuer.CommonName
	assert.Equal(t, f.upCA.Certificate().Subject.CommonName, issuer)
	assert.NotEqual(t, f.srv.CA().Certificate().SerialNumber, resp.TLS.PeerCertificates[len(resp.TLS.PeerCertificates)-1].SerialNumber,
		"a host without a credential must not be intercepted")
	assert.Equal(t, "Bearer "+testPlaceholder, up.last(t).Header.Get("Authorization"), "a blind tunnel changes nothing")

	d := f.lastDecision()
	assert.Equal(t, http.MethodConnect, d.Method)
	assert.True(t, d.Allowed)
	assert.False(t, d.Intercepted)
	assert.Empty(t, d.Injected)
}

func TestBlindTunnelIsNotTrustedByProxyCAOnly(t *testing.T) {
	f := newFixture(t, nil)
	up := f.newUpstream("plain.test", true)
	f.set(Policy{SandboxID: "sb1", Token: "tok", EgressAllow: []string{up.Entry}})
	// A client that trusts only the proxy CA must fail: the certificate it
	// sees is the upstream's own.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, up.URL, nil)
	require.NoError(t, err)
	resp, err := f.client("sb1", "tok", false).Do(req)
	if err == nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err)
	assert.Contains(t, err.Error(), "certificate")
}

func TestInterceptInjectsCredential(t *testing.T) {
	f := newFixture(t, nil)
	up := f.newUpstream("api.forge.test", true)
	f.set(Policy{
		SandboxID: "sb1", Token: "tok",
		EgressAllow: []string{up.Entry},
		Credentials: []sandbox.HostCredential{bearerCredential(up.Entry)},
	})
	// Only the proxy CA is trusted: the request works only when intercepted.
	c := f.client("sb1", "tok", false)
	basic := func(userpass string) string {
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(userpass))
	}

	cases := []struct {
		name     string
		header   string
		want     string
		injected bool
	}{
		{"no header", "", "Bearer " + testSecret, true},
		{"bearer placeholder", "Bearer " + testPlaceholder, "Bearer " + testSecret, true},
		{"token placeholder", "token " + testPlaceholder, "Bearer " + testSecret, true},
		{"basic placeholder", basic("x-access-token:" + testPlaceholder), "Bearer " + testSecret, true},
		{"someone else's header", "Bearer own-token", "Bearer own-token", false},
		{"basic without placeholder", basic("user:pass"), basic("user:pass"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hdr []string
			if tc.header != "" {
				hdr = []string{"Authorization", tc.header}
			}
			status, body := get(t, c, up.URL+"/repos", hdr...)
			require.Equal(t, http.StatusOK, status, body)
			got := up.last(t)
			assert.Equal(t, tc.want, got.Header.Get("Authorization"))
			assert.Equal(t, "/repos", got.Path)
			assert.NotContains(t, body, testSecret)
			d := f.lastDecision()
			assert.True(t, d.Allowed)
			assert.True(t, d.Intercepted)
			if tc.injected {
				assert.Equal(t, []string{"github"}, d.Injected)
			} else {
				assert.Empty(t, d.Injected)
			}
		})
	}
}

func TestInterceptServesProxyCALeaf(t *testing.T) {
	f := newFixture(t, nil)
	up := f.newUpstream("api.forge.test", true)
	f.set(Policy{
		SandboxID: "sb1", Token: "tok",
		EgressAllow: []string{up.Entry},
		Credentials: []sandbox.HostCredential{bearerCredential(up.Entry)},
	})
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, up.URL, nil)
	require.NoError(t, err)
	resp, err := f.client("sb1", "tok", false).Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.NotNil(t, resp.TLS)
	leaf := resp.TLS.PeerCertificates[0]
	assert.Equal(t, []string{"api.forge.test"}, leaf.DNSNames)
	assert.Equal(t, f.srv.CA().Certificate().Subject.CommonName, leaf.Issuer.CommonName)
}

func TestInterceptIgnoresInnerHostHeader(t *testing.T) {
	f := newFixture(t, nil)
	up := f.newUpstream("api.forge.test", true)
	other := f.newUpstream("other.test", true)
	f.set(Policy{
		SandboxID: "sb1", Token: "tok",
		EgressAllow: []string{up.Entry},
		Credentials: []sandbox.HostCredential{bearerCredential(up.Entry)},
	})
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, up.URL+"/x", nil)
	require.NoError(t, err)
	// The request line goes to api.forge.test, the Host header names another
	// host. The credential must only ever go to the CONNECT target.
	req.Host = "other.test:" + other.Port
	resp, err := f.client("sb1", "tok", false).Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Empty(t, other.requests())
	got := up.last(t)
	assert.Equal(t, "api.forge.test:"+up.Port, got.Host)
	assert.Equal(t, "Bearer "+testSecret, got.Header.Get("Authorization"))
}

func TestPlainHTTPInjection(t *testing.T) {
	f := newFixture(t, nil)
	up := f.newUpstream("registry.test", false)
	f.set(Policy{
		SandboxID: "sb1", Token: "tok",
		EgressAllow: []string{up.Entry},
		Credentials: []sandbox.HostCredential{{
			Name: "npm", Host: up.Entry, Header: "X-Api-Key", Value: "real-key", Placeholder: "kojo-placeholder-npm",
		}},
	})
	c := f.client("sb1", "tok", false)

	status, _ := get(t, c, up.URL)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, "real-key", up.last(t).Header.Get("X-Api-Key"))
	assert.Equal(t, []string{"npm"}, f.lastDecision().Injected)
	assert.False(t, f.lastDecision().Intercepted)

	status, _ = get(t, c, up.URL, "X-Api-Key", "kojo-placeholder-npm")
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, "real-key", up.last(t).Header.Get("X-Api-Key"))

	status, _ = get(t, c, up.URL, "X-Api-Key", "mine")
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, "mine", up.last(t).Header.Get("X-Api-Key"))
	assert.Empty(t, f.lastDecision().Injected)
}

func TestWildcardCredentialHost(t *testing.T) {
	f := newFixture(t, nil)
	up := f.newUpstream("pkg.forge.test", true)
	f.set(Policy{
		SandboxID: "sb1", Token: "tok",
		EgressAllow: []string{"*.forge.test:" + up.Port},
		Credentials: []sandbox.HostCredential{bearerCredential("*.forge.test:" + up.Port)},
	})
	status, _ := get(t, f.client("sb1", "tok", false), up.URL)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, "Bearer "+testSecret, up.last(t).Header.Get("Authorization"))
}

func TestCredentialDoesNotAllowItsHost(t *testing.T) {
	f := newFixture(t, nil)
	up := f.newUpstream("api.forge.test", true)
	f.set(Policy{SandboxID: "sb1", Token: "tok", Credentials: []sandbox.HostCredential{bearerCredential(up.Entry)}})
	code, body := f.rawConnect("api.forge.test:"+up.Port, "sb1", "tok")
	assert.Equal(t, http.StatusForbidden, code)
	assert.Contains(t, body, "api.forge.test")
	assert.Empty(t, up.requests())
}

func TestExpiredCredentialIsNotInjected(t *testing.T) {
	f := newFixture(t, nil)
	up := f.newUpstream("api.forge.test", true)
	cred := bearerCredential(up.Entry)
	cred.Expires = time.Now().Add(-time.Minute)
	f.set(Policy{SandboxID: "sb1", Token: "tok", EgressAllow: []string{up.Entry}, Credentials: []sandbox.HostCredential{cred}})
	status, _ := get(t, f.client("sb1", "tok", false), up.URL)
	require.Equal(t, http.StatusOK, status)
	assert.Empty(t, up.last(t).Header.Get("Authorization"))
	assert.Empty(t, f.lastDecision().Injected)
}

func TestPolicyReplaceAndDelete(t *testing.T) {
	f := newFixture(t, nil)
	api := f.newUpstream("api.forge.test", true)
	plain := f.newUpstream("plain.test", false)
	ctx := context.Background()
	f.set(Policy{
		SandboxID: "sb1", Token: "tok",
		EgressAllow: []string{api.Entry, plain.Entry},
		Credentials: []sandbox.HostCredential{bearerCredential(api.Entry)},
	})
	c := f.client("sb1", "tok", false)

	status, _ := get(t, c, api.URL)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, "Bearer "+testSecret, api.last(t).Header.Get("Authorization"))

	// A refreshed token applies to the connection that is already open.
	rotated := bearerCredential(api.Entry)
	rotated.Value = "Bearer rotated"
	f.set(Policy{SandboxID: "sb1", Token: "tok", EgressAllow: []string{api.Entry}, Credentials: []sandbox.HostCredential{rotated}})
	status, _ = get(t, c, api.URL)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, "Bearer rotated", api.last(t).Header.Get("Authorization"))

	// The replacement dropped plain.test.
	status, _ = get(t, c, plain.URL)
	assert.Equal(t, http.StatusForbidden, status)

	// A narrower policy also cuts off the open intercepted connection.
	f.set(Policy{SandboxID: "sb1", Token: "tok", EgressAllow: []string{plain.Entry}})
	before := len(api.requests())
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, api.URL, nil)
	require.NoError(t, err)
	if resp, err := c.Do(req); err == nil {
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	}
	assert.Len(t, api.requests(), before)
	status, _ = get(t, c, plain.URL)
	assert.Equal(t, http.StatusOK, status)

	require.NoError(t, f.srv.Delete(ctx, "sb1"))
	status, _ = get(t, c, plain.URL)
	assert.Equal(t, http.StatusProxyAuthRequired, status)
	require.NoError(t, f.srv.Delete(ctx, "sb1"), "deleting an unknown sandbox is not an error")
	require.NoError(t, f.srv.Delete(ctx, "never-existed"))
}

func TestDeleteCutsOffInterceptedConnection(t *testing.T) {
	f := newFixture(t, nil)
	api := f.newUpstream("api.forge.test", true)
	f.set(Policy{
		SandboxID: "sb1", Token: "tok",
		EgressAllow: []string{api.Entry},
		Credentials: []sandbox.HostCredential{bearerCredential(api.Entry)},
	})
	c := f.client("sb1", "tok", false)
	status, _ := get(t, c, api.URL)
	require.Equal(t, http.StatusOK, status)

	require.NoError(t, f.srv.Delete(context.Background(), "sb1"))
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, api.URL, nil)
	require.NoError(t, err)
	if resp, err := c.Do(req); err == nil {
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	}
	assert.Len(t, api.requests(), 1, "no request may pass after the policy is deleted")
}

func TestPoliciesAreIsolated(t *testing.T) {
	f := newFixture(t, nil)
	a := f.newUpstream("a.test", false)
	b := f.newUpstream("b.test", false)
	f.set(Policy{SandboxID: "sb-a", Token: "ta", EgressAllow: []string{a.Entry}})
	f.set(Policy{SandboxID: "sb-b", Token: "tb", EgressAllow: []string{b.Entry}})

	status, _ := get(t, f.client("sb-a", "ta", false), a.URL)
	assert.Equal(t, http.StatusOK, status)
	status, _ = get(t, f.client("sb-a", "ta", false), b.URL)
	assert.Equal(t, http.StatusForbidden, status)
	status, _ = get(t, f.client("sb-b", "tb", false), b.URL)
	assert.Equal(t, http.StatusOK, status)
	// One sandbox's token does not open another sandbox's policy.
	status, _ = get(t, f.client("sb-b", "ta", false), b.URL)
	assert.Equal(t, http.StatusProxyAuthRequired, status)
}

func TestNonProxyRequests(t *testing.T) {
	f := newFixture(t, nil)
	direct := &http.Client{Transport: &http.Transport{Proxy: nil}}
	status, body := get(t, direct, f.url+"/healthz")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, HealthBody, body)
	status, body = get(t, direct, f.url+"/anything")
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Contains(t, body, "forward proxy")
}

func TestEndpoint(t *testing.T) {
	f := newFixture(t, nil)
	ep, err := f.srv.Endpoint(context.Background())
	require.NoError(t, err)
	assert.Equal(t, f.url, ep.URL)
	assert.Equal(t, f.srv.CA().CertPEM(), ep.CACertPEM)

	bare, err := New(Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = bare.Close() })
	_, err = bare.Endpoint(context.Background())
	assert.Error(t, err, "no advertise URL and no listener yet")

	for _, bad := range []string{"kojo:3128", "https://kojo:3128", "http://user:pw@kojo:3128", "http://kojo:3128/path"} {
		_, err := New(Options{AdvertiseURL: bad})
		assert.Error(t, err, bad)
	}
}

func TestMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	f := newFixture(t, func(o *Options) { o.Registerer = reg })
	up := f.newUpstream("allowed.test", false)
	f.set(Policy{SandboxID: "sb1", Token: "tok", EgressAllow: []string{up.Entry}})
	c := f.client("sb1", "tok", false)
	get(t, c, up.URL)
	get(t, c, up.URL)
	get(t, c, "http://denied.test/")
	get(t, f.client("sb1", "bad", false), up.URL)

	counts := counterValues(t, reg)
	assert.Equal(t, map[string]float64{ReasonAllowed: 2, ReasonDeniedHost: 1, ReasonUnauthenticated: 1}, counts)

	// A second server on the same registry shares the counter.
	again, err := New(Options{Registerer: reg})
	require.NoError(t, err)
	t.Cleanup(func() { _ = again.Close() })
	assert.Same(t, f.srv.requests, again.requests)
}

// counterValues reads kojo_proxy_requests_total by decision.
func counterValues(t *testing.T, reg *prometheus.Registry) map[string]float64 {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	out := map[string]float64{}
	for _, mf := range families {
		if mf.GetName() != "kojo_proxy_requests_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "decision" {
					out[l.GetValue()] = m.GetCounter().GetValue()
				}
			}
		}
	}
	return out
}

func TestConcurrentUse(t *testing.T) {
	f := newFixture(t, nil)
	api := f.newUpstream("api.forge.test", true)
	plain := f.newUpstream("plain.test", false)
	const sandboxes, rounds = 8, 15

	policy := func(i int, value string) Policy {
		cred := bearerCredential(api.Entry)
		cred.Value = value
		return Policy{
			SandboxID: fmt.Sprintf("sb%d", i), Token: fmt.Sprintf("tok%d", i),
			EgressAllow: []string{api.Entry, plain.Entry},
			Credentials: []sandbox.HostCredential{cred},
		}
	}
	for i := range sandboxes {
		f.set(policy(i, "Bearer v0"))
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Go(func() {
		for n := 1; ; n++ {
			select {
			case <-stop:
				return
			default:
			}
			for i := range sandboxes {
				_ = f.srv.Set(context.Background(), policy(i, fmt.Sprintf("Bearer v%d", n)))
			}
			_ = f.srv.Delete(context.Background(), "nobody")
		}
	})
	var clients sync.WaitGroup
	for i := range sandboxes {
		clients.Go(func() {
			c := f.client(fmt.Sprintf("sb%d", i), fmt.Sprintf("tok%d", i), false)
			for range rounds {
				status, _ := get(t, c, api.URL+"/a")
				assert.Equal(t, http.StatusOK, status)
				status, _ = get(t, c, plain.URL+"/b")
				assert.Equal(t, http.StatusOK, status)
				status, _ = get(t, c, "http://denied.test/")
				assert.Equal(t, http.StatusForbidden, status)
			}
		})
	}
	clients.Wait()
	close(stop)
	wg.Wait()

	for _, r := range api.requests() {
		assert.True(t, strings.HasPrefix(r.Header.Get("Authorization"), "Bearer v"), "every intercepted request carries a credential")
	}
	assert.Len(t, api.requests(), sandboxes*rounds)
	assert.Len(t, plain.requests(), sandboxes*rounds)
}

func TestServeAndShutdown(t *testing.T) {
	up, err := LoadOrCreateCA("", "")
	require.NoError(t, err)
	srv, err := New(Options{AdminToken: "admin", AllowPrivate: true, CA: up})
	require.NoError(t, err)
	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	adminLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, proxyLn, adminLn) }()

	client, err := NewClient(ClientOptions{URL: "http://" + adminLn.Addr().String(), Token: "admin"})
	require.NoError(t, err)
	var ep Endpoint
	require.Eventually(t, func() bool {
		ep, err = client.Endpoint(context.Background())
		return err == nil
	}, 5*time.Second, 20*time.Millisecond)
	assert.Equal(t, "http://"+proxyLn.Addr().String(), ep.URL, "the endpoint is derived from the listener")

	// An open blind tunnel must not keep Serve from returning.
	target, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = target.Close() })
	go func() {
		for {
			c, err := target.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = c.Close() })
		}
	}()
	require.NoError(t, client.Set(context.Background(), Policy{SandboxID: "sb1", Token: "tok", EgressAllow: []string{target.Addr().String()}}))
	pu, err := url.Parse(ep.URL)
	require.NoError(t, err)
	conn, err := net.Dial("tcp", pu.Host)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	auth := base64.StdEncoding.EncodeToString([]byte("sb1:tok"))
	_, err = fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: x\r\nProxy-Authorization: Basic %s\r\n\r\n", target.Addr(), auth)
	require.NoError(t, err)
	buf := make([]byte, 64)
	n, err := conn.Read(buf)
	require.NoError(t, err)
	require.Contains(t, string(buf[:n]), "200")

	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return after its context ended")
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err = conn.Read(buf)
	assert.Error(t, err, "the tunnel is closed with the server")
}

func TestRunRefusesAdminWithoutToken(t *testing.T) {
	_, err := New(Options{AdminListen: "127.0.0.1:0"})
	require.ErrorIs(t, err, ErrNoAdminToken)

	srv, err := New(Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close() })
	_, err = srv.AdminHandler()
	require.ErrorIs(t, err, ErrNoAdminToken)
}

func TestRunListens(t *testing.T) {
	srv, err := New(Options{Listen: "127.0.0.1:0", AdminListen: "127.0.0.1:0", AdminToken: "admin"})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	require.Eventually(t, func() bool {
		_, err := srv.Endpoint(context.Background())
		return err == nil
	}, 5*time.Second, 10*time.Millisecond)
	ep, err := srv.Endpoint(context.Background())
	require.NoError(t, err)
	status, body := get(t, &http.Client{Transport: &http.Transport{Proxy: nil}}, ep.URL+"/healthz")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, HealthBody, body)
	cancel()
	require.NoError(t, <-done)
}

func TestInterceptHandshakeFailureIsHarmless(t *testing.T) {
	f := newFixture(t, nil)
	up := f.newUpstream("api.forge.test", true)
	f.set(Policy{
		SandboxID: "sb1", Token: "tok",
		EgressAllow: []string{up.Entry},
		Credentials: []sandbox.HostCredential{bearerCredential(up.Entry)},
	})
	// A client that does not trust the proxy CA cannot complete the
	// handshake, and nothing reaches the upstream.
	pu, err := url.Parse(f.url)
	require.NoError(t, err)
	pu.User = url.UserPassword("sb1", "tok")
	tr := &http.Transport{Proxy: http.ProxyURL(pu), TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}}
	t.Cleanup(tr.CloseIdleConnections)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, up.URL, nil)
	require.NoError(t, err)
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err == nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err)
	assert.Empty(t, up.requests())
}

// A read-only credential reaches a forge on reads and on git fetch, never on
// a push or a writing API call: a sandbox cannot use it to change anything.
func TestReadOnlyCredentialIsNotSetOnWrites(t *testing.T) {
	f := newFixture(t, nil)
	up := f.newUpstream("forge.test", true)
	cred := bearerCredential(up.Entry)
	cred.ReadOnly = true
	cred.GitFetch = true
	f.set(Policy{SandboxID: "sb1", Token: "tok", EgressAllow: []string{up.Entry}, Credentials: []sandbox.HostCredential{cred}})
	c := f.client("sb1", "tok", false)

	status, _ := get(t, c, up.URL+"/acme/api.git/info/refs?service=git-upload-pack")
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, "Bearer "+testSecret, up.last(t).Header.Get("Authorization"), "reading refs is authenticated")
	_, _ = get(t, c, up.URL+"/jwt/auth?service=container_registry&scope=repository:acme/api:push")
	assert.Empty(t, up.last(t).Header.Get("Authorization"), "a registry token is not asked for with it")
	_, _ = get(t, c, up.URL+"/v2/token")
	assert.Empty(t, up.last(t).Header.Get("Authorization"), "on Forgejo either")
	for _, read := range []string{
		"/api/v4/projects/1/variables",             // GitLab CI/CD variables
		"/api/v4/projects/1",                       // and the runners token
		"/api/v1/repos/acme/api/actions/variables", // Forgejo
		"/acme/api.git/info/refs?service=git-receive-pack",
	} {
		status, _ := get(t, c, up.URL+read)
		require.Equal(t, http.StatusOK, status, read)
		assert.Empty(t, up.last(t).Header.Get("Authorization"), "%s is a read, but not git's fetch", read)
	}

	post := func(path string) string {
		t.Helper()
		resp, err := c.Post(up.URL+path, "application/octet-stream", strings.NewReader("data"))
		require.NoError(t, err)
		_ = resp.Body.Close()
		return up.last(t).Header.Get("Authorization")
	}
	assert.Equal(t, "Bearer "+testSecret, post("/acme/api.git/git-upload-pack"), "a fetch is authenticated")
	assert.Equal(t, "Bearer "+testSecret, post("/group/sub/p.git/git-upload-pack"), "so is a fetch from a subgroup")
	assert.Equal(t, "Bearer "+testSecret, post("/acme/repo/git-upload-pack"), "and one from a URL without .git")
	assert.Equal(t, "Bearer "+testSecret, post("/acme/api/users.git/git-upload-pack"), "and one from a subgroup named api")
	assert.Empty(t, post("/acme/api.git/git-receive-pack"), "a push goes out without the credential")
	assert.Empty(t, post("/api/v4/projects/1/repository/commits"), "so does a writing API call")
	assert.Empty(t, post("/api/v4/projects/1/repository/files/git-upload-pack"), "a file named like a fetch is a write")
	assert.Empty(t, post("/api/v4/projects/1/repository/files/x.git%2Fgit-upload-pack"), "escaped too")
	assert.Empty(t, post("/api/v1/repos/acme/api/contents/x.git/git-upload-pack"), "on Forgejo too")
	assert.Empty(t, f.lastDecision().Injected)

	// Even naming the placeholder does not get the secret onto a write.
	req, err := http.NewRequest(http.MethodPut, up.URL+"/api/v1/repos/acme/api/contents/x", strings.NewReader("{}"))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+cred.Placeholder)
	resp, err := c.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.NotContains(t, up.last(t).Header.Get("Authorization"), testSecret)
}

// A read-only credential on a host that serves only an API is set on reads
// alone: a POST there is a write, whatever its path.
func TestReadOnlyCredentialOnAnAPIHost(t *testing.T) {
	f := newFixture(t, nil)
	up := f.newUpstream("api.forge.test", true)
	cred := bearerCredential(up.Entry)
	cred.ReadOnly = true
	f.set(Policy{SandboxID: "sb1", Token: "tok", EgressAllow: []string{up.Entry}, Credentials: []sandbox.HostCredential{cred}})
	c := f.client("sb1", "tok", false)

	status, _ := get(t, c, up.URL+"/2.0/repositories/ws/repo")
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, "Bearer "+testSecret, up.last(t).Header.Get("Authorization"), "a read is authenticated")

	resp, err := c.Post(up.URL+"/2.0/repositories/ws/git-upload-pack", "application/json", strings.NewReader("{}"))
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Empty(t, up.last(t).Header.Get("Authorization"), "creating a repository named git-upload-pack is a write")
}

// A WebSocket starts as an HTTP/1.1 upgrade. Codex opens one to its
// provider and keeps it for a whole run (wss://api.openai.com/v1/responses;
// a live run on 2026-12-07 made that one GET and no other request), so an
// intercepted connection has to pass the upgrade: the credential is set on
// the handshake, and after the 101 bytes go both ways.
func TestInterceptPassesAnUpgradeWithTheCredential(t *testing.T) {
	f := newFixture(t, nil)
	const host = "api.model.test"
	var mu sync.Mutex
	var auth, path string
	hs := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			http.Error(w, "not an upgrade", http.StatusBadRequest)
			return
		}
		mu.Lock()
		auth, path = r.Header.Get("Authorization"), r.URL.Path
		mu.Unlock()
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_ = rw.Flush()
		for sc := bufio.NewScanner(rw); sc.Scan(); {
			_, _ = rw.WriteString("echo " + sc.Text() + "\n")
			_ = rw.Flush()
		}
	}))
	leaf, err := f.upCA.Leaf(host)
	require.NoError(t, err)
	hs.TLS = &tls.Config{Certificates: []tls.Certificate{*leaf}, MinVersion: tls.VersionTLS12}
	hs.StartTLS()
	t.Cleanup(hs.Close)
	_, port, err := net.SplitHostPort(hs.Listener.Addr().String())
	require.NoError(t, err)
	entry := net.JoinHostPort(host, port)
	f.set(Policy{SandboxID: "sb1", Token: "tok", EgressAllow: []string{entry},
		Credentials: []sandbox.HostCredential{bearerCredential(entry)}})

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+entry+"/v1/responses", nil)
	require.NoError(t, err)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Authorization", "Bearer "+testPlaceholder)
	resp, err := f.client("sb1", "tok", false).Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
	conn, ok := resp.Body.(io.ReadWriteCloser)
	require.True(t, ok, "the upgraded connection can be written to")
	lines := bufio.NewReader(conn)
	for _, word := range []string{"one", "two"} {
		_, err := io.WriteString(conn, word+"\n")
		require.NoError(t, err)
		// The body of an upgraded response has no deadline to set: a
		// proxy that swallowed the line would hang the test, so it waits
		// here and no longer than 10 seconds.
		type read struct {
			line string
			err  error
		}
		done := make(chan read, 1)
		go func() {
			got, err := lines.ReadString('\n')
			done <- read{got, err}
		}()
		select {
		case r := <-done:
			require.NoError(t, r.err)
			assert.Equal(t, "echo "+word+"\n", r.line)
		case <-time.After(10 * time.Second):
			require.FailNow(t, "no answer on the upgraded connection", "after %q", word)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, "Bearer "+testSecret, auth, "the handshake carried the credential")
	assert.Equal(t, "/v1/responses", path)
	d := f.lastDecision()
	assert.True(t, d.Allowed)
	assert.True(t, d.Intercepted)
	assert.Equal(t, []string{"github"}, d.Injected)
}
