// Package docker is the sandbox driver that runs each sandbox as a plain
// Docker container. It is for development only.
//
// A container shares the host's kernel, so this driver reports
// sandbox.IsolationContainer, which kojo doctor refuses outside dev mode:
// use sbx or k8s to run code you do not trust. What the driver does provide
// is the rest of the security model, so that a development setup behaves
// like a real one:
//
//   - Credentials never enter the container. The driver resolves a policy's
//     credential references on the host and hands the values to kojo-proxy;
//     the container only gets placeholders (KOJO_CRED_<NAME>), the proxy
//     address, and the proxy's CA certificate.
//   - Egress goes through kojo-proxy. Sandboxes join a Docker network
//     created with --internal, which has no route to the outside and no
//     external DNS, and with inhibit_ipv4, which gives the host no address
//     on it. The only thing reachable on it is the proxy: directly, when
//     the proxy is attached to that network (docker compose), or through a
//     small relay container that forwards one port to the proxy on the host
//     (`kojo serve` on a laptop). Health reports EgressEnforced truthfully:
//     it is false when the configured network is not internal, or when the
//     host has an address on it (a plain `docker network create
//     --internal`), where a sandbox reaches the host's own services.
//   - Containers run with no-new-privileges, without NET_RAW (no ARP
//     spoofing of the proxy on the shared network), with a PID limit, and
//     with the CPU and memory limits of the spec, lowered to
//     Options.MaxResources and to what the Docker daemon has (docker info,
//     read once): Docker refuses more CPUs than the daemon has.
//
// Known limits, all acceptable for development and none for production:
// sandboxes on the same network can open connections to each other; the
// Disk resource is not enforced; a sandbox that needs its own Docker daemon
// is refused, because that takes a privileged container; and the driver
// runs a few fixed shell snippets as root inside the container (installing
// the CA bundle, killing a timed-out command), which trusts the image's sh
// and coreutils.
//
// The driver shells out to the docker CLI. All state lives in Docker
// (container, volume, labels), so another process finds a sandbox again
// with Get; only the credential placeholders are kept in memory and return
// with the next ApplyPolicy.
//
// An image must provide sh, sleep, true, id, chown, tar, tr, grep, sed, cut
// and kill: BusyBox or coreutils. Commands run as the image's user, and the
// workspace volume is handed to that user when the sandbox is created.
package docker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/xavidop/kojo/internal/proxy"
	"github.com/xavidop/kojo/internal/sandbox"
)

// Name is the driver's key in kojo.yaml.
const Name = "docker"

// Defaults for Options.
const (
	// DefaultNetwork is the internal network the driver creates when
	// Options.Network is empty.
	DefaultNetwork = "kojo-sandbox"
	// DefaultRelayImage runs the relay between an internal network and a
	// proxy on the host. It must provide sh and socat.
	DefaultRelayImage = "alpine/socat:1.8.1.3"
	// DefaultReadyTimeout bounds the wait for a new container to accept an
	// Exec, image pull included.
	DefaultReadyTimeout = 5 * time.Minute
)

// Labels the driver sets on containers and volumes.
const (
	LabelSandbox   = "kojo.sandbox"   // the sandbox ID
	LabelSession   = "kojo.session"   // SandboxSpec.SessionID
	LabelSkill     = "kojo.skill"     // SandboxSpec.Skill
	LabelExpires   = "kojo.expires"   // RFC 3339, absent without a TTL
	LabelWorkspace = "kojo.workspace" // where the workspace volume is mounted
	LabelNetwork   = "kojo.network"   // the sandbox network, which scopes Reap
	labelToken     = "kojo.proxy-token"
	labelManaged   = "kojo.managed"
	labelRelay     = "kojo.relay"
	labelRelayTo   = "kojo.relay.target"
)

// Options configure the driver.
type Options struct {
	// Binary is the docker CLI. Default "docker" on PATH.
	Binary string
	// Network is the Docker network sandboxes join. When empty the driver
	// creates DefaultNetwork as an internal network. A network named here
	// must exist; when it is not internal, egress is not enforced and Health
	// says so.
	Network string
	// Proxy is the kojo-proxy sandboxes go through. Required.
	Proxy proxy.Controller
	// Credentials resolves a policy's credential references. It may be nil
	// when no policy names a credential.
	Credentials sandbox.CredentialSource
	// Logger receives the driver's log lines. Default: discard.
	Logger *slog.Logger
	// RelayImage is the image of the relay container. Default
	// DefaultRelayImage.
	RelayImage string
	// ReadyTimeout bounds Create's wait for the container, image pull
	// included. Default DefaultReadyTimeout.
	ReadyTimeout time.Duration
	// MaxResources is the most CPU and memory a sandbox gets
	// (sandbox.max_resources). A spec that asks for more gets this much.
	// Independently of it, a request is lowered to the CPUs and memory the
	// Docker daemon has. Disk is not enforced by this driver.
	MaxResources sandbox.Resources
}

// Driver runs sandboxes as Docker containers. It is safe for concurrent use.
type Driver struct {
	opts Options
	cli  cli
	log  *slog.Logger

	// topoMu serializes network and relay setup, which runs docker commands
	// and may take seconds. It is never held while mu is wanted by an Exec.
	topoMu sync.Mutex

	mu     sync.Mutex
	topo   *topology
	states map[string]*state

	// capMu guards capacity, what the daemon has, read on first use.
	capMu    sync.Mutex
	capacity *capacity
}

var _ sandbox.Driver = (*Driver)(nil)

// state is what the driver remembers about a sandbox between calls. It is a
// cache: losing it (a restart) costs one ApplyPolicy.
type state struct {
	// credEnv holds KOJO_CRED_<NAME> → placeholder of the applied policy.
	credEnv map[string]string
	// caSum identifies the CA bundle installed in the container.
	caSum string
}

// New returns a driver. It does not talk to Docker: Health does.
func New(opts Options) (*Driver, error) {
	if opts.Proxy == nil {
		return nil, errors.New("docker: Options.Proxy is required: sandboxes have no other way out")
	}
	if opts.Binary == "" {
		opts.Binary = "docker"
	}
	if opts.RelayImage == "" {
		opts.RelayImage = DefaultRelayImage
	}
	if opts.ReadyTimeout <= 0 {
		opts.ReadyTimeout = DefaultReadyTimeout
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Network != "" && !namePattern.MatchString(opts.Network) {
		return nil, fmt.Errorf("docker: invalid network name %q", opts.Network)
	}
	if err := opts.MaxResources.Validate(); err != nil {
		return nil, fmt.Errorf("docker: max resources: %w", err)
	}
	// The cap becomes a request when a kit asks for more, so it must be one
	// this driver can pass to docker run (Docker's minimum memory is 6Mi).
	if m := opts.MaxResources; m.CPU != "" {
		if _, err := parseCPU(m.CPU); err != nil {
			return nil, fmt.Errorf("docker: max resources: %w", err)
		}
	}
	if m := opts.MaxResources; m.Memory != "" {
		if _, err := parseBytes(m.Memory); err != nil {
			return nil, fmt.Errorf("docker: max resources: %w", err)
		}
	}
	return &Driver{
		opts:   opts,
		cli:    cli{bin: opts.Binary},
		log:    opts.Logger,
		states: map[string]*state{},
	}, nil
}

// Name returns "docker".
func (d *Driver) Name() string { return Name }

// namePattern is what Docker accepts as a container or network name.
var namePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

// idPattern is the shape of the IDs this driver hands out. Everything else
// is unknown to it, which also keeps a caller-supplied ID from being read as
// a docker flag or another container's name.
var idPattern = regexp.MustCompile(`^kojo-[0-9a-f]{16}$`)

func newID() (id, token string, err error) {
	raw := make([]byte, 8+24)
	if _, err := rand.Read(raw); err != nil {
		return "", "", fmt.Errorf("docker: generate sandbox ID: %w", err)
	}
	return "kojo-" + hex.EncodeToString(raw[:8]), hex.EncodeToString(raw[8:]), nil
}

func volumeName(id string) string { return id + "-workspace" }

// Health reports the Docker version and whether egress is enforced. It sets
// up the sandbox network (and the relay, when one is needed) to find out, as
// the first Create would.
func (d *Driver) Health(ctx context.Context) (sandbox.Health, error) {
	h := sandbox.Health{Isolation: sandbox.IsolationContainer}
	version, err := d.cli.run(ctx, "version", "--format", "{{.Server.Version}}")
	if err != nil {
		h.Detail = "docker is not usable: " + err.Error()
		return h, fmt.Errorf("docker: %w: %w", sandbox.ErrUnavailable, err)
	}
	h.Version = version
	topo, err := d.topology(ctx, "", true)
	if err != nil {
		h.Detail = "plain containers (development only); egress is not set up: " + err.Error()
		return h, nil
	}
	h.EgressEnforced = topo.enforced
	h.Detail = "plain containers (development only); " + topo.detail
	return h, nil
}

// Create starts a container with a named volume as its workspace and waits
// until Exec works in it. The spec's policy is applied before it returns.
func (d *Driver) Create(ctx context.Context, spec sandbox.SandboxSpec) (sandbox.Sandbox, error) {
	if spec.NeedsDocker {
		return nil, fmt.Errorf("docker: a sandbox with its own Docker daemon needs a privileged container, which this driver never starts; use the sbx or k8s driver: %w", sandbox.ErrUnavailable)
	}
	if spec.Image == "" {
		return nil, errors.New("docker: the sandbox spec has no image")
	}
	workspace := spec.Workspace.Path
	if workspace == "" {
		workspace = sandbox.WorkspacePath
	}
	if !path.IsAbs(workspace) || path.Clean(workspace) == "/" {
		return nil, fmt.Errorf("docker: invalid workspace path %q", workspace)
	}
	workspace = path.Clean(workspace)
	resources, lowered, err := spec.Resources.Capped(d.opts.MaxResources)
	if err != nil {
		return nil, fmt.Errorf("docker: %w", err)
	}
	for i := range lowered {
		lowered[i] += " (sandbox.max_resources)"
	}
	req, err := parseRequest(resources)
	if err != nil {
		return nil, err
	}
	for k := range spec.Env {
		if !envNamePattern.MatchString(k) {
			return nil, fmt.Errorf("docker: invalid environment variable name %q", k)
		}
	}
	topo, err := d.topology(ctx, "", true)
	if err != nil {
		return nil, err
	}
	if !req.empty() {
		c, err := d.daemonCapacity(ctx)
		if err != nil {
			return nil, err
		}
		var fitted []string
		req, fitted = req.fit(c)
		lowered = append(lowered, fitted...)
	}
	if len(lowered) > 0 {
		d.log.Info("docker sandbox resources lowered", "session", spec.SessionID, "skill", spec.Skill, "lowered", lowered)
	}
	limits := req.flags()
	id, token, err := newID()
	if err != nil {
		return nil, err
	}

	labels := map[string]string{
		LabelSandbox:   id,
		LabelSession:   spec.SessionID,
		LabelSkill:     spec.Skill,
		LabelWorkspace: workspace,
		LabelNetwork:   topo.network,
	}
	if spec.TTL > 0 {
		labels[LabelExpires] = time.Now().Add(spec.TTL).UTC().Format(time.RFC3339)
	}
	volArgs := []string{"volume", "create"}
	for _, k := range sortedKeys(labels) {
		volArgs = append(volArgs, "--label", k+"="+labels[k])
	}
	if _, err := d.cli.run(ctx, append(volArgs, volumeName(id))...); err != nil {
		return nil, fmt.Errorf("docker: create workspace volume: %w", err)
	}
	// From here on a failure must not leave a container or a volume behind.
	created := false
	defer func() {
		if !created {
			_ = d.remove(context.WithoutCancel(ctx), id)
		}
	}()

	labels[labelToken] = token
	args := []string{
		"run", "--detach", "--init",
		"--name", id,
		"--network", topo.network,
		"--mount", "type=volume,source=" + volumeName(id) + ",target=" + workspace,
		"--workdir", workspace,
		"--security-opt", "no-new-privileges",
		"--cap-drop", "NET_RAW",
		"--pids-limit", "4096",
		"--entrypoint", "sleep",
	}
	if topo.addHost {
		args = append(args, "--add-host", hostGatewayName+":host-gateway")
	}
	args = append(args, limits...)
	for _, k := range sortedKeys(labels) {
		args = append(args, "--label", k+"="+labels[k])
	}
	for _, k := range sortedKeys(spec.Env) {
		args = append(args, "--env", k+"="+spec.Env[k])
	}
	// The container's main process only keeps it alive: work happens in Exec.
	args = append(args, spec.Image, "2147483647")

	runCtx, cancel := context.WithTimeout(ctx, d.opts.ReadyTimeout)
	defer cancel()
	if _, err := d.cli.run(runCtx, args...); err != nil {
		return nil, fmt.Errorf("docker: start sandbox container: %w", err)
	}
	if err := d.waitReady(runCtx, id); err != nil {
		return nil, err
	}
	if err := d.ownWorkspace(runCtx, id, workspace); err != nil {
		return nil, err
	}
	c := &container{d: d, id: id, token: token, session: spec.SessionID, workspace: workspace}
	if err := c.ApplyPolicy(ctx, spec.Policy); err != nil {
		return nil, fmt.Errorf("docker: apply the sandbox policy: %w", err)
	}
	created = true
	d.log.Info("docker sandbox created", "sandbox", id, "session", spec.SessionID, "skill", spec.Skill, "image", spec.Image, "network", topo.network)
	return c, nil
}

// waitReady polls until a command runs in the container.
func (d *Driver) waitReady(ctx context.Context, id string) error {
	var last error
	for {
		if _, last = d.cli.run(ctx, "exec", id, "true"); last == nil {
			return nil
		}
		if ctx.Err() != nil {
			return fmt.Errorf("docker: sandbox %s did not become ready: %w", id, last)
		}
		info, err := d.inspect(ctx, id)
		if err == nil && !info.running && info.exited {
			return fmt.Errorf("docker: sandbox %s exited before it was ready (the image needs sleep and true): %w", id, last)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("docker: sandbox %s did not become ready: %w", id, ctx.Err())
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// ownWorkspace gives a new workspace volume to the image's user. Docker
// creates the volume owned by root unless the image already has a directory
// at the mount point, and an image that runs as someone else could then not
// write to its own workspace.
func (d *Driver) ownWorkspace(ctx context.Context, id, workspace string) error {
	owner, err := d.cli.run(ctx, "exec", id, "sh", "-c", `echo "$(id -u):$(id -g)"`)
	if err != nil {
		return fmt.Errorf("docker: sandbox %s: the image needs sh and id: %w", id, err)
	}
	if owner == "0:0" || !ownerPattern.MatchString(owner) {
		return nil
	}
	if _, err := d.cli.run(ctx, "exec", "--user", "0", id, "chown", owner, workspace); err != nil {
		return fmt.Errorf("docker: give the workspace of sandbox %s to its user: %w", id, err)
	}
	return nil
}

var ownerPattern = regexp.MustCompile(`^[0-9]+:[0-9]+$`)

// containerInfo is what the driver reads back from Docker.
type containerInfo struct {
	labels  map[string]string
	running bool
	exited  bool
}

// inspect returns a sandbox container, or sandbox.ErrNotFound when there is
// none with that ID that this driver created.
func (d *Driver) inspect(ctx context.Context, id string) (containerInfo, error) {
	if !idPattern.MatchString(id) {
		return containerInfo{}, sandbox.ErrNotFound
	}
	out, err := d.cli.run(ctx, "container", "inspect", "--format", "{{json .Config.Labels}}\t{{.State.Running}}\t{{.State.Status}}", id)
	if isNotFound(err) {
		return containerInfo{}, sandbox.ErrNotFound
	}
	if err != nil {
		return containerInfo{}, fmt.Errorf("docker: inspect sandbox %s: %w", id, err)
	}
	fields := strings.Split(out, "\t")
	if len(fields) != 3 {
		return containerInfo{}, fmt.Errorf("docker: unexpected inspect output for sandbox %s", id)
	}
	info := containerInfo{running: fields[1] == "true", exited: fields[2] == "exited" || fields[2] == "dead"}
	if err := json.Unmarshal([]byte(fields[0]), &info.labels); err != nil {
		return containerInfo{}, fmt.Errorf("docker: unexpected labels on sandbox %s: %w", id, err)
	}
	if info.labels[LabelSandbox] != id {
		// A container with that name that is not ours.
		return containerInfo{}, sandbox.ErrNotFound
	}
	return info, nil
}

// Get finds a sandbox by ID, whichever process created it. A container that
// is stopped (the Docker daemon restarted) is started again: its workspace
// volume is still there.
func (d *Driver) Get(ctx context.Context, id string) (sandbox.Sandbox, error) {
	info, err := d.inspect(ctx, id)
	if err != nil {
		return nil, err
	}
	if !info.running {
		if _, err := d.cli.run(ctx, "start", id); err != nil {
			return nil, fmt.Errorf("docker: restart sandbox %s: %w", id, err)
		}
		readyCtx, cancel := context.WithTimeout(ctx, d.opts.ReadyTimeout)
		defer cancel()
		if err := d.waitReady(readyCtx, id); err != nil {
			return nil, err
		}
	}
	workspace := info.labels[LabelWorkspace]
	if workspace == "" {
		workspace = sandbox.WorkspacePath
	}
	return &container{d: d, id: id, token: info.labels[labelToken], session: info.labels[LabelSession], workspace: workspace}, nil
}

// Destroy removes the container, its workspace volume and its proxy policy.
func (d *Driver) Destroy(ctx context.Context, id string) error {
	if !idPattern.MatchString(id) {
		return sandbox.ErrNotFound
	}
	_, err := d.inspect(ctx, id)
	if errors.Is(err, sandbox.ErrNotFound) {
		// The container may be gone while its volume is not.
		out, verr := d.cli.run(ctx, "volume", "inspect", "--format", "{{index .Labels \""+LabelSandbox+"\"}}", volumeName(id))
		if verr != nil || out != id {
			return sandbox.ErrNotFound
		}
	} else if err != nil {
		return err
	}
	if err := d.remove(ctx, id); err != nil {
		return err
	}
	d.log.Info("docker sandbox destroyed", "sandbox", id)
	return nil
}

// remove deletes whatever exists of a sandbox. Missing parts are fine.
func (d *Driver) remove(ctx context.Context, id string) error {
	var errs []error
	if _, err := d.cli.run(ctx, "rm", "--force", "--volumes", id); err != nil && !isNotFound(err) {
		errs = append(errs, fmt.Errorf("docker: remove sandbox container: %w", err))
	}
	if _, err := d.cli.run(ctx, "volume", "rm", "--force", volumeName(id)); err != nil && !isNotFound(err) {
		errs = append(errs, fmt.Errorf("docker: remove workspace volume: %w", err))
	}
	if err := d.opts.Proxy.Delete(ctx, id); err != nil {
		errs = append(errs, fmt.Errorf("docker: delete proxy policy: %w", err))
	}
	d.mu.Lock()
	delete(d.states, id)
	d.mu.Unlock()
	return errors.Join(errs...)
}

// Reap destroys the sandboxes whose TTL has passed and returns their IDs.
// It goes by the kojo.expires label, so it also removes sandboxes another
// process created and left behind, and volumes whose container is gone. It
// only looks at sandboxes of this driver's network, so two kojo installs on
// one Docker daemon leave each other alone. The core calls it periodically.
func (d *Driver) Reap(ctx context.Context) ([]string, error) {
	network := d.opts.Network
	if network == "" {
		network = DefaultNetwork
	}
	const format = "{{.Label \"" + LabelSandbox + "\"}}\t{{.Label \"" + LabelExpires + "\"}}"
	scope := "label=" + LabelNetwork + "=" + network
	expired := map[string]bool{}
	now := time.Now()
	for _, list := range [][]string{
		{"ps", "--all", "--filter", scope, "--format", format},
		{"volume", "ls", "--filter", scope, "--format", format},
	} {
		out, err := d.cli.run(ctx, list...)
		if err != nil {
			return nil, fmt.Errorf("docker: list sandboxes: %w", err)
		}
		for line := range strings.SplitSeq(out, "\n") {
			id, expires, ok := strings.Cut(strings.TrimSpace(line), "\t")
			if !ok || !idPattern.MatchString(id) {
				continue
			}
			at, err := time.Parse(time.RFC3339, expires)
			if err != nil || now.Before(at) {
				continue
			}
			expired[id] = true
		}
	}
	var reaped []string
	var errs []error
	for _, id := range sortedKeys(expired) {
		if err := d.remove(ctx, id); err != nil {
			errs = append(errs, err)
			continue
		}
		d.log.Info("docker sandbox reaped", "sandbox", id)
		reaped = append(reaped, id)
	}
	return reaped, errors.Join(errs...)
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
