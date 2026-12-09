package mcplogin

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcpclient"
)

var (
	_ mcpclient.Refresher    = (*clientCredsAuth)(nil)
	_ mcpclient.ScopeWatcher = (*clientCredsAuth)(nil)
)

// tokenCache keeps the tokens of the servers that sign in with client
// credentials, in this process's memory only: one entry per server entry
// (tokenKey), each with its own turn, so the dials of one entry ask for
// one token and those of two entries never wait for each other.
type tokenCache struct {
	mu      sync.Mutex
	entries map[tokenKey]*clientToken
	// waiting, when set, is called when a dial is about to wait for another
	// request of its entry's token. Only tests set it.
	waiting func()
}

// tokenKey is what makes the tokens of two server entries one: the address
// a token is for (config.MCPServer.Resource), the oauth_client credential
// the entry names, the issuer it names (none when it leaves it to
// discovery), the scopes it asks for (none when it leaves them to
// discovery) and the client_cert credential it presents on the server's
// origin (none without one), which its discovery and token requests carry.
type tokenKey struct{ resource, client, issuer, scopes, cert string }

// clientKey is the tokenKey of a server entry whose oauth block signs in
// with client credentials.
func clientKey(srv config.MCPServer) tokenKey {
	o := srv.OAuth
	return tokenKey{resource: srv.Resource(), client: o.Client, issuer: o.Issuer, scopes: strings.Join(o.Scopes, " "), cert: srv.ClientCert}
}

// clientToken is one entry's discovery, token and last failure. turn
// holds one value while a caller reads, discovers or asks for them; the
// other fields are read and written only by that caller.
type clientToken struct {
	turn chan struct{}
	// d is what discovery found, kept while it gives tokens: a fetch that
	// fails drops it with the token, so the next one discovers again.
	d *discovery
	// tok is the newest token.
	tok ccToken
	// failErr is the error of the last attempt (a discovery and a token
	// request), which ended at failedAt on the resolver's clock; nil once
	// an attempt gave a token. A dial that began to wait for the turn
	// before failedAt gets that error, and nothing is asked again for it.
	failErr  error
	failedAt time.Time
}

// ccToken is a client credentials token: its value, when it expires (zero
// when the answer said nothing: it is then used until a 401), and how much
// of it must be left for it to be used (tokenMargin).
type ccToken struct {
	value  string
	expiry time.Time
	margin time.Duration
}

// usable reports whether t can be sent now: it has a value and more than
// its margin left. A token with no expiry is usable until a 401.
func (r *Resolver) usable(t ccToken) bool {
	return t.value != "" && (t.expiry.IsZero() || t.expiry.Sub(r.d.Now()) > t.margin)
}

// tokenMargin is how much of a client credentials token that lives
// lifetime must be left for it to be used: the smaller of a minute
// (refreshMargin) and half its lifetime, so a token that lives a minute or
// less is renewed halfway through instead of at every request.
func tokenMargin(lifetime time.Duration) time.Duration {
	return min(refreshMargin, lifetime/2)
}

// entry is the cache's entry for k, made at its first use.
func (c *tokenCache) entry(k tokenKey) *clientToken {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[tokenKey]*clientToken{}
	}
	e := c.entries[k]
	if e == nil {
		e = &clientToken{turn: make(chan struct{}, 1)}
		c.entries[k] = e
	}
	return e
}

// clientCredentials is the login of the url server called name whose oauth
// block names a client and no person: a token of the client credentials
// grant, asked for at the first dial of the entry and kept in this kōjō
// server's memory (tokenCache) until no more than its margin is left
// (tokenMargin), or a 401 refuses it. Nothing is stored and nothing is
// audited, so it needs neither a Connect nor secrets.key. The client is
// checked first (checkClient), before any request. The authorization
// server is discovered before the first token, and again after a token
// request that failed. A dial whose token cannot be had fails with the
// reason in fixed words.
func (r *Resolver) clientCredentials(ctx context.Context, name string, srv config.MCPServer) (*Login, error) {
	if err := r.checkClient(name, srv); err != nil {
		return nil, err
	}
	a := &clientCredsAuth{r: r, name: name, srv: srv, e: r.tokens.entry(clientKey(srv)), seen: &seen{}}
	if _, err := a.renew(ctx, ""); err != nil {
		return nil, err
	}
	return newLogin("client_credentials", a, a.seen.list), nil
}

// checkClient is the part of the check of the entry's client that needs no
// discovery, made before any request: the oauth block names a client, one
// of kojo.yaml's credentials, of type oauth_client, whose hosts list the
// server's host. The words are clientFor's. Where its secret may go
// (token_hosts) is checked before every token request (fetchClientToken).
func (r *Resolver) checkClient(name string, srv config.MCPServer) error {
	cred := srv.OAuth.Client
	if cred == "" {
		return refused("the MCP server %s signs in with client_credentials, which needs a client: name an oauth_client credential as the oauth block's client", name)
	}
	nc, ok := r.lookup(cred)
	switch {
	case !ok:
		return unknown(cred)
	case nc.Kind() != config.CredentialOAuthClient:
		return refused("credential %s is of type %s: an oauth block's client names a credential of type oauth_client", cred, nc.Kind())
	}
	host, err := serverHost(name, srv.URL)
	if err != nil {
		return err
	}
	if !nc.AllowsHost(host) {
		return refused("%s", nc.HostsError(cred, shownEgress(srv.URL)).Error())
	}
	return nil
}

// clientCredsAuth is a client credentials login's mcpclient.Auth, one per
// dial: a Refresher and a ScopeWatcher. What dials share is the cache's
// entry.
type clientCredsAuth struct {
	r    *Resolver
	name string
	srv  config.MCPServer
	e    *clientToken
	// seen keeps the tokens this dial was given: the login's secrets.
	seen *seen

	mu sync.Mutex
	// access is the token this dial sends; expiry and margin are its
	// (ccToken).
	access string
	expiry time.Time
	margin time.Duration
	// guard holds the dial's 401 and failed-renewal rules.
	guard renewGuard
}

// Authorize sets the token, renewed first when no more than its margin is
// left (tokenMargin). A token whose answer gave no expiry is never due.
func (a *clientCredsAuth) Authorize(req *http.Request) error {
	a.mu.Lock()
	token, expiry, margin := a.access, a.expiry, a.margin
	a.mu.Unlock()
	if !a.r.usable(ccToken{value: token, expiry: expiry, margin: margin}) {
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
// clock, is the server's answer. Of several requests refused at once for
// one token, the first asks for a new one and the others take it.
func (a *clientCredsAuth) Unauthorized(ctx context.Context, refused *http.Request) error {
	return a.guard.unauthorized(ctx, a.r.d.Now, refused, a.renew)
}

// Forbidden logs a 403 that asks for more scope (RFC 6750's
// insufficient_scope), naming the scope when it is a list of scope tokens.
// No row keeps a client credentials login, so there is no last failure to
// note it in; the entry's scopes say what the next token asks for. Nobody
// is asked: the call fails.
func (a *clientCredsAuth) Forbidden(_ context.Context, _ *http.Request, challenges []string) {
	if note, ok := scopeNote(challenges); ok {
		a.r.d.Log.Warn("mcp login: "+note+": the scopes of the server's oauth block are what a client credentials token asks for", "server", a.name)
	}
}

// renew gives the token this dial sends from now on, instead of used (""
// at the dial): the entry's (clientToken). A renewal of used that failed
// less than renewAgainAfter ago fails again with its error, and nothing is
// asked.
func (a *clientCredsAuth) renew(ctx context.Context, used string) (string, error) {
	r := a.r
	if err := a.guard.recent(r.d.Now(), used); err != nil {
		return "", err
	}
	tok, err := r.clientToken(ctx, a.name, a.srv, a.e, used)
	if err != nil {
		a.guard.failed(r.d.Now(), used, err)
		return "", err
	}
	a.mu.Lock()
	a.access, a.expiry, a.margin = tok.value, tok.expiry, tok.margin
	a.mu.Unlock()
	a.guard.succeeded()
	a.seen.add(tok.value)
	return tok.value, nil
}

// clientToken is the token of the entry e for a dial that sent used: e's
// own when it holds another one that is usable, which another dial asked
// for; else the error of an attempt that ended after this dial began to
// wait for e (one failure answers every dial that waited for it, and
// nothing is asked again for them); otherwise a new one, from the token
// endpoint e's discovery found (discovered first when there is none). The
// wait for e ends with ctx, or after refreshBound. The discovery and the
// token request run on ctx without its cancellation and with
// refreshBound, so a caller that goes away does not fail those waiting
// behind it. A failure keeps nothing but its error and when it ended.
func (r *Resolver) clientToken(ctx context.Context, name string, srv config.MCPServer, e *clientToken, used string) (ccToken, error) {
	began := r.d.Now()
	if err := r.takeTurn(ctx, name, e); err != nil {
		return ccToken{}, err
	}
	defer func() { <-e.turn }()
	if e.tok.value != used && r.usable(e.tok) {
		return e.tok, nil
	}
	if e.failErr != nil && began.Before(e.failedAt) {
		return ccToken{}, e.failErr
	}
	tok, err := r.attempt(ctx, name, srv, e)
	if err != nil {
		e.failErr, e.failedAt = err, r.d.Now()
		return ccToken{}, err
	}
	e.tok, e.failErr = tok, nil
	return tok, nil
}

// attempt is clientToken's discovery, when e has none, and token request,
// on ctx without its cancellation and with refreshBound. It drops e's
// discovery and token first, and keeps the discovery again with a token.
func (r *Resolver) attempt(ctx context.Context, name string, srv config.MCPServer, e *clientToken) (ccToken, error) {
	work, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.refreshBound())
	defer cancel()
	d := e.d
	e.d, e.tok = nil, ccToken{}
	if d == nil {
		var err error
		if d, err = r.discover(work, name, srv); err != nil {
			return ccToken{}, err
		}
	}
	tok, err := r.fetchClientToken(work, name, srv, d)
	if err != nil {
		return ccToken{}, err
	}
	e.d = d
	return tok, nil
}

// takeTurn takes e's turn: at once when nobody holds it, else when the
// holder lets it go, unless ctx ends first (the caller went away) or
// refreshBound passes (Upstream, waited too long). Nobody is asked either
// way.
func (r *Resolver) takeTurn(ctx context.Context, name string, e *clientToken) error {
	select {
	case e.turn <- struct{}{}:
		return nil
	default:
	}
	if r.tokens.waiting != nil {
		r.tokens.waiting()
	}
	wait, cancel := context.WithTimeout(ctx, r.refreshBound())
	defer cancel()
	select {
	case e.turn <- struct{}{}:
		return nil
	case <-wait.Done():
	}
	if err := ctx.Err(); err != nil {
		r.d.Log.Debug("mcp login: a dial ended while it waited for another request of its token", "server", name)
		return &Error{Kind: Upstream, Msg: fmt.Sprintf("the MCP server %s got no token: the request ended while another request of its token was under way", name), cause: err}
	}
	r.d.Log.Warn("mcp login: a dial waited too long for another request of its token", "server", name)
	return &Error{Kind: Upstream, Msg: fmt.Sprintf("the MCP server %s got no token: kōjō waited too long for another request of its token", name)}
}

// fetchClientToken asks d's token endpoint for a token of the client
// credentials grant, with the resource and the scopes d found. The client
// is the oauth_client credential the entry names (clientFor): its secret
// goes only to a token endpoint on one of its token_hosts, for a server on
// one of its hosts, and is sent once, in the place the endpoint's
// token_endpoint_auth_methods_supported says (clientFor's style is never
// x/oauth2's auto-detection, which would send it again in the other place
// after a refusal). The request goes through tokenClient. A failure is
// told by the status and the error code kōjō's transport saw (failed);
// nothing else of the answer is kept or logged. A token kōjō does not keep
// (not Bearer, shorter than 8 bytes, or with a byte RFC 6749 does not
// allow a token) is one.
func (r *Resolver) fetchClientToken(ctx context.Context, name string, srv config.MCPServer, d *discovery) (ccToken, error) {
	client, _, err := r.clientFor(ctx, name, srv, d, nil)
	if err != nil {
		return ccToken{}, err
	}
	cfg := clientcredentials.Config{
		ClientID: client.ID, ClientSecret: client.Secret, TokenURL: d.TokenEndpoint, Scopes: d.Scopes,
		EndpointParams: url.Values{"resource": {d.Resource}}, AuthStyle: client.AuthStyle,
	}
	c, a := noting(r.tokenClient(srv), maxAnswer)
	tok, err := cfg.Token(context.WithValue(ctx, oauth2.HTTPClient, c))
	host := hostOfAddress(d.TokenEndpoint)
	const what = "asking the token endpoint for a client credentials token"
	if err != nil {
		return ccToken{}, r.failed(ctx, name, what, host, a)
	}
	if (tok.TokenType != "" && !strings.EqualFold(tok.TokenType, "bearer")) || !tokenValue(tok.AccessToken) {
		r.d.Log.Warn("mcp login: the token endpoint answered with no token kōjō keeps", "server", name, "host", host)
		return ccToken{}, &Error{Kind: Upstream, Msg: fmt.Sprintf("%s at %s failed: its answer is not a token kōjō keeps", what, host)}
	}
	return r.lifetimeOf(tok), nil
}

// lifetimeOf is tok as kōjō keeps it: when it expires on the resolver's
// clock and its margin (tokenMargin), both zero when its answer gave no
// positive expires_in (the token is then used until a 401). x/oauth2 sets
// tok.Expiry on the process's clock as it reads the answer: what is left
// of it, in whole seconds as expires_in counts them, is its lifetime,
// added to the resolver's now.
func (r *Resolver) lifetimeOf(tok *oauth2.Token) ccToken {
	t := ccToken{value: tok.AccessToken}
	if tok.Expiry.IsZero() {
		return t
	}
	left := time.Until(tok.Expiry).Round(time.Second)
	if left <= 0 {
		return t
	}
	t.expiry, t.margin = r.d.Now().Add(left), tokenMargin(left)
	return t
}
