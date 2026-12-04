package app_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/app"
)

// startSlowDelivery opens a connection to the server and sends a delivery
// to path that announces a body it never finishes sending. The connection
// is closed before the server, whose Close waits for its requests.
func startSlowDelivery(t *testing.T, srv *httptest.Server, path string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: kojo.test\r\nContent-Type: application/json\r\nContent-Length: 1000\r\n\r\n{\"action\":", path)
	require.NoError(t, err)
	return conn
}

// TestSlowDeliveryIsCutOff: anyone can open a webhook or chat route and send
// its body a byte at a time. The server has no read timeout (it would cut
// MCP and the API short), so these routes set their own: a body that is not
// all there in time is cut off and the connection closed.
func TestSlowDeliveryIsCutOff(t *testing.T) {
	app.SetInboundLimits(t, 200*time.Millisecond, 64)
	a, _, _ := newApp(t)
	routes := everySurface(t, a)
	h, err := a.Handler(context.Background())
	require.NoError(t, err)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	for path := range routes {
		conn := startSlowDelivery(t, srv, path)
		start := time.Now()
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
		_, err := io.ReadAll(conn)
		assert.NoError(t, err, "%s: the server closes the connection of a body that does not arrive", path)
		assert.Less(t, time.Since(start), 2*time.Second, path)
		_ = conn.Close()
	}
}

// TestDeliveriesOverTheCapAreRefused: while as many deliveries as the cap
// are being read or handled, every webhook and chat route answers 503 at
// once, which senders retry. The rest of the server is not behind the cap.
func TestDeliveriesOverTheCapAreRefused(t *testing.T) {
	app.SetInboundLimits(t, 10*time.Second, 1)
	a, _, _ := newApp(t)
	routes := everySurface(t, a)
	h, err := a.Handler(context.Background())
	require.NoError(t, err)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	send := func(method, path string) *http.Response {
		req, err := http.NewRequestWithContext(context.Background(), method, srv.URL+path, strings.NewReader(`{}`))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := srv.Client().Do(req)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp
	}

	// One slow delivery holds the only slot.
	slow := startSlowDelivery(t, srv, "/webhooks/gitlab")
	require.Eventually(t, func() bool {
		return send(http.MethodPost, "/webhooks/github").StatusCode == http.StatusServiceUnavailable
	}, 5*time.Second, 20*time.Millisecond, "a delivery over the cap is refused")

	for path := range routes {
		start := time.Now()
		resp := send(http.MethodPost, path)
		assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, path)
		assert.NotEmpty(t, resp.Header.Get("Retry-After"), path)
		assert.Less(t, time.Since(start), time.Second, "%s is refused at once", path)
	}
	assert.Equal(t, http.StatusOK, send(http.MethodGet, "/healthz").StatusCode)
	assert.Equal(t, http.StatusUnauthorized, send(http.MethodPost, "/mcp").StatusCode)
	assert.Equal(t, http.StatusUnauthorized, send(http.MethodGet, "/api/v1/sessions").StatusCode)

	// Once the slow delivery is gone, its slot is free again.
	_ = slow.Close()
	require.Eventually(t, func() bool {
		return send(http.MethodPost, "/webhooks/github").StatusCode == http.StatusUnauthorized
	}, 5*time.Second, 20*time.Millisecond)
}
