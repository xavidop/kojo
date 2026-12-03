package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/sandbox"
)

// adminFixture serves a fixture's admin API and returns a Client for it. The
// admin API is the current Server's, so it follows f.restart.
func adminFixture(t *testing.T) (*fixture, *Client, string) {
	t.Helper()
	f := newFixture(t, func(o *Options) { o.AdminToken = "admin-secret" })
	admin := httptest.NewServer(http.HandlerFunc(f.serveAdmin))
	t.Cleanup(admin.Close)
	c, err := NewClient(ClientOptions{URL: admin.URL + "/", Token: "admin-secret"})
	require.NoError(t, err)
	return f, c, admin.URL
}

func TestAdminClientRoundTrip(t *testing.T) {
	f, c, _ := adminFixture(t)
	ctx := context.Background()
	up := f.newUpstream("api.forge.test", true)

	ep, err := c.Endpoint(ctx)
	require.NoError(t, err)
	assert.Equal(t, f.url, ep.URL)
	assert.Equal(t, f.srv.CA().CertPEM(), ep.CACertPEM)

	require.NoError(t, c.Set(ctx, Policy{
		SandboxID: "sb1", Token: "tok",
		EgressAllow: []string{"api.forge.test"},
		Credentials: []sandbox.HostCredential{bearerCredential("api.forge.test")},
	}))
	client := f.client("sb1", "tok", false)
	status, _ := get(t, client, up.URL, "Authorization", "Bearer "+testPlaceholder)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, "Bearer "+testSecret, up.last(t).Header.Get("Authorization"))

	// Replace: the host is gone from the allowlist.
	require.NoError(t, c.Set(ctx, Policy{SandboxID: "sb1", Token: "tok"}))
	code, _ := f.rawConnect("api.forge.test:"+up.Port, "sb1", "tok")
	assert.Equal(t, http.StatusForbidden, code)

	require.NoError(t, c.Delete(ctx, "sb1"))
	code, _ = f.rawConnect("api.forge.test:"+up.Port, "sb1", "tok")
	assert.Equal(t, http.StatusProxyAuthRequired, code)
	require.NoError(t, c.Delete(ctx, "sb1"), "deleting an unknown sandbox is not an error")
	require.NoError(t, c.Delete(ctx, ""))
}

func TestAdminClientErrors(t *testing.T) {
	_, c, adminURL := adminFixture(t)
	ctx := context.Background()

	err := c.Set(ctx, Policy{SandboxID: "sb1"})
	require.ErrorContains(t, err, "token", "the server's reason reaches the caller")
	require.Error(t, c.Set(ctx, Policy{Token: "t"}))
	require.Error(t, c.Set(ctx, Policy{SandboxID: "sb1", Token: "t", EgressAllow: []string{"http://x"}}))

	wrong, err := NewClient(ClientOptions{URL: adminURL, Token: "not-the-token"})
	require.NoError(t, err)
	err = wrong.Set(ctx, Policy{SandboxID: "sb1", Token: "t"})
	require.ErrorContains(t, err, "401")
	_, err = wrong.Endpoint(ctx)
	require.ErrorContains(t, err, "401")
	require.ErrorContains(t, wrong.Delete(ctx, "sb1"), "401")

	_, err = NewClient(ClientOptions{URL: adminURL})
	require.ErrorIs(t, err, ErrNoAdminToken)
	_, err = NewClient(ClientOptions{URL: "kojo-proxy:3129", Token: "t"})
	require.Error(t, err)

	down, err := NewClient(ClientOptions{URL: "http://127.0.0.1:1", Token: "t"})
	require.NoError(t, err)
	_, err = down.Endpoint(ctx)
	require.Error(t, err)
}

func TestAdminAPIRaw(t *testing.T) {
	f, _, adminURL := adminFixture(t)
	do := func(method, path, token, body string) (int, string) {
		req, err := http.NewRequestWithContext(t.Context(), method, adminURL+path, strings.NewReader(body))
		require.NoError(t, err)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, string(data)
	}

	status, _ := do(http.MethodPut, "/v1/policies/sb1", "", `{"token":"t"}`)
	assert.Equal(t, http.StatusUnauthorized, status)
	status, _ = do(http.MethodPut, "/v1/policies/sb1", "admin-secre", `{"token":"t"}`)
	assert.Equal(t, http.StatusUnauthorized, status)
	status, _ = do(http.MethodGet, "/v1/endpoint", "", "")
	assert.Equal(t, http.StatusUnauthorized, status)
	status, _ = do(http.MethodDelete, "/v1/policies/sb1", "", "")
	assert.Equal(t, http.StatusUnauthorized, status)
	assert.Nil(t, f.srv.policy("sb1"), "an unauthenticated request changes nothing")

	// The sandbox ID comes from the URL; a body that disagrees is refused.
	status, _ = do(http.MethodPut, "/v1/policies/sb1", "admin-secret", `{"token":"t","egress_allow":["a.test"]}`)
	assert.Equal(t, http.StatusNoContent, status)
	require.NotNil(t, f.srv.policy("sb1"))
	status, body := do(http.MethodPut, "/v1/policies/sb1", "admin-secret", `{"sandbox_id":"sb2","token":"t"}`)
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Contains(t, body, "does not match")
	assert.Nil(t, f.srv.policy("sb2"))

	status, _ = do(http.MethodPut, "/v1/policies/sb1", "admin-secret", `{"token":"t","surprise":1}`)
	assert.Equal(t, http.StatusBadRequest, status, "unknown fields are refused")
	status, _ = do(http.MethodPut, "/v1/policies/sb1", "admin-secret", `not json`)
	assert.Equal(t, http.StatusBadRequest, status)
	status, _ = do(http.MethodPost, "/v1/policies/sb1", "admin-secret", `{}`)
	assert.Equal(t, http.StatusMethodNotAllowed, status)
	status, _ = do(http.MethodGet, "/v1/policies/sb1", "admin-secret", "")
	assert.Equal(t, http.StatusMethodNotAllowed, status, "policies cannot be read back: they hold credentials")

	status, body = do(http.MethodGet, "/healthz", "", "")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, HealthBody, body)
}
