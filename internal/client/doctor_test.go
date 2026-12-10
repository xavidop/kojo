package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Doctor's probe builds a sandbox, which took 105 seconds on a first run with
// Docker Sandboxes. The client's timeout for an ordinary call would end it
// before the server answers.
func TestDoctorOutlivesTheCallTimeout(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.RequestURI())
		time.Sleep(300 * time.Millisecond)
		_, _ = w.Write([]byte(`{"ok":true,"checks":[]}`))
	}))
	t.Cleanup(srv.Close)

	c, err := New(srv.URL, "t")
	require.NoError(t, err)
	c.http.Timeout = 50 * time.Millisecond

	raw, err := c.Doctor(context.Background(), false)
	require.NoError(t, err, "doctor is not bound by the timeout of an ordinary call")
	assert.JSONEq(t, `{"ok":true,"checks":[]}`, string(raw))

	_, err = c.Doctor(context.Background(), true)
	require.NoError(t, err)
	// The MCP server's kojo_doctor tool passes the API through with Call.
	_, err = c.Call(context.Background(), http.MethodGet, "/doctor", nil, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"/api/v1/doctor", "/api/v1/doctor?skip_probe=1", "/api/v1/doctor"}, seen)

	_, err = c.Call(context.Background(), http.MethodGet, "/sessions", nil, nil)
	require.Error(t, err, "every other call keeps its timeout")
}

// The caller's context still ends a doctor call.
func TestDoctorStopsWithItsContext(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })

	c, err := New(srv.URL, "t")
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err = c.Doctor(ctx, false)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}
