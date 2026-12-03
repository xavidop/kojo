package app_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// freeAddr returns a loopback address with a port nothing listens on.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	return addr
}

func TestServeMetricsOnTheirOwnPort(t *testing.T) {
	a, _, _ := newApp(t)
	a.Boot.Server.Listen = freeAddr(t)
	a.Boot.Server.MetricsListen = freeAddr(t)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Serve(ctx) }()

	get := func(url string) (int, string) {
		resp, err := http.Get(url) //nolint:gosec,noctx // a test server on loopback
		if err != nil {
			return 0, ""
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	metricsURL := "http://" + a.Boot.Server.MetricsListen + "/metrics"
	require.Eventually(t, func() bool { code, _ := get(metricsURL); return code == http.StatusOK }, 10*time.Second, 50*time.Millisecond)

	_, body := get(metricsURL)
	assert.Contains(t, body, "kojo_pull_requests_merged_total") // a plain counter, present before anything happened
	code, _ := get("http://" + a.Boot.Server.Listen + "/metrics")
	assert.Equal(t, http.StatusNotFound, code, "the main port does not serve metrics")
	code, _ = get("http://" + a.Boot.Server.Listen + "/healthz")
	assert.Equal(t, http.StatusOK, code)
	code, _ = get("http://" + a.Boot.Server.MetricsListen + "/healthz")
	assert.Equal(t, http.StatusNotFound, code, "the metrics port serves metrics only")

	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("Serve did not return after its context ended")
	}
}

func TestServeMetricsOff(t *testing.T) {
	a, _, _ := newApp(t)
	a.Boot.Server.Listen = freeAddr(t)
	a.Boot.Server.MetricsListen = "off"

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Serve(ctx) }()
	require.Eventually(t, func() bool {
		resp, err := http.Get("http://" + a.Boot.Server.Listen + "/healthz") //nolint:gosec,noctx // a test server on loopback
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 10*time.Second, 50*time.Millisecond)
	cancel()
	assert.NoError(t, <-done)
}
