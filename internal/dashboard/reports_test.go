package dashboard_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
)

// reportSession is a finished session on a repository its checkpoint
// records as public, or private.
func reportSession(t *testing.T, e *env, private bool) *store.Session {
	t.Helper()
	ctx := context.Background()
	ses, err := e.store.Enqueue(ctx, store.Request{Surface: "forgejo", Repo: "forgejo/acme/api", Number: 3, Title: "Pagination",
		Text: "The last page repeats <b>items</b>.", Actor: store.Actor{ID: "ana", Trusted: true}})
	require.NoError(t, err)
	cp, err := json.Marshal(map[string]any{"clone_url": "https://forgejo.test/acme/api.git", "private": private})
	require.NoError(t, err)
	ses.Status, ses.Checkpoint = store.SessionSucceeded, cp
	ses.Result = &store.SessionResult{Outcome: "draft_pr_opened", Passed: true, Summary: "Counted with the filter."}
	require.NoError(t, e.store.UpdateSession(ctx, ses))
	return ses
}

func withSecret(b *config.Boot) { b.Server.Auth.SessionSecret = "a-session-secret-for-the-test" }

// get reads a page without any credential.
func get(t *testing.T, e *env, link string) (int, http.Header, string) {
	t.Helper()
	resp, err := e.srv.Client().Get(strings.Replace(link, "https://kojo.test", e.srv.URL, 1))
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, resp.Header, string(b)
}

func TestReportsOverTheAPI(t *testing.T) {
	e := newEnv(t, withSecret)
	ses := reportSession(t, e, false)
	path := "/api/v1/sessions/" + ses.ID + "/report"

	// Making a link needs the operator role.
	assert.Equal(t, http.StatusForbidden, e.call(viewerTok, "POST", path, nil, nil))
	var link struct {
		URL       string `json:"url"`
		ExpiresAt string `json:"expires_at"`
		Session   string `json:"session"`
	}
	require.Equal(t, http.StatusCreated, e.call(operatorTok, "POST", path, nil, &link))
	assert.True(t, strings.HasPrefix(link.URL, "https://kojo.test/r/"), link.URL)
	assert.Equal(t, ses.ID, link.Session)
	require.Equal(t, http.StatusCreated, e.call(operatorTok, "POST", path, map[string]any{"ttl": "2h"}, &link))
	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", path, map[string]any{"ttl": "2h", "public": true}, nil))

	// Anyone opens it, with no token and no cookie.
	status, h, page := get(t, e, link.URL)
	require.Equal(t, http.StatusOK, status, page)
	assert.Contains(t, page, "Counted with the filter.")
	assert.Contains(t, page, "The last page repeats &lt;b&gt;items&lt;/b&gt;.")
	assert.Equal(t, "no-referrer", h.Get("Referrer-Policy"))
	assert.Contains(t, h.Get("Content-Security-Policy"), "default-src 'none'")

	// The page as a file, for operators.
	req, err := http.NewRequest("GET", e.srv.URL+path, nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+operatorTok)
	resp, err := e.srv.Client().Do(req)
	require.NoError(t, err)
	file, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, string(file), "Counted with the filter.")
	assert.Equal(t, "text/html; charset=utf-8", resp.Header.Get("Content-Type"))
	assert.Equal(t, http.StatusForbidden, e.call(viewerTok, "GET", path, nil, nil))

	// Revoking needs an admin.
	assert.Equal(t, http.StatusForbidden, e.call(operatorTok, "DELETE", path, nil, nil))
	var revoked map[string]any
	require.Equal(t, http.StatusOK, e.call(adminTok, "DELETE", path, nil, &revoked))
	assert.Equal(t, true, revoked["revoked"])
	status, _, _ = get(t, e, link.URL)
	assert.Equal(t, http.StatusNotFound, status)

	audit, err := e.store.ListAudit(context.Background(), store.AuditFilter{Action: "report."})
	require.NoError(t, err)
	actions := map[string]int{}
	for _, a := range audit {
		actions[a.Action]++
		assert.NotContains(t, string(a.Detail), strings.TrimPrefix(link.URL, "https://kojo.test/r/"))
	}
	assert.Equal(t, map[string]int{"report.link": 2, "report.export": 1, "report.revoke": 1}, actions)

	assert.Equal(t, http.StatusNotFound, e.call(operatorTok, "POST", "/api/v1/sessions/ses_missing/report", nil, nil))
}

func TestReportsRefused(t *testing.T) {
	e := newEnv(t, withSecret)
	private := reportSession(t, e, true)
	var errOut map[string]string
	assert.Equal(t, http.StatusForbidden, e.call(operatorTok, "POST", "/api/v1/sessions/"+private.ID+"/report", nil, &errOut))
	assert.Contains(t, errOut["error"], "public repositories only")
	assert.Equal(t, http.StatusForbidden, e.call(operatorTok, "GET", "/api/v1/sessions/"+private.ID+"/report", nil, nil),
		"the file follows the same rules as a link")

	// Without a session secret there are no links at all.
	bare := newEnv(t, nil)
	ses := reportSession(t, bare, false)
	assert.Equal(t, http.StatusServiceUnavailable, bare.call(operatorTok, "POST", "/api/v1/sessions/"+ses.ID+"/report", nil, &errOut))
	assert.Contains(t, errOut["error"], "server.auth.session_secret")
}

// One MCP tool per operation: share and revoke. The page itself is a file
// download, like the audit export.
func TestReportsOverMCP(t *testing.T) {
	e := newEnv(t, withSecret)
	ses := reportSession(t, e, false)
	out, text, failed := tool(t, mcpSession(t, e, operatorTok), "kojo_session_report_link", map[string]any{"id": ses.ID, "ttl": "24h"})
	require.False(t, failed, text)
	link, _ := out["url"].(string)
	require.True(t, strings.HasPrefix(link, "https://kojo.test/r/"), text)
	status, _, _ := get(t, e, link)
	assert.Equal(t, http.StatusOK, status)

	_, text, failed = tool(t, mcpSession(t, e, operatorTok), "kojo_session_report_revoke", map[string]any{"id": ses.ID})
	assert.True(t, failed, "revoking needs an admin")
	assert.Contains(t, text, "403")
	_, text, failed = tool(t, mcpSession(t, e, adminTok), "kojo_session_report_revoke", map[string]any{"id": ses.ID})
	require.False(t, failed, text)
	status, _, _ = get(t, e, link)
	assert.Equal(t, http.StatusNotFound, status)
}
