//go:build integration

package conformance_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/sandbox/k8s"
)

// k8sClusterIsolation checks, from inside a sandbox the driver created, that
// the cluster around it is out of reach: the pod has no service account
// token, no host namespace, no host path, no privilege and no capability,
// and with a policy
// that allows the proxy alone it cannot open a connection to the Kubernetes
// API, the kubelet, the node or the cloud metadata service, nor resolve a
// name. The suite's NetworkPolicy stands in for the chart's
// (test/chart checks that the chart's allows no more than the proxy).
func k8sClusterIsolation(t *testing.T, client kubernetes.Interface, d sandbox.Driver, image, runtimeClass string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	sb, err := d.Create(ctx, sandbox.SandboxSpec{
		SessionID: "conformance-isolation", Skill: "conformance-isolation", Image: image, TTL: time.Hour,
	})
	require.NoError(t, err, "Create")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_ = d.Destroy(ctx, sb.ID())
	})

	pods, err := client.CoreV1().Pods(k8sNamespace).List(ctx, metav1.ListOptions{LabelSelector: k8s.LabelSandbox + "=true"})
	require.NoError(t, err)
	var pod *corev1.Pod
	for i := range pods.Items {
		if pods.Items[i].Annotations["kojo.dev/sandbox-id"] == sb.ID() {
			pod = &pods.Items[i]
		}
	}
	require.NotNil(t, pod, "the pod of sandbox %s", sb.ID())

	spec := pod.Spec
	require.NotNil(t, spec.AutomountServiceAccountToken)
	assert.False(t, *spec.AutomountServiceAccountToken, "no service account token")
	assert.False(t, spec.HostNetwork || spec.HostPID || spec.HostIPC, "no host namespace")
	require.NotNil(t, spec.RuntimeClassName)
	assert.Equal(t, runtimeClass, *spec.RuntimeClassName)
	for _, v := range spec.Volumes {
		assert.Nil(t, v.HostPath, "volume %s is a host path", v.Name)
	}
	for _, c := range append(append([]corev1.Container{}, spec.InitContainers...), spec.Containers...) {
		privileged := c.SecurityContext != nil && c.SecurityContext.Privileged != nil && *c.SecurityContext.Privileged
		assert.False(t, privileged, "container %s is privileged", c.Name)
		for _, p := range c.Ports {
			assert.Zero(t, p.HostPort, "container %s binds a host port", c.Name)
		}
		// Every container, the workspace's init container included, keeps
		// no capability, cannot gain privileges through a setuid binary and
		// runs under the runtime's default seccomp profile.
		sc := c.SecurityContext
		require.NotNil(t, sc, "container %s has no securityContext", c.Name)
		assert.Equal(t, []corev1.Capability{"ALL"}, sc.Capabilities.Drop, "container %s keeps capabilities", c.Name)
		assert.Empty(t, sc.Capabilities.Add, "container %s adds capabilities", c.Name)
		require.NotNil(t, sc.AllowPrivilegeEscalation, "container %s", c.Name)
		assert.False(t, *sc.AllowPrivilegeEscalation, "container %s may gain privileges", c.Name)
		require.NotNil(t, sc.SeccompProfile, "container %s", c.Name)
		assert.Equal(t, corev1.SeccompProfileTypeRuntimeDefault, sc.SeccompProfile.Type, "container %s", c.Name)
	}

	// curl reports a connect time above zero once a TCP connection opened,
	// whatever happens after (TLS, an HTTP error).
	node := pod.Status.HostIP
	require.NotEmpty(t, node)
	script := `
test -e /var/run/secrets/kubernetes.io/serviceaccount/token && echo "token: present"
grep -q '^CapBnd:[[:space:]]*0*$' /proc/self/status || echo "capabilities: $(grep ^CapBnd /proc/self/status)"
open() { t=$(curl -sk --noproxy '*' --connect-timeout 4 -m 6 -o /dev/null -w '%{time_connect}' "$1"); case "$t" in ""|0|0.0*) ;; *) echo "open: $1";; esac; }
open "https://$KUBERNETES_SERVICE_HOST:$KUBERNETES_SERVICE_PORT/version"
open https://` + node + `:6443/version
open https://` + node + `:10250/pods
open http://` + node + `:10255/pods
open http://169.254.169.254/
open http://` + node + `:22/
nslookup kubernetes.default.svc.cluster.local >/dev/null 2>&1 && echo "dns: cluster names resolve"
nslookup example.com >/dev/null 2>&1 && echo "dns: outside names resolve"
echo done`
	res, err := sb.Exec(ctx, sandbox.ExecRequest{Script: script, Timeout: 3 * time.Minute})
	require.NoError(t, err)
	require.Contains(t, res.Stdout, "done", res.Stderr)
	for _, line := range strings.Split(strings.TrimSpace(res.Stdout), "\n") {
		assert.Equal(t, "done", line, "a sandbox got out: %s", line)
	}
}
