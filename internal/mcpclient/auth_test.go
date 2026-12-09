package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// roundTripFunc is an http.RoundTripper made of a function.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// tokenAuth is a Refresher and a ScopeWatcher: it sends token, which
// Unauthorized replaces with next, or fails with fail when that is set.
type tokenAuth struct {
	mu         sync.Mutex
	token      string
	next       string
	fail       error
	challenges [][]string
	// refused is each request Unauthorized was given, and forbidden each
	// request Forbidden was.
	refused, forbidden []*http.Request

	authorized atomic.Int32
	refreshes  atomic.Int32
}

func (a *tokenAuth) Authorize(r *http.Request) error {
	a.authorized.Add(1)
	a.mu.Lock()
	defer a.mu.Unlock()
	r.Header.Set("Authorization", "Bearer "+a.token)
	return nil
}

func (a *tokenAuth) Unauthorized(_ context.Context, refused *http.Request) error {
	a.refreshes.Add(1)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refused = append(a.refused, refused)
	if a.fail != nil {
		return a.fail
	}
	a.token = a.next
	return nil
}

func (a *tokenAuth) Forbidden(_ context.Context, refused *http.Request, challenges []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.forbidden = append(a.forbidden, refused)
	a.challenges = append(a.challenges, challenges)
}

// countingAuth counts the requests it authorizes.
type countingAuth struct {
	Auth
	n atomic.Int32
}

func (c *countingAuth) Authorize(r *http.Request) error {
	c.n.Add(1)
	return c.Auth.Authorize(r)
}

func reply(r *http.Request, code int) *http.Response {
	return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("no")), Request: r}
}

func TestQueryKeyIsAddedToACopy(t *testing.T) {
	var mu sync.Mutex
	var queries []url.Values
	srv := newServerWith(t, nil, func(_ http.ResponseWriter, r *http.Request) bool {
		mu.Lock()
		queries = append(queries, r.URL.Query())
		mu.Unlock()
		return false
	})
	// The address has a query of its own, and a key the credential replaces.
	c, err := DialURL(context.Background(), srv.URL+"/mcp?a=b&key=old", opts(srv, Options{Auth: QueryAuth("key", "s3cret")}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	tools, err := c.Tools(context.Background())
	require.NoError(t, err)
	assert.Len(t, tools, 3)
	res, err := c.Call(context.Background(), "echo", json.RawMessage(`{"text":"hi"}`))
	require.NoError(t, err)
	assert.Equal(t, "hi", res.Text)

	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, queries)
	for i, q := range queries {
		assert.Equal(t, []string{"s3cret"}, q["key"], "request %d", i)
		assert.Equal(t, []string{"b"}, q["a"], "request %d", i)
	}
}

func TestQueryKeyIsInNoErrorText(t *testing.T) {
	const key = "k&y=1/2"
	escaped := url.QueryEscape(key)
	require.Equal(t, "k%26y%3D1%2F2", escaped)
	noKey := func(t *testing.T, err error) {
		t.Helper()
		require.Error(t, err)
		assert.NotContains(t, err.Error(), key)
		assert.NotContains(t, err.Error(), escaped)
	}
	o := Options{Auth: QueryAuth("key", key), Timeout: 10 * time.Second}

	t.Run("a closed connection", func(t *testing.T) {
		srv := newServerWith(t, nil, func(w http.ResponseWriter, r *http.Request) bool {
			if _, tool := message(r); tool == "echo" {
				drop(t, w)
				return true
			}
			return false
		})
		c, err := DialURL(context.Background(), srv.URL+"/mcp?a=b", opts(srv, o))
		require.NoError(t, err, "only the call is dropped")
		t.Cleanup(func() { _ = c.Close() })
		_, err = c.Call(context.Background(), "echo", json.RawMessage(`{"text":"hi"}`))
		noKey(t, err)
		assert.Contains(t, err.Error(), "a=b", "the error reports the address, so the key's absence means something")

		down := newServerWith(t, nil, func(w http.ResponseWriter, _ *http.Request) bool {
			drop(t, w)
			return true
		})
		_, err = DialURL(context.Background(), down.URL+"/mcp?a=b", opts(down, o))
		noKey(t, err)
		assert.Contains(t, err.Error(), "a=b", "the error reports the address, so the key's absence means something")
	})

	// The Location is the server's to choose, and here it repeats the query
	// it was sent, the key included: a refused redirect is reported alone.
	t.Run("a redirect to another origin", func(t *testing.T) {
		other := newServerWith(t, nil, nil)
		away := func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL+"/mcp?"+r.URL.RawQuery, http.StatusTemporaryRedirect)
		}
		srv := newServerWith(t, nil, func(w http.ResponseWriter, r *http.Request) bool {
			if method, tool := message(r); method == "tools/list" || tool == "echo" {
				away(w, r)
				return true
			}
			return false
		})
		c, err := DialURL(context.Background(), srv.URL+"/mcp?a=b", opts(srv, o))
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.Close() })
		var re *RedirectError

		_, err = c.Tools(context.Background())
		noKey(t, err)
		assert.ErrorAs(t, err, &re)
		assert.Contains(t, err.Error(), "mcp list tools")

		_, err = c.Call(context.Background(), "echo", json.RawMessage(`{"text":"hi"}`))
		noKey(t, err)
		assert.ErrorAs(t, err, &re)
		assert.Contains(t, err.Error(), "mcp call echo")

		// Refused at connecting, the redirect is reported alone.
		moved := newServerWith(t, nil, func(w http.ResponseWriter, r *http.Request) bool {
			away(w, r)
			return true
		})
		_, err = DialURL(context.Background(), moved.URL+"/mcp?a=b", opts(moved, o))
		noKey(t, err)
		assert.ErrorAs(t, err, &re)
	})

	// net/http names the address of the request a redirect answered when it
	// cannot read the redirect's Location (the request it was given, not the
	// transport's copy), and quotes the Location, which here repeats the
	// query it was sent.
	t.Run("a redirect whose Location cannot be read", func(t *testing.T) {
		srv := newServerWith(t, nil, func(w http.ResponseWriter, r *http.Request) bool {
			if _, tool := message(r); tool == "echo" {
				w.Header().Set("Location", "/%zz?"+r.URL.RawQuery)
				w.WriteHeader(http.StatusTemporaryRedirect)
				return true
			}
			return false
		})
		c, err := DialURL(context.Background(), srv.URL+"/mcp?a=b", opts(srv, o))
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.Close() })
		_, err = c.Call(context.Background(), "echo", json.RawMessage(`{"text":"hi"}`))
		noKey(t, err)
		assert.Contains(t, err.Error(), "a=b", "the error reports the address, so the key's absence means something")
	})

	t.Run("a 500", func(t *testing.T) {
		srv := newServerWith(t, nil, func(w http.ResponseWriter, r *http.Request) bool {
			if _, tool := message(r); tool == "echo" {
				http.Error(w, "broken", http.StatusInternalServerError)
				return true
			}
			return false
		})
		c, err := DialURL(context.Background(), srv.URL+"/mcp?a=b", opts(srv, o))
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.Close() })
		_, err = c.Call(context.Background(), "echo", json.RawMessage(`{"text":"hi"}`))
		noKey(t, err)
		var se *StatusError
		require.ErrorAs(t, err, &se)
		assert.Equal(t, http.StatusInternalServerError, se.Code)
	})

	t.Run("a redirect on the same origin", func(t *testing.T) {
		var redirected atomic.Bool
		var mu sync.Mutex
		var after []url.Values
		srv := newServerWith(t, nil, func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == "/mcp" && !redirected.Load() {
				redirected.Store(true)
				http.Redirect(w, r, "/mcp/", http.StatusTemporaryRedirect)
				return true
			}
			if r.URL.Path == "/mcp/" {
				mu.Lock()
				after = append(after, r.URL.Query())
				mu.Unlock()
			}
			return false
		})
		c, err := DialURL(context.Background(), srv.URL+"/mcp", opts(srv, o))
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.Close() })
		assert.True(t, redirected.Load())
		mu.Lock()
		defer mu.Unlock()
		require.Len(t, after, 1, "the redirect was followed")
		assert.Equal(t, []string{key}, after[0]["key"])
	})

	// Go's ServeMux, and many frameworks, keep the query when they redirect
	// to a cleaned path: net/http builds the next hop from that Location, the
	// key included, and names the hop's address when the hop fails. The key
	// stays out of it whether QueryAuth is Options.Auth itself or is wrapped
	// in another Auth.
	for _, auth := range []struct {
		name string
		auth func() Auth
	}{
		{"QueryAuth", func() Auth { return QueryAuth("key", key) }},
		{"a wrapped QueryAuth", func() Auth { return &countingAuth{Auth: QueryAuth("key", key)} }},
	} {
		for _, answered := range []bool{false, true} {
			name := "a redirect on the same origin that keeps the query, the hop dropped, " + auth.name
			if answered {
				name = "a redirect on the same origin that keeps the query, the hop answered, " + auth.name
			}
			t.Run(name, func(t *testing.T) {
				var mu sync.Mutex
				var hops []url.Values
				srv := newServerWith(t, nil, func(w http.ResponseWriter, r *http.Request) bool {
					if _, tool := message(r); tool != "echo" {
						return false
					}
					if r.URL.Path == "/mcp" {
						http.Redirect(w, r, "/mcp/?"+r.URL.RawQuery, http.StatusTemporaryRedirect)
						return true
					}
					mu.Lock()
					hops = append(hops, r.URL.Query())
					mu.Unlock()
					if !answered {
						drop(t, w)
						return true
					}
					return false
				})
				c, err := DialURL(context.Background(), srv.URL+"/mcp?a=b", opts(srv, Options{Auth: auth.auth(), Timeout: o.Timeout}))
				require.NoError(t, err)
				t.Cleanup(func() { _ = c.Close() })
				res, err := c.Call(context.Background(), "echo", json.RawMessage(`{"text":"hi"}`))
				mu.Lock()
				require.Len(t, hops, 1, "the redirect was followed")
				assert.Equal(t, []string{key}, hops[0]["key"], "the hop carried the key once")
				assert.Equal(t, []string{"b"}, hops[0]["a"])
				mu.Unlock()
				if answered {
					require.NoError(t, err)
					assert.Equal(t, "hi", res.Text)
					return
				}
				noKey(t, err)
				assert.Contains(t, err.Error(), "/mcp/?a=b", "the error names the hop's address, so the key's absence means something")
			})
		}
	}

	// A server that redirects in a loop on its own origin and keeps the
	// query (a proxy and an application that disagree about a trailing
	// slash): the eleventh redirect is refused, and the refusal is reported
	// alone, without the Location net/http would name.
	t.Run("a redirect loop on the same origin that keeps the query", func(t *testing.T) {
		loop := func(w http.ResponseWriter, r *http.Request) {
			next := "/mcp/?"
			if r.URL.Path == "/mcp/" {
				next = "/mcp?"
			}
			http.Redirect(w, r, next+r.URL.RawQuery, http.StatusTemporaryRedirect)
		}
		limit := func(t *testing.T, err error, what string) {
			t.Helper()
			noKey(t, err)
			assert.ErrorIs(t, err, ErrTooManyRedirects)
			assert.Contains(t, err.Error(), what)
			assert.NotContains(t, err.Error(), "a=b", "reported alone: no address, the Location's included")
		}

		always := newServerWith(t, nil, func(w http.ResponseWriter, r *http.Request) bool {
			loop(w, r)
			return true
		})
		_, err := DialURL(context.Background(), always.URL+"/mcp?a=b", opts(always, o))
		limit(t, err, "mcp connect")

		srv := newServerWith(t, nil, func(w http.ResponseWriter, r *http.Request) bool {
			if method, tool := message(r); method == "tools/list" || tool == "echo" {
				loop(w, r)
				return true
			}
			return false
		})
		c, err := DialURL(context.Background(), srv.URL+"/mcp?a=b", opts(srv, o))
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.Close() })
		_, err = c.Tools(context.Background())
		limit(t, err, "mcp list tools")
		_, err = c.Call(context.Background(), "echo", json.RawMessage(`{"text":"hi"}`))
		limit(t, err, "mcp call echo")
	})
}

func TestQueryKeyComesOutOfALocation(t *testing.T) {
	for _, c := range []struct{ before, authorized string }{
		{"", "key=v"},
		{"a=b", "a=b&key=v"},
		{"a=b&key=old", "a=b&key=v"},
		{"a=b&key=v", "a=b&key=v"},
	} {
		names := addedParams(c.before, c.authorized)
		if c.before == c.authorized {
			assert.Empty(t, names, "%q: nothing was added", c.before)
		} else {
			assert.Equal(t, []string{"key"}, names, "%q", c.before)
		}
	}
	assert.ElementsMatch(t, []string{"key", "sig"}, addedParams("a=b", "a=b&key=v&sig=s"))

	for loc, want := range map[string]string{
		"/mcp/?a=b&key=v":        "/mcp/?a=b",
		"/mcp/?key=v":            "/mcp/",
		"/mcp/?k%65y=v&a=b":      "/mcp/?a=b",
		"/mcp/?a=b&key=v#f?key=": "/mcp/?a=b#f?key=",
		"/%zz?a=b&key=v":         "/%zz?a=b",
		"https://h/mcp#key=v":    "https://h/mcp#key=v",
		"/mcp/":                  "/mcp/",
		"/mcp/?keys=v&mykey=v":   "/mcp/?keys=v&mykey=v",
	} {
		resp := &http.Response{Header: http.Header{"Location": {loc, loc}}}
		scrubLocation(resp, []string{"key"})
		assert.Equal(t, []string{want, want}, resp.Header.Values("Location"), loc)
	}
}

func TestAuthIsNotSentToAnotherOrigin(t *testing.T) {
	for _, target := range []string{
		"https://other.example/mcp",
		"https://mcp.example:8443/mcp",
		"http://mcp.example/mcp",
	} {
		t.Run(target, func(t *testing.T) {
			auth := &tokenAuth{token: "old", next: "new"}
			query := &countingAuth{Auth: QueryAuth("key", "s3cret")}
			for _, a := range []Auth{auth, query} {
				var seen []*http.Request
				tr := authTransport{
					next: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						seen = append(seen, r)
						return reply(r, http.StatusUnauthorized), nil
					}),
					auth:   a,
					origin: "https://mcp.example:443",
				}
				req, err := http.NewRequest(http.MethodPost, target, strings.NewReader(`{}`))
				require.NoError(t, err)
				resp, err := tr.RoundTrip(req)
				require.NoError(t, err)
				_ = resp.Body.Close()
				require.Len(t, seen, 1, "sent once, not again after the 401")
				assert.Empty(t, seen[0].Header.Get("Authorization"))
				assert.Empty(t, seen[0].URL.Query().Get("key"))
			}
			assert.Zero(t, auth.authorized.Load())
			assert.Zero(t, auth.refreshes.Load())
			assert.Zero(t, query.n.Load())
		})
	}

	// The configured origin, written another way, is the same origin.
	query := &countingAuth{Auth: QueryAuth("key", "s3cret")}
	var seen *http.Request
	tr := authTransport{
		next:   roundTripFunc(func(r *http.Request) (*http.Response, error) { seen = r; return reply(r, http.StatusOK), nil }),
		auth:   query,
		origin: "https://mcp.example:443",
	}
	req, err := http.NewRequest(http.MethodGet, "HTTPS://MCP.example:443/mcp", nil)
	require.NoError(t, err)
	resp, err := tr.RoundTrip(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, "s3cret", seen.URL.Query().Get("key"))
	assert.Empty(t, req.URL.RawQuery, "the request it was given is not changed")
	assert.Same(t, req, resp.Request, "the answer names the request it was given")
}

func TestUnauthorizedRefreshesOnceAndReplaysTheBody(t *testing.T) {
	auth := &tokenAuth{token: "old", next: "new"}
	var mu sync.Mutex
	var refused, retried []byte
	srv := newServerWith(t, nil, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost {
			return false
		}
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer new" {
			refused = body
			http.Error(w, "no", http.StatusUnauthorized)
			return true
		}
		if retried == nil {
			retried = body
		}
		return false
	})
	c := dialTest(t, srv, Options{Auth: auth})
	res, err := c.Call(context.Background(), "echo", json.RawMessage(`{"text":"hi"}`))
	require.NoError(t, err)
	assert.Equal(t, "hi", res.Text)
	assert.EqualValues(t, 1, auth.refreshes.Load())
	mu.Lock()
	require.NotEmpty(t, refused)
	assert.Equal(t, refused, retried, "the second POST's body is the first's")
	mu.Unlock()
	auth.mu.Lock()
	require.Len(t, auth.refused, 1)
	assert.Equal(t, "Bearer old", auth.refused[0].Header.Get("Authorization"), "Unauthorized is told which credential was refused")
	auth.mu.Unlock()

	// The transport called directly: net/http's own transport rewinds a body
	// through GetBody when a write fails, which would hide a retry that
	// sent the spent body.
	direct := &tokenAuth{token: "old", next: "new"}
	var bodies []string
	var copies []*http.Request
	tr := authTransport{
		next: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			copies = append(copies, r)
			b, _ := io.ReadAll(r.Body)
			_ = r.Body.Close()
			bodies = append(bodies, string(b))
			if r.Header.Get("Authorization") != "Bearer new" {
				return reply(r, http.StatusUnauthorized), nil
			}
			return reply(r, http.StatusOK), nil
		}),
		auth:   direct,
		origin: "https://mcp.example:443",
	}
	const sent = `{"jsonrpc":"2.0","id":1,"method":"tools/call"}`
	req, err := http.NewRequest(http.MethodPost, "https://mcp.example/mcp", strings.NewReader(sent))
	require.NoError(t, err)
	resp, err := tr.RoundTrip(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, []string{sent, sent}, bodies)
	assert.EqualValues(t, 1, direct.refreshes.Load())
	assert.Same(t, req, resp.Request)
	require.Len(t, direct.refused, 1)
	require.Len(t, copies, 2)
	assert.Same(t, copies[0], direct.refused[0], "the refused request is the copy as it was sent")
	assert.Equal(t, "Bearer old", direct.refused[0].Header.Get("Authorization"))
	assert.Empty(t, req.Header.Get("Authorization"), "the request it was given carries no credential")
}

func TestASecond401IsTheAnswer(t *testing.T) {
	auth := &tokenAuth{token: "old", next: "new"}
	srv := newServerWith(t, nil, func(w http.ResponseWriter, r *http.Request) bool {
		if _, tool := message(r); tool == "echo" {
			http.Error(w, "no", http.StatusUnauthorized)
			return true
		}
		return false
	})
	c := dialTest(t, srv, Options{Auth: auth})
	require.Zero(t, auth.refreshes.Load(), "connecting was not refused")
	_, err := c.Call(context.Background(), "echo", json.RawMessage(`{"text":"hi"}`))
	require.Error(t, err)
	assert.EqualValues(t, 1, auth.refreshes.Load())
	var se *StatusError
	require.ErrorAs(t, err, &se)
	assert.Equal(t, http.StatusUnauthorized, se.Code)
}

func TestAFailedRefreshLeavesTheFirst401(t *testing.T) {
	auth := &tokenAuth{token: "old", next: "new", fail: errors.New("the refresh failed")}
	var calls atomic.Int32
	srv := newServerWith(t, nil, func(w http.ResponseWriter, r *http.Request) bool {
		if _, tool := message(r); tool == "echo" {
			calls.Add(1)
			http.Error(w, "no", http.StatusUnauthorized)
			return true
		}
		return false
	})
	c := dialTest(t, srv, Options{Auth: auth})
	_, err := c.Call(context.Background(), "echo", json.RawMessage(`{"text":"hi"}`))
	require.Error(t, err)
	assert.EqualValues(t, 1, auth.refreshes.Load())
	assert.EqualValues(t, 1, calls.Load(), "no second send")
	var se *StatusError
	require.ErrorAs(t, err, &se)
	assert.Equal(t, http.StatusUnauthorized, se.Code)
	assert.NotContains(t, err.Error(), "the refresh failed", "the 401 is the answer")

	// The transport called directly: the 401 it returns is the first one,
	// unread.
	sent := 0
	tr := authTransport{
		next: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			sent++
			_, _ = io.Copy(io.Discard, r.Body)
			_ = r.Body.Close()
			return reply(r, http.StatusUnauthorized), nil
		}),
		auth:   auth,
		origin: "https://mcp.example:443",
	}
	req, err := http.NewRequest(http.MethodPost, "https://mcp.example/mcp", strings.NewReader(`{}`))
	require.NoError(t, err)
	resp, err := tr.RoundTrip(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Equal(t, 1, sent)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, "no", string(body), "the answer's body was not discarded")
	assert.Same(t, req, resp.Request)
}

func TestARequestWithoutGetBodyIsNotRetried(t *testing.T) {
	auth := &tokenAuth{token: "old", next: "new"}
	sent := 0
	tr := authTransport{
		next: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			sent++
			_, _ = io.Copy(io.Discard, r.Body)
			_ = r.Body.Close()
			return reply(r, http.StatusUnauthorized), nil
		}),
		auth:   auth,
		origin: "https://mcp.example:443",
	}
	req, err := http.NewRequest(http.MethodPost, "https://mcp.example/mcp", nil)
	require.NoError(t, err)
	req.Body = io.NopCloser(strings.NewReader(`{"jsonrpc":"2.0"}`))
	require.Nil(t, req.GetBody)
	resp, err := tr.RoundTrip(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Equal(t, 1, sent)
	assert.Zero(t, auth.refreshes.Load(), "nothing to refresh for")
	assert.Same(t, req, resp.Request)
}

func TestForbiddenReportsTheChallenge(t *testing.T) {
	const challenge = `Bearer error="insufficient_scope", scope="write"`
	auth := &tokenAuth{token: "t"}
	srv := newServerWith(t, nil, func(w http.ResponseWriter, r *http.Request) bool {
		if _, tool := message(r); tool == "echo" {
			w.Header().Set("WWW-Authenticate", challenge)
			http.Error(w, "no", http.StatusForbidden)
			return true
		}
		return false
	})
	c := dialTest(t, srv, Options{Auth: auth})
	_, err := c.Call(context.Background(), "echo", json.RawMessage(`{"text":"hi"}`))
	require.Error(t, err)
	var se *StatusError
	require.ErrorAs(t, err, &se)
	assert.Equal(t, http.StatusForbidden, se.Code)
	assert.Zero(t, auth.refreshes.Load(), "a 403 is not a 401")
	auth.mu.Lock()
	defer auth.mu.Unlock()
	assert.Equal(t, [][]string{{challenge}}, auth.challenges)
	require.Len(t, auth.forbidden, 1)
	assert.Equal(t, "Bearer t", auth.forbidden[0].Header.Get("Authorization"), "the request as it was sent, with its credential")
}

func TestAuthAndHeaderExcludeEachOther(t *testing.T) {
	_, err := DialURL(context.Background(), "https://mcp.example/mcp", Options{
		Header: "Authorization", Value: "Bearer k", Auth: QueryAuth("key", "v"),
	})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "Bearer k")
}

func TestBearerAuthSendsTheSourcesToken(t *testing.T) {
	var auth string
	srv := newServer(t, &auth)
	c := dialTest(t, srv, Options{Auth: BearerAuth(func(context.Context) (string, time.Time, error) {
		return "tok", time.Time{}, nil
	})})
	_, err := c.Tools(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "Bearer tok", auth)

	// A source that fails stops the request before it is sent.
	sent := 0
	tr := authTransport{
		next: roundTripFunc(func(r *http.Request) (*http.Response, error) { sent++; return reply(r, http.StatusOK), nil }),
		auth: BearerAuth(func(context.Context) (string, time.Time, error) {
			return "", time.Time{}, errors.New("no token today")
		}),
		origin: "https://mcp.example:443",
	}
	body := &closeCounter{Reader: strings.NewReader("{}")}
	req, err := http.NewRequest(http.MethodPost, "https://mcp.example/mcp", body)
	require.NoError(t, err)
	_, err = tr.RoundTrip(req)
	var authErr *AuthError
	require.ErrorAs(t, err, &authErr)
	assert.ErrorContains(t, authErr.Err, "no token today")
	assert.NotContains(t, err.Error(), "no token today", "the cause is not in the text")
	assert.Zero(t, sent)
	assert.EqualValues(t, 1, body.closed.Load(), "the body is closed, as RoundTrip must")
}

type closeCounter struct {
	io.Reader
	closed atomic.Int32
}

func (c *closeCounter) Close() error { c.closed.Add(1); return nil }

func TestCachedTokenSource(t *testing.T) {
	base := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	now := base
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	set := func(at time.Time) { mu.Lock(); now = at; mu.Unlock() }

	var fetches atomic.Int32
	src := Cached(func(context.Context) (string, time.Time, error) {
		n := fetches.Add(1)
		time.Sleep(20 * time.Millisecond)
		return fmt.Sprintf("t%d", n), base.Add(10 * time.Minute), nil
	}, clock)

	var wg sync.WaitGroup
	tokens := make([]string, 100)
	errs := make([]error, 100)
	for i := range tokens {
		wg.Go(func() { tokens[i], _, errs[i] = src(context.Background()) })
	}
	wg.Wait()
	assert.EqualValues(t, 1, fetches.Load(), "one fetch for 100 callers")
	for i := range tokens {
		require.NoError(t, errs[i])
		assert.Equal(t, "t1", tokens[i])
	}

	set(base.Add(9 * time.Minute)) // a minute left: still good
	tok, _, err := src(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "t1", tok)
	assert.EqualValues(t, 1, fetches.Load())

	set(base.Add(9*time.Minute + time.Second)) // less than a minute left
	tok, _, err = src(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "t2", tok)
	assert.EqualValues(t, 2, fetches.Load())

	t.Run("a zero expiry is kept", func(t *testing.T) {
		var n atomic.Int32
		src := Cached(func(context.Context) (string, time.Time, error) {
			n.Add(1)
			return "forever", time.Time{}, nil
		}, clock)
		for _, at := range []time.Time{base, base.Add(24 * time.Hour), base.Add(365 * 24 * time.Hour)} {
			set(at)
			tok, _, err := src(context.Background())
			require.NoError(t, err)
			assert.Equal(t, "forever", tok)
		}
		assert.EqualValues(t, 1, n.Load())
	})

	t.Run("an error is not kept", func(t *testing.T) {
		var n atomic.Int32
		src := Cached(func(context.Context) (string, time.Time, error) {
			if n.Add(1) == 1 {
				return "", time.Time{}, errors.New("not yet")
			}
			return "now", time.Time{}, nil
		}, clock)
		_, _, err := src(context.Background())
		require.ErrorContains(t, err, "not yet")
		tok, _, err := src(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "now", tok)
		assert.EqualValues(t, 2, n.Load())
	})

	t.Run("a caller waiting for a fetch stops with its context", func(t *testing.T) {
		release := make(chan struct{})
		started := make(chan struct{})
		src := Cached(func(context.Context) (string, time.Time, error) {
			close(started)
			<-release
			return "slow", time.Time{}, nil
		}, clock)
		done := make(chan string)
		go func() {
			tok, _, _ := src(context.Background())
			done <- tok
		}()
		<-started
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, _, err := src(ctx)
		require.ErrorIs(t, err, context.Canceled)
		close(release)
		assert.Equal(t, "slow", <-done)
	})
}

func TestAddedParamsComparesDecodedValues(t *testing.T) {
	for _, c := range []struct {
		before, authorized string
		want               []string
	}{
		{"b=x+y&a=1", "a=1&b=x%20y", nil},
		{"d=p/q&e=u@h:1", "d=p%2Fq&e=u%40h%3A1", nil},
		{"c=p%2Fq&c=o", "c=o&c=p%2Fq", nil},
		{"k%65y=v", "key=v", nil},
		{"a=1", "a=1&key=v", []string{"key"}},
		{"a=1&key=old", "a=1&key=v", []string{"key"}},
		{"c=o", "c=o&c=p", []string{"c"}},
		{"c=o&c=p", "c=o", []string{"c"}},
		{"b=x+y", "b=x%2By", []string{"b"}},
		// A value that does not decode cannot be compared: it is taken out.
		{"a=%zz", "a=%zz&key=v", []string{"a", "key"}},
		{"a=1", "a=%zz", []string{"a"}},
		{"%zz=1", "%zz=1&key=v", []string{"%zz", "key"}},
	} {
		assert.ElementsMatch(t, c.want, addedParams(c.before, c.authorized), "%q -> %q", c.before, c.authorized)
	}
}

// watchedBody records whether its answer was closed.
type watchedBody struct {
	io.Reader
	closed *atomic.Bool
}

func (b watchedBody) Close() error { b.closed.Store(true); return nil }

// closedFirst is a tokenAuth whose Unauthorized notes whether the 401's
// body was closed by then.
type closedFirst struct {
	*tokenAuth
	closed    *atomic.Bool
	whenAsked atomic.Bool
	wasClosed atomic.Bool
}

func (c *closedFirst) Unauthorized(ctx context.Context, refused *http.Request) error {
	c.whenAsked.Store(true)
	c.wasClosed.Store(c.closed.Load())
	return c.tokenAuth.Unauthorized(ctx, refused)
}

// The 401 is read and closed before Unauthorized runs, so its connection
// is not held while the credential is renewed; when the renewal fails the
// 401, body included, is still the answer.
func TestThe401IsClosedBeforeTheRefresh(t *testing.T) {
	for _, fail := range []error{nil, errors.New("the refresh failed")} {
		var closed atomic.Bool
		auth := &closedFirst{tokenAuth: &tokenAuth{token: "old", next: "new", fail: fail}, closed: &closed}
		sent := 0
		tr := authTransport{
			next: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				sent++
				_, _ = io.Copy(io.Discard, r.Body)
				_ = r.Body.Close()
				if sent > 1 {
					return reply(r, http.StatusOK), nil
				}
				resp := reply(r, http.StatusUnauthorized)
				resp.Body = watchedBody{Reader: strings.NewReader("no"), closed: &closed}
				return resp, nil
			}),
			auth:   auth,
			origin: "https://mcp.example:443",
		}
		req, err := http.NewRequest(http.MethodPost, "https://mcp.example/mcp", strings.NewReader(`{}`))
		require.NoError(t, err)
		resp, err := tr.RoundTrip(req)
		require.NoError(t, err)
		require.True(t, auth.whenAsked.Load())
		assert.True(t, auth.wasClosed.Load(), "the 401 was closed before Unauthorized (fail: %v)", fail)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		_ = resp.Body.Close()
		if fail == nil {
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, 2, sent)
			continue
		}
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
		assert.Equal(t, 1, sent)
		assert.Equal(t, "no", string(body), "the 401's body is still the answer's")
	}
}
