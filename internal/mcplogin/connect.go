package mcplogin

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/oauth2"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/secrets"
	"github.com/xavidop/kojo/internal/store"
)

// Person is an admin at the dashboard: the one who starts a Connect, and
// the one whose browser brings its callback back.
type Person struct {
	// Subject is who the person is to the dashboard (an OIDC subject, or
	// dev mode's local admin). The flow's cookie keeps its SHA-256 only;
	// the callback's person must have the same. Empty is no admin.
	Subject string
	// Actor is the name the audit log gives the person.
	Actor string
	// Label is what the settings page shows as who connected the server.
	Label string
}

// Started is a Connect begun: where to send the admin's browser, and the
// cookie that binds the sign-in to that browser.
type Started struct {
	// AuthorizeURL is the authorization request the browser is sent to.
	AuthorizeURL string
	// Host is the authorization endpoint's host, as a message shows it
	// (shownHost): the dialog names it before the browser goes there.
	Host string
	// Issuer is the authorization server's issuer, as its metadata writes
	// it.
	Issuer string
	// Cookie is the flow's state, sealed with the secrets key: the value of
	// the flow cookie, at most maxCookie bytes.
	Cookie string
}

// Finished is what became of a Connect at its callback: the scope and the
// server it was for, both empty when the flow's cookie did not open, and
// one of the Result constants.
type Finished struct {
	Scope, Server, Result string
	// KeepFlow is true when the callback was not the attempt's own (another
	// admin, nobody signed in, a state that is not the cookie's): the
	// attempt is left as it was, so the flow's cookie stays for its own
	// callback. Any site can send a browser to the callback with a state
	// of its own, and an older Connect's callback can come back after a
	// newer one began.
	KeepFlow bool
}

// The results of a callback (Finished.Result).
const (
	// ResultConnected stored the login.
	ResultConnected = "connected"
	// ResultDenied is an authorization response with an error: the person
	// refused, or the authorization server did.
	ResultDenied = "denied"
	// ResultExpired is a flow past its ten minutes, or a cookie that is
	// missing or does not open.
	ResultExpired = "expired"
	// ResultState is a state that is not the cookie's, or not the newest
	// attempt's, or one a callback used already.
	ResultState = "state"
	// ResultIssuer is an iss that is not the issuer's, or none from an
	// authorization server whose metadata says it sends one.
	ResultIssuer = "issuer"
	// ResultOtherAdmin is a callback in a browser where the admin who
	// started the sign-in is not the one signed in.
	ResultOtherAdmin = "other_admin"
	// ResultReplaced is a server whose entry is gone or no longer names
	// the address, the issuer or the client the sign-in was for.
	ResultReplaced = "replaced"
	// ResultExchange is a code the token endpoint did not exchange for a
	// token kōjō keeps, or a login kōjō could not store.
	ResultExchange = "exchange"
	// ResultNoKey is a deployment without secrets.key.
	ResultNoKey = "no_key"
)

// Bounds of a Connect.
const (
	// FlowTTL is how long a Connect may take, from Begin to its callback,
	// and the flow cookie's lifetime.
	FlowTTL = 10 * time.Minute
	// maxFlowValue bounds the resource, the issuer and the client ID the
	// flow cookie holds, so that the cookie stays under maxCookie.
	maxFlowValue = 512
	// maxCookie bounds the flow cookie's value: a browser keeps 4096 bytes
	// of a cookie's name, value and attributes.
	maxCookie = 3800
	// minToken is the shortest token kōjō keeps, as for a credential's
	// value: what redacts a token replaces it wherever a text has it, and a
	// shorter one would blank ordinary words.
	minToken = 8
	// maxAccount bounds the account label taken from an ID token, and the
	// label of who connected.
	maxAccount = 80
)

// flowAAD is the additional data the flow cookie is sealed with.
var flowAAD = secrets.AAD("kojo/mcp-oauth-flow/v1")

// flow is what the flow cookie holds: the state value, the PKCE verifier,
// the scope and server, the resource, the issuer, the client ID, the
// SHA-256 of the starter's subject, and the expiry. Everything else the
// callback needs is in the row's pending part.
type flow struct {
	State    string `json:"state"`
	Verifier string `json:"verifier"`
	Scope    string `json:"scope"`
	Server   string `json:"server"`
	Resource string `json:"resource"`
	Issuer   string `json:"issuer"`
	ClientID string `json:"client_id"`
	Person   []byte `json:"person"`
	// Expires is the end of the flow, in Unix milliseconds.
	Expires int64 `json:"exp"`
}

// pendingLogin is the row's pending part (store.MCPLogin.Pending), sealed
// with pendingAAD: what the newest Connect's callback needs beyond its
// cookie, and the dynamic registration a later Connect reuses.
type pendingLogin struct {
	// State is the SHA-256 of the newest attempt's state value; nil once a
	// callback used it, so an attempt finishes once.
	State []byte `json:"state,omitempty"`
	// Expires is when that attempt ends, in Unix milliseconds.
	Expires            int64  `json:"exp,omitempty"`
	TokenEndpoint      string `json:"token_endpoint"`
	RevocationEndpoint string `json:"revocation_endpoint,omitempty"`
	// Registration is how the client is known (store.MCPReg...), and
	// ClientID the client's ID: the client this attempt signs in as.
	Registration string `json:"registration"`
	ClientID     string `json:"client_id"`
	// AuthStyle is how the client authenticates at the token endpoint:
	// oauth2.AuthStyleInParams or AuthStyleInHeader, never auto-detected.
	AuthStyle oauth2.AuthStyle `json:"auth_style"`
	// Scopes are the scopes asked for.
	Scopes []string `json:"scopes,omitempty"`
	// Iss is whether the authorization server's metadata says it adds iss
	// to its responses, which makes iss required.
	Iss bool `json:"iss,omitempty"`
	// Client is the dynamic registration kōjō signs in with, its secret
	// included; nil for every other client.
	Client *registration `json:"client,omitempty"`
}

// sealedLogin is a connected login's sealed part (store.MCPLogin.Sealed),
// sealed with loginAAD: its tokens and what a refresh needs that the row
// does not keep in clear.
type sealedLogin struct {
	AccessToken string `json:"access_token"`
	// RefreshToken is empty when the token answer had none
	// (store.MCPLogin.Refreshable is false).
	RefreshToken string `json:"refresh_token,omitempty"`
	// AuthStyle is how the client authenticates at the token endpoint, as
	// pendingLogin.AuthStyle.
	AuthStyle oauth2.AuthStyle `json:"auth_style"`
	// Client is the dynamic registration the login was made with, its
	// secret included; nil for every other client (a client's secret is
	// kojo.yaml's, read when it is sent).
	Client *registration `json:"client,omitempty"`
	// Lifetime is how long the access token lived when it was given (its
	// answer's expires_in), which decides how early it is refreshed
	// (loginMargin). Zero when the answer had no expires_in, and in a part
	// sealed before 2026-12-09.
	Lifetime time.Duration `json:"lifetime,omitempty"`
}

// loginAAD is the additional data of the row l's sealed part: its scope,
// server and address, and every column of the row that a use of the
// sealed part believes: the issuer and the client the entry is matched
// against (match), the kind of registration that decides which secret a
// refresh sends (refreshClient), and the token and revocation endpoints
// the tokens and that secret are sent to. The columns stay in clear for
// the pages to read; a row copied onto another scope, server or address,
// or one whose bound columns were edited outside kōjō, does not open, so
// nothing is sent from it.
func loginAAD(l *store.MCPLogin) []byte {
	return secrets.AAD(l.Scope, l.Server, l.Resource, l.Issuer, l.ClientID, l.Registration, l.TokenEndpoint, l.RevocationEndpoint)
}

// pendingAAD is the additional data of a login's pending part.
func pendingAAD(scope, server, resource string) []byte {
	return secrets.AAD(scope, server, resource, "pending")
}

// noKey is the error of a Connect without secrets.key.
func noKey() error {
	return &Error{Kind: NoKey, Msg: "secrets.key is not set in kojo.yaml: kōjō keeps what an OAuth sign-in gives it sealed under that key, so it cannot connect a server without one"}
}

// Begin starts an admin's OAuth sign-in to the url server called name,
// whose entry srv is in scope's own settings/mcp and has an oauth block
// with the authorization code grant. It discovers the authorization
// server, finds the client kōjō signs in as (registering it when it has to;
// a dynamic registration of an earlier attempt for the same issuer and
// redirect address is reused), and writes the row's pending part before it
// returns: a row with no status becomes registered, and a login in use is
// left as it is until a callback succeeds. The authorization request asks
// for the scopes discover found, with PKCE (S256) and the resource
// parameter, and comes back to server.public_url's /mcp/oauth/callback.
//
// Two Begins of one server in one scope run one after the other (lockBegin),
// from the read of the kept registration to the write of the pending part,
// so the second reuses what the first registered.
//
// Without secrets.key it is NoKey; for a command server, a server that
// signs in with a credential or none, or with client_credentials, it is
// Refused, as is a server.public_url that is not https (outside dev mode)
// and a resource, issuer or client ID over 512 bytes (those the entry
// names, before any request; the client ID a registration gives, after
// it). A client that names a credential of kojo.yaml gets Check's error
// before any request (namedClient: a credential kojo.yaml does not hold,
// one of another type, or one whose hosts do not list the server's host);
// its token_hosts are checked after discovery, which gives the token
// endpoint. kōjō's own failures (its database, its random source,
// sealing, a wait for another Begin that ended) are an Error of no Kind,
// whose cause is logged.
func (r *Resolver) Begin(ctx context.Context, scope, name string, srv config.MCPServer, who Person) (*Started, error) {
	if r.d.Keys == nil {
		return nil, noKey()
	}
	switch kind := srv.LoginKind(); {
	case srv.URL == "":
		return nil, refused("the MCP server %s is a command server, which signs in to nothing: there is nothing to connect", name)
	case kind == "client_credentials":
		return nil, refused("the MCP server %s signs in with client_credentials, as a client with no person: there is nothing to connect", name)
	case kind != "oauth":
		return nil, refused("the MCP server %s has no oauth block: there is nothing to connect", name)
	case who.Subject == "":
		return nil, refused("connecting the MCP server %s needs the admin who starts it", name)
	case r.d.Store == nil:
		return nil, refused("kōjō has no database to keep the sign-in of the MCP server %s in", name)
	case !r.callbackAddress():
		return nil, refused("server.public_url is not set or not https: the authorization server sends the sign-in's code back to kōjō there, so kōjō connects the MCP server %s only with an https one (or http in dev mode)", name)
	}
	if err := r.namedClient(name, srv); err != nil {
		return nil, err
	}
	known := [][2]string{{"address", srv.Resource()}, {"issuer", srv.OAuth.Issuer}, {"client ID", srv.OAuth.ClientID}}
	if c := srv.OAuth.Client; c != "" {
		if nc, ok := r.lookup(c); ok {
			known = append(known, [2]string{"client ID", nc.ClientID})
		}
	}
	if err := overLong(name, known...); err != nil {
		return nil, err
	}

	unlock, err := r.lockBegin(ctx, scope, name)
	if err != nil {
		return nil, r.logged(scope, name, &Error{Msg: fmt.Sprintf("kōjō stopped waiting for another sign-in of the MCP server %s to begin", name), cause: err})
	}
	defer unlock()
	kept := r.keptRegistration(ctx, scope, name, srv)
	d, err := r.discover(ctx, name, srv)
	if err != nil {
		return nil, err
	}
	client, reg, err := r.clientFor(ctx, name, srv, d, kept)
	if err != nil {
		return nil, err
	}
	if err := overLong(name, [2]string{"address", d.Resource}, [2]string{"issuer", d.Issuer}, [2]string{"client ID", client.ID}); err != nil {
		return nil, err
	}

	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, r.logged(scope, name, &Error{Msg: "kōjō could not make the sign-in's state", cause: err})
	}
	state := base64.RawURLEncoding.EncodeToString(raw[:])
	verifier := oauth2.GenerateVerifier()
	expires := r.d.Now().Add(FlowTTL).UnixMilli()
	who256 := sha256.Sum256([]byte(who.Subject))
	cookie, err := r.flowCookie(flow{State: state, Verifier: verifier, Scope: scope, Server: name,
		Resource: d.Resource, Issuer: d.Issuer, ClientID: client.ID, Person: who256[:], Expires: expires})
	if err != nil {
		return nil, r.logged(scope, name, err)
	}

	state256 := sha256.Sum256([]byte(state))
	pending, pendingKey, err := r.sealJSON(pendingLogin{State: state256[:], Expires: expires,
		TokenEndpoint: d.TokenEndpoint, RevocationEndpoint: d.RevocationEndpoint,
		Registration: client.Registration, ClientID: client.ID, AuthStyle: client.AuthStyle, Scopes: d.Scopes, Iss: d.SendsIss, Client: reg},
		pendingAAD(scope, name, d.Resource))
	if err != nil {
		return nil, r.logged(scope, name, err)
	}
	_, err = r.d.Store.UpdateMCPLogin(ctx, scope, name, func(l *store.MCPLogin) error {
		l.Pending, l.PendingKeyID = pending, pendingKey
		// A login in use, or one that lost its grant, keeps all it has
		// until a callback replaces it.
		if l.Status == "" || l.Status == store.MCPLoginRegistered {
			l.Status = store.MCPLoginRegistered
			l.Resource, l.Issuer = d.Resource, d.Issuer
			l.TokenEndpoint, l.RevocationEndpoint = d.TokenEndpoint, d.RevocationEndpoint
			l.ClientID, l.Registration = client.ID, client.Registration
		}
		return nil
	})
	if err != nil {
		return nil, r.logged(scope, name, &Error{Msg: fmt.Sprintf("kōjō could not store the sign-in of the MCP server %s in its database", name), cause: err})
	}

	cfg := oauth2.Config{
		ClientID:    client.ID,
		Endpoint:    oauth2.Endpoint{AuthURL: d.AuthorizationEndpoint, TokenURL: d.TokenEndpoint, AuthStyle: client.AuthStyle},
		RedirectURL: r.redirectURL(),
		Scopes:      d.Scopes,
	}
	authorize := cfg.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier), oauth2.SetAuthURLParam("resource", d.Resource))
	host := hostOfAddress(d.AuthorizationEndpoint)
	r.d.Log.Info("mcp login: a sign-in began", "server", name, "scope", scope, "host", host, "registration", client.Registration)
	return &Started{AuthorizeURL: authorize, Host: host, Issuer: d.Issuer, Cookie: cookie}, nil
}

// callbackAddress reports whether server.public_url is an address the
// authorization server may send a sign-in's code back to: https with a
// host, or in dev mode http with a host.
func (r *Resolver) callbackAddress() bool {
	u, err := url.Parse(r.d.PublicURL)
	if err != nil || u.Host == "" {
		return false
	}
	return u.Scheme == "https" || r.d.Dev && u.Scheme == "http"
}

// overLong refuses the first of values, each what it is and its value,
// that is over maxFlowValue bytes.
func overLong(name string, values ...[2]string) error {
	for _, v := range values {
		if len(v[1]) > maxFlowValue {
			return refused("the %s of the MCP server %s is %d bytes: kōjō signs in with one of at most %d", v[0], name, len(v[1]), maxFlowValue)
		}
	}
	return nil
}

// lockBegin takes the lock of scope's server, which Begin holds from the
// read of the kept registration to the write of the pending part: two
// Begins at once would otherwise both find none and register twice. It
// waits for the Begin that holds it, or for ctx to end. The entry of a
// lock is dropped when its last holder or waiter leaves, so the locks are
// as many as the Begins under way. One kōjō server's Begins wait for each
// other; another server's do not.
func (r *Resolver) lockBegin(ctx context.Context, scope, name string) (func(), error) {
	key := scope + "\n" + name
	if unlock, ok := r.begins.TryLock(key); ok {
		return unlock, nil
	}
	if r.beginWait != nil {
		r.beginWait()
	}
	return r.begins.Lock(ctx, key)
}

// logged logs the cause of err when err is kōjō's own failure (an Error of
// no Kind), and returns err.
func (r *Resolver) logged(scope, name string, err error) error {
	if KindOf(err) == 0 {
		r.d.Log.Error("mcp login: "+Message(err), "server", name, "scope", scope, "err", errors.Unwrap(err))
	}
	return err
}

// keptRegistration is the dynamic registration an earlier Connect of the
// server in scope kept: in the row's pending part, else in its login. A
// part that does not open is no registration; dynamic decides whether one
// is for this issuer and redirect address.
func (r *Resolver) keptRegistration(ctx context.Context, scope, name string, srv config.MCPServer) *registration {
	l, err := r.d.Store.GetMCPLogin(ctx, scope, name)
	if err != nil {
		return nil
	}
	var p pendingLogin
	if len(l.Pending) > 0 && r.openJSON(l.Pending, pendingAAD(scope, name, srv.Resource()), l.PendingKeyID, &p) == nil && p.Client != nil {
		return p.Client
	}
	var s sealedLogin
	if len(l.Sealed) > 0 && r.openJSON(l.Sealed, loginAAD(l), l.KeyID, &s) == nil && s.Client != nil {
		return s.Client
	}
	return nil
}

// flowCookie seals f into the flow cookie's value: the key ID, a dot, and
// the sealed JSON in base64url. JSON is written without HTML escapes, so a
// value costs its own length; a cookie over maxCookie is Refused.
func (r *Resolver) flowCookie(f flow) (string, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(f); err != nil {
		return "", &Error{Msg: "kōjō could not write the sign-in's state", cause: err}
	}
	sealed, keyID, err := r.d.Keys.Seal(bytes.TrimSuffix(b.Bytes(), []byte("\n")), flowAAD)
	if err != nil {
		return "", sealFailed(err)
	}
	cookie := keyID + "." + base64.RawURLEncoding.EncodeToString(sealed)
	if len(cookie) > maxCookie {
		return "", refused("the sign-in's state is %d bytes, more than the %d a cookie holds: the server's address, issuer or client ID is too long", len(cookie), maxCookie)
	}
	return cookie, nil
}

// openFlow is the flow a cookie holds, and false for a cookie that is
// empty, too long, or does not open with the secrets key.
func (r *Resolver) openFlow(cookie string) (flow, bool) {
	keyID, enc, ok := strings.Cut(cookie, ".")
	if !ok || len(cookie) > maxCookie {
		return flow{}, false
	}
	sealed, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return flow{}, false
	}
	plain, err := r.d.Keys.Open(sealed, flowAAD, keyID)
	if err != nil {
		return flow{}, false
	}
	var f flow
	if json.Unmarshal(plain, &f) != nil || f.State == "" || f.Scope == "" || f.Server == "" || f.Resource == "" || len(f.Person) != sha256.Size {
		return flow{}, false
	}
	return f, true
}

// sealJSON seals v's JSON with aad and returns it with the key's ID.
func (r *Resolver) sealJSON(v any, aad []byte) ([]byte, string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, "", &Error{Msg: "kōjō could not write a login's sealed part", cause: err}
	}
	sealed, keyID, err := r.d.Keys.Seal(b, aad)
	if err != nil {
		return nil, "", sealFailed(err)
	}
	return sealed, keyID, nil
}

// openJSON opens what sealJSON sealed into v.
func (r *Resolver) openJSON(sealed, aad []byte, keyID string, v any) error {
	plain, err := r.d.Keys.Open(sealed, aad, keyID)
	if err != nil {
		return err
	}
	return json.Unmarshal(plain, v)
}

// sealFailed is the error of a Seal: NoKey without secrets.key, else
// kōjō's own failure (no Kind).
func sealFailed(err error) error {
	if errors.Is(err, secrets.ErrNoKey) {
		return noKey()
	}
	return &Error{Msg: "kōjō could not seal a sign-in's state", cause: err}
}

// Finish is the callback of a Connect: the flow cookie, the query the
// authorization server sent the browser back with, the admin signed in to
// that browser, and entry, which reads the server's entry in a scope's own
// settings/mcp as it is now. It never fails: what became of the sign-in is
// its Result, and the callback redirects to the settings page with it.
//
// In order: the checks that need no store (a key; the cookie opens and is
// in its ten minutes; the person is the one who began; the state is the
// cookie's, compared in constant time; no error parameter; an iss, when
// there is one, is the issuer's); then, holding the row, the state is the
// newest attempt's and is used up, and an iss the metadata promised is
// there; then the entry still names the address, the issuer and the client
// of the sign-in (Matches); then the code is exchanged at the token
// endpoint, outside the row's lock, with the PKCE verifier and the
// resource; then, holding the row again, the login is written (connected)
// onto a row that still holds the attempt's registration (storeLogin,
// else state) and audited as mcp.login by the person. A login in use is replaced only
// there: a refusal at any step leaves its status and its sealed tokens as
// they were.
func (r *Resolver) Finish(ctx context.Context, cookie string, query url.Values, who Person, entry func(scope, server string) (config.MCPServer, bool)) Finished {
	if r.d.Keys == nil {
		return Finished{Result: ResultNoKey}
	}
	f, ok := r.openFlow(cookie)
	if !ok {
		return Finished{Result: ResultExpired}
	}
	done := func(result string) Finished { return Finished{Scope: f.Scope, Server: f.Server, Result: result} }
	stray := func(result string) Finished {
		d := done(result)
		d.KeepFlow = true
		return d
	}
	who256 := sha256.Sum256([]byte(who.Subject))
	switch {
	case r.d.Now().UnixMilli() >= f.Expires:
		return done(ResultExpired)
	case who.Subject == "" || subtle.ConstantTimeCompare(who256[:], f.Person) != 1:
		r.d.Log.Warn("mcp login: a sign-in came back to another admin, or to nobody signed in", "server", f.Server, "scope", f.Scope)
		return stray(ResultOtherAdmin)
	case subtle.ConstantTimeCompare([]byte(f.State), []byte(query.Get("state"))) != 1:
		r.d.Log.Warn("mcp login: a sign-in came back with a state that is not its own", "server", f.Server, "scope", f.Scope)
		return stray(ResultState)
	case query.Has("error"):
		code := query.Get("error")
		if !codePattern.MatchString(code) {
			code = ""
		}
		r.d.Log.Info("mcp login: the sign-in was refused at the authorization server", "server", f.Server, "scope", f.Scope, "error", code)
		return done(ResultDenied)
	case query.Has("iss") && query.Get("iss") != f.Issuer:
		r.d.Log.Warn("mcp login: a sign-in came back from another issuer", "server", f.Server, "scope", f.Scope)
		return done(ResultIssuer)
	case query.Get("code") == "":
		r.d.Log.Warn("mcp login: a sign-in came back without a code", "server", f.Server, "scope", f.Scope)
		return done(ResultExchange)
	}

	p, result := r.useAttempt(ctx, f, query.Has("iss"))
	if result != "" {
		return done(result)
	}
	srv, ok := entry(f.Scope, f.Server)
	if !ok || !r.Matches(srv, f.Resource, f.Issuer, f.ClientID) {
		r.d.Log.Warn("mcp login: the server's entry changed during its sign-in", "server", f.Server, "scope", f.Scope)
		return done(ResultReplaced)
	}
	tok, ok := r.exchange(ctx, f, p, srv, query.Get("code"))
	if !ok {
		return done(ResultExchange)
	}
	if result := r.storeLogin(ctx, f, p, srv, tok, who); result != "" {
		return done(result)
	}
	return done(ResultConnected)
}

// errNoAttempt ends useAttempt's update without writing: no attempt of
// this flow is pending.
var errNoAttempt = errors.New("mcplogin: no pending attempt has this state")

// useAttempt opens the row's pending part, holding the row, and uses up
// its state when it is f's: a callback finishes an attempt once, and only
// the newest. It returns the pending part as it was, or the Result of a
// refusal: state for no such attempt (none, a newer one, one used), expired
// for one past its end, issuer for a missing iss the metadata promised
// (the attempt is used up all the same), exchange when the row could not
// be written.
func (r *Resolver) useAttempt(ctx context.Context, f flow, hasIss bool) (pendingLogin, string) {
	if r.d.Store == nil {
		return pendingLogin{}, ResultExchange
	}
	var p pendingLogin
	_, err := r.d.Store.UpdateMCPLogin(ctx, f.Scope, f.Server, func(l *store.MCPLogin) error {
		var got pendingLogin
		if len(l.Pending) == 0 || r.openJSON(l.Pending, pendingAAD(f.Scope, f.Server, f.Resource), l.PendingKeyID, &got) != nil {
			return errNoAttempt
		}
		state256 := sha256.Sum256([]byte(f.State))
		if len(got.State) != sha256.Size || subtle.ConstantTimeCompare(got.State, state256[:]) != 1 {
			return errNoAttempt
		}
		p = got
		got.State, got.Expires = nil, 0
		sealed, keyID, err := r.sealJSON(got, pendingAAD(f.Scope, f.Server, f.Resource))
		if err != nil {
			return err
		}
		l.Pending, l.PendingKeyID = sealed, keyID
		return nil
	})
	switch {
	case errors.Is(err, errNoAttempt):
		r.d.Log.Warn("mcp login: a sign-in came back that is not the server's newest, or came back twice", "server", f.Server, "scope", f.Scope)
		return pendingLogin{}, ResultState
	case err != nil:
		r.d.Log.Error("mcp login: the sign-in's state could not be read from the database", "server", f.Server, "scope", f.Scope, "err", err)
		return pendingLogin{}, ResultExchange
	case r.d.Now().UnixMilli() >= p.Expires:
		return pendingLogin{}, ResultExpired
	case p.Iss && !hasIss:
		r.d.Log.Warn("mcp login: a sign-in came back without the iss its authorization server sends", "server", f.Server, "scope", f.Scope)
		return pendingLogin{}, ResultIssuer
	}
	return p, ""
}

// Matches reports whether a login for resource, made with issuer and the
// client clientID, is one the entry srv signs in with as it is now: an
// oauth block with the authorization code grant, the same address (the
// url without query or fragment), and the issuer and the client the entry
// names, where it names them (an issuer compared as the SDK compares one,
// with a trailing slash or without; a client either as client_id or as the
// client ID of the oauth_client credential client names).
func (r *Resolver) Matches(srv config.MCPServer, resource, issuer, clientID string) bool {
	if srv.LoginKind() != "oauth" || srv.Resource() != resource {
		return false
	}
	o := srv.OAuth
	if o.Issuer != "" && strings.TrimSuffix(o.Issuer, "/") != strings.TrimSuffix(issuer, "/") {
		return false
	}
	if o.ClientID != "" && o.ClientID != clientID {
		return false
	}
	if o.Client != "" {
		nc, ok := r.lookup(o.Client)
		if !ok || nc.Kind() != config.CredentialOAuthClient || nc.ClientID != clientID {
			return false
		}
	}
	return true
}

// exchange trades code for tokens at the pending part's token endpoint,
// with the PKCE verifier and the resource, authenticating as the client
// was registered: a dynamic registration's secret, an oauth_client's (sent
// only where secretClient allows it), or none. The request goes through
// tokenClient. A failure is told by the status and the error code kōjō's
// transport saw, and a token kōjō does not keep (not Bearer, shorter than
// minToken, or with a byte outside what RFC 6749 allows a token) is one;
// both are logged with the server's name and nothing of the answer.
func (r *Resolver) exchange(ctx context.Context, f flow, p pendingLogin, srv config.MCPServer, code string) (*oauth2.Token, bool) {
	host := hostOfAddress(p.TokenEndpoint)
	secret := ""
	switch p.Registration {
	case store.MCPRegDynamic:
		if p.Client == nil || p.Client.ClientID != f.ClientID {
			r.d.Log.Warn("mcp login: the sign-in's registration is not its client's", "server", f.Server, "scope", f.Scope)
			return nil, false
		}
		secret = p.Client.ClientSecret
	case store.MCPRegClient:
		c, err := r.secretClient(f.Server, srv, srv.OAuth.Client, &discovery{TokenEndpoint: p.TokenEndpoint})
		if err != nil || c.ID != f.ClientID {
			r.d.Log.Warn("mcp login: the client's secret is not sent to the token endpoint", "server", f.Server, "scope", f.Scope, "reason", Message(err))
			return nil, false
		}
		secret = c.Secret
	}
	style := p.AuthStyle
	if style != oauth2.AuthStyleInParams && style != oauth2.AuthStyleInHeader {
		// Never auto-detected: x/oauth2 would send the secret twice.
		style = oauth2.AuthStyleInParams
	}
	cfg := oauth2.Config{
		ClientID: f.ClientID, ClientSecret: secret,
		Endpoint:    oauth2.Endpoint{TokenURL: p.TokenEndpoint, AuthStyle: style},
		RedirectURL: r.redirectURL(),
	}
	c, a := noting(r.tokenClient(srv), maxAnswer)
	a.carrying(code, f.Verifier, secret)
	tok, err := cfg.Exchange(context.WithValue(ctx, oauth2.HTTPClient, c), code,
		oauth2.VerifierOption(f.Verifier), oauth2.SetAuthURLParam("resource", f.Resource))
	if err != nil {
		_ = r.failed(ctx, f.Server, "exchanging the sign-in's code at the token endpoint", host, a)
		return nil, false
	}
	var refusal string
	switch {
	case tok.TokenType != "" && !strings.EqualFold(tok.TokenType, "bearer"):
		refusal = "a token type other than Bearer"
	case !tokenValue(tok.AccessToken):
		refusal = "an access token kōjō does not keep (shorter than 8 bytes, or with a character a token does not have)"
	case tok.RefreshToken != "" && !tokenValue(tok.RefreshToken):
		refusal = "a refresh token kōjō does not keep (shorter than 8 bytes, or with a character a token does not have)"
	}
	if refusal != "" {
		r.d.Log.Warn("mcp login: the token endpoint answered with "+refusal, "server", f.Server, "scope", f.Scope, "host", host)
		return nil, false
	}
	return tok, true
}

// tokenValue reports whether t is a token kōjō keeps: at least minToken
// bytes, each one RFC 6749 allows (VSCHAR, %x20-7E).
func tokenValue(t string) bool {
	if len(t) < minToken {
		return false
	}
	for i := range len(t) {
		if t[i] < 0x20 || t[i] > 0x7e {
			return false
		}
	}
	return true
}

// errNotHeld ends storeLogin's update without writing: the row no longer
// holds the attempt's registration.
var errNotHeld = errors.New("mcplogin: the row no longer holds the sign-in's registration")

// holds reports whether the row l still holds the registration of the
// attempt f, whose pending part was p: l has a pending part that opens
// with pendingAAD of f's scope, server and resource (so the resource is
// f's), for the same kind of registration and the same client ID, and for
// a dynamic registration the same registered client. A newer attempt with
// that client holds it too; a Disconnect that deletes the row or clears
// its pending part, and a newer attempt with another client, do not.
func (r *Resolver) holds(l *store.MCPLogin, f flow, p pendingLogin) bool {
	var now pendingLogin
	if len(l.Pending) == 0 || r.openJSON(l.Pending, pendingAAD(f.Scope, f.Server, f.Resource), l.PendingKeyID, &now) != nil {
		return false
	}
	if now.Registration != p.Registration || now.ClientID != f.ClientID {
		return false
	}
	if p.Registration == store.MCPRegDynamic {
		return now.Client != nil && p.Client != nil && now.Client.ClientID == p.Client.ClientID
	}
	return true
}

// storeLogin writes the login tok makes, holding the row, when the row
// still holds the attempt's registration (holds): connected, for f's
// resource, issuer and client, with the scopes granted (the answer's
// scope, else those asked), the expiry, who connected it and the account
// its ID token names; the tokens and p's registration sealed with
// loginAAD. The pending part is left as it is: a newer attempt's stays.
// Then the audit entry, mcp.login by the person. It returns "" when the
// login is written; state, with nothing written, when the row was deleted
// or its pending part cleared or replaced by another client's while the
// code was exchanged (UpdateMCPLogin would make a deleted row anew): the
// tokens the exchange gave are then revoked (discard); exchange when the
// row could not be written.
func (r *Resolver) storeLogin(ctx context.Context, f flow, p pendingLogin, srv config.MCPServer, tok *oauth2.Token, who Person) string {
	style := p.AuthStyle
	if style != oauth2.AuthStyleInHeader {
		style = oauth2.AuthStyleInParams
	}
	// The columns the seal binds (loginAAD), as the update writes them.
	bound := store.MCPLogin{Scope: f.Scope, Server: f.Server, Resource: f.Resource, Issuer: f.Issuer,
		ClientID: f.ClientID, Registration: p.Registration, TokenEndpoint: p.TokenEndpoint, RevocationEndpoint: p.RevocationEndpoint}
	var lifetime time.Duration
	if !tok.Expiry.IsZero() {
		// x/oauth2 counts expires_in from its own clock, a moment ago.
		lifetime = max(time.Until(tok.Expiry).Round(time.Second), 0)
	}
	sealed, keyID, err := r.sealJSON(sealedLogin{AccessToken: tok.AccessToken, RefreshToken: tok.RefreshToken, AuthStyle: style, Client: p.Client, Lifetime: lifetime},
		loginAAD(&bound))
	if err != nil {
		r.d.Log.Error("mcp login: the login could not be sealed", "server", f.Server, "scope", f.Scope, "err", errors.Unwrap(err))
		return ResultExchange
	}
	now := r.d.Now()
	var expiry time.Time
	if !tok.Expiry.IsZero() {
		// x/oauth2 counts expires_in from its own clock.
		expiry = now.Add(time.Until(tok.Expiry))
	}
	// What the authorization server wrote of the scope and the account is
	// kept without what holds a secret of the login: it could write a
	// token there.
	secrets := r.loginSecrets(srv, sealedLogin{AccessToken: tok.AccessToken, RefreshToken: tok.RefreshToken, Client: p.Client})
	holdsNone := func(s string) bool { return Redact(s, secrets) == s }
	granted := p.Scopes
	if s, _ := tok.Extra("scope").(string); s != "" {
		if got := slices.DeleteFunc(scopeTokens(strings.Fields(s)), func(s string) bool { return !holdsNone(s) }); len(got) > 0 {
			granted = got
		}
	}
	granted = slices.DeleteFunc(slices.Clone(granted), func(s string) bool { return !holdsNone(s) })
	idToken, _ := tok.Extra("id_token").(string)
	account := accountOf(idToken, holdsNone)
	_, err = r.d.Store.UpdateMCPLogin(ctx, f.Scope, f.Server, func(l *store.MCPLogin) error {
		if !r.holds(l, f, p) {
			return errNotHeld
		}
		l.Status = store.MCPLoginConnected
		l.Resource, l.Issuer = bound.Resource, bound.Issuer
		l.TokenEndpoint, l.RevocationEndpoint = bound.TokenEndpoint, bound.RevocationEndpoint
		l.ClientID, l.Registration = bound.ClientID, bound.Registration
		l.Scopes, l.Expiry, l.Refreshable = granted, expiry, tok.RefreshToken != ""
		l.ConnectedBy, l.ConnectedAt, l.Account = plainLine(who.Label, maxAccount), now, account
		l.LastFailure = ""
		l.Sealed, l.KeyID = sealed, keyID
		return nil
	})
	switch {
	case errors.Is(err, errNotHeld):
		r.d.Log.Warn("mcp login: the server's login was disconnected, or its sign-in replaced, while the code was exchanged", "server", f.Server, "scope", f.Scope)
		discarded := bound
		discarded.Sealed, discarded.KeyID = sealed, keyID
		r.discard(ctx, &discarded, srv)
		return ResultState
	case err != nil:
		r.d.Log.Error("mcp login: the login could not be stored", "server", f.Server, "scope", f.Scope, "err", err)
		return ResultExchange
	}
	detail, _ := json.Marshal(map[string]any{"scope": f.Scope, "server": f.Server, "issuer": f.Issuer, "scopes": granted})
	if err := r.d.Store.AppendAudit(ctx, store.AuditEntry{Actor: who.Actor, Action: "mcp.login", Target: f.Scope + "/" + f.Server, Detail: detail}); err != nil {
		r.d.Log.Warn("mcp login: the audit entry could not be written", "server", f.Server, "scope", f.Scope, "err", err)
	}
	r.d.Log.Info("mcp login: connected", "server", f.Server, "scope", f.Scope, "host", hostOfAddress(f.Issuer))
	return ""
}

// discard revokes the tokens of a sign-in that could not be stored (l, a
// row that was never written), as Disconnect revokes a login's: best
// effort (revoke), with the client certificate srv (the server's entry)
// names, on a context that outlives ctx's cancellation and is bounded by
// the flow's timeout. Kept by nobody, the grant would stay live at the
// provider. It audits mcp.login.discard by kojo, with the scope,
// the server, the issuer and whether the tokens were revoked, on a
// context bounded by the flow's timeout too (one of its own, so a
// revocation that used up its bound does not leave the entry none).
func (r *Resolver) discard(ctx context.Context, l *store.MCPLogin, srv config.MCPServer) {
	bound, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.flowTimeout())
	defer cancel()
	revoked := r.revoke(bound, l, srv)
	detail, _ := json.Marshal(map[string]any{"scope": l.Scope, "server": l.Server, "issuer": l.Issuer, "revoked": revoked})
	actx, acancel := context.WithTimeout(context.WithoutCancel(ctx), r.flowTimeout())
	defer acancel()
	if err := r.d.Store.AppendAudit(actx, store.AuditEntry{Actor: "kojo", Action: "mcp.login.discard", Target: l.Scope + "/" + l.Server, Detail: detail}); err != nil {
		r.d.Log.Warn("mcp login: the audit entry could not be written", "server", l.Server, "scope", l.Scope, "err", err)
	}
	r.d.Log.Info("mcp login: the tokens of a sign-in that was not stored were discarded", "server", l.Server, "scope", l.Scope, "revoked", revoked)
}

// accountOf is the account an ID token names, read without verifying the
// token (it is shown, never trusted): the first of its email,
// preferred_username, name and sub claims that is not empty and that keep
// takes as it came (a claim that holds a secret of the login is passed
// over, whatever part of it the cut would show), as one plain line of at
// most maxAccount characters. "" when there is none.
func accountOf(idToken string, keep func(string) bool) string {
	parts := strings.Split(idToken, ".")
	if len(parts) < 2 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return ""
	}
	var claims map[string]any
	if json.Unmarshal(payload, &claims) != nil {
		return ""
	}
	for _, k := range []string{"email", "preferred_username", "name", "sub"} {
		if v, ok := claims[k].(string); ok && keep(v) {
			if line := plainLine(v, maxAccount); line != "" {
				return line
			}
		}
	}
	return ""
}

// plainLine is s as one line of at most n characters: no control or
// format characters (a bidi override among them), white space of any kind
// made one space, cut with an ellipsis.
func plainLine(s string, n int) string {
	s = strings.Map(func(c rune) rune {
		if unicode.Is(unicode.Cf, c) {
			return -1
		}
		return c
	}, s)
	s = strings.Join(strings.FieldsFunc(s, func(c rune) bool { return unicode.IsSpace(c) || unicode.IsControl(c) }), " ")
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return strings.TrimSpace(string([]rune(s)[:n-1])) + "…"
}
