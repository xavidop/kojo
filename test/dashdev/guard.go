package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"sync"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
)

// demoOnly is the demo's answer to a sign-in it does not start.
const demoOnly = "the demo signs in to its own fake server only"

// loginGuard keeps the demo's sign-ins on this machine. Connect is the
// server's own route, and the demo runs in dev mode, where the server dials
// any address: a person who switched a seeded server (linear, at
// mcp.linear.app) to OAuth and pressed Connect would have the demo read that
// host's metadata, register a client there and send the browser to it. So
// Connect reaches the server's route only for an entry that signs in on
// loopback (loopbackOnly), and is answered before it otherwise, in the
// route's own shape (400, {"error": demoOnly}), which the page shows as it
// shows any refusal. Anything the guard cannot read as a Connect for such an
// entry (no entry of that name in the scope's own settings/mcp, a body that
// is not one) gets the same answer, even where the route would refuse it in
// other words.
//
// The guard's look at the entry and the route's own read of it have to see
// the same entry, so a Connect holds mu for writing from the look to its
// answer (its body is read before), and every request that can write (any
// method but GET and HEAD) holds it for reading: a save of settings/mcp
// cannot land in between.
//
// Known and accepted: only the server's address and its oauth.issuer are
// looked at. A service on loopback whose metadata names an authorization
// server on another host (or a token, registration or revocation endpoint
// there) is not caught. In the demo only the fake listens on loopback, and
// it names itself.
type loginGuard struct {
	cfg *config.Manager
	mu  sync.RWMutex
}

// connect is the guard in front of POST /api/v1/mcp/logins/connect.
func (g *loginGuard) connect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// What the route's own decode reads: the first 4 MiB, read before
		// the lock, so a body that is slow to come holds no other write.
		body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		g.mu.Lock()
		defer g.mu.Unlock()
		if err != nil || !g.allows(body) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": demoOnly})
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		next.ServeHTTP(w, r)
	})
}

// writes is the guard in front of every other route: a request that can
// write waits for a Connect being looked at and started.
func (g *loginGuard) writes(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			g.mu.RLock()
			defer g.mu.RUnlock()
		}
		next.ServeHTTP(w, r)
	})
}

// allows reports whether body is a Connect, as the route decodes it, for an
// entry of the scope's own settings/mcp that signs in on loopback.
func (g *loginGuard) allows(body []byte) bool {
	var req struct {
		Scope  string `json:"scope"`
		Server string `json:"server"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil {
		return false
	}
	if req.Scope == "" {
		req.Scope = store.ScopeOrg
	}
	servers, ok := g.cfg.OwnMCPServers(req.Scope)
	if !ok {
		return false
	}
	srv, ok := servers[req.Server]
	return ok && loopbackOnly(srv)
}

// loopbackOnly reports whether the hosts kōjō dials first for srv's login
// are loopback IP literals: the host of its url, and of its oauth.issuer
// when that is set. A name does not count, not even localhost, because it
// needs a lookup.
func loopbackOnly(srv config.MCPServer) bool {
	if !loopbackURL(srv.URL) {
		return false
	}
	return srv.OAuth == nil || srv.OAuth.Issuer == "" || loopbackURL(srv.OAuth.Issuer)
}

func loopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	a, err := netip.ParseAddr(u.Hostname())
	return err == nil && a.IsLoopback()
}
