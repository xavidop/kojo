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
// (400), the entry in that scope's own object (ownMCPServer: 400 for a
// repository that is not in repos, which has no servers of its own, 400
// naming where the entry is, 404 when it is nowhere), then
// mcplogin.Resolver.Begin, whose errors are loginFailed's (secrets.key
// first: 503). Nothing is asked of the server or its authorization server
// before Begin.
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
		if repo, isRepo := strings.CutPrefix(req.Scope, "repo:"); isRepo && !s.configuredRepo(repo) {
			s.fail(w, r, bad(fmt.Sprintf("the settings/mcp of %s has no MCP server %s: the repository %s is not in repos, and a repository that is not configured has no MCP servers of its own",
				req.Scope, req.Server, repo)))
			return
		}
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

// ownMCPServer is the entry of the server called name among scope's own
// servers as they are now (ownMCPServers): not one the scope inherits, and
// false when there is none, the object does not decode, or scope is a
// repository that is not in repos. Connect reads it before it asks the
// server anything, and the callback reads it again before the code is
// exchanged, so a repository removed from repos in between stores no
// login (the callback ends replaced).
func (s *Server) ownMCPServer(scope, name string) (config.MCPServer, bool) {
	servers, ok := s.ownMCPServers(scope)
	if !ok {
		return config.MCPServer{}, false
	}
	srv, ok := servers[name]
	return srv, ok
}

// ownMCPObject is scope's own settings/mcp as it is now, and false when
// there is none or it does not decode.
func (s *Server) ownMCPObject(scope string) (config.MCPSettings, bool) {
	if s.d.Config == nil {
		return config.MCPSettings{}, false
	}
	rev, ok := s.d.Config.Active(scope, config.ObjMCP)
	if !ok {
		return config.MCPSettings{}, false
	}
	var v config.MCPSettings
	if json.Unmarshal(rev.Content, &v) != nil {
		return config.MCPSettings{}, false
	}
	return v, true
}

// mcpEntryScopes are the scopes that have a server called name of their
// own (ownMCPServers, so not a repository that is not in repos), sorted.
func (s *Server) mcpEntryScopes(name string) []string {
	if s.d.Config == nil {
		return nil
	}
	var out []string
	for _, rev := range s.d.Config.ActiveAll() {
		if rev.Object != config.ObjMCP {
			continue
		}
		if servers, ok := s.ownMCPServers(rev.Scope); ok {
			if _, ok := servers[name]; ok {
				out = append(out, rev.Scope)
			}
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
// once. The entry is read again here (ownMCPServer): one that is gone,
// a repository's included when the repository left repos during the
// sign-in, ends replaced, with no exchange and nothing stored.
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

// loginsAnswer is the answer of GET /api/v1/mcp/logins.
type loginsAnswer struct {
	// SecretsKey says whether kojo.yaml sets secrets.key, without which no
	// login is kept.
	SecretsKey bool                `json:"secrets_key"`
	Logins     []mcplogin.State    `json:"logins"`
	Leftovers  []mcplogin.Leftover `json:"leftovers"`
}

// mcpLogins is GET /api/v1/mcp/logins[?scope=org|repo:<id>]: the login of
// each server of the scope (a repository's settings/mcp merged over the
// org's) that signs in with OAuth or client credentials, each under the
// scope whose entry it signs in with, sorted by server; the stored logins
// that no entry signs in with any more (the scope's own, or every scope's
// when scope is left out, when the logins are the org's); and whether
// secrets.key is set. A repository that is no longer in repos has no
// servers of its own (ownMCPServers): the servers listed for it are the
// org's, and every login stored under its scope is a leftover. It reads
// the stored rows and the configuration, and dials nothing: no token,
// secret or sealed part is in the answer.
func (s *Server) mcpLogins(w http.ResponseWriter, r *http.Request) {
	if s.d.Config == nil {
		writeError(w, http.StatusServiceUnavailable, "no config: MCP servers' logins are not available")
		return
	}
	scope := r.URL.Query().Get("scope")
	leftScope := scope
	if scope == "" {
		scope = store.ScopeOrg
	}
	if !validScope(scope) {
		s.fail(w, r, bad("scope must be org or repo:<forge/owner/name>"))
		return
	}
	repo := ""
	if scope != store.ScopeOrg {
		repo = scope[len("repo:"):]
	}
	if repo != "" && !s.configuredRepo(repo) {
		// No servers of its own (ownMCPServers): its logins are leftovers,
		// and the servers that apply are the org's.
		repo = ""
	}
	mcp := s.d.Config.Snapshot(repo).MCP
	names := make([]string, 0, len(mcp.Servers))
	for n, srv := range mcp.Servers {
		if k := srv.LoginKind(); k == "oauth" || k == "client_credentials" {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	out := loginsAnswer{SecretsKey: s.d.Logins.HasKey(), Logins: make([]mcplogin.State, 0, len(names))}
	for _, n := range names {
		st, err := s.d.Logins.State(r.Context(), mcp.LoginScope(n, repo), n, mcp.Servers[n])
		if err != nil {
			s.loginFailed(w, r, err)
			return
		}
		out.Logins = append(out.Logins, st)
	}
	left, err := s.d.Logins.Leftovers(r.Context(), leftScope, s.ownMCPServers)
	if err != nil {
		s.loginFailed(w, r, err)
		return
	}
	out.Leftovers = left
	writeJSON(w, http.StatusOK, out)
}

// ownMCPServers are the servers of scope's own settings/mcp as it is now,
// and false when the scope has none: no such object, one that does not
// decode, or a repository that is not in repos, whose settings/mcp may
// still be active but which has no servers of its own (a disabled
// repository is still configured and keeps them). It is the one rule of
// the logins API: Connect, the callback and Leftovers ask it, and the
// listing asks configuredRepo as it does, so every login stored under such
// a scope is one without a server, and none is made there.
func (s *Server) ownMCPServers(scope string) (map[string]config.MCPServer, bool) {
	if repo, ok := strings.CutPrefix(scope, "repo:"); ok && !s.configuredRepo(repo) {
		return nil, false
	}
	v, ok := s.ownMCPObject(scope)
	return v.Servers, ok
}

// configuredRepo reports whether repo is in the org's repos object, enabled
// or not.
func (s *Server) configuredRepo(repo string) bool {
	if s.d.Config == nil {
		return false
	}
	_, ok := s.d.Config.Snapshot("").Repos.Repos[repo]
	return ok
}

// logoutMCP is DELETE /api/v1/mcp/logins?scope=&server=: the login of the
// server called server in scope (org by default) is removed, and its
// tokens revoked where the authorization server has a revocation endpoint,
// best effort (mcplogin.Resolver.Disconnect). An admin's API token may do
// it, as a person may. It answers {removed: true, revoked}; no login is
// 404, and the other errors are loginFailed's.
func (s *Server) logoutMCP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	scope, server := q.Get("scope"), q.Get("server")
	if scope == "" {
		scope = store.ScopeOrg
	}
	switch {
	case !validScope(scope):
		s.fail(w, r, bad("scope must be org or repo:<forge/owner/name>"))
		return
	case !config.MCPNameRE.MatchString(server):
		s.fail(w, r, bad("server must be the name of an MCP server of settings/mcp"))
		return
	}
	revoked, err := s.d.Logins.Disconnect(r.Context(), scope, server, identity(r).Actor())
	if err != nil {
		s.loginFailed(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"removed": true, "revoked": revoked})
}

// credentials is GET /api/v1/credentials: the name, type and hosts of each
// credential of kojo.yaml, sorted by name (config.Boot.CredentialList), for
// the settings page's credential select. Nothing else of a credential is shown: no value,
// username, file path, client ID or token host.
func (s *Server) credentials(w http.ResponseWriter, _ *http.Request) {
	list := []config.CredentialInfo{}
	if s.d.Boot != nil {
		list = s.d.Boot.CredentialList()
	}
	writeJSON(w, http.StatusOK, list)
}
