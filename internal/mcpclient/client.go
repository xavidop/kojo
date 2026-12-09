// Package mcpclient is kōjō's MCP client. It reaches remote servers over
// Streamable HTTP (DialURL), each connection through an address guard
// (guard.go) so a server name cannot be used to reach the host's own
// network, and servers that run in a sandbox over FIFOs (DialSandbox,
// pipe.go). Pipes also carry kōjō's own server to a coding-agent CLI in a
// sandbox (OpenRelayPipe).
package mcpclient

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/xavidop/kojo/internal/netguard"
)

const (
	defaultTimeout   = 60 * time.Second
	defaultMaxResult = 65536
	truncationMarker = "\n[result truncated]"
	// maxBody bounds one HTTP answer of a url server, as maxLine bounds one
	// line of a command server's: the SDK reads a JSON answer whole and
	// decodes it before Call cuts its text to MaxResult.
	maxBody = maxLine
	// maxListing bounds a tool listing in all, across its pages: the bytes
	// of the names, descriptions and schemas. A listing is kept for the
	// run, and each skill's prompt carries the tools it may call.
	maxListing = 4 << 20
)

// Tool is a tool a server offers.
type Tool struct {
	Name        string
	Description string
	InputSchema json.RawMessage
	// ReadOnly and Destructive are the server's hints; nil when it gave none.
	ReadOnly, Destructive *bool
}

// Result is what a tool call returned.
type Result struct {
	Text      string
	IsError   bool
	Truncated bool
}

// Options configure a connection.
type Options struct {
	// Header and Value name one request header (such as Authorization) sent
	// with every request to the server. Value is a secret: never logged.
	// DialURL makes them HeaderAuth(Header, Value), and refuses them beside
	// Auth.
	Header, Value string
	// Auth authorizes each request to the server's origin (see Auth).
	Auth Auth
	// ClientCert gives the certificate for the TLS handshake when the server
	// asks for one (CertFiles.Certificate). DialURL presents it on its own
	// connections, and its client sends no request to another origin than
	// the configured one while it is set (authTransport);
	// GuardedTransport never presents it.
	ClientCert func(*tls.CertificateRequestInfo) (*tls.Certificate, error)
	// PrivateHosts name hosts (or *.domain patterns) allowed to resolve to
	// non-public addresses.
	PrivateHosts []string
	// Dev allows http:// and non-public addresses.
	Dev bool
	// AllowPrivate lets every host resolve to a non-public address, as
	// kojo-proxy's allow_private does. Only GuardedTransport's callers set
	// it; an MCP server's host is named in PrivateHosts.
	AllowPrivate bool
	// Timeout bounds the connection and each call (default 60s).
	Timeout time.Duration
	// MaxResult bounds the text of a result in bytes (default 65536).
	MaxResult int
	// Redact, when set, takes what must not be shown out of a result's
	// text before Call cuts it to MaxResult, so a secret the cut would
	// split is taken out whole rather than leaving its first part.
	Redact func(string) string
	// TLSConfig replaces the default TLS configuration, which trusts the
	// system's roots. Only tests set it, to trust a test server.
	TLSConfig *tls.Config
	// Dial is for tests, to see or refuse what would be dialled; it is nil
	// in production. The guard checks every address the name resolves to
	// before it calls Dial with one of them. A set Dial replaces the
	// guard's own net.Dialer: its re-check of the address on the socket
	// (Control), its 10 s timeout and its 30 s keep-alive.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)

	// Test hook.
	resolver func(ctx context.Context, host string) ([]net.IP, error)
}

// withDefaults fills in Timeout and MaxResult.
func (o Options) withDefaults() Options {
	if o.Timeout <= 0 {
		o.Timeout = defaultTimeout
	}
	if o.MaxResult <= 0 {
		o.MaxResult = defaultMaxResult
	}
	return o
}

var clientImplementation = &sdk.Implementation{Name: "kojo", Version: "1"}

// Client is a connection to one server.
type Client struct {
	session *sdk.ClientSession
	// transport is a URL server's; pipe is a sandbox server's.
	transport *http.Transport
	pipe      *Pipe
	timeout   time.Duration
	maxResult int
	redact    func(string) string

	mu    sync.Mutex
	tools []Tool
}

// originOf is the scheme and host:port of u, with A to Z lower-cased and
// nothing else changed (netguard.LowerASCII: Unicode's case rules would
// take a host that net/http dials by another name for the configured one),
// and with the scheme's default port written out.
func originOf(u *url.URL) string {
	scheme := netguard.LowerASCII(u.Scheme)
	port := u.Port()
	if port == "" {
		port = map[string]string{"https": "443", "http": "80"}[scheme]
	}
	return scheme + "://" + net.JoinHostPort(netguard.LowerASCII(u.Hostname()), port)
}

// RedirectError is a redirect to another origin, which DialURL refuses: the
// credential must not follow it. Host is where the server sent the client,
// for a log line alone: the text does not name it, since the server chose
// it once it had the credential and could write the credential into it in
// a form no scrub finds.
type RedirectError struct{ Host string }

func (e *RedirectError) Error() string {
	return "the server redirected to another host: configure the server at its final address"
}

// ErrTooManyRedirects is the refusal of a tenth redirect in a row: nine
// are followed.
var ErrTooManyRedirects = errors.New("the server redirected 10 times in a row: configure the server at its final address")

// refusedRedirect is every refusal DialURL's CheckRedirect returns (a
// RedirectError, ErrTooManyRedirects). net/http then reports the Location
// it refused as the error's address; failed reports the refusal alone.
type refusedRedirect struct{ err error }

func (e *refusedRedirect) Error() string { return e.err.Error() }
func (e *refusedRedirect) Unwrap() error { return e.err }

// StatusError is a failure whose own request a url server answered with a
// status of 400 or above: the answer to the call's last POST (see noted),
// never that of a request before it or of another call. The SDK's own error names the status in
// words only ("Unauthorized"), so whoever reports the failure reads it
// here instead of out of the error's text.
type StatusError struct {
	Code int
	Err  error
}

func (e *StatusError) Error() string { return e.Err.Error() }
func (e *StatusError) Unwrap() error { return e.Err }

// noted is what one call notes of the HTTP answers to its own requests:
// the status of the last one, when that was 400 or above. Each call (the
// connecting, a page of the tool list, a tool call) has its own, carried in
// the context its requests are sent with, so calls that run at once note
// nothing for each other.
type noted struct{ status atomic.Int32 }

type notedKey struct{}

// noting gives ctx a new note for one call.
func noting(ctx context.Context) (context.Context, *noted) {
	a := &noted{}
	return context.WithValue(ctx, notedKey{}, a), a
}

// sent is the request r follows when r follows a redirect, and r otherwise:
// what the client's caller sent.
func sent(r *http.Request) *http.Request {
	for r.Response != nil && r.Response.Request != nil {
		r = r.Response.Request
	}
	return r
}

// boundedTransport cuts every answer's body off at maxBody, and notes for
// the call a request belongs to (noting) how that request was answered.
// Only a POST counts, with the redirects it follows: a POST carries the
// call's own message, and the session's DELETE, which the SDK sends after a
// handshake that failed, is not what failed. Each POST replaces the note of
// the one before it, so a request that was refused and given up on (the
// discovery a connecting client falls back from) is not the status of a
// later one that got no answer.
type boundedTransport struct {
	next http.RoundTripper
}

func (b boundedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	a, _ := r.Context().Value(notedKey{}).(*noted)
	if a != nil && sent(r).Method != http.MethodPost {
		a = nil
	}
	resp, err := b.next.RoundTrip(r)
	if err != nil {
		if a != nil {
			a.status.Store(0)
		}
		return nil, err
	}
	if a != nil {
		code := 0
		if resp.StatusCode >= 400 {
			code = resp.StatusCode
		}
		a.status.Store(int32(code))
	}
	resp.Body = &boundedBody{ReadCloser: resp.Body, left: maxBody}
	return resp, nil
}

// withStatus gives err the status its call noted, if its last request was
// answered with one. A call that ran out of time or was cancelled has none:
// the failure is not an answer's, and the cancellation the SDK then sends
// for it is answered on its own.
func withStatus(a *noted, err error) error {
	if err == nil || a == nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return err
	}
	if code := a.status.Load(); code != 0 {
		return &StatusError{Code: int(code), Err: err}
	}
	return err
}

// failed is the error of a call (what) that failed with err. A redirect
// CheckRedirect refused, whichever refusal it was, is reported alone:
// net/http's error names the refused Location, which the server chose and
// which can hold the query it was sent and userinfo. An *AuthError is
// reported alone too: no request was sent, so neither the address the SDK
// and net/http wrap it in nor a status says anything, and the caller tells
// it by errors.As. Otherwise err keeps the status its call noted
// (withStatus).
func failed(note *noted, what string, err error) error {
	var refused *refusedRedirect
	if errors.As(err, &refused) {
		return fmt.Errorf("%s: %w", what, refused.err)
	}
	var authErr *AuthError
	if errors.As(err, &authErr) {
		return fmt.Errorf("%s: %w", what, authErr)
	}
	return withStatus(note, fmt.Errorf("%s: %w", what, err))
}

var errBodyTooLarge = fmt.Errorf("the server's answer is over %d MiB", maxBody>>20)

// boundedBody reads at most left bytes and fails when there are more.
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
		return 0, errBodyTooLarge
	}
	if int64(len(p)) > b.left {
		p = p[:b.left]
	}
	n, err := b.ReadCloser.Read(p)
	b.left -= int64(n)
	return n, err
}

// GuardedTransport is an HTTP transport whose every connection goes through
// the address guard, as an MCP server's does: for a request kōjō sends with
// a credential from its own host to an address a day-2 object names
// (doctor's probe of an engine's API, and mcplogin's sign-in requests).
// Only Dev, AllowPrivate, PrivateHosts, TLSConfig and Dial of o count: it
// presents no client certificate, which goes to an MCP server's own origin
// only (mcplogin sets one on the transport for that origin). No proxy from
// the environment is used.
func GuardedTransport(o Options) *http.Transport { return newTransport(o) }

func newTransport(o Options) *http.Transport {
	g := &guard{
		resolve:      o.resolver,
		dial:         o.Dial,
		dev:          o.Dev || o.AllowPrivate,
		privateHosts: o.PrivateHosts,
		timeout:      10 * time.Second,
	}
	return &http.Transport{
		DialContext:         g.DialContext,
		TLSClientConfig:     o.TLSConfig,
		TLSHandshakeTimeout: 10 * time.Second,
		IdleConnTimeout:     90 * time.Second,
		// A proxy from the environment would be dialed instead of the
		// server, and the guard would check the proxy only.
		Proxy: nil,
	}
}

// DialURL connects to the server at rawURL.
func DialURL(ctx context.Context, rawURL string, o Options) (*Client, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("mcp url: %w", err)
	}
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && o.Dev:
	case u.Scheme == "http":
		return nil, errors.New("mcp url: http:// is refused outside dev mode, use https://")
	default:
		return nil, fmt.Errorf("mcp url: unsupported scheme %q", u.Scheme)
	}
	if u.Hostname() == "" {
		return nil, errors.New("mcp url: no host")
	}
	if !netguard.ASCIIHost(u.Hostname()) {
		// net/http would dial what IDNA makes of the host, which is not
		// the name the configuration holds and the guard's lists name.
		return nil, errors.New("mcp url: the host holds a byte outside ASCII or a percent-escape: " + netguard.XNForm)
	}
	auth := o.Auth
	if o.Header != "" {
		if auth != nil {
			return nil, errors.New("mcp options: Header and Auth are both set")
		}
		auth = HeaderAuth(o.Header, o.Value)
	}
	o = o.withDefaults()
	hc, tr := httpClient(o, auth, originOf(u))
	c := sdk.NewClient(clientImplementation, nil)
	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()
	ctx, note := noting(ctx)
	cs, err := c.Connect(ctx, &sdk.StreamableClientTransport{Endpoint: rawURL, HTTPClient: hc, MaxRetries: -1,
		// Nothing here needs server-initiated messages, and with retries
		// off the session would end for good when that stream does.
		DisableStandaloneSSE: true}, nil)
	if err != nil {
		tr.CloseIdleConnections()
		return nil, failed(note, "mcp connect", err)
	}
	return &Client{session: cs, transport: tr, timeout: o.Timeout, maxResult: o.MaxResult, redact: o.Redact}, nil
}

// isObject reports whether raw is one JSON object and nothing else.
func isObject(raw json.RawMessage) bool {
	t := bytes.TrimLeft(raw, " \t\r\n")
	return len(t) > 0 && t[0] == '{' && json.Valid(raw)
}

// Tools lists the server's tools. The list is cached after the first call.
// A listing over maxListing is an error; pages past the hundredth are not
// read.
func (c *Client) Tools(ctx context.Context) ([]Tool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tools != nil {
		return append([]Tool(nil), c.tools...), nil
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	out := []Tool{}
	cursor, size := "", 0
	for page := 0; page < 100; page++ {
		pctx, note := noting(ctx)
		res, err := c.session.ListTools(pctx, &sdk.ListToolsParams{Cursor: cursor})
		if err != nil {
			return nil, failed(note, "mcp list tools", err)
		}
		for _, t := range res.Tools {
			schema, err := json.Marshal(t.InputSchema)
			if err != nil {
				return nil, fmt.Errorf("mcp tool %s: schema: %w", t.Name, err)
			}
			if size += len(t.Name) + len(t.Description) + len(schema); size > maxListing {
				return nil, fmt.Errorf("mcp list tools: the listing is over %d MiB", maxListing>>20)
			}
			tool := Tool{Name: t.Name, Description: t.Description, InputSchema: schema}
			if a := t.Annotations; a != nil {
				ro := a.ReadOnlyHint
				tool.ReadOnly = &ro
				tool.Destructive = a.DestructiveHint
			}
			out = append(out, tool)
		}
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	c.tools = out
	return append([]Tool(nil), out...), nil
}

// Call runs a tool. args is a JSON object (or empty), and is sent as it was
// written: it is checked, not decoded, since decoding a few MiB of nested
// JSON into Go values costs many times its size and rounds a number past
// 2^53. A tool that failed is a Result with IsError, not an error.
func (c *Client) Call(ctx context.Context, tool string, args json.RawMessage) (Result, error) {
	var a any
	// null is what a caller with no arguments may write.
	if len(args) > 0 && string(bytes.TrimSpace(args)) != "null" {
		if !isObject(args) {
			return Result{}, fmt.Errorf("mcp call %s: the arguments are not a JSON object", tool)
		}
		a = args
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	ctx, note := noting(ctx)
	res, err := c.session.CallTool(ctx, &sdk.CallToolParams{Name: tool, Arguments: a})
	if err != nil {
		return Result{}, failed(note, "mcp call "+tool, err)
	}
	var parts []string
	for _, ct := range res.Content {
		switch v := ct.(type) {
		case *sdk.TextContent:
			parts = append(parts, v.Text)
		case *sdk.ImageContent:
			parts = append(parts, "[image content omitted]")
		case *sdk.AudioContent:
			parts = append(parts, "[audio content omitted]")
		case *sdk.ResourceLink:
			parts = append(parts, "[resource_link content omitted]")
		case *sdk.EmbeddedResource:
			parts = append(parts, "[resource content omitted]")
		default:
			parts = append(parts, "[unknown content omitted]")
		}
	}
	out := Result{Text: strings.Join(parts, "\n"), IsError: res.IsError}
	if c.redact != nil {
		out.Text = c.redact(out.Text)
	}
	if len(out.Text) > c.maxResult {
		cut := c.maxResult - len(truncationMarker)
		if cut < 0 {
			cut = 0
		}
		for cut > 0 && !utf8.RuneStart(out.Text[cut]) {
			cut--
		}
		out.Text = out.Text[:cut] + truncationMarker
		if len(out.Text) > c.maxResult {
			out.Text = out.Text[:c.maxResult]
		}
		out.Truncated = true
	}
	return out, nil
}

// Close ends the session and releases what it held: a URL server's idle
// connections, or a sandbox server's Exec, its FIFO and the goroutines that
// served them. It does so even when the session had already ended.
func (c *Client) Close() error {
	if c.pipe != nil {
		// The pipe first: it ends answers still waiting to be written, which
		// the session's Close would wait for. The session's Close then
		// returns the pipe's error, so it is reported once.
		perr := c.pipe.Close()
		if err := c.session.Close(); err != nil {
			return err
		}
		return perr
	}
	err := c.session.Close()
	c.transport.CloseIdleConnections()
	return err
}

// httpClient is DialURL's client of the server at origin, and the guarded
// transport under it, with the client certificate when o has one. auth is
// put on the requests to origin.
func httpClient(o Options, auth Auth, origin string) (*http.Client, *http.Transport) {
	tr := newTransport(o)
	if o.ClientCert != nil {
		// On this transport only, so on the configured origin only; the
		// caller's configuration is left as it is.
		cfg := &tls.Config{}
		if o.TLSConfig != nil {
			cfg = o.TLSConfig.Clone()
		}
		cfg.GetClientCertificate = o.ClientCert
		tr.TLSClientConfig = cfg
	}
	return &http.Client{
		Transport: boundedTransport{next: authTransport{next: tr, auth: auth, origin: origin, cert: o.ClientCert != nil}},
		// A redirect stays on the configured origin, and nine in a row are
		// followed (the tenth is refused). A
		// refusal is reported alone (failed), never the Location it
		// refused. A query key the server repeats in a Location never
		// reaches net/http: authTransport takes it out (scrubLocation).
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if originOf(req.URL) != origin {
				return &refusedRedirect{&RedirectError{Host: req.URL.Host}}
			}
			if len(via) >= 10 {
				return &refusedRedirect{ErrTooManyRedirects}
			}
			return nil
		},
	}, tr
}
