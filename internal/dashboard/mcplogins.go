package dashboard

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcplogin"
	"github.com/xavidop/kojo/internal/store"
)

// cookieMCPFlow is the cookie that binds an admin's OAuth sign-in to an MCP
// server to the browser that started it (mcplogin.Started.Cookie, sealed
// with the secrets key): with the __Host- prefix when the public URL is
// https, HttpOnly, SameSite=Lax, for mcplogin.FlowTTL.
const cookieMCPFlow = "kojo_mcp_oauth"

// callbackTimeout bounds a callback's work: two writes of the login's row
// and one exchange at the token endpoint, which has 15 seconds.
const callbackTimeout = 30 * time.Second

// connectRequest is the body of POST /api/v1/mcp/logins/connect.
type connectRequest struct {
	// Scope is the scope whose own settings/mcp holds the server's entry:
	// org (the default) or repo:<forge/owner/name>.
	Scope  string `json:"scope"`
	Server string `json:"server"`
}

// connectMCP is POST /api/v1/mcp/logins/connect {scope, server}: an
// admin's OAuth sign-in to the url server called server, whose entry is in
// scope's own settings/mcp. It sets the flow cookie and answers {issuer,
// authorize_url, host}; the page sends the browser to authorize_url, and
// the authorization server sends it back to GET /mcp/oauth/callback.
//
// Only a person signed in to the dashboard connects a server, never an API
// token: the sign-in happens in a browser, and comes back to the browser
// that started it. The checks come in this order: a person (403), the body
// (400), the entry in that scope's own object (400 naming where it is, 404
// when it is nowhere), then mcplogin.Resolver.Begin, whose errors are
// loginFailed's (secrets.key first: 503).
func (s *Server) connectMCP(w http.ResponseWriter, r *http.Request) {
	if id := identity(r); id == nil || id.Token {
		s.fail(w, r, fmt.Errorf("%w: only a person signed in to the dashboard can connect an MCP server; an API token cannot", errForbidden))
		return
	}
	var req connectRequest
	if err := decode(r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	if req.Scope == "" {
		req.Scope = store.ScopeOrg
	}
	switch {
	case !validScope(req.Scope):
		s.fail(w, r, bad("scope must be org or repo:<forge/owner/name>"))
		return
	case !config.MCPNameRE.MatchString(req.Server):
		s.fail(w, r, bad("server must be the name of an MCP server of settings/mcp"))
		return
	}
	srv, ok := s.ownMCPServer(req.Scope, req.Server)
	if !ok {
		if where := s.mcpEntryScopes(req.Server); len(where) > 0 {
			s.fail(w, r, bad(fmt.Sprintf("the settings/mcp of %s has no MCP server %s: its entry is in the settings/mcp of %s, and is connected from there",
				req.Scope, req.Server, strings.Join(where, ", "))))
			return
		}
		writeError(w, http.StatusNotFound, fmt.Sprintf("no settings/mcp has an MCP server %s", req.Server))
		return
	}
	started, err := s.d.Logins.Begin(r.Context(), req.Scope, req.Server, srv, personOf(identity(r)))
	if err != nil {
		s.loginFailed(w, r, err)
		return
	}
	s.auth.setCookie(w, cookieMCPFlow, started.Cookie, mcplogin.FlowTTL)
	writeJSON(w, http.StatusOK, map[string]string{"issuer": started.Issuer, "authorize_url": started.AuthorizeURL, "host": started.Host})
}

// loginFailed answers an error of internal/mcplogin by its kind, with its
// words, which are fixed words and names from configuration: no
// secrets.key is 503, a refusal 400, a failure of a server kōjō asked 502,
// a name nobody configured 404. An error of no kind is kōjō's own failure
// (its database, its random source, sealing), whose cause mcplogin logged:
// 500 through fail, with fixed words.
func (s *Server) loginFailed(w http.ResponseWriter, r *http.Request, err error) {
	switch mcplogin.KindOf(err) {
	case mcplogin.NoKey:
		writeError(w, http.StatusServiceUnavailable, mcplogin.Message(err))
	case mcplogin.Refused:
		writeError(w, http.StatusBadRequest, mcplogin.Message(err))
	case mcplogin.Upstream:
		writeError(w, http.StatusBadGateway, mcplogin.Message(err))
	case mcplogin.NotFound:
		writeError(w, http.StatusNotFound, mcplogin.Message(err))
	default:
		s.fail(w, r, err)
	}
}

// personOf is id as the person of an MCP server's sign-in: an admin who is
// not an API token. Anyone else, nobody included, is a Person with no
// Subject, whom Begin refuses and Finish counts as another admin. Label is
// the email, else the name, else the subject.
func personOf(id *Identity) mcplogin.Person {
	if id == nil || id.Token || !id.Can(config.RoleAdmin) {
		return mcplogin.Person{}
	}
	label := id.Email
	if label == "" {
		label = id.Name
	}
	if label == "" {
		label = id.Subject
	}
	return mcplogin.Person{Subject: id.Subject, Actor: id.Actor(), Label: label}
}

// ownMCPServer is the entry of the server called name in scope's own
// settings/mcp as it is now: not one the scope inherits, and false when
// there is none or the object does not decode.
func (s *Server) ownMCPServer(scope, name string) (config.MCPServer, bool) {
	if s.d.Config == nil {
		return config.MCPServer{}, false
	}
	rev, ok := s.d.Config.Active(scope, config.ObjMCP)
	if !ok {
		return config.MCPServer{}, false
	}
	var v config.MCPSettings
	if json.Unmarshal(rev.Content, &v) != nil {
		return config.MCPServer{}, false
	}
	srv, ok := v.Servers[name]
	return srv, ok
}

// mcpEntryScopes are the scopes whose own settings/mcp has a server called
// name, sorted.
func (s *Server) mcpEntryScopes(name string) []string {
	if s.d.Config == nil {
		return nil
	}
	var out []string
	for _, rev := range s.d.Config.ActiveAll() {
		if rev.Object != config.ObjMCP {
			continue
		}
		var v config.MCPSettings
		if json.Unmarshal(rev.Content, &v) != nil {
			continue
		}
		if _, ok := v.Servers[name]; ok {
			out = append(out, rev.Scope)
		}
	}
	slices.Sort(out)
	return out
}

// mcpCallback is GET /mcp/oauth/callback, where an authorization server
// sends back the browser of an admin who connects an MCP server. It
// finishes the sign-in (mcplogin.Resolver.Finish) with the flow cookie and
// whoever is signed in to this browser, clears the cookie whatever became
// of it, and redirects to Settings › MCP with the result:
// /settings/mcp?scope=<scope>&login=<server>&result=<result>, or
// /settings/mcp?result=<result> when the cookie did not open. The code and
// the state go no further: they are not in the redirect, and with
// Referrer-Policy no-referrer the settings page is not sent this address.
// The exchange does not end with the browser's request: a code is used
// once.
func (s *Server) mcpCallback(w http.ResponseWriter, r *http.Request) {
	var cookie string
	if c, err := s.auth.cookie(r, cookieMCPFlow); err == nil {
		cookie = c.Value
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), callbackTimeout)
	defer cancel()
	f := s.d.Logins.Finish(ctx, cookie, r.URL.Query(), personOf(s.auth.identify(r)), s.ownMCPServer)

	s.auth.setCookie(w, cookieMCPFlow, "", -time.Second)
	q := "result=" + url.QueryEscape(f.Result)
	if f.Scope != "" {
		q = "scope=" + url.QueryEscape(f.Scope) + "&login=" + url.QueryEscape(f.Server) + "&" + q
	}
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Location", "/settings/mcp?"+q)
	w.WriteHeader(http.StatusSeeOther)
}

// mcpClientDocument is GET /mcp/oauth/client.json: kōjō's client ID
// metadata document, which an authorization server that reads them fetches
// when kōjō names its address as its client ID. It is public, and needs no
// secrets.key; without server.public_url there is none (404).
func (s *Server) mcpClientDocument(w http.ResponseWriter, r *http.Request) {
	doc := s.d.Logins.ClientDocument()
	if doc == nil {
		writeError(w, http.StatusNotFound, "kōjō's client ID metadata document is served at server.public_url, which is not set")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = w.Write(doc)
}
