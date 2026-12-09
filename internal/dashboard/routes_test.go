package dashboard_test

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
)

const (
	viewer   = config.RoleViewer
	editor   = config.RoleSkillEdit
	operator = config.RoleOperator
	admin    = config.RoleAdmin
)

// routeRoles is the role matrix: every pattern the dashboard serves and the
// role it needs, "" for a route that is public by design. A route added
// without being listed here, or whose role changed, fails TestRouteMatrix.
// Some routes check more in their handler (the memory routes decide by
// whose memory it is; config changes by the object; approving a proposal
// needs a person, not a token): the role here is what the router asks for.
var routeRoles = map[string]string{
	// Public: sign-in, its probe, the API's 404, report links and the UI.
	"GET /auth/login":    "",
	"GET /auth/callback": "",
	"GET /auth/logout":   "",
	"GET /api/v1/auth":   "",
	"/api/":              "",
	"GET /r/{token}":     "",
	"/":                  "",
	// An authorization server sends an admin's browser back here; the
	// flow cookie and the admin signed in decide what it does.
	"GET /mcp/oauth/callback": "",
	// kōjō's client ID metadata document, which authorization servers
	// fetch.
	"GET /mcp/oauth/client.json": "",

	"GET /api/v1/me":     viewer,
	"GET /api/v1/stats":  viewer,
	"GET /api/v1/limits": viewer,

	"GET /api/v1/agents":      operator,
	"GET /api/v1/mcp/servers": admin,
	// Its handler also needs a person: an API token gets 403.
	"POST /api/v1/mcp/logins/connect": admin,
	"GET /api/v1/mcp/logins":          admin,
	// An admin's API token may disconnect a login.
	"DELETE /api/v1/mcp/logins": admin,
	"GET /api/v1/credentials":   admin,

	"GET /api/v1/sessions":                          viewer,
	"POST /api/v1/sessions":                         operator,
	"GET /api/v1/sessions/{id}":                     viewer,
	"GET /api/v1/sessions/{id}/steps":               viewer,
	"POST /api/v1/sessions/{id}/cancel":             operator,
	"GET /api/v1/sessions/{id}/messages":            viewer,
	"POST /api/v1/sessions/{id}/messages":           operator,
	"GET /api/v1/sessions/{id}/report":              operator,
	"POST /api/v1/sessions/{id}/report":             operator,
	"DELETE /api/v1/sessions/{id}/report":           admin,
	"POST /api/v1/sessions/{id}/plan/approve":       operator,
	"POST /api/v1/sessions/{id}/plan/decline":       operator,
	"GET /api/v1/campaigns":                         viewer,
	"POST /api/v1/campaigns":                        operator,
	"GET /api/v1/campaigns/{id}":                    viewer,
	"POST /api/v1/campaigns/{id}/confirm":           operator,
	"POST /api/v1/campaigns/{id}/continue":          operator,
	"POST /api/v1/campaigns/{id}/cancel":            operator,
	"POST /api/v1/campaigns/{id}/retry":             operator,
	"GET /api/v1/skills":                            viewer,
	"GET /api/v1/skills/{name}":                     viewer,
	"DELETE /api/v1/skills/{name}":                  operator,
	"POST /api/v1/skills/validate":                  viewer,
	"GET /api/v1/tools":                             viewer,
	"GET /api/v1/schemas":                           viewer,
	"GET /api/v1/schemas/{name}":                    viewer,
	"GET /api/v1/drafts":                            viewer,
	"POST /api/v1/drafts":                           editor,
	"GET /api/v1/drafts/{id}":                       viewer,
	"PUT /api/v1/drafts/{id}":                       editor,
	"DELETE /api/v1/drafts/{id}":                    editor,
	"POST /api/v1/drafts/{id}/test":                 editor,
	"POST /api/v1/drafts/{id}/eval":                 editor,
	"POST /api/v1/drafts/{id}/activate":             operator,
	"GET /api/v1/proposals":                         viewer,
	"POST /api/v1/proposals":                        operator,
	"GET /api/v1/proposals/{id}":                    viewer,
	"POST /api/v1/proposals/{id}/approve":           operator,
	"POST /api/v1/proposals/{id}/reject":            operator,
	"GET /api/v1/knowledge/flags":                   viewer,
	"POST /api/v1/knowledge/flags/{id}/dismiss":     operator,
	"GET /api/v1/knowledge/proposals":               viewer,
	"GET /api/v1/knowledge/proposals/{id}":          viewer,
	"POST /api/v1/knowledge/proposals/{id}/approve": operator,
	"POST /api/v1/knowledge/proposals/{id}/reject":  operator,
	"POST /api/v1/knowledge/curate":                 operator,
	"GET /api/v1/config":                            viewer,
	"GET /api/v1/config/object":                     viewer,
	"PUT /api/v1/config/object":                     operator,
	"GET /api/v1/config/export":                     admin,
	"POST /api/v1/config/apply":                     admin,
	"GET /api/v1/revisions":                         viewer,
	"GET /api/v1/revisions/{id}":                    viewer,
	"POST /api/v1/revisions/{id}/activate":          operator,
	"GET /api/v1/schedules":                         viewer,
	"POST /api/v1/schedules/parse":                  operator,
	"GET /api/v1/repos":                             viewer,
	"POST /api/v1/repos/{path...}":                  admin,
	"GET /api/v1/audit":                             viewer,
	"GET /api/v1/audit/export":                      operator,
	"GET /api/v1/evals":                             viewer,
	"POST /api/v1/evals":                            editor,
	"GET /api/v1/evals/{id}":                        viewer,
	"POST /api/v1/evals/history":                    operator,
	"POST /api/v1/evals/{id}/confirm":               operator,
	"GET /api/v1/memory":                            viewer,
	"POST /api/v1/memory":                           viewer,
	"DELETE /api/v1/memory":                         viewer,
	"DELETE /api/v1/memory/{id}":                    viewer,
	"POST /api/v1/memory/{id}/restore":              operator,
	"GET /api/v1/users":                             admin,
	"GET /api/v1/doctor":                            operator,
}

// answer makes a request and returns its status and the API's error text.
func (e *env) answer(token, method, path string, header http.Header) (int, string) {
	e.t.Helper()
	req, err := http.NewRequest(method, e.srv.URL+path, nil)
	require.NoError(e.t, err)
	for k, v := range header {
		req.Header[k] = v
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(req)
	require.NoError(e.t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(e.t, err)
	var body struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(raw, &body)
	return resp.StatusCode, body.Error
}

// concrete turns a route's path into one a request can be made to. The IDs
// name nothing, so a handler a caller may reach answers 400 or 404 without
// changing anything.
func concrete(pattern string) (method, path string) {
	method, path, _ = strings.Cut(pattern, " ")
	for _, wild := range []string{"{id}", "{name}", "{token}"} {
		path = strings.ReplaceAll(path, wild, "nope")
	}
	return method, path
}

func roleRefusal(role string) string { return fmt.Sprintf("this needs the %s role", role) }

// TestRouteMatrix walks every route the router has as no one, and as a
// token of each role. Below a route's role the router refuses (401 without
// a token, 403 naming the role); at or above it the handler answers,
// whatever it then decides.
func TestRouteMatrix(t *testing.T) {
	// With a session secret, report links can be made, so every route
	// reaches its handler.
	e := newEnv(t, func(b *config.Boot) { b.Server.Auth.SessionSecret = "a-session-secret-for-the-test" })
	got := map[string]string{}
	for _, r := range e.dash.Routes() {
		_, dup := got[r.Pattern]
		require.False(t, dup, "%s is registered twice", r.Pattern)
		got[r.Pattern] = r.Role
	}
	require.Equal(t, routeRoles, got, "the router and the role matrix differ: list a new route in routeRoles with its role")

	callers := []struct{ name, token, role string }{
		{"no token", "", ""}, {"viewer", viewerTok, viewer}, {"skill:edit", editorTok, editor},
		{"operator", operatorTok, operator}, {"admin", adminTok, admin},
	}
	for _, rt := range e.dash.Routes() {
		if rt.Role == "" {
			continue
		}
		method, path := concrete(rt.Pattern)
		for _, c := range callers {
			code, msg := e.answer(c.token, method, path, nil)
			switch {
			case c.token == "":
				assert.Equal(t, http.StatusUnauthorized, code, "%s as %s", rt.Pattern, c.name)
			case !config.RoleAtLeast([]string{c.role}, rt.Role):
				assert.Equal(t, http.StatusForbidden, code, "%s as %s", rt.Pattern, c.name)
				assert.Equal(t, roleRefusal(rt.Role), msg, "%s as %s", rt.Pattern, c.name)
			default:
				assert.NotEqual(t, http.StatusUnauthorized, code, "%s as %s", rt.Pattern, c.name)
				assert.NotEqual(t, roleRefusal(rt.Role), msg, "%s as %s", rt.Pattern, c.name)
				assert.Less(t, code, 500, "%s as %s: %s", rt.Pattern, c.name, msg)
			}
		}
	}
}

// TestEveryRouteIsRecorded keeps Routes complete: outside Server.handle,
// nothing in the package registers a pattern on the mux directly, where
// TestRouteMatrix would not see it.
func TestEveryRouteIsRecorded(t *testing.T) {
	fset := token.NewFileSet()
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		require.NoError(t, err)
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if ok && fn.Name.Name == "handle" && fn.Recv != nil {
				continue
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok || (sel.Sel.Name != "Handle" && sel.Sel.Name != "HandleFunc") {
					return true
				}
				if mux, ok := sel.X.(*ast.SelectorExpr); ok && mux.Sel.Name == "mux" {
					t.Errorf("%s: a route registered on the mux directly: use s.handle, so TestRouteMatrix walks it", fset.Position(sel.Pos()))
				}
				return true
			})
		}
	}
}

// TestRouteMatrixCSRF checks every state-changing route for the CSRF
// header. In dev mode without OIDC a request without a token is a local
// admin with no token, as a browser's is with a session cookie: it passes
// every role check, so only the CSRF check can refuse it.
func TestRouteMatrixCSRF(t *testing.T) {
	e := newEnv(t, func(b *config.Boot) { b.Dev = true })
	csrf := http.Header{"X-Kojo-Csrf": {"1"}}
	for _, rt := range e.dash.Routes() {
		if rt.Role == "" {
			continue
		}
		method, path := concrete(rt.Pattern)
		code, msg := e.answer("", method, path, nil)
		if method == http.MethodGet {
			assert.NotEqual(t, "missing X-Kojo-Csrf header", msg, rt.Pattern)
			continue
		}
		assert.Equal(t, http.StatusForbidden, code, rt.Pattern)
		assert.Equal(t, "missing X-Kojo-Csrf header", msg, rt.Pattern)
		code, msg = e.answer("", method, path, csrf)
		assert.NotEqual(t, http.StatusForbidden, code, "%s with the header: %s", rt.Pattern, msg)
		// A token needs no CSRF header: a browser cannot send one cross-site.
		_, msg = e.answer(adminTok, method, path, nil)
		assert.NotEqual(t, "missing X-Kojo-Csrf header", msg, "%s with a token", rt.Pattern)
	}
}

// TestPublicRoutes exercises each route that is public by design: what
// it answers without signing in, and the headers the UI and reports carry.
func TestPublicRoutes(t *testing.T) {
	e := newEnv(t, func(b *config.Boot) { b.Server.Auth.SessionSecret = "a-session-secret-for-the-test" })
	for _, tc := range []struct {
		method, path string
		code         int
		header       string
	}{
		{"GET", "/api/v1/auth", http.StatusOK, ""},
		{"GET", "/auth/login", http.StatusFound, ""}, // no identity provider: back to the UI
		{"GET", "/auth/callback", http.StatusNotFound, ""},
		{"GET", "/auth/logout", http.StatusFound, ""},
		{"GET", "/api/v1/nope", http.StatusNotFound, ""},
		{"POST", "/api/v1/nope", http.StatusNotFound, ""},
		{"GET", "/r/forged-token", http.StatusNotFound, "default-src 'none'"},
		{"GET", "/", http.StatusOK, "frame-ancestors 'none'"},
		{"GET", "/sessions/ses_x", http.StatusOK, "frame-ancestors 'none'"},
		{"POST", "/", http.StatusMethodNotAllowed, ""},
		{"GET", "/mcp/oauth/callback", http.StatusSeeOther, ""}, // no flow cookie: back to Settings › MCP
		{"GET", "/mcp/oauth/client.json", http.StatusOK, ""},
	} {
		req, err := http.NewRequest(tc.method, e.srv.URL+tc.path, nil)
		require.NoError(t, err)
		c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := c.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, tc.code, resp.StatusCode, "%s %s", tc.method, tc.path)
		if tc.header != "" {
			assert.Contains(t, resp.Header.Get("Content-Security-Policy"), tc.header, "%s %s", tc.method, tc.path)
			assert.Equal(t, "nosniff", resp.Header.Get("X-Content-Type-Options"), "%s %s", tc.method, tc.path)
		}
	}
}
