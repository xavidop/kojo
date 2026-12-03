package e2b

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/xavidop/kojo/internal/proxy"
	"github.com/xavidop/kojo/internal/sandbox"
)

// Name is the driver's key in kojo.yaml.
const Name = "e2b"

// Defaults for Options.
const (
	// DefaultDomain is E2B Cloud's.
	DefaultDomain = "e2b.app"
	// DefaultTTL is the lifetime of a sandbox whose spec names none.
	DefaultTTL = time.Hour
	// DefaultReadyTimeout bounds Create's wait for a new sandbox.
	DefaultReadyTimeout = 3 * time.Minute
)

const (
	// minServiceTimeout is the shortest timeout the driver asks the service
	// for. A spec's TTL may be shorter (a test's is); the sandbox is then
	// removed by Reap, which goes by the expiry recorded in the metadata, and
	// the service's own timeout is only the backstop. Without the floor a
	// sandbox could expire while Create is still setting it up.
	minServiceTimeout = time.Minute
	// probeTTL is the lifetime of the sandbox Health creates to find out
	// whether the service restricts egress.
	probeTTL = time.Minute
	// apiTimeout bounds one control API call.
	apiTimeout = 60 * time.Second
)

// Metadata the driver sets on its sandboxes. The service stores it and gives
// it back on a get and in a listing, so another process finds a sandbox
// again and Reap knows when it is due. Keys and values stay within letters
// and digits where the driver chooses them, so that any service takes them.
const (
	// MetaManaged marks a sandbox this driver created.
	MetaManaged = "kojo"
	// MetaSession is SandboxSpec.SessionID.
	MetaSession = "kojoSession"
	// MetaSkill is SandboxSpec.Skill.
	MetaSkill = "kojoSkill"
	// MetaExpires is when the sandbox's TTL ends, in Unix seconds.
	MetaExpires = "kojoExpires"
	// MetaWorkspace is where the workspace is.
	MetaWorkspace = "kojoWorkspace"
	// metaToken is the sandbox's password at kojo-proxy. It selects the
	// sandbox's policy there and opens nothing else.
	metaToken = "kojoProxyToken"
	// metaNonce identifies one Create, so that a sandbox whose creation got
	// no answer can be found and removed.
	metaNonce = "kojoNonce"

	managedValue = "sandbox"
)

// Options configure the driver.
type Options struct {
	// APIKey authenticates to the service's control API. Required.
	APIKey string
	// APIURL is the control API. Default https://api.<Domain>.
	APIURL string
	// Domain is the base domain sandboxes are reachable under: envd of
	// sandbox ID answers at https://49983-ID.<Domain>. Default DefaultDomain.
	// A sandbox that reports a domain of its own is reached there instead.
	Domain string
	// SandboxURL, when set, is one fixed URL for the envd of every sandbox:
	// a sandbox proxy that routes by the E2b-Sandbox-Id header (E2B's
	// sandbox.<domain>, CubeProxy without wildcard DNS).
	SandboxURL string
	// Template is the template of a spec without an image. On this driver a
	// spec's image is a template name or ID.
	Template string
	// Proxy is the kojo-proxy sandboxes go through. Required. Its endpoint
	// must be an address the service's sandboxes can connect to.
	Proxy proxy.Controller
	// Credentials resolves a policy's credential references. It may be nil
	// when no policy names a credential.
	Credentials sandbox.CredentialSource
	// AllowOpenEgress lets the driver hand out a sandbox although the
	// service did not confirm that its outbound network is restricted to the
	// proxy. Health reports EgressEnforced false either way. Without it,
	// Create refuses such a sandbox. Development only.
	AllowOpenEgress bool
	// Logger receives the driver's log lines. Default: discard.
	Logger *slog.Logger
	// ReadyTimeout bounds Create's wait for the sandbox to answer. Default
	// DefaultReadyTimeout.
	ReadyTimeout time.Duration
	// HTTPClient makes the control API calls and, without its timeout, the
	// envd calls. Default: a client with the default transport.
	HTTPClient *http.Client
	// Resolver looks up the IPv4 addresses of the proxy's host. Default: the
	// system resolver.
	Resolver func(ctx context.Context, host string) ([]netip.Addr, error)
}

// Driver runs sandboxes on an E2B-compatible service. It is safe for
// concurrent use.
type Driver struct {
	opts Options
	api  *apiClient
	envd *envdClient
	log  *slog.Logger

	mu     sync.Mutex
	states map[string]*state
	// egress is what the driver last learned about the service's egress
	// restriction, nil until a sandbox was created or inspected.
	egress *egressVerdict
}

var _ sandbox.Driver = (*Driver)(nil)

// state is what the driver remembers about a sandbox between calls. It is a
// cache: losing it (a restart) costs one ApplyPolicy.
type state struct {
	// credEnv holds KOJO_CRED_<NAME> → placeholder of the applied policy.
	credEnv map[string]string
	// caSum identifies the CA bundle installed in the sandbox.
	caSum string
	// proxyAddr is the proxy address (host:port) the sandbox's egress rules
	// were last set for.
	proxyAddr string
	// expires is when the sandbox's TTL ends.
	expires time.Time
}

// egressVerdict says whether the service restricts a sandbox to the proxy.
type egressVerdict struct {
	enforced bool
	detail   string
}

// New returns a driver. It does not talk to the service: Health does.
func New(opts Options) (*Driver, error) {
	if opts.APIKey == "" {
		return nil, errors.New("e2b: Options.APIKey is required")
	}
	if opts.Proxy == nil {
		return nil, errors.New("e2b: Options.Proxy is required: sandboxes have no other way out")
	}
	if opts.Domain == "" {
		opts.Domain = DefaultDomain
	}
	if opts.APIURL == "" {
		opts.APIURL = "https://api." + opts.Domain
	}
	base, err := parseBase(opts.APIURL)
	if err != nil {
		return nil, fmt.Errorf("e2b: Options.APIURL: %w", err)
	}
	if opts.SandboxURL != "" {
		u, err := parseBase(opts.SandboxURL)
		if err != nil {
			return nil, fmt.Errorf("e2b: Options.SandboxURL: %w", err)
		}
		opts.SandboxURL = strings.TrimSuffix(u.String(), "/")
	}
	if opts.ReadyTimeout <= 0 {
		opts.ReadyTimeout = DefaultReadyTimeout
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Resolver == nil {
		opts.Resolver = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip4", host)
		}
	}
	hc := opts.HTTPClient
	if hc == nil {
		hc = &http.Client{}
	}
	// One transport, two clients: control API calls are short and bounded,
	// a process stream lasts as long as its command.
	bounded, unbounded := *hc, *hc
	bounded.Timeout, unbounded.Timeout = apiTimeout, 0
	return &Driver{
		opts:   opts,
		api:    &apiClient{base: base, key: opts.APIKey, hc: &bounded, retryWait: 300 * time.Millisecond},
		envd:   &envdClient{hc: &unbounded},
		log:    opts.Logger,
		states: map[string]*state{},
	}, nil
}

func parseBase(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSuffix(raw, "/"))
	if err != nil {
		return nil, err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" {
		return nil, fmt.Errorf("%q must be an http or https URL without credentials or a query", raw)
	}
	return u, nil
}

// Name returns "e2b".
func (d *Driver) Name() string { return Name }

// idPattern is what the driver accepts as a sandbox ID. The service makes
// the IDs; the pattern only keeps a caller-supplied one from being read as
// a path.
var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// proxyTarget is kojo-proxy as a sandbox reaches it.
type proxyTarget struct {
	// addr is host:port with the host as an IPv4 address: a sandbox whose
	// only allowed destination is the proxy cannot look a name up.
	addr string
	// allow is the sandbox's whole egress allow list: the proxy's addresses.
	allow []string
	// ca is the CA the sandbox must trust.
	ca []byte
}

// proxyTarget asks the proxy for its endpoint and resolves it.
func (d *Driver) proxyTarget(ctx context.Context) (proxyTarget, error) {
	ep, err := d.opts.Proxy.Endpoint(ctx)
	if err != nil {
		return proxyTarget{}, fmt.Errorf("e2b: proxy endpoint: %w", err)
	}
	u, err := url.Parse(ep.URL)
	if err != nil || u.Hostname() == "" {
		return proxyTarget{}, fmt.Errorf("e2b: the proxy advertises %q, which is not a URL with a host", ep.URL)
	}
	port := u.Port()
	if port == "" {
		port = "80"
	}
	var addrs []netip.Addr
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil {
		addrs = []netip.Addr{ip}
	} else {
		addrs, err = d.opts.Resolver(ctx, u.Hostname())
		if err != nil {
			return proxyTarget{}, fmt.Errorf("e2b: resolve the proxy's host %s: %w", u.Hostname(), err)
		}
	}
	var allow []string
	for _, a := range addrs {
		if a = a.Unmap(); a.Is4() && !a.IsUnspecified() {
			allow = append(allow, a.String())
		}
	}
	if len(allow) == 0 {
		return proxyTarget{}, fmt.Errorf("e2b: the proxy's host %s has no IPv4 address: a sandbox's egress allow list takes IPv4 addresses only", u.Hostname())
	}
	slices.Sort(allow)
	allow = slices.Compact(allow)
	return proxyTarget{addr: net.JoinHostPort(allow[0], port), allow: allow, ca: ep.CACertPEM}, nil
}

// lockedDown reports whether the service says that the sandbox can send
// traffic to allow and nowhere else. reason says what is missing.
func lockedDown(info sandboxInfo, allow []string) (ok bool, reason string) {
	closed := info.AllowInternetAccess != nil && !*info.AllowInternetAccess
	var got []string
	if n := info.Network; n != nil {
		closed = closed || slices.Contains(n.DenyOut, allTraffic)
		for _, a := range n.AllowOut {
			got = append(got, strings.TrimSuffix(a, "/32"))
		}
	}
	if !closed {
		return false, "the service did not confirm that a sandbox's outbound traffic is denied (no denyOut of " + allTraffic + " on a sandbox created with one)"
	}
	slices.Sort(got)
	got = slices.Compact(got)
	if !slices.Equal(got, allow) {
		return false, fmt.Sprintf("the service reports the egress allow list %v on a sandbox created with %v", got, allow)
	}
	return true, ""
}

func (d *Driver) setVerdict(enforced bool, detail string) {
	d.mu.Lock()
	d.egress = &egressVerdict{enforced: enforced, detail: detail}
	d.mu.Unlock()
}

func (d *Driver) verdict() *egressVerdict {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.egress
}

// judge records what a sandbox's reported network configuration says about
// the service.
func (d *Driver) judge(info sandboxInfo, pt proxyTarget) (enforced bool, reason string) {
	enforced, reason = lockedDown(info, pt.allow)
	if enforced {
		d.setVerdict(true, "sandboxes can only reach kojo-proxy at "+strings.Join(pt.allow, ", "))
	} else {
		d.setVerdict(false, "egress is not enforced: "+reason)
	}
	return enforced, reason
}

// Health checks that the control API answers and accepts the key, and
// reports whether the service restricts a sandbox's outbound network to the
// proxy. The second part needs a sandbox to look at: one created earlier by
// this process, one that is running, or else a sandbox Health creates from
// Options.Template and removes again.
func (d *Driver) Health(ctx context.Context) (sandbox.Health, error) {
	h := sandbox.Health{Isolation: sandbox.IsolationMicroVM}
	where := d.api.base.Host
	live, err := d.api.list(ctx, map[string]string{MetaManaged: managedValue}, []string{stateRunning})
	if err != nil {
		h.Detail = "the service at " + where + " is not usable: " + err.Error()
		return h, fmt.Errorf("%w: %w", sandbox.ErrUnavailable, err)
	}
	prefix := "microVMs at " + where + "; "
	pt, err := d.proxyTarget(ctx)
	if err != nil {
		h.Detail = prefix + "egress is not set up: " + err.Error()
		return h, nil
	}
	v := d.verdict()
	if v == nil {
		v, h.Version = d.inspectEgress(ctx, live, pt)
	} else if len(live) > 0 {
		h.Version = envdVersion(live[0])
	}
	h.EgressEnforced = v.enforced
	h.Detail = prefix + v.detail
	return h, nil
}

// inspectEgress finds out whether the service restricts egress, from a
// running sandbox or from a probe sandbox. It also returns the version of
// envd it saw.
func (d *Driver) inspectEgress(ctx context.Context, live []sandboxInfo, pt proxyTarget) (*egressVerdict, string) {
	// A running sandbox that is restricted to the proxy settles it. One that
	// is not says less: the proxy may have moved since it was created. Then
	// a new sandbox is what tells.
	for _, sb := range live[:min(len(live), 3)] {
		info, err := d.api.get(ctx, sb.SandboxID)
		if err != nil {
			continue
		}
		if ok, _ := lockedDown(info, pt.allow); ok {
			d.judge(info, pt)
			return d.verdict(), envdVersion(info)
		}
	}
	if d.opts.Template == "" {
		return &egressVerdict{detail: "egress is unknown: no template is configured to create a probe sandbox from"}, ""
	}
	info, err := d.createRaw(ctx, d.opts.Template, probeTTL, "health", "health-probe", sandbox.WorkspacePath, nil, pt)
	if err != nil {
		return &egressVerdict{detail: "egress is unknown: a probe sandbox could not be created: " + err.Error()}, ""
	}
	defer func() {
		if err := d.api.kill(context.WithoutCancel(ctx), info.SandboxID); err != nil && statusOf(err) != http.StatusNotFound {
			d.log.Warn("e2b: could not remove the health probe sandbox", "sandbox", info.SandboxID, "error", err.Error())
		}
	}()
	detail, err := d.api.get(ctx, info.SandboxID)
	if err != nil {
		return &egressVerdict{detail: "egress is unknown: the probe sandbox could not be read back: " + err.Error()}, envdVersion(info)
	}
	d.judge(detail, pt)
	return d.verdict(), envdVersion(info)
}

func envdVersion(info sandboxInfo) string {
	if info.EnvdVersion == "" {
		return ""
	}
	return "envd " + info.EnvdVersion
}

// createRaw creates a sandbox that can only reach the proxy and carries the
// driver's metadata. It does not wait for it.
func (d *Driver) createRaw(ctx context.Context, template string, ttl time.Duration, session, skill, workspace string, env map[string]string, pt proxyTarget) (sandboxInfo, error) {
	raw := make([]byte, 24+8)
	if _, err := rand.Read(raw); err != nil {
		return sandboxInfo{}, fmt.Errorf("e2b: generate the proxy token: %w", err)
	}
	token, nonce := hex.EncodeToString(raw[:24]), hex.EncodeToString(raw[24:])
	closed := false
	body := newSandbox{
		TemplateID: template,
		Timeout:    seconds(max(ttl, minServiceTimeout)),
		AutoPause:  false,
		Metadata: map[string]string{
			MetaManaged:   managedValue,
			MetaSession:   session,
			MetaSkill:     skill,
			MetaExpires:   strconv.FormatInt(time.Now().Add(ttl).Unix(), 10),
			MetaWorkspace: workspace,
			metaToken:     token,
			metaNonce:     nonce,
		},
		EnvVars:             env,
		AllowInternetAccess: &closed,
		Network:             &networkConfig{AllowOut: pt.allow, DenyOut: []string{allTraffic}, AllowPublicTraffic: &closed},
	}
	info, err := d.api.create(ctx, body)
	if err == nil {
		if info.Metadata == nil {
			info.Metadata = body.Metadata
		}
		return info, nil
	}
	switch status := statusOf(err); {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return sandboxInfo{}, fmt.Errorf("%w: the service did not accept the API key: %w", sandbox.ErrUnavailable, err)
	case status == http.StatusNotFound:
		return sandboxInfo{}, fmt.Errorf("e2b: template %q: %w (on this driver a kit's image is a template name or ID)", template, err)
	case status == http.StatusBadRequest && strings.Contains(strings.ToLower(err.Error()), "timeout"):
		return sandboxInfo{}, fmt.Errorf("%w (the sandbox was asked for with a timeout of %ds, which comes from sandbox.ttl)", err, body.Timeout)
	case status == 0 || status >= 500:
		// The service may have created the sandbox without the answer
		// arriving. It would run until its timeout.
		d.removeOrphan(context.WithoutCancel(ctx), nonce)
	}
	return sandboxInfo{}, err
}

// removeOrphan kills the sandbox of a Create that got no answer.
func (d *Driver) removeOrphan(ctx context.Context, nonce string) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	found, err := d.api.list(ctx, map[string]string{metaNonce: nonce}, []string{stateRunning})
	if err != nil {
		return
	}
	for _, sb := range found {
		if sb.Metadata[metaNonce] != nonce {
			continue
		}
		if err := d.api.kill(ctx, sb.SandboxID); err == nil {
			d.log.Info("e2b: removed a sandbox whose creation got no answer", "sandbox", sb.SandboxID)
		}
	}
}

// Create starts a sandbox from the spec's template and waits until Exec
// works in it. The spec's policy is applied before it returns.
func (d *Driver) Create(ctx context.Context, spec sandbox.SandboxSpec) (sandbox.Sandbox, error) {
	if spec.NeedsDocker {
		return nil, fmt.Errorf("e2b: the driver does not know that a sandbox of this service can run a Docker daemon, so it refuses a spec that needs one: %w", sandbox.ErrUnavailable)
	}
	template := spec.Image
	if template == "" {
		template = d.opts.Template
	}
	if template == "" {
		return nil, errors.New("e2b: the sandbox spec names no template and sandbox.e2b.template is not set")
	}
	workspace := spec.Workspace.Path
	if workspace == "" {
		workspace = sandbox.WorkspacePath
	}
	if !path.IsAbs(workspace) || path.Clean(workspace) == "/" {
		return nil, fmt.Errorf("e2b: invalid workspace path %q", workspace)
	}
	workspace = path.Clean(workspace)
	for k := range spec.Env {
		if !envNamePattern.MatchString(k) {
			return nil, fmt.Errorf("e2b: invalid environment variable name %q", k)
		}
	}
	ttl := spec.TTL
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	pt, err := d.proxyTarget(ctx)
	if err != nil {
		return nil, err
	}

	info, err := d.createRaw(ctx, template, ttl, spec.SessionID, spec.Skill, workspace, spec.Env, pt)
	if err != nil {
		return nil, err
	}
	id := info.SandboxID
	// From here on a failure must not leave a sandbox behind.
	created := false
	defer func() {
		if !created {
			d.remove(context.WithoutCancel(ctx), id)
		}
	}()

	// What the service reports about the new sandbox is what tells whether
	// its network is restricted: the create call accepts fields it ignores.
	detail, err := d.api.get(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("e2b: read back the new sandbox: %w", err)
	}
	enforced, reason := d.judge(detail, pt)
	if !enforced {
		if !d.opts.AllowOpenEgress {
			return nil, fmt.Errorf("e2b: sandbox %s is not restricted to kojo-proxy and was removed: %s", id, reason)
		}
		d.log.Warn("e2b: the sandbox's egress is not restricted to kojo-proxy", "sandbox", id, "reason", reason)
	}
	if n := detail.Network; n != nil && n.AllowPublicTraffic != nil && *n.AllowPublicTraffic {
		d.log.Warn("e2b: the sandbox's public URLs accept traffic without its access token", "sandbox", id)
	}
	if info.EnvdAccessToken == "" {
		info.EnvdAccessToken = detail.EnvdAccessToken
	}
	if info.Domain == "" {
		info.Domain = detail.Domain
	}

	sb := d.attach(info)
	readyCtx, cancel := context.WithTimeout(ctx, d.opts.ReadyTimeout)
	defer cancel()
	if err := sb.waitReady(readyCtx); err != nil {
		return nil, err
	}
	if err := sb.prepare(readyCtx, enforced); err != nil {
		return nil, err
	}
	if err := sb.apply(ctx, detail, spec.Policy); err != nil {
		return nil, fmt.Errorf("e2b: apply the sandbox policy: %w", err)
	}
	created = true
	d.log.Info("e2b sandbox created", "sandbox", id, "session", spec.SessionID, "skill", spec.Skill, "template", template)
	return sb, nil
}

// attach builds the handle of a sandbox from what the service says about it.
func (d *Driver) attach(info sandboxInfo) *e2bSandbox {
	workspace := info.Metadata[MetaWorkspace]
	if workspace == "" {
		workspace = sandbox.WorkspacePath
	}
	base := d.opts.SandboxURL
	if base == "" {
		domain := info.Domain
		if domain == "" {
			domain = d.opts.Domain
		}
		base = fmt.Sprintf("https://%d-%s.%s", envdPort, info.SandboxID, domain)
	}
	if at, err := strconv.ParseInt(info.Metadata[MetaExpires], 10, 64); err == nil {
		d.mu.Lock()
		d.stateOf(info.SandboxID).expires = time.Unix(at, 0)
		d.mu.Unlock()
	}
	t := envdTarget{id: info.SandboxID, base: base, token: info.EnvdAccessToken}
	if versionLess(info.EnvdVersion, envdDefaultUser) {
		t.legacyUser = legacyUser
	}
	return &e2bSandbox{
		d:          d,
		id:         info.SandboxID,
		target:     t,
		proxyToken: info.Metadata[metaToken],
		session:    info.Metadata[MetaSession],
		workspace:  workspace,
	}
}

// stateOf returns the cached state of a sandbox. The caller holds d.mu.
func (d *Driver) stateOf(id string) *state {
	s, ok := d.states[id]
	if !ok {
		s = &state{}
		d.states[id] = s
	}
	return s
}

// lookup returns a running sandbox this driver created, or
// sandbox.ErrNotFound.
func (d *Driver) lookup(ctx context.Context, id string) (sandboxInfo, error) {
	if !idPattern.MatchString(id) {
		return sandboxInfo{}, sandbox.ErrNotFound
	}
	info, err := d.api.get(ctx, id)
	switch status := statusOf(err); {
	case status == http.StatusNotFound || status == http.StatusBadRequest:
		// 400 is the service refusing the ID's form (assumption 2).
		return sandboxInfo{}, sandbox.ErrNotFound
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return sandboxInfo{}, fmt.Errorf("%w: the service did not accept the API key: %w", sandbox.ErrUnavailable, err)
	case err != nil:
		return sandboxInfo{}, err
	}
	if info.Metadata[MetaManaged] != managedValue || info.State == statePaused {
		// A sandbox of the same team that is not ours, or one that is not
		// running: the driver never pauses a sandbox.
		return sandboxInfo{}, sandbox.ErrNotFound
	}
	if info.SandboxID == "" {
		info.SandboxID = id
	}
	return info, nil
}

// Get finds a sandbox by ID, whichever process created it.
func (d *Driver) Get(ctx context.Context, id string) (sandbox.Sandbox, error) {
	info, err := d.lookup(ctx, id)
	if err != nil {
		return nil, err
	}
	return d.attach(info), nil
}

// Destroy kills the sandbox and deletes its proxy policy.
func (d *Driver) Destroy(ctx context.Context, id string) error {
	if _, err := d.lookup(ctx, id); err != nil {
		return err
	}
	err := d.api.kill(ctx, id)
	if statusOf(err) == http.StatusNotFound {
		d.forget(ctx, id)
		return sandbox.ErrNotFound
	}
	if err != nil {
		return err
	}
	d.forget(ctx, id)
	d.log.Info("e2b sandbox destroyed", "sandbox", id)
	return nil
}

// remove kills a sandbox and forgets it. Missing parts are fine.
func (d *Driver) remove(ctx context.Context, id string) {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	if err := d.api.kill(ctx, id); err != nil && statusOf(err) != http.StatusNotFound {
		d.log.Warn("e2b: could not remove a sandbox", "sandbox", id, "error", err.Error())
	}
	d.forget(ctx, id)
}

// forget drops what the driver and the proxy hold about a sandbox.
func (d *Driver) forget(ctx context.Context, id string) {
	if err := d.opts.Proxy.Delete(ctx, id); err != nil {
		d.log.Warn("e2b: could not delete a proxy policy", "sandbox", id, "error", err.Error())
	}
	d.mu.Lock()
	delete(d.states, id)
	d.mu.Unlock()
}

// Reap destroys the sandboxes whose TTL has passed and returns their IDs.
// It goes by the expiry in the metadata, so it also removes sandboxes
// another process created and left behind. The service kills a sandbox at
// its own timeout as well; for those Reap only clears what kojo-proxy and
// this process still held. The core calls it periodically.
func (d *Driver) Reap(ctx context.Context) ([]string, error) {
	live, err := d.api.list(ctx, map[string]string{MetaManaged: managedValue}, []string{stateRunning, statePaused})
	if err != nil {
		return nil, err
	}
	now := time.Now()
	var reaped []string
	var errs []error
	present := map[string]bool{}
	for _, sb := range live {
		if sb.Metadata[MetaManaged] != managedValue || !idPattern.MatchString(sb.SandboxID) {
			continue
		}
		present[sb.SandboxID] = true
		at, err := strconv.ParseInt(sb.Metadata[MetaExpires], 10, 64)
		if err != nil || now.Before(time.Unix(at, 0)) {
			continue
		}
		if err := d.api.kill(ctx, sb.SandboxID); err != nil && statusOf(err) != http.StatusNotFound {
			errs = append(errs, err)
			continue
		}
		d.forget(ctx, sb.SandboxID)
		d.log.Info("e2b sandbox reaped", "sandbox", sb.SandboxID)
		reaped = append(reaped, sb.SandboxID)
	}
	// Sandboxes this process knew that the service has removed by itself.
	d.mu.Lock()
	var gone []string
	for id, s := range d.states {
		if !present[id] && !s.expires.IsZero() && now.After(s.expires) {
			gone = append(gone, id)
		}
	}
	d.mu.Unlock()
	slices.Sort(gone)
	for _, id := range gone {
		if slices.Contains(reaped, id) {
			continue
		}
		d.forget(ctx, id)
		reaped = append(reaped, id)
	}
	return reaped, errors.Join(errs...)
}
