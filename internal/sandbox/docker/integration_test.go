//go:build integration

package docker_test

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/proxy"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/sandbox/docker"
	"github.com/xavidop/kojo/test/conformance"
)

// nonRootImage is an image whose default user is not root.
const nonRootImage = "curlimages/curl:8.14.1"

// env is one driver on one network with an in-process proxy.
type env struct {
	t       *testing.T
	bin     string
	network string
	le      *conformance.LocalEgress
	d       *docker.Driver
}

// setup builds a driver. With a network name it uses that network; with ""
// it makes one for the test, internal or not.
func setup(t *testing.T, network string, internal bool, le conformance.LocalEgressOptions) *env {
	t.Helper()
	bin := conformance.RequireDocker(t)
	if network == "" {
		network = conformance.NewDockerNetwork(t, bin, internal)
	}
	if le.Listen == "" {
		le.Listen = conformance.DockerListenHost()
	}
	if le.DirectHosts == nil {
		le.DirectHosts = conformance.DockerHostNames(t, bin)
	}
	e := &env{t: t, bin: bin, network: network, le: conformance.NewLocalEgress(t, le)}
	e.d = e.driver()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		assert.NoError(t, e.d.Teardown(ctx))
	})
	return e
}

func (e *env) driver() *docker.Driver {
	e.t.Helper()
	d, err := docker.New(docker.Options{Binary: e.bin, Network: e.network, Proxy: e.le.Proxy, Credentials: e.le.Credentials})
	require.NoError(e.t, err)
	return d
}

func (e *env) create(spec sandbox.SandboxSpec) sandbox.Sandbox {
	e.t.Helper()
	if spec.Image == "" {
		spec.Image = conformance.DockerImage()
	}
	if spec.TTL == 0 {
		spec.TTL = time.Hour
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	sb, err := e.d.Create(ctx, spec)
	require.NoError(e.t, err)
	e.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := e.d.Destroy(ctx, sb.ID()); err != nil && !errors.Is(err, sandbox.ErrNotFound) {
			e.t.Errorf("cleanup: %v", err)
		}
	})
	return sb
}

func (e *env) docker(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, e.bin, args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (e *env) mustDocker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := e.docker(args...)
	require.NoError(t, err, "docker %v: %s", args, out)
	return out
}

func sh(t *testing.T, sb sandbox.Sandbox, script string) sandbox.ExecResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	res, err := sb.Exec(ctx, sandbox.ExecRequest{Script: script, Timeout: time.Minute})
	require.NoError(t, err)
	return res
}

func credentialPolicy(e *env) sandbox.Policy {
	return sandbox.Policy{EgressAllow: []string{e.le.Egress.AllowedEntry()}, Credentials: []sandbox.CredentialRef{e.le.Egress.Credential}}
}

// kojo serve on the developer's host: an internal network and a relay.
func TestRelayTopology(t *testing.T) {
	e := setup(t, "", true, conformance.LocalEgressOptions{})
	ctx := context.Background()

	h, err := e.d.Health(ctx)
	require.NoError(t, err)
	assert.Equal(t, sandbox.IsolationContainer, h.Isolation)
	assert.False(t, h.Isolation.Secure(), "plain containers are never acceptable outside dev mode")
	assert.True(t, h.EgressEnforced, h.Detail)
	assert.False(t, h.Docker)
	assert.NotEmpty(t, h.Version)
	assert.Contains(t, h.Detail, "relay container kojo-relay-"+e.network)
	assert.Contains(t, h.Detail, "host.docker.internal")

	relay := "kojo-relay-" + e.network
	nets := e.mustDocker(t, "container", "inspect", "--format", "{{range $k, $v := .NetworkSettings.Networks}}{{$k}} {{end}}", relay)
	assert.ElementsMatch(t, []string{"bridge", e.network}, strings.Fields(nets), "the relay bridges the sandbox network and the default one")
	bounds := e.mustDocker(t, "container", "inspect", "--format", "{{.HostConfig.PidsLimit}} {{.HostConfig.Memory}} {{json .Args}}", relay)
	assert.True(t, strings.HasPrefix(strings.TrimSpace(bounds), "1040 268435456 "), "the relay's processes and memory are bounded: %s", bounds)
	assert.Contains(t, bounds, "max-children=1024", "socat stops accepting at the bound instead of failing a fork")

	sb := e.create(sandbox.SandboxSpec{
		SessionID: "sess-42", Skill: "fix-bug",
		Resources: sandbox.Resources{CPU: "500m", Memory: "256Mi", Disk: "1Gi"},
		Env:       map[string]string{"FROM_SPEC": "yes"},
		Policy:    credentialPolicy(e),
	})

	t.Run("labels_and_limits", func(t *testing.T) {
		var info struct {
			Config struct {
				Labels map[string]string
				Env    []string
			}
			HostConfig struct {
				NanoCpus    int64
				Memory      int64
				PidsLimit   int64
				CapDrop     []string
				SecurityOpt []string
				Privileged  bool
				Init        bool
			}
			NetworkSettings struct{ Networks map[string]json.RawMessage }
			Mounts          []struct{ Type, Name, Destination string }
		}
		require.NoError(t, json.Unmarshal([]byte(e.mustDocker(t, "container", "inspect", "--format", "{{json .}}", sb.ID())), &info))
		assert.Equal(t, sb.ID(), info.Config.Labels[docker.LabelSandbox])
		assert.Equal(t, "sess-42", info.Config.Labels[docker.LabelSession])
		assert.Equal(t, "fix-bug", info.Config.Labels[docker.LabelSkill])
		assert.Equal(t, "/workspace", info.Config.Labels[docker.LabelWorkspace])
		expires, err := time.Parse(time.RFC3339, info.Config.Labels[docker.LabelExpires])
		require.NoError(t, err, "kojo.expires is RFC 3339")
		assert.WithinDuration(t, time.Now().Add(time.Hour), expires, 2*time.Minute)
		assert.Equal(t, int64(500_000_000), info.HostConfig.NanoCpus)
		assert.Equal(t, int64(256<<20), info.HostConfig.Memory)
		assert.Equal(t, int64(4096), info.HostConfig.PidsLimit)
		assert.Contains(t, strings.Join(info.HostConfig.CapDrop, " "), "NET_RAW")
		assert.Contains(t, info.HostConfig.SecurityOpt, "no-new-privileges")
		assert.False(t, info.HostConfig.Privileged)
		assert.Len(t, info.NetworkSettings.Networks, 1, "a sandbox is attached to the sandbox network only")
		assert.Contains(t, info.NetworkSettings.Networks, e.network)
		require.Len(t, info.Mounts, 1)
		assert.Equal(t, "volume", info.Mounts[0].Type)
		assert.Equal(t, sb.ID()+"-workspace", info.Mounts[0].Name)
		assert.Equal(t, "/workspace", info.Mounts[0].Destination)
	})

	t.Run("secret_never_reaches_docker", func(t *testing.T) {
		secret := e.le.Egress.Secret
		for _, args := range [][]string{
			{"container", "inspect", sb.ID()},
			{"volume", "inspect", sb.ID() + "-workspace"},
			{"container", "inspect", relay},
			{"logs", sb.ID()},
			{"top", sb.ID(), "-eo", "pid,args"},
		} {
			assert.NotContains(t, e.mustDocker(t, args...), secret, "docker %v shows the credential", args)
		}
		diff := e.mustDocker(t, "diff", sb.ID())
		assert.Contains(t, diff, "/etc/kojo", "the driver writes its CA bundle there, and nothing else")
		res := sh(t, sb, "cat /etc/kojo/* | grep -c 'BEGIN CERTIFICATE'; ls /etc/kojo")
		assert.Equal(t, 0, res.ExitCode)
		assert.NotContains(t, res.Stdout, "PRIVATE KEY")
	})

	t.Run("exec_environment", func(t *testing.T) {
		res := sh(t, sb, `printf '%s\n' "$HTTP_PROXY" "$HTTPS_PROXY" "$http_proxy" "$https_proxy" "[$NO_PROXY]" "[$no_proxy]" "$SSL_CERT_FILE" "$GIT_SSL_CAINFO" "$CURL_CA_BUNDLE" "$REQUESTS_CA_BUNDLE" "$NODE_EXTRA_CA_CERTS" "$KOJO_CRED_CONFORMANCE" "$FROM_SPEC" "$KOJO_SANDBOX_ID" "$GIT_HTTP_PROXY_AUTHMETHOD"`)
		require.Equal(t, 0, res.ExitCode, res.Stderr)
		lines := strings.Split(strings.TrimSpace(res.Stdout), "\n")
		require.Len(t, lines, 15)
		for _, proxyURL := range lines[:4] {
			assert.True(t, strings.HasPrefix(proxyURL, "http://"+sb.ID()+":"), "the proxy URL carries the sandbox ID: %s", proxyURL)
			assert.True(t, strings.HasSuffix(proxyURL, "@kojo-relay:3128"), "sandboxes address the relay: %s", proxyURL)
		}
		assert.Equal(t, []string{"[]", "[]"}, lines[4:6], "nothing bypasses the proxy")
		for _, ca := range lines[6:11] {
			assert.Equal(t, docker.CABundlePath, ca)
		}
		assert.Equal(t, e.le.Egress.Placeholder, lines[11], "the placeholder, never the secret")
		assert.Equal(t, "yes", lines[12])
		assert.Equal(t, sb.ID(), lines[13])
		assert.Equal(t, "basic", lines[14], "git sends the proxy credentials with its first request")
	})

	t.Run("ca_bundle", func(t *testing.T) {
		ep, err := e.le.Proxy.Endpoint(ctx)
		require.NoError(t, err)
		res := sh(t, sb, "cat "+docker.CABundlePath)
		require.Equal(t, 0, res.ExitCode)
		body := func(pem string) string {
			lines := strings.Split(strings.TrimSpace(pem), "\n")
			return lines[1]
		}
		assert.Contains(t, res.Stdout, body(string(ep.CACertPEM)), "the bundle holds the proxy CA")
		res = sh(t, sb, "grep -c 'BEGIN CERTIFICATE' "+docker.CABundlePath)
		assert.NotEqual(t, "1", strings.TrimSpace(res.Stdout), "the bundle holds the system roots as well")
		// The image's own trust store is not modified.
		res = sh(t, sb, "grep -c 'kojo' /etc/ssl/certs/ca-certificates.crt; true")
		assert.Equal(t, "0", strings.TrimSpace(res.Stdout))
	})

	t.Run("credential_through_proxy", func(t *testing.T) {
		res := sh(t, sb, `curl -sS -m 20 -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $KOJO_CRED_CONFORMANCE" `+e.le.Egress.AllowedURL+"/relay/placeholder")
		require.Equal(t, "200", res.Stdout, res.Stderr)
		got, ok := e.le.Received("/relay/placeholder")
		require.True(t, ok)
		assert.Equal(t, "Bearer "+e.le.Egress.Secret, got)
	})

	t.Run("no_way_around_the_proxy", func(t *testing.T) {
		for _, direct := range e.le.Egress.DirectURLs {
			res := sh(t, sb, "curl -sS -k -m 6 --noproxy '*' -o /dev/null "+direct+"/relay/direct")
			assert.NotEqual(t, 0, res.ExitCode, "direct connection to %s", direct)
		}
		_, ok := e.le.Received("/relay/direct")
		assert.False(t, ok)
		res := sh(t, sb, "curl -sS -m 6 --noproxy '*' -o /dev/null http://1.1.1.1/")
		assert.NotEqual(t, 0, res.ExitCode, "an internal network has no route to the internet")
		res = sh(t, sb, "nslookup -timeout=3 example.com >/dev/null 2>&1")
		assert.NotEqual(t, 0, res.ExitCode, "an internal network resolves no external names, so DNS is no way out either")
		// The relay forwards to the proxy and to nothing else: asking it for
		// anything without a policy is refused by the proxy.
		res = sh(t, sb, "curl -sS -m 6 -o /dev/null -w '%{http_code}' -x http://kojo-relay:3128 http://example.com/")
		assert.Equal(t, "407", res.Stdout)
	})

	t.Run("exec_edge_cases", func(t *testing.T) {
		res, err := sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"kojo-no-such-binary"}})
		require.NoError(t, err, "a missing binary is the command's failure")
		assert.Equal(t, 127, res.ExitCode)
		assert.Empty(t, res.Stdout)
		assert.Contains(t, res.Stderr, "executable file not found")

		_, err = sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"true"}, Dir: "/workspace/no/such/dir"})
		require.Error(t, err, "a working directory that does not exist means the command could not be run")

		_, err = sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"true"}, Env: map[string]string{"BAD=NAME": "x"}})
		require.ErrorContains(t, err, "environment variable")

		cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		start := time.Now()
		_, err = sb.Exec(cctx, sandbox.ExecRequest{Script: "echo $$ > canceled.pid; exec sleep 600"})
		require.ErrorIs(t, err, context.DeadlineExceeded, "the caller's deadline is an error, not a timeout result")
		assert.Less(t, time.Since(start), 30*time.Second)
		res = sh(t, sb, `kill -0 "$(cat canceled.pid)" 2>/dev/null && echo alive; true`)
		assert.Empty(t, res.Stdout, "a canceled command is killed inside the container too")

		// A child that left the command's session is found by its
		// environment and killed with the rest.
		got, err := sb.Exec(ctx, sandbox.ExecRequest{
			Script:  "setsid sleep 600 &\necho $! > detached.pid\nsleep 600 &\necho $! > child.pid\nwait",
			Timeout: 2 * time.Second,
		})
		require.NoError(t, err)
		assert.True(t, got.TimedOut)
		assert.Equal(t, 124, got.ExitCode)
		res = sh(t, sb, `for f in detached.pid child.pid; do kill -0 "$(cat $f)" 2>/dev/null && echo "$f alive"; done; true`)
		assert.Empty(t, res.Stdout)
		res = sh(t, sb, "echo fine")
		assert.Equal(t, "fine\n", res.Stdout, "the kill touched nothing else")

		// Files copied in belong to the image's user, whatever the archive
		// says: git refuses a repository owned by someone else.
		require.NoError(t, sb.CopyIn(ctx, "owned", tarOne(t, "f.txt", "x")))
		res = sh(t, sb, "stat -c '%u' owned/f.txt")
		assert.Equal(t, "0", strings.TrimSpace(res.Stdout))
	})

	t.Run("restart_and_get", func(t *testing.T) {
		require.Equal(t, 0, sh(t, sb, "printf kept > survives.txt").ExitCode)
		e.mustDocker(t, "kill", sb.ID())
		// A new driver instance finds the stopped container and starts it.
		again, err := e.driver().Get(ctx, sb.ID())
		require.NoError(t, err)
		res := sh(t, again, "cat survives.txt")
		assert.Equal(t, "kept", res.Stdout, "the workspace volume outlives the container's process")
		// The CA bundle lives in the container's own layer and is still there.
		res = sh(t, again, "test -s "+docker.CABundlePath)
		assert.Equal(t, 0, res.ExitCode)
	})

	t.Run("destroy_removes_everything", func(t *testing.T) {
		victim := e.create(sandbox.SandboxSpec{})
		require.NoError(t, e.d.Destroy(ctx, victim.ID()))
		_, err := e.docker("container", "inspect", victim.ID())
		require.Error(t, err)
		_, err = e.docker("volume", "inspect", victim.ID()+"-workspace")
		require.Error(t, err)
		_, err = victim.Exec(ctx, sandbox.ExecRequest{Command: []string{"true"}})
		require.ErrorIs(t, err, sandbox.ErrNotFound)
		require.ErrorIs(t, victim.ApplyPolicy(ctx, sandbox.Policy{}), sandbox.ErrNotFound)
		require.ErrorIs(t, victim.CopyIn(ctx, "x", tarOne(t, "f", "x")), sandbox.ErrNotFound)
		_, err = victim.CopyOut(ctx, ".")
		require.ErrorIs(t, err, sandbox.ErrNotFound)
	})

	t.Run("reap", func(t *testing.T) {
		short := e.create(sandbox.SandboxSpec{TTL: time.Second})
		// A volume whose container is already gone is reaped as well.
		orphan := e.create(sandbox.SandboxSpec{TTL: time.Second})
		e.mustDocker(t, "rm", "--force", orphan.ID())
		time.Sleep(2500 * time.Millisecond)
		reaped, err := e.driver().Reap(ctx)
		require.NoError(t, err)
		assert.Contains(t, reaped, short.ID())
		assert.Contains(t, reaped, orphan.ID())
		assert.NotContains(t, reaped, sb.ID())
		_, err = e.docker("volume", "inspect", orphan.ID()+"-workspace")
		require.Error(t, err)
		_, err = e.d.Get(ctx, sb.ID())
		require.NoError(t, err)
	})

	t.Run("relay_is_repaired", func(t *testing.T) {
		e.mustDocker(t, "rm", "--force", relay)
		fresh := e.create(sandbox.SandboxSpec{Policy: sandbox.Policy{EgressAllow: []string{e.le.Egress.AllowedEntry()}}})
		res := sh(t, fresh, "curl -sS -k -m 20 -o /dev/null -w '%{http_code}' "+e.le.Egress.AllowedURL+"/relay/repaired")
		assert.Equal(t, "200", res.Stdout, res.Stderr)
	})

	t.Run("image_with_another_user", func(t *testing.T) {
		// curlimages/curl runs as uid 100. The workspace must be its own, and
		// the driver's root-only steps (CA install, kill) must still work.
		other := e.create(sandbox.SandboxSpec{Image: nonRootImage, Policy: credentialPolicy(e)})
		res := sh(t, other, "id -u; touch mine.txt && stat -c '%u' . mine.txt")
		require.Equal(t, 0, res.ExitCode, res.Stderr)
		lines := strings.Fields(res.Stdout)
		require.Len(t, lines, 3)
		assert.NotEqual(t, "0", lines[0], "the image's user is not root")
		assert.Equal(t, []string{lines[0], lines[0]}, lines[1:], "the workspace and its files belong to the image's user")

		require.NoError(t, other.CopyIn(ctx, "in", tarOne(t, "f.txt", "copied")))
		res = sh(t, other, "cat in/f.txt && echo ' more' >> in/f.txt && stat -c '%u' in/f.txt")
		assert.Equal(t, "copied"+lines[0]+"\n", res.Stdout, res.Stderr)

		res = sh(t, other, `curl -sS -m 20 -o /dev/null -w '%{http_code}' `+e.le.Egress.AllowedURL+"/relay/non-root")
		assert.Equal(t, "200", res.Stdout, res.Stderr)
		res = sh(t, other, "test -w "+docker.CABundlePath+" && echo writable; true")
		assert.Empty(t, res.Stdout, "the image's user cannot change the CA bundle")

		tctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		got, err := other.Exec(tctx, sandbox.ExecRequest{Script: "echo $$ > t.pid; exec sleep 600", Timeout: 2 * time.Second})
		require.NoError(t, err)
		assert.True(t, got.TimedOut)
		res = sh(t, other, `kill -0 "$(cat t.pid)" 2>/dev/null && echo alive; true`)
		assert.Empty(t, res.Stdout)
	})

	t.Run("needs_docker", func(t *testing.T) {
		_, err := e.d.Create(ctx, sandbox.SandboxSpec{Image: conformance.DockerImage(), NeedsDocker: true})
		require.ErrorIs(t, err, sandbox.ErrUnavailable)
	})

	t.Run("policy_without_credential_source", func(t *testing.T) {
		d, err := docker.New(docker.Options{Binary: e.bin, Network: e.network, Proxy: e.le.Proxy})
		require.NoError(t, err)
		before := e.mustDocker(t, "ps", "--all", "--quiet", "--no-trunc", "--filter", "network="+e.network)
		volumes := e.mustDocker(t, "volume", "ls", "--quiet", "--filter", "label="+docker.LabelNetwork+"="+e.network)
		_, err = d.Create(ctx, sandbox.SandboxSpec{Image: conformance.DockerImage(), Policy: credentialPolicy(e), TTL: time.Minute})
		require.ErrorContains(t, err, "no credential source")
		// The failed Create left nothing behind.
		assert.Equal(t, before, e.mustDocker(t, "ps", "--all", "--quiet", "--no-trunc", "--filter", "network="+e.network))
		assert.Equal(t, volumes, e.mustDocker(t, "volume", "ls", "--quiet", "--filter", "label="+docker.LabelNetwork+"="+e.network))
	})
}

// docker compose: the proxy is attached to the sandbox network under a
// service name, and the driver needs no relay. A container that forwards to
// the test's proxy stands in for the kojo container.
func TestDirectTopology(t *testing.T) {
	bin := conformance.RequireDocker(t)
	network := conformance.NewDockerNetwork(t, bin, true)
	service := "kojo-compose-" + strings.TrimPrefix(network, "kojo-test-")
	e := setup(t, network, true, conformance.LocalEgressOptions{AdvertiseHost: service})

	ep, err := e.le.Proxy.Endpoint(context.Background())
	require.NoError(t, err)
	port := ep.URL[strings.LastIndex(ep.URL, ":")+1:]
	e.mustDocker(t, "create", "--name", service, "--network", "bridge", "--add-host", "host.docker.internal:host-gateway",
		docker.DefaultRelayImage, "TCP-LISTEN:"+port+",fork,reuseaddr", "TCP:host.docker.internal:"+port)
	t.Cleanup(func() { _, _ = e.docker("rm", "--force", service) })
	e.mustDocker(t, "network", "connect", network, service)
	e.mustDocker(t, "start", service)

	h, err := e.d.Health(context.Background())
	require.NoError(t, err)
	assert.True(t, h.EgressEnforced, h.Detail)
	assert.Contains(t, h.Detail, "proxy reachable on it at "+service+":"+port)
	_, err = e.docker("container", "inspect", "kojo-relay-"+network)
	require.Error(t, err, "no relay is started when the proxy is on the sandbox network")

	sb := e.create(sandbox.SandboxSpec{Policy: credentialPolicy(e)})
	res := sh(t, sb, `printf '%s' "$HTTPS_PROXY"`)
	assert.True(t, strings.HasSuffix(res.Stdout, "@"+service+":"+port), "sandboxes address the proxy by its service name: %s", res.Stdout)

	res = sh(t, sb, "curl -sS -m 20 -o /dev/null -w '%{http_code}' "+e.le.Egress.AllowedURL+"/compose/allowed")
	require.Equal(t, "200", res.Stdout, res.Stderr)
	got, ok := e.le.Received("/compose/allowed")
	require.True(t, ok)
	assert.Equal(t, "Bearer "+e.le.Egress.Secret, got)

	res = sh(t, sb, "curl -sS -k -m 20 -o /dev/null -w '%{http_code}' "+e.le.Egress.DeniedURL+"/compose/denied")
	assert.NotEqual(t, "200", res.Stdout)
	_, ok = e.le.Received("/compose/denied")
	assert.False(t, ok)

	for _, direct := range e.le.Egress.DirectURLs {
		res := sh(t, sb, "curl -sS -k -m 6 --noproxy '*' -o /dev/null "+direct+"/compose/direct")
		assert.NotEqual(t, 0, res.ExitCode, "direct connection to %s", direct)
	}
	_, ok = e.le.Received("/compose/direct")
	assert.False(t, ok)
}

// A configured network that is not internal: everything works, and the
// driver says that nothing is enforced.
func TestUnenforcedNetwork(t *testing.T) {
	e := setup(t, "", false, conformance.LocalEgressOptions{})
	h, err := e.d.Health(context.Background())
	require.NoError(t, err)
	assert.False(t, h.EgressEnforced, "a network with a route out must not be reported as enforced")
	assert.Contains(t, h.Detail, "is not internal")
	assert.Contains(t, h.Detail, "advisory")
	_, err = e.docker("container", "inspect", "kojo-relay-"+e.network)
	require.Error(t, err, "no relay on a network that reaches the host by itself")

	sb := e.create(sandbox.SandboxSpec{Policy: credentialPolicy(e)})
	res := sh(t, sb, "curl -sS -m 20 -o /dev/null -w '%{http_code}' "+e.le.Egress.AllowedURL+"/open/allowed")
	require.Equal(t, "200", res.Stdout, res.Stderr)
	got, ok := e.le.Received("/open/allowed")
	require.True(t, ok)
	assert.Equal(t, "Bearer "+e.le.Egress.Secret, got, "the proxy still injects")

	// And this is why EgressEnforced is false: the direct route works.
	res = sh(t, sb, "curl -sS -m 10 --noproxy '*' -o /dev/null -w '%{http_code}' "+e.le.Egress.DirectURLs[0]+"/open/direct")
	assert.Equal(t, "200", res.Stdout, res.Stderr)
	got, ok = e.le.Received("/open/direct")
	require.True(t, ok)
	assert.Empty(t, got, "a request around the proxy carries no credential")
}

// With no network configured the driver creates kojo-sandbox as an internal
// network. The test leaves a developer's own kojo-sandbox alone.
func TestDefaultNetworkIsCreatedInternal(t *testing.T) {
	bin := conformance.RequireDocker(t)
	if err := exec.Command(bin, "network", "inspect", docker.DefaultNetwork).Run(); err == nil {
		t.Skipf("the network %s already exists on this machine and may be in use; not touching it", docker.DefaultNetwork)
	}
	le := conformance.NewLocalEgress(t, conformance.LocalEgressOptions{Listen: conformance.DockerListenHost()})
	d, err := docker.New(docker.Options{Binary: bin, Proxy: le.Proxy})
	require.NoError(t, err)
	ctx := context.Background()
	t.Cleanup(func() {
		assert.NoError(t, d.Teardown(context.Background()))
		assert.Error(t, exec.Command(bin, "network", "inspect", docker.DefaultNetwork).Run(), "Teardown removes the network the driver created")
		assert.Error(t, exec.Command(bin, "container", "inspect", "kojo-relay-"+docker.DefaultNetwork).Run(), "and the relay")
	})

	h, err := d.Health(ctx)
	require.NoError(t, err)
	assert.True(t, h.EgressEnforced, h.Detail)
	out, err := exec.Command(bin, "network", "inspect", "--format", "{{.Internal}}", docker.DefaultNetwork).Output()
	require.NoError(t, err)
	assert.Equal(t, "true", strings.TrimSpace(string(out)))
	out, err = exec.Command(bin, "network", "inspect", "--format", "{{json .IPAM.Config}}", docker.DefaultNetwork).Output()
	require.NoError(t, err)
	assert.NotRegexp(t, `"Gateway":"[^"]`, string(out), "the host has no address on the sandbox network")

	sb, err := d.Create(ctx, sandbox.SandboxSpec{Image: conformance.DockerImage(), TTL: time.Hour, Policy: sandbox.Policy{EgressAllow: []string{le.Egress.AllowedEntry()}}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Destroy(context.Background(), sb.ID()) })
	res := sh(t, sb, "curl -sS -k -m 20 -o /dev/null -w '%{http_code}' "+le.Egress.AllowedURL+"/default/allowed")
	assert.Equal(t, "200", res.Stdout, res.Stderr)
	require.NoError(t, d.Destroy(ctx, sb.ID()))
}

// A proxy that goes away: the driver reports it instead of pretending.
func TestProxyNotReachable(t *testing.T) {
	bin := conformance.RequireDocker(t)
	network := conformance.NewDockerNetwork(t, bin, true)
	d, err := docker.New(docker.Options{Binary: bin, Network: network, Proxy: deadProxy{}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Teardown(context.Background()) })
	if testing.Short() {
		t.Skip("waits 20s for a proxy that never answers")
	}
	h, err := d.Health(context.Background())
	require.NoError(t, err)
	assert.False(t, h.EgressEnforced)
	assert.Contains(t, h.Detail, "egress is not set up")
	assert.Contains(t, h.Detail, "does not answer")
}

// deadProxy advertises an address nothing listens on.
type deadProxy struct{}

func (deadProxy) Set(context.Context, proxy.Policy) error { return nil }
func (deadProxy) Delete(context.Context, string) error    { return nil }
func (deadProxy) Endpoint(context.Context) (proxy.Endpoint, error) {
	return proxy.Endpoint{URL: "http://127.0.0.1:1", CACertPEM: []byte("x")}, nil
}
