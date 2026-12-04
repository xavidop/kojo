//go:build integration

package k8s_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/xavidop/kojo/internal/proxy"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/sandbox/k8s"
)

// These tests drive a real cluster with Agent Sandbox installed: the one
// test/kind/up.sh creates. They check the driver's own mechanics (claim, exec,
// copy, timeout, cleanup); egress and credential injection belong to
// test/conformance, which needs a running kojo-proxy.
//
//	KOJO_K8S_KUBECONFIG=test/kind/.kubeconfig go test -tags integration ./internal/sandbox/k8s/
//
// KOJO_K8S_RUNTIME_CLASS picks the RuntimeClass (default gvisor) and
// KOJO_K8S_IMAGE the sandbox image.

const (
	integrationNamespace = "kojo-driver-it"
	defaultImage         = "registry.k8s.io/e2e-test-images/busybox:1.36.1-1"
)

// recordingProxy is a proxy.Controller that only remembers what it was told.
type recordingProxy struct {
	mu       sync.Mutex
	policies map[string]proxy.Policy
}

func (p *recordingProxy) Set(_ context.Context, pol proxy.Policy) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.policies == nil {
		p.policies = map[string]proxy.Policy{}
	}
	p.policies[pol.SandboxID] = pol
	return nil
}

func (p *recordingProxy) Delete(_ context.Context, id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.policies, id)
	return nil
}

func (p *recordingProxy) Endpoint(context.Context) (proxy.Endpoint, error) {
	return proxy.Endpoint{URL: "http://kojo-proxy.kojo.svc:3128", CACertPEM: []byte("-----BEGIN CERTIFICATE-----\nintegration\n-----END CERTIFICATE-----\n")}, nil
}

func (p *recordingProxy) get(id string) (proxy.Policy, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pol, ok := p.policies[id]
	return pol, ok
}

func newIntegrationDriver(t *testing.T, with ...func(*k8s.Options)) (*k8s.Driver, *recordingProxy) {
	t.Helper()
	kubeconfig := os.Getenv("KOJO_K8S_KUBECONFIG")
	if kubeconfig == "" {
		t.Skip("KOJO_K8S_KUBECONFIG is not set: no cluster to test the k8s driver against (run test/kind/up.sh)")
	}
	runtimeClass := runtimeClassFromEnv()

	config, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	require.NoError(t, err)
	client, err := kubernetes.NewForConfig(config)
	require.NoError(t, err)
	_, err = client.CoreV1().Namespaces().Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: integrationNamespace}}, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		t.Skipf("the cluster in %s is not usable: %v", kubeconfig, err)
	}

	p := &recordingProxy{}
	opts := k8s.Options{
		Namespace:    integrationNamespace,
		RuntimeClass: runtimeClass,
		Kubeconfig:   kubeconfig,
		Proxy:        p,
		Dev:          true,
		Credentials: sandbox.CredentialSourceFunc(func(_ context.Context, _ string, ref sandbox.CredentialRef) ([]sandbox.HostCredential, error) {
			var out []sandbox.HostCredential
			for _, h := range ref.Hosts {
				out = append(out, sandbox.HostCredential{Name: ref.Name, Host: h, Header: "Authorization", Value: "Bearer integration-secret", Placeholder: sandbox.Placeholder(ref.Name)})
			}
			return out, nil
		}),
		ReadyTimeout: 4 * time.Minute,
	}
	for _, f := range with {
		f(&opts)
	}
	d, err := k8s.New(opts)
	require.NoError(t, err)

	h, err := d.Health(context.Background())
	if errors.Is(err, sandbox.ErrUnavailable) {
		t.Skipf("the k8s driver is unavailable on the cluster in %s: %v", kubeconfig, err)
	}
	require.NoError(t, err)
	t.Logf("health: %+v", h)
	return d, p
}

func integrationSpec() sandbox.SandboxSpec {
	image := os.Getenv("KOJO_K8S_IMAGE")
	if image == "" {
		image = defaultImage
	}
	return sandbox.SandboxSpec{
		SessionID: "01JINTEGRATION",
		Skill:     "driver-it",
		Image:     image,
		Resources: sandbox.Resources{CPU: "200m", Memory: "128Mi", Disk: "1Gi"},
		Policy: sandbox.Policy{
			EgressAllow: []string{"example.com"},
			Credentials: []sandbox.CredentialRef{{Name: "github", Hosts: []string{"api.github.com"}}},
		},
		TTL: 10 * time.Minute,
		Env: map[string]string{"KOJO_IT": "yes"},
	}
}

func TestIntegrationLifecycle(t *testing.T) {
	d, p := newIntegrationDriver(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	h, err := d.Health(ctx)
	require.NoError(t, err)
	assert.NotEmpty(t, h.Version, "the controller version is readable on kind")

	sb, err := d.Create(ctx, integrationSpec())
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Destroy(context.Background(), sb.ID()) })

	pol, ok := p.get(sb.ID())
	require.True(t, ok, "the proxy has the sandbox's policy")
	assert.Equal(t, []string{"example.com"}, pol.EgressAllow)
	require.Len(t, pol.Credentials, 1)
	assert.NotEmpty(t, pol.Token)

	// Exec: output, exit code, directory, environment.
	res, err := sb.Exec(ctx, sandbox.ExecRequest{Script: `echo out; echo err >&2; pwd; echo "$KOJO_IT $EXTRA"; exit 3`, Env: map[string]string{"EXTRA": "x y"}})
	require.NoError(t, err)
	assert.Equal(t, 3, res.ExitCode)
	assert.Equal(t, "out\n/workspace\nyes x y\n", res.Stdout)
	assert.Equal(t, "err\n", res.Stderr)

	// What the sandbox sees of proxy and credentials: its own token, the CA
	// bundle, a placeholder. Never the secret.
	res, err = sb.Exec(ctx, sandbox.ExecRequest{Script: `env; cat "$SSL_CERT_FILE" | tail -3; cat "$NODE_EXTRA_CA_CERTS"; ls /var/run/secrets 2>&1`})
	require.NoError(t, err)
	assert.Contains(t, res.Stdout, "HTTPS_PROXY=http://"+sb.ID()+":"+pol.Token+"@kojo-proxy.kojo.svc:3128")
	assert.Contains(t, res.Stdout, "http_proxy=http://"+sb.ID()+":")
	assert.Contains(t, res.Stdout, "KOJO_CRED_GITHUB=kojo-placeholder-github")
	assert.Contains(t, res.Stdout, "SSL_CERT_FILE=/etc/kojo/ca/ca-bundle.crt")
	assert.Contains(t, res.Stdout, "-----END CERTIFICATE-----")
	assert.NotContains(t, res.Stdout+res.Stderr, "integration-secret")
	assert.Contains(t, res.Stdout+res.Stderr, "No such file", "no service account token is mounted")

	// Stdin and streaming.
	var streamed bytes.Buffer
	res, err = sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"cat"}, Stdin: strings.NewReader("from stdin"), Stdout: &streamed})
	require.NoError(t, err)
	assert.Equal(t, "from stdin", res.Stdout)
	assert.Equal(t, "from stdin", streamed.String())

	// A missing command is a result, as in a shell.
	res, err = sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"no-such-command"}})
	require.NoError(t, err)
	assert.Equal(t, 127, res.ExitCode)

	// Copy in, change, copy out.
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "dir/", Typeflag: tar.TypeDir, Mode: 0o755}))
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "dir/hello.txt", Mode: 0o644, Size: 5}))
	_, err = tw.Write([]byte("hello"))
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, sb.CopyIn(ctx, "/workspace/in", &archive))
	res, err = sb.Exec(ctx, sandbox.ExecRequest{Script: "cat in/dir/hello.txt && echo ' world' >> in/dir/hello.txt"})
	require.NoError(t, err)
	assert.Equal(t, "hello", res.Stdout)

	rc, err := sb.CopyOut(ctx, "/workspace/in/dir")
	require.NoError(t, err)
	files := map[string]string{}
	tr := tar.NewReader(rc)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		body, err := io.ReadAll(tr)
		require.NoError(t, err)
		files[hdr.Name] = string(body)
	}
	require.NoError(t, rc.Close())
	assert.Equal(t, "hello world\n", files["dir/hello.txt"], "entry names are relative to the parent of src")
	_, err = sb.CopyOut(ctx, "/workspace/missing")
	assert.Error(t, err)

	// A timeout is exit 124, and the command and its children are gone.
	start := time.Now()
	res, err = sb.Exec(ctx, sandbox.ExecRequest{Script: "echo started; sleep 301 & sleep 302", Timeout: 3 * time.Second})
	require.NoError(t, err)
	assert.Equal(t, 124, res.ExitCode)
	assert.True(t, res.TimedOut)
	assert.Equal(t, "started\n", res.Stdout)
	assert.Less(t, time.Since(start), 60*time.Second)
	// The pattern does not match its own text, so the check does not count
	// itself.
	res, err = sb.Exec(ctx, sandbox.ExecRequest{Script: `for p in /proc/[0-9]*; do tr '\0' ' ' <$p/cmdline; echo; done | grep -c 'sleep 30[12]' || true`})
	require.NoError(t, err)
	assert.Equal(t, "0\n", res.Stdout, "nothing of the timed out command is left running")

	// Another replica finds the sandbox, with the same workspace and policy.
	again, err := d.Get(ctx, sb.ID())
	require.NoError(t, err)
	res, err = again.Exec(ctx, sandbox.ExecRequest{Script: `cat in/dir/hello.txt; echo "$KOJO_IT $KOJO_CRED_GITHUB"`})
	require.NoError(t, err)
	assert.Equal(t, "hello world\nyes kojo-placeholder-github\n", res.Stdout)

	// ApplyPolicy replaces allowlist and credentials at the proxy.
	require.NoError(t, again.ApplyPolicy(ctx, sandbox.Policy{EgressAllow: []string{"pypi.org"}}))
	pol, _ = p.get(sb.ID())
	assert.Equal(t, []string{"pypi.org"}, pol.EgressAllow)
	assert.Empty(t, pol.Credentials)
	res, err = again.Exec(ctx, sandbox.ExecRequest{Script: `echo "[$KOJO_CRED_GITHUB]"`})
	require.NoError(t, err)
	assert.Equal(t, "[]\n", res.Stdout)

	// Destroy: the claim is gone for Get at once, the proxy forgets it.
	require.NoError(t, d.Destroy(ctx, sb.ID()))
	_, err = d.Get(ctx, sb.ID())
	assert.ErrorIs(t, err, sandbox.ErrNotFound)
	assert.ErrorIs(t, d.Destroy(ctx, sb.ID()), sandbox.ErrNotFound)
	_, ok = p.get(sb.ID())
	assert.False(t, ok)
}

func TestIntegrationReap(t *testing.T) {
	d, _ := newIntegrationDriver(t)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()

	spec := integrationSpec()
	spec.TTL = 20 * time.Second
	spec.Policy.Credentials = nil
	sb, err := d.Create(ctx, spec)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Destroy(context.Background(), sb.ID()) })

	reaped, err := d.Reap(ctx)
	require.NoError(t, err)
	assert.NotContains(t, reaped, sb.ID(), "not expired yet")

	// After the TTL either Reap deletes the claim or the Agent Sandbox
	// controller already did, through the claim's shutdownTime.
	require.Eventually(t, func() bool {
		_, _ = d.Reap(ctx)
		_, err := d.Get(ctx, sb.ID())
		return errors.Is(err, sandbox.ErrNotFound)
	}, 2*time.Minute, 5*time.Second)
}

// TestIntegrationWarmPool checks the path the unit tests can only fake: a
// claim adopting a pod the warm pool started before the session existed, and
// a template being replaced in place.
func TestIntegrationWarmPool(t *testing.T) {
	kubeconfig := os.Getenv("KOJO_K8S_KUBECONFIG")
	if kubeconfig == "" {
		t.Skip("KOJO_K8S_KUBECONFIG is not set: no cluster to test the k8s driver against (run test/kind/up.sh)")
	}
	cold, p := newIntegrationDriver(t)
	d, err := k8s.New(k8s.Options{
		Namespace:    cold.Namespace(),
		RuntimeClass: runtimeClassFromEnv(),
		Kubeconfig:   kubeconfig,
		Proxy:        p,
		Dev:          true,
		WarmPoolSize: 1,
		ReadyTimeout: 4 * time.Minute,
	})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	spec := integrationSpec()
	spec.Skill = "driver-it-warm"
	spec.Policy.Credentials = nil
	name, err := d.EnsureTemplate(ctx, spec)
	require.NoError(t, err)
	original := spec
	t.Cleanup(func() {
		// Empty the pool again so the cluster does not keep a pod around.
		_, _ = cold.EnsureTemplate(context.Background(), original)
	})

	config, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	require.NoError(t, err)
	dyn, err := dynamic.NewForConfig(config)
	require.NoError(t, err)
	pools := dyn.Resource(schema.GroupVersionResource{Group: "extensions.agents.x-k8s.io", Version: "v1beta1", Resource: "sandboxwarmpools"}).Namespace(d.Namespace())
	require.Eventually(t, func() bool {
		pool, err := pools.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false
		}
		ready, _, _ := unstructured.NestedInt64(pool.Object, "status", "readyReplicas")
		return ready >= 1
	}, 3*time.Minute, 2*time.Second, "the warm pool starts a pod")

	start := time.Now()
	sb, err := d.Create(ctx, spec)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Destroy(context.Background(), sb.ID()) })
	t.Logf("create from a warm pool took %s", time.Since(start))

	res, err := sb.Exec(ctx, sandbox.ExecRequest{Script: `hostname; echo "$HTTPS_PROXY"; touch /workspace/ok && echo writable`})
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(res.Stdout), "\n")
	require.Len(t, lines, 3, res.Stdout+res.Stderr)
	assert.NotEqual(t, sb.ID(), lines[0], "the pod is the warm pool's, not one named after the claim")
	assert.Contains(t, lines[1], "http://"+sb.ID()+":", "the adopted pod gets this sandbox's proxy credentials per command")
	assert.Equal(t, "writable", lines[2])

	// A new revision of the kit gets a template and a warm pool of its own.
	spec.Resources.Memory = "160Mi"
	revised, err := d.EnsureTemplate(ctx, spec)
	require.NoError(t, err)
	assert.NotEqual(t, name, revised)
	_, err = cold.EnsureTemplate(ctx, spec)
	require.NoError(t, err)

	require.NoError(t, d.Destroy(ctx, sb.ID()))
}

// TestIntegrationUnschedulable asks for more CPUs than any node has and
// expects Create to fail with the scheduler's reason once the unschedulable
// timeout has passed, long before the ready timeout.
func TestIntegrationUnschedulable(t *testing.T) {
	d, p := newIntegrationDriver(t, func(o *k8s.Options) { o.UnschedulableTimeout = 10 * time.Second })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	spec := integrationSpec()
	spec.Skill = "driver-it-huge"
	spec.Resources.CPU = "1000"
	start := time.Now()
	_, err := d.Create(ctx, spec)
	require.Error(t, err)
	t.Logf("create failed after %s: %v", time.Since(start), err)
	assert.Less(t, time.Since(start), 2*time.Minute)
	assert.ErrorContains(t, err, "cannot be scheduled")
	assert.ErrorContains(t, err, "requests cpu 1000, memory 128Mi")
	assert.ErrorContains(t, err, "Insufficient cpu")

	p.mu.Lock()
	assert.Empty(t, p.policies, "the proxy forgets the sandbox")
	p.mu.Unlock()
}

// TestIntegrationMaxResources asks for more CPUs than any node has under a
// cap that fits, and expects a running sandbox whose pod requests the cap.
func TestIntegrationMaxResources(t *testing.T) {
	d, _ := newIntegrationDriver(t, func(o *k8s.Options) {
		o.MaxResources = sandbox.Resources{CPU: "250m", Memory: "128Mi", Disk: "1Gi"}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	spec := integrationSpec()
	spec.Skill = "driver-it-capped"
	spec.Resources = sandbox.Resources{CPU: "1000", Memory: "1Ti", Disk: "100Ti"}
	spec.Workspace.Size = "100Ti"
	sb, err := d.Create(ctx, spec)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Destroy(context.Background(), sb.ID()) })

	config, err := clientcmd.BuildConfigFromFlags("", os.Getenv("KOJO_K8S_KUBECONFIG"))
	require.NoError(t, err)
	client, err := kubernetes.NewForConfig(config)
	require.NoError(t, err)
	pods, err := client.CoreV1().Pods(d.Namespace()).List(ctx, metav1.ListOptions{LabelSelector: k8s.LabelSkill + "=driver-it-capped"})
	require.NoError(t, err)
	require.NotEmpty(t, pods.Items)
	for _, c := range pods.Items[0].Spec.Containers {
		if c.Name != "sandbox" {
			continue
		}
		assert.Equal(t, "250m", c.Resources.Requests.Cpu().String())
		assert.Equal(t, "128Mi", c.Resources.Limits.Memory().String())
	}
	require.NoError(t, d.Destroy(ctx, sb.ID()))
}

// TestIntegrationEgressEnforced checks Health against real NetworkPolicy
// objects.
func TestIntegrationEgressEnforced(t *testing.T) {
	d, _ := newIntegrationDriver(t)
	ctx := context.Background()
	config, err := clientcmd.BuildConfigFromFlags("", os.Getenv("KOJO_K8S_KUBECONFIG"))
	require.NoError(t, err)
	client, err := kubernetes.NewForConfig(config)
	require.NoError(t, err)
	policies := client.NetworkingV1().NetworkPolicies(d.Namespace())
	_ = policies.Delete(ctx, "kojo-it-sandbox-egress", metav1.DeleteOptions{})

	h, err := d.Health(ctx)
	require.NoError(t, err)
	require.False(t, h.EgressEnforced)

	_, err = policies.Create(ctx, &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "kojo-it-sandbox-egress", Labels: map[string]string{"app.kubernetes.io/component": k8s.LabelEgressComponent}},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{k8s.LabelSandbox: "true"}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = policies.Delete(context.Background(), "kojo-it-sandbox-egress", metav1.DeleteOptions{}) })

	h, err = d.Health(ctx)
	require.NoError(t, err)
	assert.True(t, h.EgressEnforced)
}

func runtimeClassFromEnv() string {
	if rc := os.Getenv("KOJO_K8S_RUNTIME_CLASS"); rc != "" {
		return rc
	}
	return "gvisor"
}
