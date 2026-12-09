package mcpclient

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A url server's host is written in ASCII: one with a byte outside ASCII or
// a '%' is refused before anything is resolved or dialled. net/http would
// dial what IDNA makes of it (evil.kojo-cİ.example is
// evil.xn--kojo-ci-die.example), a name the configuration does not hold.
func TestDialURLRefusesAHostOutsideASCII(t *testing.T) {
	var mu sync.Mutex
	var resolved []string
	record := func(_ context.Context, host string) ([]net.IP, error) {
		mu.Lock()
		resolved = append(resolved, host)
		mu.Unlock()
		return nil, &net.DNSError{Err: "the test resolves nothing", Name: host, IsNotFound: true}
	}
	for _, raw := range []string{
		"https://evil.kojo-c%C4%B0.example/mcp",
		"https://evil.kojo-cİ.example/mcp",
		"https://evil.kojo-%E2%84%AAi.example:8443/mcp",
		"https://a%25b.kojo-ci.example/mcp",
	} {
		_, err := DialURL(context.Background(), raw, Options{Header: "Authorization", Value: "Bearer s3cret", resolver: record})
		require.Error(t, err, raw)
		assert.Contains(t, err.Error(), "write an internationalized name in its xn-- form", raw)
		assert.NotContains(t, err.Error(), "s3cret")
	}
	mu.Lock()
	defer mu.Unlock()
	assert.Empty(t, resolved, "nothing was resolved or dialled")
}

// The origin a credential is kept to compares hosts by their ASCII letters'
// case only: a request or a redirect to a host that differs in a byte
// outside ASCII is another origin, and gets no credential.
func TestOriginComparesASCIICaseOnly(t *testing.T) {
	parse := func(raw string) *url.URL {
		u, err := url.Parse(raw)
		require.NoError(t, err)
		return u
	}
	base := originOf(parse("https://MCP.kojo-ci.example/mcp"))
	assert.Equal(t, "https://mcp.kojo-ci.example:443", base)
	assert.Equal(t, base, originOf(parse("HTTPS://mcp.KOJO-CI.example:443/x")))
	for _, raw := range []string{
		"https://mcp.kojo-c%C4%B0.example/mcp",
		"https://mcp.kojo-cİ.example/mcp",
	} {
		assert.NotEqual(t, base, originOf(parse(raw)), raw)
	}
	ki := originOf(parse("https://mcp.kojo-ki.example/mcp"))
	assert.NotEqual(t, ki, originOf(parse("https://mcp.kojo-%E2%84%AAi.example/mcp")))

	var seen []string
	next := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		seen = append(seen, r.Header.Get("Authorization"))
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: r}, nil
	})
	at := authTransport{next: next, auth: HeaderAuth("Authorization", "Bearer s3cret"), origin: base}
	for _, raw := range []string{"https://mcp.kojo-c%C4%B0.example/mcp", "https://mcp.kojo-ci.example/mcp"} {
		req, err := http.NewRequest(http.MethodPost, raw, http.NoBody)
		require.NoError(t, err)
		resp, err := at.RoundTrip(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
	}
	assert.Equal(t, []string{"", "Bearer s3cret"}, seen, "the credential goes to the configured origin only")
}
