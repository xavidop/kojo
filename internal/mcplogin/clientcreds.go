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
}

// tokenKey is what makes the tokens of two server entries one: the address
// a token is for (config.MCPServer.Resource), the oauth_client credential
// the entry names, the issuer it names (none when it leaves it to
// discovery) and the scopes it asks for (none when it leaves them to
// discovery).
type tokenKey struct{ resource, client, issuer, scopes string }

// clientKey is the tokenKey of a server entry whose oauth block signs in
// with client credentials.
func clientKey(srv config.MCPServer) tokenKey {
	o := srv.OAuth
	return tokenKey{resource: srv.Resource(), client: o.Client, issuer: o.Issuer, scopes: strings.Join(o.Scopes, " ")}
}

// clientToken is one entry's discovery and token. turn holds one value
// while a caller reads, discovers or asks for them; d, token and expiry
// are read and written only by that caller.
type clientToken struct {
	turn chan struct{}
	// d is what discovery found, kept while it gives tokens: a fetch that
	// fails drops it with the token, so the next one discovers again.
	d *discovery
	// token is the newest token; expiry is when it expires, zero when the
	// answer said nothing (it is then used until a 401).
	token  string
	expiry time.Time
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
// server's memory (tokenCache) until less than a minute of it is left, or
// a 401 refuses it. Nothing is stored and nothing is audited, so it needs
// neither a Connect nor secrets.key. The authorization server is
// discovered before the first token, and again after a token request that
// failed. A dial whose token cannot be had fails with the reason in fixed
// words.
func (r *Resolver) clientCredentials(ctx context.Context, name string, srv config.MCPServer) (*Login, error) {
	a := &clientCredsAuth{r: r, name: name, srv: srv, e: r.tokens.entry(clientKey(srv)), seen: &seen{}}
	if _, err := a.renew(ctx, ""); err != nil {
		return nil, err
	}
	return newLogin("client_credentials", a, a.seen.list), nil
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
	// access and expiry are the token this dial sends and when it expires.
	access string
	expiry time.Time
	// retried is the token a 401 renewed, at retriedAt: a 401 for it too
	// within renewAgainAfter is the server's answer.
	retried   string
	retriedAt time.Time
	// failErr is the error of the last renewal of the token failedFor,
	// which failed at failedAt: renew gives it again for renewAgainAfter.
	failedFor string
	failedAt  time.Time
	failErr   error
}

// Authorize sets the token, renewed first when less than a minute of it
// is left. A token whose answer gave no expiry is never due.
func (a *clientCredsAuth) Authorize(req *http.Request) error {
	a.mu.Lock()
	token, expiry := a.access, a.expiry
	a.mu.Unlock()
	if a.r.due(expiry) {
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
	used := bearerToken(refused.Header.Get("Authorization"))
	a.mu.Lock()
	again := used == a.retried && a.r.d.Now().Sub(a.retriedAt) < renewAgainAfter
	a.mu.Unlock()
	if again {
		return errRefusedAgain
	}
	token, err := a.renew(ctx, used)
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.retried, a.retriedAt = token, a.r.d.Now()
	a.mu.Unlock()
	return nil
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
	a.mu.Lock()
	if a.failErr != nil && a.failedFor == used && r.d.Now().Sub(a.failedAt) < renewAgainAfter {
		err := a.failErr
		a.mu.Unlock()
		return "", err
	}
	a.mu.Unlock()
	token, expiry, err := r.clientToken(ctx, a.name, a.srv, a.e, used)
	if err != nil {
		a.mu.Lock()
		a.failedFor, a.failedAt, a.failErr = used, r.d.Now(), err
		a.mu.Unlock()
		return "", err
	}
	a.mu.Lock()
	a.access, a.expiry, a.failErr = token, expiry, nil
	a.mu.Unlock()
	a.seen.add(token)
	return token, nil
}

// clientToken is the token of the entry e for a dial that sent used: e's
// own when it holds another one that is not due, which another dial asked
// for; otherwise a new one, from the token endpoint e's discovery found
// (discovered first when there is none). The wait for e ends with ctx, or
// after refreshBound. The discovery and the token request run on ctx
// without its cancellation and with refreshBound, so a caller that goes
// away does not fail those waiting behind it. A failure keeps nothing.
func (r *Resolver) clientToken(ctx context.Context, name string, srv config.MCPServer, e *clientToken, used string) (string, time.Time, error) {
	if err := r.takeTurn(ctx, name, e); err != nil {
		return "", time.Time{}, err
	}
	defer func() { <-e.turn }()
	if e.token != "" && e.token != used && !r.due(e.expiry) {
		return e.token, e.expiry, nil
	}
	work, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.refreshBound())
	defer cancel()
	d := e.d
	e.d, e.token, e.expiry = nil, "", time.Time{}
	if d == nil {
		var err error
		if d, err = r.discover(work, name, srv); err != nil {
			return "", time.Time{}, err
		}
	}
	token, expiry, err := r.fetchClientToken(work, name, srv, d)
	if err != nil {
		return "", time.Time{}, err
	}
	e.d, e.token, e.expiry = d, token, expiry
	return token, expiry, nil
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
func (r *Resolver) fetchClientToken(ctx context.Context, name string, srv config.MCPServer, d *discovery) (string, time.Time, error) {
	client, _, err := r.clientFor(ctx, name, srv, d, nil)
	if err != nil {
		return "", time.Time{}, err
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
		return "", time.Time{}, r.failed(ctx, name, what, host, a)
	}
	if (tok.TokenType != "" && !strings.EqualFold(tok.TokenType, "bearer")) || !tokenValue(tok.AccessToken) {
		r.d.Log.Warn("mcp login: the token endpoint answered with no token kōjō keeps", "server", name, "host", host)
		return "", time.Time{}, &Error{Kind: Upstream, Msg: fmt.Sprintf("%s at %s failed: its answer is not a token kōjō keeps", what, host)}
	}
	return tok.AccessToken, r.expiryOf(tok), nil
}

// expiryOf is when tok expires on the resolver's clock, zero when its
// answer gave no positive expires_in (the token is then used until a 401).
// x/oauth2 sets tok.Expiry on the process's clock as it reads the answer:
// what is left of it, in whole seconds as expires_in counts them, is
// added to the resolver's now.
func (r *Resolver) expiryOf(tok *oauth2.Token) time.Time {
	if tok.Expiry.IsZero() {
		return time.Time{}
	}
	left := time.Until(tok.Expiry).Round(time.Second)
	if left <= 0 {
		return time.Time{}
	}
	return r.d.Now().Add(left)
}
