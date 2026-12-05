//go:build integration

package conformance_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

const chartDir = "../../charts/kojo"

var templateGVR = schema.GroupVersionResource{Group: "extensions.agents.x-k8s.io", Version: "v1beta1", Resource: "sandboxtemplates"}

// installAdmissionPolicy creates the Helm chart's ValidatingAdmissionPolicy
// and its binding for the suite's namespace, rendered by helm for
// runtimeClass, so every case of the suite also shows that the driver's
// SandboxTemplates, Sandboxes and pods pass it. It waits until the API server
// enforces it and removes it when the test ends. It returns why it could not,
// or "".
func installAdmissionPolicy(t *testing.T, client kubernetes.Interface, dyn dynamic.Interface, runtimeClass string) string {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		return "helm is not installed, so the chart's admission policy was not rendered"
	}
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(t.Context(), "helm", "template", "conformance", chartDir, "--namespace", "kojo",
		"--set", "sandbox.namespace="+k8sNamespace, "--set", "sandbox.runtimeClassName="+runtimeClass,
		"--api-versions", "admissionregistration.k8s.io/v1/ValidatingAdmissionPolicy",
		"--show-only", "templates/sandbox-admission.yaml")
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	require.NoError(t, cmd.Run(), stderr.String())

	var policy admissionv1.ValidatingAdmissionPolicy
	var binding admissionv1.ValidatingAdmissionPolicyBinding
	dec := yaml.NewDecoder(&stdout)
	for {
		var doc map[string]any
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		raw, err := json.Marshal(doc)
		require.NoError(t, err)
		switch doc["kind"] {
		case "ValidatingAdmissionPolicy":
			require.NoError(t, json.Unmarshal(raw, &policy))
		case "ValidatingAdmissionPolicyBinding":
			require.NoError(t, json.Unmarshal(raw, &binding))
		}
	}
	require.NotEmpty(t, policy.Name, "the chart rendered no ValidatingAdmissionPolicy")
	require.NotEmpty(t, binding.Name, "the chart rendered no ValidatingAdmissionPolicyBinding")

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	policies := client.AdmissionregistrationV1().ValidatingAdmissionPolicies()
	bindings := client.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings()
	_ = bindings.Delete(ctx, binding.Name, metav1.DeleteOptions{})
	_ = policies.Delete(ctx, policy.Name, metav1.DeleteOptions{})
	_, err := policies.Create(ctx, &policy, metav1.CreateOptions{})
	if apierrors.IsNotFound(err) {
		return "the cluster does not serve ValidatingAdmissionPolicy (Kubernetes 1.30 and later)"
	}
	require.NoError(t, err)
	_, err = bindings.Create(ctx, &binding, metav1.CreateOptions{})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := bindings.Delete(ctx, binding.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("cleanup: delete ValidatingAdmissionPolicyBinding %s: %v", binding.Name, err)
		}
		if err := policies.Delete(ctx, policy.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("cleanup: delete ValidatingAdmissionPolicy %s: %v", policy.Name, err)
		}
	})

	// The API server picks a new policy up within seconds.
	probe := sandboxTemplate(runtimeClass, func(spec map[string]any) {
		spec["volumes"] = []any{map[string]any{"name": "node", "hostPath": map[string]any{"path": "/"}}}
	})
	deadline := time.Now().Add(30 * time.Second)
	for {
		_, err := dyn.Resource(templateGVR).Namespace(k8sNamespace).Create(ctx, probe, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		if err != nil {
			return ""
		}
		require.True(t, time.Now().Before(deadline), "the admission policy %s was not enforced within 30s", policy.Name)
		time.Sleep(time.Second)
	}
}

// sandboxTemplate is a SandboxTemplate shaped like the driver's, with edit
// applied to its pod spec.
func sandboxTemplate(runtimeClass string, edit func(spec map[string]any)) *unstructured.Unstructured {
	spec := map[string]any{
		"runtimeClassName":             runtimeClass,
		"automountServiceAccountToken": false,
		"containers": []any{map[string]any{
			"name":  "sandbox",
			"image": "busybox",
			"securityContext": map[string]any{
				"allowPrivilegeEscalation": false,
				"capabilities":             map[string]any{"drop": []any{"ALL"}},
			},
		}},
	}
	if edit != nil {
		edit(spec)
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "extensions.agents.x-k8s.io/v1beta1",
		"kind":       "SandboxTemplate",
		"metadata":   map[string]any{"name": "kojo-conformance-admission"},
		"spec":       map[string]any{"podTemplate": map[string]any{"spec": spec}},
	}}
}

// k8sAdmissionPolicy checks what the chart's admission policy refuses in the
// sandbox namespace: SandboxTemplates (which Pod Security does not look at)
// and pods that ask for the node, another RuntimeClass or ServiceAccount, or
// a ServiceAccount token. Everything is a server-side dry run.
func k8sAdmissionPolicy(t *testing.T, client kubernetes.Interface, dyn dynamic.Interface, runtimeClass string, privilegedAllowed bool) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	dryRun := metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}}
	container := func(spec map[string]any) map[string]any { return spec["containers"].([]any)[0].(map[string]any) }

	_, err := dyn.Resource(templateGVR).Namespace(k8sNamespace).Create(ctx, sandboxTemplate(runtimeClass, nil), dryRun)
	require.NoError(t, err, "a template shaped like the driver's is admitted")

	cases := []struct {
		name string
		edit func(spec map[string]any)
		want string
	}{
		{"hostNetwork", func(s map[string]any) { s["hostNetwork"] = true }, "hostNetwork"},
		{"hostPID", func(s map[string]any) { s["hostPID"] = true }, "hostPID"},
		{"hostIPC", func(s map[string]any) { s["hostIPC"] = true }, "hostIPC"},
		{"hostPath", func(s map[string]any) {
			s["volumes"] = []any{map[string]any{"name": "node", "hostPath": map[string]any{"path": "/"}}}
		}, "hostPath"},
		{"another RuntimeClass", func(s map[string]any) { s["runtimeClassName"] = "runc" }, "RuntimeClass " + runtimeClass},
		{"no RuntimeClass", func(s map[string]any) { delete(s, "runtimeClassName") }, "RuntimeClass " + runtimeClass},
		{"another ServiceAccount", func(s map[string]any) { s["serviceAccountName"] = "kojo" }, "default ServiceAccount"},
		{"a ServiceAccount token", func(s map[string]any) { delete(s, "automountServiceAccountToken") }, "automountServiceAccountToken"},
		{"a privileged init container", func(s map[string]any) {
			s["initContainers"] = []any{map[string]any{"name": "init", "image": "busybox", "securityContext": map[string]any{"privileged": true}}}
		}, "privileged"},
		{"a privileged container", func(s map[string]any) {
			container(s)["securityContext"] = map[string]any{"privileged": true}
		}, "privileged"},
	}
	for _, tc := range cases {
		t.Run("template with "+tc.name, func(t *testing.T) {
			_, err := dyn.Resource(templateGVR).Namespace(k8sNamespace).Create(ctx, sandboxTemplate(runtimeClass, tc.edit), dryRun)
			if tc.want == "privileged" && privilegedAllowed {
				assert.NoError(t, err, "on Kata a kit that needs Docker runs a privileged container in its own VM")
				return
			}
			require.Error(t, err, "the SandboxTemplate was admitted")
			assert.Contains(t, err.Error(), tc.want)
		})
	}

	// Pods are checked too: a pod made in the namespace by other means. Pod
	// Security refuses a hostPath on its own unless the level is privileged.
	pod := func(edit func(*corev1.PodSpec)) *corev1.Pod {
		no := false
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "kojo-conformance-admission"},
			Spec: corev1.PodSpec{
				RuntimeClassName:             &runtimeClass,
				AutomountServiceAccountToken: &no,
				Containers:                   []corev1.Container{{Name: "sandbox", Image: "busybox"}},
			},
		}
		if edit != nil {
			edit(&p.Spec)
		}
		return p
	}
	_, err = client.CoreV1().Pods(k8sNamespace).Create(ctx, pod(nil), dryRun)
	require.NoError(t, err, "a pod like the driver's is admitted")
	_, err = client.CoreV1().Pods(k8sNamespace).Create(ctx, pod(func(s *corev1.PodSpec) {
		s.Volumes = []corev1.Volume{{Name: "node", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/"}}}}
	}), dryRun)
	require.Error(t, err, "a pod with a hostPath volume was admitted")
	assert.Contains(t, err.Error(), "hostPath")
	// Pod Security's baseline level allows this one; the policy does not.
	_, err = client.CoreV1().Pods(k8sNamespace).Create(ctx, pod(func(s *corev1.PodSpec) { s.AutomountServiceAccountToken = nil }), dryRun)
	require.Error(t, err, "a pod that mounts a ServiceAccount token was admitted")
	assert.Contains(t, err.Error(), "automountServiceAccountToken")
}
