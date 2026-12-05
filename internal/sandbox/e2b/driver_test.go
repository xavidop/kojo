package e2b

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/proxy"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/sandbox/e2b/e2btest"
)

// fakeProxy is a proxy.Controller that records what the driver tells it.
type fakeProxy struct {
	mu          sync.Mutex
	url         string
	ca          []byte
	endpointErr error
	policies    map[string]proxy.Policy
	deleted     []string
}

const (
	proxyHost = "proxy.kojo.test"
	proxyIP   = "203.0.113.7"
	fakeCA    = "-----BEGIN CERTIFICATE-----\nZmFrZSBwcm94eSBDQQ==\n-----END CERTIFICATE-----\n"
)

func newFakeProxy() *fakeProxy {
	return &fakeProxy{url: "http://" + proxyHost + ":3128", ca: []byte(fakeCA), policies: map[string]proxy.Policy{}}
}

func (p *fakeProxy) Set(_ context.Context, pol proxy.Policy) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.policies[pol.SandboxID] = pol
	return nil
}

func (p *fakeProxy) Delete(_ context.Context, id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.policies, id)
	p.deleted = append(p.deleted, id)
	return nil
}

func (p *fakeProxy) Endpoint(context.Context) (proxy.Endpoint, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return proxy.Endpoint{URL: p.url, CACertPEM: p.ca}, p.endpointErr
}

func (p *fakeProxy) policy(id string) (proxy.Policy, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pol, ok := p.policies[id]
	return pol, ok
}

// rig is a driver wired to a fake service and a fake proxy.
type rig struct {
	svc   *e2btest.Service
	proxy *fakeProxy
	logs  *bytes.Buffer
	// ips is what the proxy's host resolves to.
	mu  sync.Mutex
	ips []string
}

func newRig(t *testing.T, o e2btest.Options) *rig {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("the fake E2B service runs commands on this machine and needs sh; the driver's tests against it did not run")
	}
	return &rig{svc: e2btest.New(t, o), proxy: newFakeProxy(), logs: &bytes.Buffer{}, ips: []string{proxyIP}}
}

func (r *rig) resolve(_ context.Context, host string) ([]netip.Addr, error) {
	if host != proxyHost {
		return nil, errors.New("no such host")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []netip.Addr
	for _, ip := range r.ips {
		out = append(out, netip.MustParseAddr(ip))
	}
	return out, nil
}

func (r *rig) setIPs(ips ...string) {
	r.mu.Lock()
	r.ips = ips
	r.mu.Unlock()
}

// driver returns a new driver instance on the rig.
func (r *rig) driver(t *testing.T, tweak func(*Options)) *Driver {
	t.Helper()
	o := Options{
		APIKey: r.svc.APIKey(), APIURL: r.svc.URL, SandboxURL: r.svc.URL, Template: e2btest.DefaultTemplate,
		Proxy: r.proxy, Resolver: r.resolve,
		Logger: slog.New(slog.NewTextHandler(&lockedWriter{w: r.logs}, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Credentials: sandbox.CredentialSourceFunc(func(_ context.Context, _ string, ref sandbox.CredentialRef) ([]sandbox.HostCredential, error) {
			return []sandbox.HostCredential{{Name: ref.Name, Host: "forge.example", Header: "Authorization",
				Value: "Bearer real-secret-" + ref.Name, Placeholder: sandbox.Placeholder(ref.Name)}}, nil
		}),
	}
	if tweak != nil {
		tweak(&o)
	}
	d, err := New(o)
	require.NoError(t, err)
	d.api.retryWait = time.Millisecond
	return d
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func ctxT(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	return ctx
}

func spec() sandbox.SandboxSpec {
	return sandbox.SandboxSpec{SessionID: "ses_1", Skill: "fix-bug", TTL: time.Hour}
}

// calls returns the recorded requests for one method and path.
func calls(svc *e2btest.Service, method, path string) []e2btest.Call {
	var out []e2btest.Call
	for _, c := range svc.Calls() {
		if c.Method == method && (c.Path == path || (strings.HasSuffix(path, "*") && strings.HasPrefix(c.Path, strings.TrimSuffix(path, "*")))) {
			out = append(out, c)
		}
	}
	return out
}

func sh(t *testing.T, ctx context.Context, sb sandbox.Sandbox, script string) sandbox.ExecResult {
	t.Helper()
	res, err := sb.Exec(ctx, sandbox.ExecRequest{Script: script, Timeout: 30 * time.Second})
	require.NoError(t, err)
	return res
}

func TestNewValidatesOptions(t *testing.T) {
	p := newFakeProxy()
	_, err := New(Options{Proxy: p})
	require.ErrorContains(t, err, "APIKey")
	_, err = New(Options{APIKey: "k"})
	require.ErrorContains(t, err, "Proxy")
	_, err = New(Options{APIKey: "k", Proxy: p, APIURL: "api.example.com"})
	require.ErrorContains(t, err, "APIURL")
	_, err = New(Options{APIKey: "k", Proxy: p, SandboxURL: "ftp://x"})
	require.ErrorContains(t, err, "SandboxURL")

	d, err := New(Options{APIKey: "k", Proxy: p})
	require.NoError(t, err)
	assert.Equal(t, "https://api.e2b.app", d.api.base.String(), "the API is api.<domain>")
	assert.Equal(t, Name, d.Name())

	d, err = New(Options{APIKey: "k", Proxy: p, Domain: "sandboxes.example.org"})
	require.NoError(t, err)
	assert.Equal(t, "https://api.sandboxes.example.org", d.api.base.String())
	sb := d.attach(sandboxInfo{SandboxID: "iabc123", EnvdVersion: "0.12.1"})
	assert.Equal(t, "https://49983-iabc123.sandboxes.example.org", sb.target.base, "envd is reached at <port>-<id>.<domain>")
	sb = d.attach(sandboxInfo{SandboxID: "iabc123", Domain: "eu.example.org"})
	assert.Equal(t, "https://49983-iabc123.eu.example.org", sb.target.base, "a sandbox's own domain wins")
}

func TestCreateSendsALockedDownSandbox(t *testing.T) {
	r := newRig(t, e2btest.Options{})
	d := r.driver(t, nil)
	ctx := ctxT(t)
	s := spec()
	s.Env = map[string]string{"FROM_SPEC": "yes"}
	s.TTL = 4 * time.Hour
	s.Resources = sandbox.Resources{CPU: "4", Memory: "8Gi"}
	before := time.Now()
	sb, err := d.Create(ctx, s)
	require.NoError(t, err)

	created := calls(r.svc, http.MethodPost, "/v2/sandboxes")
	require.Len(t, created, 1)
	assert.Equal(t, r.svc.APIKey(), created[0].Header.Get("X-API-Key"))
	var body map[string]any
	require.NoError(t, json.Unmarshal(created[0].Body, &body))
	assert.Equal(t, e2btest.DefaultTemplate, body["templateID"])
	assert.EqualValues(t, 4*3600, body["timeout"], "the TTL is the service's timeout")
	assert.Equal(t, false, body["autoPause"], "the service must kill, not pause, at the timeout")
	assert.Equal(t, false, body["allow_internet_access"])
	assert.Equal(t, map[string]any{"FROM_SPEC": "yes"}, body["envVars"])
	assert.NotContains(t, body, "cpuCount", "resources are the template's")
	assert.NotContains(t, body, "memoryMB")
	network := body["network"].(map[string]any)
	assert.Equal(t, []any{proxyIP}, network["allowOut"], "the proxy's address is the only exception")
	assert.Equal(t, []any{"0.0.0.0/0"}, network["denyOut"])
	assert.Equal(t, false, network["allowPublicTraffic"])
	meta := body["metadata"].(map[string]any)
	assert.Equal(t, "sandbox", meta[MetaManaged])
	assert.Equal(t, "ses_1", meta[MetaSession])
	assert.Equal(t, "fix-bug", meta[MetaSkill])
	assert.Equal(t, "/workspace", meta[MetaWorkspace])
	expires, err := strconv.ParseInt(meta[MetaExpires].(string), 10, 64)
	require.NoError(t, err)
	assert.WithinDuration(t, before.Add(4*time.Hour), time.Unix(expires, 0), 5*time.Second)
	token := meta[metaToken].(string)
	assert.Len(t, token, 48)

	// The service has it as asked.
	got, ok := r.svc.Sandbox(sb.ID())
	require.True(t, ok)
	assert.Equal(t, []string{proxyIP}, got.AllowOut)
	assert.Equal(t, []string{"0.0.0.0/0"}, got.DenyOut)
	require.NotNil(t, got.AllowPublicTraffic)
	assert.False(t, *got.AllowPublicTraffic)

	// The proxy knows the sandbox under its ID and token.
	pol, ok := r.proxy.policy(sb.ID())
	require.True(t, ok)
	assert.Equal(t, token, pol.Token)

	// Every envd call names the sandbox and carries its access token.
	for _, c := range calls(r.svc, http.MethodPost, "/process.Process/*") {
		assert.Equal(t, sb.ID(), c.Header.Get("E2b-Sandbox-Id"))
		assert.Equal(t, "49983", c.Header.Get("E2b-Sandbox-Port"))
		assert.NotEmpty(t, c.Header.Get("X-Access-Token"))
		assert.Empty(t, c.Header.Get("X-API-Key"), "the API key stays with the control API")
	}

	// The workspace exists, belongs to the user, and the CA bundle is in
	// place: the template's roots followed by the proxy CA.
	res := sh(t, ctx, sb, `pwd; printf '%s' "$FROM_SPEC"`)
	assert.Equal(t, 0, res.ExitCode, res.Stderr)
	assert.True(t, strings.HasSuffix(res.Stdout, "/workspace\nyes"), res.Stdout)
	bundle, err := os.ReadFile(filepath.Join(got.Dir, "etc/kojo/ca-bundle.crt"))
	require.NoError(t, err)
	assert.True(t, strings.HasSuffix(string(bundle), fakeCA))
	ca, err := os.ReadFile(filepath.Join(got.Dir, "etc/kojo/proxy-ca.crt"))
	require.NoError(t, err)
	assert.Equal(t, fakeCA, string(ca))

	// No name server can be reached, so none is configured: a lookup fails
	// at once instead of waiting for one.
	resolv, err := os.ReadFile(filepath.Join(got.Dir, "etc/resolv.conf"))
	require.NoError(t, err)
	assert.Empty(t, resolv)
}

func TestSetupRunsAsRootAndCommandsAsTheDefaultUser(t *testing.T) {
	r := newRig(t, e2btest.Options{})
	d := r.driver(t, nil)
	ctx := ctxT(t)
	sb, err := d.Create(ctx, spec())
	require.NoError(t, err)
	sh(t, ctx, sb, "true")

	root := "Basic " + base64.StdEncoding.EncodeToString([]byte("root:"))
	var asRoot, asUser int
	for _, c := range calls(r.svc, http.MethodPost, "/process.Process/Start") {
		switch c.Header.Get("Authorization") {
		case root:
			asRoot++
			assert.NotContains(t, string(c.Body), "HTTP_PROXY", "the driver's own setup needs no network")
		case "":
			asUser++
		default:
			t.Errorf("unexpected user: %s", c.Header.Get("Authorization"))
		}
	}
	assert.Equal(t, 2, asRoot, "the workspace and the CA are set up as root")
	assert.Equal(t, 2, asUser, "id and the command run as the template's default user")
	uploads := calls(r.svc, http.MethodPost, "/files")
	require.Len(t, uploads, 1, "the CA travels as the script's input")
	assert.Equal(t, "root", uploads[0].Query.Get("username"))
}

func TestLegacyEnvdIsToldItsUser(t *testing.T) {
	r := newRig(t, e2btest.Options{EnvdVersion: "0.3.2"})
	d := r.driver(t, nil)
	ctx := ctxT(t)
	sb, err := d.Create(ctx, spec())
	require.NoError(t, err)
	res, err := sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"cat"}, Stdin: strings.NewReader("in")})
	require.NoError(t, err)
	assert.Equal(t, "in", res.Stdout)

	user := "Basic " + base64.StdEncoding.EncodeToString([]byte("user:"))
	starts := calls(r.svc, http.MethodPost, "/process.Process/Start")
	assert.Equal(t, user, starts[len(starts)-1].Header.Get("Authorization"), "an envd before 0.4.0 has no default user")
	uploads := calls(r.svc, http.MethodPost, "/files")
	assert.Equal(t, "user", uploads[len(uploads)-1].Query.Get("username"))
}

func TestExecEnvironment(t *testing.T) {
	r := newRig(t, e2btest.Options{})
	d := r.driver(t, nil)
	ctx := ctxT(t)
	s := spec()
	s.Policy = sandbox.Policy{EgressAllow: []string{"forge.example"}, Credentials: []sandbox.CredentialRef{{Name: "github"}}}
	sb, err := d.Create(ctx, s)
	require.NoError(t, err)

	res := sh(t, ctx, sb, `printf '%s|%s|%s|%s|%s|%s|%s' "$HTTPS_PROXY" "$http_proxy" "$NO_PROXY" "$SSL_CERT_FILE" "$KOJO_CRED_GITHUB" "$KOJO_SANDBOX_ID" "$GIT_HTTP_PROXY_AUTHMETHOD"`)
	require.Equal(t, 0, res.ExitCode, res.Stderr)
	fields := strings.Split(res.Stdout, "|")
	require.Len(t, fields, 7)
	pol, _ := r.proxy.policy(sb.ID())
	want := "http://" + sb.ID() + ":" + pol.Token + "@" + proxyIP + ":3128"
	assert.Equal(t, want, fields[0], "the proxy is named by address: the sandbox cannot look a name up")
	assert.Equal(t, want, fields[1])
	assert.Equal(t, "localhost,127.0.0.1,::1", fields[2])
	assert.True(t, strings.HasSuffix(fields[3], "/etc/kojo/ca-bundle.crt"), fields[3])
	assert.Equal(t, sandbox.Placeholder("github"), fields[4])
	assert.Equal(t, sb.ID(), fields[5])
	assert.Equal(t, "basic", fields[6], "git sends the proxy credentials with its first request")

	// The proxy got the real credential; the sandbox only the placeholder.
	require.Len(t, pol.Credentials, 1)
	assert.Equal(t, "Bearer real-secret-github", pol.Credentials[0].Value)
	assert.Equal(t, []string{"forge.example"}, pol.EgressAllow)
	for _, c := range r.svc.Calls() {
		assert.NotContains(t, string(c.Body), "real-secret", "a credential must never be sent to the service: %s %s", c.Method, c.Path)
	}

	_, err = sb.Exec(ctx, sandbox.ExecRequest{Script: "true", Env: map[string]string{"BAD NAME": "x"}})
	require.ErrorContains(t, err, "invalid environment variable name")
	_, err = sb.Exec(ctx, sandbox.ExecRequest{})
	require.ErrorContains(t, err, "needs a command")
}

func TestExecResults(t *testing.T) {
	r := newRig(t, e2btest.Options{})
	d := r.driver(t, nil)
	ctx := ctxT(t)
	sb, err := d.Create(ctx, spec())
	require.NoError(t, err)

	res, err := sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"kojo-no-such-command"}})
	require.NoError(t, err, "a command that does not exist is a result, as a shell reports it")
	assert.Equal(t, 127, res.ExitCode)
	assert.NotEmpty(t, res.Stderr)

	_, err = sb.Exec(ctx, sandbox.ExecRequest{Script: "true", Dir: "no/such/dir"})
	require.ErrorContains(t, err, "does not exist", "a working directory that is not there is an error of the call")

	res = sh(t, ctx, sb, "kill -TERM $$")
	assert.Equal(t, 143, res.ExitCode, "a signal's death is 128 plus the signal")

	// The input file is gone once the command has it.
	res, err = sb.Exec(ctx, sandbox.ExecRequest{Script: "cat >/dev/null; ls /tmp", Stdin: strings.NewReader("x")})
	require.NoError(t, err)
	got, _ := r.svc.Sandbox(sb.ID())
	left, err := filepath.Glob(filepath.Join(got.Dir, "tmp", "kojo-stdin-*"))
	require.NoError(t, err)
	assert.Empty(t, left, "an Exec leaves no input file behind")
}

func TestExecTimeoutAndCancel(t *testing.T) {
	r := newRig(t, e2btest.Options{})
	d := r.driver(t, nil)
	ctx := ctxT(t)
	sb, err := d.Create(ctx, spec())
	require.NoError(t, err)

	start := time.Now()
	res, err := sb.Exec(ctx, sandbox.ExecRequest{Script: "echo before; sleep 300", Timeout: time.Second})
	require.NoError(t, err)
	assert.True(t, res.TimedOut)
	assert.Equal(t, 124, res.ExitCode)
	assert.Equal(t, "before\n", res.Stdout)
	assert.Less(t, time.Since(start), 20*time.Second)
	// The cleanup ran as root with the Exec's marker, then the signal.
	var cleanups int
	for _, c := range calls(r.svc, http.MethodPost, "/process.Process/Start") {
		if strings.Contains(string(c.Body), "kojo-kill") {
			cleanups++
		}
	}
	assert.Equal(t, 1, cleanups)
	assert.Len(t, calls(r.svc, http.MethodPost, "/process.Process/SendSignal"), 1)

	// Input that does not end counts against the timeout as well.
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	res, err = sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"cat"}, Stdin: pr, Timeout: 500 * time.Millisecond})
	require.NoError(t, err)
	assert.True(t, res.TimedOut)
	assert.Equal(t, 124, res.ExitCode)

	cctx, cancel := context.WithCancel(ctx)
	time.AfterFunc(300*time.Millisecond, cancel)
	_, err = sb.Exec(cctx, sandbox.ExecRequest{Script: "sleep 300"})
	require.ErrorIs(t, err, context.Canceled)

	res = sh(t, ctx, sb, "echo still-usable")
	assert.Equal(t, "still-usable\n", res.Stdout)
}

// TestTimeoutKillsChildrenThroughProc runs against a service that, like the
// real envd, signals one process only: what a command started is then found
// by the driver's script, through /proc.
func TestTimeoutKillsChildrenThroughProc(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the driver finds a command's children through /proc, which this machine does not have; the case did not run")
	}
	r := newRig(t, e2btest.Options{SignalOneProcess: true})
	d := r.driver(t, nil)
	ctx := ctxT(t)
	sb, err := d.Create(ctx, spec())
	require.NoError(t, err)
	res, err := sb.Exec(ctx, sandbox.ExecRequest{
		Script:  "sleep 600 &\necho $! > child.pid\necho started\nwait",
		Timeout: time.Second,
	})
	require.NoError(t, err)
	assert.True(t, res.TimedOut)
	assert.Equal(t, "started\n", res.Stdout)
	require.Eventually(t, func() bool {
		return sh(t, ctx, sb, `kill -0 "$(cat child.pid)" 2>/dev/null && echo alive`).Stdout == ""
	}, 10*time.Second, 200*time.Millisecond, "the child of a timed-out command is still running")
}

func TestCreateTemplates(t *testing.T) {
	r := newRig(t, e2btest.Options{Templates: []string{"kojo-test", "team/custom:v2"}})
	ctx := ctxT(t)

	d := r.driver(t, nil)
	s := spec()
	s.Image = "team/custom:v2"
	sb, err := d.Create(ctx, s)
	require.NoError(t, err)
	got, _ := r.svc.Sandbox(sb.ID())
	assert.Equal(t, "team/custom:v2", got.TemplateID, "a kit's image is the template")

	s.Image = "ghcr.io/xavidop/kojo-toolchain:latest"
	_, err = d.Create(ctx, s)
	require.ErrorContains(t, err, "template name or ID")

	none := r.driver(t, func(o *Options) { o.Template = "" })
	_, err = none.Create(ctx, spec())
	require.ErrorContains(t, err, "names no template")

	s = spec()
	s.NeedsDocker = true
	_, err = d.Create(ctx, s)
	require.ErrorIs(t, err, sandbox.ErrUnavailable)

	s = spec()
	s.Workspace.Path = "relative"
	_, err = d.Create(ctx, s)
	require.ErrorContains(t, err, "invalid workspace path")
}

func TestTTL(t *testing.T) {
	r := newRig(t, e2btest.Options{MaxTimeout: time.Hour})
	d := r.driver(t, nil)
	ctx := ctxT(t)

	// A TTL shorter than the floor: the service gets the floor, the
	// metadata the TTL, and Reap goes by the metadata.
	s := spec()
	s.TTL = time.Second
	short, err := d.Create(ctx, s)
	require.NoError(t, err)
	got, _ := r.svc.Sandbox(short.ID())
	assert.WithinDuration(t, time.Now().Add(minServiceTimeout), got.EndAt, 10*time.Second)

	s.TTL = time.Hour
	long, err := d.Create(ctx, s)
	require.NoError(t, err)

	time.Sleep(1100 * time.Millisecond)
	// A second instance, as after a restart, reaps what the first created.
	reaped, err := r.driver(t, nil).Reap(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{short.ID()}, reaped)
	_, err = d.Get(ctx, short.ID())
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	_, ok := r.proxy.policy(short.ID())
	assert.False(t, ok, "a reaped sandbox's proxy policy is deleted")
	_, err = d.Get(ctx, long.ID())
	require.NoError(t, err, "a sandbox with time left is not reaped")

	// A TTL the plan does not allow is refused by the service; the error
	// says where the number comes from.
	s.TTL = 4 * time.Hour
	_, err = d.Create(ctx, s)
	require.ErrorContains(t, err, "Timeout cannot be greater than 1 hours")
	require.ErrorContains(t, err, "sandbox.ttl")

	// Without a TTL the sandbox still ends.
	s.TTL = 0
	sb, err := d.Create(ctx, s)
	require.NoError(t, err)
	got, _ = r.svc.Sandbox(sb.ID())
	assert.WithinDuration(t, time.Now().Add(DefaultTTL), got.EndAt, 10*time.Second)
}

func TestReapForgetsWhatTheServiceRemoved(t *testing.T) {
	r := newRig(t, e2btest.Options{})
	d := r.driver(t, nil)
	ctx := ctxT(t)
	s := spec()
	s.TTL = time.Second
	sb, err := d.Create(ctx, s)
	require.NoError(t, err)
	// The service's own timeout got there first.
	r.svc.Kill(sb.ID())
	time.Sleep(1100 * time.Millisecond)
	reaped, err := d.Reap(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{sb.ID()}, reaped)
	_, ok := r.proxy.policy(sb.ID())
	assert.False(t, ok, "the proxy must not keep the policy of a sandbox that is gone")
}

func TestReapFollowsThePagesOfTheListing(t *testing.T) {
	r := newRig(t, e2btest.Options{})
	d := r.driver(t, nil)
	ctx := ctxT(t)
	pt, err := d.proxyTarget(ctx)
	require.NoError(t, err)
	// More sandboxes than one page holds, all past their TTL. They are
	// created without waiting for them: the listing is what is under test.
	const n = listPageSize + 5
	for range n {
		_, err := d.createRaw(ctx, e2btest.DefaultTemplate, -time.Second, "s", "k", "/workspace", nil, pt)
		require.NoError(t, err)
	}
	reaped, err := d.Reap(ctx)
	require.NoError(t, err)
	assert.Len(t, reaped, n)
	assert.Empty(t, r.svc.Sandboxes())
	assert.GreaterOrEqual(t, len(calls(r.svc, http.MethodGet, "/v2/sandboxes")), 2)
}

func TestNotFoundAndForeignSandboxes(t *testing.T) {
	r := newRig(t, e2btest.Options{})
	d := r.driver(t, nil)
	ctx := ctxT(t)

	for _, id := range []string{"inosuchsandbox0000000", "UPPER", "../etc", "", "a/b", "kojo-no-such-sandbox"} {
		_, err := d.Get(ctx, id)
		require.ErrorIs(t, err, sandbox.ErrNotFound, "Get(%q)", id)
		require.ErrorIs(t, d.Destroy(ctx, id), sandbox.ErrNotFound, "Destroy(%q)", id)
	}
	for _, c := range r.svc.Calls() {
		assert.NotContains(t, c.Path, "..", "an ID that is not one never becomes part of a path")
	}

	// A sandbox of the same team that kōjō did not create is not kōjō's to
	// use or to kill.
	foreign := createForeign(t, r.svc)
	_, err := d.Get(ctx, foreign)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	require.ErrorIs(t, d.Destroy(ctx, foreign), sandbox.ErrNotFound)
	_, still := r.svc.Sandbox(foreign)
	assert.True(t, still, "a sandbox without kōjō's metadata must be left alone")
	reaped, err := d.Reap(ctx)
	require.NoError(t, err)
	assert.Empty(t, reaped)
}

// createForeign creates a sandbox the way another user of the team would.
func createForeign(t *testing.T, svc *e2btest.Service) string {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, svc.URL+"/v2/sandboxes", strings.NewReader(`{"templateID":"kojo-test","timeout":300,"metadata":{"kojoExpires":"1"}}`))
	require.NoError(t, err)
	req.Header.Set("X-API-Key", svc.APIKey())
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var out struct {
		SandboxID string `json:"sandboxID"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	return out.SandboxID
}

func TestASandboxThatIsGone(t *testing.T) {
	r := newRig(t, e2btest.Options{})
	d := r.driver(t, nil)
	ctx := ctxT(t)
	sb, err := d.Create(ctx, spec())
	require.NoError(t, err)
	r.svc.Kill(sb.ID())

	_, err = sb.Exec(ctx, sandbox.ExecRequest{Script: "true"})
	require.ErrorIs(t, err, sandbox.ErrNotFound, "Exec in a sandbox the service removed")
	_, err = sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"cat"}, Stdin: strings.NewReader("x")})
	require.ErrorIs(t, err, sandbox.ErrNotFound, "the upload of an Exec's input")
	require.ErrorIs(t, sb.ApplyPolicy(ctx, sandbox.Policy{}), sandbox.ErrNotFound)
	require.ErrorIs(t, sb.CopyIn(ctx, "x", strings.NewReader("")), sandbox.ErrNotFound)
	_, err = sb.CopyOut(ctx, "x")
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	require.ErrorIs(t, d.Destroy(ctx, sb.ID()), sandbox.ErrNotFound)
}

func TestCopyOutMissingPath(t *testing.T) {
	r := newRig(t, e2btest.Options{})
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip("the fake E2B service needs tar on this machine; the copy cases did not run")
	}
	d := r.driver(t, nil)
	ctx := ctxT(t)
	sb, err := d.Create(ctx, spec())
	require.NoError(t, err)
	_, err = sb.CopyOut(ctx, "no/such/file")
	require.ErrorIs(t, err, fs.ErrNotExist)

	sh(t, ctx, sb, "printf content > f.txt")
	rc, err := sb.CopyOut(ctx, "f.txt")
	require.NoError(t, err)
	// Closing early must not hang or leak the tar.
	require.NoError(t, rc.Close())
}

func TestCredentialsAndTheKeyAreRejected(t *testing.T) {
	r := newRig(t, e2btest.Options{})
	ctx := ctxT(t)
	good := r.driver(t, nil)
	sb, err := good.Create(ctx, spec())
	require.NoError(t, err)

	bad := r.driver(t, func(o *Options) { o.APIKey = "e2b_wrong" })
	_, err = bad.Create(ctx, spec())
	require.ErrorIs(t, err, sandbox.ErrUnavailable, "a key the service refuses makes the backend unusable")
	_, err = bad.Get(ctx, sb.ID())
	require.ErrorIs(t, err, sandbox.ErrUnavailable)
	_, err = bad.Health(ctx)
	require.ErrorIs(t, err, sandbox.ErrUnavailable)
	_, err = bad.Reap(ctx)
	require.Error(t, err)

	noCreds := r.driver(t, func(o *Options) { o.Credentials = nil })
	h, err := noCreds.Get(ctx, sb.ID())
	require.NoError(t, err)
	err = h.ApplyPolicy(ctx, sandbox.Policy{Credentials: []sandbox.CredentialRef{{Name: "github"}}})
	require.ErrorContains(t, err, "no credential source")
}

func TestHealth(t *testing.T) {
	t.Run("a service that restricts sandboxes", func(t *testing.T) {
		r := newRig(t, e2btest.Options{})
		d := r.driver(t, nil)
		h, err := d.Health(ctxT(t))
		require.NoError(t, err)
		assert.Equal(t, sandbox.IsolationMicroVM, h.Isolation)
		assert.True(t, h.EgressEnforced, h.Detail)
		assert.False(t, h.Docker)
		assert.Equal(t, "envd "+e2btest.DefaultEnvdVersion, h.Version)
		assert.Contains(t, h.Detail, proxyIP)
		assert.Empty(t, r.svc.Sandboxes(), "the probe sandbox is removed")
		require.Len(t, calls(r.svc, http.MethodPost, "/v2/sandboxes"), 1)

		// The answer is remembered: no second probe.
		_, err = d.Health(ctxT(t))
		require.NoError(t, err)
		assert.Len(t, calls(r.svc, http.MethodPost, "/v2/sandboxes"), 1)
	})

	t.Run("a running sandbox answers without a probe", func(t *testing.T) {
		r := newRig(t, e2btest.Options{})
		_, err := r.driver(t, nil).Create(ctxT(t), spec())
		require.NoError(t, err)
		h, err := r.driver(t, nil).Health(ctxT(t))
		require.NoError(t, err)
		assert.True(t, h.EgressEnforced, h.Detail)
		assert.Len(t, calls(r.svc, http.MethodPost, "/v2/sandboxes"), 1, "Health must not create a sandbox when one is there to look at")
	})

	t.Run("a service without egress rules", func(t *testing.T) {
		r := newRig(t, e2btest.Options{IgnoreNetwork: true})
		h, err := r.driver(t, nil).Health(ctxT(t))
		require.NoError(t, err)
		assert.False(t, h.EgressEnforced)
		assert.Contains(t, h.Detail, "egress is not enforced")
		assert.Contains(t, h.Detail, "did not confirm")
		assert.Equal(t, sandbox.IsolationMicroVM, h.Isolation)
	})

	t.Run("the service is not there", func(t *testing.T) {
		r := newRig(t, e2btest.Options{})
		d := r.driver(t, func(o *Options) { o.APIURL = "http://127.0.0.1:1" })
		h, err := d.Health(ctxT(t))
		require.ErrorIs(t, err, sandbox.ErrUnavailable)
		assert.Contains(t, h.Detail, "not usable")
		assert.False(t, h.EgressEnforced)
	})

	t.Run("the proxy has no address a sandbox can use", func(t *testing.T) {
		r := newRig(t, e2btest.Options{})
		r.proxy.url = "http://unknown.kojo.test:3128"
		h, err := r.driver(t, nil).Health(ctxT(t))
		require.NoError(t, err)
		assert.False(t, h.EgressEnforced)
		assert.Contains(t, h.Detail, "resolve the proxy's host")

		r.proxy.url = "http://[2001:db8::1]:3128"
		h, err = r.driver(t, nil).Health(ctxT(t))
		require.NoError(t, err)
		assert.False(t, h.EgressEnforced)
		assert.Contains(t, h.Detail, "IPv4")
	})

	t.Run("no template to probe with", func(t *testing.T) {
		r := newRig(t, e2btest.Options{})
		h, err := r.driver(t, func(o *Options) { o.Template = "" }).Health(ctxT(t))
		require.NoError(t, err)
		assert.False(t, h.EgressEnforced)
		assert.Contains(t, h.Detail, "no template")
	})
}

func TestCreateRefusesASandboxThatIsNotLockedDown(t *testing.T) {
	r := newRig(t, e2btest.Options{IgnoreNetwork: true})
	ctx := ctxT(t)

	strict := r.driver(t, nil)
	_, err := strict.Create(ctx, spec())
	require.ErrorContains(t, err, "not restricted to kojo-proxy")
	assert.Empty(t, r.svc.Sandboxes(), "the sandbox that was refused is removed")
	h, err := strict.Health(ctx)
	require.NoError(t, err)
	assert.False(t, h.EgressEnforced)

	// In development the sandbox is handed out, and Health still says so.
	dev := r.driver(t, func(o *Options) { o.AllowOpenEgress = true })
	sb, err := dev.Create(ctx, spec())
	require.NoError(t, err)
	h, err = dev.Health(ctx)
	require.NoError(t, err)
	assert.False(t, h.EgressEnforced, "handing out an open sandbox must not make Health say it is closed")
	require.NoError(t, sb.ApplyPolicy(ctx, sandbox.Policy{}))
	assert.Contains(t, r.logs.String(), "not restricted to kojo-proxy")
	got, _ := r.svc.Sandbox(sb.ID())
	assert.NoFileExists(t, filepath.Join(got.Dir, "etc/resolv.conf"), "a sandbox with a route out keeps its resolver")
}

func TestEgressRulesFollowTheProxy(t *testing.T) {
	r := newRig(t, e2btest.Options{})
	d := r.driver(t, nil)
	ctx := ctxT(t)
	sb, err := d.Create(ctx, spec())
	require.NoError(t, err)
	require.NoError(t, sb.ApplyPolicy(ctx, sandbox.Policy{}))
	assert.Empty(t, calls(r.svc, http.MethodPut, "/sandboxes/*"), "nothing to replace while the proxy stays where it is")

	// The proxy's name now resolves elsewhere, and to two addresses.
	r.setIPs("198.51.100.9", "198.51.100.4")
	require.NoError(t, sb.ApplyPolicy(ctx, sandbox.Policy{}))
	got, _ := r.svc.Sandbox(sb.ID())
	assert.Equal(t, []string{"198.51.100.4", "198.51.100.9"}, got.AllowOut)
	assert.Equal(t, []string{"0.0.0.0/0"}, got.DenyOut)
	res := sh(t, ctx, sb, `printf '%s' "$HTTP_PROXY"`)
	assert.Contains(t, res.Stdout, "@198.51.100.4:3128")

	// A handle from another process picks the current address up as well.
	other, err := r.driver(t, nil).Get(ctx, sb.ID())
	require.NoError(t, err)
	res = sh(t, ctx, other, `printf '%s' "$HTTP_PROXY"`)
	assert.Contains(t, res.Stdout, "@198.51.100.4:3128")
}

func TestACreateWithoutAnAnswerLeavesNoSandbox(t *testing.T) {
	r := newRig(t, e2btest.Options{})
	d := r.driver(t, nil)
	r.svc.LoseAnswer(func(req *http.Request) bool { return req.Method == http.MethodPost && req.URL.Path == "/v2/sandboxes" })
	_, err := d.Create(ctxT(t), spec())
	require.Error(t, err)
	assert.Equal(t, http.StatusBadGateway, statusOf(err))
	assert.Empty(t, r.svc.Sandboxes(), "the sandbox the service created anyway is found by its nonce and removed")
	assert.Len(t, calls(r.svc, http.MethodPost, "/v2/sandboxes"), 1, "a create is never repeated")
}

func TestIdempotentCallsAreRetried(t *testing.T) {
	r := newRig(t, e2btest.Options{})
	d := r.driver(t, nil)
	ctx := ctxT(t)
	sb, err := d.Create(ctx, spec())
	require.NoError(t, err)

	var mu sync.Mutex
	failures := 2
	r.svc.Intercept(func(w http.ResponseWriter, req *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		if req.Method != http.MethodGet || !strings.HasPrefix(req.URL.Path, "/sandboxes/") || failures == 0 {
			return false
		}
		failures--
		w.WriteHeader(http.StatusServiceUnavailable)
		return true
	})
	_, err = d.Get(ctx, sb.ID())
	require.NoError(t, err, "a get survives the service asking twice to come back later")

	failures = 5
	_, err = d.Get(ctx, sb.ID())
	require.Error(t, err)
	assert.NotErrorIs(t, err, sandbox.ErrNotFound, "a service that cannot answer does not mean the sandbox is gone")
}

func TestABrokenStreamIsAnError(t *testing.T) {
	r := newRig(t, e2btest.Options{})
	d := r.driver(t, nil)
	ctx := ctxT(t)
	sb, err := d.Create(ctx, spec())
	require.NoError(t, err)

	// A stream that ends after the start event, without an end event.
	r.svc.Intercept(func(w http.ResponseWriter, req *http.Request) bool {
		if req.URL.Path != "/process.Process/Start" || strings.Contains(req.Header.Get("Authorization"), "cm9vdDo") {
			return false
		}
		w.Header().Set("Content-Type", "application/connect+json")
		_, _ = w.Write(envelope([]byte(`{"event":{"start":{"pid":4194000}}}`)))
		return true
	})
	_, err = sb.Exec(ctx, sandbox.ExecRequest{Script: "true"})
	require.ErrorContains(t, err, "the stream ended before the process did")
	assert.NotErrorIs(t, err, sandbox.ErrNotFound)

	// An error envd reports as the last message of the stream.
	r.svc.Intercept(func(w http.ResponseWriter, req *http.Request) bool {
		if req.URL.Path != "/process.Process/Start" {
			return false
		}
		w.Header().Set("Content-Type", "application/connect+json")
		last := envelope([]byte(`{"error":{"code":"resource_exhausted","message":"too many processes"}}`))
		last[0] = flagEndStream
		_, _ = w.Write(last)
		return true
	})
	_, err = sb.Exec(ctx, sandbox.ExecRequest{Script: "true"})
	require.ErrorContains(t, err, "too many processes")
	assert.Equal(t, "resource_exhausted", rpcCode(err))
}

func TestNothingSecretIsLogged(t *testing.T) {
	r := newRig(t, e2btest.Options{})
	d := r.driver(t, nil)
	ctx := ctxT(t)
	s := spec()
	s.Policy = sandbox.Policy{Credentials: []sandbox.CredentialRef{{Name: "github"}}}
	sb, err := d.Create(ctx, s)
	require.NoError(t, err)
	_, _ = sb.Exec(ctx, sandbox.ExecRequest{Script: "sleep 30", Timeout: 200 * time.Millisecond})
	r.svc.Kill(sb.ID())
	_, _ = sb.Exec(ctx, sandbox.ExecRequest{Script: "true"})
	_ = d.Destroy(ctx, sb.ID())
	_, _ = d.Health(ctx)

	pol, _ := r.proxy.policy(sb.ID())
	logs := r.logs.String()
	require.NotEmpty(t, logs)
	assert.NotContains(t, logs, r.svc.APIKey())
	assert.NotContains(t, logs, "real-secret")
	if pol.Token != "" {
		assert.NotContains(t, logs, pol.Token)
	}
	for _, c := range calls(r.svc, http.MethodPost, "/process.Process/Start") {
		if tok := c.Header.Get("X-Access-Token"); tok != "" {
			assert.NotContains(t, logs, tok)
		}
	}
}
