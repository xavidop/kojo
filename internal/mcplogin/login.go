package mcplogin

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"net/url"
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
// dial's own words), or else err's own text. Msg is fixed words and names
// from configuration. A nil error has no words: "".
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
// entry gives as credential or client_cert must be one of kojo.yaml's
// credentials, of a type that may be named there, whose hosts list the
// server's host: otherwise nothing is looked up or sent. An oauth block's
// login is storedLogin's or clientCredentials'. A command server, and a
// url server that names no login, give Kind none.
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
		l, err = r.storedLogin(ctx, scope, name, srv)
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
// the entry names, and the host is shown escaped (printable). Validation
// refuses such a url (config's asciiURLHost); this is for an object stored
// before the rule. A url that does not parse is left to the caller.
func asciiServer(name, rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil || netguard.ASCIIHost(u.Hostname()) {
		return nil
	}
	return refused("the url of the MCP server %s has the host %s, which holds a byte outside ASCII or a percent-escape: kōjō sends nothing there; %s",
		name, printable(sandbox.EgressHost(u)), xnForm)
}

// xnForm ends every refusal of a host written outside ASCII.
const xnForm = "write an internationalized name in its xn-- form"

// clientCert is the certificate of the credential the entry names as its
// client_cert, for the server's own host. One CertFiles is kept per
// credential, so its files are read again only when they change.
func (r *Resolver) clientCert(name string, srv config.MCPServer) (func(*tls.CertificateRequestInfo) (*tls.Certificate, error), error) {
	nc, ok := r.lookup(srv.ClientCert)
	switch {
	case !ok:
		return nil, unknown(srv.ClientCert)
	case nc.Kind() != config.CredentialClientCert:
		return nil, refused("credential %s is of type %s: a server's client_cert names a credential of type client_cert", srv.ClientCert, nc.Kind())
	}
	host, err := serverHost(name, srv.URL)
	if err != nil {
		return nil, err
	}
	if !nc.AllowsHost(host) {
		return nil, refused("%s", nc.HostsError(srv.ClientCert, shownEgress(srv.URL)).Error())
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	f := r.certs[srv.ClientCert]
	if f == nil {
		f = mcpclient.NewCertFiles(nc.CertFile, nc.KeyFile)
		r.certs[srv.ClientCert] = f
	}
	return f.Certificate, nil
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
