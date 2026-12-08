package mcpclient

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Auth authorizes the requests to one url server. The transport calls
// Authorize with its own copy of each request to the server's configured
// origin (scheme, host and port), never with a request to another. It may
// set headers, change r.URL.RawQuery and read the body through r.GetBody;
// none of it reaches the request the SDK made, which is the one an error
// reports. An error stops the request before it is sent.
type Auth interface {
	Authorize(r *http.Request) error
}

// Refresher is an Auth whose credential can be renewed. After a 401 from
// the server's origin the transport calls Unauthorized once; nil means the
// request is authorized again and sent once more, and that answer, a
// second 401 included, is the answer. An error leaves the 401 as the
// answer, and nothing is sent again. A request with a body it cannot read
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
type ScopeWatcher interface {
	Forbidden(ctx context.Context, challenges []string)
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
// DialURL also takes param out of the address of a redirect it follows, so
// a Location that repeats the query does not put the key into the address
// net/http reports.
func QueryAuth(param, value string) Auth { return queryAuth{name: param, value: value} }

type queryAuth struct{ name, value string }

func (q queryAuth) Authorize(r *http.Request) error {
	kept := withoutParam(r.URL.RawQuery, q.name)
	if kept != "" {
		kept += "&"
	}
	r.URL.RawQuery = kept + url.QueryEscape(q.name) + "=" + url.QueryEscape(q.value)
	return nil
}

// queryParam names the parameter that holds the key, for DialURL's
// CheckRedirect.
func (q queryAuth) queryParam() string { return q.name }

// withoutParam is rawQuery without its param parameters (compared after
// unescaping their names), the rest kept as written.
func withoutParam(rawQuery, param string) string {
	if rawQuery == "" {
		return ""
	}
	var kept []string
	for _, part := range strings.Split(rawQuery, "&") {
		name, _, _ := strings.Cut(part, "=")
		if n, err := url.QueryUnescape(name); err == nil && n == param {
			continue
		}
		kept = append(kept, part)
	}
	return strings.Join(kept, "&")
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
// another origin passes as it is: DialURL's CheckRedirect never follows
// one, and the credential stays off it all the same.
type authTransport struct {
	next   http.RoundTripper
	auth   Auth
	origin string
}

func (a authTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if a.auth == nil || originOf(r.URL) != a.origin {
		return a.next.RoundTrip(r)
	}
	sent, resp, err := a.send(r, r.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		if ref, ok := a.auth.(Refresher); ok && replayable(r) && ref.Unauthorized(r.Context(), sent) == nil {
			discard(resp)
			body := r.Body
			if body != nil && body != http.NoBody {
				if body, err = r.GetBody(); err != nil {
					return nil, err
				}
			}
			if _, resp, err = a.send(r, body); err != nil {
				return nil, err
			}
		}
	}
	if w, ok := a.auth.(ScopeWatcher); ok && resp.StatusCode == http.StatusForbidden {
		w.Forbidden(r.Context(), resp.Header.Values("WWW-Authenticate"))
	}
	// http.Client builds its url.Error from resp.Request.URL, and a reader
	// of the answer takes resp.Request for what was sent: the copy's
	// address would put a query key into both.
	resp.Request = r
	return resp, nil
}

// send authorizes a copy of r that carries body, and sends it. It returns
// the copy as it was sent.
func (a authTransport) send(r *http.Request, body io.ReadCloser) (*http.Request, *http.Response, error) {
	c := r.Clone(r.Context())
	c.Body = body
	if err := a.auth.Authorize(c); err != nil {
		if body != nil {
			_ = body.Close()
		}
		return nil, nil, err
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
func discard(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	_ = resp.Body.Close()
}
