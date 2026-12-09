package mcplogin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/oauth2"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcpclient"
	"github.com/xavidop/kojo/internal/store"
)

// The reasons match gives for a stored login that the entry, as it is now,
// does not sign in with.
const (
	reasonNotOAuth = "the server no longer signs in with OAuth"
	reasonAddress  = "the server's address changed"
	reasonClient   = "the server names another issuer or client"
)

// What a login's row keeps as its last failure (store.MCPLogin.LastFailure),
// in fixed words.
const (
	// lostGrant and lostExpired are the failures of a login that lost its
	// grant (needs_login).
	lostGrant   = "the provider refused the refresh token (invalid_grant)"
	lostExpired = "the sign-in expired and the provider gave no refresh token"
	// refreshFailed starts the failure of a refresh the provider refused
	// for another reason; the login stays connected. A refresh that
	// succeeds later clears it (writeRefresh).
	refreshFailed = "refresh failed: "
	// moreScope is a 403 that asked for more scope. A refresh leaves it:
	// a refresh grants no scope.
	moreScope = "the server asked for more scope"
)

// Bounds of a stored login's use.
const (
	// refreshMargin is how much of an access token must be left for a
	// request to be sent with it; with less, the login is refreshed first.
	// A token that lives two minutes or less needs half its lifetime
	// (loginMargin).
	refreshMargin = time.Minute
	// maxShownScope bounds the scope a 403's challenge asks for that the
	// last failure repeats.
	maxShownScope = 256
	// renewAgainAfter is how long a dial does not try again a renewal that
	// failed for the same token: the requests of one call (the SDK's
	// server/discover, then initialize) share its error, and it is asked
	// and counted once. A later call, or the next dial, asks again. It is
	// also how long a 401 for the token a 401 renewed is the server's
	// answer; after it, such a 401 renews the token again.
	renewAgainAfter = 10 * time.Second
)

// Ends of an update of a login's row that write nothing.
var (
	// errNoWrite: the row holds what is wanted already (a token another
	// dial refreshed), or the update failed in a way that changes nothing.
	errNoWrite = errors.New("mcplogin: nothing to write")
	// errGone: the row is not the connected login the dial read (deleted,
	// disconnected, lost or replaced meanwhile). UpdateMCPLogin would make
	// a deleted row anew.
	errGone = errors.New("mcplogin: the login is no longer connected")
	// errRefusedAgain is a 401 for the token a 401 already renewed: the
	// server's answer.
	errRefusedAgain = errors.New("mcplogin: the server refused the renewed token too")
	// errNothingToRefresh is a 401 for a login with no refresh token whose
	// access token is not yet due: the 401 stays the answer.
	errNothingToRefresh = errors.New("mcplogin: the login has no refresh token")
)

// notConnectedErr is the error of a login that cannot be used.
func notConnectedErr() error { return &Error{Kind: NotConnected, Msg: notConnected} }

// match compares a stored login with the entry it would be used for, as
// the entry is now: an oauth block with the authorization code grant (else
// "the server no longer signs in with OAuth"); the row's resource, the
// entry's url without query or fragment (else "the server's address
// changed"); the issuer the entry names, if it names one, and the client
// it names, as the client the row signed in as (else "the server names
// another issuer or client"). A changed query of the url, or an issuer and
// a client the entry leaves to discovery, still match. The row's status is
// not compared: a login that matches may still be one that cannot be used.
// The dial, the read API and doctor ask it, so they agree.
func (r *Resolver) match(row *store.MCPLogin, srv config.MCPServer) (reason string, ok bool) {
	switch {
	case srv.URL == "" || srv.LoginKind() != "oauth":
		return reasonNotOAuth, false
	case srv.Resource() != row.Resource:
		return reasonAddress, false
	}
	o := srv.OAuth
	if o.Issuer != "" && strings.TrimSuffix(o.Issuer, "/") != strings.TrimSuffix(row.Issuer, "/") {
		return reasonClient, false
	}
	if !r.sameClient(row, o) {
		return reasonClient, false
	}
	return "", true
}

// sameClient reports whether the client the row signed in as is the one
// the oauth block o names: a client_id for a client registered by hand
// (manual); an oauth_client credential whose client ID is the row's
// (client); neither for kōjō's document or a dynamic registration, whose
// kind the block may name (registration), or leave to auto. The document's
// address is not compared: a changed server.public_url shows as a refresh
// that fails.
func (r *Resolver) sameClient(row *store.MCPLogin, o *config.MCPOAuth) bool {
	switch row.Registration {
	case store.MCPRegManual:
		return o.Client == "" && o.ClientID != "" && o.ClientID == row.ClientID
	case store.MCPRegClient:
		if o.ClientID != "" || o.Client == "" {
			return false
		}
		nc, ok := r.lookup(o.Client)
		return ok && nc.Kind() == config.CredentialOAuthClient && nc.ClientID == row.ClientID
	case store.MCPRegDocument, store.MCPRegDynamic:
		reg := o.RegistrationOrDefault()
		return o.Client == "" && o.ClientID == "" && (reg == config.RegistrationAuto || reg == row.Registration)
	}
	return false
}

// storedLogin is the login an admin stored for the url server called name
// in scope through its oauth block (Connect). It is used only when its row
// is connected and matches the entry as it is now (match); nothing is
// discovered at a dial. Its requests carry the access token, which is
// refreshed under the row (renew) when less of it is left than its
// margin (loginMargin: a minute, or half the token's lifetime when that is
// less), and once after a 401 for it. Without secrets.key, or with a row sealed
// under a key kojo.yaml does not list, it is NoKey; any other login that
// cannot be used is NotConnected with the note of a server not connected.
// A database that fails is kōjō's own failure (no Kind).
func (r *Resolver) storedLogin(ctx context.Context, scope, name string, srv config.MCPServer) (*Login, error) {
	if r.d.Keys == nil {
		return nil, &Error{Kind: NoKey, Msg: "no secrets key: set secrets.key in kojo.yaml"}
	}
	if r.d.Store == nil {
		return nil, notConnectedErr()
	}
	l, err := r.d.Store.GetMCPLogin(ctx, scope, name)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil, notConnectedErr()
	case err != nil:
		return nil, r.logged(scope, name, &Error{Msg: fmt.Sprintf("kōjō could not read the login of the MCP server %s from its database", name), cause: err})
	}
	if reason, ok := r.match(l, srv); !ok {
		r.d.Log.Debug("mcp login: the stored login is not used", "server", name, "scope", scope, "reason", reason)
		return nil, notConnectedErr()
	}
	if l.Status != store.MCPLoginConnected {
		return nil, notConnectedErr()
	}
	s, err := r.openLogin(l)
	if err != nil {
		return nil, err
	}
	a := &storedAuth{r: r, scope: scope, name: name, srv: srv, seen: &seen{}, access: s.AccessToken, expiry: l.Expiry, bare: s.RefreshToken == "", margin: loginMargin(s.Lifetime)}
	a.seen.add(s.AccessToken, s.RefreshToken)
	var regSecret []string
	if s.Client != nil && s.Client.ClientSecret != "" {
		regSecret = []string{s.Client.ClientSecret}
	}
	return newLogin("oauth", a, func() []string { return append(a.seen.list(), regSecret...) }), nil
}

// openLogin opens a connected row's sealed part: NoKey when its key is
// not one kojo.yaml lists, NotConnected when it does not open or holds
// tokens kōjō does not keep.
func (r *Resolver) openLogin(l *store.MCPLogin) (sealedLogin, error) {
	var s sealedLogin
	switch {
	case r.d.Keys == nil:
		return s, &Error{Kind: NoKey, Msg: "no secrets key: set secrets.key in kojo.yaml"}
	case !r.d.Keys.Knows(l.KeyID):
		return s, &Error{Kind: NoKey, Msg: "its login is sealed with a key kojo.yaml does not list: add it to secrets.previous_keys or connect again"}
	}
	err := r.openJSON(l.Sealed, loginAAD(l), l.KeyID, &s)
	if err != nil || !tokenValue(s.AccessToken) || s.RefreshToken != "" && !tokenValue(s.RefreshToken) {
		r.d.Log.Warn("mcp login: the login's sealed part does not open, or holds no token kōjō keeps", "server", l.Server, "scope", l.Scope)
		return sealedLogin{}, notConnectedErr()
	}
	return s, nil
}

// due reports whether an access token that expires at expiry has less
// than margin left (loginMargin). A zero expiry (the token answer had no
// expires_in) is never due: the token is used until a 401.
func (r *Resolver) due(expiry time.Time, margin time.Duration) bool {
	return !expiry.IsZero() && expiry.Sub(r.d.Now()) < margin
}

// loginMargin is how much of a stored login's access token that lived
// lifetime when it was given must be left for it to be used: as for a
// client credentials token (tokenMargin), the lesser of refreshMargin and
// half its lifetime, so a token that lives a minute or less is not
// refreshed before every request. Without a lifetime (no expires_in, or a
// sealed part from before it was kept), refreshMargin.
func loginMargin(lifetime time.Duration) time.Duration {
	if lifetime <= 0 {
		return refreshMargin
	}
	return tokenMargin(lifetime)
}

// renewGuard holds a dial's rules for renewing its token, the same for a
// stored login (storedAuth) and a client credentials one
// (clientCredsAuth), on the resolver's clock: a 401 renews the token once,
// and a 401 for the token that renewal gave, within renewAgainAfter of it,
// is the server's answer (unauthorized); a renewal of a token that failed
// is not tried again for renewAgainAfter and fails again with its error
// (recent, failed, succeeded).
type renewGuard struct {
	mu sync.Mutex
	// retried is the token a 401 renewed, at retriedAt: a 401 for it too
	// within renewAgainAfter is the server's answer.
	retried   string
	retriedAt time.Time
	// failErr is the error of the last renewal of the token failedFor,
	// which failed at failedAt: recent gives it again for renewAgainAfter.
	failedFor string
	failedAt  time.Time
	failErr   error
}

// unauthorized is a Refresher's Unauthorized for a dial whose renewal is
// renew: errRefusedAgain for a 401 for the token a 401 renewed less than
// renewAgainAfter before now; otherwise the token the refused request
// carried is renewed, and the token renew gives is remembered with the
// time.
func (g *renewGuard) unauthorized(ctx context.Context, now func() time.Time, refused *http.Request, renew func(context.Context, string) (string, error)) error {
	used := bearerToken(refused.Header.Get("Authorization"))
	g.mu.Lock()
	again := used == g.retried && now().Sub(g.retriedAt) < renewAgainAfter
	g.mu.Unlock()
	if again {
		return errRefusedAgain
	}
	token, err := renew(ctx, used)
	if err != nil {
		return err
	}
	g.mu.Lock()
	g.retried, g.retriedAt = token, now()
	g.mu.Unlock()
	return nil
}

// recent is the error of a renewal of used that failed less than
// renewAgainAfter before now, nil when there is none: the renewal then
// fails again with it, and nothing is asked.
func (g *renewGuard) recent(now time.Time, used string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.failErr != nil && g.failedFor == used && now.Sub(g.failedAt) < renewAgainAfter {
		return g.failErr
	}
	return nil
}

// failed records that the renewal of used failed at now with err.
func (g *renewGuard) failed(now time.Time, used string, err error) {
	g.mu.Lock()
	g.failedFor, g.failedAt, g.failErr = used, now, err
	g.mu.Unlock()
}

// succeeded forgets the last failed renewal: a renewal succeeded.
func (g *renewGuard) succeeded() {
	g.mu.Lock()
	g.failErr = nil
	g.mu.Unlock()
}

var (
	_ mcpclient.Refresher    = (*storedAuth)(nil)
	_ mcpclient.ScopeWatcher = (*storedAuth)(nil)
)

// storedAuth is a stored login's mcpclient.Auth, one per dial: a
// Refresher and a ScopeWatcher. What dials share is the row.
type storedAuth struct {
	r           *Resolver
	scope, name string
	srv         config.MCPServer
	// seen keeps the tokens this dial was given, before and after a
	// refresh: the login's secrets.
	seen *seen

	mu sync.Mutex
	// access and expiry are the token this dial sends and when it expires;
	// bare is true when the login has no refresh token to renew it with.
	access string
	expiry time.Time
	bare   bool
	// margin is how much of access must be left for it to be used
	// (loginMargin).
	margin time.Duration
	// guard holds the dial's 401 and failed-renewal rules.
	guard renewGuard
}

// Authorize sets the access token, renewed first when it is due. A token
// with no refresh token is sent as it is until its expiry: in its last
// margin there is nothing to renew it with, and at its expiry the renewal
// finds the login lost.
func (a *storedAuth) Authorize(req *http.Request) error {
	a.mu.Lock()
	token, expiry, bare, margin := a.access, a.expiry, a.bare, a.margin
	a.mu.Unlock()
	if a.r.due(expiry, margin) && (!bare || !a.r.d.Now().Before(expiry)) {
		var err error
		if token, err = a.renew(req.Context(), token); err != nil {
			return err
		}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return nil
}

// Unauthorized renews the token after a 401 for it, once: a 401 for the
// token that renewal gave, within renewAgainAfter of it on the resolver's
// clock, is the server's answer. A request refused with a token the row no
// longer holds takes the row's.
func (a *storedAuth) Unauthorized(ctx context.Context, refused *http.Request) error {
	return a.guard.unauthorized(ctx, a.r.d.Now, refused, a.renew)
}

// bearerToken is the token of an Authorization header's Bearer value.
func bearerToken(v string) string {
	scheme, token, ok := strings.Cut(v, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

// Forbidden records a 403 that asks for more scope (RFC 6750's
// insufficient_scope) as the row's last failure, naming the scope when it
// is a list of scope tokens that holds none of the login's secrets
// (loginSecrets, and the tokens the dial was given): a server can write
// the bearer token it got there. The note is written only to the login the
// refused request was sent with: a row that is connected, still matches
// the entry the dial used, and holds the access token the request carried.
// Any other row is left as it is: one deleted meanwhile (the update would
// make it anew), a newer sign-in's or refresh's, a disconnected one. The
// update waits for the row at most flowTimeout, behind a refresh that
// holds it. Nobody is asked: the call fails.
func (a *storedAuth) Forbidden(ctx context.Context, refused *http.Request, challenges []string) {
	note, ok := scopeNote(challenges)
	if !ok {
		return
	}
	r := a.r
	a.r.d.Log.Warn("mcp login: the server asked for more scope", "server", a.name, "scope", a.scope)
	used := bearerToken(refused.Header.Get("Authorization"))
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.flowTimeout())
	defer cancel()
	_, err := r.d.Store.UpdateMCPLogin(ctx, a.scope, a.name, func(l *store.MCPLogin) error {
		if l.Status != store.MCPLoginConnected {
			return errGone
		}
		if _, ok := r.match(l, a.srv); !ok {
			return errGone
		}
		s, err := r.openLogin(l)
		if err != nil || s.AccessToken != used {
			return errGone
		}
		n := note
		if Redact(n, r.loginSecrets(a.srv, s, a.seen.list()...)) != n {
			// The server wrote a secret of the login into the scope it
			// asked for: the row keeps the fixed words.
			n = moreScope
		}
		if l.LastFailure == n {
			return errNoWrite
		}
		l.LastFailure = n
		return nil
	})
	if err != nil && !errors.Is(err, errNoWrite) && !errors.Is(err, errGone) {
		r.d.Log.Error("mcp login: the login's last failure could not be stored", "server", a.name, "scope", a.scope, "err", err)
	}
}

// loginSecrets is every secret of a stored login that a text a server or
// an authorization server chose must not hold: its tokens, the secret of
// its dynamic registration, the kojo.yaml credentials its entry names
// (the oauth client's, a header's), and extra.
func (r *Resolver) loginSecrets(srv config.MCPServer, s sealedLogin, extra ...string) []string {
	out := append([]string{s.AccessToken, s.RefreshToken}, extra...)
	if s.Client != nil {
		out = append(out, s.Client.ClientSecret)
	}
	names := []string{srv.Credential}
	if srv.OAuth != nil {
		names = append(names, srv.OAuth.Client)
	}
	return append(out, r.Secrets(names...)...)
}

// scopeNote is the last failure of a 403 whose challenges ask for more
// scope: the scope named when it is one or more scope tokens (RFC 6749
// §3.3) one space apart, in at most maxShownScope bytes, else moreScope
// alone. false when no Bearer challenge says insufficient_scope.
func scopeNote(challenges []string) (string, bool) {
	cs, err := oauthex.ParseWWWAuthenticate(challenges)
	if err != nil {
		return "", false
	}
	for _, c := range cs {
		if c.Scheme != "bearer" || c.Params["error"] != "insufficient_scope" {
			continue
		}
		if s := c.Params["scope"]; shownScope(s) {
			return moreScope + ": " + s, true
		}
		return moreScope, true
	}
	return "", false
}

// shownScope reports whether s is scope tokens one space apart, in at most
// maxShownScope bytes: words a page may show as they are.
func shownScope(s string) bool {
	if s == "" || len(s) > maxShownScope {
		return false
	}
	for _, tok := range strings.Split(s, " ") {
		if tok == "" || strings.ContainsFunc(tok, notScopeChar) {
			return false
		}
	}
	return true
}

// renewal is what one renewal found, for after the row is let go.
type renewal struct {
	// token, refresh and expiry are the dial's tokens from now on, and
	// lifetime how long the access token lived when it was given.
	token, refresh string
	expiry         time.Time
	lifetime       time.Duration
	// outcome is what Deps.OnRefresh is told: ok, failed or lost; "" when
	// nobody was asked.
	outcome string
	// lost is the last failure of a login that lost its grant.
	lost string
	// fail is the dial's error.
	fail error
	// from is the sealed part a refresh that the provider answered was
	// sent from: its tokens, and what the new sealed part keeps of it.
	from sealedLogin
}

// The outcomes of a refresh, as Deps.OnRefresh and the metric name them.
const (
	outcomeOK     = "ok"
	outcomeFailed = "failed"
	outcomeLost   = "lost"
)

// renew gives the token this dial sends from now on, holding the login's
// row (UpdateMCPLogin): the row's own when it holds a newer one than used
// that is not due, which another dial or kōjō server refreshed (nobody is
// asked); else one a refresh at the stored token endpoint gives, written
// before the row is let go. The update and the request run on ctx without
// its cancellation and with the resolver's own bound (refreshBound), so a
// caller that goes away does not leave a rotated refresh token unwritten.
// A login whose grant is gone (invalid_grant, or expired with no refresh
// token) becomes needs_login and is audited mcp.login.lost by kojo; the
// audit entry and Deps.OnRefresh come after the row is let go. A renewal
// of used that failed less than renewAgainAfter ago fails again with its
// error, and nothing is asked. A bound that ends while the refresh waits
// for the row (another update holds it) or for a database connection (the
// store's budget is held by leads, campaign updates and other refreshes)
// is a refresh that waited too long (Upstream), not a database that
// failed. New tokens whose write fails are written once more
// (storeRefresh); when that fails too the dial fails with kōjō's own error
// and the tokens are lost.
func (a *storedAuth) renew(ctx context.Context, used string) (string, error) {
	r := a.r
	if err := a.guard.recent(r.d.Now(), used); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.refreshBound())
	defer cancel()
	var res renewal
	entered := false
	_, err := r.d.Store.UpdateMCPLogin(ctx, a.scope, a.name, func(l *store.MCPLogin) error {
		entered = true
		return r.refreshRow(ctx, a.name, a.srv, l, used, &res)
	})
	if err != nil && res.outcome == outcomeOK {
		// The provider answered with new tokens, and they were not written.
		r.d.Log.Warn("mcp login: a refreshed login could not be stored: kōjō writes it once more", "server", a.name, "scope", a.scope, "err", err)
		err = r.storeRefresh(ctx, a.scope, a.name, a.srv, &res, err)
	}
	switch {
	case errors.Is(err, errNoWrite):
	case errors.Is(err, errGone):
		r.d.Log.Info("mcp login: the login was disconnected or replaced before its refresh", "server", a.name, "scope", a.scope)
		res.fail = notConnectedErr()
	case !entered && errors.Is(err, context.DeadlineExceeded) && errors.Is(ctx.Err(), context.DeadlineExceeded):
		// The bound ended while another update held the row, or before
		// the store had a connection for the update.
		res.fail = r.waitedTooLong(a.scope, a.name)
	case err != nil:
		// The database failed: reading the row, or writing what was
		// refreshed. A refresh token the provider replaced is then lost.
		if res.outcome == outcomeOK {
			r.d.Log.Error("mcp login: a refreshed login could not be stored: the provider may have replaced its refresh token, so the next refresh can fail and the server need connecting again",
				"server", a.name, "scope", a.scope)
		}
		if res.outcome != "" {
			res.outcome = outcomeFailed
		}
		res.lost = ""
		res.fail = r.logged(a.scope, a.name, &Error{Msg: fmt.Sprintf("kōjō could not refresh the login of the MCP server %s: its database failed", a.name), cause: err})
	}
	if res.outcome != "" && r.d.OnRefresh != nil {
		r.d.OnRefresh(a.name, res.outcome)
	}
	if res.lost != "" {
		r.lost(ctx, a.scope, a.name, res.lost)
	}
	if res.fail != nil {
		a.guard.failed(r.d.Now(), used, res.fail)
		return "", res.fail
	}
	if res.outcome == outcomeOK {
		r.d.Log.Info("mcp login: refreshed", "server", a.name, "scope", a.scope)
	}
	a.mu.Lock()
	a.access, a.expiry, a.bare, a.margin = res.token, res.expiry, res.refresh == "", loginMargin(res.lifetime)
	a.mu.Unlock()
	a.guard.succeeded()
	a.seen.add(res.token, res.refresh)
	return res.token, nil
}

// refreshBound bounds a renewal: the wait for the row, the token request
// and the write.
func (r *Resolver) refreshBound() time.Duration { return 3 * r.flowTimeout() }

// refreshRow is renew's update of the row l, which it holds. It writes
// nothing (errGone) when the row is not the connected login the dial read
// and matched; takes the row's token when it is newer than used and not
// due (errNoWrite); makes a login with no refresh token needs_login once
// its expiry is reached (before that, its token is used as it is); and
// otherwise refreshes at the stored token endpoint, starting the request
// only when the bound leaves it its whole timeout and as much again for
// the write. A refresh that succeeds is written by writeRefresh. A failure
// that may pass (no answer, a timeout, 5xx, 408, 429) writes nothing;
// another refusal is the row's last failure; invalid_grant makes
// needs_login.
func (r *Resolver) refreshRow(ctx context.Context, name string, srv config.MCPServer, l *store.MCPLogin, used string, res *renewal) error {
	if l.Status != store.MCPLoginConnected {
		return errGone
	}
	if _, ok := r.match(l, srv); !ok {
		return errGone
	}
	s, err := r.openLogin(l)
	if err != nil {
		res.fail = err
		return errNoWrite
	}
	if s.AccessToken != used && !r.due(l.Expiry, loginMargin(s.Lifetime)) {
		res.token, res.refresh, res.expiry, res.lifetime = s.AccessToken, s.RefreshToken, l.Expiry, s.Lifetime
		return errNoWrite
	}
	if s.RefreshToken == "" {
		switch {
		case !l.Expiry.IsZero() && !r.d.Now().Before(l.Expiry):
			lose(l, lostExpired, res)
			return nil
		case s.AccessToken != used:
			// The row's own token, in its last margin: used as it is.
			res.token, res.expiry, res.lifetime = s.AccessToken, l.Expiry, s.Lifetime
			return errNoWrite
		}
		res.fail = errNothingToRefresh
		return errNoWrite
	}
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) < 2*r.flowTimeout() {
		res.fail = r.waitedTooLong(l.Scope, name)
		return errNoWrite
	}

	got, f := r.refreshAt(ctx, name, srv, l, s)
	switch {
	case f == nil:
	case f.refused:
		res.fail = f.err
		return errNoWrite
	case f.lost:
		res.outcome = outcomeLost
		lose(l, lostGrant, res)
		return nil
	case f.transient:
		res.outcome, res.fail = outcomeFailed, f.err
		return errNoWrite
	default:
		res.outcome, res.fail = outcomeFailed, f.err
		l.LastFailure = refreshFailed + f.note
		return nil
	}
	if got.refresh == "" {
		// No refresh_token in the answer: the one sent stays valid.
		got.refresh = s.RefreshToken
	}
	res.token, res.refresh, res.expiry, res.lifetime, res.from = got.access, got.refresh, got.expiry, got.lifetime, s
	if err := r.writeRefresh(l, s, res); err != nil {
		res.outcome, res.fail = outcomeFailed, r.logged(l.Scope, name, err)
		return errNoWrite
	}
	res.outcome = outcomeOK
	return nil
}

// writeRefresh writes what a refresh gave (res) into the row l, whose
// sealed part was s: the sealed part under the current key, its key ID,
// the expiry and the status. It clears a last failure of a refresh
// (refreshFailed); a scope note stays, as a refresh grants no scope.
// Nothing else is written: the pending part of a sign-in under way is
// left byte for byte.
func (r *Resolver) writeRefresh(l *store.MCPLogin, s sealedLogin, res *renewal) error {
	sealed, keyID, err := r.sealJSON(sealedLogin{AccessToken: res.token, RefreshToken: res.refresh, AuthStyle: s.AuthStyle, Client: s.Client, Lifetime: res.lifetime},
		loginAAD(l))
	if err != nil {
		return err
	}
	l.Sealed, l.KeyID = sealed, keyID
	l.Expiry, l.Status = res.expiry, store.MCPLoginConnected
	if strings.HasPrefix(l.LastFailure, refreshFailed) {
		l.LastFailure = ""
	}
	return nil
}

// storeRefresh writes once more what a refresh gave (res), after the write
// of the update that asked for it failed with first: holding the row
// again, inside the same bound (ctx), and only while the row is still the
// connected login the refresh was sent from, holding the tokens it sent
// (res.from). A later refresh, a sign-in or a disconnect is never written
// over, and a deleted row is not made again: then, as when this write
// fails too, the refresh's tokens are lost, and it returns first (or this
// write's own error). A row that already holds the refresh's tokens is the
// first write, whose commit landed though its answer was an error: that is
// a success, and nothing is written. Nobody is asked again.
func (r *Resolver) storeRefresh(ctx context.Context, scope, name string, srv config.MCPServer, res *renewal, first error) error {
	_, err := r.d.Store.UpdateMCPLogin(ctx, scope, name, func(l *store.MCPLogin) error {
		if l.Status != store.MCPLoginConnected {
			return errGone
		}
		if _, ok := r.match(l, srv); !ok {
			return errGone
		}
		s, err := r.openLogin(l)
		switch {
		case err != nil:
			return errGone
		case s.AccessToken == res.token && s.RefreshToken == res.refresh:
			return errLanded
		case s.AccessToken != res.from.AccessToken || s.RefreshToken != res.from.RefreshToken:
			return errGone
		}
		return r.writeRefresh(l, s, res)
	})
	switch {
	case errors.Is(err, errLanded):
		return nil
	case errors.Is(err, errGone):
		return first
	}
	return err
}

// errLanded ends storeRefresh's update of a row that already holds what it
// would write.
var errLanded = errors.New("mcplogin: the refresh is stored already")

// waitedTooLong is the failure of a refresh that waited too long for the
// login's row, held by another update, or for a database connection, which
// the store's budget gives to leads, campaign updates and refreshes in
// turn: nobody was asked.
func (r *Resolver) waitedTooLong(scope, name string) error {
	r.d.Log.Warn("mcp login: a refresh waited too long for the login's row or a database connection to send its request", "server", name, "scope", scope)
	return &Error{Kind: Upstream, Msg: fmt.Sprintf("the login of the MCP server %s was not refreshed: kōjō waited too long for the login's row or a database connection", name)}
}

// lose makes the row l a login that lost its grant: needs_login, with
// reason as its last failure, and no tokens kept.
func lose(l *store.MCPLogin, reason string, res *renewal) {
	l.Status, l.LastFailure = store.MCPLoginNeedsLogin, reason
	l.Sealed, l.KeyID, l.Refreshable = nil, "", false
	res.outcome, res.lost, res.fail = outcomeLost, reason, notConnectedErr()
}

// lost audits a login that lost its grant: mcp.login.lost by kojo.
func (r *Resolver) lost(ctx context.Context, scope, name, reason string) {
	r.d.Log.Warn("mcp login: the login lost its grant: an admin connects the server again", "server", name, "scope", scope, "reason", reason)
	detail, _ := json.Marshal(map[string]any{"scope": scope, "server": name, "reason": reason})
	if err := r.d.Store.AppendAudit(ctx, store.AuditEntry{Actor: "kojo", Action: "mcp.login.lost", Target: scope + "/" + name, Detail: detail}); err != nil {
		r.d.Log.Warn("mcp login: the audit entry could not be written", "server", name, "scope", scope, "err", err)
	}
}

// refreshed is what a refresh's answer gave.
type refreshed struct {
	access, refresh string
	// expiry is zero when the answer had no expires_in; lifetime is its
	// expires_in, then zero too.
	expiry   time.Time
	lifetime time.Duration
}

// refreshFailure is a refresh that gave no token: refused by kōjō before
// any request, lost (invalid_grant), transient (may pass: nothing is
// written), or else refused by the provider, with note as the words of the
// row's last failure. err is the dial's error.
type refreshFailure struct {
	refused, lost, transient bool
	note                     string
	err                      error
}

// refreshAt asks the stored token endpoint for new tokens with the refresh
// token: kōjō's own POST (x/oauth2's refresh cannot carry resource),
// through tokenClient, with the resource, authenticating as the client was
// registered (refreshClient). A failure is told from the status and the
// OAuth error code kōjō's transport saw; nothing else of the answer is
// kept or logged.
func (r *Resolver) refreshAt(ctx context.Context, name string, srv config.MCPServer, l *store.MCPLogin, s sealedLogin) (refreshed, *refreshFailure) {
	if _, err := r.checkEndpoint(l.TokenEndpoint); err != nil {
		return refreshed{}, &refreshFailure{refused: true, err: about("the token endpoint of the MCP server "+name, err)}
	}
	id, secret, style, err := r.refreshClient(name, srv, l, s)
	if err != nil {
		return refreshed{}, &refreshFailure{refused: true, err: err}
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {s.RefreshToken}, "resource": {l.Resource}}
	if style == oauth2.AuthStyleInParams {
		form.Set("client_id", id)
		if secret != "" {
			form.Set("client_secret", secret)
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, l.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return refreshed{}, &refreshFailure{refused: true, err: refused("the token endpoint of the MCP server %s is not an address", name)}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if style == oauth2.AuthStyleInHeader {
		// RFC 6749 §2.3.1: both form-encoded, as x/oauth2 sends them.
		req.SetBasicAuth(url.QueryEscape(id), url.QueryEscape(secret))
	}
	c, a := noting(r.tokenClient(srv), maxAnswer)
	a.carrying(r.loginSecrets(srv, s, secret)...)
	resp, err := c.Do(req)
	var body []byte
	if err == nil {
		body, err = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
	}
	host := hostOfAddress(l.TokenEndpoint)
	const what = "refreshing the login"
	if err == nil && resp.StatusCode == http.StatusOK {
		if got, ok := r.tokenAnswer(resp.Header.Get("Content-Type"), body); ok {
			return got, nil
		}
		r.d.Log.Warn("mcp login: the token endpoint answered a refresh with no token kōjō keeps", "server", name, "scope", l.Scope, "host", host)
		return refreshed{}, &refreshFailure{note: "the provider's answer is not a token kōjō keeps",
			err: &Error{Kind: Upstream, Msg: fmt.Sprintf("%s at %s failed: its answer is not a token kōjō keeps", what, host)}}
	}
	ferr := r.failed(ctx, name, what, host, a)
	status, _, terr, redirect := a.result()
	code := ""
	if err == nil {
		code = answerCode(body, a.secrets()...)
	}
	f := &refreshFailure{err: ferr}
	switch {
	case code == "invalid_grant":
		f.lost = true
	case transientRefresh(status, terr, redirect, a.timedOut() || ctx.Err() != nil):
		f.transient = true
	case redirect != nil, errors.Is(terr, errCrossOrigin):
		f.note = "the token endpoint redirected to another origin"
	case errors.Is(terr, errTooManyRedirects):
		f.note = "the token endpoint redirected 10 times in a row"
	case errors.Is(terr, errAnswerTooLarge):
		f.note = "the provider's answer is over 64 KiB"
	case errors.Is(terr, mcpclient.ErrBlockedAddress):
		f.note = "the token endpoint's address is not one kōjō reaches"
	case code != "":
		f.note = "the provider answered " + code
	default:
		f.note = fmt.Sprintf("the provider answered HTTP %d", status)
	}
	return refreshed{}, f
}

// transientRefresh reports whether a refresh's failure may pass: no
// answer (a timeout, a connection that failed, a certificate not trusted
// yet), or 5xx, 408 or 429. A redirect kōjō refused, an answer too large
// and an address kōjō does not reach do not pass by themselves.
func transientRefresh(status int, err, redirect error, timedOut bool) bool {
	switch {
	case redirect != nil:
		return false
	case timedOut:
		return true
	case err != nil:
		return !errors.Is(err, errCrossOrigin) && !errors.Is(err, errTooManyRedirects) &&
			!errors.Is(err, errAnswerTooLarge) && !errors.Is(err, mcpclient.ErrBlockedAddress)
	case status == 0:
		return true
	}
	return status >= 500 || status == http.StatusRequestTimeout || status == http.StatusTooManyRequests
}

// refreshClient is how a refresh authenticates, as the client was
// registered: a dynamic registration as it was registered (keptClient:
// Basic for client_secret_basic, the form for client_secret_post, no
// secret for a public client); an oauth_client with the secret kojo.yaml
// holds now, sent only where its hosts and token_hosts allow
// (secretClient), in the stored style; a client_id or kōjō's document with
// no secret, in the form.
func (r *Resolver) refreshClient(name string, srv config.MCPServer, l *store.MCPLogin, s sealedLogin) (id, secret string, style oauth2.AuthStyle, err error) {
	switch l.Registration {
	case store.MCPRegDynamic:
		if s.Client == nil || s.Client.ClientID != l.ClientID {
			r.d.Log.Warn("mcp login: the login's registration is not its client's", "server", name, "scope", l.Scope)
			return "", "", 0, notConnectedErr()
		}
		c, err := keptClient(s.Client)
		if err != nil {
			return "", "", 0, err
		}
		return c.ID, c.Secret, c.AuthStyle, nil
	case store.MCPRegClient:
		c, err := r.secretClient(name, srv, srv.OAuth.Client, &discovery{TokenEndpoint: l.TokenEndpoint})
		if err != nil {
			return "", "", 0, err
		}
		style = s.AuthStyle
		if style != oauth2.AuthStyleInHeader {
			style = oauth2.AuthStyleInParams
		}
		return c.ID, c.Secret, style, nil
	}
	return l.ClientID, "", oauth2.AuthStyleInParams, nil
}

// tokenAnswer reads a token endpoint's answer of 200, as JSON or, as
// x/oauth2 also reads one, a form (application/x-www-form-urlencoded or
// text/plain): a Bearer token (or one of no type) kōjō keeps (tokenValue),
// a refresh token when there is one, and the expiry on kōjō's clock from
// expires_in, zero without a positive one.
func (r *Resolver) tokenAnswer(contentType string, body []byte) (refreshed, bool) {
	var t struct {
		AccessToken  string      `json:"access_token"`
		TokenType    string      `json:"token_type"`
		RefreshToken string      `json:"refresh_token"`
		ExpiresIn    json.Number `json:"expires_in"`
	}
	switch mt, _, _ := mime.ParseMediaType(contentType); mt {
	case "application/x-www-form-urlencoded", "text/plain":
		v, err := url.ParseQuery(string(body))
		if err != nil {
			return refreshed{}, false
		}
		t.AccessToken, t.TokenType, t.RefreshToken = v.Get("access_token"), v.Get("token_type"), v.Get("refresh_token")
		t.ExpiresIn = json.Number(v.Get("expires_in"))
	default:
		if json.Unmarshal(body, &t) != nil {
			return refreshed{}, false
		}
	}
	switch {
	case t.TokenType != "" && !strings.EqualFold(t.TokenType, "bearer"),
		!tokenValue(t.AccessToken),
		t.RefreshToken != "" && !tokenValue(t.RefreshToken):
		return refreshed{}, false
	}
	got := refreshed{access: t.AccessToken, refresh: t.RefreshToken}
	if n, err := t.ExpiresIn.Int64(); err == nil && n > 0 {
		got.lifetime = time.Duration(min(n, math.MaxInt32)) * time.Second
		got.expiry = r.d.Now().Add(got.lifetime)
	}
	return got, true
}
