package doctor_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"log/slog"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/doctor"
	"github.com/xavidop/kojo/internal/mcplogin"
	"github.com/xavidop/kojo/internal/mcplogin/mcplogintest"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
	"github.com/xavidop/kojo/internal/store/postgres"
)

// The production store gives doctor its pool's size.
var _ doctor.Pool = (*postgres.Store)(nil)

// The secrets.key of the tests, and another key.
var (
	loginKey = strings.Repeat("k", 32)
	oldKey   = strings.Repeat("o", 32)
)

// The sign-in fixed words doctor gives.
const (
	notConnectedNote = "not connected: an admin connects it in Settings › MCP"
	leftoverNote     = ": remove it in Settings › MCP or with kojo mcp logout"
)

// loginEnv is the fake OAuth and MCP server (plain http on loopback, which
// dev mode reaches), a dev kojo.yaml with a secrets key and an http
// public_url, the memory store, and the resolver of that kojo.yaml and
// store, logging to log: what the app gives doctor.
type loginEnv struct {
	fake *mcplogintest.Server
	boot *config.Boot
	st   store.Store
	r    *mcplogin.Resolver
	log  *syncBuffer
}

func newLoginEnv(t *testing.T, o mcplogintest.Options, creds map[string]config.NamedCredential, key string) *loginEnv {
	t.Helper()
	if o.IDToken == nil {
		o.IDToken = map[string]any{"preferred_username": mcplogintest.Account}
	}
	e := &loginEnv{fake: mcplogintest.New(t, o), st: memory.New(), log: &syncBuffer{}}
	e.boot = loginBoot(creds, key)
	e.r = e.resolver(t, e.boot)
	return e
}

// syncBuffer is a log that several handlers, on the goroutines of
// doctor's probes, may write at once: a handler serializes its own writes
// only.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// loginBoot is a dev kojo.yaml with creds, secrets.key key and the previous
// keys, and an http public_url (dev mode accepts one).
func loginBoot(creds map[string]config.NamedCredential, key string, previous ...string) *config.Boot {
	b := devBoot(creds)
	b.Secrets = config.Secrets{Key: key, PreviousKeys: previous}
	b.Server.PublicURL = "http://kojo.test"
	return b
}

// resolver is the resolver of boot on e's store, logging to e.log.
func (e *loginEnv) resolver(t *testing.T, boot *config.Boot) *mcplogin.Resolver {
	t.Helper()
	r, err := mcplogin.FromBoot(boot, e.st, slog.New(slog.NewTextHandler(e.log, nil)))
	require.NoError(t, err)
	return r
}

// tracker is a url server at the fake that signs in with OAuth.
func (e *loginEnv) tracker() config.MCPServer {
	return config.MCPServer{URL: e.fake.URL, OAuth: &config.MCPOAuth{}, Tools: []string{"*"}}
}

// connect is an admin's whole sign-in to the server name of scope, whose
// entry is srv.
func (e *loginEnv) connect(t *testing.T, scope, name string, srv config.MCPServer) {
	t.Helper()
	ctx := context.Background()
	who := mcplogin.Person{Subject: "sub-ana", Actor: "ana@acme.test", Label: "ana@acme.test"}
	s, err := e.r.Begin(ctx, scope, name, srv, who)
	require.NoError(t, err)
	cb, err := e.fake.Approve(ctx, s.AuthorizeURL)
	require.NoError(t, err)
	f := e.r.Finish(ctx, s.Cookie, cb.Query(), who, func(sc, sv string) (config.MCPServer, bool) {
		return srv, sc == scope && sv == name
	})
	require.Equal(t, mcplogin.ResultConnected, f.Result)
}

// check is doctor's line of the org's server name, srv, with e's resolver.
func (e *loginEnv) check(name string, srv config.MCPServer) (string, string) {
	return doctor.CheckMCPServer(context.Background(), doctor.MCPProbe{Boot: e.boot, Logins: e.r, Scope: store.ScopeOrg}, name, srv)
}

// certPair writes a self-signed client certificate valid until notAfter
// and its key into dir, as <name>.pem and <name>.key.
func certPair(t *testing.T, dir, name string, notAfter time.Time) (certFile, keyFile string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "kojo"},
		NotBefore: notAfter.Add(-60 * 24 * time.Hour), NotAfter: notAfter,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	kder, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	certFile, keyFile = filepath.Join(dir, name+".pem"), filepath.Join(dir, name+".key")
	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder}), 0o600))
	return certFile, keyFile
}

// day is t's date as doctor writes it.
func day(t time.Time) string { return t.UTC().Format("2 Jan 2006") }

// hostPort is the host and port of the address raw.
func hostPort(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	require.NoError(t, err)
	return u.Host
}

// certServer is an MCP server offering search over plain http, and the
// entry of a server there whose client certificate is the credential mtls
// (cert and key files), whose hosts list the server.
func certServer(t *testing.T, certFile, keyFile string) (map[string]config.NamedCredential, config.MCPServer) {
	t.Helper()
	var auth atomic.Value
	srv := mcpServer(t, &auth, "search")
	creds := map[string]config.NamedCredential{"mtls": {Type: config.CredentialClientCert, CertFile: certFile, KeyFile: keyFile,
		Hosts: []string{hostPort(t, srv.URL)}}}
	return creds, config.MCPServer{URL: srv.URL + "/mcp", ClientCert: "mtls", Tools: []string{"search"}}
}

// A name the entry gives that kojo.yaml does not hold fails in Task 8's
// words, before anything is looked up or read: a credential, a client
// certificate, an oauth block's client, for client credentials and for a
// sign-in, which would otherwise be "not connected" (doctor's own Check,
// ahead of the sign-in's checks: the resolver has a key, an address for
// the sign-in to come back to and a store).
func TestDoctorMCPLoginNameNotInKojoYAML(t *testing.T) {
	var auth atomic.Value
	srv := mcpServer(t, &auth, "search")
	e := newLoginEnv(t, mcplogintest.Options{}, nil, loginKey)
	for _, entry := range []config.MCPServer{
		{URL: srv.URL, Credential: "nope", Tools: []string{"*"}},
		{URL: srv.URL, ClientCert: "nope", Tools: []string{"*"}},
		{URL: srv.URL, OAuth: &config.MCPOAuth{Grant: config.GrantClientCredentials, Client: "nope"}, Tools: []string{"*"}},
		{URL: srv.URL, OAuth: &config.MCPOAuth{Client: "nope"}, Tools: []string{"*"}},
	} {
		s, d := e.check("docs", entry)
		assert.Equal(t, doctor.Fail, s)
		assert.Equal(t, "the credential nope is not one of kojo.yaml's credentials", d)
	}
	assert.Nil(t, auth.Load(), "nothing reached the server")
}

// A credential the field cannot take, or one whose hosts do not list the
// server's, fails in the resolver's Refused words.
func TestDoctorMCPLoginRefused(t *testing.T) {
	var auth atomic.Value
	srv := mcpServer(t, &auth, "search")
	host := hostPort(t, srv.URL)
	certFile, keyFile := certPair(t, t.TempDir(), "c", time.Now().Add(90*24*time.Hour))
	boot := devBoot(map[string]config.NamedCredential{
		"docs":   {Value: testKey, Hosts: []string{"docs.example"}},
		"header": {Value: testKey},
		"mtls":   {Type: config.CredentialClientCert, CertFile: certFile, KeyFile: keyFile, Hosts: []string{"docs.example"}},
		"app":    {Type: config.CredentialOAuthClient, ClientID: "abc", Value: testKey, Hosts: []string{host}, TokenHosts: []string{host}},
	})
	for _, c := range []struct {
		entry config.MCPServer
		want  string
	}{
		{config.MCPServer{URL: srv.URL, Credential: "docs"},
			"the credential docs may not be sent to " + host + ": kojo.yaml lists the hosts it is for (credentials.docs.hosts)"},
		{config.MCPServer{URL: srv.URL, Credential: "mtls"}, "credential mtls is of type client_cert: name it as the server's client_cert"},
		{config.MCPServer{URL: srv.URL, Credential: "app"}, "credential app is of type oauth_client: name it in the server's oauth block as client"},
		{config.MCPServer{URL: srv.URL, ClientCert: "header"},
			"credential header is of type header: a server's client_cert names a credential of type client_cert"},
		{config.MCPServer{URL: srv.URL, ClientCert: "mtls"},
			"the credential mtls may not be sent to " + host + ": kojo.yaml lists the hosts it is for (credentials.mtls.hosts)"},
		{config.MCPServer{URL: srv.URL, OAuth: &config.MCPOAuth{Grant: config.GrantClientCredentials, Client: "header"}},
			"credential header is of type header: an oauth block's client names a credential of type oauth_client"},
	} {
		c.entry.Tools = []string{"*"}
		s, d := doctor.CheckMCPServer(context.Background(), doctor.MCPProbe{Boot: boot}, "docs", c.entry)
		assert.Equal(t, doctor.Fail, s, c.want)
		assert.Equal(t, c.want, d)
		assert.NotContains(t, d, testKey)
	}
	assert.Nil(t, auth.Load(), "nothing reached the server")
}

// A certificate that does not parse, or that is not the pair of its key,
// fails naming the cert_file and nothing of its content.
func TestDoctorMCPLoginCertificateDoesNotLoad(t *testing.T) {
	dir := t.TempDir()
	certA, keyA := certPair(t, dir, "a", time.Now().Add(90*24*time.Hour))
	_, keyB := certPair(t, dir, "b", time.Now().Add(90*24*time.Hour))
	garbage := filepath.Join(dir, "garbage.pem")
	require.NoError(t, os.WriteFile(garbage, []byte("-----BEGIN CERTIFICATE-----\nnot base64 at all\n-----END CERTIFICATE-----\n"), 0o600))

	creds, entry := certServer(t, certA, keyB)
	e := newLoginEnv(t, mcplogintest.Options{}, creds, loginKey)
	s, d := e.check("docs", entry)
	assert.Equal(t, doctor.Fail, s)
	assert.Equal(t, "certificate "+certA+" does not match its key", d)

	creds, entry = certServer(t, garbage, keyA)
	e = newLoginEnv(t, mcplogintest.Options{}, creds, loginKey)
	s, d = e.check("docs", entry)
	assert.Equal(t, doctor.Fail, s)
	assert.Equal(t, "certificate "+garbage+" does not parse", d)
	assert.NotContains(t, d, "not base64")
}

// An expired certificate fails with the day it expired.
func TestDoctorMCPLoginCertificateExpired(t *testing.T) {
	notAfter := time.Now().Add(-26 * time.Hour)
	certFile, keyFile := certPair(t, t.TempDir(), "c", notAfter)
	creds, entry := certServer(t, certFile, keyFile)
	e := newLoginEnv(t, mcplogintest.Options{}, creds, loginKey)
	s, d := e.check("docs", entry)
	assert.Equal(t, doctor.Fail, s)
	leaf, err := e.r.Certificate("mtls")
	require.NoError(t, err)
	assert.Equal(t, "certificate "+certFile+" expired on "+day(leaf.NotAfter), d)
}

// A server that signs in with OAuth needs secrets.key: without it nothing
// a sign-in gives can be kept.
func TestDoctorMCPLoginNoSecretsKey(t *testing.T) {
	e := newLoginEnv(t, mcplogintest.Options{}, nil, "")
	s, d := e.check("tracker", e.tracker())
	assert.Equal(t, doctor.Fail, s)
	assert.Equal(t, "no secrets key: set secrets.key in kojo.yaml", d)

	// The key comes first: an http public_url outside dev mode, which the
	// next check refuses, is not what the line says.
	boot := loginBoot(nil, "")
	boot.Dev = false
	s, d = doctor.CheckMCPServer(context.Background(), doctor.MCPProbe{Boot: boot, Logins: e.resolver(t, boot)}, "tracker", e.tracker())
	assert.Equal(t, doctor.Fail, s)
	assert.Equal(t, "no secrets key: set secrets.key in kojo.yaml", d)
	assert.Zero(t, e.fake.Requests(), "nothing was asked of the server")
}

// A sign-in comes back to server.public_url, so OAuth needs an https one,
// or in dev mode an http one.
func TestDoctorMCPLoginNeedsAPublicURL(t *testing.T) {
	e := newLoginEnv(t, mcplogintest.Options{}, nil, loginKey)
	for _, c := range []struct {
		url string
		dev bool
	}{{"", true}, {"http://kojo.test", false}, {"https://", true}} {
		boot := loginBoot(nil, loginKey)
		boot.Server.PublicURL, boot.Dev = c.url, c.dev
		r := e.resolver(t, boot)
		s, d := doctor.CheckMCPServer(context.Background(), doctor.MCPProbe{Boot: boot, Logins: r}, "tracker", e.tracker())
		assert.Equal(t, doctor.Fail, s, c.url)
		assert.Equal(t, "sign-in needs an https server.public_url", d, c.url)
	}
	assert.Zero(t, e.fake.Requests(), "nothing was asked of the server")
}

// A login sealed under a key kojo.yaml does not list fails in Task 12's
// NoKey words.
func TestDoctorMCPLoginSealedUnderAnUnlistedKey(t *testing.T) {
	e := newLoginEnv(t, mcplogintest.Options{}, nil, oldKey)
	e.connect(t, store.ScopeOrg, "tracker", e.tracker())
	boot := loginBoot(nil, loginKey)
	s, d := doctor.CheckMCPServer(context.Background(), doctor.MCPProbe{Boot: boot, Logins: e.resolver(t, boot)}, "tracker", e.tracker())
	assert.Equal(t, doctor.Fail, s)
	assert.Equal(t, "its login is sealed with a key kojo.yaml does not list: add it to secrets.previous_keys or connect again", d)
}

// A login that lost its grant fails with the day its access token
// expired, or without a day when the provider gave none or it is still
// ahead.
func TestDoctorMCPLoginNeedsLogin(t *testing.T) {
	e := newLoginEnv(t, mcplogintest.Options{}, nil, loginKey)
	e.connect(t, store.ScopeOrg, "tracker", e.tracker())
	lose := func(expiry time.Time) {
		_, err := e.st.UpdateMCPLogin(context.Background(), store.ScopeOrg, "tracker", func(l *store.MCPLogin) error {
			l.Status, l.Expiry, l.LastFailure = store.MCPLoginNeedsLogin, expiry, "the authorization server refused the refresh token"
			return nil
		})
		require.NoError(t, err)
	}
	before := e.fake.Requests()

	lose(time.Date(2026, 11, 30, 23, 30, 0, 0, time.FixedZone("x", -3*3600)))
	s, d := e.check("tracker", e.tracker())
	assert.Equal(t, doctor.Fail, s)
	assert.Equal(t, "sign-in expired on 1 Dec 2026: connect again in Settings › MCP", d, "the day is in UTC")

	for _, expiry := range []time.Time{{}, time.Now().Add(time.Hour)} {
		lose(expiry)
		s, d = e.check("tracker", e.tracker())
		assert.Equal(t, doctor.Fail, s)
		assert.Equal(t, "sign-in expired: connect again in Settings › MCP", d)
	}
	assert.Equal(t, before, e.fake.Requests(), "nothing was asked of the server")
}

// A server with no login it can use is not connected: none stored, or a
// sign-in that has not finished.
func TestDoctorMCPLoginNotConnected(t *testing.T) {
	e := newLoginEnv(t, mcplogintest.Options{}, nil, loginKey)
	s, d := e.check("tracker", e.tracker())
	assert.Equal(t, doctor.Fail, s)
	assert.Equal(t, notConnectedNote, d)

	_, err := e.r.Begin(context.Background(), store.ScopeOrg, "tracker", e.tracker(),
		mcplogin.Person{Subject: "sub-ana", Actor: "ana@acme.test", Label: "ana@acme.test"})
	require.NoError(t, err)
	s, d = e.check("tracker", e.tracker())
	assert.Equal(t, doctor.Fail, s)
	assert.Equal(t, notConnectedNote, d, "a sign-in under way")
}

// A cloud identity that does not resolve fails in Task 8's words.
func TestDoctorMCPLoginCloudIdentity(t *testing.T) {
	var auth atomic.Value
	srv := mcpServer(t, &auth, "search")
	creds := map[string]config.NamedCredential{"graph": {Type: config.CredentialAzure, Scope: "api://0000/.default",
		Hosts: []string{hostPort(t, srv.URL)}}}
	boot := loginBoot(creds, loginKey)
	d, err := mcplogin.BootDeps(boot, memory.New(), slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	d.Cloud = (&doctorCloud{failLookup: true}).sources()
	s, detail := doctor.CheckMCPServer(context.Background(), doctor.MCPProbe{Boot: boot, Logins: mcplogin.New(d)}, "graph",
		config.MCPServer{URL: srv.URL + "/mcp", Credential: "graph", Tools: []string{"*"}})
	assert.Equal(t, doctor.Fail, s)
	assert.Equal(t, "the Azure identity did not resolve: see the server log", detail)
}

// A listing refused with 401 or 403 on an OAuth login is the sign-in
// refused: the token was sent and not taken.
func TestDoctorMCPLoginRefusedByTheServer(t *testing.T) {
	for _, code := range []int{401, 403} {
		e := newLoginEnv(t, mcplogintest.Options{}, nil, loginKey)
		e.connect(t, store.ScopeOrg, "tracker", e.tracker())
		e.fake.Fail("mcp", code, nil, "go away "+testKey, 100)
		s, d := e.check("tracker", e.tracker())
		assert.Equal(t, doctor.Fail, s, code)
		assert.Equal(t, "the sign-in was refused (HTTP "+map[int]string{401: "401", 403: "403"}[code]+")", d)
	}
}

// A certificate that expires within fourteen days is a warning once the
// listing works; fifteen days ahead is not.
func TestDoctorWarnsFromFourteenDaysBefore(t *testing.T) {
	dir := t.TempDir()
	for _, c := range []struct {
		name   string
		ahead  time.Duration
		status string
	}{{"fifteen", 15 * 24 * time.Hour, doctor.OK}, {"fourteen", 14 * 24 * time.Hour, doctor.Warn}} {
		certFile, keyFile := certPair(t, dir, c.name, time.Now().Add(c.ahead))
		creds, entry := certServer(t, certFile, keyFile)
		e := newLoginEnv(t, mcplogintest.Options{}, creds, loginKey)
		s, d := e.check("docs", entry)
		assert.Equal(t, c.status, s, c.name)
		if c.status == doctor.OK {
			assert.Equal(t, "connected, 1 tools offered, login: none", d)
			continue
		}
		leaf, err := e.r.Certificate("mtls")
		require.NoError(t, err)
		assert.Equal(t, "certificate "+certFile+" expires on "+day(leaf.NotAfter), d)
	}
}

// After a Connect, the probe signs in with the stored login, lists the
// tools and says whom it signed in as.
func TestDoctorProbesAnOAuthServer(t *testing.T) {
	e := newLoginEnv(t, mcplogintest.Options{}, nil, loginKey)
	e.connect(t, store.ScopeOrg, "tracker", e.tracker())
	cfg := configWith(t, func(ctx context.Context, cfg *config.Manager) {
		_, err := cfg.Put(ctx, store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{"tracker": e.tracker()}}, "test", "")
		require.NoError(t, err)
	})
	r := doctor.Run(context.Background(), doctor.Deps{Boot: e.boot, Store: e.st, Config: cfg, Logins: e.r})
	assert.Equal(t, doctor.OK, status(r, "mcp tracker"), detail(r, "mcp tracker"))
	assert.Equal(t, "connected, 2 tools offered, login: oauth, signed in as kojo-bot", detail(r, "mcp tracker"))
	assert.Positive(t, e.fake.Requests().MCP, "the server was asked")
	for _, c := range r.Checks {
		for _, tok := range e.fake.Tokens() {
			assert.NotContains(t, c.Detail, tok)
		}
	}

	// No account: the line says nothing of one. A server with no login says
	// so, and a client_credentials one names its kind.
	e = newLoginEnv(t, mcplogintest.Options{IDToken: map[string]any{}, Clients: map[string]string{"abc": "client-secret-0123456789"}}, nil, loginKey)
	host := hostPort(t, e.fake.URL)
	e.boot.Credentials = map[string]config.NamedCredential{"app": {Type: config.CredentialOAuthClient, ClientID: "abc",
		Value: "client-secret-0123456789", Hosts: []string{host}, TokenHosts: []string{host}}}
	e.r = e.resolver(t, e.boot)
	e.connect(t, store.ScopeOrg, "tracker", e.tracker())
	s, d := e.check("tracker", e.tracker())
	assert.Equal(t, doctor.OK, s, d)
	assert.Equal(t, "connected, 2 tools offered, login: oauth", d)
	billing := config.MCPServer{URL: e.fake.URL, OAuth: &config.MCPOAuth{Grant: config.GrantClientCredentials, Client: "app"}, Tools: []string{"*"}}
	s, d = e.check("billing", billing)
	assert.Equal(t, doctor.OK, s, d)
	assert.Equal(t, "connected, 2 tools offered, login: client_credentials", d)
}

// Doctor without a store cannot tell a server that is not connected from
// one whose login it cannot read, and says so; with one, a server is not
// connected only when the store says so. SkipProbe leaves the MCP probes
// in, as the CLI's local doctor runs them.
func TestDoctorWithoutAStore(t *testing.T) {
	e := newLoginEnv(t, mcplogintest.Options{}, nil, loginKey)
	cfg := configWith(t, func(ctx context.Context, cfg *config.Manager) {
		_, err := cfg.Put(ctx, store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{"tracker": e.tracker()}}, "test", "")
		require.NoError(t, err)
	})

	r := doctor.Run(context.Background(), doctor.Deps{Boot: e.boot, Config: cfg, SkipProbe: true})
	assert.Equal(t, doctor.Skip, status(r, "mcp tracker"))
	assert.Equal(t, "the logins could not be read", detail(r, "mcp tracker"))

	r = doctor.Run(context.Background(), doctor.Deps{Boot: e.boot, Store: e.st, Config: cfg, SkipProbe: true})
	assert.Equal(t, doctor.Fail, status(r, "mcp tracker"))
	assert.Equal(t, notConnectedNote, detail(r, "mcp tracker"))

	e.connect(t, store.ScopeOrg, "tracker", e.tracker())
	r = doctor.Run(context.Background(), doctor.Deps{Boot: e.boot, Store: e.st, Config: cfg, SkipProbe: true})
	assert.Equal(t, doctor.OK, status(r, "mcp tracker"), detail(r, "mcp tracker"))
	assert.Equal(t, "connected, 2 tools offered, login: oauth, signed in as kojo-bot", detail(r, "mcp tracker"))
}

// failingLogins is a store whose list of logins fails.
type failingLogins struct{ store.Store }

func (failingLogins) ListMCPLogins(context.Context, string) ([]store.MCPLogin, error) {
	return nil, errors.New("connection reset by peer")
}

// A login no entry signs in with is one warning line, for the org's
// settings/mcp and for an enabled repository's own; a login an entry signs
// in with is not one.
func TestDoctorLeftovers(t *testing.T) {
	e := newLoginEnv(t, mcplogintest.Options{}, nil, loginKey)
	const repo = "forgejo/acme/api"
	tracker := e.tracker()
	e.connect(t, store.ScopeOrg, "tracker", tracker)
	e.connect(t, store.ScopeOrg, "wiki", tracker)
	e.connect(t, store.RepoScope(repo), "tracker", tracker)
	moved := tracker
	moved.URL = e.fake.URL + "/v2"
	cfg := configWith(t, func(ctx context.Context, cfg *config.Manager) {
		put := func(scope, obj string, v any) {
			_, err := cfg.Put(ctx, scope, obj, v, "test", "")
			require.NoError(t, err)
		}
		put(store.ScopeOrg, config.ObjRepos, config.Repos{Repos: map[string]config.RepoEntry{repo: {Enabled: true}}})
		put(store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{"wiki": tracker}})
		put(store.RepoScope(repo), config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{"tracker": moved}})
	})
	r := doctor.Run(context.Background(), doctor.Deps{Boot: e.boot, Store: e.st, Config: cfg, Logins: e.r})
	assert.Equal(t, doctor.Warn, status(r, "mcp login org/tracker"))
	assert.Equal(t, "a login without a server (no server of this name)"+leftoverNote, detail(r, "mcp login org/tracker"))
	assert.Equal(t, doctor.Warn, status(r, "mcp login repo:"+repo+"/tracker"))
	assert.Equal(t, "a login without a server (the server's address changed)"+leftoverNote, detail(r, "mcp login repo:"+repo+"/tracker"))
	assert.Equal(t, "(missing)", status(r, "mcp login org/wiki"), "its entry signs in with it")
	assert.Equal(t, doctor.OK, status(r, "mcp wiki"), detail(r, "mcp wiki"))

	// A database that fails is said once, in kōjō's words.
	broken := mcplogin.New(mcplogin.Deps{Store: failingLogins{e.st}, Log: slog.New(slog.NewTextHandler(e.log, nil))})
	r = doctor.Run(context.Background(), doctor.Deps{Boot: e.boot, Store: e.st, Config: cfg, Logins: broken})
	assert.Equal(t, doctor.Fail, status(r, "mcp logins"))
	assert.Equal(t, "kōjō could not read the logins of the MCP servers from its database", detail(r, "mcp logins"))
	assert.NotContains(t, detail(r, "mcp logins"), "connection reset")
}

// Logins sealed under a previous key are counted, opening no seal: a
// server still on that key during a rollout may have written them, and
// they are sealed again at a server's start.
func TestDoctorCountsLoginsUnderAPreviousKey(t *testing.T) {
	e := newLoginEnv(t, mcplogintest.Options{}, nil, oldKey)
	e.connect(t, store.ScopeOrg, "tracker", e.tracker())
	cfg := configWith(t, func(context.Context, *config.Manager) {})
	rotated := loginBoot(nil, loginKey, oldKey)
	run := func() *doctor.Report {
		return doctor.Run(context.Background(), doctor.Deps{Boot: rotated, Store: e.st, Config: cfg, Logins: e.resolver(t, rotated)})
	}
	r := run()
	assert.Equal(t, doctor.Warn, status(r, "mcp logins"))
	assert.Equal(t, "1 login is sealed under a previous key: restart a kōjō server to seal it again before that key is removed from secrets.previous_keys (one still counted after a restart does not open under that key: connect it again or disconnect it)",
		detail(r, "mcp logins"))

	e.connect(t, store.ScopeOrg, "wiki", e.tracker())
	r = run()
	assert.Equal(t, doctor.Warn, status(r, "mcp logins"))
	assert.Equal(t, "2 logins are sealed under a previous key: restart a kōjō server to seal them again before that key is removed from secrets.previous_keys (one still counted after a restart does not open under that key: connect it again or disconnect it)",
		detail(r, "mcp logins"))

	r = doctor.Run(context.Background(), doctor.Deps{Boot: e.boot, Store: e.st, Config: cfg, Logins: e.r})
	assert.Equal(t, "(missing)", status(r, "mcp logins"), "every login is under secrets.key")
}

// A repository's own entry that signs in with OAuth is checked on its own
// line even when it equals the org's: it signs in with the repository's
// login, not the org's. Another kind of entry equal to the org's is not
// dialled again.
func TestDoctorChecksARepositorysOwnOAuthEntry(t *testing.T) {
	var auth atomic.Value
	plain := mcpServer(t, &auth, "search")
	e := newLoginEnv(t, mcplogintest.Options{}, map[string]config.NamedCredential{"docs": {Value: testKey}}, loginKey)
	e.connect(t, store.ScopeOrg, "tracker", e.tracker())
	docs := config.MCPServer{URL: plain.URL, Credential: "docs", Tools: []string{"*"}}
	servers := map[string]config.MCPServer{"tracker": e.tracker(), "docs": docs}
	cfg := configWith(t, func(ctx context.Context, cfg *config.Manager) {
		put := func(scope, obj string, v any) {
			_, err := cfg.Put(ctx, scope, obj, v, "test", "")
			require.NoError(t, err)
		}
		put(store.ScopeOrg, config.ObjRepos, config.Repos{Repos: map[string]config.RepoEntry{"forgejo/acme/api": {Enabled: true}}})
		put(store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: servers})
		put(store.RepoScope("forgejo/acme/api"), config.ObjMCP, config.MCPSettings{Servers: servers})
	})
	r := doctor.Run(context.Background(), doctor.Deps{Boot: e.boot, Store: e.st, Config: cfg, Logins: e.r})
	assert.Equal(t, doctor.OK, status(r, "mcp tracker"), detail(r, "mcp tracker"))
	assert.Equal(t, doctor.Fail, status(r, "mcp tracker forgejo/acme/api"))
	assert.Equal(t, notConnectedNote, detail(r, "mcp tracker forgejo/acme/api"))
	assert.Equal(t, doctor.OK, status(r, "mcp docs"))
	assert.Equal(t, "(missing)", status(r, "mcp docs forgejo/acme/api"))

	e.connect(t, store.RepoScope("forgejo/acme/api"), "tracker", e.tracker())
	r = doctor.Run(context.Background(), doctor.Deps{Boot: e.boot, Store: e.st, Config: cfg, Logins: e.r})
	assert.Equal(t, doctor.OK, status(r, "mcp tracker forgejo/acme/api"), detail(r, "mcp tracker forgejo/acme/api"))
}

// No detail holds what an upstream said: a cloud identity's error and a
// token endpoint's answer. The first is in the log.
func TestDoctorDetailsHoldNoUpstreamText(t *testing.T) {
	const tokenMarker = "the-token-endpoint-said-MARKER-7"
	e := newLoginEnv(t, mcplogintest.Options{Clients: map[string]string{"abc": "client-secret-0123456789"}}, nil, loginKey)
	var auth atomic.Value
	plain := mcpServer(t, &auth, "search")
	host := hostPort(t, e.fake.URL)
	e.boot.Credentials = map[string]config.NamedCredential{
		"app":   {Type: config.CredentialOAuthClient, ClientID: "abc", Value: "client-secret-0123456789", Hosts: []string{host}, TokenHosts: []string{host}},
		"graph": {Type: config.CredentialAzure, Scope: "api://0000/.default", Hosts: []string{hostPort(t, plain.URL)}},
	}
	d, err := mcplogin.BootDeps(e.boot, e.st, slog.New(slog.NewTextHandler(e.log, nil)))
	require.NoError(t, err)
	d.Cloud = (&doctorCloud{}).sources()
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(e.log, nil)))
	defer slog.SetDefault(old)
	e.fake.Fail("token", 400, nil, `{"error":"invalid_client","error_description":"`+tokenMarker+`"}`, 100)

	cfg := configWith(t, func(ctx context.Context, cfg *config.Manager) {
		_, err := cfg.Put(ctx, store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
			"billing": {URL: e.fake.URL, OAuth: &config.MCPOAuth{Grant: config.GrantClientCredentials, Client: "app"}, Tools: []string{"*"}},
			"graph":   {URL: plain.URL + "/mcp", Credential: "graph", Tools: []string{"*"}},
		}}, "test", "")
		require.NoError(t, err)
	})
	r := doctor.Run(context.Background(), doctor.Deps{Boot: e.boot, Store: e.st, Config: cfg, Logins: mcplogin.New(d)})
	assert.Equal(t, doctor.Fail, status(r, "mcp billing"))
	assert.Equal(t, doctor.Fail, status(r, "mcp graph"))
	assert.Equal(t, "the Azure identity did not resolve: see the server log", detail(r, "mcp graph"))
	assert.Positive(t, e.fake.Requests().Token, "the token endpoint was asked")
	for _, c := range r.Checks {
		assert.NotContains(t, c.Detail, cloudMarker, c.Name)
		assert.NotContains(t, c.Detail, tokenMarker, c.Name)
		assert.NotContains(t, c.Detail, "client-secret-0123456789", c.Name)
	}
	assert.Contains(t, e.log.String(), cloudMarker, "the cloud's words are in the log")
}

// pooled is a store whose pool holds n connections, as Postgres's does.
type pooled struct {
	store.Store
	n int
}

func (p pooled) PoolSize() int { return p.n }

// A Postgres pool of fewer than 4 connections (Open refuses fewer than 3)
// is a warning: the config watcher holds one, a lead, a campaign update or
// a login update another, and one is left for everything else. The memory
// store, and doctor without a store, say nothing of a pool.
func TestDoctorWarnsForASmallDatabasePool(t *testing.T) {
	r := doctor.Run(context.Background(), doctor.Deps{Store: pooled{memory.New(), 3}})
	assert.Equal(t, doctor.Warn, status(r, "database pool"))
	assert.Equal(t, "the database pool holds 3 connections: with fewer than 4, the scheduler, self-improvement, the curator, campaign updates and login refreshes run one at a time, and while one runs, sessions share one connection with it; set database.max_conns to 4 or more",
		detail(r, "database pool"))
	for _, d := range []doctor.Deps{{Store: pooled{memory.New(), 4}}, {Store: memory.New()}, {}} {
		r = doctor.Run(context.Background(), d)
		assert.Equal(t, "(missing)", status(r, "database pool"))
	}
}

// The refusal of an engine's API host is clipped and cleaned like any
// other text doctor shows: a host of 2,000 characters, and one holding a
// right-to-left override.
func TestDoctorClipsTheEngineHostItRefuses(t *testing.T) {
	boot := devBoot(map[string]config.NamedCredential{"k": {Value: testKey, Hosts: []string{"api.anthropic.com"}}})
	for _, base := range []string{"https://" + strings.Repeat("a", 2000) + ".example", "https://evil\u202e.example"} {
		engine := config.EngineConfig{Credential: "k", Model: "claude-opus-5-5", BaseURL: base, Price: price}
		s, d := doctor.CheckEngine(context.Background(), boot, "claude-code", engine)
		assert.Equal(t, doctor.Fail, s, d)
		assert.LessOrEqual(t, len([]rune(d)), 203, "the detail is bounded")
		assert.False(t, strings.ContainsFunc(d, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }), d)
		assert.NotContains(t, d, testKey)
	}
}

// The engine probe's detail and log line take the key out of what they
// quote before they cut it: an API host that holds the key where the cut
// falls (an admin's base_url, allowed by the credential's hosts) leaves no
// part of it in either. The lookup is refused: nothing leaves the machine.
func TestDoctorScrubsTheEngineProbeBeforeItCuts(t *testing.T) {
	recordLookups(t)
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(old)
	boot := devBoot(map[string]config.NamedCredential{"k": {Value: testKey, Hosts: []string{"*.example"}}})
	// The key starts at the 194th character of the address the detail
	// quotes ("https://" and the host), and of the error the log line
	// quotes ("resolve " and the host): both are cut at 200.
	label := strings.Repeat("a", 63) + "."
	base := "https://" + label + label + strings.Repeat("a", 56) + "." + testKey + ".example"
	engine := config.EngineConfig{Credential: "k", Model: "claude-opus-5-5", BaseURL: base, Price: price}
	s, d := doctor.CheckEngine(context.Background(), boot, "claude-code", engine)
	assert.Equal(t, doctor.Fail, s, d)
	assert.Contains(t, d, "is unreachable")
	assert.NotContains(t, d, "sk-test", "no part of the key is in the detail")
	require.Contains(t, log.String(), "model list request failed")
	assert.NotContains(t, log.String(), "sk-test", "nor in the log")
}

// A detail built from the resolver's words is one line, holds no control
// or format character, and is bounded, whatever kojo.yaml or an
// authorization server put in those words: a cert_file with a newline, a
// right-to-left override and 400 characters; a server's host of 739
// characters, refused by doctor's check and by the dial the dashboard's
// list makes; a token endpoint's host of 400 characters that an
// authorization server named, which the resolver refuses as on another
// host than the issuer. No name is looked up: each is refused before
// anything is sent.
func TestDoctorCleansAndBoundsTheResolversWords(t *testing.T) {
	asked := recordLookups(t)
	ctx := context.Background()
	const bound = 512 + len("...")
	clean := func(d string) {
		t.Helper()
		assert.LessOrEqual(t, len([]rune(d)), bound, "the detail is bounded: %q", d)
		assert.False(t, strings.ContainsFunc(d, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }),
			"one line, no control or format character: %q", d)
	}
	long := strings.Repeat(strings.Repeat("a", 49)+".", 8) + "example"
	// 434 characters: the resolver takes the address (at most 512 bytes)
	// and names its host in words longer than a detail.
	longer := strings.Repeat(strings.Repeat("a", 60)+".", 7) + "example"

	certFile := "/nonexistent/x\u202e\n" + strings.Repeat("a", 400) + ".pem"
	creds, entry := certServer(t, certFile, "/nonexistent/x.key")
	e := newLoginEnv(t, mcplogintest.Options{}, creds, loginKey)
	s, d := e.check("docs", entry)
	assert.Equal(t, doctor.Fail, s)
	assert.True(t, strings.HasPrefix(d, "certificate /nonexistent/x"), d)
	clean(d)

	boot := devBoot(map[string]config.NamedCredential{"docs": {Value: testKey, Hosts: []string{"docs.example"}}})
	far := config.MCPServer{URL: "https://" + longer + "/mcp", Credential: "docs", Tools: []string{"*"}}
	s, d = doctor.CheckMCPServer(ctx, doctor.MCPProbe{Boot: boot}, "docs", far)
	assert.Equal(t, doctor.Fail, s)
	assert.True(t, strings.HasPrefix(d, "the credential docs may not be sent to aaaa"), d)
	clean(d)
	_, failed := doctor.ListMCPTools(ctx, doctor.MCPProbe{Boot: boot}, "docs", far)
	assert.True(t, strings.HasPrefix(failed, "the credential docs may not be sent to aaaa"), failed)
	clean(failed)

	const secret = "client-secret-0123456789"
	e = newLoginEnv(t, mcplogintest.Options{Clients: map[string]string{"abc": secret}}, nil, loginKey)
	host := hostPort(t, e.fake.URL)
	e.boot.Credentials = map[string]config.NamedCredential{"app": {Type: config.CredentialOAuthClient, ClientID: "abc",
		Value: secret, Hosts: []string{host}, TokenHosts: []string{host}}}
	e.r = e.resolver(t, e.boot)
	e.fake.SetMetadata(func(_, srv map[string]any) { srv["token_endpoint"] = "https://" + long + "/token" })
	s, d = e.check("billing", config.MCPServer{URL: e.fake.URL, Tools: []string{"*"},
		OAuth: &config.MCPOAuth{Grant: config.GrantClientCredentials, Client: "app"}})
	assert.Equal(t, doctor.Fail, s)
	assert.True(t, strings.HasPrefix(d, "the token endpoint is on aaaa"), d)
	assert.NotContains(t, d, secret)
	clean(d)
	assert.Zero(t, e.fake.Requests().Token, "nothing was sent to a token endpoint")

	assert.Empty(t, asked(), "no name was looked up")
}

// Doctor cleans and bounds, itself, the words it builds from what it does
// not choose: a command server's env name beside the refusal of its
// credential, and the account a stored login names (a row the connect did
// not clean, from an older release or written by hand).
func TestDoctorCleansWhatItBuildsFromALogin(t *testing.T) {
	asked := recordLookups(t)
	ctx := context.Background()
	clean := func(d string, bound int) {
		t.Helper()
		assert.LessOrEqual(t, len([]rune(d)), bound, "the detail is bounded: %q", d)
		assert.False(t, strings.ContainsFunc(d, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }),
			"one line, no control or format character: %q", d)
	}

	boot := devBoot(map[string]config.NamedCredential{"app": {Type: config.CredentialOAuthClient, ClientID: "abc",
		Value: "client-secret-0123456789", Hosts: []string{"docs.example"}}})
	cmd := config.MCPServer{Command: []string{"srv"}, Env: map[string]config.MCPEnv{
		"TOKEN\u202e\n" + strings.Repeat("A", 600): {Credential: "app", Hosts: []string{"docs.example"}},
	}}
	s, d := doctor.CheckMCPServer(ctx, doctor.MCPProbe{Boot: boot}, "docs", cmd)
	assert.Equal(t, doctor.Fail, s)
	assert.True(t, strings.HasPrefix(d, "env TOKEN  AAAA"), d)
	clean(d, 512+len("..."))

	e := newLoginEnv(t, mcplogintest.Options{}, nil, loginKey)
	e.connect(t, store.ScopeOrg, "tracker", e.tracker())
	_, err := e.st.UpdateMCPLogin(ctx, store.ScopeOrg, "tracker", func(l *store.MCPLogin) error {
		l.Account = "kojo\u202e\nbot" + strings.Repeat("b", 300)
		return nil
	})
	require.NoError(t, err)
	s, d = e.check("tracker", e.tracker())
	assert.Equal(t, doctor.OK, s, d)
	assert.True(t, strings.HasPrefix(d, "connected, 2 tools offered, login: oauth, signed in as kojo  bot"), d)
	clean(d, len("connected, 2 tools offered, login: oauth, signed in as ")+200+len("..."))

	assert.Empty(t, asked(), "no name was looked up")
}
