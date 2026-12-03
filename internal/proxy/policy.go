// Package proxy is kojo-proxy: the egress proxy every sandbox must go through.
//
// It denies every destination that is not on the sandbox's allowlist and sets
// real credentials on requests to allowlisted hosts, so a sandbox only ever
// holds placeholders. It runs inside the kojo process (single VM installs) or
// as its own deployment of one or several replicas (`kojo proxy`,
// Kubernetes), driven through the Controller interface either way.
package proxy

import (
	"context"

	"github.com/xavidop/kojo/internal/sandbox"
)

// Policy is what one sandbox may reach and which credentials are injected.
type Policy struct {
	// SandboxID is the proxy username the sandbox authenticates with.
	SandboxID string `json:"sandbox_id"`
	// Token is the proxy password of this sandbox. It is not a credential
	// for anything else: it only selects this policy.
	Token string `json:"token"`
	// EgressAllow lists hostnames; "*.example.com" matches subdomains.
	EgressAllow []string `json:"egress_allow"`
	// Credentials are set on requests to their host.
	Credentials []sandbox.HostCredential `json:"credentials,omitempty"`
	// Refresh resolves Credentials again. A Client calls it before it sends
	// the policy again after the proxy restarted, so that short-lived values
	// are fresh; it gets a context that carries the values of the one Set
	// was called with. It returns sandbox.ErrNotFound when the sandbox is
	// gone, and the Client then forgets the policy. Nil means the Client
	// sends the credentials it has, without the ones that have expired. It
	// never leaves the process.
	Refresh func(ctx context.Context) ([]sandbox.HostCredential, error) `json:"-"`
}

// Endpoint is how a sandbox reaches the proxy.
type Endpoint struct {
	// URL is the proxy address as the sandbox sees it, without userinfo:
	// http://host:port.
	URL string `json:"url"`
	// CACertPEM is the CA the sandbox must trust: the proxy terminates TLS
	// for hosts it injects credentials on.
	CACertPEM []byte `json:"ca_cert_pem"`
}

// Controller manages sandbox policies on a proxy. *Server implements it in
// process; *Client implements it against a remote kojo-proxy's admin API.
type Controller interface {
	// Set creates or replaces the policy of p.SandboxID.
	Set(ctx context.Context, p Policy) error
	// Delete forgets a sandbox. Deleting an unknown one is not an error.
	Delete(ctx context.Context, sandboxID string) error
	// Endpoint returns the address and CA sandboxes use.
	Endpoint(ctx context.Context) (Endpoint, error)
}
