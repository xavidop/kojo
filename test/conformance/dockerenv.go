package conformance

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// DockerImage is the sandbox image of the Docker-based conformance runs: an
// Alpine with curl. KOJO_CONFORMANCE_IMAGE replaces it.
func DockerImage() string {
	if img := os.Getenv("KOJO_CONFORMANCE_IMAGE"); img != "" {
		return img
	}
	return "alpine/curl:8.23.0"
}

// RequireDocker skips the test, naming the reason, when no Docker daemon
// answers. It returns the docker binary to use (KOJO_DOCKER, or docker).
func RequireDocker(t *testing.T) string {
	t.Helper()
	bin := os.Getenv("KOJO_DOCKER")
	if bin == "" {
		bin = "docker"
	}
	if _, err := exec.LookPath(bin); err != nil {
		t.Skipf("missing capability: Docker is not usable on this machine (%v); the Docker cases did not run", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "version", "--format", "{{.Server.Version}}").CombinedOutput()
	if err != nil {
		t.Skipf("missing capability: Docker is not usable on this machine (%v: %s); the Docker cases did not run", err, firstLineOf(string(out)))
	}
	return bin
}

// DockerListenHost is the address a server in the test process must listen
// on for containers to reach it: loopback with Docker Desktop, which
// forwards host.docker.internal there, and every interface on Linux, where
// containers arrive over the bridge.
func DockerListenHost() string {
	if runtime.GOOS == "linux" {
		return "0.0.0.0"
	}
	return "127.0.0.1"
}

// DockerHostNames lists how a container with a route out reaches the test's
// machine: Docker's name for the host and the default bridge's gateway.
func DockerHostNames(t *testing.T, bin string) []string {
	t.Helper()
	names := []string{"host.docker.internal"}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "network", "inspect", "bridge", "--format", "{{(index .IPAM.Config 0).Gateway}}").Output()
	if gw := strings.TrimSpace(string(out)); err == nil && gw != "" {
		names = append(names, gw)
	}
	return names
}

// NewDockerNetwork creates a Docker network with a random name for one test
// and removes it, with every container still attached to it and their
// workspace volumes, when the test ends. An internal one is made the way
// the docker driver makes its own: no route out, and no address for the
// host on it.
func NewDockerNetwork(t *testing.T, bin string, internal bool) string {
	t.Helper()
	raw := make([]byte, 4)
	_, err := rand.Read(raw)
	require.NoError(t, err)
	name := "kojo-test-" + hex.EncodeToString(raw)
	args := []string{"network", "create", "--label", "kojo.test=true"}
	if internal {
		args = append(args, "--internal", "--opt", "com.docker.network.bridge.inhibit_ipv4=true")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, append(args, name)...).CombinedOutput()
	require.NoError(t, err, "create network: %s", out)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		ids, _ := exec.CommandContext(ctx, bin, "ps", "--all", "--quiet", "--filter", "network="+name).Output()
		for id := range strings.FieldsSeq(string(ids)) {
			cname, _ := exec.CommandContext(ctx, bin, "inspect", "--format", "{{.Name}}", id).Output()
			_ = exec.CommandContext(ctx, bin, "rm", "--force", "--volumes", id).Run()
			if n := strings.TrimPrefix(strings.TrimSpace(string(cname)), "/"); n != "" {
				_ = exec.CommandContext(ctx, bin, "volume", "rm", "--force", n+"-workspace").Run()
			}
		}
		if out, err := exec.CommandContext(ctx, bin, "network", "rm", name).CombinedOutput(); err != nil {
			t.Errorf("cleanup: remove network %s: %v: %s", name, err, out)
		}
	})
	return name
}

func firstLineOf(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return line
}
