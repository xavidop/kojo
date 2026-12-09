package mcplogin

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/xavidop/kojo/internal/cloudid"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcpclient"
	"github.com/xavidop/kojo/internal/netguard"
	"github.com/xavidop/kojo/internal/sandbox"
)

// Login is how kōjō signs in to one url MCP server: what its requests get
// (Apply) and the values no text about the server may show (Secrets).
type Login struct {
	// Kind is none, header, basic, query, aws, google, azure, oauth or
	// client_credentials. A client certificate is no kind of its own: it
	// stands beside any of them.
	Kind string

	// auth authorizes each request (every kind that sends something but
	// header and basic).
	auth mcpclient.Auth
	// header and value are a header or basic credential's header.
	header, value string
	// cert is the client certificate, when the server's entry names one.
	cert func(*tls.CertificateRequestInfo) (*tls.Certificate, error)
	// secrets gives the login's secrets as they are when it is called: a
	// token fetched after the dial is among them.
	secrets func() []string
}

// notConnected is the note of a server whose login cannot be used.
const notConnected = "not connected: an admin connects it in Settings › MCP"

// newLogin is a login of kind whose requests auth authorizes and whose
// secrets secrets gives; Server adds the client certificate.
func newLogin(kind string, auth mcpclient.Auth, secrets func() []string) *Login {
	return &Login{Kind: kind, auth: auth, secrets: secrets}
}

// Apply puts the login on o: a header and its value, an Auth, a client
// certificate. The rest of o is kept.
func (l *Login) Apply(o mcpclient.Options) mcpclient.Options {
	if l == nil {
		return o
	}
	if l.header != "" {
		o.Header, o.Value = l.header, l.value
	}
	if l.auth != nil {
		o.Auth = l.auth
	}
	if l.cert != nil {
		o.ClientCert = l.cert
	}
	return o
}

// Secrets lists every value of the login that a text must not show, as of
// the call: a header's value, a password and the pair Basic sends, a query
// key raw and escaped, and the tokens and AWS session values a cloud
// identity handed out lately.
func (l *Login) Secrets() []string {
	if l == nil || l.secrets == nil {
		return nil
	}
	return slices.Clone(l.secrets())
}

// Message is what a caller shows of an error of a server's login: the Msg
// of the *Error err holds, whatever wraps it (an *mcpclient.AuthError, a
// dial's own words), or else err's own text. Msg is fixed words, names
// from kojo.yaml and settings/mcp, the host of an address that the
// server's challenge, its metadata or an authorization server's metadata
// named (never a user, password, path or query: shownHost, with the port
// unless it is the scheme's default, or in a refusal for token_hosts
// shownEgress, with the port unless it is 443 or 80), and an OAuth error
// code an answer gave (answerCode). It is not scrubbed. A nil error has no
// words: "".
func Message(err error) string {
	if err == nil {
		return ""
	}
	var e *Error
	if errors.As(err, &e) {
		return e.Msg
	}
	return err.Error()
}

// Server resolves the login of the url server called name in scope: the
// one place a session's dial and doctor's probe get it. Every name the
// entry gives as credential, client_cert or oauth client must be one of
// kojo.yaml's credentials, of a type that may be named there, whose hosts
// list the server's host: otherwise nothing is looked up or sent, and a
// stored login is not read. An oauth block's login is storedLogin's or
// clientCredentials'. A command server, and a url server that names no
// login, give Kind none.
//
// A cloud identity is looked up once per credential and its token kept
// until it is due. When it does not resolve, at the lookup here or at a
// request, the error says so in fixed words and the identity's own words
// go to the log.
func (r *Resolver) Server(ctx context.Context, scope, name string, srv config.MCPServer) (*Login, error) {
	if srv.URL == "" {
		return &Login{Kind: "none"}, nil
	}
	if err := asciiServer(name, srv.URL); err != nil {
		return nil, err
	}
	var cert func(*tls.CertificateRequestInfo) (*tls.Certificate, error)
	if srv.ClientCert != "" {
		var err error
		if cert, err = r.clientCert(name, srv); err != nil {
			return nil, err
		}
	}
	var (
		l   *Login
		err error
	)
	switch srv.LoginKind() {
	case "oauth":
		// A client that names a credential is checked as Check checks it
		// before the stored login is read, so a login obtained with a
		// client whose hosts no longer list the server's host is not
		// opened, and its token not sent, until kojo.yaml lists it again.
		if err = r.namedClient(name, srv); err == nil {
			l, err = r.storedLogin(ctx, scope, name, srv)
		}
	case "client_credentials":
		l, err = r.clientCredentials(ctx, name, srv)
	case "credential":
		l, err = r.credentialLogin(ctx, name, srv)
	default:
		l = &Login{Kind: "none"}
	}
	if err != nil {
		return nil, err
	}
	l.cert = cert
	return l, nil
}

// Secrets lists the secrets of the credentials called names that
// kojo.yaml's credentials hold (config.NamedCredential.Secrets), whatever
// their type: what a text about a server must not show even when its
// login was never resolved. A name not held gives nothing.
func (r *Resolver) Secrets(names ...string) []string {
	var out []string
	for _, n := range names {
		if nc, ok := r.lookup(n); ok {
			for _, s := range nc.Secrets() {
				if !slices.Contains(out, s) {
					out = append(out, s)
				}
			}
		}
	}
	return out
}

// unknown is the error for a name kojo.yaml's credentials do not hold.
func unknown(name string) error {
	return notFound("the credential %s is not one of kojo.yaml's credentials", name)
}

// serverHost is the host of the url server called name as an egress entry
// (sandbox.EgressHost): what a credential's hosts are matched against. A
// host outside ASCII is refused (asciiServer).
func serverHost(name, rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return "", refused("the url of the MCP server %s has no host", name)
	}
	if err := asciiServer(name, rawURL); err != nil {
		return "", err
	}
	return sandbox.EgressHost(u), nil
}

// asciiServer refuses the url of the server called name when its host, as
// url.Parse gives it (escapes decoded), holds a byte outside ASCII or a
// '%' (netguard.ASCIIHost): net/http dials what IDNA makes of such a host,
// which is not the name a credential's hosts and the address guard's lists
// are matched against. Nothing is looked up or sent for it, whatever login
// the entry names, and the host is shown escaped (netguard.Printable).
// Validation refuses such a url (config's asciiURLHost); this is for an
// object stored before the rule. A url that does not parse is left to the
// caller.
func asciiServer(name, rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil || netguard.ASCIIHost(u.Hostname()) {
		return nil
	}
	return refused("the url of the MCP server %s has the host %s, which holds a byte outside ASCII or a percent-escape: kōjō sends nothing there; %s",
		name, netguard.Printable(sandbox.EgressHost(u)), netguard.XNForm)
}

// Check refuses what Server refuses of the names the entry of the url
// server called name gives, in Server's words, before it reads a file, the
// store or the network, in the order doctor reports it: first a
// credential, client_cert or oauth client (in that order) that kojo.yaml's
// credentials do not hold (NotFound); then a url whose host Server sends
// nothing to, a credential of a type its field cannot take, or one whose
// hosts do not list the server's host (Refused). The credential is checked
// only for an entry that signs in with it (config.MCPServer.LoginKind). A
// command server gives nil.
func (r *Resolver) Check(name string, srv config.MCPServer) error {
	if srv.URL == "" {
		return nil
	}
	var cred, client string
	if srv.LoginKind() == "credential" {
		cred = srv.Credential
	}
	if srv.OAuth != nil {
		client = srv.OAuth.Client
	}
	for _, n := range []string{cred, srv.ClientCert, client} {
		if n != "" && !r.Has(n) {
			return unknown(n)
		}
	}
	if err := asciiServer(name, srv.URL); err != nil {
		return err
	}
	if cred != "" {
		host, err := serverHost(name, srv.URL)
		if err != nil {
			return err
		}
		if _, err := r.Credential(sandbox.UseURLServer, cred, host); err != nil {
			return err
		}
	}
	if srv.ClientCert != "" {
		if _, err := r.certCredential(name, srv); err != nil {
			return err
		}
	}
	return r.namedClient(name, srv)
}

// namedClient checks the oauth block's client, when it names a credential
// of kojo.yaml, as checkClient does with no discovery: Check, Server
// before it reads a stored login, and Begin before it sends anything, so
// all three refuse it in the same words. An oauth block with no client
// (client_id, or the client document or dynamic registration kōjō makes)
// names no credential: nil.
func (r *Resolver) namedClient(name string, srv config.MCPServer) error {
	if srv.OAuth == nil || srv.OAuth.Client == "" {
		return nil
	}
	_, err := r.checkClient(name, srv, srv.OAuth.Client)
	return err
}

// clientCert is the certificate of the credential the entry names as its
// client_cert, for the server's own host. One CertFiles is kept per
// credential, so its files are read again only when they change.
func (r *Resolver) clientCert(name string, srv config.MCPServer) (func(*tls.CertificateRequestInfo) (*tls.Certificate, error), error) {
	nc, err := r.certCredential(name, srv)
	if err != nil {
		return nil, err
	}
	return r.certFiles(srv.ClientCert, nc).Certificate, nil
}

// certCredential is the credential the entry of the url server called name
// names as its client_cert: one of kojo.yaml's credentials, of type
// client_cert, whose hosts list the server's host.
func (r *Resolver) certCredential(name string, srv config.MCPServer) (config.NamedCredential, error) {
	nc, ok := r.lookup(srv.ClientCert)
	switch {
	case !ok:
		return config.NamedCredential{}, unknown(srv.ClientCert)
	case nc.Kind() != config.CredentialClientCert:
		return config.NamedCredential{}, notCertificate(srv.ClientCert, nc)
	}
	host, err := serverHost(name, srv.URL)
	if err != nil {
		return config.NamedCredential{}, err
	}
	if !nc.AllowsHost(host) {
		return config.NamedCredential{}, refused("%s", nc.HostsError(srv.ClientCert, shownEgress(srv.URL)).Error())
	}
	return nc, nil
}

// notCertificate refuses the credential called cred, of another type, as
// a client_cert.
func notCertificate(cred string, nc config.NamedCredential) error {
	return refused("credential %s is of type %s: a server's client_cert names a credential of type client_cert", cred, nc.Kind())
}

// certFiles is the one CertFiles of the client_cert credential called cred.
func (r *Resolver) certFiles(cred string, nc config.NamedCredential) *mcpclient.CertFiles {
	r.mu.Lock()
	defer r.mu.Unlock()
	f := r.certs[cred]
	if f == nil {
		f = mcpclient.NewCertFiles(nc.CertFile, nc.KeyFile)
		r.certs[cred] = f
	}
	return f
}

// Certificate is the certificate of the client_cert credential called
// name, parsed once crypto/tls has checked that its key matches it: the
// certificate a dial presents (the credential's one CertFiles, read again
// when either file changes), whose dates doctor reports. A name kojo.yaml
// does not hold is NotFound, a credential of another type Refused. A
// certificate file that cannot be read or holds no certificate that
// parses is "certificate <cert_file> does not parse"; any other failure of
// the pair (a key that cannot be read, does not parse or is not the
// certificate's) is "certificate <cert_file> does not match its key". Both
// are Errors of no Kind whose cause, the files' names and crypto's fixed
// words and never what the files hold, is logged.
func (r *Resolver) Certificate(name string) (*x509.Certificate, error) {
	nc, ok := r.lookup(name)
	switch {
	case !ok:
		return nil, unknown(name)
	case nc.Kind() != config.CredentialClientCert:
		return nil, notCertificate(name, nc)
	}
	leaf, err := r.certFiles(name, nc).Leaf()
	if err == nil {
		return leaf, nil
	}
	what := "does not match its key"
	if !certificateParses(nc.CertFile) {
		what = "does not parse"
	}
	e := &Error{Msg: fmt.Sprintf("certificate %s %s", nc.CertFile, what), cause: err}
	r.d.Log.Warn("mcp login: "+e.Msg, "credential", name, "err", err)
	return nil, e
}

// certificateParses reports whether file can be read and its first PEM
// certificate parses.
func certificateParses(file string) bool {
	rest, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	for {
		var block *pem.Block
		if block, rest = pem.Decode(rest); block == nil {
			return false
		}
		if block.Type == "CERTIFICATE" {
			_, err := x509.ParseCertificate(block.Bytes)
			return err == nil
		}
	}
}

// credentialLogin is the login of the credential the entry names, for the
// server's host: a header, Basic auth, a key in the query or a cloud
// identity.
func (r *Resolver) credentialLogin(ctx context.Context, name string, srv config.MCPServer) (*Login, error) {
	host, err := serverHost(name, srv.URL)
	if err != nil {
		return nil, err
	}
	nc, err := r.Credential(sandbox.UseURLServer, srv.Credential, host)
	switch {
	case KindOf(err) == NotFound:
		return nil, unknown(srv.Credential)
	case err != nil:
		return nil, err
	}
	kept := nc.Secrets()
	static := func() []string { return kept }
	switch kind := nc.Kind(); kind {
	case config.CredentialHeader, config.CredentialBasic:
		return &Login{Kind: kind, header: nc.HeaderName(), value: nc.HeaderValue(), secrets: static}, nil
	case config.CredentialQuery:
		return newLogin(kind, mcpclient.QueryAuth(nc.Param, nc.Value), static), nil
	case config.CredentialAWS, config.CredentialGoogle, config.CredentialAzure:
		return r.cloudLogin(ctx, name, srv.Credential, nc)
	}
	// Credential refuses every other type for a url server.
	return nil, refused("credential %s is of type %s, which a url server's credential cannot be", srv.Credential, nc.Kind())
}

// identityNames name each cloud credential type's identity in the words a
// failure shows.
var identityNames = map[string]string{
	config.CredentialAWS:    "AWS",
	config.CredentialGoogle: "Google",
	config.CredentialAzure:  "Azure",
}

// cloudLogin is the login of a cloud credential for the server called
// name. A request whose identity does not resolve is not sent, and the
// transport's *mcpclient.AuthError holds this package's *Error with fixed
// words (Message gives them); the cause is logged.
func (r *Resolver) cloudLogin(ctx context.Context, name, cred string, nc config.NamedCredential) (*Login, error) {
	id, err := r.identity(ctx, cred, nc)
	if err != nil {
		return nil, r.identityFailed(name, cred, nc.Kind(), nil, err)
	}
	return newLogin(nc.Kind(), identityAuth{next: id.auth, fail: func(err error) error {
		return r.identityFailed(name, cred, nc.Kind(), id.seen.list, err)
	}}, id.seen.list), nil
}

// identityFailed logs why the cloud identity of cred, of type kind, did
// not resolve for the server called name, with secrets' values taken out
// of the cause, and returns the error a caller shows: fixed words, the
// cause kept for errors.Is and errors.As only. A context that was
// cancelled or ran out (a session that ended, a probe's timeout) is no
// failure of the identity: it is logged at Debug, not as a warning.
func (r *Resolver) identityFailed(name, cred, kind string, secrets func() []string, err error) error {
	text := err.Error()
	if secrets != nil {
		text = Redact(text, secrets())
	}
	identity := identityNames[kind]
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		r.d.Log.Debug("mcp login: the request ended before the cloud identity resolved", "server", name, "credential", cred, "identity", identity, "err", text)
	} else {
		r.d.Log.Warn("mcp login: the cloud identity did not resolve", "server", name, "credential", cred, "identity", identity, "err", text)
	}
	return &Error{Kind: Upstream, Msg: fmt.Sprintf("the %s identity did not resolve: see the server log", identity), cause: err}
}

// Redact replaces each of secrets in s, and its query-escaped form, by
// [redacted], longest first, so a secret that holds another is taken out
// whole. It is what a caller does with Login.Secrets and Resolver.Secrets
// to a text from or about a server.
func Redact(s string, secrets []string) string {
	var all []string
	for _, v := range secrets {
		if v == "" {
			continue
		}
		for _, f := range []string{v, url.QueryEscape(v)} {
			if !slices.Contains(all, f) {
				all = append(all, f)
			}
		}
	}
	slices.SortFunc(all, func(a, b string) int { return len(b) - len(a) })
	for _, v := range all {
		s = strings.ReplaceAll(s, v, "[redacted]")
	}
	return s
}

// identityAuth is a cloud identity's Auth whose failures fail turns into
// this package's error.
type identityAuth struct {
	next mcpclient.Auth
	fail func(error) error
}

func (a identityAuth) Authorize(r *http.Request) error {
	if err := a.next.Authorize(r); err != nil {
		return a.fail(err)
	}
	return nil
}

// cloudEntry is one cloud credential's identity, looked up once. turn is
// held by the one caller that reads or looks it up.
type cloudEntry struct {
	turn chan struct{}
	id   *identity
}

// identity is what a cloud credential's requests are authorized with, and
// the values it handed out lately.
type identity struct {
	auth mcpclient.Auth
	seen *seen
}

// identity is the identity of the cloud credential called cred, looked up
// at its first use. A lookup that fails is not kept: the next dial tries
// again.
func (r *Resolver) identity(ctx context.Context, cred string, nc config.NamedCredential) (*identity, error) {
	r.mu.Lock()
	e := r.clouds[cred]
	if e == nil {
		e = &cloudEntry{turn: make(chan struct{}, 1)}
		r.clouds[cred] = e
	}
	r.mu.Unlock()
	select {
	case e.turn <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-e.turn }()
	if e.id != nil {
		return e.id, nil
	}
	id, err := r.lookUp(ctx, nc)
	if err != nil {
		return nil, err
	}
	e.id = id
	return id, nil
}

var errNoSource = errors.New("no source of this identity is configured")

// lookUp finds the cloud identity nc stands for, through Deps.Cloud. AWS
// credentials are fetched at each request from the SDK's provider, which
// keeps them until they are due; a Google or Azure token is kept by
// mcpclient.Cached until a minute before it expires.
func (r *Resolver) lookUp(ctx context.Context, nc config.NamedCredential) (*identity, error) {
	c, s := r.d.Cloud, &seen{}
	var (
		tok cloudid.Token
		err error
	)
	switch nc.Kind() {
	case config.CredentialAWS:
		if c.AWS == nil {
			return nil, errNoSource
		}
		p, err := c.AWS(ctx, nc.Region, nc.RoleARN)
		if err != nil {
			return nil, err
		}
		return &identity{auth: mcpclient.AWSAuth(seenProvider{next: p, seen: s}, nc.Region, nc.Service, r.d.Now), seen: s}, nil
	case config.CredentialGoogle:
		switch {
		case nc.Audience != "" && c.GoogleID != nil:
			tok, err = c.GoogleID(ctx, nc.Audience)
		case nc.Audience == "" && c.Google != nil:
			tok, err = c.Google(ctx, nc.Scopes)
		default:
			return nil, errNoSource
		}
	case config.CredentialAzure:
		if c.Azure == nil {
			return nil, errNoSource
		}
		tok, err = c.Azure(ctx, nc.Scope)
	default:
		return nil, fmt.Errorf("type %s is not a cloud identity", nc.Kind())
	}
	if err != nil {
		return nil, err
	}
	src := mcpclient.Cached(func(ctx context.Context) (string, time.Time, error) {
		v, expiry, err := tok(ctx)
		if err == nil {
			s.add(v)
		}
		return v, expiry, err
	}, r.d.Now)
	return &identity{auth: mcpclient.BearerAuth(src), seen: s}, nil
}

// seenProvider is an AWS credentials provider that notes the secret key and
// session token it hands out.
type seenProvider struct {
	next aws.CredentialsProvider
	seen *seen
}

func (p seenProvider) Retrieve(ctx context.Context) (aws.Credentials, error) {
	c, err := p.next.Retrieve(ctx)
	if err == nil {
		p.seen.add(c.SecretAccessKey, c.SessionToken)
	}
	return c, err
}

// keepSeen is how many values a seen keeps: the newest two tokens or AWS
// key and session token pairs, so a request made with the one before the
// last is still covered.
const keepSeen = 4

// seen keeps the last values a cloud identity handed out, newest last.
type seen struct {
	mu   sync.Mutex
	vals []string
}

func (s *seen) add(vals ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range vals {
		if v == "" || slices.Contains(s.vals, v) {
			continue
		}
		s.vals = append(s.vals, v)
		if len(s.vals) > keepSeen {
			s.vals = slices.Clone(s.vals[len(s.vals)-keepSeen:])
		}
	}
}

func (s *seen) list() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.vals)
}
