package e2btest

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// call makes a control API request and decodes a JSON answer into out.
func call(t *testing.T, s *Service, method, path, body string, out any) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, s.URL+path, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("X-API-Key", s.APIKey())
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	if out != nil {
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(data, out), "%s", data)
	}
	return resp
}

func create(t *testing.T, s *Service, body string) string {
	t.Helper()
	var out struct {
		SandboxID       string `json:"sandboxID"`
		EnvdAccessToken string `json:"envdAccessToken"`
	}
	resp := call(t, s, http.MethodPost, "/v2/sandboxes", body, &out)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	require.NotEmpty(t, out.EnvdAccessToken)
	return out.SandboxID
}

func TestControlAPI(t *testing.T) {
	s := New(t, Options{MaxTimeout: time.Hour})

	req, err := http.NewRequest(http.MethodGet, s.URL+"/v2/sandboxes", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, "the control API needs the key")

	assert.Equal(t, http.StatusNotFound, call(t, s, http.MethodPost, "/v2/sandboxes", `{"templateID":"nope"}`, nil).StatusCode)
	assert.Equal(t, http.StatusBadRequest, call(t, s, http.MethodPost, "/v2/sandboxes", `{"templateID":"kojo-test","timeout":7200}`, nil).StatusCode)
	assert.Equal(t, http.StatusBadRequest, call(t, s, http.MethodPost, "/v2/sandboxes",
		`{"templateID":"kojo-test","network":{"denyOut":["example.com"]}}`, nil).StatusCode, "a deny list takes addresses only")

	id := create(t, s, `{"templateID":"kojo-test","timeout":60,"metadata":{"team":"a b"},"allow_internet_access":false,
		"network":{"allowOut":["203.0.113.7"],"denyOut":["0.0.0.0/0"],"allowPublicTraffic":false}}`)
	other := create(t, s, `{"templateID":"kojo-test","timeout":60,"metadata":{"team":"other"}}`)

	var detail map[string]any
	require.Equal(t, http.StatusOK, call(t, s, http.MethodGet, "/sandboxes/"+id, "", &detail).StatusCode)
	assert.Equal(t, "running", detail["state"])
	assert.Equal(t, false, detail["allowInternetAccess"])
	assert.Equal(t, map[string]any{"allowOut": []any{"203.0.113.7"}, "denyOut": []any{"0.0.0.0/0"}, "allowPublicTraffic": false}, detail["network"])
	assert.NotEmpty(t, detail["envdAccessToken"])

	var listed []map[string]any
	filter := url.Values{"metadata": {url.Values{"team": {"a b"}}.Encode()}}
	call(t, s, http.MethodGet, "/v2/sandboxes?"+filter.Encode(), "", &listed)
	require.Len(t, listed, 1)
	assert.Equal(t, id, listed[0]["sandboxID"])
	assert.NotContains(t, listed[0], "envdAccessToken", "a listing carries no token")

	page := call(t, s, http.MethodGet, "/v2/sandboxes?limit=1", "", &listed)
	require.Len(t, listed, 1)
	next := page.Header.Get("X-Next-Token")
	require.NotEmpty(t, next)
	page = call(t, s, http.MethodGet, "/v2/sandboxes?limit=1&nextToken="+next, "", &listed)
	require.Len(t, listed, 1)
	assert.Empty(t, page.Header.Get("X-Next-Token"))

	assert.Equal(t, http.StatusNoContent, call(t, s, http.MethodPut, "/sandboxes/"+id+"/network", `{"allowOut":["198.51.100.1"],"denyOut":["0.0.0.0/0"]}`, nil).StatusCode)
	got, ok := s.Sandbox(id)
	require.True(t, ok)
	assert.Equal(t, []string{"198.51.100.1"}, got.AllowOut)

	assert.Equal(t, http.StatusBadRequest, call(t, s, http.MethodGet, "/sandboxes/not_an_id", "", nil).StatusCode)
	assert.Equal(t, http.StatusNoContent, call(t, s, http.MethodDelete, "/sandboxes/"+other, "", nil).StatusCode)
	assert.Equal(t, http.StatusNotFound, call(t, s, http.MethodDelete, "/sandboxes/"+other, "", nil).StatusCode)
	assert.Equal(t, http.StatusNotFound, call(t, s, http.MethodGet, "/sandboxes/"+other, "", nil).StatusCode)
}

func TestASandboxEndsAtItsTimeout(t *testing.T) {
	s := New(t, Options{})
	id := create(t, s, `{"templateID":"kojo-test","timeout":1}`)
	_, ok := s.Sandbox(id)
	require.True(t, ok)
	require.Eventually(t, func() bool {
		_, ok := s.Sandbox(id)
		return !ok
	}, 5*time.Second, 50*time.Millisecond)
	assert.Equal(t, http.StatusNotFound, call(t, s, http.MethodGet, "/sandboxes/"+id, "", nil).StatusCode)
	// envd of a sandbox that is gone is the sandbox proxy's 502.
	req, err := http.NewRequest(http.MethodGet, s.URL+"/health", nil)
	require.NoError(t, err)
	req.Header.Set("E2b-Sandbox-Id", id)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
}

func TestAServiceWithoutEgressRules(t *testing.T) {
	s := New(t, Options{IgnoreNetwork: true})
	id := create(t, s, `{"templateID":"kojo-test","allow_internet_access":false,"network":{"allowOut":["203.0.113.7"],"denyOut":["0.0.0.0/0"]}}`)
	var detail map[string]any
	call(t, s, http.MethodGet, "/sandboxes/"+id, "", &detail)
	assert.Nil(t, detail["allowInternetAccess"])
	assert.NotContains(t, detail, "network")
	assert.Equal(t, http.StatusNotFound, call(t, s, http.MethodPut, "/sandboxes/"+id+"/network", `{}`, nil).StatusCode)
}

func TestPathMapping(t *testing.T) {
	s := New(t, Options{})
	id := create(t, s, `{"templateID":"kojo-test"}`)
	s.mu.Lock()
	b := s.boxes[id]
	s.mu.Unlock()

	assert.Equal(t, filepath.Join(b.Dir, "workspace", "a"), s.mapValue(b, "/workspace/a"))
	assert.Equal(t, filepath.Join(b.Dir, "etc", "kojo", "ca-bundle.crt"), s.mapValue(b, "/etc/kojo/ca-bundle.crt"))
	assert.Equal(t, filepath.Join(b.Dir, "tmp"), s.mapValue(b, "/tmp"))
	assert.Equal(t, "/dev/null", s.mapValue(b, "/dev/null"), "a path outside the sandbox's own directories is the machine's")
	assert.Equal(t, filepath.Join(b.Dir, "etc", "resolv.conf"), s.mapValue(b, "/etc/resolv.conf"))
	assert.Equal(t, "/usr/bin/env", s.mapValue(b, "/usr/bin/env"))
	assert.Equal(t, "/workspaces", s.mapValue(b, "/workspaces"))
	assert.Equal(t, "relative/workspace", s.mapValue(b, "relative/workspace"))
	assert.Equal(t, filepath.Join(b.Dir, "etc"), b.hostPath("/workspace/../etc"), "a path cannot leave the sandbox's directory")
	assert.Equal(t, b.Dir, b.hostPath("/../.."))
}

func TestRandomIDIsAnAPIID(t *testing.T) {
	id := "i" + randomID(20)
	assert.Regexp(t, sandboxIDPattern, id)
	assert.NotEqual(t, id, "i"+randomID(20))
	assert.False(t, bytes.ContainsAny([]byte(id), "-_"))
}
