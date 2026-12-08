package proxy

import (
	"bufio"
	"context"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/sandbox"
)

// rawRequest sends one request line by hand, with an ASCII Host header
// (net/http's server refuses any other) and the sandbox's proxy
// credentials, and returns the status and body.
func (f *fixture) rawRequest(line, sandboxID, token string) (int, string) {
	f.t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(f.url, "http://"))
	require.NoError(f.t, err)
	defer func() { _ = conn.Close() }()
	req := line + "\r\nHost: kojo-proxy.test\r\n" +
		"Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(sandboxID+":"+token)) + "\r\n\r\n"
	_, err = io.WriteString(conn, req)
	require.NoError(f.t, err)
	method, _, _ := strings.Cut(line, " ")
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: method})
	require.NoError(f.t, err)
	defer func() { _ = resp.Body.Close() }()
	if method == http.MethodConnect && resp.StatusCode == http.StatusOK {
		return resp.StatusCode, ""
	}
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// TestARequestHostOutsideASCIIIsDenied: a sandbox can name a host with a
// byte outside ASCII in a CONNECT line or an absolute URL (net/http's
// server takes both, raw or percent-escaped, and refuses only such a Host
// header). strings.ToLower took evil.kojo-cİ.example for
// evil.kojo-ci.example, which the allowlist and the credential name, while
// net/http's transport dials what IDNA makes of it,
// evil.xn--kojo-ci-die.example: the credential went to another registrable
// domain. Such a host is now off every allowlist, as any other host is,
// nothing is dialled and no credential is set. The upstream is a resolver
// that records the name and refuses it: nothing connects anywhere.
func TestARequestHostOutsideASCIIIsDenied(t *testing.T) {
	var mu sync.Mutex
	var resolved []string
	f := newFixture(t, func(o *Options) {
		o.Resolver = func(_ context.Context, host string) ([]net.IP, error) {
			mu.Lock()
			resolved = append(resolved, host)
			mu.Unlock()
			return nil, &net.DNSError{Err: "the test resolves nothing", Name: host, IsNotFound: true}
		}
	})
	f.set(Policy{
		SandboxID: "sb1", Token: "tok",
		EgressAllow: []string{"*.kojo-ci.example", "*.kojo-ki.example"},
		Credentials: []sandbox.HostCredential{bearerCredential("*.kojo-ci.example"), bearerCredential("*.kojo-ki.example")},
	})
	for _, host := range []string{
		"evil.kojo-cİ.example",
		"evil.kojo-c%C4%B0.example",
		"EVIL.KOJO-Cİ.EXAMPLE",
		"evil.kojo-Ki.example",
		"evil.kojo-%E2%84%AAi.example",
		"a%25b.kojo-ci.example",
	} {
		for _, line := range []string{
			"CONNECT " + host + ":443 HTTP/1.1",
			"GET http://" + host + "/x HTTP/1.1",
		} {
			before := len(f.decisions())
			code, body := f.rawRequest(line, "sb1", "tok")
			assert.Equal(t, http.StatusForbidden, code, "%s: %s", line, body)
			assert.Contains(t, body, "is not on its allowlist", line)
			got := f.decisions()
			require.Len(t, got, before+1, line)
			d := got[len(got)-1]
			assert.Equal(t, ReasonDeniedHost, d.Reason, line)
			assert.Empty(t, d.Injected, line)
			assert.False(t, d.Intercepted, line)
		}
	}
	mu.Lock()
	assert.Empty(t, resolved, "nothing was dialled")
	mu.Unlock()

	// The ASCII host, in any case, is allowed as before: the credential is
	// set and the dial reaches the test's resolver, which refuses it. The
	// host is dialled as the sandbox wrote it, as before (DNS compares
	// ASCII letters without case).
	code, _ := f.rawRequest("GET http://EVIL.KOJO-CI.EXAMPLE/x HTTP/1.1", "sb1", "tok")
	assert.Equal(t, http.StatusBadGateway, code)
	d := f.lastDecision()
	assert.Equal(t, ReasonAllowed, d.Reason)
	mu.Lock()
	assert.Equal(t, []string{"EVIL.KOJO-CI.EXAMPLE"}, resolved)
	mu.Unlock()
}
