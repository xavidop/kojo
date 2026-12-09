// Package sandbox defines the driver interface the core uses to run untrusted
// code (repo code, model-written code) away from its own credentials.
//
// The core never executes a repo command itself: it asks a Driver for a
// Sandbox and talks to it through Exec and Copy. A sandbox sees placeholder
// tokens only; real credentials are injected by the egress proxy on
// allowlisted hosts (see internal/proxy).
//
// Drivers stay thin, so a breaking change in an upstream (experimental) API
// stays inside one adapter. Every driver must pass test/conformance.
package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

// Isolation is how strongly a driver separates a sandbox from its host.
type Isolation string

const (
	// IsolationMicroVM is a dedicated kernel per sandbox (sbx, Kata).
	IsolationMicroVM Isolation = "microvm"
	// IsolationGVisor is a user-space kernel (runsc).
	IsolationGVisor Isolation = "gvisor"
	// IsolationContainer is a plain container sharing the host kernel. It is
	// for development only: kojo doctor refuses it outside dev mode.
	IsolationContainer Isolation = "container"
	// IsolationNone is the in-memory fake used by unit tests.
	IsolationNone Isolation = "none"
)

// Secure reports whether the isolation level is acceptable outside dev mode.
func (i Isolation) Secure() bool { return i == IsolationMicroVM || i == IsolationGVisor }

// ErrNotFound is returned by Get and Destroy for an unknown sandbox ID.
var ErrNotFound = errors.New("sandbox: not found")

// ErrUnavailable is returned by a driver whose backend is not usable on this
// host (no sbx binary, no hardware virtualization, no cluster access).
var ErrUnavailable = errors.New("sandbox: driver unavailable")

// ErrCredentialFixed is returned by ApplyPolicy on a driver that gives a
// sandbox its credentials only when it creates it (sbx), for a policy with
// a credential the sandbox was not created with, or with another header.
// No other sandbox of that driver would take it later either, so whoever
// asked must not try again.
var ErrCredentialFixed = errors.New("sandbox: the driver sets a sandbox's credentials only when it creates it")

// Driver creates and finds sandboxes on one backend.
type Driver interface {
	// Name is the driver's key in kojo.yaml: sbx, k8s, e2b, docker or fake.
	Name() string
	// Create starts a sandbox and waits until Exec works in it. A driver
	// that cannot give a sandbox its own Docker daemon refuses a spec with
	// NeedsDocker by returning ErrUnavailable (wrapped).
	Create(ctx context.Context, spec SandboxSpec) (Sandbox, error)
	// Get finds a sandbox created earlier, possibly by another process. It
	// returns ErrNotFound when the sandbox is gone.
	Get(ctx context.Context, id string) (Sandbox, error)
	// Destroy removes a sandbox and its workspace. Destroying an unknown ID
	// returns ErrNotFound.
	Destroy(ctx context.Context, id string) error
	// Health reports whether the backend is usable and how it isolates.
	Health(ctx context.Context) (Health, error)
}

// Health is what kojo doctor reports about a driver.
type Health struct {
	Isolation Isolation
	// Version of the backend (sbx CLI, Agent Sandbox controller, Docker).
	Version string
	// Docker reports whether sandboxes can run their own Docker daemon.
	Docker bool
	// EgressEnforced reports whether a sandbox has no route out except the
	// proxy. False means the allowlist is advisory (a dev setup), which kojo
	// doctor refuses outside dev mode.
	EgressEnforced bool
	// Detail is one human-readable line.
	Detail string
}

// Sandbox is one running sandbox.
type Sandbox interface {
	ID() string
	// Exec runs a command and waits for it. Output is streamed to the
	// request's Stdout and Stderr writers when set, and always captured (up
	// to MaxOutput bytes each) in the result. A non-zero exit code is a
	// result, not an error; an error means the command could not be run.
	Exec(ctx context.Context, cmd ExecRequest) (ExecResult, error)
	// CopyIn extracts a tar stream into the directory dst, creating it.
	CopyIn(ctx context.Context, dst string, r io.Reader) error
	// CopyOut returns a tar stream of the file or directory src. Entry names
	// are relative to src's parent, as `tar -C parent base` writes them.
	CopyOut(ctx context.Context, src string) (io.ReadCloser, error)
	// ApplyPolicy replaces the sandbox's egress allowlist and credentials. It
	// is called again before each subagent, which also refreshes short-lived
	// tokens.
	ApplyPolicy(ctx context.Context, p Policy) error
}

// SandboxSpec is what a skill's kit asks for.
type SandboxSpec struct {
	// SessionID labels the sandbox so leaked ones can be traced and reaped.
	SessionID string
	// Skill is the skill whose kit produced this spec (the SandboxTemplate
	// name on Kubernetes).
	Skill       string
	Image       string
	Resources   Resources
	Workspace   WorkspaceSpec
	Policy      Policy
	NeedsDocker bool
	// TTL is how long the sandbox may live. Drivers reap it afterwards.
	TTL time.Duration
	// Env is extra environment for every Exec.
	Env map[string]string
}

// Resources are requests, in Kubernetes quantity syntax ("4", "8Gi").
type Resources struct {
	// CPU in cores ("4", "0.5") or millicores ("500m").
	CPU string `json:"cpu,omitempty" yaml:"cpu,omitempty"`
	// Memory in bytes with a binary or decimal suffix ("8Gi", "512Mi").
	Memory string `json:"memory,omitempty" yaml:"memory,omitempty"`
	// Disk is the size of the workspace ("40Gi").
	Disk string `json:"disk,omitempty" yaml:"disk,omitempty"`
}

// WorkspaceSpec describes the persistent workspace.
type WorkspaceSpec struct {
	// Path is where the workspace is mounted. Default /workspace.
	Path string
	// Size of the persistent volume. Default: Resources.Disk.
	Size string
}

// WorkspacePath is the default mount point of the workspace.
const WorkspacePath = "/workspace"

// Policy is the egress allowlist and the credentials a sandbox may use.
type Policy struct {
	// EgressAllow lists hostnames. "*.example.com" matches subdomains. An
	// entry without a port allows ports 443 and 80; "host:8443" allows
	// that port only (see EgressHost).
	// Everything else is denied.
	EgressAllow []string `json:"egress_allow,omitempty" yaml:"egress_allow,omitempty"`
	// Credentials are injected by the proxy, never mounted.
	Credentials []CredentialRef `json:"credentials,omitempty" yaml:"credentials,omitempty"`
}

// CredentialRef names a credential the deployment holds. The dashboard and
// the kit files only ever carry these names, never a secret.
type CredentialRef struct {
	Name  string   `json:"name" yaml:"name"`
	Hosts []string `json:"hosts,omitempty" yaml:"hosts,omitempty"`
	// Scope documents what the credential is for ("contents:read"). It is
	// not enforced from here: a forge's clone credential is read-only by
	// construction (see HostCredential.ReadOnly), whatever a kit writes.
	Scope string `json:"scope,omitempty" yaml:"scope,omitempty"`
	// Header and Format, when Header is set, say how the value is sent on
	// this reference's hosts instead of the named credential's own header
	// and format. The core sets them for a coding-agent CLI's key, since
	// the CLI decides which header it sends. They live in memory only: a
	// kit's file cannot set them, and they are not encoded.
	Header string `json:"-" yaml:"-"`
	Format string `json:"-" yaml:"-"`
	// GitFetch makes a named credential read-only on hosts that serve git
	// (HostCredential.ReadOnly and GitFetch): it is set on git's fetch and
	// nothing else. The core sets it for a coding-agent CLI's plugin, which
	// is fetched and never pushed. In memory only, like Header.
	GitFetch bool `json:"-" yaml:"-"`
	// Use says who names the credential: a kit (the zero value, and so
	// every reference a kit's file holds), an engine, a plugin, a command
	// server's env or a url server. A named credential's type decides
	// which of them may use it (internal/mcplogin). The core sets it; in
	// memory only, like Header.
	Use CredentialUse `json:"-" yaml:"-"`
}

// CredentialUse is who names a credential in a CredentialRef.
type CredentialUse int

// The uses of a credential.
const (
	// UseKit is a kit's credentials list.
	UseKit CredentialUse = iota
	// UseEngine is a coding-agent engine's key.
	UseEngine
	// UsePlugin is a coding-agent CLI plugin's fetch.
	UsePlugin
	// UseCommandEnv is a variable of a command MCP server's env.
	UseCommandEnv
	// UseURLServer is a url MCP server's credential.
	UseURLServer
)

// String names the use as a refusal says it: "a kit", "an engine", "a
// plugin", "a command server's env" or "a url server".
func (u CredentialUse) String() string {
	switch u {
	case UseKit:
		return "a kit"
	case UseEngine:
		return "an engine"
	case UsePlugin:
		return "a plugin"
	case UseCommandEnv:
		return "a command server's env"
	case UseURLServer:
		return "a url server"
	}
	return fmt.Sprintf("CredentialUse(%d)", int(u))
}

// HostCredential is a resolved credential for one host: the header the proxy
// sets on requests to it.
type HostCredential struct {
	Name   string `json:"name"`
	Host   string `json:"host"`
	Header string `json:"header"` // usually Authorization
	Value  string `json:"value"`  // full header value, e.g. "Bearer ghs_..."
	// Placeholder is what the sandbox sees instead of the secret.
	Placeholder string    `json:"placeholder"`
	Expires     time.Time `json:"expires,omitempty"`
	// ReadOnly limits where the proxy sets the credential. On a GitFetch
	// host that is git's fetch and nothing else: GET
	// .../info/refs?service=git-upload-pack and POST .../git-upload-pack,
	// outside the forges' API routes. API reads there get nothing, since a
	// token that reads a repository's settings reads its secrets too
	// (GitLab's CI/CD variables and runners token for a Maintainer). On a
	// host that serves only an API it is GET, HEAD and OPTIONS. On both,
	// the routes that hand out a token that can write never get it: the
	// registry token endpoints .../jwt/auth and .../v2/token, Conan's
	// .../conan/<version>/users/authenticate, and Actions'
	// .../runners/registration-token. Every forge's clone credential sets
	// it, so a token that could write (GitLab's and Forgejo's are the
	// configured token) can only fetch from a sandbox. Docker Sandboxes' own
	// proxy sets a credential on every request to its host, so the sbx
	// driver adds deny rules for everything else on those hosts instead
	// (internal/sandbox/sbx readOnlyRules).
	ReadOnly bool `json:"read_only,omitempty"`
	// GitFetch says the host serves git over HTTP (github.com, a GitLab or
	// Forgejo instance, bitbucket.org), so a read-only credential is set on
	// git's fetch there and on nothing else. A host that serves only an API
	// (api.github.com, api.bitbucket.org) leaves it false: a POST there is
	// always a write.
	GitFetch bool `json:"git_fetch,omitempty"`
}

// CredentialSource resolves credential references into header values. The
// core implements it (it holds the forge tokens); drivers call it from
// Create and ApplyPolicy and hand the result to the proxy.
type CredentialSource interface {
	Resolve(ctx context.Context, sessionID string, ref CredentialRef) ([]HostCredential, error)
}

// CredentialSourceFunc adapts a function to a CredentialSource.
type CredentialSourceFunc func(ctx context.Context, sessionID string, ref CredentialRef) ([]HostCredential, error)

// Resolve calls f.
func (f CredentialSourceFunc) Resolve(ctx context.Context, sessionID string, ref CredentialRef) ([]HostCredential, error) {
	return f(ctx, sessionID, ref)
}

// Placeholder is the token a sandbox sees for the named credential.
func Placeholder(name string) string { return "kojo-placeholder-" + name }

// ExecRequest is one command.
type ExecRequest struct {
	// Command is the argv. When empty, Script runs under `sh -lc`.
	Command []string
	Script  string
	// Dir is the working directory. Default: the workspace path.
	Dir   string
	Env   map[string]string
	Stdin io.Reader
	// Stdout and Stderr receive output as it is produced.
	Stdout io.Writer
	Stderr io.Writer
	// Timeout bounds the command. Zero means DefaultExecTimeout. A command
	// that times out is killed, its child processes included, and reported
	// with ExitCode 124 and TimedOut.
	Timeout time.Duration
	// MaxOutput caps the captured Stdout and Stderr, each. Zero means
	// DefaultMaxOutput. Output beyond it is dropped from the middle; the
	// cap is hard, the marker that replaces the dropped part included.
	MaxOutput int
}

// Defaults for ExecRequest.
const (
	DefaultExecTimeout = 10 * time.Minute
	DefaultMaxOutput   = 64 << 10
)

// ExecResult is what a command produced.
type ExecResult struct {
	ExitCode int
	Stdout   string
	Stderr   string
	TimedOut bool
	Duration time.Duration
}

// Argv returns the command to run: Command, or Script under sh.
func (r ExecRequest) Argv() []string {
	if len(r.Command) > 0 {
		return r.Command
	}
	return []string{"sh", "-lc", r.Script}
}
