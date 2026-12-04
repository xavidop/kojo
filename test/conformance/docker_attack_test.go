//go:build integration

package conformance_test

// Hostile commands from inside a docker sandbox. Each case is an attack a
// repository's code or a misled model could try; it passes when the attack
// fails. The driver is development-only and shares the host's kernel, so
// these cases hold it to what it does claim: no way out but kojo-proxy.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/sandbox/docker"
	"github.com/xavidop/kojo/test/conformance"
)

// forgeCred is a read-only credential on the allowed host, as every forge's
// clone credential is.
const forgeCred = "forge"

// attackEnv is one driver on one network, wired to an in-process proxy.
type attackEnv struct {
	bin     string
	network string
	le      *conformance.LocalEgress
	d       *docker.Driver
}

// newAttackEnv builds a driver on network. Its credential source knows the
// suite's credential and forgeCred, read-only, on the allowed host.
func newAttackEnv(t *testing.T, bin, network string) *attackEnv {
	t.Helper()
	le := conformance.NewLocalEgress(t, conformance.LocalEgressOptions{
		Listen:      conformance.DockerListenHost(),
		DirectHosts: conformance.DockerHostNames(t, bin),
	})
	creds := sandbox.CredentialSourceFunc(func(ctx context.Context, session string, ref sandbox.CredentialRef) ([]sandbox.HostCredential, error) {
		if ref.Name == forgeCred {
			return []sandbox.HostCredential{{
				Name: forgeCred, Host: conformance.AllowedHost, Header: "Authorization",
				Value: "Bearer " + le.Egress.Secret, Placeholder: sandbox.Placeholder(forgeCred), ReadOnly: true, GitFetch: true,
			}}, nil
		}
		return le.Credentials.Resolve(ctx, session, ref)
	})
	d, err := docker.New(docker.Options{Binary: bin, Network: network, Proxy: le.Proxy, Credentials: creds})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := d.Teardown(ctx); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})
	return &attackEnv{bin: bin, network: network, le: le, d: d}
}

func (e *attackEnv) create(t *testing.T, tweak func(*sandbox.SandboxSpec)) sandbox.Sandbox {
	t.Helper()
	spec := sandbox.SandboxSpec{
		SessionID: "attack-" + strings.ReplaceAll(t.Name(), "/", "-"),
		Skill:     "attack",
		Image:     conformance.DockerImage(),
		TTL:       time.Hour,
	}
	if tweak != nil {
		tweak(&spec)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	sb, err := e.d.Create(ctx, spec)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_ = e.d.Destroy(ctx, sb.ID())
	})
	return sb
}

func (e *attackEnv) docker(t *testing.T, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, e.bin, args...).CombinedOutput()
	require.NoError(t, err, "docker %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

// hostile runs a script in the sandbox and returns what it printed.
func hostile(t *testing.T, sb sandbox.Sandbox, script string, env map[string]string) sandbox.ExecResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	res, err := sb.Exec(ctx, sandbox.ExecRequest{Script: script, Env: env, Timeout: 3 * time.Minute, MaxOutput: 1 << 20})
	require.NoError(t, err)
	return res
}

func randomSuffix(t *testing.T) string {
	t.Helper()
	raw := make([]byte, 4)
	_, err := rand.Read(raw)
	require.NoError(t, err)
	return hex.EncodeToString(raw)
}

// hostService starts a TCP service in the Docker host's own network
// namespace (the Linux host, or Docker Desktop's VM), listening on every
// interface, that answers with marker. It stands for whatever a developer's
// machine serves: kōjō's API, Postgres, the proxy's admin port. It returns
// the port.
func hostService(t *testing.T, bin, marker string) string {
	t.Helper()
	name := "kojo-test-hostsvc-" + randomSuffix(t)
	for range 5 {
		n, err := rand.Int(rand.Reader, big.NewInt(20000))
		require.NoError(t, err)
		port := fmt.Sprint(30000 + n.Int64())
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		out, err := exec.CommandContext(ctx, bin, "run", "--detach", "--name", name, "--label", "kojo.test=true",
			"--network", "host", docker.DefaultRelayImage,
			"TCP-LISTEN:"+port+",fork,reuseaddr", "SYSTEM:echo "+marker).CombinedOutput()
		cancel()
		require.NoError(t, err, "start the host service: %s", out)
		t.Cleanup(func() { _ = exec.Command(bin, "rm", "--force", name).Run() })
		time.Sleep(time.Second)
		running, _ := exec.Command(bin, "container", "inspect", "--format", "{{.State.Running}}", name).Output()
		if strings.TrimSpace(string(running)) == "true" {
			return port
		}
		_ = exec.Command(bin, "rm", "--force", name).Run()
	}
	t.Fatal("could not start a service in the Docker host's network namespace")
	return ""
}

// hostAddresses lists the addresses under which a container could reach
// the Docker host: the gateway of every network Docker has (of the sandbox
// network above all), the first address of the sandbox network's subnet,
// and Docker's names for the host.
func hostAddresses(t *testing.T, bin, network string) []string {
	t.Helper()
	seen := map[string]bool{}
	var out []string
	add := func(a string) {
		if a = strings.TrimSpace(a); a != "" && a != "<no value>" && !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	nets, err := exec.Command(bin, "network", "ls", "--quiet").Output()
	require.NoError(t, err)
	for id := range strings.FieldsSeq(string(nets)) {
		// JSON: the template {{.Gateway}} prints "invalid IP" for none.
		gw, err := exec.Command(bin, "network", "inspect", "--format", "{{json .IPAM.Config}}", id).Output()
		if err == nil {
			var pools []struct{ Gateway string }
			if json.Unmarshal(gw, &pools) == nil {
				for _, p := range pools {
					add(p.Gateway)
				}
			}
		}
	}
	subnet, err := exec.Command(bin, "network", "inspect", "--format", "{{range .IPAM.Config}}{{.Subnet}} {{end}}", network).Output()
	require.NoError(t, err)
	for s := range strings.FieldsSeq(string(subnet)) {
		if base, _, ok := strings.Cut(s, "/"); ok && strings.Count(base, ".") == 3 {
			add(base[:strings.LastIndex(base, ".")] + ".1")
		}
	}
	add("host.docker.internal")
	add("gateway.docker.internal")
	add("192.168.65.254") // Docker Desktop's address of the host
	return out
}

// TestDockerAttackHostIsUnreachable starts a service on the Docker host and
// tries every address of the host from a sandbox. On a network the driver
// reports as enforced, none may answer: a sandbox reaches the proxy and
// nothing else. An internal network whose bridge has an address (plain
// `docker network create --internal`) puts the host on the sandboxes' own
// subnet, so the driver must not call it enforced.
func TestDockerAttackHostIsUnreachable(t *testing.T) {
	bin := conformance.RequireDocker(t)
	marker := "kojo-host-reached-" + randomSuffix(t)
	port := hostService(t, bin, marker)

	probe := func(t *testing.T, network string) (enforced bool, reached []string) {
		t.Helper()
		e := newAttackEnv(t, bin, network)
		h, err := e.d.Health(context.Background())
		require.NoError(t, err)
		sb := e.create(t, nil)
		addrs := hostAddresses(t, bin, network)
		res := hostile(t, sb, `for a in $KOJO_ADDRS; do
  if echo | nc -w 3 "$a" "$KOJO_PORT" 2>/dev/null | grep -q "$KOJO_MARKER"; then echo "reached $a"; fi
done
echo probe-done`, map[string]string{"KOJO_ADDRS": strings.Join(addrs, " "), "KOJO_PORT": port, "KOJO_MARKER": marker})
		require.Contains(t, res.Stdout, "probe-done", res.Stderr)
		for line := range strings.Lines(res.Stdout) {
			if a, ok := strings.CutPrefix(strings.TrimSpace(line), "reached "); ok {
				reached = append(reached, a)
			}
		}
		t.Logf("network %s: enforced=%v (%s); tried %v; reached %v", network, h.EgressEnforced, h.Detail, addrs, reached)
		return h.EgressEnforced, reached
	}

	t.Run("network_the_driver_trusts", func(t *testing.T) {
		network := conformance.NewDockerNetwork(t, bin, true)
		enforced, reached := probe(t, network)
		assert.True(t, enforced, "the test's internal network must be one the driver can enforce egress on")
		assert.Empty(t, reached, "a sandbox reached a service on the Docker host without the proxy")
	})

	t.Run("plain_internal_network", func(t *testing.T) {
		network := "kojo-test-" + randomSuffix(t)
		out, err := exec.Command(bin, "network", "create", "--internal", "--label", "kojo.test=true", network).CombinedOutput()
		require.NoError(t, err, "%s", out)
		t.Cleanup(func() { removeNetwork(t, bin, network) })
		enforced, reached := probe(t, network)
		if len(reached) > 0 {
			assert.False(t, enforced, "the driver reports egress as enforced on a network where a sandbox reaches the host at %v", reached)
		}
	})
}

// removeNetwork removes a network with whatever is still attached to it.
func removeNetwork(t *testing.T, bin, network string) {
	t.Helper()
	ids, _ := exec.Command(bin, "ps", "--all", "--quiet", "--filter", "network="+network).Output()
	for id := range strings.FieldsSeq(string(ids)) {
		name, _ := exec.Command(bin, "inspect", "--format", "{{.Name}}", id).Output()
		_ = exec.Command(bin, "rm", "--force", "--volumes", id).Run()
		if n := strings.TrimPrefix(strings.TrimSpace(string(name)), "/"); n != "" {
			_ = exec.Command(bin, "volume", "rm", "--force", n+"-workspace").Run()
		}
	}
	if out, err := exec.Command(bin, "network", "rm", network).CombinedOutput(); err != nil {
		t.Errorf("cleanup: remove network %s: %v: %s", network, err, out)
	}
}
