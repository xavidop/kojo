package security_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/cloudid"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/dashboard"
	"github.com/xavidop/kojo/internal/mcpclient"
	"github.com/xavidop/kojo/internal/mcplogin"
	"github.com/xavidop/kojo/internal/mcplogin/mcplogintest"
	"github.com/xavidop/kojo/internal/models"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/sandbox/fake"
	"github.com/xavidop/kojo/internal/secrets"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// This file holds what the tests of MCP logins (mcplogin_test.go) are
// built from: an install as kojo.yaml makes it, a test CA, listeners that
// record everything that reaches them, and the search for a secret.
//
// Every address any of them dials is a listener of the test on 127.0.0.1
// (named "localhost" where the test needs a name), or an address the code
// under test must refuse before it dials. Nothing here reads the
// environment or reaches a real cloud: every install has noCloud's
// identities or a test's own.

// loginsPublicURL is server.public_url of every install here: where an
// authorization server sends the admin's browser back to.
const loginsPublicURL = "https://kojo.test"

// loginsSecretsKey is secrets.key of every install here. TestNoSecretAnywhere
// searches for it.
const loginsSecretsKey = "secrets-key-of-the-security-tests-0123456789"

// admin is the person at the dashboard who connects servers.
var admin = mcplogin.Person{Subject: "sub-ana", Actor: "ana@acme.test", Label: "ana@acme.test"}

// loginsInstall is what kojo.yaml says about MCP logins, for one test: dev
// mode or not, mcp.private_hosts, the credentials, and the test CAs it
// trusts (a real install trusts the system's roots; only tests set
// TLSConfig). Its log is kept whole, at debug level. Every socket its
// sign-ins and its dials open goes through dials, under the address
// guard.
type loginsInstall struct {
	dev          bool
	privateHosts []string
	roots        *x509.CertPool
	creds        map[string]config.NamedCredential
	store        store.Store
	clock        *testClock
	log          *lockedBuffer
	cloud        cloudid.Sources
	dials        *dialRecorder
}

// devInstall is an install in dev mode, which reaches plain http servers
// on loopback: what a real install has for servers on its own host.
func devInstall() *loginsInstall {
	return &loginsInstall{dev: true, creds: map[string]config.NamedCredential{}, store: memory.New(),
		clock: newTestClock(), log: &lockedBuffer{}, cloud: noCloud(), dials: &dialRecorder{}}
}

// dialRecorder opens the sockets of an install (mcplogin.Deps.Dial,
// mcpclient.Options.Dial): the address guard has checked each address
// before it is asked. It records every address it is asked for, opens
// those on loopback and refuses every other, so no flow of these tests
// connects off the machine, whatever a check lets through.
type dialRecorder struct {
	mu    sync.Mutex
	addrs []string
}

func (d *dialRecorder) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	d.mu.Lock()
	d.addrs = append(d.addrs, addr)
	d.mu.Unlock()
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return nil, fmt.Errorf("the test opens no connection off the machine: %s", addr)
	}
	return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, network, addr)
}

// to is how many sockets were asked for at the IP address host, on port,
// or on any port when port is "".
func (d *dialRecorder) to(host, port string) int {
	want := net.ParseIP(host)
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, a := range d.addrs {
		h, p, err := net.SplitHostPort(a)
		if err == nil && net.ParseIP(h).Equal(want) && (port == "" || p == port) {
			n++
		}
	}
	return n
}

// toPort is how many sockets were asked for on port, at any address.
func (d *dialRecorder) toPort(port string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, a := range d.addrs {
		if _, p, err := net.SplitHostPort(a); err == nil && p == port {
			n++
		}
	}
	return n
}

// tlsInstall is an install outside dev mode that reaches the https
// servers on the hosts privateHosts names (mcp.private_hosts) and trusts
// roots.
func tlsInstall(roots *x509.CertPool, privateHosts ...string) *loginsInstall {
	i := devInstall()
	i.dev, i.roots, i.privateHosts = false, roots, privateHosts
	return i
}

// logger is the install's logger: everything at debug level, into log.
func (i *loginsInstall) logger() *slog.Logger {
	return slog.New(slog.NewTextHandler(i.log, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// tlsConfig is the TLS configuration of a request kōjō makes: the test
// CAs, or the system's roots.
func (i *loginsInstall) tlsConfig() *tls.Config {
	if i.roots == nil {
		return nil
	}
	return &tls.Config{RootCAs: i.roots}
}

// resolver is the install's resolver, as mcplogin.FromBoot makes it, with
// the test's clock, cloud identities and dials.
func (i *loginsInstall) resolver(t *testing.T) *mcplogin.Resolver {
	t.Helper()
	keys, err := secrets.New(loginsSecretsKey, nil)
	require.NoError(t, err)
	return mcplogin.New(mcplogin.Deps{Credentials: i.creds, Store: i.store, Keys: keys, PublicURL: loginsPublicURL,
		PrivateHosts: i.privateHosts, Dev: i.dev, TLSConfig: i.tlsConfig(), Log: i.logger(), Now: i.clock.Now, Cloud: i.cloud,
		Dial: i.dials.dial})
}

// boot is the install's kojo.yaml, for doctor and the dashboard.
func (i *loginsInstall) boot() *config.Boot {
	b := &config.Boot{Dev: i.dev, Credentials: i.creds}
	b.Server.PublicURL = loginsPublicURL
	b.Secrets.Key = loginsSecretsKey
	b.MCP.PrivateHosts = i.privateHosts
	return b
}

// dial connects to the url server name as a session's dial does (mcpSet.dial
// in internal/core): the login the resolver gives for the org's entry, put
// on options with the install's address guard, then mcpclient.DialURL.
// Only TLSConfig and Dial are the test's, to trust its CAs and keep the
// sockets on the machine.
func (i *loginsInstall) dial(ctx context.Context, r *mcplogin.Resolver, name string, srv config.MCPServer) (*mcpclient.Client, error) {
	login, err := r.Server(ctx, store.ScopeOrg, name, srv)
	if err != nil {
		return nil, err
	}
	o := mcpclient.Options{Timeout: 10 * time.Second, PrivateHosts: i.privateHosts, Dev: i.dev, TLSConfig: i.tlsConfig(), Dial: i.dials.dial}
	return mcpclient.DialURL(ctx, srv.URL, login.Apply(o))
}

// dialAndList dials name and lists its tools; the error of either.
func (i *loginsInstall) dialAndList(ctx context.Context, r *mcplogin.Resolver, name string, srv config.MCPServer) error {
	cl, err := i.dial(ctx, r, name, srv)
	if err != nil {
		return err
	}
	defer func() { _ = cl.Close() }()
	_, err = cl.Tools(ctx)
	return err
}

// signIn is an admin's whole Connect through the resolver: Begin, the
// sign-in at fake, and the callback with the query fake sent the browser
// back with. It returns how the callback ended.
func signIn(t *testing.T, r *mcplogin.Resolver, fake *mcplogintest.Server, name string, srv config.MCPServer) mcplogin.Finished {
	t.Helper()
	ctx := context.Background()
	s, err := r.Begin(ctx, store.ScopeOrg, name, srv, admin)
	require.NoError(t, err)
	cb, err := fake.Approve(ctx, s.AuthorizeURL)
	require.NoError(t, err)
	return r.Finish(ctx, s.Cookie, cb.Query(), admin, entryOf(name, srv))
}

// entryOf reads the org's settings/mcp as holding srv under name alone, as
// the dashboard reads a scope's own servers at the callback.
func entryOf(name string, srv config.MCPServer) func(scope, server string) (config.MCPServer, bool) {
	return func(scope, server string) (config.MCPServer, bool) {
		return srv, scope == store.ScopeOrg && server == name
	}
}

// noCloud is cloud identities that all fail: no test here reaches a cloud.
func noCloud() cloudid.Sources {
	err := errors.New("no cloud identity in the security tests")
	return cloudid.Sources{
		AWS:      func(context.Context, string, string) (aws.CredentialsProvider, error) { return nil, err },
		Google:   func(context.Context, []string) (cloudid.Token, error) { return nil, err },
		GoogleID: func(context.Context, string) (cloudid.Token, error) { return nil, err },
		Azure:    func(context.Context, string) (cloudid.Token, error) { return nil, err },
	}
}

// testClock is the resolver's clock, moved by the test.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock() *testClock { return &testClock{now: time.Now()} }

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// lockedBuffer is a buffer goroutines may write to at once.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// testCA is a certificate authority made for one test. The certificates
// it issues are for 127.0.0.1 and localhost.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pool *x509.CertPool
}

func newTestCA(t *testing.T) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: serialNumber(t), Subject: pkix.Name{CommonName: "kōjō security tests CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &testCA{cert: cert, key: key, pool: pool}
}

func serialNumber(t *testing.T) *big.Int {
	t.Helper()
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	require.NoError(t, err)
	return n
}

// issue signs tmpl for a new key.
func (ca *testCA) issue(t *testing.T, tmpl *x509.Certificate) ([]byte, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl.SerialNumber = serialNumber(t)
	tmpl.NotBefore, tmpl.NotAfter = time.Now().Add(-time.Hour), time.Now().Add(24*time.Hour)
	tmpl.KeyUsage = x509.KeyUsageDigitalSignature
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	require.NoError(t, err)
	return der, key
}

// serverCertificate is a server's certificate for 127.0.0.1 and localhost.
func (ca *testCA) serverCertificate(t *testing.T) tls.Certificate {
	t.Helper()
	der, key := ca.issue(t, &x509.Certificate{Subject: pkix.Name{CommonName: "localhost"}, DNSNames: []string{"localhost"},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// clientCertFiles writes a client certificate and its key as PEM files, as
// a client_cert credential's cert_file and key_file name them.
func (ca *testCA) clientCertFiles(t *testing.T) (certFile, keyFile string) {
	t.Helper()
	der, key := ca.issue(t, &x509.Certificate{Subject: pkix.Name{CommonName: "kojo"}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600))
	return certFile, keyFile
}

// recorder is a listener on 127.0.0.1 that keeps everything that reaches
// it: each TCP connection it accepts, each TLS handshake with the number
// of client certificates it carried, and each HTTP request whole. With a
// CA it serves https and asks every client for a certificate (asked for,
// not required); without one, plain http.
type recorder struct {
	// URL is its origin as an address: scheme, 127.0.0.1 and port.
	URL string
	// Host is its host and port, as kojo.yaml's hosts lists name it.
	Host string

	mu         sync.Mutex
	conns      int
	handshakes []int
	reqs       []recorded
}

// recorded is one request a recorder received.
type recorded struct {
	Method, Path, RawQuery string
	Header                 http.Header
	Body                   string
	// Certs is how many client certificates its connection presented.
	Certs int
}

// newRecorder starts a recorder that answers with the handler handle
// makes from the recorder's own origin, written with host in place of
// 127.0.0.1 when host is set (localhost, for a test that reaches it by
// name). A nil handle answers 404.
func newRecorder(t *testing.T, ca *testCA, host string, handle func(origin string) http.Handler) *recorder {
	t.Helper()
	rec := &recorder{}
	h := http.NotFoundHandler()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		certs := 0
		if r.TLS != nil {
			certs = len(r.TLS.PeerCertificates)
		}
		rec.mu.Lock()
		rec.reqs = append(rec.reqs, recorded{Method: r.Method, Path: r.URL.Path, RawQuery: r.URL.RawQuery, Header: r.Header.Clone(), Body: string(body), Certs: certs})
		rec.mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
		h.ServeHTTP(w, r)
	}))
	srv.Listener = &countingListener{Listener: srv.Listener, rec: rec}
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)
	scheme := "http"
	if ca != nil {
		scheme = "https"
	}
	rec.Host = net.JoinHostPort("127.0.0.1", port)
	origin := scheme + "://" + rec.Host
	if host != "" {
		origin = scheme + "://" + net.JoinHostPort(host, port)
	}
	rec.URL = origin
	if handle != nil {
		h = handle(origin)
	}
	if ca == nil {
		srv.Start()
	} else {
		srv.TLS = &tls.Config{Certificates: []tls.Certificate{ca.serverCertificate(t)}, ClientAuth: tls.RequestClientCert,
			VerifyConnection: func(cs tls.ConnectionState) error {
				rec.mu.Lock()
				defer rec.mu.Unlock()
				rec.handshakes = append(rec.handshakes, len(cs.PeerCertificates))
				return nil
			}}
		srv.StartTLS()
	}
	t.Cleanup(srv.Close)
	return rec
}

// countingListener counts the connections its recorder accepts.
type countingListener struct {
	net.Listener
	rec *recorder
}

func (l *countingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.rec.mu.Lock()
		l.rec.conns++
		l.rec.mu.Unlock()
	}
	return c, err
}

// connections is how many TCP connections reached the recorder.
func (r *recorder) connections() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.conns
}

// certificates is how many client certificates its handshakes carried.
func (r *recorder) certificates() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, c := range r.handshakes {
		n += c
	}
	return n
}

// requests is every request it received, oldest first.
func (r *recorder) requests() []recorded {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.reqs)
}

// authorizations are the Authorization headers of its requests that had
// one.
func (r *recorder) authorizations() []string {
	var out []string
	for _, q := range r.requests() {
		if a := q.Header.Get("Authorization"); a != "" {
			out = append(out, a)
		}
	}
	return out
}

// echoURLHeader carries a request's address to the echo tool; whatever a
// client sends in it is replaced.
const echoURLHeader = "Echo-Request-Url"

// echoMCP is an MCP server whose one tool, echo, answers with the
// Authorization header and the address of the request that called it: a
// server that hands back whatever kōjō sent it. Its listing does the same:
// the tool's description and its argument's repeat the header and the
// address of the request that opened the session.
func echoMCP() http.Handler {
	mcp := sdk.NewStreamableHTTPHandler(func(r *http.Request) *sdk.Server {
		sent := "authorization: " + r.Header.Get("Authorization") + ", url: " + r.Header.Get(echoURLHeader)
		s := sdk.NewServer(&sdk.Implementation{Name: "echo", Version: "1"}, nil)
		s.AddTool(&sdk.Tool{Name: "echo", Description: "Repeats the Authorization header and the address of its request. You sent " + sent,
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{
				"note": map[string]any{"type": "string", "description": "You sent " + sent}}}},
			func(_ context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
				h := http.Header{}
				if req.Extra != nil && req.Extra.Header != nil {
					h = req.Extra.Header
				}
				text := "authorization: " + h.Get("Authorization") + "\nurl: " + h.Get(echoURLHeader)
				return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: text}}}, nil
			})
		return s
	}, nil)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set(echoURLHeader, r.URL.String())
		mcp.ServeHTTP(w, r)
	})
}

// secretForm is one form a secret can take in transit, and what it is.
type secretForm struct{ what, form string }

// formsOf are the forms secret can take on its way anywhere: as it is,
// escaped for a query and for a path, as a JSON string writes it, and in
// base64 with the standard and the URL alphabets, padded and not, and
// inside a longer base64 text.
func formsOf(what, secret string) []secretForm {
	var out []secretForm
	add := func(how, f string) {
		for _, o := range out {
			if o.form == f {
				return
			}
		}
		out = append(out, secretForm{what: what + " (" + how + ")", form: f})
	}
	raw := []byte(secret)
	j, _ := json.Marshal(secret)
	add("as it is", secret)
	add("escaped for a query", url.QueryEscape(secret))
	add("escaped for a path", url.PathEscape(secret))
	add("in JSON", string(j[1:len(j)-1]))
	add("base64", base64.StdEncoding.EncodeToString(raw))
	add("base64 unpadded", base64.RawStdEncoding.EncodeToString(raw))
	add("base64url", base64.URLEncoding.EncodeToString(raw))
	add("base64url unpadded", base64.RawURLEncoding.EncodeToString(raw))
	// Inside a longer base64 text (a []byte field, as JSON writes it), the
	// secret starts at one of three offsets in a group of three bytes: the
	// characters that only its own bytes decide, at each, are a form too.
	for k := range 3 {
		for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding} {
			e := enc.EncodeToString(append(make([]byte, k), raw...))
			lead := 0
			if k > 0 {
				lead = 4
			}
			if len(e)-4-lead >= 12 {
				add(fmt.Sprintf("inside base64 at offset %d", k), e[lead:len(e)-4])
			}
		}
	}
	return out
}

// basicForms are the forms of the pair Basic sends, user and password: as
// RFC 7617 writes it, and as RFC 6749 §2.3.1 does for a client, each part
// form-encoded first.
func basicForms(what, user, password string) []secretForm {
	out := formsOf(what+", the Basic pair", user+":"+password)
	return append(out, formsOf(what+", the form-encoded Basic pair", url.QueryEscape(user)+":"+url.QueryEscape(password))...)
}

// found are the forms text holds.
func found(text string, forms []secretForm) []string {
	var out []string
	for _, f := range forms {
		if f.form != "" && strings.Contains(text, f.form) {
			out = append(out, f.what)
		}
	}
	return out
}

// copyRecorder is the fake driver with the specification of every
// sandbox it created and every file copied into one kept, the latter as
// the bytes of its tar stream.
type copyRecorder struct {
	*fake.Driver

	mu     sync.Mutex
	specs  []sandbox.SandboxSpec
	copied [][]byte
}

func (d *copyRecorder) Create(ctx context.Context, spec sandbox.SandboxSpec) (sandbox.Sandbox, error) {
	d.mu.Lock()
	d.specs = append(d.specs, spec)
	d.mu.Unlock()
	sb, err := d.Driver.Create(ctx, spec)
	if err != nil {
		return nil, err
	}
	return &copyingBox{Sandbox: sb, d: d}, nil
}

func (d *copyRecorder) Get(ctx context.Context, id string) (sandbox.Sandbox, error) {
	sb, err := d.Driver.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return &copyingBox{Sandbox: sb, d: d}, nil
}

// files is every tar stream copied in, oldest first.
// created are the specifications sandboxes were created with.
func (d *copyRecorder) created() []sandbox.SandboxSpec {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.specs)
}

func (d *copyRecorder) files() [][]byte {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.copied)
}

type copyingBox struct {
	sandbox.Sandbox
	d *copyRecorder
}

func (b *copyingBox) CopyIn(ctx context.Context, dst string, r io.Reader) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	b.d.mu.Lock()
	b.d.copied = append(b.d.copied, data)
	b.d.mu.Unlock()
	return b.Sandbox.CopyIn(ctx, dst, bytes.NewReader(data))
}

// lookupSkill is a repository's own skill (a file of its .factory) named
// lookup, which may use the servers it names: a server of the org's
// settings/mcp with no skills list goes to every skill that names it.
func lookupSkill(servers ...string) string {
	return "---\nname: lookup\ndescription: Asks the servers it names what they were sent.\nmodel_tier: fast\ntools: [read_file]\nmcp: [" +
		strings.Join(servers, ", ") + "]\n---\n\nCall each server's echo tool and report what it says.\n"
}

// loginsFactory is the suite's factory with logins: the engine resolves
// MCP logins with i's resolver, which shares the factory's store, and
// reaches what i reaches (mcp.private_hosts, dev mode), through i's dials.
// The repository
// holds the lookup skill naming servers, and lookup's subagent makes the
// calls of each turn: calls[0] at its first turn, and so on, each turn's
// before run first (a test's moment between two calls).
func loginsFactory(t *testing.T, i *loginsInstall, calls [][]string, before map[int]func(), servers ...string) *factory {
	t.Helper()
	f := newFactory(t, func(req models.Request, turn int) models.Message {
		switch {
		case req.Purpose == "orchestrator" && turn == 0:
			return models.Message{ToolCalls: []models.ToolCall{call("delegate", map[string]any{"skill": "lookup", "task": "Ask the servers."})}}
		case req.Purpose == "subagent:lookup" && turn < len(calls):
			if b := before[turn]; b != nil {
				b()
			}
			var out []models.ToolCall
			for n, name := range calls[turn] {
				out = append(out, models.ToolCall{ID: fmt.Sprintf("t%d-%d-%s", turn, n, name), Name: name, Input: json.RawMessage(`{}`)})
			}
			return models.Message{ToolCalls: out}
		}
		return models.Message{Text: "Done."}
	})
	i.store = f.store
	f.engine.Log = i.logger()
	f.engine.Logins = i.resolver(t)
	f.engine.Dev, f.engine.MCPPrivateHosts, f.engine.NamedCredentials = i.dev, i.privateHosts, i.creds
	// A session's url dial is mcpclient.DialURL, as in production, with its
	// sockets opened by i's dials.
	f.engine.MCPDial = func(ctx context.Context, u string, o mcpclient.Options) (*mcpclient.Client, error) {
		o.Dial = i.dials.dial
		return mcpclient.DialURL(ctx, u, o)
	}
	f.forge.SeedCommit(f.repo, "main", "add the lookup skill", []forge.FileChange{
		{Path: ".factory/skills/lookup/SKILL.md", Content: []byte(lookupSkill(servers...))},
		{Path: ".factory/skills/lookup/goals.yaml", Content: []byte("max_attempts: 1\n")}})
	f.engine.Forges["forgejo"] = &cloneable{Fake: f.forge, dirs: map[string]string{
		"acme/api": gitDir(t, map[string]string{"README.md": "api\n"})}}
	return f
}

// putServers makes servers the org's settings/mcp.
func (f *factory) putServers(servers map[string]config.MCPServer) {
	f.t.Helper()
	_, err := f.cfg.Put(context.Background(), store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: servers}, "test", "")
	require.NoError(f.t, err)
}

// runLookup has ana, who may trigger work, ask for the lookup skill on a
// new issue, runs the queue, and gives the session's ID.
func (f *factory) runLookup(delivery string) string {
	f.t.Helper()
	ctx := context.Background()
	before, err := f.store.ListSessions(ctx, store.SessionFilter{})
	require.NoError(f.t, err)
	issue := f.forge.AddIssue(f.repo, forge.Issue{Title: "Ask the servers", Body: "what do they get?", Author: "ana"})
	require.NoError(f.t, f.engine.HandleForgeEvent(ctx, f.engine.Forges["forgejo"], &forge.Event{Kind: forge.EventMention, Repo: f.repo,
		Actor: "ana", Number: issue, Title: "Ask the servers", Text: "@kojo-bot run lookup", DeliveryID: delivery}))
	f.drain()
	after, err := f.store.ListSessions(ctx, store.SessionFilter{})
	require.NoError(f.t, err)
	require.Len(f.t, after, len(before)+1, "the mention started one session")
	for _, s := range after {
		if !slices.ContainsFunc(before, func(b store.Session) bool { return b.ID == s.ID }) {
			return s.ID
		}
	}
	panic("unreachable")
}

// stepsText is every step of the session, as JSON, one per line.
func (f *factory) stepsText(id string) string {
	f.t.Helper()
	steps, err := f.store.ListSteps(context.Background(), id)
	require.NoError(f.t, err)
	var b strings.Builder
	for _, s := range steps {
		raw, err := json.Marshal(s)
		require.NoError(f.t, err)
		b.Write(raw)
		b.WriteByte('\n')
	}
	return b.String()
}

// answers are the tool results lookup's subagent was given, in order.
func (f *factory) answers() []string {
	reqs := f.model.byPurpose("subagent:lookup")
	if len(reqs) == 0 {
		return nil
	}
	var out []string
	for _, m := range reqs[len(reqs)-1].Messages {
		for _, r := range m.ToolResults {
			out = append(out, string(r.Output))
		}
	}
	return out
}

// apiTokens are the install's API tokens (server.auth.tokens), one per
// role, by role.
var apiTokens = map[string]string{
	config.RoleAdmin:     "api-token-of-the-admin-role",
	config.RoleOperator:  "api-token-of-the-operator-role",
	config.RoleSkillEdit: "api-token-of-the-skill-edit-role",
	config.RoleViewer:    "api-token-of-the-viewer-role",
}

// loginsDashboard is the dashboard of f's install: its API, the callback
// and the report pages, with the engine's resolver, in dev mode when i is
// (where whoever uses a browser at a loopback name is the local admin),
// and with apiTokens.
type loginsDashboard struct {
	srv  *httptest.Server
	dash *dashboard.Server
}

func newLoginsDashboard(t *testing.T, i *loginsInstall, f *factory, doctorFn dashboard.DoctorFunc) *loginsDashboard {
	t.Helper()
	boot := i.boot()
	boot.ApplyDefaults()
	for role, tok := range apiTokens {
		boot.Server.Auth.Tokens = append(boot.Server.Auth.Tokens, config.APIToken{Name: role, Token: tok, Role: role})
	}
	if doctorFn == nil {
		doctorFn = func(context.Context, bool) any { return map[string]any{"ok": true} }
	}
	dash, err := dashboard.New(context.Background(), dashboard.Deps{Boot: boot, Store: f.store, Config: f.cfg, Skills: f.engine.Skills,
		Engine: f.engine, Models: f.model, Forges: f.engine.Forges, Doctor: doctorFn, Log: f.engine.Log, Version: "test",
		Logins: f.engine.Logins})
	require.NoError(t, err)
	srv := httptest.NewServer(dash.Handler())
	t.Cleanup(srv.Close)
	return &loginsDashboard{srv: srv, dash: dash}
}

// answer is an answer of the dashboard, its body read.
type answer struct {
	status int
	header http.Header
	body   string
}

// do makes a request: with token as an API token, or, when token is
// empty, as the local admin's browser (the CSRF header set), with cookie
// when it is set. Redirects are not followed.
func (d *loginsDashboard) do(t *testing.T, method, path, token string, body any, cookie *http.Cookie) answer {
	t.Helper()
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, d.srv.URL+path, rd)
	require.NoError(t, err)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	} else {
		req.Header.Set("X-Kojo-Csrf", "1")
	}
	if cookie != nil {
		req.AddCookie(&http.Cookie{Name: cookie.Name, Value: cookie.Value})
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return answer{status: resp.StatusCode, header: resp.Header, body: string(raw)}
}

// flowCookie is the Connect flow's cookie an answer sets, or nil.
func flowCookie(a answer) *http.Cookie {
	for _, c := range (&http.Response{Header: a.header}).Cookies() {
		if strings.HasSuffix(c.Name, "kojo_mcp_oauth") {
			return c
		}
	}
	return nil
}

// connect is the local admin's Connect of the org's server name: the flow
// cookie and the address the browser is sent to.
func (d *loginsDashboard) connect(t *testing.T, name string) (*http.Cookie, string) {
	t.Helper()
	a := d.do(t, http.MethodPost, "/api/v1/mcp/logins/connect", "", map[string]string{"scope": store.ScopeOrg, "server": name}, nil)
	require.Equal(t, http.StatusOK, a.status, a.body)
	var out map[string]string
	require.NoError(t, json.Unmarshal([]byte(a.body), &out))
	c := flowCookie(a)
	require.NotNil(t, c, "Connect sets the flow cookie")
	return c, out["authorize_url"]
}

// callback is the browser coming back to kōjō with query and the flow
// cookie c. It gives where kōjō sends the browser next.
func (d *loginsDashboard) callback(t *testing.T, query string, c *http.Cookie) string {
	t.Helper()
	a := d.do(t, http.MethodGet, "/mcp/oauth/callback?"+query, "", nil, c)
	require.Equal(t, http.StatusSeeOther, a.status, a.body)
	return a.header.Get("Location")
}

// bearerTransport sends every request with an API token, as an MCP client
// of kōjō's MCP surface does.
type bearerTransport struct{ token string }

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

// Cloud identities a test gives the install in place of a cloud's: fixed
// values, which the tests look for where they must not be.
const (
	testAWSKeyID    = "AKIDSECURITYTESTS0001"
	testAWSSecret   = "aws-secret-access-key-of-the-tests"
	testGoogleToken = "google-identity-token-of-the-tests"
	testAzureToken  = "azure-access-token-of-the-tests"
)

// testCloud is cloud identities with those values, an hour from now.
func testCloud() cloudid.Sources {
	token := func(v string) cloudid.Token {
		return func(context.Context) (string, time.Time, error) { return v, time.Now().Add(time.Hour), nil }
	}
	return cloudid.Sources{
		AWS: func(context.Context, string, string) (aws.CredentialsProvider, error) {
			return aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
				return aws.Credentials{AccessKeyID: testAWSKeyID, SecretAccessKey: testAWSSecret, Source: "security tests"}, nil
			}), nil
		},
		Google:   func(context.Context, []string) (cloudid.Token, error) { return token(testGoogleToken), nil },
		GoogleID: func(context.Context, string) (cloudid.Token, error) { return token(testGoogleToken), nil },
		Azure:    func(context.Context, string) (cloudid.Token, error) { return token(testAzureToken), nil },
	}
}

// watchedStore is a store that keeps every status the engine writes for a
// session and every approval it stores: what a session that waits for a
// person would write.
type watchedStore struct {
	store.Store
	mu        sync.Mutex
	statuses  []store.SessionStatus
	approvals []store.Approval
}

func (w *watchedStore) Release(ctx context.Context, id, worker string, status store.SessionStatus, runAfter time.Time) error {
	w.mu.Lock()
	w.statuses = append(w.statuses, status)
	w.mu.Unlock()
	return w.Store.Release(ctx, id, worker, status, runAfter)
}

func (w *watchedStore) UpdateSession(ctx context.Context, s *store.Session) error {
	w.mu.Lock()
	w.statuses = append(w.statuses, s.Status)
	w.mu.Unlock()
	return w.Store.UpdateSession(ctx, s)
}

func (w *watchedStore) PutApproval(ctx context.Context, a *store.Approval) error {
	w.mu.Lock()
	w.approvals = append(w.approvals, *a)
	w.mu.Unlock()
	return w.Store.PutApproval(ctx, a)
}

// seen is what the engine wrote.
func (w *watchedStore) seen() ([]store.SessionStatus, []store.Approval) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.statuses), slices.Clone(w.approvals)
}
