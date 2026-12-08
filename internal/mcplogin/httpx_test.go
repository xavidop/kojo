package mcplogin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	"github.com/xavidop/kojo/internal/config"
)

func TestAnswerCode(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
	}{
		{name: "a code", body: `{"error":"invalid_grant","error_description":"marker"}`, want: "invalid_grant"},
		{name: "40 characters", body: `{"error":"` + strings.Repeat("a", 40) + `"}`, want: strings.Repeat("a", 40)},
		{name: "41 characters", body: `{"error":"` + strings.Repeat("a", 41) + `"}`},
		{name: "a space", body: `{"error":"invalid grant"}`},
		{name: "an upper-case letter", body: `{"error":"Invalid_grant"}`},
		{name: "a digit", body: `{"error":"error_1"}`},
		{name: "empty", body: `{"error":""}`},
		{name: "not a string", body: `{"error":3}`},
		{name: "another member's case", body: `{"ERROR":"invalid_grant"}`},
		{name: "no member", body: `{"error_description":"invalid_grant"}`},
		{name: "not an object", body: `["invalid_grant"]`},
		{name: "not JSON", body: `error=invalid_grant`},
		{name: "nothing", body: ``},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, answerCode([]byte(tc.body)))
		})
	}
}

func TestRetrieveErrorNeverQuotesTheBody(t *testing.T) {
	const marker = "marker-0a7d"
	re := &oauth2.RetrieveError{
		Response:         &http.Response{StatusCode: http.StatusBadRequest},
		Body:             []byte(`{"error":"invalid_grant","error_description":"` + marker + `"}`),
		ErrorCode:        "invalid_grant",
		ErrorDescription: marker,
	}
	require.Contains(t, re.Error(), marker, "the error's own text quotes the body")

	status, code := retrieveError(fmt.Errorf("exchange: %w", re))
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Equal(t, "invalid_grant", code)

	status, code = retrieveError(&oauth2.RetrieveError{
		Response: &http.Response{StatusCode: http.StatusBadGateway},
		Body:     []byte("<html>" + marker + "</html>"),
	})
	assert.Equal(t, http.StatusBadGateway, status)
	assert.Empty(t, code)

	// A code the body gives that is not one is left out, whatever the
	// error's parsed ErrorCode says.
	status, code = retrieveError(&oauth2.RetrieveError{
		Response:  &http.Response{StatusCode: http.StatusBadRequest},
		Body:      []byte(`{"error":"` + marker + `"}`),
		ErrorCode: marker,
	})
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Empty(t, code)

	status, code = retrieveError(errors.New(marker))
	assert.Zero(t, status)
	assert.Empty(t, code)

	status, code = retrieveError(&oauth2.RetrieveError{Body: []byte(`{"error":"invalid_client"}`)})
	assert.Zero(t, status, "no response, no status")
	assert.Equal(t, "invalid_client", code)
}

func TestTokenClientBoundsTheAnswer(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := maxAnswer
		if r.URL.Path == "/over" {
			n++
		}
		_, _ = io.WriteString(w, strings.Repeat("x", n))
	}))
	t.Cleanup(ts.Close)
	r, _ := devResolver(Deps{})
	srv := oauthEntry(ts.URL+"/mcp", config.MCPOAuth{})

	read := func(c *http.Client, path string) (int, error) {
		resp, err := c.Get(ts.URL + path)
		if err != nil {
			return 0, err
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		return len(b), err
	}
	n, err := read(r.tokenClient(srv), "/at")
	require.NoError(t, err)
	assert.Equal(t, maxAnswer, n)

	_, err = read(r.tokenClient(srv), "/over")
	assert.ErrorIs(t, err, errAnswerTooLarge)

	n, err = read(r.metaClient(srv), "/over")
	require.NoError(t, err, "metadata is bounded by the SDK's readers, not here")
	assert.Equal(t, maxAnswer+1, n)
}

func TestFlowClients(t *testing.T) {
	var (
		mu      sync.Mutex
		cookies []string
	)
	seen := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := cookies
		cookies = nil
		return out
	}
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("the other origin was asked for %s", r.URL.Path)
	}))
	t.Cleanup(other.Close)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		cookies = append(cookies, r.Header.Get("Cookie"))
		mu.Unlock()
		switch r.URL.Path {
		case "/moved":
			http.SetCookie(w, &http.Cookie{Name: "c", Value: "v"})
			http.Redirect(w, r, "/here", http.StatusTemporaryRedirect)
		case "/away":
			http.Redirect(w, r, other.URL+"/there", http.StatusTemporaryRedirect)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusTemporaryRedirect)
		default:
			_, _ = io.WriteString(w, "ok")
		}
	}))
	t.Cleanup(ts.Close)
	r, _ := devResolver(Deps{})
	srv := oauthEntry(ts.URL+"/mcp", config.MCPOAuth{})

	for name, c := range map[string]*http.Client{"meta": r.metaClient(srv), "token": r.tokenClient(srv)} {
		t.Run(name, func(t *testing.T) {
			seen()
			resp, err := c.Get(ts.URL + "/moved")
			require.NoError(t, err, "a redirect on the same origin is followed")
			_ = resp.Body.Close()
			assert.Equal(t, []string{"", ""}, seen(), "no cookie jar")

			resp, err = c.Get(ts.URL + "/away")
			if resp != nil {
				_ = resp.Body.Close()
			}
			assert.ErrorIs(t, err, errCrossOrigin)
			var ue *url.Error
			require.ErrorAs(t, err, &ue)

			resp, err = c.Get(ts.URL + "/loop")
			if resp != nil {
				_ = resp.Body.Close()
			}
			assert.ErrorIs(t, err, errTooManyRedirects)
			assert.Equal(t, 15*time.Second, (&Resolver{}).flowTimeout())
			assert.Equal(t, r.timeout, c.Timeout)
			assert.Nil(t, c.Jar)
		})
	}
}

// lateTransport fails every request with err once the request's context is
// done, as net/http's transport does when the client's own timer ends a
// request: then its error is "request canceled", not the context's.
type lateTransport struct{ err error }

func (t lateTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	<-req.Context().Done()
	return nil, t.err
}

func TestATimeoutIsToldWhicheverErrorEndsIt(t *testing.T) {
	ctx := context.Background()
	r, log := testResolver(Deps{})
	for _, err := range []error{errors.New("net/http: request canceled"), context.Canceled, context.DeadlineExceeded} {
		c, a := noting(&http.Client{Transport: lateTransport{err}, CheckRedirect: sameOriginRedirects, Timeout: 50 * time.Millisecond}, 0)
		req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, "https://auth.example/x", nil)
		require.NoError(t, rerr)
		_, derr := c.Do(req)
		require.Error(t, derr)
		got := r.failed(ctx, "tracker", "reading the metadata", "auth.example", a)
		assert.Equal(t, Upstream, KindOf(got), err)
		assert.Contains(t, Message(got), "did not answer in time", err)
	}
	assert.Contains(t, log.String(), "server=tracker")

	// A failure before the deadline is not one.
	c, a := noting(&http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("dial tcp: connection refused")
	}), CheckRedirect: sameOriginRedirects, Timeout: time.Minute}, 0)
	_, err := c.Get("https://auth.example/x")
	require.Error(t, err)
	assert.Contains(t, Message(r.failed(ctx, "tracker", "reading the metadata", "auth.example", a)), "could not be reached")
}

func TestUnanswered(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		err   error
		kind  Kind
		words string
	}{
		{&url.Error{Op: "Get", URL: "https://x.example/?q=marker", Err: errCrossOrigin}, Refused, "another origin"},
		{errTooManyRedirects, Upstream, "10 times"},
		{fmt.Errorf("read: %w", errAnswerTooLarge), Upstream, "64 KiB"},
		{ctx.Err(), Upstream, "cancelled"},
		{context.DeadlineExceeded, Upstream, "in time"},
		{errors.New("dial tcp: marker"), Upstream, "could not be reached"},
	} {
		kind, words := unanswered(tc.err)
		assert.Equal(t, tc.kind, kind, tc.words)
		assert.Contains(t, words, tc.words)
		assert.NotContains(t, words, "marker")
	}
}
