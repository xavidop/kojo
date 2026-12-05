package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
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

	"github.com/stretchr/testify/require"
)

// fixture is a proxy on a loopback listener, with a resolver that sends
// every *.test name to 127.0.0.1 and a CA for the upstream test servers.
// The listener serves whichever Server is current, so restart can replace
// it behind the same address.
type fixture struct {
	t     *testing.T
	srv   *Server
	opts  Options
	url   string
	upCA  *CA
	mu    sync.Mutex
	seen  []Decision
	names map[string]net.IP
}

// current returns the Server the listeners serve.
func (f *fixture) current() *Server {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.srv
}

// restart replaces the Server with a new one built from the same options
// and CA, as a proxy whose CA files survive a restart, and closes the old
// one. The new Server holds no policy.
func (f *fixture) restart() {
	f.t.Helper()
	old := f.current()
	opts := f.opts
	opts.CA = old.CA()
	srv, err := New(opts)
	require.NoError(f.t, err)
	f.mu.Lock()
	f.srv = srv
	f.mu.Unlock()
	_ = old.Close()
}

// serveAdmin serves the admin API of the current Server.
func (f *fixture) serveAdmin(w http.ResponseWriter, r *http.Request) {
	h, err := f.current().AdminHandler()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.ServeHTTP(w, r)
}

// newFixture starts a proxy. AllowPrivate is on unless tweak turns it off:
// every upstream of these tests lives on loopback.
func newFixture(t *testing.T, tweak func(*Options)) *fixture {
	t.Helper()
	upCA, err := LoadOrCreateCA("", "")
	require.NoError(t, err)
	roots := x509.NewCertPool()
	roots.AddCert(upCA.Certificate())

	f := &fixture{t: t, upCA: upCA, names: map[string]net.IP{}}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	f.url = "http://" + ln.Addr().String()
	opts := Options{
		AdvertiseURL:  f.url,
		AllowPrivate:  true,
		UpstreamRoots: roots,
		Resolver:      f.resolve,
		OnDecision: func(d Decision) {
			f.mu.Lock()
			f.seen = append(f.seen, d)
			f.mu.Unlock()
		},
	}
	if tweak != nil {
		tweak(&opts)
	}
	f.opts = opts
	f.srv, err = New(opts)
	require.NoError(t, err)
	hs := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.current().Handler().ServeHTTP(w, r)
	}))
	_ = hs.Listener.Close()
	hs.Listener = ln
	hs.Start()
	t.Cleanup(func() {
		hs.CloseClientConnections()
		_ = f.current().Close()
		hs.Close()
	})
	return f
}

func (f *fixture) resolve(_ context.Context, host string) ([]net.IP, error) {
	f.mu.Lock()
	ip, ok := f.names[host]
	f.mu.Unlock()
	if ok {
		return []net.IP{ip}, nil
	}
	if strings.HasSuffix(host, ".test") {
		return []net.IP{net.IPv4(127, 0, 0, 1)}, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

func (f *fixture) decisions() []Decision {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Decision(nil), f.seen...)
}

func (f *fixture) lastDecision() Decision {
	d := f.decisions()
	require.NotEmpty(f.t, d, "no decision recorded")
	return d[len(d)-1]
}

func (f *fixture) set(p Policy) {
	f.t.Helper()
	require.NoError(f.t, f.srv.Set(context.Background(), p))
}

// client returns an HTTP client that goes through the proxy as sandboxID. It
// trusts the proxy CA, plus the upstream CA when trustUpstream is set (for
// blind tunnels, where the upstream's own certificate arrives).
func (f *fixture) client(sandboxID, token string, trustUpstream bool) *http.Client {
	pu, err := url.Parse(f.url)
	require.NoError(f.t, err)
	if sandboxID != "" {
		pu.User = url.UserPassword(sandboxID, token)
	}
	roots := x509.NewCertPool()
	roots.AddCert(f.srv.CA().Certificate())
	if trustUpstream {
		roots.AddCert(f.upCA.Certificate())
	}
	tr := &http.Transport{
		Proxy:           http.ProxyURL(pu),
		TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
	}
	f.t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr}
}

// recorded is one request an upstream received.
type recorded struct {
	Method string
	Path   string
	Host   string
	Header http.Header
}

// upstream is a test server reachable as host through the fixture resolver.
// Entry is the allowlist entry for it: host:port, since the port is not
// 443 or 80.
type upstream struct {
	URL   string
	Port  string
	Entry string
	mu    sync.Mutex
	reqs  []recorded
}

func (u *upstream) requests() []recorded {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]recorded(nil), u.reqs...)
}

func (u *upstream) last(t *testing.T) recorded {
	t.Helper()
	r := u.requests()
	require.NotEmpty(t, r, "the upstream received no request")
	return r[len(r)-1]
}

// newUpstream starts a server for host. With useTLS it serves a certificate
// for host signed by the fixture's upstream CA.
func (f *fixture) newUpstream(host string, useTLS bool) *upstream {
	f.t.Helper()
	u := &upstream{}
	hs := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.reqs = append(u.reqs, recorded{Method: r.Method, Path: r.URL.Path, Host: r.Host, Header: r.Header.Clone()})
		u.mu.Unlock()
		body, _ := io.ReadAll(r.Body)
		_, _ = fmt.Fprintf(w, "upstream %s %s %s", host, r.URL.Path, body)
	}))
	scheme := "http"
	if useTLS {
		leaf, err := f.upCA.Leaf(host)
		require.NoError(f.t, err)
		hs.TLS = &tls.Config{Certificates: []tls.Certificate{*leaf}, MinVersion: tls.VersionTLS12}
		hs.StartTLS()
		scheme = "https"
	} else {
		hs.Start()
	}
	f.t.Cleanup(hs.Close)
	_, port, err := net.SplitHostPort(hs.Listener.Addr().String())
	require.NoError(f.t, err)
	u.Port = port
	u.URL = scheme + "://" + net.JoinHostPort(host, port)
	u.Entry = net.JoinHostPort(host, port)
	return u
}

// get fetches url and returns the status and body.
func get(t *testing.T, c *http.Client, rawURL string, header ...string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, rawURL, nil)
	require.NoError(t, err)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := c.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(body)
}

// rawConnect sends a CONNECT by hand and returns the proxy's status and
// body, which net/http's client does not expose for a refused tunnel.
func (f *fixture) rawConnect(authority, sandboxID, token string) (int, string) {
	f.t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(f.url, "http://"))
	require.NoError(f.t, err)
	defer func() { _ = conn.Close() }()
	req := "CONNECT " + authority + " HTTP/1.1\r\nHost: " + authority + "\r\n"
	if sandboxID != "" {
		req += "Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(sandboxID+":"+token)) + "\r\n"
	}
	_, err = io.WriteString(conn, req+"\r\n")
	require.NoError(f.t, err)
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
	require.NoError(f.t, err)
	if resp.StatusCode == http.StatusOK {
		return resp.StatusCode, ""
	}
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}
