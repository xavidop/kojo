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
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if auth != nil {
			mu.Lock()
			*auth = r.Header.Get("Authorization")
			mu.Unlock()
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// opts trusts the test server's certificate and lets its loopback address
// through, as a listed private host.
func opts(srv *httptest.Server, o Options) Options {
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	o.tlsConfig = &tls.Config{RootCAs: pool}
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
		dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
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

func TestPublicIP(t *testing.T) {
	for _, s := range []string{"127.0.0.1", "10.0.0.1", "172.16.0.1", "192.168.1.1", "100.64.0.1", "fd00::1", "::1", "0.0.0.0", "64:ff9b::7f00:1"} {
		assert.False(t, publicIP(net.ParseIP(s)), s)
	}
	for _, s := range []string{"93.184.216.34", "2606:4700::1111"} {
		assert.True(t, publicIP(net.ParseIP(s)), s)
	}
	assert.True(t, matchHost("*.corp.example", "mcp.corp.example"))
	assert.False(t, matchHost("*.corp.example", "corp.example"))
}
