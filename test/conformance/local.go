package conformance

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/proxy"
	"github.com/xavidop/kojo/internal/sandbox"
)

// Hosts of the local upstream. They resolve nowhere but in the proxy that
// NewLocalEgress starts.
const (
	AllowedHost = "allowed.conformance.test"
	DeniedHost  = "denied.conformance.test"
)

// LocalEgressOptions configure NewLocalEgress.
type LocalEgressOptions struct {
	// Listen is the address the proxy and the upstream listen on, without a
	// port. Default 127.0.0.1. Use 0.0.0.0 when sandboxes reach the test's
	// machine over a bridge (Docker on Linux).
	Listen string
	// AdvertiseHost is the host sandboxes use for the proxy. Default
	// 127.0.0.1, which the docker driver maps to the host on its own.
	AdvertiseHost string
	// DirectHosts are the names or addresses under which a sandbox with a
	// route out would reach the test's machine: host.docker.internal, a
	// bridge gateway address. They become Egress.DirectURLs.
	DirectHosts []string
	// OnDecision receives the proxy's decisions. Optional.
	OnDecision func(proxy.Decision)
	// Logger receives the proxy's log. Optional.
	Logger *slog.Logger
	// Upstream, when set, answers every request in place of the default
	// answer, after the request has been recorded. Optional.
	Upstream http.Handler
}

// LocalEgress is an in-process kojo-proxy with an upstream server behind
// it, for drivers whose sandboxes can reach the machine running the tests.
type LocalEgress struct {
	// Proxy is the proxy the driver under test must be wired to.
	Proxy *proxy.Server
	// Credentials resolves Egress.Credential, and nothing else.
	Credentials sandbox.CredentialSource
	// Egress describes the setup to the suite: put it in Harness.Egress.
	Egress *Egress

	mu       sync.Mutex
	received map[string]string
}

// NewLocalEgress starts a proxy and an upstream on the test's machine and
// stops them when the test ends.
//
// The upstream serves HTTPS for AllowedHost and DeniedHost with certificates
// from a throwaway CA that only the proxy trusts, and plain HTTP on a second
// port for the direct-egress case. The proxy resolves both hosts to the
// upstream and runs with AllowPrivate, since the upstream is on loopback.
func NewLocalEgress(t *testing.T, o LocalEgressOptions) *LocalEgress {
	t.Helper()
	if o.Listen == "" {
		o.Listen = "127.0.0.1"
	}
	if o.AdvertiseHost == "" {
		o.AdvertiseHost = "127.0.0.1"
	}
	le := &LocalEgress{received: map[string]string{}}

	raw := make([]byte, 16)
	_, err := rand.Read(raw)
	require.NoError(t, err)
	secret := "kojo-conformance-secret-" + hex.EncodeToString(raw)
	// name is a plain credential; readOnly is a forge's clone credential,
	// ReadOnly and GitFetch, with the same secret.
	const name, readOnly, header = "conformance", "conformance-git", "Authorization"

	// The upstream never echoes a header back: its answer is visible inside
	// the sandbox.
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		le.mu.Lock()
		le.received[r.URL.Path] = r.Header.Get(header)
		le.mu.Unlock()
		if o.Upstream != nil {
			o.Upstream.ServeHTTP(w, r)
			return
		}
		_, _ = io.WriteString(w, "conformance upstream\n")
	})
	upCA, err := proxy.LoadOrCreateCA("", "")
	require.NoError(t, err)
	secure := httptest.NewUnstartedServer(handler)
	secure.Listener = listen(t, o.Listen)
	secure.TLS = &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			host := hello.ServerName
			if host == "" {
				host = AllowedHost
			}
			return upCA.Leaf(host)
		},
	}
	secure.StartTLS()
	t.Cleanup(secure.Close)
	plain := httptest.NewUnstartedServer(handler)
	plain.Listener = listen(t, o.Listen)
	plain.Start()
	t.Cleanup(plain.Close)
	securePort, plainPort := portOf(t, secure.Listener), portOf(t, plain.Listener)

	roots := x509.NewCertPool()
	roots.AddCert(upCA.Certificate())
	proxyLn := listen(t, o.Listen)
	le.Proxy, err = proxy.New(proxy.Options{
		AdvertiseURL:  "http://" + net.JoinHostPort(o.AdvertiseHost, portOf(t, proxyLn)),
		AllowPrivate:  true,
		UpstreamRoots: roots,
		OnDecision:    o.OnDecision,
		Logger:        o.Logger,
		Resolver: func(ctx context.Context, host string) ([]net.IP, error) {
			if strings.HasSuffix(host, ".conformance.test") {
				return []net.IP{net.IPv4(127, 0, 0, 1)}, nil
			}
			return net.DefaultResolver.LookupIP(ctx, "ip", host)
		},
	})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- le.Proxy.Serve(ctx, proxyLn, nil) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("conformance proxy: %v", err)
		}
	})

	// The upstream is on a port of its own, which the allowlist and the
	// credentials name: an entry without a port is for 443 and 80.
	entry := net.JoinHostPort(AllowedHost, securePort)
	le.Credentials = sandbox.CredentialSourceFunc(func(_ context.Context, _ string, ref sandbox.CredentialRef) ([]sandbox.HostCredential, error) {
		switch ref.Name {
		case name:
			return []sandbox.HostCredential{{
				Name: name, Host: entry, Header: header,
				Value: "Bearer " + secret, Placeholder: sandbox.Placeholder(name),
			}}, nil
		case readOnly:
			return []sandbox.HostCredential{{
				Name: readOnly, Host: entry, Header: header,
				Value: "Bearer " + secret, Placeholder: sandbox.Placeholder(name),
				ReadOnly: true, GitFetch: true,
			}}, nil
		}
		return nil, fmt.Errorf("conformance: unknown credential %q", ref.Name)
	})
	le.Egress = &Egress{
		AllowedURL:         "https://" + net.JoinHostPort(AllowedHost, securePort),
		DeniedURL:          "https://" + net.JoinHostPort(DeniedHost, securePort),
		Credential:         sandbox.CredentialRef{Name: name, Hosts: []string{entry}},
		ReadOnlyCredential: sandbox.CredentialRef{Name: readOnly, Hosts: []string{entry}},
		Header:             header,
		Placeholder:        sandbox.Placeholder(name),
		Secret:             secret,
		Received:           le.Received,
	}
	for _, h := range o.DirectHosts {
		le.Egress.DirectURLs = append(le.Egress.DirectURLs,
			"http://"+net.JoinHostPort(h, plainPort),
			"https://"+net.JoinHostPort(h, securePort))
	}
	return le
}

// Received returns the credential header of the request the upstream got
// for path, and false when no such request arrived.
func (le *LocalEgress) Received(path string) (string, bool) {
	le.mu.Lock()
	defer le.mu.Unlock()
	v, ok := le.received[path]
	return v, ok
}

func listen(t *testing.T, host string) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	require.NoError(t, err)
	return ln
}

func portOf(t *testing.T, ln net.Listener) string {
	t.Helper()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	return port
}
