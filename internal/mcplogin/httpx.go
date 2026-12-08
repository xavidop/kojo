package mcplogin

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcpclient"
	"github.com/xavidop/kojo/internal/netguard"
)

// Bounds of the requests of an OAuth flow.
const (
	// defaultFlowTimeout bounds each request when the resolver sets no
	// timeout of its own.
	defaultFlowTimeout = 15 * time.Second
	// maxAnswer bounds a token, registration or revocation answer.
	maxAnswer = 64 << 10
	// maxMetadata is what the SDK's readers read of a metadata document,
	// and what kōjō keeps of one to say what was wrong with it.
	maxMetadata = 1 << 20
	// maxEndpoint bounds an address kōjō takes from metadata or from the
	// entry.
	maxEndpoint = 512
	// maxRedirects bounds the redirects one request follows.
	maxRedirects = 10
)

// What a flow's client refuses. Their texts are fixed words: they reach no
// person, unanswered gives the words a person reads.
var (
	errCrossOrigin      = errors.New("mcplogin: a redirect to another origin")
	errTooManyRedirects = errors.New("mcplogin: more than 10 redirects")
	errAnswerTooLarge   = errors.New("mcplogin: an answer over 64 KiB")
)

// flowTimeout bounds each request of an OAuth flow.
func (r *Resolver) flowTimeout() time.Duration {
	if r.timeout > 0 {
		return r.timeout
	}
	return defaultFlowTimeout
}

// metaClient is the client of discovery: the probe and the metadata
// documents, which the SDK's readers bound (1 MiB).
func (r *Resolver) metaClient(srv config.MCPServer) *http.Client {
	return r.flowClient(srv, 0)
}

// tokenClient is the client of a registration, a token request and a
// revocation: an answer over 64 KiB fails with errAnswerTooLarge.
func (r *Resolver) tokenClient(srv config.MCPServer) *http.Client {
	return r.flowClient(srv, maxAnswer)
}

// flowClient is a client over the address guard (mcpclient.GuardedTransport,
// no proxy from the environment) that follows redirects on the first
// request's origin only, keeps no cookie, and gives up after the flow's
// timeout. limit, when above 0, bounds each answer's body. When srv names
// a client_cert, the certificate is presented on requests to srv's own
// origin (scheme, host and port) and on no other: one transport has it,
// one has not, and each request takes the one its origin calls for. A
// client_cert that does not resolve presents nothing; discover and
// clientFor refuse it before any request.
func (r *Resolver) flowClient(srv config.MCPServer, limit int64) *http.Client {
	o := mcpclient.Options{Dev: r.d.Dev, PrivateHosts: r.d.PrivateHosts, TLSConfig: r.d.TLSConfig}
	plain := mcpclient.GuardedTransport(o)
	// Each client has transports of its own: kept connections would stay
	// open after the client is dropped.
	plain.DisableKeepAlives = true
	var rt http.RoundTripper = plain
	if srv.ClientCert != "" {
		u, err := url.Parse(srv.URL)
		cert, cerr := r.clientCert("", srv)
		if err == nil && cerr == nil && u.Hostname() != "" {
			withCert := mcpclient.GuardedTransport(o)
			withCert.DisableKeepAlives = true
			cfg := &tls.Config{}
			if r.d.TLSConfig != nil {
				cfg = r.d.TLSConfig.Clone()
			}
			cfg.GetClientCertificate = cert
			withCert.TLSClientConfig = cfg
			rt = &byOrigin{origin: origin(u), cert: withCert, plain: plain}
		}
	}
	if limit > 0 {
		rt = &bounded{next: rt, limit: limit}
	}
	return &http.Client{Transport: rt, CheckRedirect: sameOriginRedirects, Timeout: r.flowTimeout()}
}

// byOrigin sends a request to origin through cert, and any other through
// plain.
type byOrigin struct {
	origin      string
	cert, plain http.RoundTripper
}

func (t *byOrigin) RoundTrip(req *http.Request) (*http.Response, error) {
	if origin(req.URL) == t.origin {
		return t.cert.RoundTrip(req)
	}
	return t.plain.RoundTrip(req)
}

// sameOriginRedirects follows a redirect on the first request's origin
// only, and at most maxRedirects times: a token, a client secret or a
// certificate never goes where a redirect sends it.
func sameOriginRedirects(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return errTooManyRedirects
	}
	if origin(req.URL) != origin(via[0].URL) {
		return errCrossOrigin
	}
	return nil
}

// origin is u's scheme, host and port, in lower case, the port given even
// when it is the scheme's default.
func origin(u *url.URL) string {
	return strings.ToLower(u.Scheme) + "://" + hostPort(u)
}

// hostPort is u's host and port: the host with its ASCII letters in lower
// case (lowerASCII) and without a trailing dot, the port the scheme's
// default when u names none.
func hostPort(u *url.URL) string {
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return net.JoinHostPort(strings.TrimSuffix(lowerASCII(u.Hostname()), "."), port)
}

// lowerASCII is s with its ASCII letters in lower case and every other byte
// as it is. A host is never lower-cased with strings.ToLower or compared
// with strings.EqualFold: Unicode's case rules take the Kelvin sign
// (U+212A) for k, U+0130 for i and the long s (U+017F) for s, so a host a
// server wrote would compare equal to, and be shown as, an ASCII host it
// did not name.
func lowerASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

// shownHost is u's host as a message names it: its ASCII letters in lower
// case (lowerASCII), every byte that is not printable ASCII percent-escaped
// (printable), and its port unless it is the scheme's default. url.Parse
// decodes the escapes of a host's bytes outside ASCII, so a host a server
// chose could otherwise put a line separator or a bidi override into the
// message, or (lower-cased by Unicode's rules) an ASCII host it did not
// name.
func shownHost(u *url.URL) string {
	h := printable(lowerASCII(u.Hostname()))
	switch p := u.Port(); {
	case p == "", p == "443" && u.Scheme == "https", p == "80" && u.Scheme == "http":
		if strings.Contains(h, ":") {
			return "[" + h + "]"
		}
		return h
	default:
		return net.JoinHostPort(h, p)
	}
}

// printable is s with each byte that is a control character, a space or
// outside ASCII written as %XX.
func printable(s string) string {
	if !strings.ContainsFunc(s, notPrintable) {
		return s
	}
	var b strings.Builder
	for i := range len(s) {
		if c := s[i]; c <= ' ' || c >= 0x7f {
			fmt.Fprintf(&b, "%%%02X", c)
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// shownEgress is the host of the address raw as an egress entry (as
// sandbox.EgressHost writes it: with its port unless that is 443 or 80),
// in the words of a message: written as shownHost writes a host.
// sandbox.EgressHost lower-cases with strings.ToLower, so what it gives is
// compared with a credential's hosts but never shown. "" when raw has no
// host.
func shownEgress(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	h := printable(lowerASCII(u.Hostname()))
	switch p := u.Port(); p {
	case "", "443", "80":
		return h
	default:
		return net.JoinHostPort(h, p)
	}
}

// hostOfAddress is shownHost of raw, or "" when raw has no host.
func hostOfAddress(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	return shownHost(u)
}

// bounded fails an answer whose body is over limit bytes.
type bounded struct {
	next  http.RoundTripper
	limit int64
}

func (t *bounded) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Body = &boundedBody{ReadCloser: resp.Body, left: t.limit}
	return resp, nil
}

// boundedBody reads at most left bytes and fails with errAnswerTooLarge
// when there are more.
type boundedBody struct {
	io.ReadCloser
	left int64
}

func (b *boundedBody) Read(p []byte) (int, error) {
	if b.left <= 0 {
		var one [1]byte
		if n, err := b.ReadCloser.Read(one[:]); n == 0 {
			return 0, err
		}
		return 0, errAnswerTooLarge
	}
	if int64(len(p)) > b.left {
		p = p[:b.left]
	}
	n, err := b.ReadCloser.Read(p)
	b.left -= int64(n)
	return n, err
}

// answer is what the last request through a noting client came back with,
// as kōjō's own transport saw it. An SDK reader's failure is told from it,
// never from the reader's error, whose text may quote the answer.
type answer struct {
	mu   sync.Mutex
	keep int
	// status is the last response's status, 0 when none came.
	status int
	// body is the start of the last response's body, as far as it was
	// read, up to keep bytes.
	body []byte
	// err is the last round trip's or body read's own failure.
	err error
	// late is whether the request's deadline (the client's timeout, or
	// the caller's) had passed when err came. The client's timeout ends a
	// request with context.DeadlineExceeded or, when its own timer wins,
	// with net/http's "request canceled", which no value tells apart.
	late bool
	// redirect is a redirect kōjō refused.
	redirect error
}

func (a *answer) start(resp *http.Response, err error, late bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.status, a.body, a.err, a.late, a.redirect = 0, nil, err, late, nil
	if resp != nil {
		a.status = resp.StatusCode
	}
}

func (a *answer) read(p []byte, err error, late bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if room := a.keep - len(a.body); room > 0 {
		a.body = append(a.body, p[:min(room, len(p))]...)
	}
	if err != nil && !errors.Is(err, io.EOF) {
		a.err, a.late = err, late
	}
}

// timedOut reports whether the last request failed after its deadline.
func (a *answer) timedOut() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.err != nil && a.late
}

// pastDeadline reports whether ctx has a deadline that has passed.
func pastDeadline(ctx context.Context) bool {
	dl, ok := ctx.Deadline()
	return ok && !time.Now().Before(dl)
}

func (a *answer) refused(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.redirect = err
}

func (a *answer) result() (status int, body []byte, err, redirect error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.status, a.body, a.err, a.redirect
}

// ok reports whether the last request was answered 200 and read without a
// failure.
func (a *answer) ok() bool {
	status, _, err, redirect := a.result()
	return status == http.StatusOK && err == nil && redirect == nil
}

// noting is c, recording into the answer it returns what its requests
// came back with: the status, up to keep bytes of the body, the
// transport's own failures and a redirect c's CheckRedirect refused. Each
// request (each hop of a redirect) starts the record again, so it is the
// last one's. c's nil Transport is http.DefaultTransport, as it is for c;
// a nil CheckRedirect stays nil, so net/http's own rule (at most 10
// redirects) applies, and a redirect it stops is not noted as refused (the
// answer is then that redirect's status).
func noting(c *http.Client, keep int) (*http.Client, *answer) {
	a := &answer{keep: keep}
	next, check := c.Transport, c.CheckRedirect
	if next == nil {
		next = http.DefaultTransport
	}
	nc := *c
	nc.Transport = roundTripper(func(req *http.Request) (*http.Response, error) {
		resp, err := next.RoundTrip(req)
		a.start(resp, err, err != nil && pastDeadline(req.Context()))
		if err != nil {
			return nil, err
		}
		resp.Body = &notedBody{ReadCloser: resp.Body, a: a, ctx: req.Context()}
		return resp, nil
	})
	if check != nil {
		nc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			err := check(req, via)
			if err != nil {
				a.refused(err)
			}
			return err
		}
	}
	return &nc, a
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// notedBody records what is read of a body into its answer.
type notedBody struct {
	io.ReadCloser
	a   *answer
	ctx context.Context
}

func (b *notedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.a.read(p[:n], err, err != nil && pastDeadline(b.ctx))
	return n, err
}

// unanswered is the kind and the words of a request that got no answer kōjō
// uses: fixed words, never err's text. dev is dev mode, in which the address
// guard refuses only link-local and metadata addresses.
func unanswered(err error, dev bool) (Kind, string) {
	var (
		netErr    net.Error
		verify    *tls.CertificateVerificationError
		authority x509.UnknownAuthorityError
		hostname  x509.HostnameError
		invalid   x509.CertificateInvalidError
	)
	switch {
	case errors.Is(err, errCrossOrigin):
		return Refused, "it redirected to another origin, which kōjō does not follow"
	case errors.Is(err, errTooManyRedirects):
		return Upstream, "it redirected more than 10 times"
	case errors.Is(err, errAnswerTooLarge):
		return Upstream, "its answer is over 64 KiB"
	case errors.Is(err, mcpclient.ErrBlockedAddress) && dev:
		return Refused, "its host resolves to a link-local or metadata address, which kōjō never reaches"
	case errors.Is(err, mcpclient.ErrBlockedAddress):
		return Refused, "its host resolves to an address that is not public: kōjō reaches a private address only for a host that mcp.private_hosts lists, and a link-local or metadata address never"
	case errors.Is(err, context.Canceled):
		return Upstream, "the request was cancelled"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded),
		errors.As(err, &netErr) && netErr.Timeout():
		return Upstream, "it did not answer in time"
	case errors.As(err, &verify), errors.As(err, &authority), errors.As(err, &hostname), errors.As(err, &invalid):
		return Upstream, "its TLS certificate is not one kōjō trusts"
	default:
		return Upstream, "it could not be reached"
	}
}

// answered is the words of an answer with an HTTP status kōjō does not use:
// the status, and the body's OAuth error code when it has one.
func answered(status int, body []byte) string {
	if code := answerCode(body); code != "" {
		return fmt.Sprintf("it answered HTTP %d (%s)", status, code)
	}
	return fmt.Sprintf("it answered HTTP %d", status)
}

// failed is the error of a request to host that what names ("reading the
// protected resource metadata"), told from what kōjō's own transport saw:
// a redirect it refused, a failure of its own, the HTTP status and the
// answer's error code. Whatever the SDK's error says, and whatever else the
// answer holds, goes nowhere. It is logged with the server's name; a
// request whose context ended is logged at Debug and keeps ctx's error as
// its cause.
func (r *Resolver) failed(ctx context.Context, name, what, host string, a *answer) error {
	status, body, err, redirect := a.result()
	if cerr := ctx.Err(); cerr != nil {
		_, words := unanswered(cerr, r.d.Dev)
		r.d.Log.Debug("mcp login: a request ended before it was answered", "server", name, "request", what, "host", host)
		return &Error{Kind: Upstream, Msg: fmt.Sprintf("%s at %s failed: %s", what, host, words), cause: cerr}
	}
	kind, words := Upstream, ""
	switch {
	case redirect != nil:
		kind, words = unanswered(redirect, r.d.Dev)
	case a.timedOut():
		_, words = unanswered(context.DeadlineExceeded, r.d.Dev)
	case err != nil:
		kind, words = unanswered(err, r.d.Dev)
	case status == 0:
		words = "it could not be reached"
	case status != http.StatusOK && status != http.StatusCreated:
		words = answered(status, body)
	default:
		words = "it answered with a document kōjō cannot read"
	}
	r.d.Log.Warn("mcp login: a request failed", "server", name, "request", what, "host", host, "status", status, "reason", words)
	return &Error{Kind: kind, Msg: fmt.Sprintf("%s at %s failed: %s", what, host, words)}
}

// codePattern is what an OAuth error code kōjō repeats looks like.
var codePattern = regexp.MustCompile(`^[a-z_]{1,40}$`)

// answerCode is the error member of a JSON object body when it is a string
// that looks like an OAuth error code (^[a-z_]{1,40}$), else "". It is all
// kōjō ever repeats of an answer's body: never its description.
func answerCode(body []byte) string {
	var doc map[string]json.RawMessage
	if json.Unmarshal(body, &doc) != nil {
		return ""
	}
	var code string
	if json.Unmarshal(doc["error"], &code) != nil || !codePattern.MatchString(code) {
		return ""
	}
	return code
}

// retrieveError is the HTTP status and the answerCode of the token
// endpoint's answer an *oauth2.RetrieveError in err holds, and 0 and ""
// for any other error. Its Error() and its body's other members, which
// quote the answer, go nowhere.
func retrieveError(err error) (status int, code string) {
	var re *oauth2.RetrieveError
	if !errors.As(err, &re) {
		return 0, ""
	}
	if re.Response != nil {
		status = re.Response.StatusCode
	}
	return status, answerCode(re.Body)
}

// checkEndpoint takes an address kōjō is to send a request to that it did
// not make itself (an issuer, an endpoint from metadata, the server's own
// url): https, or http to a loopback host in dev mode; at most 512 bytes of
// printable ASCII, and a host with no percent-escapes (url.Parse decodes
// them into bytes outside ASCII); no user, no fragment; and when it names
// an IP address, a loopback one only in dev mode or when mcp.private_hosts
// lists it, and no other that is not public (the SDK's readers refuse
// those too; a host name is checked by the address guard when it is
// dialled). A refusal is Refused, its words start with "the address"
// (about puts a name there), and they name the host (as shownHost writes
// it), never a user or a password.
func (r *Resolver) checkEndpoint(raw string) (*url.URL, error) {
	if len(raw) > maxEndpoint {
		return nil, refused("the address is %d bytes long, and kōjō takes one of at most %d", len(raw), maxEndpoint)
	}
	u, err := url.Parse(raw)
	if err != nil || strings.ContainsFunc(raw, notPrintable) || u.Opaque != "" ||
		(u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" {
		return nil, refused("the address is not an absolute http or https URL")
	}
	host := shownHost(u)
	switch {
	case strings.ContainsFunc(u.Hostname(), notPrintable), strings.Contains(u.Hostname(), "%"):
		return nil, refused("the address on %s has a host kōjō does not take: a host is printable ASCII, with no percent-escapes", host)
	case u.User != nil:
		return nil, refused("the address on %s has a user name or password", host)
	case strings.Contains(raw, "#"):
		return nil, refused("the address on %s has a fragment", host)
	case u.Scheme == "http" && (!r.d.Dev || !loopback(u.Hostname())):
		return nil, refused("the address on %s is plain http: kōjō signs in over https, or over http to a loopback host in dev mode", host)
	}
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil {
		ip = ip.Unmap()
		switch {
		case ip.IsLoopback():
			if !r.mayBePrivate(u.Hostname()) {
				return nil, refused("the address names the loopback address %s, which kōjō reaches only in dev mode or when mcp.private_hosts lists it", ip)
			}
		case !netguard.Public(net.IP(ip.AsSlice())):
			return nil, refused("the address names the address %s, which is not public: kōjō reaches a private address only through a host name that mcp.private_hosts lists", ip)
		}
	}
	return u, nil
}

// notPrintable is a character an address kōjō takes may not hold: a
// control character, a space, or anything outside ASCII.
func notPrintable(c rune) bool { return c <= ' ' || c >= 0x7f }

// loopback reports whether host is a loopback address or localhost (in any
// ASCII case).
func loopback(host string) bool {
	if lowerASCII(strings.TrimSuffix(host, ".")) == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback()
}

// mayBePrivate reports whether host may be a private address, as the
// address guard decides: in dev mode, or when mcp.private_hosts lists it.
func (r *Resolver) mayBePrivate(host string) bool {
	if r.d.Dev {
		return true
	}
	host = netguard.NormalizeHost(host)
	for _, p := range r.d.PrivateHosts {
		if netguard.MatchHost(netguard.NormalizeHost(p), host) {
			return true
		}
	}
	return false
}

// about is checkEndpoint's refusal err with what ("the token endpoint") in
// place of its "the address". Any other error is returned as it is.
func about(what string, err error) error {
	var e *Error
	if !errors.As(err, &e) {
		return err
	}
	msg := what + ": " + e.Msg
	if rest, ok := strings.CutPrefix(e.Msg, "the address"); ok {
		msg = what + rest
	}
	return &Error{Kind: e.Kind, Msg: msg, cause: e.cause}
}
