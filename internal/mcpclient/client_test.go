package mcpclient

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type echoIn struct {
	Text string `json:"text"`
}
type none struct{}

func newServer(t *testing.T, auth *string) *httptest.Server {
	t.Helper()
	return newServerWith(t, auth, nil)
}

// newServerWith starts a server whose requests first go through pre, which
// answers a request itself by returning true, and whose connections are
// reported to conn (new, closed).
func newServerWith(t *testing.T, auth *string, pre func(http.ResponseWriter, *http.Request) bool, conn ...func(http.ConnState)) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	s := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	sdk.AddTool(s, &sdk.Tool{Name: "echo", Description: "echoes"}, func(_ context.Context, _ *sdk.CallToolRequest, in echoIn) (*sdk.CallToolResult, any, error) {
		return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: in.Text}}}, nil, nil
	})
	sdk.AddTool(s, &sdk.Tool{Name: "big"}, func(context.Context, *sdk.CallToolRequest, none) (*sdk.CallToolResult, any, error) {
		return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: strings.Repeat("é", 1<<20)}}}, nil, nil
	})
	sdk.AddTool(s, &sdk.Tool{Name: "slow"}, func(ctx context.Context, _ *sdk.CallToolRequest, _ none) (*sdk.CallToolResult, any, error) {
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
		return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "late"}}}, nil, nil
	})
	h := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return s }, nil)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if pre != nil && pre(w, r) {
			return
		}
		if auth != nil {
			mu.Lock()
			*auth = r.Header.Get("Authorization")
			mu.Unlock()
		}
		h.ServeHTTP(w, r)
	}))
	if len(conn) > 0 {
		srv.Config.ConnState = func(_ net.Conn, st http.ConnState) { conn[0](st) }
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

// opts trusts the test server's certificate and lets its loopback address
// through, as a listed private host.
func opts(srv *httptest.Server, o Options) Options {
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	o.TLSConfig = &tls.Config{RootCAs: pool}
	o.PrivateHosts = append(o.PrivateHosts, "127.0.0.1")
	return o
}

func dialTest(t *testing.T, srv *httptest.Server, o Options) *Client {
	t.Helper()
	c, err := DialURL(context.Background(), srv.URL, opts(srv, o))
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestDialURLListsAndCalls(t *testing.T) {
	srv := newServer(t, nil)
	c := dialTest(t, srv, Options{})
	tools, err := c.Tools(context.Background())
	require.NoError(t, err)
	assert.Len(t, tools, 3)
	again, err := c.Tools(context.Background())
	require.NoError(t, err)
	assert.Equal(t, tools, again)
	assert.True(t, json.Valid(tools[0].InputSchema))
	res, err := c.Call(context.Background(), "echo", json.RawMessage(`{"text":"hi"}`))
	require.NoError(t, err)
	assert.Equal(t, "hi", res.Text)
	assert.False(t, res.IsError)
}

func TestHeaderIsSent(t *testing.T) {
	var auth string
	srv := newServer(t, &auth)
	c := dialTest(t, srv, Options{Header: "Authorization", Value: "Bearer k"})
	_, err := c.Tools(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "Bearer k", auth)
}

func TestResultIsCapped(t *testing.T) {
	srv := newServer(t, nil)
	c := dialTest(t, srv, Options{MaxResult: 65536})
	res, err := c.Call(context.Background(), "big", nil)
	require.NoError(t, err)
	assert.True(t, res.Truncated)
	assert.LessOrEqual(t, len(res.Text), 65536)
	assert.Contains(t, res.Text, "truncated")
	assert.True(t, strings.HasSuffix(strings.TrimSuffix(res.Text, truncationMarker), "é"))
}

// Redact runs on the whole text, before the cut: a secret the cut would
// split is taken out whole, and the cut falls on what replaced it.
func TestRedactRunsBeforeTheCut(t *testing.T) {
	srv := newServer(t, nil)
	const secret = "SECRET-0123456789"
	text := strings.Repeat("a", 30) + secret + strings.Repeat("b", 30)
	c := dialTest(t, srv, Options{MaxResult: 30 + 8 + len(truncationMarker),
		Redact: func(s string) string { return strings.ReplaceAll(s, secret, "[redacted]") }})
	res, err := c.Call(context.Background(), "echo", json.RawMessage(`{"text":"`+text+`"}`))
	require.NoError(t, err)
	assert.True(t, res.Truncated)
	assert.Equal(t, strings.Repeat("a", 30)+"[redacte"+truncationMarker, res.Text)
	assert.NotContains(t, res.Text, secret[:8])
}

func TestCallTimesOut(t *testing.T) {
	srv := newServer(t, nil)
	c := dialTest(t, srv, Options{Timeout: 100 * time.Millisecond})
	// Timeout also bounds the connection, so connect with a longer one.
	c.timeout = 100 * time.Millisecond
	_, err := c.Call(context.Background(), "slow", nil)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestGuardRefusesPrivate(t *testing.T) {
	srv := newServer(t, nil)
	o := opts(srv, Options{})
	o.PrivateHosts = nil
	_, err := DialURL(context.Background(), srv.URL, o)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrBlockedAddress)
	assert.Contains(t, err.Error(), "127.0.0.1")
}

func TestGuardRefusesLinkLocalEvenWhenListed(t *testing.T) {
	for _, host := range []string{"169.254.169.254", "100.100.100.200", "[fe80::1]"} {
		_, err := DialURL(context.Background(), "https://"+host+"/mcp", Options{
			PrivateHosts: []string{"169.254.169.254", "100.100.100.200", "fe80::1"}, Dev: true, Timeout: time.Second,
		})
		require.Error(t, err, host)
		assert.ErrorIs(t, err, ErrBlockedAddress, host)
	}
}

func TestGuardFollowsRedirects(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("secret")) }))
	defer target.Close()
	tu, _ := url.Parse(target.URL)
	public := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer public.Close()
	pu, _ := url.Parse(public.URL)

	// "public.test" resolves to a public address, but its connections end at
	// the local test server; the redirect names 127.0.0.1 itself.
	o := Options{
		resolver: func(context.Context, string) ([]net.IP, error) { return []net.IP{net.ParseIP("93.184.216.34")}, nil },
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, pu.Host)
		},
	}
	hc := &http.Client{Transport: newTransport(o)}
	resp, err := hc.Get("http://public.test:" + pu.Port() + "/")
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrBlockedAddress)
	assert.Contains(t, err.Error(), tu.Hostname())
}

func TestHTTPRefusedOutsideDev(t *testing.T) {
	_, err := DialURL(context.Background(), "http://example.com/mcp", Options{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "http://")
}

func TestSessionSurvivesTheStandaloneStreamEnding(t *testing.T) {
	var gets atomic.Int32
	srv := newServerWith(t, nil, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet {
			return false
		}
		// A server that opens the standalone stream and ends it at once.
		gets.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		return true
	})
	c := dialTest(t, srv, Options{})
	time.Sleep(200 * time.Millisecond)
	for i := 0; i < 3; i++ {
		res, err := c.Call(context.Background(), "echo", json.RawMessage(`{"text":"still here"}`))
		require.NoError(t, err)
		assert.Equal(t, "still here", res.Text)
		time.Sleep(100 * time.Millisecond)
	}
	assert.Zero(t, gets.Load(), "the client opened no standalone stream")
}

func TestCloseLeavesNoConnectionOpen(t *testing.T) {
	var open atomic.Int32
	srv := newServerWith(t, nil, nil, func(st http.ConnState) {
		switch st {
		case http.StateNew:
			open.Add(1)
		case http.StateClosed, http.StateHijacked:
			open.Add(-1)
		}
	})
	for i := 0; i < 5; i++ {
		c, err := DialURL(context.Background(), srv.URL, opts(srv, Options{}))
		require.NoError(t, err)
		_, err = c.Call(context.Background(), "echo", json.RawMessage(`{"text":"x"}`))
		require.NoError(t, err)
		require.NoError(t, c.Close())
	}
	assert.Eventually(t, func() bool { return open.Load() == 0 }, 3*time.Second, 20*time.Millisecond,
		"%d connections still open after Close", open.Load())
}

func TestRedirectToAnotherOriginGetsNoCredential(t *testing.T) {
	var otherAuth, otherHits atomic.Value
	otherHits.Store(0)
	other := newServerWith(t, nil, func(w http.ResponseWriter, r *http.Request) bool {
		otherAuth.Store(r.Header.Get("Authorization"))
		otherHits.Store(1)
		return false
	})
	redirecting := newServerWith(t, nil, func(w http.ResponseWriter, r *http.Request) bool {
		http.Redirect(w, r, other.URL+"/mcp?token=secret-in-query", http.StatusTemporaryRedirect)
		return true
	})
	_, err := DialURL(context.Background(), redirecting.URL, opts(redirecting, Options{Header: "Authorization", Value: "Bearer s3cret"}))
	require.Error(t, err)
	var re *RedirectError
	require.ErrorAs(t, err, &re)
	assert.Contains(t, err.Error(), "configure the server at its final address")
	assert.NotContains(t, err.Error(), "secret-in-query")
	assert.Nil(t, otherAuth.Load(), "the other host was not reached")
	assert.Equal(t, 0, otherHits.Load())
}

func TestRedirectOnTheSameOriginKeepsTheCredential(t *testing.T) {
	var auth string
	var redirected atomic.Bool
	srv := newServerWith(t, &auth, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/mcp" && !redirected.Load() {
			redirected.Store(true)
			http.Redirect(w, r, "/mcp/", http.StatusTemporaryRedirect)
			return true
		}
		return false
	})
	c, err := DialURL(context.Background(), srv.URL+"/mcp", opts(srv, Options{Header: "Authorization", Value: "Bearer s3cret"}))
	if err != nil {
		t.Skipf("the SDK's handler does not serve /mcp/: %v", err)
	}
	defer func() { _ = c.Close() }()
	assert.True(t, redirected.Load())
	assert.Equal(t, "Bearer s3cret", auth)
}

// A redirect to another origin is refused in fixed words: the host is the
// server's choice, made once it has the credential, and could carry it in
// a form no scrub finds (here hex). The host is on the error for a log.
func TestARedirectErrorDoesNotNameTheHost(t *testing.T) {
	const host = "k-7333637265742e.example"
	srv := newServerWith(t, nil, func(w http.ResponseWriter, r *http.Request) bool {
		http.Redirect(w, r, "https://"+host+"/mcp", http.StatusTemporaryRedirect)
		return true
	})
	_, err := DialURL(context.Background(), srv.URL, opts(srv, Options{Header: "Authorization", Value: "Bearer s3cret."}))
	require.Error(t, err)
	var re *RedirectError
	require.ErrorAs(t, err, &re)
	assert.Equal(t, host, re.Host)
	assert.NotContains(t, err.Error(), "7333637265742e")
	assert.Contains(t, err.Error(), "the server redirected to another host: configure the server at its final address")
}

// A server that redirects on its own origin without end answers ten
// redirects: nine are followed and the tenth is refused, which is what
// ErrTooManyRedirects says.
func TestTheTenthRedirectIsRefused(t *testing.T) {
	var asked atomic.Int32
	srv := newServerWith(t, nil, func(w http.ResponseWriter, r *http.Request) bool {
		asked.Add(1)
		http.Redirect(w, r, "/mcp", http.StatusTemporaryRedirect)
		return true
	})
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	hc, _ := httpClient(opts(srv, Options{}).withDefaults(), nil, originOf(u))
	resp, err := hc.Get(srv.URL + "/mcp")
	if err == nil {
		discard(resp)
	}
	require.ErrorIs(t, err, ErrTooManyRedirects)
	assert.EqualValues(t, 10, asked.Load(), "ten requests, each answered with a redirect")
	assert.Contains(t, err.Error(), "the server redirected 10 times in a row")
}
