package app_test

import (
	"bufio"
	"context"
	"encoding/base64"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/app"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
)

// TestAProxyDenialIsAuditedUnderTheEscapedName: the embedded kojo-proxy
// gives each refusal to proxyAudit, whose proxy.deny entry names the
// sandbox the decision records. A request that does not authenticate
// claims a name in Proxy-Authorization, and one that is not printable
// ASCII (U+202E turns the rest of a line around, ESC starts a terminal
// sequence) is the actor escaped, as the decision has it; a printable one
// is the actor as it is. Nothing is dialled: no request authenticates.
func TestAProxyDenialIsAuditedUnderTheEscapedName(t *testing.T) {
	ctx := context.Background()
	st := memory.New()
	log := slog.New(slog.DiscardHandler)
	a := &app.App{Store: st, Log: log}
	srv, err := app.NewProxy(&config.Boot{}, log, prometheus.NewRegistry(), a.ProxyAudit)
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close() })
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	for _, c := range []struct{ claimed, actor string }{
		{"sb\u202e1", "sandbox:sb%E2%80%AE1"},
		{"sb 1\x1b[2J", "sandbox:sb%201%1B[2J"},
		{"sb\u0130", "sandbox:sb%C4%B0"},
		{"not sb1", "sandbox:not sb1"},
	} {
		conn, err := net.Dial("tcp", ts.Listener.Addr().String())
		require.NoError(t, err)
		_, err = io.WriteString(conn, "GET http://refused.example/x HTTP/1.1\r\nHost: kojo-proxy.test\r\n"+
			"Proxy-Authorization: Basic "+base64.StdEncoding.EncodeToString([]byte(c.claimed+":tok"))+"\r\n\r\n")
		require.NoError(t, err)
		resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodGet})
		require.NoError(t, err)
		_ = resp.Body.Close()
		_ = conn.Close()
		assert.Equal(t, http.StatusProxyAuthRequired, resp.StatusCode, "%q", c.claimed)
		// proxyAudit writes behind the decision.
		assert.Eventually(t, func() bool {
			entries, err := st.ListAudit(ctx, store.AuditFilter{Action: "proxy.deny"})
			return err == nil && slices.ContainsFunc(entries, func(e store.AuditEntry) bool { return e.Actor == c.actor })
		}, 5*time.Second, 5*time.Millisecond, "the proxy.deny entry of %q has the actor %q", c.claimed, c.actor)
	}
	entries, err := st.ListAudit(ctx, store.AuditFilter{Action: "proxy.deny"})
	require.NoError(t, err)
	assert.Len(t, entries, 4)
	for _, e := range entries {
		for _, b := range []byte(e.Actor) {
			assert.True(t, b >= ' ' && b <= '~', "the actor %q holds a byte that is not printable ASCII", e.Actor)
		}
	}
}
