package cli_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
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

// loginsDocument is an answer of GET /api/v1/mcp/logins: two logins, one
// connected and one never connected, and a login without a server.
// loginsDocument holds a key no version of the CLI knows (later), so --json
// shows it is printed as the API sent it, not decoded and written again.
const loginsDocument = `{"secrets_key":false,"later":{"kept":true},"logins":[` +
	`{"scope":"org","server":"billing","kind":"client_credentials","status":"connected"},` +
	`{"scope":"org","server":"tracker","kind":"oauth","status":"connected","issuer":"https://auth.tracker.example",` +
	`"account":"ana@acme.test","connected_by":"ana@acme.test","connected_at":"2026-12-01T09:30:00Z",` +
	`"expiry":"2026-12-01T10:30:00Z","refreshable":true,"scopes":["read"]},` +
	`{"scope":"repo:github/acme/api","server":"wiki","kind":"oauth","status":"not_connected"}],` +
	`"leftovers":[{"scope":"repo:github/acme/old","server":"notes","resource":"https://notes.example/mcp",` +
	`"connected_by":"bo@acme.test","connected_at":"2026-11-02T08:00:00Z","reason":"no server of this name"}]}`

// loginsStub answers the logins routes and records each request.
func loginsStub(t *testing.T) (*httptest.Server, *[]string) {
	t.Helper()
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.RequestURI())
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/mcp/logins":
			_, _ = w.Write([]byte(loginsDocument))
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/mcp/logins":
			q := r.URL.Query()
			switch q.Get("server") {
			case "tracker":
				_, _ = w.Write([]byte(`{"removed":true,"revoked":true}`))
			case "wiki":
				_, _ = w.Write([]byte(`{"removed":true,"revoked":false}`))
			default:
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "no login of " + q.Get("server") + " in " + q.Get("scope")})
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &seen
}

func TestMCPLoginsTable(t *testing.T) {
	srv, seen := loginsStub(t)
	code, out, errOut := run(t, "--server", srv.URL, "--token", "t", "mcp", "logins")
	require.Equal(t, 0, code, errOut)
	assert.Equal(t, []string{"GET /api/v1/mcp/logins"}, *seen, "without --scope, the org's logins and every scope's leftovers")
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	require.GreaterOrEqual(t, len(lines), 8, out)
	assert.Equal(t, []string{"SERVER", "SCOPE", "STATUS", "ACCOUNT", "BY", "SINCE", "EXPIRES"}, strings.Fields(lines[0]))
	assert.Equal(t, []string{"billing", "org", "connected", "-", "-", "-", "-"}, strings.Fields(lines[1]))
	assert.Equal(t, []string{"tracker", "org", "connected", "ana@acme.test", "ana@acme.test", "2026-12-01T09:30:00Z", "2026-12-01T10:30:00Z"},
		strings.Fields(lines[2]))
	assert.Equal(t, []string{"wiki", "repo:github/acme/api", "not_connected", "-", "-", "-", "-"}, strings.Fields(lines[3]))
	at := slices.Index(lines, "Logins without a server:")
	require.Positive(t, at, out)
	require.Greater(t, len(lines), at+2, out)
	assert.Equal(t, []string{"SERVER", "SCOPE", "BY", "SINCE", "REASON"}, strings.Fields(lines[at+1]))
	assert.Equal(t, "notes repo:github/acme/old bo@acme.test 2026-11-02T08:00:00Z no server of this name", strings.Join(strings.Fields(lines[at+2]), " "))
	assert.Equal(t, "no secrets key: set secrets.key in kojo.yaml", lines[len(lines)-1])

	*seen = nil
	code, out, errOut = run(t, "--server", srv.URL, "--token", "t", "mcp", "logins", "--scope", "repo:github/acme/api", "--json")
	require.Equal(t, 0, code, errOut)
	assert.Equal(t, []string{"GET /api/v1/mcp/logins?scope=repo%3Agithub%2Facme%2Fapi"}, *seen)
	assert.Equal(t, loginsDocument+"\n", out, "--json prints the API's document")
}

// With secrets.key set and nothing left behind, the table ends with the
// logins; a scope with none says so.
func TestMCPLoginsTableWithAKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("scope") != "" {
			_, _ = w.Write([]byte(`{"secrets_key":true,"logins":[],"leftovers":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"secrets_key":true,"logins":[{"scope":"org","server":"tracker","kind":"oauth","status":"needs_login",` +
			`"account":"ana\u001b[2J@acme.test"}],"leftovers":[]}`))
	}))
	t.Cleanup(srv.Close)
	code, out, errOut := run(t, "--server", srv.URL, "--token", "t", "mcp", "logins")
	require.Equal(t, 0, code, errOut)
	assert.NotContains(t, out, "secrets key")
	assert.NotContains(t, out, "Logins without a server:")
	assert.NotContains(t, out, "\x1b")
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	require.Len(t, lines, 2, out)
	assert.Equal(t, []string{"tracker", "org", "needs_login", "ana@acme.test", "-", "-", "-"}, strings.Fields(lines[1]))

	code, out, errOut = run(t, "--server", srv.URL, "--token", "t", "mcp", "logins", "--scope", "repo:github/acme/api")
	require.Equal(t, 0, code, errOut)
	assert.Equal(t, "no MCP server of repo:github/acme/api signs in with OAuth or client credentials\n", out)
}

func TestMCPLogout(t *testing.T) {
	srv, seen := loginsStub(t)
	code, out, errOut := run(t, "--server", srv.URL, "--token", "t", "mcp", "logout", "tracker")
	require.Equal(t, 0, code, errOut)
	assert.Equal(t, []string{"DELETE /api/v1/mcp/logins?scope=org&server=tracker"}, *seen)
	assert.Equal(t, "removed the login of tracker (org); its tokens were revoked at the provider\n", out)

	*seen = nil
	code, out, errOut = run(t, "--server", srv.URL, "--token", "t", "mcp", "logout", "wiki", "--scope", "repo:github/acme/api")
	require.Equal(t, 0, code, errOut)
	assert.Equal(t, []string{"DELETE /api/v1/mcp/logins?scope=repo%3Agithub%2Facme%2Fapi&server=wiki"}, *seen)
	assert.Equal(t, "removed the login of wiki (repo:github/acme/api); they were not revoked at the provider\n", out)

	code, out, errOut = run(t, "--server", srv.URL, "--token", "t", "mcp", "logout", "notes")
	assert.Equal(t, 1, code)
	assert.Empty(t, out)
	assert.Contains(t, errOut, "no login of notes in org (HTTP 404)")

	code, _, _ = run(t, "--server", srv.URL, "--token", "t", "mcp", "logout")
	assert.Equal(t, 2, code, "the server is required")
}
