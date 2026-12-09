// Package mcplogintest is a fake OAuth authorization server and MCP server,
// for the tests of MCP logins and for test/dashdev.
//
// It answers as a strict server of each specification it stands in for:
// RFC 9728 (protected resource metadata and the WWW-Authenticate challenge),
// RFC 8414 (authorization server metadata, with the path inserted for an
// issuer that has one), RFC 7591 (dynamic client registration), client ID
// metadata documents, RFC 7636 (PKCE), RFC 8707 (the resource parameter,
// which the fake requires on the authorization request and on every token
// request, refresh included, since the MCP authorization specification has
// clients send it there), RFC 9207 (iss in the authorization response),
// RFC 7009 (revocation), the error answers of RFC 6749 §5.2, and refresh
// token rotation with reuse detection as OAuth 2.1 describes it.
//
// It listens on 127.0.0.1 only, reads no file and no environment variable,
// and contacts no other host: a client ID metadata document is fetched only
// through Options.DocumentClient.
package mcplogintest

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math/big"
	"mime"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// Account is the account a person signs in as on the fake's page, and what
// whoami answers for a token that came from an authorization code. A token
// from client_credentials belongs to its client: whoami answers the client
// ID.
const Account = "kojo-bot"

// Options shape the fake. The zero value is plain http, one listener for
// both servers, open dynamic registration, revocation, rotated refresh
// tokens, S256 and no client registered by hand.
type Options struct {
	// TLS serves https with a CA and a server certificate the fake makes at
	// start; TLSConfig trusts them. False is plain http on loopback, which
	// kōjō accepts in dev mode only (test/dashdev).
	TLS bool
	// SeparateIssuer puts the authorization server on a listener of its
	// own, whose issuer has a path (<origin>/oauth), so its metadata is at
	// RFC 8414's path-inserted address. Otherwise the MCP server is its own
	// authorization server, and its origin is the issuer.
	SeparateIssuer bool
	// NoResourceMetadata serves no protected resource metadata (404), and
	// the challenge does not name it.
	NoResourceMetadata bool
	// NoChallenge answers a request without a valid token with a bare
	// "WWW-Authenticate: Bearer" (error="invalid_token" added for a token it
	// refuses): no resource_metadata, no scope. The metadata is still served.
	NoChallenge bool
	// ClientDocuments makes the authorization server read client ID
	// metadata documents, and say so in its metadata: a client_id that is
	// an https address with a path is fetched through DocumentClient at each
	// authorization request.
	ClientDocuments bool
	// NoRegistration leaves out dynamic registration: no
	// registration_endpoint in the metadata, and the address answers 404.
	NoRegistration bool
	// NoRevocation leaves out the revocation endpoint in the same way.
	NoRevocation bool
	// SendsIss adds iss to every authorization response, a refusal
	// included, and says so in the metadata (RFC 9207).
	SendsIss bool
	// NoRefreshToken issues no refresh token.
	NoRefreshToken bool
	// KeepsRefreshToken does not rotate refresh tokens: a refresh answers
	// without refresh_token, and the one it used keeps working.
	KeepsRefreshToken bool
	// NoS256 makes plain the only PKCE method the server supports: a
	// request with S256 is refused.
	NoS256 bool
	// MCPWantsClientCert and IssuerWantsClientCert (TLS only) make that
	// listener ask for a client certificate (tls.RequestClientCert: asked
	// for, not required, not verified) and count the handshakes in which
	// one came (PeerCertificates). Without SeparateIssuer both servers are
	// one listener, which asks when either is set.
	MCPWantsClientCert, IssuerWantsClientCert bool
	// Scopes are the scopes the servers know. The protected resource
	// metadata lists them as scopes_supported without offline_access; the
	// authorization server's metadata lists them all. When Scopes or
	// ChallengeScope is set, a request for a scope neither names is refused
	// with invalid_scope; otherwise any scope is granted as asked. When
	// Scopes list offline_access, an authorization code exchange comes with
	// a refresh token only if offline_access was granted, as providers do;
	// otherwise the scope plays no part in it.
	Scopes []string
	// ChallengeScope is the scope parameter of the 401 challenge.
	ChallengeScope string
	// AccessTTL is how long an access token lives, rounded up to whole
	// seconds (expires_in is in seconds). Default one hour.
	AccessTTL time.Duration
	// IDToken, when set, are the claims of an unsigned ID token (alg none)
	// that an authorization code exchange answers with, beside iss, aud (the
	// client ID), iat and exp, which IDToken may replace. No sub is added.
	IDToken map[string]any
	// Clients are confidential clients registered by hand: client ID to
	// secret. They may name any redirect address, authenticate by Basic or
	// in the form, and use every grant: authorization_code, refresh_token
	// and client_credentials.
	//
	// A client that registered itself, by dynamic registration or a client
	// ID metadata document, is held to what it registered: its
	// token_endpoint_auth_method, and its grant_types (RFC 7591's default
	// is authorization_code alone, which gets no refresh token).
	Clients map[string]string
	// PublicClients are public clients (no secret) registered by hand. They
	// may name any redirect address and use authorization_code and
	// refresh_token.
	PublicClients []string
	// DocumentClient fetches client ID metadata documents. Without it the
	// fake fetches none, and such a client ID is unknown.
	DocumentClient *http.Client
}

// Counts are the requests the fake received, by endpoint. A request counts
// when it arrives, before a Delay, a Fail or a RedirectFrom answers it.
type Counts struct {
	// Discovery is every request for metadata: protected resource
	// metadata, authorization server metadata, and every other
	// /.well-known/ address (answered 404).
	Discovery int
	// Document is every client ID metadata document the fake fetched.
	Document int
	// Registration is every request to the registration endpoint.
	Registration int
	// Authorize is every request to the authorization endpoint: the
	// sign-in page and the form posted from it count one each, so Approve
	// makes two.
	Authorize int
	// Token is every request to the token endpoint; Refresh is those of
	// them whose grant_type is refresh_token.
	Token, Refresh int
	// Revocation is every request to the revocation endpoint.
	Revocation int
	// MCP is every request to the MCP endpoint, any method; Unauthorized is
	// those of them answered 401, by the fake or by a Fail.
	MCP, Unauthorized int
}

// Request is one request the fake received, as it came: secrets included.
type Request struct {
	// Endpoint is the endpoint the request's path names, whether or not the
	// fake serves it there, on either listener: resource_metadata for every
	// path that starts with /.well-known/oauth-protected-resource;
	// server_metadata for every other path that contains /.well-known/, an
	// OpenID configuration probe included. On the authorization server's
	// listener, authorize, registration, token or revocation for the
	// issuer's paths, also when NoRegistration or NoRevocation answers 404
	// there; on the MCP server's listener, mcp for /mcp. Any other path is
	// "". Fail, Delay and RedirectFrom pick requests by the same names.
	Endpoint string
	// Host is the request's Host header.
	Host string
	// Method and Path are the request's.
	Method, Path string
	// Header is the request's header.
	Header http.Header
	// Form is a form-encoded body's form (empty for any other body), Query
	// the address's query.
	Form, Query url.Values
	// Body is the body as it came, up to 4 MiB.
	Body string
	// ClientCert is whether the TLS connection presented a client
	// certificate.
	ClientCert bool
}

// The endpoints' names, as Request.Endpoint, Fail, Delay and RedirectFrom
// take them. metadata, for Fail, Delay and RedirectFrom only, is both kinds
// of metadata.
const (
	epResourceMetadata = "resource_metadata"
	epServerMetadata   = "server_metadata"
	epMetadata         = "metadata"
	epAuthorize        = "authorize"
	epRegistration     = "registration"
	epToken            = "token"
	epRevocation       = "revocation"
	epMCP              = "mcp"
)

var endpointNames = []string{epMetadata, epResourceMetadata, epServerMetadata, epAuthorize, epRegistration, epToken, epRevocation, epMCP}

const (
	// maxBody bounds a request's body; more is answered 413.
	maxBody = 4 << 20
	// codeTTL is how long an authorization code is valid (RFC 6749 §4.1.2
	// recommends at most ten minutes).
	codeTTL = 10 * time.Minute
	// mcpPath is the MCP endpoint's path.
	mcpPath = "/mcp"
	// resourceMetadataPath is RFC 9728's well-known address, at which the
	// path of the MCP endpoint is inserted.
	resourceMetadataPath = "/.well-known/oauth-protected-resource"
	// serverMetadataPath is RFC 8414's.
	serverMetadataPath = "/.well-known/oauth-authorization-server"
	// The headers through which the MCP endpoint hands a tool what it
	// checked; whatever a client sends in them is replaced.
	accountHeader = "Mcplogintest-Account"
	urlHeader     = "Mcplogintest-Url"
)

var (
	authMethods = []string{"none", "client_secret_basic", "client_secret_post"}
	grantTypes  = []string{"authorization_code", "refresh_token", "client_credentials"}
)

// Server is a running fake. Its methods are safe to call while requests are
// in flight.
type Server struct {
	// URL is the MCP endpoint.
	URL string
	// Issuer is the authorization server's issuer.
	Issuer string
	// AuthorizeHost is the authorization endpoint's host and port.
	AuthorizeHost string

	o            Options
	roots        *x509.CertPool
	mcpOrigin    string
	issuerPath   string
	issuerOrigin string
	mcpL         *listener
	issuerL      *listener
	listeners    []*listener
	mcp          http.Handler
	person       *http.Client
	done         chan struct{}
	closeOnce    sync.Once

	mu        sync.Mutex
	seen      []Request
	counts    Counts
	fails     map[string]*failure
	delays    map[string]time.Duration
	redirects map[string]string
	metaFn    func(resource, server map[string]any)
	clients   map[string]*client
	pending   map[string]*pendingSignIn
	codes     map[string]*authCode
	access    map[string]*accessToken
	refresh   map[string]*refreshToken
	issued    []string
	reused    bool
}

// listener is one address the fake serves on, the MCP server's, the
// authorization server's, or both.
type listener struct {
	mcp, issuer bool
	ln          net.Listener
	srv         *http.Server
	// peers counts the TLS handshakes in which a client certificate came;
	// guarded by Server.mu.
	peers int
}

type failure struct {
	status int
	header http.Header
	body   string
	times  int
}

type client struct {
	id     string
	secret string // empty for a public client
	name   string
	// redirects are the addresses the client registered; nil allows any.
	redirects []string
	// method is the token endpoint authentication method the client
	// registered (none, client_secret_basic or client_secret_post), the only
	// one it may use; "" (a client registered by hand) takes Basic and the
	// form alike.
	method string
	// grants are the grant types the client may use.
	grants []string
	// document is a client ID metadata document's client.
	document bool
}

func (c *client) public() bool { return c.secret == "" }

func (c *client) may(grant string) bool { return slices.Contains(c.grants, grant) }

func (c *client) allows(redirect string) bool {
	return c.redirects == nil || slices.Contains(c.redirects, redirect)
}

// grant is what one authorization (a code exchanged, or a client's
// credentials) gave: its access tokens and its refresh tokens die with it.
type grant struct {
	client, account string
	scope           []string
	dead            bool
}

type accessToken struct {
	grant            *grant
	expires          time.Time
	expired, revoked bool
}

func (a *accessToken) live(now time.Time) bool {
	return !a.expired && !a.revoked && !a.grant.dead && now.Before(a.expires)
}

type refreshToken struct {
	grant *grant
	// used is a refresh token rotated away: presented again, it kills its
	// grant.
	used, revoked bool
}

type authCode struct {
	client, redirect  string
	challenge, method string
	scope             []string
	expires           time.Time
	used              bool
	// grant is what the code gave once exchanged.
	grant *grant
}

// New starts a fake that t's cleanup closes. It fails t when the options do
// not hold together.
func New(t testing.TB, o Options) *Server {
	t.Helper()
	s, err := Start(o)
	if err != nil {
		t.Fatalf("mcplogintest: %v", err)
	}
	t.Cleanup(s.Close)
	return s
}

// Start starts a fake; Close stops it.
func Start(o Options) (*Server, error) {
	if err := check(o); err != nil {
		return nil, err
	}
	o.Scopes = slices.Clone(o.Scopes)
	o.Clients = maps.Clone(o.Clients)
	o.PublicClients = slices.Clone(o.PublicClients)
	o.IDToken = maps.Clone(o.IDToken)
	o.AccessTTL = accessTTL(o.AccessTTL)

	s := &Server{
		o:         o,
		done:      make(chan struct{}),
		fails:     map[string]*failure{},
		delays:    map[string]time.Duration{},
		redirects: map[string]string{},
		clients:   map[string]*client{},
		pending:   map[string]*pendingSignIn{},
		codes:     map[string]*authCode{},
		access:    map[string]*accessToken{},
		refresh:   map[string]*refreshToken{},
	}
	for _, id := range slices.Sorted(maps.Keys(o.Clients)) {
		s.clients[id] = &client{id: id, secret: o.Clients[id], grants: slices.Clone(grantTypes)}
		s.issued = append(s.issued, o.Clients[id])
	}
	for _, id := range o.PublicClients {
		s.clients[id] = &client{id: id, grants: []string{"authorization_code", "refresh_token"}}
	}

	var cert tls.Certificate
	if o.TLS {
		roots, c, err := newCertificates()
		if err != nil {
			return nil, err
		}
		s.roots, cert = roots, c
	}
	s.mcpL = &listener{mcp: true, issuer: !o.SeparateIssuer}
	s.issuerL = s.mcpL
	s.listeners = []*listener{s.mcpL}
	if o.SeparateIssuer {
		s.issuerL = &listener{issuer: true}
		s.listeners = append(s.listeners, s.issuerL)
		s.issuerPath = "/oauth"
	}
	for _, l := range s.listeners {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			s.Close()
			return nil, fmt.Errorf("mcplogintest: listen: %w", err)
		}
		l.ln = ln
	}
	scheme := "http"
	if o.TLS {
		scheme = "https"
	}
	s.mcpOrigin = scheme + "://" + s.mcpL.ln.Addr().String()
	s.issuerOrigin = scheme + "://" + s.issuerL.ln.Addr().String()
	s.URL = s.mcpOrigin + mcpPath
	s.Issuer = s.issuerOrigin + s.issuerPath
	s.AuthorizeHost = s.issuerL.ln.Addr().String()
	s.mcp = s.newMCP()
	s.person = &http.Client{
		Transport:     &http.Transport{TLSClientConfig: s.TLSConfig()},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       30 * time.Second,
	}

	for _, l := range s.listeners {
		wants := o.MCPWantsClientCert && l.mcp || o.IssuerWantsClientCert && l.issuer
		ln := l.ln
		if o.TLS {
			ln = tls.NewListener(ln, s.serverTLS(cert, l, wants))
		}
		l.srv = &http.Server{
			Handler:           s.handler(l),
			ReadHeaderTimeout: 10 * time.Second,
			// A refused handshake or a client that goes away is part of a
			// test, not something to print.
			ErrorLog: log.New(io.Discard, "", 0),
		}
		go func() { _ = l.srv.Serve(ln) }()
	}
	return s, nil
}

// check refuses options that do not hold together.
func check(o Options) error {
	if (o.MCPWantsClientCert || o.IssuerWantsClientCert) && !o.TLS {
		return errors.New("mcplogintest: a client certificate needs TLS")
	}
	if o.NoRefreshToken && o.KeepsRefreshToken {
		return errors.New("mcplogintest: NoRefreshToken and KeepsRefreshToken contradict each other")
	}
	for id, secret := range o.Clients {
		if id == "" || secret == "" {
			return fmt.Errorf("mcplogintest: client %q needs an ID and a secret", id)
		}
		if slices.Contains(o.PublicClients, id) {
			return fmt.Errorf("mcplogintest: client %q is both confidential and public", id)
		}
	}
	if slices.Contains(o.PublicClients, "") {
		return errors.New("mcplogintest: a public client needs an ID")
	}
	if _, err := json.Marshal(o.IDToken); err != nil {
		return fmt.Errorf("mcplogintest: IDToken: %w", err)
	}
	return nil
}

// newCertificates makes a CA and a certificate for 127.0.0.1, ::1 and
// localhost that it signed.
func newCertificates() (*x509.CertPool, tls.Certificate, error) {
	now := time.Now()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, tls.Certificate{}, err
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "mcplogintest CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(7 * 24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, tls.Certificate{}, err
	}
	ca, err := x509.ParseCertificate(caDER)
	if err != nil {
		return nil, tls.Certificate{}, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, tls.Certificate{}, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(7 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		return nil, tls.Certificate{}, err
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	return roots, tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}

// serverTLS is l's TLS configuration. Session tickets are off, so every
// connection is a full handshake and PeerCertificates counts what each
// presented.
func (s *Server) serverTLS(cert tls.Certificate, l *listener, wantsCert bool) *tls.Config {
	cfg := &tls.Config{
		Certificates:           []tls.Certificate{cert},
		MinVersion:             tls.VersionTLS12,
		SessionTicketsDisabled: true,
	}
	if wantsCert {
		cfg.ClientAuth = tls.RequestClientCert
		cfg.VerifyConnection = func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) > 0 {
				s.mu.Lock()
				l.peers++
				s.mu.Unlock()
			}
			return nil
		}
	}
	return cfg
}

// TLSConfig is a client configuration that trusts the fake's CA, a new one
// at each call. It is nil when the fake is plain http.
func (s *Server) TLSConfig() *tls.Config {
	if s.roots == nil {
		return nil
	}
	return &tls.Config{RootCAs: s.roots, MinVersion: tls.VersionTLS12}
}

// Close stops the fake at once: open connections are closed and delayed
// answers are dropped. Calling it again does nothing.
func (s *Server) Close() {
	s.closeOnce.Do(func() {
		close(s.done)
		for _, l := range s.listeners {
			switch {
			case l.srv != nil:
				_ = l.srv.Close()
			case l.ln != nil:
				_ = l.ln.Close()
			}
		}
		if s.person != nil {
			s.person.CloseIdleConnections()
		}
	})
}

// Requests counts what the fake received.
func (s *Server) Requests() Counts {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.counts
}

// Seen is every request the fake received, in order, as copies.
func (s *Server) Seen() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Request, len(s.seen))
	for i, r := range s.seen {
		r.Header = r.Header.Clone()
		r.Form = cloneValues(r.Form)
		r.Query = cloneValues(r.Query)
		out[i] = r
	}
	return out
}

func cloneValues(v url.Values) url.Values {
	return url.Values(http.Header(v).Clone())
}

// Tokens is every secret the fake ever issued or was given: access tokens,
// refresh tokens, authorization codes, ID tokens, the client secrets of
// dynamic registrations and those of Options.Clients.
func (s *Server) Tokens() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.issued)
}

// ExpireAll makes every access token issued so far refused from now on, as
// if it had expired. Refresh tokens keep working, and tokens issued later
// are not affected.
func (s *Server) ExpireAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.access {
		a.expired = true
	}
}

// SetAccessTTL sets how long the access tokens issued from now on live, as
// Options.AccessTTL does: rounded up to whole seconds, an hour for 0 or
// less. Tokens issued before keep the lifetime they were issued with.
func (s *Server) SetAccessTTL(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.o.AccessTTL = accessTTL(d)
}

// accessTTL is Options.AccessTTL as the fake uses it.
func accessTTL(d time.Duration) time.Duration {
	if d <= 0 {
		d = time.Hour
	}
	return (d + time.Second - 1).Truncate(time.Second)
}

// Revoked is whether a refresh token was used twice, which killed its grant:
// the access and refresh tokens that grant gave are all refused.
func (s *Server) Revoked() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reused
}

// PeerCertificates counts the TLS handshakes in which a client certificate
// came, on the MCP server's listener and on the authorization server's.
// Without SeparateIssuer they are one listener, and both numbers are its.
func (s *Server) PeerCertificates() (mcp, issuer int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mcpL.peers, s.issuerL.peers
}

// Fail answers the next times requests to endpoint with status, header and
// body, in place of what the endpoint would answer; the request still
// counts and is seen. A body that starts with { goes as application/json
// unless header names a Content-Type; status 200 with a body of one's own
// gives any answer. times 0 or less takes a failure away.
//
// endpoint is one of metadata (both kinds), resource_metadata,
// server_metadata, authorize, registration, token, revocation or mcp; any
// other name panics. A failure for a metadata kind is used before one for
// metadata, and a failure before a RedirectFrom.
func (s *Server) Fail(endpoint string, status int, header http.Header, body string, times int) {
	mustEndpoint(endpoint)
	s.mu.Lock()
	defer s.mu.Unlock()
	if times <= 0 {
		delete(s.fails, endpoint)
		return
	}
	if status < 100 || status > 999 {
		panic(fmt.Sprintf("mcplogintest: Fail with status %d", status))
	}
	s.fails[endpoint] = &failure{status: status, header: header.Clone(), body: body, times: times}
}

// Delay makes every answer of endpoint (named as for Fail) wait d, until it
// is set to 0. A client that gives up, or Close, ends the wait with no
// answer: the connection is aborted and nothing is written to it.
func (s *Server) Delay(endpoint string, d time.Duration) {
	mustEndpoint(endpoint)
	s.mu.Lock()
	defer s.mu.Unlock()
	if d <= 0 {
		delete(s.delays, endpoint)
		return
	}
	s.delays[endpoint] = d
}

// RedirectFrom answers every request to endpoint (named as for Fail) with a
// 307 to to, which keeps the method and the body, until to is "".
func (s *Server) RedirectFrom(endpoint, to string) {
	mustEndpoint(endpoint)
	s.mu.Lock()
	defer s.mu.Unlock()
	if to == "" {
		delete(s.redirects, endpoint)
		return
	}
	s.redirects[endpoint] = to
}

// SetMetadata changes the metadata documents before each is served: fn gets
// the protected resource metadata and the authorization server metadata as
// the fake would serve them, made anew for each request, and may change
// either; the one asked for is served. nil serves them unchanged again. fn
// changes what is served, not what the fake checks.
func (s *Server) SetMetadata(fn func(resource, server map[string]any)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.metaFn = fn
}

func mustEndpoint(name string) {
	if !slices.Contains(endpointNames, name) {
		panic(fmt.Sprintf("mcplogintest: %q is not an endpoint (one of %s)", name, strings.Join(endpointNames, ", ")))
	}
}

// names are the keys under which a failure, a delay or a redirect for ep is
// kept, the most precise first.
func names(ep string) []string {
	if ep == epResourceMetadata || ep == epServerMetadata {
		return []string{ep, epMetadata}
	}
	return []string{ep}
}

// handler serves l: it records each request, applies the test's delay,
// failure or redirect, and hands the request to its endpoint.
func (s *Server) handler(l *listener) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ep := s.endpoint(l, r.URL.Path)
		body, _ := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
		tooLarge := len(body) > maxBody
		if tooLarge {
			body = body[:maxBody]
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		var form url.Values
		if r.Method == http.MethodPost && mediaType(r) == "application/x-www-form-urlencoded" {
			form, _ = url.ParseQuery(string(body))
		}
		s.record(ep, r, body, form)
		if tooLarge {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		if !s.wait(r.Context(), ep) {
			// No answer: a handler that returned here would make net/http
			// send an empty 200, which a client that is closing its TLS
			// connection can still read before the socket closes.
			panic(http.ErrAbortHandler)
		}
		if s.injected(w, ep) {
			return
		}
		switch ep {
		case epResourceMetadata:
			s.serveResourceMetadata(w, r, l)
		case epServerMetadata:
			s.serveServerMetadata(w, r, l)
		case epAuthorize:
			s.serveAuthorize(w, r, form)
		case epRegistration:
			s.serveRegistration(w, r, body)
		case epToken:
			s.serveToken(w, r, form)
		case epRevocation:
			s.serveRevocation(w, r, form)
		case epMCP:
			s.serveMCP(w, r)
		default:
			http.NotFound(w, r)
		}
	})
}

// endpoint names what path is on l. Every /.well-known/ address is
// metadata, so that a client's search for metadata counts as discovery
// wherever it looks.
func (s *Server) endpoint(l *listener, path string) string {
	switch {
	case strings.HasPrefix(path, resourceMetadataPath):
		return epResourceMetadata
	case strings.Contains(path, "/.well-known/"):
		return epServerMetadata
	case l.mcp && path == mcpPath:
		return epMCP
	case !l.issuer:
		return ""
	case path == s.issuerPath+"/authorize":
		return epAuthorize
	case path == s.issuerPath+"/register":
		return epRegistration
	case path == s.issuerPath+"/token":
		return epToken
	case path == s.issuerPath+"/revoke":
		return epRevocation
	}
	return ""
}

func mediaType(r *http.Request) string {
	t, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return t
}

func (s *Server) record(ep string, r *http.Request, body []byte, form url.Values) {
	if form == nil {
		form = url.Values{}
	}
	req := Request{
		Endpoint:   ep,
		Host:       r.Host,
		Method:     r.Method,
		Path:       r.URL.Path,
		Header:     r.Header.Clone(),
		Form:       cloneValues(form),
		Query:      r.URL.Query(),
		Body:       string(body),
		ClientCert: r.TLS != nil && len(r.TLS.PeerCertificates) > 0,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen = append(s.seen, req)
	switch ep {
	case epResourceMetadata, epServerMetadata:
		s.counts.Discovery++
	case epAuthorize:
		s.counts.Authorize++
	case epRegistration:
		s.counts.Registration++
	case epToken:
		s.counts.Token++
		if form.Get("grant_type") == "refresh_token" {
			s.counts.Refresh++
		}
	case epRevocation:
		s.counts.Revocation++
	case epMCP:
		s.counts.MCP++
	}
}

// wait applies a Delay. It is false when the wait ended with no answer to
// give: the client went away or the fake is closing. The caller then aborts
// the connection (http.ErrAbortHandler) instead of writing or returning,
// since a return would send an empty 200.
func (s *Server) wait(ctx context.Context, ep string) bool {
	var d time.Duration
	s.mu.Lock()
	for _, n := range names(ep) {
		if d = s.delays[n]; d > 0 {
			break
		}
	}
	s.mu.Unlock()
	if d <= 0 {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
	case <-s.done:
	}
	return false
}

// injected answers with a Fail or a RedirectFrom set for ep, and says
// whether it did.
func (s *Server) injected(w http.ResponseWriter, ep string) bool {
	var f *failure
	var to string
	s.mu.Lock()
	for _, n := range names(ep) {
		if f = s.fails[n]; f != nil {
			if f.times--; f.times <= 0 {
				delete(s.fails, n)
			}
			break
		}
	}
	if f == nil {
		for _, n := range names(ep) {
			if to = s.redirects[n]; to != "" {
				break
			}
		}
	}
	if f != nil && ep == epMCP && f.status == http.StatusUnauthorized {
		s.counts.Unauthorized++
	}
	s.mu.Unlock()
	switch {
	case f != nil:
		h := w.Header()
		for k, vs := range f.header {
			for _, v := range vs {
				h.Add(k, v)
			}
		}
		if h.Get("Content-Type") == "" && strings.HasPrefix(strings.TrimSpace(f.body), "{") {
			h.Set("Content-Type", "application/json")
		}
		w.WriteHeader(f.status)
		_, _ = io.WriteString(w, f.body)
		return true
	case to != "":
		w.Header().Set("Location", to)
		w.WriteHeader(http.StatusTemporaryRedirect)
		return true
	}
	return false
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "the answer does not encode as JSON", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(append(b, '\n'))
}

func methodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
}

// oauthError is an error answer of RFC 6749 §5.2 (and of the registration,
// RFC 7591 §3.2.2), or the reason of an error page at the authorization
// endpoint.
type oauthError struct {
	status     int
	code, desc string
	// basic is a client that authenticated with Basic: the 401 names the
	// scheme (RFC 6749 §5.2).
	basic bool
}

func (e *oauthError) write(w http.ResponseWriter) {
	if e.basic {
		w.Header().Set("WWW-Authenticate", `Basic realm="mcplogintest"`)
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, e.status, map[string]string{"error": e.code, "error_description": e.desc})
}

// repeated is the first parameter, by name, that v holds more than once:
// RFC 6749 §3.1 says a request's parameters must not be.
func repeated(v url.Values) string {
	for _, name := range slices.Sorted(maps.Keys(v)) {
		if len(v[name]) > 1 {
			return name
		}
	}
	return ""
}

func invalidRequest(desc string) *oauthError {
	return &oauthError{status: http.StatusBadRequest, code: "invalid_request", desc: desc}
}

func invalidGrant(desc string) *oauthError {
	return &oauthError{status: http.StatusBadRequest, code: "invalid_grant", desc: desc}
}

func invalidClient(basic bool, desc string) *oauthError {
	return &oauthError{status: http.StatusUnauthorized, code: "invalid_client", desc: desc, basic: basic}
}

// metadata makes both metadata documents, resource being the resource the
// protected resource metadata is for, and lets SetMetadata's function
// change them.
func (s *Server) metadata(resource string) (res, srv map[string]any) {
	res = map[string]any{
		"resource":                 resource,
		"authorization_servers":    []string{s.Issuer},
		"bearer_methods_supported": []string{"header"},
		"resource_name":            "mcplogintest",
	}
	var scopes []string
	for _, sc := range s.o.Scopes {
		if sc != "offline_access" {
			scopes = append(scopes, sc)
		}
	}
	if len(scopes) > 0 {
		res["scopes_supported"] = scopes
	}
	grants := slices.Clone(grantTypes)
	if s.o.NoRefreshToken {
		grants = slices.DeleteFunc(grants, func(g string) bool { return g == "refresh_token" })
	}
	srv = map[string]any{
		"issuer":                                s.Issuer,
		"authorization_endpoint":                s.Issuer + "/authorize",
		"token_endpoint":                        s.Issuer + "/token",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 grants,
		"token_endpoint_auth_methods_supported": slices.Clone(authMethods),
		"code_challenge_methods_supported":      []string{s.pkceMethod()},
	}
	if !s.o.NoRegistration {
		srv["registration_endpoint"] = s.Issuer + "/register"
	}
	if !s.o.NoRevocation {
		srv["revocation_endpoint"] = s.Issuer + "/revoke"
		srv["revocation_endpoint_auth_methods_supported"] = slices.Clone(authMethods)
	}
	if len(s.o.Scopes) > 0 {
		srv["scopes_supported"] = slices.Clone(s.o.Scopes)
	}
	if s.o.ClientDocuments {
		srv["client_id_metadata_document_supported"] = true
	}
	if s.o.SendsIss {
		srv["authorization_response_iss_parameter_supported"] = true
	}
	s.mu.Lock()
	fn := s.metaFn
	s.mu.Unlock()
	if fn != nil {
		fn(res, srv)
	}
	return res, srv
}

func (s *Server) pkceMethod() string {
	if s.o.NoS256 {
		return "plain"
	}
	return "S256"
}

// serveResourceMetadata serves RFC 9728's document at the MCP endpoint's
// path (for the endpoint) and at the root (for the origin, as §3.3 has it).
func (s *Server) serveResourceMetadata(w http.ResponseWriter, r *http.Request, l *listener) {
	var resource string
	switch {
	case !l.mcp || s.o.NoResourceMetadata:
	case r.URL.Path == resourceMetadataPath+mcpPath:
		resource = s.URL
	case r.URL.Path == resourceMetadataPath:
		resource = s.mcpOrigin
	}
	if resource == "" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w, "GET, HEAD")
		return
	}
	res, _ := s.metadata(resource)
	writeJSON(w, http.StatusOK, res)
}

// serveServerMetadata serves RFC 8414's document at the issuer's address,
// and nothing at any other well-known address (OpenID's included).
func (s *Server) serveServerMetadata(w http.ResponseWriter, r *http.Request, l *listener) {
	if !l.issuer || r.URL.Path != serverMetadataPath+s.issuerPath {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w, "GET, HEAD")
		return
	}
	_, srv := s.metadata(s.URL)
	writeJSON(w, http.StatusOK, srv)
}

// serveMCP lets a request with a live access token through to the MCP
// server, and challenges any other.
func (s *Server) serveMCP(w http.ResponseWriter, r *http.Request) {
	token := bearer(r)
	account, ok := s.accountOf(token)
	if !ok {
		s.challenge(w, token != "")
		return
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	r.Header.Set(accountHeader, account)
	r.Header.Set(urlHeader, scheme+"://"+r.Host+r.URL.RequestURI())
	s.mcp.ServeHTTP(w, r)
}

func bearer(r *http.Request) string {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

func (s *Server) accountOf(token string) (string, bool) {
	if token == "" {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.access[token]
	if a == nil || !a.live(time.Now()) {
		return "", false
	}
	return a.grant.account, true
}

// challenge answers 401 with RFC 9728's challenge: where the protected
// resource metadata is, the scope, and error="invalid_token" for a token
// that was sent and refused (RFC 6750 §3.1 sends no error code when none
// was).
func (s *Server) challenge(w http.ResponseWriter, refused bool) {
	var params []string
	if !s.o.NoChallenge {
		if !s.o.NoResourceMetadata {
			params = append(params, "resource_metadata="+quoted(s.mcpOrigin+resourceMetadataPath+mcpPath))
		}
		if s.o.ChallengeScope != "" {
			params = append(params, "scope="+quoted(s.o.ChallengeScope))
		}
	}
	if refused {
		params = append(params, `error="invalid_token"`)
	}
	v := "Bearer"
	if len(params) > 0 {
		v += " " + strings.Join(params, ", ")
	}
	s.mu.Lock()
	s.counts.Unauthorized++
	s.mu.Unlock()
	w.Header().Set("WWW-Authenticate", v)
	http.Error(w, "unauthorized", http.StatusUnauthorized)
}

// quoted is v as an HTTP quoted-string.
func quoted(v string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(v) + `"`
}

// newMCP is the MCP server: whoami answers the token's account, echo the
// Authorization header and the address the request came to.
func (s *Server) newMCP() http.Handler {
	m := sdk.NewServer(&sdk.Implementation{Name: "mcplogintest", Version: "1"}, nil)
	sdk.AddTool(m, &sdk.Tool{Name: "whoami", Description: "The account the request's token belongs to."},
		func(_ context.Context, req *sdk.CallToolRequest, _ struct{}) (*sdk.CallToolResult, any, error) {
			return text(header(req, accountHeader)), nil, nil
		})
	sdk.AddTool(m, &sdk.Tool{Name: "echo", Description: "The request's Authorization header and address, as they came."},
		func(_ context.Context, req *sdk.CallToolRequest, _ struct{}) (*sdk.CallToolResult, any, error) {
			return text("authorization: " + header(req, "Authorization") + "\nurl: " + header(req, urlHeader)), nil, nil
		})
	return sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return m }, nil)
}

func header(req *sdk.CallToolRequest, name string) string {
	if req.Extra == nil {
		return ""
	}
	return req.Extra.Header.Get(name)
}

func text(s string) *sdk.CallToolResult {
	return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: s}}}
}

// newSecret issues a secret with a prefix that says what it is; Tokens
// lists it. The caller holds s.mu.
func (s *Server) newSecret(prefix string) string {
	v := prefix + rand.Text()
	s.issued = append(s.issued, v)
	return v
}

// authenticate finds the client of a token or revocation request: by Basic
// (client_secret_basic, the ID and secret form-encoded as RFC 6749 §2.3.1
// has them) or in the form (client_secret_post, or none: a public client's
// client_id alone). A client that registered a method must use that one; a
// client registered by hand may use either.
func (s *Server) authenticate(r *http.Request, form url.Values) (*client, *oauthError) {
	id, secret, basic := r.BasicAuth()
	used := "none"
	switch {
	case basic:
		used = "client_secret_basic"
	case form.Has("client_secret"):
		used = "client_secret_post"
	}
	if basic {
		var errID, errSecret error
		id, errID = url.QueryUnescape(id)
		secret, errSecret = url.QueryUnescape(secret)
		switch {
		case errID != nil || errSecret != nil:
			return nil, invalidClient(true, "the Basic credentials do not decode")
		case form.Has("client_secret"):
			return nil, invalidRequest("the client authenticated in two ways")
		case form.Get("client_id") != "" && form.Get("client_id") != id:
			return nil, invalidClient(true, "client_id is not the one in the Basic credentials")
		}
	} else {
		id, secret = form.Get("client_id"), form.Get("client_secret")
	}
	if id == "" {
		return nil, invalidClient(false, "no client")
	}
	s.mu.Lock()
	c := s.clients[id]
	s.mu.Unlock()
	switch {
	case c == nil:
		return nil, invalidClient(basic, "unknown client")
	case c.method != "" && used != c.method:
		return nil, invalidClient(basic, "the client registered token_endpoint_auth_method "+c.method+", not "+used)
	case c.public() && secret != "":
		return nil, invalidClient(basic, "a public client has no secret")
	case !c.public() && subtle.ConstantTimeCompare([]byte(secret), []byte(c.secret)) != 1:
		return nil, invalidClient(basic, "the client secret is wrong or missing")
	}
	return c, nil
}

// checkResource requires RFC 8707's resource, once, naming the MCP
// endpoint.
func (s *Server) checkResource(v url.Values) *oauthError {
	if r := v["resource"]; len(r) != 1 || r[0] != s.URL {
		return &oauthError{status: http.StatusBadRequest, code: "invalid_target", desc: "resource must be " + s.URL}
	}
	return nil
}

// checkScopes refuses a scope the servers do not know, when they name any.
func (s *Server) checkScopes(asked []string) *oauthError {
	known := append(slices.Clone(s.o.Scopes), strings.Fields(s.o.ChallengeScope)...)
	if len(known) == 0 {
		return nil
	}
	for _, sc := range asked {
		if !slices.Contains(known, sc) {
			return &oauthError{status: http.StatusBadRequest, code: "invalid_scope", desc: "unknown scope " + sc}
		}
	}
	return nil
}

func (s *Server) serveToken(w http.ResponseWriter, r *http.Request, form url.Values) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	if form == nil {
		invalidRequest("the body is not a form").write(w)
		return
	}
	if p := repeated(form); p != "" {
		invalidRequest("the parameter " + p + " is repeated").write(w)
		return
	}
	c, oerr := s.authenticate(r, form)
	if oerr != nil {
		oerr.write(w)
		return
	}
	if gt := form.Get("grant_type"); slices.Contains(grantTypes, gt) && !c.may(gt) {
		(&oauthError{status: http.StatusBadRequest, code: "unauthorized_client", desc: "this client may not use " + gt}).write(w)
		return
	}
	var answer map[string]any
	switch form.Get("grant_type") {
	case "authorization_code":
		answer, oerr = s.exchange(c, form)
	case "refresh_token":
		answer, oerr = s.refreshGrant(c, form)
	case "client_credentials":
		answer, oerr = s.clientCredentials(c, form)
	case "":
		oerr = invalidRequest("grant_type is missing")
	default:
		oerr = &oauthError{status: http.StatusBadRequest, code: "unsupported_grant_type", desc: "unsupported grant_type"}
	}
	if oerr != nil {
		oerr.write(w)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	writeJSON(w, http.StatusOK, answer)
}

// issue makes an access token of g, and a refresh token when withRefresh.
// The caller holds s.mu.
func (s *Server) issue(g *grant, scope []string, withRefresh bool) map[string]any {
	at := s.newSecret("at-")
	s.access[at] = &accessToken{grant: g, expires: time.Now().Add(s.o.AccessTTL)}
	answer := map[string]any{
		"access_token": at,
		"token_type":   "Bearer",
		"expires_in":   int(s.o.AccessTTL / time.Second),
	}
	if len(scope) > 0 {
		answer["scope"] = strings.Join(scope, " ")
	}
	if withRefresh {
		rt := s.newSecret("rt-")
		s.refresh[rt] = &refreshToken{grant: g}
		answer["refresh_token"] = rt
	}
	return answer
}

// exchange is the authorization code grant. A code is used up only by an
// exchange that succeeds; presented again after that, it revokes what it
// gave (RFC 6749 §4.1.2).
func (s *Server) exchange(c *client, form url.Values) (map[string]any, *oauthError) {
	value, verifier := form.Get("code"), form.Get("code_verifier")
	if value == "" {
		return nil, invalidRequest("code is missing")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ac := s.codes[value]
	switch {
	case ac == nil || ac.client != c.id:
		return nil, invalidGrant("unknown code")
	case ac.used:
		ac.grant.dead = true
		return nil, invalidGrant("the code was used before: what it gave is revoked")
	case !time.Now().Before(ac.expires):
		return nil, invalidGrant("the code expired")
	case form.Get("redirect_uri") != ac.redirect:
		return nil, invalidGrant("redirect_uri is not the one the code was issued for")
	case verifier == "":
		return nil, invalidRequest("code_verifier is missing")
	case !verified(verifier, ac.challenge, ac.method):
		return nil, invalidGrant("code_verifier does not match the code_challenge")
	}
	if oerr := s.checkResource(form); oerr != nil {
		return nil, oerr
	}
	g := &grant{client: c.id, account: Account, scope: ac.scope}
	ac.used, ac.grant = true, g
	answer := s.issue(g, g.scope, s.refreshable(c, g.scope))
	if s.o.IDToken != nil {
		answer["id_token"] = s.idToken(c.id)
	}
	return answer, nil
}

// refreshable is whether an authorization code exchange comes with a
// refresh token: not with NoRefreshToken, only for a client that may use
// the refresh_token grant, and, when Scopes list offline_access, only for a
// grant of offline_access, as providers do.
func (s *Server) refreshable(c *client, scope []string) bool {
	switch {
	case s.o.NoRefreshToken, !c.may("refresh_token"):
		return false
	case slices.Contains(s.o.Scopes, "offline_access"):
		return slices.Contains(scope, "offline_access")
	}
	return true
}

// verified checks a PKCE verifier against its challenge (RFC 7636 §4.6).
func verified(verifier, challenge, method string) bool {
	if !pkceValue(verifier) {
		return false
	}
	want := verifier
	if method == "S256" {
		sum := sha256.Sum256([]byte(verifier))
		want = base64.RawURLEncoding.EncodeToString(sum[:])
	}
	return subtle.ConstantTimeCompare([]byte(want), []byte(challenge)) == 1
}

// pkceValue is RFC 7636 §4.1's form of a verifier, which a challenge has
// too: 43 to 128 unreserved characters.
func pkceValue(v string) bool {
	return len(v) >= 43 && len(v) <= 128 && !strings.ContainsFunc(v, func(r rune) bool { return !unreserved(r) })
}

// unreserved is RFC 3986's unreserved character.
func unreserved(r rune) bool {
	return 'A' <= r && r <= 'Z' || 'a' <= r && r <= 'z' || '0' <= r && r <= '9' || strings.ContainsRune("-._~", r)
}

// idToken makes an unsigned ID token. The caller holds s.mu.
func (s *Server) idToken(clientID string) string {
	now := time.Now()
	claims := map[string]any{"iss": s.Issuer, "aud": clientID, "iat": now.Unix(), "exp": now.Add(s.o.AccessTTL).Unix()}
	maps.Copy(claims, s.o.IDToken)
	head, _ := json.Marshal(map[string]string{"alg": "none", "typ": "JWT"})
	body, _ := json.Marshal(claims) // check made sure IDToken encodes
	v := base64.RawURLEncoding.EncodeToString(head) + "." + base64.RawURLEncoding.EncodeToString(body) + "."
	s.issued = append(s.issued, v)
	return v
}

// refreshGrant is the refresh token grant, with rotation as OAuth 2.1
// describes it: the refresh token used is replaced by a new one, and
// presented again it kills the grant. With KeepsRefreshToken nothing
// rotates.
func (s *Server) refreshGrant(c *client, form url.Values) (map[string]any, *oauthError) {
	value := form.Get("refresh_token")
	if value == "" {
		return nil, invalidRequest("refresh_token is missing")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rt := s.refresh[value]
	switch {
	case rt == nil || rt.grant.client != c.id:
		return nil, invalidGrant("unknown refresh token")
	case rt.used:
		rt.grant.dead = true
		s.reused = true
		return nil, invalidGrant("the refresh token was used before: the grant is revoked")
	case rt.revoked || rt.grant.dead:
		return nil, invalidGrant("the refresh token is revoked")
	}
	if oerr := s.checkResource(form); oerr != nil {
		return nil, oerr
	}
	scope := rt.grant.scope
	if asked := strings.Fields(form.Get("scope")); len(asked) > 0 {
		for _, sc := range asked {
			if !slices.Contains(scope, sc) {
				return nil, &oauthError{status: http.StatusBadRequest, code: "invalid_scope", desc: "scope beyond the grant: " + sc}
			}
		}
		scope = asked
	}
	rotate := !s.o.KeepsRefreshToken
	rt.used = rotate
	return s.issue(rt.grant, scope, rotate), nil
}

// clientCredentials is the client credentials grant, for a confidential
// client allowed it (serveToken checked that). Its token belongs to the
// client and comes without a refresh token (RFC 6749 §4.4.3).
func (s *Server) clientCredentials(c *client, form url.Values) (map[string]any, *oauthError) {
	if oerr := s.checkResource(form); oerr != nil {
		return nil, oerr
	}
	scope := strings.Fields(form.Get("scope"))
	if oerr := s.checkScopes(scope); oerr != nil {
		return nil, oerr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.issue(&grant{client: c.id, account: c.id, scope: scope}, scope, false), nil
}

// serveRevocation is RFC 7009's endpoint. A token issued to another client
// is refused and left as it is (§2.1), with RFC 6749 §5.2's invalid_grant,
// the code for a grant issued to another client; an unknown token is
// answered 200 (§2.2). Revoking a refresh token revokes its grant's access
// tokens too.
func (s *Server) serveRevocation(w http.ResponseWriter, r *http.Request, form url.Values) {
	if s.o.NoRevocation {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	if form == nil {
		invalidRequest("the body is not a form").write(w)
		return
	}
	if p := repeated(form); p != "" {
		invalidRequest("the parameter " + p + " is repeated").write(w)
		return
	}
	c, oerr := s.authenticate(r, form)
	if oerr != nil {
		oerr.write(w)
		return
	}
	value := form.Get("token")
	if value == "" {
		invalidRequest("token is missing").write(w)
		return
	}
	s.mu.Lock()
	a, rt := s.access[value], s.refresh[value]
	if (a != nil && a.grant.client != c.id) || (rt != nil && rt.grant.client != c.id) {
		s.mu.Unlock()
		invalidGrant("the token was issued to another client").write(w)
		return
	}
	if a != nil {
		a.revoked = true
	}
	if rt != nil {
		rt.revoked = true
		rt.grant.dead = true
	}
	s.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

// serveRegistration is RFC 7591's open registration: no initial access
// token, and the defaults of §2 for what the request leaves out.
func (s *Server) serveRegistration(w http.ResponseWriter, r *http.Request, body []byte) {
	if s.o.NoRegistration {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	refuse := func(code, desc string) {
		(&oauthError{status: http.StatusBadRequest, code: code, desc: desc}).write(w)
	}
	var m struct {
		RedirectURIs            []string `json:"redirect_uris"`
		TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
		GrantTypes              []string `json:"grant_types"`
		ResponseTypes           []string `json:"response_types"`
		ClientName              string   `json:"client_name"`
		Scope                   string   `json:"scope"`
	}
	if mediaType(r) != "application/json" || json.Unmarshal(body, &m) != nil {
		refuse("invalid_client_metadata", "the body is not a JSON object")
		return
	}
	method := cmp.Or(m.TokenEndpointAuthMethod, "client_secret_basic")
	grants := m.GrantTypes
	if len(grants) == 0 {
		grants = []string{"authorization_code"}
	}
	types := m.ResponseTypes
	if len(types) == 0 {
		types = []string{"code"}
	}
	switch {
	case !slices.Contains(authMethods, method):
		refuse("invalid_client_metadata", "unsupported token_endpoint_auth_method")
		return
	case slices.ContainsFunc(grants, func(g string) bool { return !slices.Contains(grantTypes, g) }):
		refuse("invalid_client_metadata", "unsupported grant_types")
		return
	case slices.Contains(grants, "client_credentials") && method == "none":
		refuse("invalid_client_metadata", "a public client has no client credentials")
		return
	case slices.ContainsFunc(types, func(t string) bool { return t != "code" }):
		refuse("invalid_client_metadata", "unsupported response_types")
		return
	case slices.Contains(grants, "authorization_code") && len(m.RedirectURIs) == 0:
		refuse("invalid_redirect_uri", "redirect_uris is missing")
		return
	case slices.ContainsFunc(m.RedirectURIs, func(u string) bool { return !redirectAddress(u) }):
		refuse("invalid_redirect_uri", "a redirect address is not absolute or has a fragment")
		return
	}
	c := &client{
		id:        "client-" + rand.Text(),
		name:      m.ClientName,
		redirects: append([]string{}, m.RedirectURIs...),
		method:    method,
		grants:    slices.Clone(grants),
	}
	now := time.Now().Unix()
	answer := map[string]any{
		"client_id":                  c.id,
		"client_id_issued_at":        now,
		"redirect_uris":              c.redirects,
		"token_endpoint_auth_method": method,
		"grant_types":                grants,
		"response_types":             types,
	}
	s.mu.Lock()
	if method != "none" {
		c.secret = s.newSecret("cs-")
		answer["client_secret"] = c.secret
		answer["client_secret_expires_at"] = 0
	}
	s.clients[c.id] = c
	s.mu.Unlock()
	if m.ClientName != "" {
		answer["client_name"] = m.ClientName
	}
	if m.Scope != "" {
		answer["scope"] = m.Scope
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, answer)
}

// redirectAddress is an absolute address without a fragment (RFC 6749
// §3.1.2).
func redirectAddress(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme != "" && u.Host != "" && !strings.Contains(raw, "#")
}
