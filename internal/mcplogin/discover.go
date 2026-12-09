package mcplogin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"

	"github.com/xavidop/kojo/internal/config"
)

// discovery is what kōjō learnt of the authorization server of a url
// server whose entry has an oauth block.
type discovery struct {
	// Resource is the server's address as configured
	// (config.MCPServer.Resource): the resource parameter of every
	// request, whichever document named the authorization server.
	Resource string
	// Issuer is the authorization server's issuer, as its metadata gives
	// it; IssuerSet is whether the entry named it.
	Issuer    string
	IssuerSet bool
	// The endpoints, each checked by checkEndpoint. Unless the entry names
	// the issuer, the authorization and token endpoints are on the issuer's
	// host and port, and a registration or revocation endpoint elsewhere is
	// left out.
	AuthorizationEndpoint, TokenEndpoint, RegistrationEndpoint, RevocationEndpoint string
	// Scopes are the scopes to ask for; TokenAuthMethods are the token
	// endpoint's token_endpoint_auth_methods_supported.
	Scopes, TokenAuthMethods []string
	// ClientDocuments is whether the authorization server reads client ID
	// metadata documents; SendsIss whether it adds iss to its
	// authorization responses (RFC 9207).
	ClientDocuments, SendsIss bool
}

// Bounds of what discovery keeps of what a server says.
const (
	// maxScope bounds one scope, maxScopes how many are asked for.
	maxScope, maxScopes = 128, 64
	// maxAuthMethods bounds token_endpoint_auth_methods_supported.
	maxAuthMethods = 16
)

// initialize is the probe's body: a JSON-RPC initialize, which an MCP
// server answers 401 with its challenge when it wants a token.
const initialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"kojo","version":"1"}}}`

// discover finds the authorization server of the url server called name
// and what kōjō needs of it. The server's address, the entry's issuer and
// its client_cert are checked before any request. Then one POST of an
// initialize without a token reads the server's challenge; the protected
// resource metadata is the first document that names its resource of the
// challenge's resource_metadata, RFC 9728's well-known address at the
// server's path and the one at its root (resourceMetadata; with the
// entry's issuer set, none costs only its scopes); the issuer is the
// entry's, else the metadata's first authorization server, else (no
// metadata) the server's own origin; and the
// authorization server's metadata comes from RFC 8414's addresses (and
// OpenID's) for that issuer. Every address is checked by checkEndpoint
// before the SDK's readers get it, and every request goes through
// metaClient.
//
// Scopes are the entry's, else the challenge's scope, else the resource
// metadata's scopes_supported; in those two cases offline_access is added
// for the authorization code grant when the authorization server lists
// it. That grant needs PKCE with S256.
func (r *Resolver) discover(ctx context.Context, name string, srv config.MCPServer) (*discovery, error) {
	var o config.MCPOAuth
	if srv.OAuth != nil {
		o = *srv.OAuth
	}
	code := srv.OAuth.GrantOrDefault() == config.GrantAuthorizationCode
	resource := srv.Resource()
	ru, err := r.checkEndpoint(resource)
	if err != nil {
		return nil, about("the url of the MCP server "+name, err)
	}
	if o.Issuer != "" {
		if _, err := r.checkEndpoint(o.Issuer); err != nil {
			return nil, about("the issuer", err)
		}
	}
	if srv.ClientCert != "" {
		if _, err := r.clientCert(name, srv); err != nil {
			return nil, err
		}
	}
	meta := r.metaClient(srv)

	challenges, err := r.probe(ctx, name, meta, srv)
	if err != nil {
		return nil, err
	}
	prm, err := r.resourceMetadata(ctx, name, meta, resource, ru, resourceMetadataURL(challenges), o.Issuer != "")
	if err != nil {
		return nil, err
	}
	issuer := o.Issuer
	switch {
	case issuer != "":
	case prm != nil && len(prm.AuthorizationServers) > 0:
		issuer = prm.AuthorizationServers[0]
		if _, err := r.checkEndpoint(issuer); err != nil {
			return nil, about("the authorization server the protected resource metadata names", err)
		}
	case prm != nil:
		r.d.Log.Warn("mcp login: the protected resource metadata names no authorization server", "server", name, "host", shownHost(ru))
		return nil, &Error{Kind: Upstream, Msg: fmt.Sprintf("the protected resource metadata of the MCP server %s names no authorization server: set issuer in the server's oauth block", name)}
	default:
		issuer = originOf(ru)
	}

	asm, err := r.serverMetadata(ctx, name, meta, issuer, o.Issuer != "", code)
	if err != nil {
		return nil, err
	}
	d, err := r.endpoints(name, issuer, o.Issuer != "", asm, code)
	if err != nil {
		return nil, err
	}
	d.Resource, d.Issuer, d.IssuerSet = resource, asm.Issuer, o.Issuer != ""
	d.ClientDocuments = asm.ClientIDMetadataDocumentSupported
	d.SendsIss = asm.AuthorizationResponseIssParameterSupported
	for _, m := range asm.TokenEndpointAuthMethodsSupported {
		if codePattern.MatchString(m) && !slices.Contains(d.TokenAuthMethods, m) && len(d.TokenAuthMethods) < maxAuthMethods {
			d.TokenAuthMethods = append(d.TokenAuthMethods, m)
		}
	}

	if len(o.Scopes) > 0 {
		d.Scopes = slices.Clone(o.Scopes)
		return d, nil
	}
	if s := challengeScope(challenges); s != "" {
		d.Scopes = scopeTokens(strings.Fields(s))
	}
	if len(d.Scopes) == 0 && prm != nil {
		d.Scopes = scopeTokens(prm.ScopesSupported)
	}
	if len(d.Scopes) > 0 && code && slices.Contains(asm.ScopesSupported, "offline_access") && !slices.Contains(d.Scopes, "offline_access") {
		d.Scopes = append(d.Scopes, "offline_access")
	}
	return d, nil
}

// probe sends the server an initialize without a token and returns the
// challenges of its answer when it is 401 or 403. A server that does not
// challenge gives none; one that cannot be reached is an error.
func (r *Resolver) probe(ctx context.Context, name string, c *http.Client, srv config.MCPServer) ([]oauthex.Challenge, error) {
	u, err := url.Parse(srv.URL)
	if err != nil {
		return nil, refused("the url of the MCP server %s is not an address", name)
	}
	u.Fragment, u.RawFragment = "", ""
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), strings.NewReader(initialize))
	if err != nil {
		return nil, refused("the url of the MCP server %s is not an address", name)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	nc, a := noting(c, 0)
	resp, err := nc.Do(req)
	if err != nil {
		return nil, r.failed(ctx, name, "reaching the MCP server", shownHost(u), a)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
		return nil, nil
	}
	cs, err := oauthex.ParseWWWAuthenticate(resp.Header.Values("WWW-Authenticate"))
	if err != nil {
		r.d.Log.Debug("mcp login: the server's challenge does not parse, and is not used", "server", name)
		return nil, nil
	}
	return cs, nil
}

// resourceMetadataURL is the resource_metadata of the first Bearer
// challenge that has one, else of the first other challenge that has one.
func resourceMetadataURL(cs []oauthex.Challenge) string {
	var other string
	for _, c := range cs {
		u := c.Params["resource_metadata"]
		switch {
		case u == "":
		case c.Scheme == "bearer":
			return u
		case other == "":
			other = u
		}
	}
	return other
}

// challengeScope is the scope of the first Bearer challenge that has one.
func challengeScope(cs []oauthex.Challenge) string {
	for _, c := range cs {
		if c.Scheme == "bearer" && c.Params["scope"] != "" {
			return c.Params["scope"]
		}
	}
	return ""
}

// scopeTokens are the scopes of in that are scope tokens (RFC 6749 §3.3)
// of at most maxScope bytes, each once, at most maxScopes of them.
func scopeTokens(in []string) []string {
	var out []string
	for _, s := range in {
		if len(out) == maxScopes {
			break
		}
		if s == "" || len(s) > maxScope || strings.ContainsFunc(s, notScopeChar) || slices.Contains(out, s) {
			continue
		}
		out = append(out, s)
	}
	return out
}

// notScopeChar is a character a scope token may not hold: anything but
// %x21, %x23-5B and %x5D-7E.
func notScopeChar(c rune) bool { return c <= ' ' || c >= 0x7f || c == '"' || c == '\\' }

// originOf is u's scheme and host as written, with no path.
func originOf(u *url.URL) string {
	o := url.URL{Scheme: u.Scheme, Host: u.Host}
	return o.String()
}

// prmCandidate is an address of protected resource metadata, and the
// resource the document there must name (RFC 9728 §3.3).
type prmCandidate struct{ url, resource string }

// prmRead is what became of one candidate of the protected resource
// metadata.
type prmRead int

const (
	// prmFound is a document that names the candidate's resource.
	prmFound prmRead = iota
	// prmMissing is an address that answered 4xx.
	prmMissing
	// prmPassed is a candidate that failed and is passed over: a redirect
	// kōjō does not follow, a request that failed, an answer it cannot
	// read.
	prmPassed
	// prmOther is a document that names another resource.
	prmOther
	// prmUnusable is a document that names the candidate's resource and
	// cannot be used (it names an authorization server kōjō refuses).
	prmUnusable
	// prmEnded is a request that ended with the caller's context or ran
	// out of time.
	prmEnded
)

// resourceMetadata reads the server's protected resource metadata. The
// candidates are fromChallenge and RFC 9728's well-known address at the
// server's path, both for the server's address, then the well-known
// address at its root, for its origin; each address is asked once for
// each resource. The first document that names its candidate's resource
// is taken (the same resource written another way counts: the case of the
// scheme and the host, a default port, one trailing slash).
//
// A candidate is passed over when kōjō refuses its address (checkEndpoint),
// when it answers 4xx, when it fails (a redirect kōjō does not follow, an
// answer it cannot read) and when its document names another resource. A
// document that names its resource and cannot be used ends the walk, and
// so do the caller's context ending and a request running out of time.
//
// With issuerSet (the entry names its issuer), no document costs only its
// scopes: discovery goes on (nil, nil), except after the caller's context
// ended or a request ran out of time. Without it, a document that named
// another resource is refused when none named this one, else the first
// failure is returned; when every candidate answered 4xx there is no
// metadata (nil, nil).
func (r *Resolver) resourceMetadata(ctx context.Context, name string, meta *http.Client, resource string, ru *url.URL, fromChallenge string, issuerSet bool) (*oauthex.ProtectedResourceMetadata, error) {
	root := originOf(ru)
	var (
		cands        []prmCandidate
		other, first error
	)
	if fromChallenge != "" {
		if _, err := r.checkEndpoint(fromChallenge); err != nil {
			first = about("the challenge's resource_metadata", err)
		} else {
			cands = append(cands, prmCandidate{fromChallenge, resource})
		}
	}
	if p := strings.TrimLeft(ru.EscapedPath(), "/"); p != "" {
		cands = append(cands, prmCandidate{root + "/.well-known/oauth-protected-resource/" + p, resource})
	}
	cands = append(cands, prmCandidate{root + "/.well-known/oauth-protected-resource", root})

	tried := map[prmCandidate]bool{}
	for _, c := range cands {
		if tried[c] {
			continue
		}
		tried[c] = true
		prm, got, err := r.readResourceMetadata(ctx, name, meta, c)
		switch got {
		case prmFound:
			return prm, nil
		case prmEnded:
			return nil, err
		case prmUnusable:
			return nil, r.withoutMetadata(name, issuerSet, err)
		case prmOther:
			if other == nil {
				other = err
			}
		case prmPassed:
			if first == nil {
				first = err
			}
		}
	}
	if other != nil {
		return nil, r.withoutMetadata(name, issuerSet, other)
	}
	if first != nil {
		return nil, r.withoutMetadata(name, issuerSet, first)
	}
	return nil, nil
}

// withoutMetadata is err, why no protected resource metadata is used,
// unless the entry names its issuer: then discovery goes on without it,
// and the reason is logged.
func (r *Resolver) withoutMetadata(name string, issuerSet bool, err error) error {
	if !issuerSet {
		return err
	}
	r.d.Log.Warn("mcp login: no protected resource metadata is used; discovery goes on with the entry's issuer, and the scopes come from the entry or the challenge", "server", name, "reason", Message(err))
	return nil
}

// readResourceMetadata reads the document at c.
func (r *Resolver) readResourceMetadata(ctx context.Context, name string, meta *http.Client, c prmCandidate) (*oauthex.ProtectedResourceMetadata, prmRead, error) {
	const what = "reading the protected resource metadata"
	host := hostOfAddress(c.url)
	want := c.resource
	// The second round asks with the resource as the document writes it,
	// once kōjō found it is the same resource.
	for range 2 {
		nc, a := noting(meta, maxMetadata)
		prm, err := oauthex.GetProtectedResourceMetadata(ctx, c.url, want, nc)
		if err == nil {
			return prm, prmFound, nil
		}
		status, body, terr, redirect := a.result()
		switch {
		case ctx.Err() != nil, a.timedOut():
			return nil, prmEnded, r.failed(ctx, name, what, host, a)
		case terr == nil && redirect == nil && status >= 400 && status < 500:
			return nil, prmMissing, nil
		case terr != nil, redirect != nil, status != http.StatusOK:
			return nil, prmPassed, r.failed(ctx, name, what, host, a)
		}
		var doc oauthex.ProtectedResourceMetadata
		if json.NewDecoder(bytes.NewReader(body)).Decode(&doc) != nil {
			return nil, prmPassed, r.failed(ctx, name, what, host, a)
		}
		switch {
		case !sameResource(doc.Resource, c.resource):
			r.d.Log.Warn("mcp login: the protected resource metadata names another resource", "server", name, "host", host)
			other := "another resource"
			if h := resourceHost(doc.Resource); h != "" {
				other = "a resource on " + h
			}
			return nil, prmOther, refused("the protected resource metadata at %s is for %s, not for %s (the MCP server %s)", host, other, c.resource, name)
		case doc.Resource != want:
			want = doc.Resource
			continue
		}
		// The document names this resource: the SDK refused one of its
		// authorization servers.
		for _, as := range doc.AuthorizationServers {
			if _, err := r.checkEndpoint(as); err != nil {
				return nil, prmUnusable, about("an authorization server the protected resource metadata names", err)
			}
		}
		return nil, prmUnusable, r.failed(ctx, name, what, host, a)
	}
	return nil, prmUnusable, &Error{Kind: Upstream, Msg: fmt.Sprintf("%s at %s failed: it changed while kōjō read it", what, host)}
}

// sameResource reports whether a and b name the same resource: the scheme
// and the host compare without case, a default port equals none, and the
// path compares exactly but for one trailing slash. Neither may have a
// user, a query or a fragment.
func sameResource(a, b string) bool {
	ua, ea := resourceURL(a)
	ub, eb := resourceURL(b)
	if ea != nil || eb != nil {
		return false
	}
	return origin(ua) == origin(ub) &&
		strings.TrimSuffix(ua.EscapedPath(), "/") == strings.TrimSuffix(ub.EscapedPath(), "/")
}

// resourceURL parses a resource: an absolute http or https URL with a host
// and no user, query or fragment.
func resourceURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return nil, err
	case strings.ContainsAny(raw, "?#"), u.User != nil, u.Opaque != "", u.Hostname() == "":
		return nil, errNotResource
	}
	switch strings.ToLower(u.Scheme) {
	case "https", "http":
		return u, nil
	}
	return nil, errNotResource
}

var errNotResource = errors.New("mcplogin: not a resource")

// resourceHost is the host of the resource raw names, as shownHost writes
// it, when raw is an http or https address of at most 512 bytes; else "".
// A path the server chose is never shown.
func resourceHost(raw string) string {
	if len(raw) > maxEndpoint {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Hostname() == "" {
		return ""
	}
	if s := strings.ToLower(u.Scheme); s != "https" && s != "http" {
		return ""
	}
	return shownHost(u)
}

// serverMetadata reads the authorization server's metadata for issuer. The
// SDK's reader checks that the document names issuer; when it refuses a
// document that kōjō can read, an endpoint kōjō would refuse too is named
// as endpoints names it.
func (r *Resolver) serverMetadata(ctx context.Context, name string, meta *http.Client, issuer string, set, code bool) (*oauthex.AuthServerMeta, error) {
	host := hostOfAddress(issuer)
	nc, a := noting(meta, maxMetadata)
	asm, err := auth.GetAuthServerMetadata(ctx, issuer, nc)
	switch {
	case err == nil && asm == nil:
		r.d.Log.Warn("mcp login: the authorization server publishes no metadata", "server", name, "host", host)
		return nil, &Error{Kind: Upstream, Msg: fmt.Sprintf("the authorization server at %s publishes no metadata (RFC 8414): an MCP server's authorization server does", host)}
	case err == nil:
		return asm, nil
	}
	if ctx.Err() == nil && a.ok() {
		_, body, _, _ := a.result()
		var doc oauthex.AuthServerMeta
		if json.NewDecoder(bytes.NewReader(body)).Decode(&doc) == nil {
			if strings.TrimSuffix(doc.Issuer, "/") != strings.TrimSuffix(issuer, "/") {
				r.d.Log.Warn("mcp login: the authorization server's metadata names another issuer", "server", name, "host", host)
				return nil, &Error{Kind: Upstream, Msg: fmt.Sprintf("the authorization server's metadata at %s names another issuer than the one it was read for", host)}
			}
			if _, err := r.endpoints(name, issuer, set, &doc, code); err != nil {
				return nil, err
			}
			r.d.Log.Warn("mcp login: the authorization server's metadata names an address kōjō does not use", "server", name, "host", host)
			return nil, &Error{Kind: Upstream, Msg: fmt.Sprintf("the authorization server's metadata at %s names an address kōjō does not use: one that is not https, or not a web address", host)}
		}
	}
	return nil, r.failed(ctx, name, "reading the authorization server's metadata", host, a)
}

// endpoints are the endpoints of asm that kōjō uses, each checked by
// checkEndpoint. Unless the entry names the issuer (set), the
// authorization and token endpoints must be on the issuer's host and port
// (an MCP server names its authorization server, and kōjō sends a person
// or a secret only where that server's own metadata is); a registration or
// revocation endpoint that does not pass is left out and logged. The
// authorization code grant (code) needs PKCE with S256 and an
// authorization endpoint.
func (r *Resolver) endpoints(name, issuer string, set bool, asm *oauthex.AuthServerMeta, code bool) (*discovery, error) {
	iu, err := url.Parse(issuer)
	if err != nil {
		return nil, refused("the issuer of the MCP server %s is not an address", name)
	}
	ih := hostPort(iu)
	if code && !slices.Contains(asm.CodeChallengeMethodsSupported, "S256") {
		return nil, refused("the authorization server at %s does not offer PKCE with S256 (code_challenge_methods_supported), which kōjō signs in with", shownHost(iu))
	}
	need := func(what, raw string) (string, error) {
		if raw == "" {
			return "", &Error{Kind: Upstream, Msg: fmt.Sprintf("the authorization server's metadata at %s names no %s", shownHost(iu), what)}
		}
		u, err := r.checkEndpoint(raw)
		if err != nil {
			return "", about("the "+what, err)
		}
		if !set && hostPort(u) != ih {
			return "", refused("the %s is on %s, not on %s, the host of the issuer the MCP server %s named: kōjō sends a person or a secret elsewhere only to an issuer the server's entry names (set issuer in the server's oauth block)", what, shownHost(u), shownHost(iu), name)
		}
		return raw, nil
	}
	optional := func(what, raw string) string {
		if raw == "" {
			return ""
		}
		u, err := r.checkEndpoint(raw)
		var reason string
		switch {
		case err != nil:
			reason = Message(about("the "+what, err))
		case !set && hostPort(u) != ih:
			reason = fmt.Sprintf("the %s is on %s, not on the issuer's host %s", what, shownHost(u), shownHost(iu))
		default:
			return raw
		}
		r.d.Log.Warn("mcp login: an endpoint of the authorization server is left out", "server", name, "reason", reason)
		return ""
	}
	d := &discovery{}
	if d.TokenEndpoint, err = need("token endpoint", asm.TokenEndpoint); err != nil {
		return nil, err
	}
	if code {
		if d.AuthorizationEndpoint, err = need("authorization endpoint", asm.AuthorizationEndpoint); err != nil {
			return nil, err
		}
		if err := ownParameters(name, d.AuthorizationEndpoint); err != nil {
			return nil, err
		}
	}
	d.RegistrationEndpoint = optional("registration endpoint", asm.RegistrationEndpoint)
	d.RevocationEndpoint = optional("revocation endpoint", asm.RevocationEndpoint)
	return d, nil
}

// authorizeParameters are the parameters that make kōjō's authorization
// request: those kōjō sets, and request and request_uri, a request object
// (RFC 9101) whose parameters an authorization server that accepts one
// takes in front of the query's.
var authorizeParameters = []string{"response_type", "client_id", "redirect_uri", "scope", "state", "code_challenge", "code_challenge_method", "resource", "request", "request_uri"}

// ownParameters refuses an authorization endpoint whose query names one of
// authorizeParameters, or does not parse. x/oauth2 adds kōjō's parameters
// after the query the endpoint has, so a redirect_uri or a state there
// would come first, and RFC 6749 allows each once; a request object there
// would replace them. The refusal names the parameter, never its value.
// Other parameters (a tenant) are kept.
func ownParameters(name, endpoint string) error {
	u, err := url.Parse(endpoint)
	if err != nil {
		return refused("the authorization endpoint of the MCP server %s is not an address", name)
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return refused("the query of the authorization endpoint of the MCP server %s does not parse", name)
	}
	for _, p := range authorizeParameters {
		if q.Has(p) {
			return refused("the authorization endpoint of the MCP server %s has %s in its query, a parameter of the authorization request kōjō makes itself: kōjō does not sign in there", name, p)
		}
	}
	return nil
}
