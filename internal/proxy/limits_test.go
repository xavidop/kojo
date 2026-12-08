package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/sandbox"
)

// echoUpstream is a TCP server that echoes what it reads and closes its
// side when the client closes its own. It returns the port.
func echoUpstream(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, _ = io.Copy(c, c)
				_ = c.Close()
			}()
		}
	}()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	return port
}

// openTunnel sends a CONNECT and, on 200, returns the open connection; on
// another status it returns the status and body and closes it.
func (f *fixture) openTunnel(authority, sandboxID, token string) (net.Conn, int, string) {
	f.t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(f.url, "http://"))
	require.NoError(f.t, err)
	auth := base64.StdEncoding.EncodeToString([]byte(sandboxID + ":" + token))
	_, err = io.WriteString(conn, "CONNECT "+authority+" HTTP/1.1\r\nHost: "+authority+"\r\nProxy-Authorization: Basic "+auth+"\r\n\r\n")
	require.NoError(f.t, err)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	require.NoError(f.t, err)
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		_ = conn.Close()
		return nil, resp.StatusCode, string(body)
	}
	require.Zero(f.t, br.Buffered(), "nothing follows the 200 before the client speaks")
	f.t.Cleanup(func() { _ = conn.Close() })
	return conn, resp.StatusCode, ""
}

// connectStatus sends a CONNECT, closes the connection and returns the
// status, 0 on any error. It does not fail the test, so it can run in a
// condition of require.Eventually.
func (f *fixture) connectStatus(authority, sandboxID, token string) int {
	conn, err := net.Dial("tcp", strings.TrimPrefix(f.url, "http://"))
	if err != nil {
		return 0
	}
	defer func() { _ = conn.Close() }()
	auth := base64.StdEncoding.EncodeToString([]byte(sandboxID + ":" + token))
	if _, err := io.WriteString(conn, "CONNECT "+authority+" HTTP/1.1\r\nHost: "+authority+"\r\nProxy-Authorization: Basic "+auth+"\r\n\r\n"); err != nil {
		return 0
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
	if err != nil {
		return 0
	}
	return resp.StatusCode
}

// held is how many slots the sandbox holds on the proxy now.
func (f *fixture) held(sandboxID string) int {
	s := f.current()
	s.openMu.Lock()
	defer s.openMu.Unlock()
	return s.open[sandboxID]
}

// plainStatus sends a GET through c and returns the status, 0 on any
// error, without failing the test.
func plainStatus(c *http.Client, rawURL string) int {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, rawURL, nil)
	if err != nil {
		return 0
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode
}

// TestConnectionCapPerSandbox: a sandbox with MaxConnsPerSandbox
// connections open through the proxy gets 429 for one more, while another
// sandbox still gets through, and closing one gives the slot back. Tunnels,
// intercepted connections and plain requests in flight all count.
func TestConnectionCapPerSandbox(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.MaxConnsPerSandbox = 2 })
	echo := net.JoinHostPort("echo.test", echoUpstream(t))
	f.set(Policy{SandboxID: "sb1", Token: "tok", EgressAllow: []string{echo}})
	f.set(Policy{SandboxID: "sb2", Token: "tok2", EgressAllow: []string{echo}})

	first, code, _ := f.openTunnel(echo, "sb1", "tok")
	require.Equal(t, http.StatusOK, code)
	_, code, _ = f.openTunnel(echo, "sb1", "tok")
	require.Equal(t, http.StatusOK, code)
	_, code, body := f.openTunnel(echo, "sb1", "tok")
	assert.Equal(t, http.StatusTooManyRequests, code, "a third connection of sb1")
	assert.Contains(t, body, "2 connections open")
	assert.Equal(t, ReasonTooManyConnections, f.lastDecision().Reason)
	assert.False(t, f.lastDecision().Allowed)

	other, code, _ := f.openTunnel(echo, "sb2", "tok2")
	require.Equal(t, http.StatusOK, code, "another sandbox still gets through")
	_, err := io.WriteString(other, "ping")
	require.NoError(t, err)
	got := make([]byte, 4)
	_, err = io.ReadFull(other, got)
	require.NoError(t, err)
	assert.Equal(t, "ping", string(got))

	require.NoError(t, first.Close())
	require.Eventually(t, func() bool { return f.connectStatus(echo, "sb1", "tok") == http.StatusOK },
		5*time.Second, 20*time.Millisecond, "closing a tunnel gives its slot back")
}

func TestConnectionCapCountsInterceptedAndPlain(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.MaxConnsPerSandbox = 1 })
	api := f.newUpstream("api.cap.test", true)
	release, arrived := make(chan struct{}), make(chan struct{}, 1)
	slow := httptestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/wait" {
			arrived <- struct{}{}
			<-release
		}
		_, _ = io.WriteString(w, "answered")
	})
	f.set(Policy{SandboxID: "sb1", Token: "tok", EgressAllow: []string{api.Entry, slow},
		Credentials: []sandbox.HostCredential{bearerCredential(api.Entry)}})

	// An intercepted connection holds its slot while it is open.
	conn, code, _ := f.openTunnel(api.Entry, "sb1", "tok")
	require.Equal(t, http.StatusOK, code)
	roots := x509.NewCertPool()
	roots.AddCert(f.current().CA().Certificate())
	tlsConn := tls.Client(conn, &tls.Config{ServerName: "api.cap.test", RootCAs: roots, MinVersion: tls.VersionTLS12})
	require.NoError(t, tlsConn.Handshake())
	_, code, _ = f.openTunnel(api.Entry, "sb1", "tok")
	assert.Equal(t, http.StatusTooManyRequests, code, "the intercepted connection holds the only slot")
	require.NoError(t, tlsConn.Close())
	require.Eventually(t, func() bool { return f.connectStatus(api.Entry, "sb1", "tok") == http.StatusOK },
		5*time.Second, 20*time.Millisecond, "closing the intercepted connection gives the slot back")
	// The connection that just got its 200 holds the slot until the proxy
	// has seen it close, which is after connectStatus returned.
	require.Eventually(t, func() bool { return f.held("sb1") == 0 },
		5*time.Second, 5*time.Millisecond, "the probing connection's slot is back")

	// So does a plain request in flight.
	c, probe := f.client("sb1", "tok", false), f.client("sb1", "tok", false)
	done := make(chan int, 1)
	go func() { done <- plainStatus(c, "http://"+slow+"/wait") }()
	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("the first request did not reach the upstream")
	}
	assert.Equal(t, http.StatusTooManyRequests, plainStatus(probe, "http://"+slow+"/second"), "a second request while the first is in flight")
	close(release)
	assert.Equal(t, http.StatusOK, <-done)
	// The slot is given back when the proxy's handler returns, which can
	// be a moment after the client has the whole answer.
	require.Eventually(t, func() bool { return plainStatus(probe, "http://"+slow+"/after") == http.StatusOK },
		5*time.Second, 20*time.Millisecond, "the slot is back once the request is answered")
}

// httptestServer serves h on loopback and returns its allowlist entry
// (slow.test:<port>).
func httptestServer(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	return net.JoinHostPort("slow.test", port)
}

// TestIdleTunnelIsClosed: a tunnel through which nothing has gone either
// way for IdleTimeout is closed at both ends, while one that only carries
// bytes one way stays open.
func TestIdleTunnelIsClosed(t *testing.T) {
	const idle = 300 * time.Millisecond
	f := newFixture(t, func(o *Options) { o.IdleTimeout = idle })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	upstreamGone := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		// Ten bytes over a second, more than three idle timeouts, then
		// nothing: the client never writes.
		for range 10 {
			time.Sleep(100 * time.Millisecond)
			if _, err := c.Write([]byte{'x'}); err != nil {
				upstreamGone <- err
				return
			}
		}
		_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
		_, err = c.Read(make([]byte, 1))
		upstreamGone <- err
	}()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	target := net.JoinHostPort("ticker.test", port)
	f.set(Policy{SandboxID: "sb1", Token: "tok", EgressAllow: []string{target}})

	conn, code, _ := f.openTunnel(target, "sb1", "tok")
	require.Equal(t, http.StatusOK, code)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(10*time.Second)))
	got := make([]byte, 10)
	_, err = io.ReadFull(conn, got)
	require.NoError(t, err, "bytes one way keep the tunnel open past the idle timeout")

	start := time.Now()
	_, err = conn.Read(make([]byte, 1))
	require.Error(t, err)
	assert.False(t, errors.Is(err, os.ErrDeadlineExceeded), "the proxy closed the idle tunnel, the client's deadline did not run out")
	assert.Less(t, time.Since(start), 5*time.Second)
	select {
	case err := <-upstreamGone:
		assert.ErrorIs(t, err, io.EOF, "the upstream side was closed too")
	case <-time.After(5 * time.Second):
		t.Fatal("the upstream side of the idle tunnel stayed open")
	}
}

// TestServeClosesIdleKeepAlive: Serve closes a sandbox's keep-alive
// connection to the proxy that sends nothing more for IdleTimeout.
func TestServeClosesIdleKeepAlive(t *testing.T) {
	srv, err := New(Options{IdleTimeout: 200 * time.Millisecond})
	require.NoError(t, err)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, ln, nil) }()
	t.Cleanup(func() {
		cancel()
		assert.NoError(t, <-done)
	})

	conn, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = io.WriteString(conn, "GET /healthz HTTP/1.1\r\nHost: proxy\r\n\r\n")
	require.NoError(t, err)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = br.ReadByte()
	assert.ErrorIs(t, err, io.EOF, "the idle keep-alive connection was closed by the proxy")
}

// A refusal names what an operator would put on an allowlist: the host
// alone for 443 and 80, which an entry without a port covers, else
// host:port, so a refused forge.example:8443 is not reported as
// forge.example, which the allowlist may already name.
func TestDecisionTarget(t *testing.T) {
	for _, c := range []struct{ host, port, want string }{
		{"forge.example", "443", "forge.example"},
		{"forge.example", "80", "forge.example"},
		{"forge.example", "8443", "forge.example:8443"},
		{"forgejo", "3000", "forgejo:3000"},
		{"forge.example", "", "forge.example"},
		{"::1", "8080", "[::1]:8080"},
	} {
		assert.Equal(t, c.want, Decision{Host: c.host, Port: c.port}.Target(), c.host+" "+c.port)
	}
}
