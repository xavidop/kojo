// Package mcplogin resolves kojo.yaml's named credentials for whoever names
// one: a kit, a coding-agent engine, a CLI plugin, a command MCP server's
// env or a url MCP server (sandbox.CredentialUse). A credential's type
// decides which of them may use it, and its hosts where what it yields may
// be sent. The core's credential source and doctor's checks both ask it,
// so they refuse the same things.
package mcplogin

import (
	"context"
	"crypto/tls"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/xavidop/kojo/internal/cloudid"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcpclient"
	"github.com/xavidop/kojo/internal/netguard"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/secrets"
	"github.com/xavidop/kojo/internal/store"
)

// Deps is what a Resolver works with. Store, Keys, Log, OnRefresh and Now
// may be nil, and Cloud may be its zero value.
type Deps struct {
	// Credentials are kojo.yaml's credentials, by name.
	Credentials map[string]config.NamedCredential
	// Store keeps what a login to an MCP server holds.
	Store store.Store
	// Keys seal what the store keeps of a login; nil without secrets.key.
	Keys *secrets.Keyring
	// PublicURL is server.public_url.
	PublicURL string
	// PrivateHosts are mcp.private_hosts: hosts an MCP server's address
	// may resolve to a private address for.
	PrivateHosts []string
	// Dev is kojo.yaml's dev.
	Dev bool
	// TLSConfig is for tests, as mcpclient.Options.TLSConfig is.
	TLSConfig *tls.Config
	// Dial is for tests: it is nil in production. It opens the sockets of a
	// sign-in's requests, as mcpclient.Options.Dial, which it becomes,
	// does: checkEndpoint and the address guard's checks of every address
	// the name resolves to run before it. A set Dial replaces the guard's
	// own net.Dialer: its re-check of the address on the socket (Control),
	// its 10 s timeout and its 30 s keep-alive.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// Log is where failures are logged; nil discards them.
	Log *slog.Logger
	// OnRefresh is told the outcome of each refresh of a server's login.
	OnRefresh func(server, outcome string)
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// Cloud gives the cloud identities an aws, google or azure credential
	// stands for. Its zero value is cloudid.Default(), the process's own; a
	// Sources with some of its fields set has no identity for the others.
	Cloud cloudid.Sources
}

// Resolver resolves named credentials. Goroutines may share one.
type Resolver struct {
	d Deps
	// timeout bounds each request of an OAuth flow; zero is 15 seconds
	// (flowTimeout). The package's tests shorten it.
	timeout time.Duration

	mu sync.Mutex
	// certs is one client certificate per credential name, so a rotated
	// file is read again by every server that names it.
	certs map[string]*mcpclient.CertFiles
	// clouds is one identity per cloud credential name, its token or its
	// AWS credentials kept between dials until they are due.
	clouds map[string]*cloudEntry
	// tokens keeps the tokens of the servers that sign in with client
	// credentials, in this process's memory only (clientCredentials).
	tokens tokenCache

	// begins is one lock per scope and server, which Begin holds.
	begins store.IDLocks
	// beginWait, when set, is called when a Begin is about to wait for
	// another of the same server. Only tests set it.
	beginWait func()
}

// New returns the resolver of d.
func New(d Deps) *Resolver {
	if d.Log == nil {
		d.Log = slog.New(slog.DiscardHandler)
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if c := d.Cloud; c.AWS == nil && c.Google == nil && c.GoogleID == nil && c.Azure == nil {
		d.Cloud = cloudid.Default()
	}
	return &Resolver{d: d, certs: map[string]*mcpclient.CertFiles{}, clouds: map[string]*cloudEntry{}}
}

// BootDeps is the Deps of boot: its credentials, the keyring of
// secrets.key, server.public_url, mcp.private_hosts and dev. A nil boot
// has none of them. A secrets.key that does not make a keyring is an
// error; the loader refuses one already.
func BootDeps(boot *config.Boot, st store.Store, log *slog.Logger) (Deps, error) {
	d := Deps{Store: st, Log: log}
	if boot == nil {
		return d, nil
	}
	keys, err := secrets.New(boot.Secrets.Key, boot.Secrets.PreviousKeys)
	if err != nil {
		// secrets' errors give a key's length, never the key.
		return Deps{}, &Error{Kind: Refused, Msg: err.Error(), cause: err}
	}
	d.Credentials, d.Keys = boot.Credentials, keys
	d.PublicURL, d.PrivateHosts, d.Dev = boot.Server.PublicURL, boot.MCP.PrivateHosts, boot.Dev
	return d, nil
}

// FromBoot is New of BootDeps.
func FromBoot(boot *config.Boot, st store.Store, log *slog.Logger) (*Resolver, error) {
	d, err := BootDeps(boot, st, log)
	if err != nil {
		return nil, err
	}
	return New(d), nil
}

// lookup is the credential called name. A credential sent as a header
// holds its value in kojo.yaml, and one without a value is not held: the
// loader refuses it, so only a configuration built in code has one.
func (r *Resolver) lookup(name string) (config.NamedCredential, bool) {
	if name == "" {
		return config.NamedCredential{}, false
	}
	nc, ok := r.d.Credentials[name]
	return nc, ok && (nc.Value != "" || !nc.AsHeader())
}

// Has reports whether kojo.yaml holds a credential called name.
func (r *Resolver) Has(name string) bool {
	_, ok := r.lookup(name)
	return ok
}

// Credential is the credential called name, for use, on each of hosts
// (egress entries, as sandbox.EgressHost gives them). It is refused
// (Refused) when its type is not for use, or when a host is outside the
// hosts kojo.yaml lists for it (config.NamedCredential.AllowsHost); a name
// kojo.yaml does not hold is NotFound. With no hosts only the name and the
// type are checked.
//
// A header credential is for every use, and a basic one for every use but
// an engine's (an engine's CLI sends one value in its own header). The
// types kojo-proxy cannot set as a header (query, aws, google, azure) are
// for a url server alone, which kōjō dials itself; a client_cert and an
// oauth_client are named elsewhere in a url server's entry, never as its
// credential.
func (r *Resolver) Credential(use sandbox.CredentialUse, name string, hosts ...string) (config.NamedCredential, error) {
	nc, ok := r.lookup(name)
	if !ok {
		return config.NamedCredential{}, notFound("credential %q is not known to this deployment", name)
	}
	if err := allowed(use, name, nc); err != nil {
		return config.NamedCredential{}, err
	}
	for _, h := range hosts {
		if !netguard.ASCIIHost(h) {
			return config.NamedCredential{}, refused("the credential %s is not sent to %s: its host holds a byte outside ASCII or a percent-escape; %s",
				name, netguard.Printable(h), netguard.XNForm)
		}
		if !nc.AllowsHost(h) {
			return config.NamedCredential{}, refused("%s", nc.HostsError(name, netguard.Printable(h)).Error())
		}
	}
	return nc, nil
}

// allowed refuses a use the credential's type is not for.
func allowed(use sandbox.CredentialUse, name string, nc config.NamedCredential) error {
	switch kind := nc.Kind(); kind {
	case config.CredentialHeader:
		return nil
	case config.CredentialBasic:
		if use == sandbox.UseEngine {
			return refused("credential %s is of type basic: an engine's key is one value, use a header credential", name)
		}
		return nil
	case config.CredentialQuery, config.CredentialAWS, config.CredentialGoogle, config.CredentialAzure:
		if use == sandbox.UseURLServer {
			return nil
		}
	case config.CredentialClientCert:
		if use == sandbox.UseURLServer {
			return refused("credential %s is of type client_cert: name it as the server's client_cert", name)
		}
	case config.CredentialOAuthClient:
		if use == sandbox.UseURLServer {
			return refused("credential %s is of type oauth_client: name it in the server's oauth block as client", name)
		}
	default:
		// The loader refuses a type it does not know.
		return refused("credential %s is of type %q, which is not a credential type", name, kind)
	}
	return refused("credential %s is of type %s, which only a url MCP server can use, not %s", name, nc.Kind(), use)
}

// HostCredentials resolves a reference to a named credential into the
// header kojo-proxy sets on each of its hosts. The reference needs hosts:
// a credential with no host to set it on would be of no use, and naming
// none is more likely a mistake than a wish. Credential checks the name,
// the type for the reference's use and every host. A reference with a
// header of its own (an engine's key) is sent in that header and format
// instead of the credential's; one marked GitFetch (a CLI plugin's) is set
// on git's fetch only. A type that is not sent as a header gives none.
func (r *Resolver) HostCredentials(ref sandbox.CredentialRef) ([]sandbox.HostCredential, error) {
	nc, err := r.Credential(ref.Use, ref.Name, ref.Hosts...)
	switch {
	case err != nil:
		return nil, err
	case len(ref.Hosts) == 0:
		return nil, refused("credential %s: the reference names no hosts to set it on", ref.Name)
	case !nc.AsHeader():
		// A url server's reference may name one (Credential gives it); it
		// reaches a request some other way than kojo-proxy's header.
		return nil, refused("credential %s is of type %s, which is not sent as a header", ref.Name, nc.Kind())
	}
	if ref.Header != "" {
		// The reference says how the value is sent: an engine's key goes in
		// the header its CLI sends, whatever the credential's own header
		// says, which kits and MCP servers use.
		nc.Header, nc.Format = ref.Header, ref.Format
	}
	out := make([]sandbox.HostCredential, 0, len(ref.Hosts))
	for _, h := range ref.Hosts {
		out = append(out, sandbox.HostCredential{
			Name: ref.Name, Host: h, Header: nc.HeaderName(), Value: nc.HeaderValue(),
			Placeholder: sandbox.Placeholder(ref.Name),
			// A plugin's credential (internal/core agentplugins.go) only
			// fetches.
			ReadOnly: ref.GitFetch, GitFetch: ref.GitFetch,
		})
	}
	return out, nil
}
