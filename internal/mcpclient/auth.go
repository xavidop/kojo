package mcpclient

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// Auth authorizes the requests to one url server. The transport calls
// Authorize with its own copy of each request to the server's configured
// origin (scheme, host and port), never with a request to another. It may
// set headers, change r.URL.RawQuery and read the body through r.GetBody;
// none of it reaches the request the SDK made, which is the one an error
// reports. An error stops the request before it is sent, and comes back
// as an *AuthError whose text does not hold it.
type Auth interface {
	Authorize(r *http.Request) error
}

// Refresher is an Auth whose credential can be renewed. After a 401 from
// the server's origin the transport calls Unauthorized once; nil means the
// request is authorized again and sent once more, and that answer, a
// second 401 included, is the answer. An error leaves the 401 as the
// answer, and nothing is sent again. The 401's body is read (up to 64 KiB,
// what that answer then carries) and closed before Unauthorized is called. A request with a body it cannot read
// again (no GetBody) is not sent again, and Unauthorized is not called for
// it.
//
// refused is the transport's own copy of the request as it was sent, with
// the credential Authorize put on it, so that of several requests refused
// at once for one credential only the first renews it: the others find
// that the credential they were refused with is no longer the current one.
// Its body has been read. It must not be changed or sent.
type Refresher interface {
	Auth
	Unauthorized(ctx context.Context, refused *http.Request) error
}

// ScopeWatcher is told of each 403 from the server's origin, with the
// answer's WWW-Authenticate values (none when it had none). The transport
// tells an Auth that is also a ScopeWatcher.
//
// refused is, as for Unauthorized, the transport's own copy of the request
// as it was sent, with the credential Authorize put on it: what was
// refused is that credential, which may no longer be the current one. It
// must not be changed or sent.
type ScopeWatcher interface {
	Forbidden(ctx context.Context, refused *http.Request, challenges []string)
}

// HeaderAuth sets header to value on every request.
func HeaderAuth(header, value string) Auth { return headerAuth{header: header, value: value} }

type headerAuth struct{ header, value string }

func (h headerAuth) Authorize(r *http.Request) error {
	r.Header.Set(h.header, h.value)
	return nil
}

// QueryAuth adds param=value to the query of every request, in place of a
// param the address already has. The rest of the query is kept as written.
// A redirect that repeats the query does not bring the key back into what
// net/http sees: the transport takes it out of the answer's Location
// (scrubLocation).
func QueryAuth(param, value string) Auth { return queryAuth{name: param, value: value} }

type queryAuth struct{ name, value string }

func (q queryAuth) Authorize(r *http.Request) error {
	kept := withoutParams(r.URL.RawQuery, []string{q.name})
	if kept != "" {
		kept += "&"
	}
	r.URL.RawQuery = kept + url.QueryEscape(q.name) + "=" + url.QueryEscape(q.value)
	return nil
}

// paramName is the name of one part (name=value) of a raw query,
// unescaped, or as written when it does not unescape.
func paramName(part string) string {
	name, _, _ := strings.Cut(part, "=")
	if n, err := url.QueryUnescape(name); err == nil {
		return n
	}
	return name
}

// withoutParams is rawQuery without the parameters it holds under one of
// names (by paramName), the rest kept as written.
func withoutParams(rawQuery string, names []string) string {
	if rawQuery == "" {
		return ""
	}
	var kept []string
	for _, part := range strings.Split(rawQuery, "&") {
		if !slices.Contains(names, paramName(part)) {
			kept = append(kept, part)
		}
	}
	return strings.Join(kept, "&")
}

// addedParams names the parameters of authorized, a request's query after
// Authorize, that before, its query as the SDK or net/http made it, does
// not have with the same values: what Authorize added or changed. It is
// read from what Authorize did, not from the Auth's type, so an Auth that
// wraps QueryAuth is covered as QueryAuth is.
//
// Values are compared decoded and in any order, so a query Authorize only
// wrote again in another form names nothing: AWSAuth's signer sorts the
// query and escapes it as SigV4 does ('+' becomes %20, '/' %2F), and a
// configured parameter must stay in a same-origin redirect's Location. A
// parameter of authorized with a name or value that does not decode
// cannot be compared, and is named: taking it out of a Location is the
// safe side.
func addedParams(before, authorized string) []string {
	if before == authorized {
		return nil
	}
	was, _ := decodedValues(before)
	now, undecodable := decodedValues(authorized)
	var names []string
	for name, values := range now {
		if undecodable[name] || !sameValues(was[name], values) {
			names = append(names, name)
		}
	}
	return names
}

// decodedValues is a raw query's values by paramName, each unescaped as
// url.ParseQuery would, and the names of the parameters with a part whose
// name or value does not unescape (kept as written).
func decodedValues(rawQuery string) (values map[string][]string, undecodable map[string]bool) {
	values, undecodable = map[string][]string{}, map[string]bool{}
	if rawQuery == "" {
		return values, undecodable
	}
	for _, part := range strings.Split(rawQuery, "&") {
		rawName, raw, _ := strings.Cut(part, "=")
		name := paramName(part)
		value, err := url.QueryUnescape(raw)
		if _, nerr := url.QueryUnescape(rawName); err != nil || nerr != nil {
			undecodable[name] = true
			value = raw
		}
		values[name] = append(values[name], value)
	}
	return values, undecodable
}

// sameValues reports whether a and b hold the same values, in any order.
func sameValues(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// scrubLocation takes the parameters names out of the query of each of the
// answer's Location values. net/http builds the next hop's address from a
// Location and names it in errors: the address of a hop that fails, the
// Location itself after CheckRedirect refuses a redirect, and a Location it
// cannot parse. A server that repeats the query it was sent there (a
// trailing-slash redirect, a loop) would bring the key back into all three.
// The rest of the Location is kept as written; it is split as url.Parse
// splits it, the fragment at the first '#' and the query at the first '?'
// before it, so a Location that does not parse is scrubbed too.
func scrubLocation(resp *http.Response, names []string) {
	if len(names) == 0 {
		return
	}
	locations := resp.Header.Values("Location")
	for i, loc := range locations {
		rest, fragment, hasFragment := strings.Cut(loc, "#")
		path, query, hasQuery := strings.Cut(rest, "?")
		if !hasQuery {
			continue
		}
		loc = path
		if query = withoutParams(query, names); query != "" {
			loc += "?" + query
		}
		if hasFragment {
			loc += "#" + fragment
		}
		locations[i] = loc
	}
}

// TokenSource gives a token and when it expires (zero when that is not
// known).
type TokenSource func(ctx context.Context) (token string, expiry time.Time, err error)

// BearerAuth sets Authorization to Bearer and a token from src on every
// request.
func BearerAuth(src TokenSource) Auth { return bearerAuth{src: src} }

type bearerAuth struct{ src TokenSource }

var errNoToken = errors.New("mcp auth: the token source gave an empty token")

func (b bearerAuth) Authorize(r *http.Request) error {
	token, _, err := b.src(r.Context())
	if err != nil {
		return err
	}
	if token == "" {
		return errNoToken
	}
	r.Header.Set("Authorization", "Bearer "+token)
	return nil
}

// refreshMargin is how long before its expiry a cached token is fetched
// again.
const refreshMargin = time.Minute

// Cached gives every caller src's last token until less than a minute of it
// is left; a token with a zero expiry is kept until the process ends. It
// fetches one at a time: a caller that arrives during a fetch waits for it,
// or for its own context to end, and then uses its token. A failure is not
// kept, so the next caller fetches again. now is the clock (time.Now when
// nil).
func Cached(src TokenSource, now func() time.Time) TokenSource {
	if now == nil {
		now = time.Now
	}
	c := &cachedSource{src: src, now: now, turn: make(chan struct{}, 1)}
	return c.token
}

type cachedSource struct {
	src TokenSource
	now func() time.Time
	// turn is held by the one caller that reads or fetches; it guards the
	// fields below.
	turn   chan struct{}
	last   string
	expiry time.Time
}

func (c *cachedSource) token(ctx context.Context) (string, time.Time, error) {
	select {
	case c.turn <- struct{}{}:
	case <-ctx.Done():
		return "", time.Time{}, ctx.Err()
	}
	defer func() { <-c.turn }()
	if c.last != "" && (c.expiry.IsZero() || c.expiry.Sub(c.now()) >= refreshMargin) {
		return c.last, c.expiry, nil
	}
	token, expiry, err := c.src(ctx)
	if err != nil {
		return "", time.Time{}, err
	}
	c.last, c.expiry = token, expiry
	return token, expiry, nil
}

// authTransport authorizes a copy of each request to the server's origin
// and, when its Auth is a Refresher, sends a request once more after a 401.
// It sits between boundedTransport and the guarded transport, so the call's
// note (noted) has the status of the answer it returns. A request to
// another origin is not sent when the transport under it presents a client
// certificate (cert), since the handshake would present it there; without
// one such a request passes as it is, without the credential. DialURL's
// CheckRedirect never follows a redirect to another origin either.
type authTransport struct {
	next   http.RoundTripper
	auth   Auth
	origin string
	cert   bool
}

// errOtherOrigin refuses a request to another origin than the server's on
// a transport that presents a client certificate.
var errOtherOrigin = errors.New("a request to another origin than the server's is not sent: its connection would present the client certificate")

func (a authTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if originOf(r.URL) != a.origin {
		if a.cert {
			if r.Body != nil {
				_ = r.Body.Close()
			}
			return nil, errOtherOrigin
		}
		return a.next.RoundTrip(r)
	}
	if a.auth == nil {
		return a.next.RoundTrip(r)
	}
	sent, resp, err := a.send(r, r.Body)
	if err != nil {
		return nil, err
	}
	if ref, ok := a.auth.(Refresher); ok && resp.StatusCode == http.StatusUnauthorized && replayable(r) {
		// The 401 is read and closed first, so its connection is not held
		// while Unauthorized renews the credential (over the network,
		// perhaps to this same host); it stays the answer, with what was
		// read of its body, when the renewal fails.
		resp.Body = held(resp.Body)
		if ref.Unauthorized(r.Context(), sent) == nil {
			body := r.Body
			if body != nil && body != http.NoBody {
				if body, err = r.GetBody(); err != nil {
					return nil, err
				}
			}
			if sent, resp, err = a.send(r, body); err != nil {
				return nil, err
			}
		}
	}
	if w, ok := a.auth.(ScopeWatcher); ok && resp.StatusCode == http.StatusForbidden {
		w.Forbidden(r.Context(), sent, resp.Header.Values("WWW-Authenticate"))
	}
	// http.Client builds its url.Error from resp.Request.URL, and a reader
	// of the answer takes resp.Request for what was sent: the copy's
	// address would put a query key into both. For the same reason a query
	// key the server repeated in a Location comes out of it.
	scrubLocation(resp, addedParams(r.URL.RawQuery, sent.URL.RawQuery))
	resp.Request = r
	return resp, nil
}

// AuthError is a request the transport did not send because its Auth
// failed to authorize it: a token source that gave no token, AWS
// credentials that did not resolve, a signature that could not be made,
// any error Authorize returned. Its text is fixed words and never holds
// the cause: a cloud SDK's, a token endpoint's or a provider's own words
// can quote the body of an answer, and the text of an error from DialURL,
// Tools or Call reaches a session's notes and doctor's details. The cause
// is Err (also through Unwrap), for the caller to log; the caller knows
// which Auth it gave, so which identity failed.
type AuthError struct{ Err error }

func (e *AuthError) Error() string {
	return "the request was not sent: its credential could not be applied"
}

func (e *AuthError) Unwrap() error { return e.Err }

// send authorizes a copy of r that carries body, and sends it. It returns
// the copy as it was sent. A failure of Authorize is an *AuthError, and
// nothing is sent.
func (a authTransport) send(r *http.Request, body io.ReadCloser) (*http.Request, *http.Response, error) {
	c := r.Clone(r.Context())
	c.Body = body
	if err := a.auth.Authorize(c); err != nil {
		if body != nil {
			_ = body.Close()
		}
		return nil, nil, &AuthError{Err: err}
	}
	resp, err := a.next.RoundTrip(c)
	return c, resp, err
}

// replayable reports whether r can be sent again: it has no body, or a
// GetBody that gives it once more.
func replayable(r *http.Request) bool {
	return r.Body == nil || r.Body == http.NoBody || r.GetBody != nil
}

// discard reads a little of an answer that is not used, so its connection
// can carry the next request, and closes it.
// maxHeld401 bounds what is kept of a 401's body while the credential is
// renewed: an error page, which the SDK reads only to report it.
const maxHeld401 = 64 << 10

// held reads up to maxHeld401 of body, closes it, and gives what it read.
func held(body io.ReadCloser) io.ReadCloser {
	b, _ := io.ReadAll(io.LimitReader(body, maxHeld401))
	_ = body.Close()
	return io.NopCloser(bytes.NewReader(b))
}

func discard(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	_ = resp.Body.Close()
}
