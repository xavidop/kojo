package mcplogin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"golang.org/x/oauth2"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
)

// The statuses of a server's login, as State gives them.
const (
	// StateConnected is a login a dial uses: a stored one that is
	// connected and matches the entry, or client credentials, which a dial
	// asks for itself.
	StateConnected = "connected"
	// StateNotConnected is a server with no login it matches: none stored,
	// a sign-in not finished, or one made for what the entry no longer
	// names (a leftover).
	StateNotConnected = "not_connected"
	// StateNeedsLogin is a login that lost its grant: an admin connects the
	// server again.
	StateNeedsLogin = "needs_login"
	// StateNoKey is a stored login kōjō cannot open: secrets.key is not
	// set, or the login is sealed under a key kojo.yaml no longer lists.
	StateNoKey = "no_key"
)

// reasonNoServer is a leftover whose scope has no entry of its name.
const reasonNoServer = "no server of this name"

// State is what the settings page, the CLI and doctor show of a url
// server's login. Everything in it is in clear in the row, or fixed words:
// no token, no secret. Kind is the entry's (MCPServer.LoginKind); Status
// is one of the State constants for oauth and client_credentials, and
// empty for the kinds that keep no login (none, credential).
type State struct {
	Scope  string `json:"scope"`
	Server string `json:"server"`
	Kind   string `json:"kind"`
	Status string `json:"status"`
	// The rest is the row's, for a login the entry matches that is
	// connected, needs a login again, or is sealed under a key kojo.yaml
	// no longer lists.
	Issuer      string    `json:"issuer,omitempty"`
	Account     string    `json:"account,omitempty"`
	ConnectedBy string    `json:"connected_by,omitempty"`
	ConnectedAt time.Time `json:"connected_at,omitzero"`
	// Expiry is when the access token expires; zero when the provider did
	// not say.
	Expiry time.Time `json:"expiry,omitzero"`
	// Refreshable is whether a refresh token is stored: without one the
	// login lasts until Expiry.
	Refreshable bool     `json:"refreshable,omitempty"`
	Scopes      []string `json:"scopes,omitempty"`
	// LastFailure is the row's last failure, in fixed words.
	LastFailure string `json:"last_failure,omitempty"`
}

// Leftover is a stored login that no entry signs in with any more: its
// server was removed from its scope's settings/mcp, or its url, issuer or
// client changed, or it no longer signs in with OAuth. It is kept, unused,
// until an admin removes it (Disconnect), so a rollback of settings/mcp
// needs no new sign-in.
type Leftover struct {
	Scope       string    `json:"scope"`
	Server      string    `json:"server"`
	Resource    string    `json:"resource,omitempty"`
	Issuer      string    `json:"issuer,omitempty"`
	ConnectedBy string    `json:"connected_by,omitempty"`
	ConnectedAt time.Time `json:"connected_at,omitzero"`
	// Reason says, in fixed words, why no entry signs in with it.
	Reason string `json:"reason"`
}

// HasKey reports whether secrets.key is set: without it nothing an OAuth
// sign-in gives can be stored or used. A nil resolver has none.
func (r *Resolver) HasKey() bool { return r != nil && r.d.Keys != nil }

// HasStore reports whether the resolver has a store: without one no OAuth
// sign-in is kept or read, and State cannot tell a server that is not
// connected from one whose login it could not read. A nil resolver has
// none.
func (r *Resolver) HasStore() bool { return r != nil && r.d.Store != nil }

// CallbackReady reports whether server.public_url is an address an
// authorization server may send a sign-in back to: https with a host, or
// in dev mode http with one. Begin refuses to start a sign-in otherwise. A
// nil resolver has none.
func (r *Resolver) CallbackReady() bool { return r != nil && r.callbackAddress() }

// UnderPreviousKeys counts the stored logins with a part sealed under one
// of secrets.previous_keys and not under secrets.key: those Reseal seals
// again at a start, which a server still on the previous key during a
// rollout may have written since. It reads the rows' key IDs and opens no
// seal. Without secrets.key or a store it is 0. A database that fails is
// kōjō's own failure (no Kind).
func (r *Resolver) UnderPreviousKeys(ctx context.Context) (int, error) {
	if r.d.Keys == nil || r.d.Store == nil {
		return 0, nil
	}
	rows, err := r.d.Store.ListMCPLogins(ctx, "")
	if err != nil {
		return 0, r.logged("", "", &Error{Msg: "kōjō could not read the logins of the MCP servers from its database", cause: err})
	}
	n := 0
	for i := range rows {
		if r.stale(rows[i].Sealed, rows[i].KeyID) || r.stale(rows[i].Pending, rows[i].PendingKeyID) {
			n++
		}
	}
	return n, nil
}

// State is the state of the login of the url server called name in scope
// (the scope whose settings/mcp holds its entry, srv): the stored row
// compared with the entry as it is now (match). It reads the row and
// nothing else: it dials nothing, asks no token and opens no seal. A
// client_credentials server keeps no row and is connected (whether its
// token comes is the dial's to say); a server whose login is none or a
// credential has no status. A database that fails is kōjō's own failure
// (no Kind).
func (r *Resolver) State(ctx context.Context, scope, name string, srv config.MCPServer) (State, error) {
	st := State{Scope: scope, Server: name, Kind: srv.LoginKind()}
	switch st.Kind {
	case "client_credentials":
		st.Status = StateConnected
		return st, nil
	case "oauth":
	default:
		return st, nil
	}
	if r.d.Keys == nil {
		st.Status = StateNoKey
		return st, nil
	}
	st.Status = StateNotConnected
	if r.d.Store == nil {
		return st, nil
	}
	l, err := r.d.Store.GetMCPLogin(ctx, scope, name)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return st, nil
	case err != nil:
		return State{}, r.logged(scope, name, &Error{Msg: fmt.Sprintf("kōjō could not read the login of the MCP server %s from its database", name), cause: err})
	}
	if _, ok := r.match(l, srv); !ok {
		return st, nil
	}
	switch l.Status {
	case store.MCPLoginConnected:
		st.Status = StateConnected
		if !r.d.Keys.Knows(l.KeyID) {
			// The dial's answer too (openLogin): NoKey.
			st.Status = StateNoKey
		}
	case store.MCPLoginNeedsLogin:
		st.Status = StateNeedsLogin
	default:
		// A sign-in that has not finished.
		return st, nil
	}
	st.Issuer, st.Account, st.ConnectedBy, st.ConnectedAt = l.Issuer, l.Account, l.ConnectedBy, l.ConnectedAt
	st.Expiry, st.Refreshable, st.Scopes, st.LastFailure = l.Expiry, l.Refreshable, slices.Clone(l.Scopes), l.LastFailure
	return st, nil
}

// Leftovers lists the stored logins of scope, or of every scope for "",
// that no entry signs in with (match): own gives the servers of a scope's
// own settings/mcp, and false for a scope that has none, all of whose rows
// are then leftovers. A sign-in that has not finished counts as its
// entry's. It reads the rows and nothing else, and deletes nothing. A
// database that fails is kōjō's own failure (no Kind).
func (r *Resolver) Leftovers(ctx context.Context, scope string, own func(scope string) (map[string]config.MCPServer, bool)) ([]Leftover, error) {
	out := []Leftover{}
	if r.d.Store == nil {
		return out, nil
	}
	rows, err := r.d.Store.ListMCPLogins(ctx, scope)
	if err != nil {
		return nil, r.logged(scope, "", &Error{Msg: "kōjō could not read the logins of the MCP servers from its database", cause: err})
	}
	type servers struct {
		m  map[string]config.MCPServer
		ok bool
	}
	scopes := map[string]servers{}
	for i := range rows {
		l := &rows[i]
		s, seen := scopes[l.Scope]
		if !seen {
			s.m, s.ok = own(l.Scope)
			scopes[l.Scope] = s
		}
		reason := reasonNoServer
		if srv, has := s.m[l.Server]; s.ok && has {
			why, ok := r.match(l, srv)
			if ok {
				continue
			}
			reason = why
		}
		out = append(out, Leftover{Scope: l.Scope, Server: l.Server, Resource: l.Resource, Issuer: l.Issuer,
			ConnectedBy: l.ConnectedBy, ConnectedAt: l.ConnectedAt, Reason: reason})
	}
	return out, nil
}

// Disconnect removes the login of the server called server in scope, on
// behalf of actor: it deletes the row first, so a provider that hangs
// cannot keep the login in place and a sign-in under way stores nothing at
// its callback (storeLogin finds no row that holds its attempt), and then
// revokes the tokens the row held, best effort (revoke), on a context
// that outlives ctx's cancellation and is bounded by the flow's timeout.
// It audits mcp.logout by actor, with the scope, the server, the issuer
// and whether the tokens were revoked, and returns that. A server with no
// row (a client_credentials server among them) is NotFound, which is
// store.ErrNotFound as well; a database that fails is kōjō's own failure
// (no Kind).
func (r *Resolver) Disconnect(ctx context.Context, scope, server, actor string) (revoked bool, err error) {
	if r.d.Store == nil {
		return false, notFound("no login of %s in %s", server, scope)
	}
	l, err := r.d.Store.DeleteMCPLogin(ctx, scope, server)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return false, notFound("no login of %s in %s", server, scope)
	case err != nil:
		return false, r.logged(scope, server, &Error{Msg: fmt.Sprintf("kōjō could not delete the login of the MCP server %s from its database", server), cause: err})
	}
	bound, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.flowTimeout())
	defer cancel()
	revoked = r.revoke(bound, l, config.MCPServer{URL: l.Resource})

	detail, _ := json.Marshal(map[string]any{"scope": scope, "server": server, "issuer": l.Issuer, "revoked": revoked})
	if err := r.d.Store.AppendAudit(context.WithoutCancel(ctx), store.AuditEntry{Actor: actor, Action: "mcp.logout", Target: scope + "/" + server, Detail: detail}); err != nil {
		r.d.Log.Warn("mcp login: the audit entry could not be written", "server", server, "scope", scope, "err", err)
	}
	r.d.Log.Info("mcp login: disconnected", "server", server, "scope", scope, "revoked", revoked)
	return revoked, nil
}

// revoke sends the tokens of the deleted row l to its revocation endpoint
// (RFC 7009): the refresh token first, then the access token, each named
// by its token_type_hint. It reports whether a token was sent and every
// token sent was answered 200. Nothing is sent without a revocation endpoint, or from a row whose
// sealed part does not open (no secrets key, a key kojo.yaml no longer
// lists, a column edited outside kōjō): the endpoint and the tokens are
// believed only through the seal. The endpoint must pass checkEndpoint;
// the client authenticates as it was registered (revocationClient). The
// requests go through tokenClient(srv): Disconnect passes an entry with the
// row's resource only, so no client certificate (the entry that would name
// one may be gone), and discard the server's entry, whose certificate the
// code's exchange presented a moment before. Only the status and an OAuth
// error code of an answer reach the log.
func (r *Resolver) revoke(ctx context.Context, l *store.MCPLogin, srv config.MCPServer) bool {
	if l.RevocationEndpoint == "" || len(l.Sealed) == 0 {
		return false
	}
	s, err := r.openLogin(l)
	if err != nil {
		why := "its sealed part does not open"
		if KindOf(err) == NoKey {
			why = Message(err)
		}
		r.d.Log.Warn("mcp login: the login's tokens were not revoked: "+why, "server", l.Server, "scope", l.Scope)
		return false
	}
	if _, err := r.checkEndpoint(l.RevocationEndpoint); err != nil {
		r.d.Log.Warn("mcp login: the login's tokens were not revoked: "+Message(about("the revocation endpoint", err)), "server", l.Server, "scope", l.Scope)
		return false
	}
	id, secret, style, ok := r.revocationClient(l, s)
	if !ok {
		return false
	}
	c := r.tokenClient(srv)
	sent, revoked := 0, true
	for _, t := range [][2]string{{s.RefreshToken, "refresh_token"}, {s.AccessToken, "access_token"}} {
		if t[0] == "" {
			continue
		}
		sent++
		if !r.revokeToken(ctx, c, l, id, secret, style, t[0], t[1]) {
			revoked = false
		}
	}
	return revoked && sent > 0
}

// revokeToken posts one token to l's revocation endpoint with its hint,
// authenticating as id (and secret, when there is one) in style, and
// reports whether it was answered 200. A failure is logged as kōjō's
// transport saw it (failed): the status and an OAuth error code, never the
// answer's body.
func (r *Resolver) revokeToken(ctx context.Context, c *http.Client, l *store.MCPLogin, id, secret string, style oauth2.AuthStyle, token, hint string) bool {
	form := url.Values{"token": {token}, "token_type_hint": {hint}}
	if style == oauth2.AuthStyleInParams {
		form.Set("client_id", id)
		if secret != "" {
			form.Set("client_secret", secret)
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, l.RevocationEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		r.d.Log.Warn("mcp login: the revocation endpoint is not an address", "server", l.Server, "scope", l.Scope)
		return false
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if style == oauth2.AuthStyleInHeader {
		// RFC 6749 §2.3.1: both form-encoded, as at the token endpoint.
		req.SetBasicAuth(url.QueryEscape(id), url.QueryEscape(secret))
	}
	nc, a := noting(c, maxAnswer)
	a.carrying(token, secret)
	resp, err := nc.Do(req)
	if err == nil {
		_, err = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	if err == nil && resp.StatusCode == http.StatusOK {
		return true
	}
	_ = r.failed(ctx, l.Server, "revoking the login's "+strings.ReplaceAll(hint, "_", " "), hostOfAddress(l.RevocationEndpoint), a)
	return false
}

// revocationClient is how a revocation authenticates, as the client was
// registered, as at a refresh (refreshClient): a dynamic registration as
// it was registered (its kept secret goes with it, the endpoint being
// bound to the seal); an oauth_client with the secret kojo.yaml holds now,
// in the stored style, only when its token_hosts list the revocation
// endpoint's host (revocationSecret); a client_id or kōjō's document with
// no secret, in the form. false when the client cannot authenticate there:
// nothing is then sent.
func (r *Resolver) revocationClient(l *store.MCPLogin, s sealedLogin) (id, secret string, style oauth2.AuthStyle, ok bool) {
	switch l.Registration {
	case store.MCPRegDynamic:
		if s.Client == nil || s.Client.ClientID != l.ClientID {
			r.d.Log.Warn("mcp login: the login's tokens were not revoked: its registration is not its client's", "server", l.Server, "scope", l.Scope)
			return "", "", 0, false
		}
		c, err := keptClient(s.Client)
		if err != nil {
			r.d.Log.Warn("mcp login: the login's tokens were not revoked: "+Message(err), "server", l.Server, "scope", l.Scope)
			return "", "", 0, false
		}
		return c.ID, c.Secret, c.AuthStyle, true
	case store.MCPRegClient:
		c, ok := r.revocationSecret(l)
		if !ok {
			r.d.Log.Warn("mcp login: the login's tokens were not revoked: no oauth_client credential with the login's client ID may be sent to the revocation endpoint (credentials.<name>.token_hosts)",
				"server", l.Server, "scope", l.Scope, "host", hostOfAddress(l.RevocationEndpoint))
			return "", "", 0, false
		}
		style = s.AuthStyle
		if style != oauth2.AuthStyleInHeader {
			style = oauth2.AuthStyleInParams
		}
		return c.ID, c.Secret, style, true
	}
	return l.ClientID, "", oauth2.AuthStyleInParams, true
}

// revocationSecret is the client of an oauth_client login at its
// revocation endpoint: the first of kojo.yaml's oauth_client credentials,
// by name, whose client ID is the row's and that secretClient lets go
// there (its hosts list the login's address, and its token_hosts the
// revocation endpoint's host). The entry that named the credential may be
// gone (a leftover), so the row's client ID, which the seal binds, finds
// it.
func (r *Resolver) revocationSecret(l *store.MCPLogin) (oauthClient, bool) {
	names := make([]string, 0, len(r.d.Credentials))
	for n, nc := range r.d.Credentials {
		if nc.Kind() == config.CredentialOAuthClient && nc.ClientID == l.ClientID {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	for _, n := range names {
		c, err := r.secretClient(l.Server, config.MCPServer{URL: l.Resource}, n, &discovery{TokenEndpoint: l.RevocationEndpoint})
		if err == nil {
			return c, true
		}
	}
	return oauthClient{}, false
}

// errUnchanged ends a re-seal's update without writing: the row moved
// since it was listed, or holds nothing to seal again.
var errUnchanged = errors.New("mcplogin: nothing to seal again")

// Reseal seals again under secrets.key every part of a stored login that
// is sealed under one of secrets.previous_keys: the sealed part with
// loginAAD of the row as it is stored, the pending part with pendingAAD,
// each holding the same bytes as before. Nothing else of the row changes.
// A part under a key kōjō does not know, or one that does not open (a
// column edited outside kōjō, or a pending part made for another address
// than the row's), is left as it is. Each row is sealed again holding it
// (UpdateMCPLogin), and only while its parts are still the ones listed: a
// row deleted meanwhile is not made again, and one a refresh or a sign-in
// wrote meanwhile was sealed under the current key by that write. It
// returns how many rows it wrote. Without secrets.key it does nothing. A
// database or a seal that fails is kōjō's own failure (no Kind), after the
// other rows were tried. A pass that ctx ends stops there, logs nothing,
// and returns the rows written so far with ctx's error.
func (r *Resolver) Reseal(ctx context.Context) (int, error) {
	if r.d.Keys == nil || r.d.Store == nil {
		return 0, nil
	}
	rows, err := r.d.Store.ListMCPLogins(ctx, "")
	switch {
	case ctx.Err() != nil:
		return 0, ctx.Err()
	case err != nil:
		return 0, r.logged("", "", &Error{Msg: "kōjō could not read the logins of the MCP servers from its database to seal them again", cause: err})
	}
	n := 0
	var errs []error
	for i := range rows {
		if ctx.Err() != nil {
			return n, ctx.Err()
		}
		listed := &rows[i]
		if !r.stale(listed.Sealed, listed.KeyID) && !r.stale(listed.Pending, listed.PendingKeyID) {
			continue
		}
		_, err := r.d.Store.UpdateMCPLogin(ctx, listed.Scope, listed.Server, func(l *store.MCPLogin) error {
			if !bytes.Equal(l.Sealed, listed.Sealed) || l.KeyID != listed.KeyID ||
				!bytes.Equal(l.Pending, listed.Pending) || l.PendingKeyID != listed.PendingKeyID {
				return errUnchanged
			}
			changed := false
			if r.stale(l.Sealed, l.KeyID) {
				sealed, keyID, ok, err := r.sealAgain(l, "sealed", l.Sealed, loginAAD(l), l.KeyID)
				if err != nil {
					return err
				}
				if ok {
					l.Sealed, l.KeyID, changed = sealed, keyID, true
				}
			}
			if r.stale(l.Pending, l.PendingKeyID) {
				sealed, keyID, ok, err := r.sealAgain(l, "pending", l.Pending, pendingAAD(l.Scope, l.Server, l.Resource), l.PendingKeyID)
				if err != nil {
					return err
				}
				if ok {
					l.Pending, l.PendingKeyID, changed = sealed, keyID, true
				}
			}
			if !changed {
				return errUnchanged
			}
			return nil
		})
		switch {
		case err == nil:
			n++
		case errors.Is(err, errUnchanged):
		case ctx.Err() != nil:
			return n, ctx.Err()
		default:
			errs = append(errs, err)
			r.d.Log.Error("mcp login: a login could not be sealed again under the current key", "server", listed.Server, "scope", listed.Scope, "err", err)
		}
	}
	if len(errs) > 0 {
		return n, &Error{Msg: fmt.Sprintf("kōjō could not seal %d logins of MCP servers again under the current key", len(errs)), cause: errors.Join(errs...)}
	}
	return n, nil
}

// stale reports whether a part sealed under keyID is to be sealed again:
// there is one, and keyID is a previous key the keyring knows.
func (r *Resolver) stale(part []byte, keyID string) bool {
	return len(part) > 0 && !r.d.Keys.IsCurrent(keyID) && r.d.Keys.Knows(keyID)
}

// sealAgain opens the part of l sealed under keyID with aad and seals the
// same bytes under the current key. ok is false, with a warning, for a
// part that does not open; err is a seal that failed.
func (r *Resolver) sealAgain(l *store.MCPLogin, what string, part, aad []byte, keyID string) (sealed []byte, newKeyID string, ok bool, err error) {
	plain, err := r.d.Keys.Open(part, aad, keyID)
	if err != nil {
		r.d.Log.Warn("mcp login: a login's "+what+" part does not open, and is left under its key", "server", l.Server, "scope", l.Scope)
		return nil, "", false, nil
	}
	sealed, newKeyID, err = r.d.Keys.Seal(plain, aad)
	if err != nil {
		return nil, "", false, sealFailed(err)
	}
	return sealed, newKeyID, true, nil
}
