package mcplogin

import (
	"context"
	"encoding/json"
	"net/url"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/oauth2"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/store"
)

// registration is a client kōjō registered itself with an authorization
// server (dynamic client registration), kept with the login so the next
// sign-in to the same issuer, sending people back to the same address,
// registers nothing.
type registration struct {
	Issuer, Redirect, ClientID, ClientSecret string
	// AuthMethod is how the client authenticates at the token endpoint, as
	// the authorization server registered it: none, client_secret_basic or
	// client_secret_post.
	AuthMethod string
}

// oauthClient is the client kōjō signs in as: its ID, its secret (none for
// a public client), how it was registered (store.MCPReg...) and how it
// authenticates at the token endpoint.
type oauthClient struct {
	ID, Secret, Registration string
	AuthStyle                oauth2.AuthStyle
}

// The client kōjō registers, in a dynamic registration and in its client
// ID metadata document.
const (
	clientName = "kōjō"
	// maxClientID bounds a client ID an authorization server gives.
	maxClientID = 512
)

var (
	clientGrants        = []string{config.GrantAuthorizationCode, "refresh_token"}
	clientResponseTypes = []string{"code"}
)

// noClient is clientFor's refusal when the authorization server registers
// no client and the entry names none.
const noClient = "the authorization server registers no client by itself: register one by hand and set client_id"

// clientFor is the client kōjō signs in to the url server called name as,
// with the authorization server d describes: the oauth_client credential
// the entry names as its client (its secret sent only to a token endpoint
// on one of its token_hosts, and only for a server on one of its hosts),
// else the entry's client_id (a public client registered by hand), else as
// its registration says: kōjō's client ID metadata document (which needs
// an https server.public_url and an authorization server that reads them)
// or a dynamic registration (which needs a registration endpoint and
// server.public_url); auto takes the document when it can, else registers.
// The second result is the dynamic registration to keep, new or kept (one
// for the same issuer and redirect address is reused with no request); it
// is nil for every other client.
func (r *Resolver) clientFor(ctx context.Context, name string, srv config.MCPServer, d *discovery, kept *registration) (oauthClient, *registration, error) {
	var o config.MCPOAuth
	if srv.OAuth != nil {
		o = *srv.OAuth
	}
	switch {
	case o.Client != "":
		c, err := r.secretClient(name, srv, o.Client, d)
		return c, nil, err
	case o.ClientID != "":
		return oauthClient{ID: o.ClientID, Registration: store.MCPRegManual, AuthStyle: oauth2.AuthStyleInParams}, nil, nil
	case srv.OAuth.GrantOrDefault() == config.GrantClientCredentials:
		return oauthClient{}, nil, refused("the MCP server %s signs in with client_credentials, which needs a client: name an oauth_client credential as the oauth block's client", name)
	}
	public := r.d.PublicURL != ""
	https := strings.HasPrefix(strings.ToLower(r.d.PublicURL), "https://")
	switch srv.OAuth.RegistrationOrDefault() {
	case config.RegistrationDocument:
		switch {
		case !d.ClientDocuments:
			return oauthClient{}, nil, refused("the authorization server of the MCP server %s does not read client ID metadata documents: set registration to dynamic or auto, or register a client by hand and set client_id", name)
		case !public:
			return oauthClient{}, nil, refused("kōjō's client ID metadata document is served at server.public_url, which is not set")
		case !https:
			return oauthClient{}, nil, refused("a client ID metadata document needs an https server.public_url: the authorization server fetches it from there")
		}
		return r.documentClient(), nil, nil
	case config.RegistrationDynamic:
		switch {
		case d.RegistrationEndpoint == "":
			return oauthClient{}, nil, refused("the authorization server of the MCP server %s has no registration endpoint for dynamic client registration: register a client by hand and set client_id", name)
		case !public:
			return oauthClient{}, nil, refused("registering kōjō needs server.public_url, the address the authorization server sends a person back to, which is not set")
		}
		return r.dynamic(ctx, name, srv, d, kept)
	}
	switch {
	case d.ClientDocuments && https:
		return r.documentClient(), nil, nil
	case d.RegistrationEndpoint != "" && public:
		return r.dynamic(ctx, name, srv, d, kept)
	case !public && (d.ClientDocuments || d.RegistrationEndpoint != ""):
		return oauthClient{}, nil, refused("registering kōjō needs server.public_url, the address the authorization server sends a person back to, which is not set")
	case d.ClientDocuments:
		return oauthClient{}, nil, refused("the authorization server of the MCP server %s reads client ID metadata documents, which need an https server.public_url, and has no registration endpoint: make server.public_url https, or register a client by hand and set client_id", name)
	}
	return oauthClient{}, nil, refused("%s", noClient)
}

// checkClient is the oauth_client credential called cred as the client of
// the url server called name, checked as far as it can be with no
// discovery: one of kojo.yaml's credentials, of type oauth_client, whose
// hosts list the server's host. A refusal names the host and the
// credential, never a value. secretClient checks the rest before the
// secret is sent; clientCredentials checks this much before any request.
func (r *Resolver) checkClient(name string, srv config.MCPServer, cred string) (config.NamedCredential, error) {
	nc, ok := r.lookup(cred)
	switch {
	case !ok:
		return config.NamedCredential{}, unknown(cred)
	case nc.Kind() != config.CredentialOAuthClient:
		return config.NamedCredential{}, refused("credential %s is of type %s: an oauth block's client names a credential of type oauth_client", cred, nc.Kind())
	}
	host, err := serverHost(name, srv.URL)
	if err != nil {
		return config.NamedCredential{}, err
	}
	if !nc.AllowsHost(host) {
		return config.NamedCredential{}, refused("%s", nc.HostsError(cred, shownEgress(srv.URL)).Error())
	}
	return nc, nil
}

// secretClient is the oauth_client credential called cred as the client of
// the url server called name (checkClient). Its secret goes to the token
// endpoint only when token_hosts lists the endpoint's host, for a server
// whose host its hosts list. A refusal names the host and the credential,
// never a value.
func (r *Resolver) secretClient(name string, srv config.MCPServer, cred string, d *discovery) (oauthClient, error) {
	nc, err := r.checkClient(name, srv, cred)
	if err != nil {
		return oauthClient{}, err
	}
	tu, err := url.Parse(d.TokenEndpoint)
	if err != nil || tu.Hostname() == "" {
		return oauthClient{}, refused("the token endpoint of the MCP server %s is not known", name)
	}
	if th := sandbox.EgressHost(tu); !nc.AllowsTokenHost(th) {
		return oauthClient{}, refused("the credential %s may not be sent to %s: kojo.yaml lists the token endpoints' hosts it is for (credentials.%s.token_hosts)", cred, shownEgress(d.TokenEndpoint), cred)
	}
	c := oauthClient{ID: nc.ClientID, Secret: nc.Value, Registration: store.MCPRegClient}
	switch m := d.TokenAuthMethods; {
	case len(m) == 0, slices.Contains(m, "client_secret_basic"):
		// RFC 8414's default is client_secret_basic.
		c.AuthStyle = oauth2.AuthStyleInHeader
	case slices.Contains(m, "client_secret_post"):
		c.AuthStyle = oauth2.AuthStyleInParams
	default:
		return oauthClient{}, refused("the token endpoint of the MCP server %s takes neither client_secret_basic nor client_secret_post, so the credential %s cannot be sent there", name, cred)
	}
	return c, nil
}

// documentClient is kōjō's client ID metadata document as its client.
func (r *Resolver) documentClient() oauthClient {
	return oauthClient{ID: r.documentURL(), Registration: store.MCPRegDocument, AuthStyle: oauth2.AuthStyleInParams}
}

// dynamic registers kōjō with d's registration endpoint, or reuses kept
// when it is for the same issuer and redirect address. It asks for a
// public client (token_endpoint_auth_method none) with the authorization
// code and refresh token grants; a client the server gives a secret
// anyway authenticates as the server registered it. The request goes
// through tokenClient, so an answer over 64 KiB fails; a refusal is told
// by its status and error code, never its body.
func (r *Resolver) dynamic(ctx context.Context, name string, srv config.MCPServer, d *discovery, kept *registration) (oauthClient, *registration, error) {
	redirect := r.redirectURL()
	if kept != nil && kept.ClientID != "" && kept.Issuer == d.Issuer && kept.Redirect == redirect {
		c, err := keptClient(kept)
		return c, kept, err
	}
	if _, err := r.checkEndpoint(d.RegistrationEndpoint); err != nil {
		return oauthClient{}, nil, about("the registration endpoint", err)
	}
	host := hostOfAddress(d.RegistrationEndpoint)
	meta := &oauthex.ClientRegistrationMetadata{
		RedirectURIs:            []string{redirect},
		TokenEndpointAuthMethod: "none",
		GrantTypes:              slices.Clone(clientGrants),
		ResponseTypes:           slices.Clone(clientResponseTypes),
		ClientName:              clientName,
	}
	c, a := noting(r.tokenClient(srv), maxAnswer)
	resp, err := oauthex.RegisterClient(ctx, d.RegistrationEndpoint, meta, c)
	if err != nil {
		return oauthClient{}, nil, r.failed(ctx, name, "registering kōjō with the authorization server", host, a)
	}
	id := resp.ClientID
	if len(id) > maxClientID || !utf8.ValidString(id) || strings.ContainsFunc(id, unicode.IsControl) {
		r.d.Log.Warn("mcp login: the authorization server gave a client ID kōjō does not keep", "server", name, "host", host)
		return oauthClient{}, nil, &Error{Kind: Upstream, Msg: "registering kōjō with the authorization server at " + host + " failed: it gave a client ID kōjō does not keep (over 512 bytes, or with control characters)"}
	}
	if Redact(id, []string{resp.ClientSecret}) != id {
		// The ID goes into the authorize address and onto every page.
		r.d.Log.Warn("mcp login: the authorization server gave a client ID that holds its client secret", "server", name, "host", host)
		return oauthClient{}, nil, &Error{Kind: Upstream, Msg: "registering kōjō with the authorization server at " + host + " failed: it gave a client ID that holds the client secret it gave"}
	}
	method := resp.TokenEndpointAuthMethod
	if method == "" {
		// RFC 7591 §2: a client registered without a method uses
		// client_secret_basic; one without a secret can use none.
		method = "none"
		if resp.ClientSecret != "" {
			method = "client_secret_basic"
		}
	}
	reg := &registration{Issuer: d.Issuer, Redirect: redirect, ClientID: id, ClientSecret: resp.ClientSecret, AuthMethod: method}
	client, err := keptClient(reg)
	if err != nil {
		r.d.Log.Warn("mcp login: the authorization server registered kōjō with a way to authenticate it does not use", "server", name, "host", host)
		return oauthClient{}, nil, err
	}
	r.d.Log.Info("mcp login: kōjō registered with the authorization server", "server", name, "host", host)
	return client, reg, nil
}

// keptClient is the client of a dynamic registration.
func keptClient(reg *registration) (oauthClient, error) {
	c := oauthClient{ID: reg.ClientID, Registration: store.MCPRegDynamic, AuthStyle: oauth2.AuthStyleInParams}
	switch reg.AuthMethod {
	case "none":
		return c, nil
	case "client_secret_post", "client_secret_basic":
		if reg.ClientSecret == "" {
			break
		}
		c.Secret = reg.ClientSecret
		if reg.AuthMethod == "client_secret_basic" {
			c.AuthStyle = oauth2.AuthStyleInHeader
		}
		return c, nil
	}
	return oauthClient{}, &Error{Kind: Upstream, Msg: "the authorization server registered kōjō with a way to authenticate at its token endpoint that kōjō does not use"}
}

// clientDocument is kōjō's client ID metadata document.
type clientDocument struct {
	ClientID                string   `json:"client_id"`
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
}

// ClientDocument is kōjō's client ID metadata document, served at
// documentURL for authorization servers that read one: a public client
// named kōjō whose one redirect address is redirectURL. It is nil without
// server.public_url.
func (r *Resolver) ClientDocument() []byte {
	if r.d.PublicURL == "" {
		return nil
	}
	b, err := json.Marshal(clientDocument{
		ClientID:                r.documentURL(),
		ClientName:              clientName,
		RedirectURIs:            []string{r.redirectURL()},
		GrantTypes:              slices.Clone(clientGrants),
		ResponseTypes:           slices.Clone(clientResponseTypes),
		TokenEndpointAuthMethod: "none",
	})
	if err != nil {
		return nil
	}
	return b
}

// redirectURL is where an authorization server sends a person back to:
// server.public_url's /mcp/oauth/callback.
func (r *Resolver) redirectURL() string {
	return strings.TrimRight(r.d.PublicURL, "/") + "/mcp/oauth/callback"
}

// documentURL is the address of kōjō's client ID metadata document, and
// the client ID it stands for: server.public_url's /mcp/oauth/client.json.
func (r *Resolver) documentURL() string {
	return strings.TrimRight(r.d.PublicURL, "/") + "/mcp/oauth/client.json"
}
