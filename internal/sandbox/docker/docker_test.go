package docker

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/proxy"
	"github.com/xavidop/kojo/internal/sandbox"
)

// stubProxy is a Controller that records what the driver sends it.
type stubProxy struct {
	endpoint proxy.Endpoint
	sets     []proxy.Policy
	deleted  []string
}

func (s *stubProxy) Set(_ context.Context, p proxy.Policy) error {
	s.sets = append(s.sets, p)
	return nil
}
func (s *stubProxy) Delete(_ context.Context, id string) error {
	s.deleted = append(s.deleted, id)
	return nil
}
func (s *stubProxy) Endpoint(context.Context) (proxy.Endpoint, error) {
	return s.endpoint, nil
}

func TestNewValidatesOptions(t *testing.T) {
	_, err := New(Options{})
	require.ErrorContains(t, err, "Proxy is required")
	_, err = New(Options{Proxy: &stubProxy{}, Network: "--privileged"})
	require.ErrorContains(t, err, "invalid network name")
	_, err = New(Options{Proxy: &stubProxy{}, MaxResources: sandbox.Resources{CPU: "lots"}})
	require.ErrorContains(t, err, `max resources: cpu "lots"`)
	_, err = New(Options{Proxy: &stubProxy{}, MaxResources: sandbox.Resources{Memory: "1Mi"}})
	require.ErrorContains(t, err, "below Docker's 6Mi minimum")

	d, err := New(Options{Proxy: &stubProxy{}})
	require.NoError(t, err)
	assert.Equal(t, "docker", d.Name())
	assert.Equal(t, "docker", d.opts.Binary)
	assert.Equal(t, DefaultRelayImage, d.opts.RelayImage)
	assert.Equal(t, DefaultReadyTimeout, d.opts.ReadyTimeout)
}

func TestResourceFlags(t *testing.T) {
	req, err := parseRequest(sandbox.Resources{CPU: "500m", Memory: "2Gi", Disk: "20Gi"})
	require.NoError(t, err)
	assert.Equal(t, []string{"--cpus", "0.500", "--memory", "2147483648", "--memory-swap", "2147483648"}, req.flags())

	req, err = parseRequest(sandbox.Resources{})
	require.NoError(t, err)
	assert.True(t, req.empty())
	assert.Empty(t, req.flags())

	cpus := map[string]float64{"4": 4, "0.5": 0.5, "1500m": 1.5, " 2 ": 2}
	for in, want := range cpus {
		got, err := parseCPU(in)
		require.NoError(t, err, in)
		assert.InDelta(t, want, got, 1e-9, in)
	}
	mem := map[string]int64{"8Gi": 8 << 30, "512Mi": 512 << 20, "1G": 1e9, "2000M": 2e9, "16777216": 16777216, "1.5Gi": 3 << 29, "1Ti": 1 << 40, "9000Ki": 9000 << 10, "9000k": 9e6}
	for in, want := range mem {
		got, err := parseBytes(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	for _, bad := range []string{"", "abc", "-1", "0", "4 cores", "1Mi", "8Gb"} {
		_, err := parseBytes(bad)
		assert.Error(t, err, "memory %q", bad)
	}
	for _, bad := range []string{"", "abc", "-1", "0", "m"} {
		_, err := parseCPU(bad)
		assert.Error(t, err, "cpu %q", bad)
	}
	_, err = parseRequest(sandbox.Resources{CPU: "lots"})
	require.ErrorContains(t, err, "resources.cpu")
	_, err = parseRequest(sandbox.Resources{Memory: "lots"})
	require.ErrorContains(t, err, "resources.memory")
}

func TestFitToTheDaemon(t *testing.T) {
	daemon := capacity{cpus: 4, memory: 8 << 30}

	// The failure this exists for: a kit that asks for 8 CPUs on a 4-CPU
	// daemon, which docker run refuses.
	got, lowered := request{cpus: 8, memory: 16 << 30}.fit(daemon)
	assert.Equal(t, request{cpus: 4, memory: 8 << 30}, got)
	assert.Equal(t, []string{
		"cpu 8 -> 4 (the Docker daemon has 4 CPUs)",
		"memory 16.0Gi -> 8.0Gi (the Docker daemon has 8.0Gi)",
	}, lowered)

	// What fits is unchanged, the daemon's whole capacity included.
	for _, r := range []request{{cpus: 4, memory: 8 << 30}, {cpus: 0.5, memory: 512 << 20}, {}} {
		got, lowered := r.fit(daemon)
		assert.Equal(t, r, got)
		assert.Empty(t, lowered)
	}
	got, lowered = request{cpus: 1.5}.fit(capacity{cpus: 1, memory: 1 << 30})
	assert.Equal(t, request{cpus: 1}, got)
	assert.Equal(t, []string{"cpu 1.5 -> 1 (the Docker daemon has 1 CPUs)"}, lowered)

	c, err := parseCapacity("10 24104632320")
	require.NoError(t, err)
	assert.Equal(t, capacity{cpus: 10, memory: 24104632320}, c)
	for _, bad := range []string{"", "4", "four 1024", "4 lots", "0 1024", "4 0", "4 1024 extra"} {
		_, err := parseCapacity(bad)
		assert.Error(t, err, bad)
	}
	assert.Equal(t, "512Mi", formatBytes(512<<20))
	assert.Equal(t, "1.5Gi", formatBytes(3<<29))
}

// TestCreateFitsResources runs Create against a stand-in docker CLI that
// reports a 4-CPU, 8Gi daemon and refuses to start the container, and reads
// the docker run line it was given.
func TestCreateFitsResources(t *testing.T) {
	bin, log := fakeDocker(t, `case "$1" in
info) echo "4 8589934592";;
network) echo false;;
run) exit 1;;
esac
exit 0`)
	runLine := func(t *testing.T, max sandbox.Resources, kit sandbox.Resources) (string, string) {
		t.Helper()
		require.NoError(t, os.Remove(log))
		var logs bytes.Buffer
		d, err := New(Options{Proxy: &stubProxy{endpoint: proxy.Endpoint{URL: "http://kojo:3128"}}, Binary: bin, Network: "my-net",
			MaxResources: max, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
		require.NoError(t, err)
		_, err = d.Create(context.Background(), sandbox.SandboxSpec{SessionID: "s1", Skill: "flaky-test-hunt", Image: "alpine:3", Resources: kit})
		require.ErrorContains(t, err, "start sandbox container")
		raw, err := os.ReadFile(log)
		require.NoError(t, err)
		for line := range strings.SplitSeq(string(raw), "\n") {
			if strings.HasPrefix(line, "run ") {
				return line, logs.String()
			}
		}
		t.Fatalf("no docker run in:\n%s", raw)
		return "", ""
	}
	require.NoError(t, os.WriteFile(log, nil, 0o600))

	t.Run("a kit that asks for more than the daemon has gets the daemon's", func(t *testing.T) {
		run, logs := runLine(t, sandbox.Resources{}, sandbox.Resources{CPU: "8", Memory: "16Gi", Disk: "40Gi"})
		assert.Contains(t, run, "--cpus 4.000 --memory 8589934592 --memory-swap 8589934592")
		assert.Contains(t, logs, "docker sandbox resources lowered")
		assert.Contains(t, logs, "cpu 8 -> 4 (the Docker daemon has 4 CPUs)")
	})
	t.Run("max resources come first", func(t *testing.T) {
		run, logs := runLine(t, sandbox.Resources{CPU: "1", Memory: "2Gi"}, sandbox.Resources{CPU: "8", Memory: "16Gi"})
		assert.Contains(t, run, "--cpus 1.000 --memory 2147483648 --memory-swap 2147483648")
		assert.Contains(t, logs, "cpu 8 -> 1 (sandbox.max_resources)")
		assert.NotContains(t, logs, "the Docker daemon has")
	})
	t.Run("a cap above the daemon is lowered to the daemon", func(t *testing.T) {
		run, _ := runLine(t, sandbox.Resources{CPU: "6"}, sandbox.Resources{CPU: "8"})
		assert.Contains(t, run, "--cpus 4.000")
	})
	t.Run("a kit that fits is unchanged and not logged", func(t *testing.T) {
		run, logs := runLine(t, sandbox.Resources{CPU: "2", Memory: "4Gi"}, sandbox.Resources{CPU: "500m", Memory: "1Gi"})
		assert.Contains(t, run, "--cpus 0.500 --memory 1073741824 --memory-swap 1073741824")
		assert.NotContains(t, logs, "resources lowered")
	})
	t.Run("no request, no limit", func(t *testing.T) {
		run, _ := runLine(t, sandbox.Resources{CPU: "1"}, sandbox.Resources{})
		assert.NotContains(t, run, "--cpus")
		assert.NotContains(t, run, "--memory")
	})

	// One driver asks the daemon once.
	require.NoError(t, os.Remove(log))
	d, err := New(Options{Proxy: &stubProxy{endpoint: proxy.Endpoint{URL: "http://kojo:3128"}}, Binary: bin, Network: "my-net"})
	require.NoError(t, err)
	for range 3 {
		_, err = d.Create(context.Background(), sandbox.SandboxSpec{Image: "alpine:3", Resources: sandbox.Resources{CPU: "2"}})
		require.ErrorContains(t, err, "start sandbox container")
	}
	raw, err := os.ReadFile(log)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(raw), "info --format"))
}

func TestCreateWhenTheDaemonCannotSayWhatItHas(t *testing.T) {
	bin, _ := fakeDocker(t, `case "$1" in
info) echo "permission denied" >&2; exit 1;;
network) echo false;;
esac
exit 0`)
	d, err := New(Options{Proxy: &stubProxy{endpoint: proxy.Endpoint{URL: "http://kojo:3128"}}, Binary: bin, Network: "my-net"})
	require.NoError(t, err)
	_, err = d.Create(context.Background(), sandbox.SandboxSpec{Image: "alpine:3", Resources: sandbox.Resources{CPU: "2"}})
	require.ErrorContains(t, err, "read the daemon's CPUs and memory")
	require.ErrorContains(t, err, "permission denied")
}

func TestCredentialVar(t *testing.T) {
	assert.Equal(t, "KOJO_CRED_GITHUB", credentialVar("github"))
	assert.Equal(t, "KOJO_CRED_NPM_REGISTRY_2", credentialVar("npm-registry.2"))
	assert.Equal(t, "KOJO_CRED_A_B", credentialVar("a b"))
}

func TestIsHostAddress(t *testing.T) {
	for _, h := range []string{"127.0.0.1", "localhost", "LOCALHOST", "::1", "0.0.0.0", "::", "host.docker.internal", "gateway.docker.internal", "127.8.9.1"} {
		assert.True(t, isHostAddress(h), h)
	}
	for _, h := range []string{"kojo", "kojo-proxy.kojo.svc", "10.0.0.5", "192.168.1.20", "example.com"} {
		assert.False(t, isHostAddress(h), h)
	}
}

func TestIDsAndNames(t *testing.T) {
	id, token, err := newID()
	require.NoError(t, err)
	assert.Regexp(t, idPattern, id)
	assert.Len(t, token, 48)
	other, otherToken, err := newID()
	require.NoError(t, err)
	assert.NotEqual(t, id, other)
	assert.NotEqual(t, token, otherToken)
	assert.Equal(t, id+"-workspace", volumeName(id))
	assert.Equal(t, "kojo-relay-kojo-sandbox", relayName(DefaultNetwork))

	for _, bad := range []string{"", "kojo-", "kojo-XYZ", "--privileged", "kojo-0123456789abcdef; rm -rf /", "../kojo-0123456789abcdef", "my-own-container"} {
		assert.False(t, idPattern.MatchString(bad), bad)
	}
	assert.Equal(t, "container inspect", verbOf([]string{"container", "inspect", "--format", "x", "id"}))
	assert.Equal(t, "exec", verbOf([]string{"exec", "--workdir", "/w", "id", "true"}))
	assert.True(t, hasWord("bridge kojo-sandbox ", "kojo-sandbox"))
	assert.False(t, hasWord("bridge kojo-sandbox-2 ", "kojo-sandbox"))
}

func TestCLIErrors(t *testing.T) {
	nf := &cliError{verb: "container inspect", code: 1, stderr: "Error response from daemon: No such container: kojo-x\n"}
	assert.True(t, isNotFound(nf))
	assert.Equal(t, "docker container inspect: Error response from daemon: No such container: kojo-x", nf.Error())
	assert.True(t, isNotFound(&cliError{stderr: "Error response from daemon: network kojo-sandbox not found"}))
	assert.True(t, isNotFound(&cliError{stderr: "Error response from daemon: get x: no such volume"}))
	assert.False(t, isNotFound(&cliError{stderr: "permission denied"}))
	assert.False(t, isNotFound(errors.New("No such container")))
	assert.True(t, isConflict(&cliError{stderr: `Conflict. The container name "/x" is already in use by container`}))
	assert.True(t, isConflict(&cliError{stderr: "network with name kojo-sandbox already exists"}))
	assert.Equal(t, "docker rm: exit status 3", (&cliError{verb: "rm", code: 3}).Error())
}

func TestCapBufferKeepsBothEnds(t *testing.T) {
	b := newCapBuffer(200)
	_, _ = b.Write([]byte("HEAD" + strings.Repeat("x", 5000) + "TAIL"))
	got := b.String()
	assert.LessOrEqual(t, len(got), 200)
	assert.True(t, strings.HasPrefix(got, "HEAD"))
	assert.True(t, strings.HasSuffix(got, "TAIL"))
	assert.Contains(t, got, "bytes dropped")
}

// fakeDocker writes a script that stands in for the docker CLI and returns
// its path and the file it logs its arguments to.
func fakeDocker(t *testing.T, body string) (bin, log string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in docker CLI is a shell script")
	}
	dir := t.TempDir()
	bin, log = filepath.Join(dir, "docker"), filepath.Join(dir, "args.log")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '" + log + "'\n" + body + "\n"
	require.NoError(t, os.WriteFile(bin, []byte(script), 0o755))
	return bin, log
}

func TestHealthWithoutDocker(t *testing.T) {
	d, err := New(Options{Proxy: &stubProxy{}, Binary: filepath.Join(t.TempDir(), "no-such-docker")})
	require.NoError(t, err)
	h, err := d.Health(context.Background())
	require.ErrorIs(t, err, sandbox.ErrUnavailable)
	assert.Equal(t, sandbox.IsolationContainer, h.Isolation)
	assert.False(t, h.EgressEnforced)
	assert.Contains(t, h.Detail, "not usable")

	bin, _ := fakeDocker(t, `echo "Cannot connect to the Docker daemon" >&2; exit 1`)
	d, err = New(Options{Proxy: &stubProxy{}, Binary: bin})
	require.NoError(t, err)
	_, err = d.Health(context.Background())
	require.ErrorIs(t, err, sandbox.ErrUnavailable)
	require.ErrorContains(t, err, "Cannot connect")
}

func TestCreateRefusesBeforeTouchingDocker(t *testing.T) {
	bin, log := fakeDocker(t, "exit 1")
	d, err := New(Options{Proxy: &stubProxy{endpoint: proxy.Endpoint{URL: "http://127.0.0.1:3128"}}, Binary: bin})
	require.NoError(t, err)
	ctx := context.Background()

	_, err = d.Create(ctx, sandbox.SandboxSpec{Image: "alpine:3", NeedsDocker: true})
	require.ErrorIs(t, err, sandbox.ErrUnavailable)
	require.ErrorContains(t, err, "privileged")
	_, err = d.Create(ctx, sandbox.SandboxSpec{})
	require.ErrorContains(t, err, "no image")
	_, err = d.Create(ctx, sandbox.SandboxSpec{Image: "alpine:3", Workspace: sandbox.WorkspaceSpec{Path: "relative"}})
	require.ErrorContains(t, err, "workspace path")
	_, err = d.Create(ctx, sandbox.SandboxSpec{Image: "alpine:3", Workspace: sandbox.WorkspaceSpec{Path: "/"}})
	require.ErrorContains(t, err, "workspace path")
	_, err = d.Create(ctx, sandbox.SandboxSpec{Image: "alpine:3", Resources: sandbox.Resources{Memory: "plenty"}})
	require.ErrorContains(t, err, "resources.memory")
	_, err = d.Create(ctx, sandbox.SandboxSpec{Image: "alpine:3", Env: map[string]string{"BAD NAME": "x"}})
	require.ErrorContains(t, err, "environment variable")

	_, statErr := os.Stat(log)
	assert.ErrorIs(t, statErr, os.ErrNotExist, "none of these may have run docker")

	// IDs that are not ours never reach the CLI either.
	for _, id := range []string{"", "--help", "some-container", "kojo-short"} {
		_, err := d.Get(ctx, id)
		require.ErrorIs(t, err, sandbox.ErrNotFound, id)
		require.ErrorIs(t, d.Destroy(ctx, id), sandbox.ErrNotFound, id)
	}
	_, statErr = os.Stat(log)
	assert.ErrorIs(t, statErr, os.ErrNotExist)
}

// An internal network on which Docker gave the host an address (its
// gateway, which a plain docker network create --internal has) lets a
// sandbox reach every service of the host that listens on all interfaces.
// The driver says egress is not enforced there, and why.
func TestInternalNetworkWithAHostAddress(t *testing.T) {
	health := func(t *testing.T, inspect string, network string) sandbox.Health {
		t.Helper()
		bin, _ := fakeDocker(t, `case "$1 $2" in
"version --format") echo 29.0.0;;
"network inspect") printf '`+inspect+`';;
"run --rm") echo "HTTP/1.1 200 OK";;
*) exit 0;;
esac`)
		d, err := New(Options{Proxy: &stubProxy{endpoint: proxy.Endpoint{URL: "http://kojo-proxy:3128"}}, Binary: bin, Network: network})
		require.NoError(t, err)
		h, err := d.Health(context.Background())
		require.NoError(t, err)
		return h
	}

	h := health(t, `true\t[{"Subnet":"172.21.0.0/16","Gateway":"172.21.0.1"}]\n`, "my-net")
	assert.False(t, h.EgressEnforced, "the host is reachable at its address on the network")
	assert.Contains(t, h.Detail, "egress NOT enforced")
	assert.Contains(t, h.Detail, "172.21.0.1")
	assert.Contains(t, h.Detail, "-o com.docker.network.bridge.inhibit_ipv4=true")
	assert.NotContains(t, h.Detail, "docker network rm", "a configured network is the operator's")

	h = health(t, `true\t[{"Subnet":"172.21.0.0/16","Gateway":"172.21.0.1"}]\n`, "")
	assert.False(t, h.EgressEnforced)
	assert.Contains(t, h.Detail, "docker network rm kojo-sandbox", "kōjō's own network can be removed and made again")

	// Docker 29 leaves the gateway out of the JSON; older versions print it
	// empty.
	for _, config := range []string{`[{"Subnet":"172.21.0.0/16"}]`, `[{"Subnet":"172.21.0.0/16","Gateway":""}]`} {
		h = health(t, `true\t`+config+`\n`, "my-net")
		assert.True(t, h.EgressEnforced, h.Detail)
		assert.Contains(t, h.Detail, "egress enforced: internal network \"my-net\", proxy reachable on it at kojo-proxy:3128")
	}
}

// The network the driver creates is internal and gives the host no address.
func TestDefaultNetworkGivesTheHostNoAddress(t *testing.T) {
	dir := t.TempDir()
	created := filepath.Join(dir, "created")
	bin, log := fakeDocker(t, `case "$1 $2" in
"network inspect") if [ -e '`+created+`' ]; then printf 'true\t[{"Subnet":"172.30.0.0/16"}]\n'; else echo "Error response from daemon: network kojo-sandbox not found" >&2; exit 1; fi;;
"network create") : > '`+created+`';;
"run --rm") echo "HTTP/1.1 200 OK";;
*) exit 0;;
esac`)
	d, err := New(Options{Proxy: &stubProxy{endpoint: proxy.Endpoint{URL: "http://kojo-proxy:3128"}}, Binary: bin})
	require.NoError(t, err)
	h, err := d.Health(context.Background())
	require.NoError(t, err)
	assert.True(t, h.EgressEnforced, h.Detail)
	raw, err := os.ReadFile(log)
	require.NoError(t, err)
	assert.Contains(t, string(raw), "network create --internal --opt com.docker.network.bridge.inhibit_ipv4=true --label kojo.managed=true kojo-sandbox")
}

func TestMissingConfiguredNetwork(t *testing.T) {
	bin, _ := fakeDocker(t, `case "$1 $2" in
"network inspect") echo "Error response from daemon: network my-net not found" >&2; exit 1;;
"version --format") echo 29.0.0;;
*) exit 1;;
esac`)
	d, err := New(Options{Proxy: &stubProxy{endpoint: proxy.Endpoint{URL: "http://kojo:3128"}}, Binary: bin, Network: "my-net"})
	require.NoError(t, err)
	_, err = d.Create(context.Background(), sandbox.SandboxSpec{Image: "alpine:3"})
	require.ErrorContains(t, err, `network "my-net" does not exist`)

	// Health still answers, and does not claim enforcement it cannot see.
	h, err := d.Health(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "29.0.0", h.Version)
	assert.False(t, h.EgressEnforced)
	assert.Contains(t, h.Detail, "egress is not set up")
}

func TestBadProxyEndpoint(t *testing.T) {
	bin, _ := fakeDocker(t, "exit 1")
	for _, endpoint := range []string{"", "kojo:3128", "https://kojo:3128", "http://"} {
		d, err := New(Options{Proxy: &stubProxy{endpoint: proxy.Endpoint{URL: endpoint}}, Binary: bin})
		require.NoError(t, err)
		_, err = d.Create(context.Background(), sandbox.SandboxSpec{Image: "alpine:3"})
		require.ErrorContains(t, err, "proxy endpoint", endpoint)
	}
}
