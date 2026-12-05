//go:build integration

package conformance_test

import (
	"context"
	"errors"
	"maps"
	"net"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/sandbox/k8s"
	"github.com/xavidop/kojo/test/conformance"
)

// k8sNamespace is where the suite's sandboxes run. The test creates it and
// leaves it behind, empty, for the next run.
const k8sNamespace = "kojo-conformance"

// TestK8s runs the suite against the k8s driver on a cluster with Agent
// Sandbox installed: the kind cluster test/kind/up.sh creates.
//
//	make conformance DRIVER=k8s
//	KOJO_K8S_KUBECONFIG=test/kind/.kubeconfig go test -tags integration -run TestK8s ./test/conformance/
//
// kojo-proxy and the upstream run in this process, on the machine running the
// test, and the sandbox pods reach them at KOJO_K8S_HOST_ADDRESS (detected
// through Docker when unset, which works for kind). The test installs the
// NetworkPolicy the Helm chart would: sandbox pods may open connections to
// the proxy's port and to nothing else, so the direct-egress case is tested
// for real when the cluster's CNI enforces policies (Cilium on kind).
//
// KOJO_K8S_RUNTIME_CLASS picks the RuntimeClass (default gvisor).
func TestK8s(t *testing.T) {
	kubeconfig := k8sKubeconfig(t)
	runtimeClass := os.Getenv("KOJO_K8S_RUNTIME_CLASS")
	if runtimeClass == "" {
		runtimeClass = "gvisor"
	}
	hostAddress := k8sHostAddress(t)

	config, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	require.NoError(t, err, "load %s", kubeconfig)
	client, err := kubernetes.NewForConfig(config)
	require.NoError(t, err)
	dyn, err := dynamic.NewForConfig(config)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	// The namespace enforces the Pod Security level the Helm chart gives a
	// sandbox namespace: baseline, or privileged on Kata, where a kit that
	// needs Docker runs a privileged container. With the chart's admission
	// policy (installAdmissionPolicy), every case below also shows that the
	// driver's templates and pods are admitted there.
	level := "baseline"
	if strings.HasPrefix(runtimeClass, "kata") {
		level = "privileged"
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: k8sNamespace, Labels: map[string]string{
		"pod-security.kubernetes.io/enforce": level, "pod-security.kubernetes.io/enforce-version": "latest"}}}
	_, err = client.CoreV1().Namespaces().Create(ctx, ns, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		var got *corev1.Namespace
		if got, err = client.CoreV1().Namespaces().Get(ctx, k8sNamespace, metav1.GetOptions{}); err == nil {
			if got.Labels == nil {
				got.Labels = map[string]string{}
			}
			maps.Copy(got.Labels, ns.Labels)
			_, err = client.CoreV1().Namespaces().Update(ctx, got, metav1.UpdateOptions{})
		}
	}
	if err != nil {
		t.Skipf("missing capability: the cluster in %s does not answer (%v); the k8s conformance cases did not run", kubeconfig, err)
	}

	le := conformance.NewLocalEgress(t, conformance.LocalEgressOptions{
		Listen:        conformance.DockerListenHost(),
		AdvertiseHost: hostAddress,
		DirectHosts:   []string{hostAddress},
	})
	newDriver := func(t *testing.T) sandbox.Driver {
		d, err := k8s.New(k8s.Options{
			Namespace:    k8sNamespace,
			RuntimeClass: runtimeClass,
			Kubeconfig:   kubeconfig,
			Proxy:        le.Proxy,
			Credentials:  le.Credentials,
			// The kind cluster also has a runc RuntimeClass labelled
			// insecure-dev; Dev only matters when the test is pointed at it.
			Dev: true,
		})
		require.NoError(t, err)
		return d
	}

	// Checked before the policy below exists, so a cluster without Agent
	// Sandbox or without the RuntimeClass is a skip with its reason, not a
	// failure in the middle of the suite.
	h, err := newDriver(t).Health(ctx)
	if errors.Is(err, sandbox.ErrUnavailable) {
		t.Skipf("missing capability: the k8s driver is unavailable on the cluster in %s (%v); the k8s conformance cases did not run", kubeconfig, err)
	}
	require.NoError(t, err)

	endpoint, err := le.Proxy.Endpoint(ctx)
	require.NoError(t, err)
	installProxyOnlyPolicy(t, client, endpoint.URL)
	// The chart's admission policy too, when helm can render it.
	noAdmission := installAdmissionPolicy(t, client, dyn, runtimeClass)

	conformance.Run(t, conformance.Harness{
		NewDriver:    newDriver,
		Image:        conformance.DockerImage(),
		Capabilities: conformance.Capabilities{EgressEnforced: true, NeedsDocker: h.Docker},
		Egress:       le.Egress,
		Reap: func(ctx context.Context, d sandbox.Driver) error {
			_, err := d.(*k8s.Driver).Reap(ctx)
			return err
		},
	})
	t.Run("cluster_isolation", func(t *testing.T) {
		k8sClusterIsolation(t, client, newDriver(t), conformance.DockerImage(), runtimeClass)
	})
	t.Run("admission_policy", func(t *testing.T) {
		if noAdmission != "" {
			t.Skipf("missing capability: %s; the admission policy cases did not run", noAdmission)
		}
		k8sAdmissionPolicy(t, client, dyn, runtimeClass, level == "privileged")
	})
}

// installProxyOnlyPolicy creates the NetworkPolicy that makes the proxy the
// one way out of a sandbox pod, labelled the way the Helm chart labels its
// own, and removes it when the test ends.
func installProxyOnlyPolicy(t *testing.T, client kubernetes.Interface, proxyURL string) {
	t.Helper()
	u, err := url.Parse(proxyURL)
	require.NoError(t, err)
	port, err := strconv.Atoi(u.Port())
	require.NoError(t, err)
	ip := net.ParseIP(u.Hostname())
	require.NotNil(t, ip, "the proxy must be advertised by IP address for the NetworkPolicy, got %q", u.Hostname())
	cidr := ip.String() + "/32"
	if ip.To4() == nil {
		cidr = ip.String() + "/128"
	}

	tcp := corev1.ProtocolTCP
	proxyPort := intstr.FromInt32(int32(port))
	policy := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "kojo-conformance-sandbox-egress",
			Labels: map[string]string{"app.kubernetes.io/component": k8s.LabelEgressComponent},
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{k8s.LabelSandbox: "true"}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
			Egress: []networkingv1.NetworkPolicyEgressRule{{
				To:    []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: cidr}}},
				Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &proxyPort}},
			}},
		},
	}
	policies := client.NetworkingV1().NetworkPolicies(k8sNamespace)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_ = policies.Delete(ctx, policy.Name, metav1.DeleteOptions{})
	_, err = policies.Create(ctx, policy, metav1.CreateOptions{})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := policies.Delete(ctx, policy.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("cleanup: delete NetworkPolicy %s: %v", policy.Name, err)
		}
	})
}

// k8sKubeconfig picks the cluster the suite runs on. KOJO_K8S_KUBECONFIG names
// it outright. A plain KUBECONFIG is only taken when its current context is a
// kind cluster: the suite creates and deletes things, and the kubeconfig in a
// developer's environment may well point at a cluster that matters. The
// default ~/.kube/config is never used.
func k8sKubeconfig(t *testing.T) string {
	t.Helper()
	if path := os.Getenv("KOJO_K8S_KUBECONFIG"); path != "" {
		return path
	}
	path := os.Getenv("KUBECONFIG")
	if path == "" {
		t.Skip("missing capability: neither KOJO_K8S_KUBECONFIG nor KUBECONFIG is set, so there is no cluster to run the k8s driver against (test/kind/up.sh creates one); the k8s conformance cases did not run")
	}
	raw, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: path}, &clientcmd.ConfigOverrides{}).RawConfig()
	if err != nil {
		t.Skipf("missing capability: KUBECONFIG=%s cannot be loaded (%v); the k8s conformance cases did not run", path, err)
	}
	if !strings.HasPrefix(raw.CurrentContext, "kind-") {
		t.Skipf("missing capability: the current context of KUBECONFIG=%s is %q, not a kind cluster; set KOJO_K8S_KUBECONFIG to run the suite on it anyway. The k8s conformance cases did not run", path, raw.CurrentContext)
	}
	return path
}

// k8sHostAddress is the IP address at which a pod reaches the machine running
// the test. KOJO_K8S_HOST_ADDRESS sets it. Otherwise it is worked out for a
// kind cluster: the gateway of the "kind" Docker network on Linux, and what
// host.docker.internal resolves to with Docker Desktop.
func k8sHostAddress(t *testing.T) string {
	t.Helper()
	if addr := os.Getenv("KOJO_K8S_HOST_ADDRESS"); addr != "" {
		require.NotNil(t, net.ParseIP(addr), "KOJO_K8S_HOST_ADDRESS must be an IP address, got %q", addr)
		return addr
	}
	bin := os.Getenv("KOJO_DOCKER")
	if bin == "" {
		bin = "docker"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var candidates []string
	if runtime.GOOS == "linux" {
		out, _ := exec.CommandContext(ctx, bin, "network", "inspect", "kind", "--format", "{{range .IPAM.Config}}{{.Gateway}} {{end}}").Output()
		candidates = strings.Fields(string(out))
	} else {
		out, _ := exec.CommandContext(ctx, bin, "run", "--rm", "--entrypoint", "getent", conformance.DockerImage(), "hosts", "host.docker.internal").Output()
		candidates = strings.Fields(string(out))
	}
	for _, c := range candidates {
		if ip := net.ParseIP(c); ip != nil && ip.To4() != nil {
			return ip.String()
		}
	}
	t.Skip("missing capability: could not work out how a pod reaches this machine (no kind network or host.docker.internal through Docker); set KOJO_K8S_HOST_ADDRESS. The k8s conformance cases did not run")
	return ""
}
