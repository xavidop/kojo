package proxy

import (
	"bufio"
	"context"
	"encoding/base64"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"unicode"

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

// TestARefusedHostOutsideASCIIIsRecordedEscaped: a host kojo-proxy refuses
// for holding a byte outside ASCII is recorded with each such byte as %XX
// (netguard.Printable): in the Decision (whose Host is the standalone
// proxy's "egress refused" log line and whose Target is the proxy.deny
// audit entry's target), in the proxy's own log line and in the 403's
// message. Raw, evil.kojo-cİ.example reads like the allowlisted
// evil.kojo-ci.example, and U+202E turns the rest of the line around. A
// host in ASCII is recorded as before.
func TestARefusedHostOutsideASCIIIsRecordedEscaped(t *testing.T) {
	var logs strings.Builder
	var logMu sync.Mutex
	f := newFixture(t, func(o *Options) {
		o.Resolver = func(_ context.Context, host string) ([]net.IP, error) {
			return nil, &net.DNSError{Err: "the test resolves nothing", Name: host, IsNotFound: true}
		}
		o.Logger = slog.New(slog.NewTextHandler(lockedWriter{&logMu, &logs}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	})
	f.set(Policy{SandboxID: "sb1", Token: "tok", EgressAllow: []string{"*.kojo-ci.example"},
		Credentials: []sandbox.HostCredential{bearerCredential("*.kojo-ci.example")}})
	for _, c := range []struct {
		line, token          string
		reason, host, target string
		shown                string // the destination in the 403's message
	}{
		{"CONNECT evil.kojo-cİ.example:443 HTTP/1.1", "tok", ReasonDeniedHost,
			"evil.kojo-c%C4%B0.example", "evil.kojo-c%C4%B0.example", `"evil.kojo-c%C4%B0.example:443"`},
		{"CONNECT EVIL.KOJO-C%C4%B0.EXAMPLE:8443 HTTP/1.1", "tok", ReasonDeniedHost,
			"evil.kojo-c%C4%B0.example", "evil.kojo-c%C4%B0.example:8443", `"evil.kojo-c%C4%B0.example:8443"`},
		{"GET http://evil\u202e.kojo-ci.example/x HTTP/1.1", "tok", ReasonDeniedHost,
			"evil%E2%80%AE.kojo-ci.example", "evil%E2%80%AE.kojo-ci.example", `"evil%E2%80%AE.kojo-ci.example:80"`},
		{"GET http://evil.kojo-%E2%80%AEci.example/x HTTP/1.1", "wrong", ReasonUnauthenticated,
			"evil.kojo-%E2%80%AEci.example", "evil.kojo-%E2%80%AEci.example", ""},
		{"CONNECT Evil.Example:443 HTTP/1.1", "tok", ReasonDeniedHost,
			"evil.example", "evil.example", `"evil.example:443"`},
	} {
		logMu.Lock()
		logs.Reset()
		logMu.Unlock()
		before := len(f.decisions())
		code, body := f.rawRequest(c.line, "sb1", c.token)
		got := f.decisions()
		require.Len(t, got, before+1, c.line)
		d := got[len(got)-1]
		assert.Equal(t, c.reason, d.Reason, c.line)
		assert.Equal(t, c.host, d.Host, "the log line's host: %s", c.line)
		assert.Equal(t, c.target, d.Target(), "the audit entry's target: %s", c.line)
		if c.shown != "" {
			assert.Equal(t, http.StatusForbidden, code, c.line)
			assert.Contains(t, body, "egress to "+c.shown+" is not allowed", c.line)
		}
		logMu.Lock()
		logged := logs.String()
		logMu.Unlock()
		assert.Contains(t, logged, "host="+c.host, c.line)
		for what, text := range map[string]string{"host": d.Host, "target": d.Target(), "message": body, "log": logged} {
			assert.False(t, strings.ContainsFunc(text, func(r rune) bool { return r >= 0x80 || unicode.Is(unicode.Cf, r) }),
				"%s of %s holds a raw byte outside ASCII: %q", what, c.line, text)
		}
	}
}

// TestAClaimedSandboxNameIsRecordedEscaped: a request that does not
// authenticate names a user in Proxy-Authorization, any bytes up to 128,
// and the decision records it as its SandboxID: the actor of the proxy.deny
// audit entry (sandbox:<name>), the standalone proxy's "egress refused" log
// line and the proxy's own. Raw, U+0130 reads like an i and U+202E turns
// the rest of the line around, so a name that is not printable ASCII is
// recorded escaped (netguard.Printable). Printable ASCII, and the ID of a
// sandbox that authenticated, which is kōjō's own, are recorded as they are.
// The audit entry's actor is checked through the app's proxyAudit, in
// internal/app (TestAProxyDenialIsAuditedUnderTheEscapedName).
func TestAClaimedSandboxNameIsRecordedEscaped(t *testing.T) {
	var logs strings.Builder
	var logMu sync.Mutex
	f := newFixture(t, func(o *Options) {
		o.Resolver = func(_ context.Context, host string) ([]net.IP, error) {
			return nil, &net.DNSError{Err: "the test resolves nothing", Name: host, IsNotFound: true}
		}
		o.Logger = slog.New(slog.NewTextHandler(lockedWriter{&logMu, &logs}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	})
	f.set(Policy{SandboxID: "sb1", Token: "tok", EgressAllow: []string{"allowed.example"}})
	for _, c := range []struct {
		claimed, token, reason, recorded string
	}{
		{"sb\u0130", "tok", ReasonUnauthenticated, "sb%C4%B0"},
		{"sb\u202e1", "tok", ReasonUnauthenticated, "sb%E2%80%AE1"},
		{"sb 1\x1b[2J", "tok", ReasonUnauthenticated, "sb%201%1B[2J"},
		{"not sb1", "tok", ReasonUnauthenticated, "not sb1"},
		{"sb%C4%B0", "tok", ReasonUnauthenticated, "sb%25C4%25B0"},
		{"sb1", "wrong", ReasonUnauthenticated, "sb1"},
		{"sb1", "tok", ReasonDeniedHost, "sb1"},
	} {
		logMu.Lock()
		logs.Reset()
		logMu.Unlock()
		before := len(f.decisions())
		code, _ := f.rawRequest("GET http://refused.example/x HTTP/1.1", c.claimed, c.token)
		assert.Contains(t, []int{http.StatusProxyAuthRequired, http.StatusForbidden}, code, "%q", c.claimed)
		got := f.decisions()
		require.Len(t, got, before+1, "%q", c.claimed)
		d := got[len(got)-1]
		assert.Equal(t, c.reason, d.Reason, "%q", c.claimed)
		assert.Equal(t, c.recorded, d.SandboxID, "the decision and the egress refused log line: %q", c.claimed)
		logMu.Lock()
		logged := logs.String()
		logMu.Unlock()
		assert.Contains(t, logged, "proxy decision", "%q", c.claimed)
		// Each line of the log, without the newline that ends it.
		for what, text := range map[string]string{"sandbox": d.SandboxID, "log": strings.ReplaceAll(logged, "\n", "")} {
			assert.False(t, strings.ContainsFunc(text, func(r rune) bool { return r >= 0x80 || r < 0x20 || unicode.Is(unicode.Cf, r) }),
				"%s of %q holds a raw byte that is not printable ASCII: %q", what, c.claimed, text)
		}
	}
}

// lockedWriter is a Writer for a log handler that the test reads too.
type lockedWriter struct {
	mu *sync.Mutex
	b  *strings.Builder
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}
