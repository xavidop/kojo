package cli_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func agentsStub(t *testing.T) (*httptest.Server, *[]string) {
	t.Helper()
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.RequestURI())
		switch r.URL.Path {
		case "/api/v1/agents":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"engine": "kojo", "model": "", "version": "", "skills": []string{}, "default": false, "doctor": map[string]string{"status": "ok", "detail": "own agent"}},
				{"engine": "claude-code", "model": "claude-opus-5-5", "version": "", "skills": []string{"fix-bug"}, "default": true, "doctor": map[string]string{"status": "fail", "detail": "the key was refused"}},
			})
		case "/api/v1/mcp/servers":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"name": "docs", "url": "https://docs.example/mcp", "tools_allowed": []string{"*"}, "skills": []string{"fix-bug"},
					"live": []map[string]any{{"name": "search\x1b[31m", "description": "Find\x1b[2J pages\nsecond line\x07", "read_only": true, "destructive": false}}},
				{"name": "down", "url": "https://down.example/mcp", "tools_allowed": []string{"*"}, "skills": []string{}, "live": nil, "error": "cannot connect: timed out"},
				{"name": "local", "command": []string{"npx", "srv"}, "tools_allowed": []string{"a"}, "skills": []string{}, "live": nil},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &seen
}

func TestAgentsListsEnginesAndExitsZero(t *testing.T) {
	srv, seen := agentsStub(t)
	code, out, _ := run(t, "--server", srv.URL, "--token", "t", "agents", "--repo", "github/acme/api")
	require.Equal(t, 0, code)
	assert.Contains(t, out, "claude-code")
	assert.Contains(t, out, "fail: the key was refused")
	assert.Contains(t, *seen, "/api/v1/agents?repo=github%2Facme%2Fapi")

	code, out, _ = run(t, "--server", srv.URL, "--token", "t", "agents", "--json")
	require.Equal(t, 0, code)
	var rows []map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &rows))
	assert.Len(t, rows, 2)
}

func TestMCPServersTableStripsEscapes(t *testing.T) {
	srv, seen := agentsStub(t)
	code, out, _ := run(t, "--server", srv.URL, "--token", "t", "mcp", "servers", "--scope", "repo:github/acme/api")
	require.Equal(t, 0, code)
	assert.NotContains(t, out, "\x1b")
	assert.NotContains(t, out, "\x07")
	assert.Contains(t, out, "search")
	assert.Contains(t, out, "Find pages second line")
	assert.Contains(t, out, "error: cannot connect: timed out")
	assert.Contains(t, out, "runs in a session's sandbox")
	assert.Contains(t, *seen, "/api/v1/mcp/servers?scope=repo%3Agithub%2Facme%2Fapi")

	code, out, _ = run(t, "--server", srv.URL, "--token", "t", "mcp", "servers", "--json")
	require.Equal(t, 0, code)
	assert.Contains(t, out, `\u001b[31m`, "--json prints the document as it is")
}
