package k8s

import (
	"context"
	"fmt"
	"strings"

	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/xavidop/kojo/internal/sandbox"
)

// Health reports how the configured RuntimeClass isolates, whether the Agent
// Sandbox API is installed, the controller's version when it can be read, and
// whether a network policy forces sandbox egress through the proxy.
//
// An error wraps sandbox.ErrUnavailable when the cluster is unreachable, the
// CRDs are missing or the RuntimeClass does not exist. A RuntimeClass the
// driver refuses (a plain container outside dev mode) is an error too, and
// Health.Isolation is still filled in so kojo doctor can say what it found.
func (d *Driver) Health(ctx context.Context) (sandbox.Health, error) {
	var h sandbox.Health

	for _, gv := range []string{coreGroupVersion, extensionsGroupVersion} {
		if _, err := d.kube.Discovery().ServerResourcesForGroupVersion(gv); err != nil {
			if apierrors.IsNotFound(err) {
				return h, fmt.Errorf("%w: the Agent Sandbox CRDs (%s) are not installed in the cluster", sandbox.ErrUnavailable, gv)
			}
			return h, fmt.Errorf("%w: the cluster is not reachable: %w", sandbox.ErrUnavailable, err)
		}
	}

	iso, isoErr := d.isolation(ctx)
	h.Isolation = iso
	h.Docker = iso == sandbox.IsolationMicroVM
	h.Version = d.controllerVersion(ctx)
	h.EgressEnforced = d.egressEnforced(ctx)

	runtime := d.runtimeClass
	if runtime == "" {
		runtime = "(none)"
	}
	version := h.Version
	if version == "" {
		version = "unknown version"
	}
	h.Detail = fmt.Sprintf("Agent Sandbox %s in namespace %s, RuntimeClass %s (%s)", version, d.namespace, runtime, iso)
	if !h.EgressEnforced {
		h.Detail += fmt.Sprintf("; no NetworkPolicy or CiliumNetworkPolicy labelled %s=%s selects the sandbox pods, so the egress allowlist is advisory", labelComponent, LabelEgressComponent)
	}
	if isoErr != nil {
		return h, isoErr
	}
	return h, nil
}

// controllerVersion is the image tag of the Agent Sandbox controller, or ""
// when kōjō may not read the Deployment or it is installed differently.
func (d *Driver) controllerVersion(ctx context.Context) string {
	dep, err := d.kube.AppsV1().Deployments(d.controllerNamespace).Get(ctx, controllerDeployment, metav1.GetOptions{})
	if err != nil || len(dep.Spec.Template.Spec.Containers) == 0 {
		return ""
	}
	return imageTag(dep.Spec.Template.Spec.Containers[0].Image)
}

// imageTag returns the tag of an image reference, or "" when it has none.
func imageTag(image string) string {
	if i := strings.LastIndex(image, "@"); i >= 0 {
		image = image[:i]
	}
	if i := strings.LastIndex(image, ":"); i > strings.LastIndex(image, "/") {
		return image[i+1:]
	}
	return ""
}

// sandboxPodLabels are the labels every sandbox pod has. A policy enforces
// egress for sandboxes when its selector matches them.
var sandboxPodLabels = labels.Set{LabelSandbox: "true"}

// egressEnforced reports whether a NetworkPolicy or CiliumNetworkPolicy in
// the sandbox namespace, labelled app.kubernetes.io/component=sandbox-egress,
// restricts the egress of the sandbox pods. It does not judge the rules: the
// label is the Helm chart's statement that this is the proxy-only policy.
func (d *Driver) egressEnforced(ctx context.Context) bool {
	selector := labelComponent + "=" + LabelEgressComponent

	policies, err := d.kube.NetworkingV1().NetworkPolicies(d.namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err == nil {
		for _, p := range policies.Items {
			if networkPolicyRestrictsEgress(&p) {
				return true
			}
		}
	}

	// Cilium is optional: a cluster without its CRDs answers "not found".
	cilium, err := d.dyn.Resource(ciliumPolicyGVR).Namespace(d.namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err == nil {
		for i := range cilium.Items {
			if ciliumPolicyRestrictsEgress(&cilium.Items[i]) {
				return true
			}
		}
	}
	return false
}

func networkPolicyRestrictsEgress(p *networkingv1.NetworkPolicy) bool {
	egress := false
	for _, t := range p.Spec.PolicyTypes {
		egress = egress || t == networkingv1.PolicyTypeEgress
	}
	if !egress {
		return false
	}
	return selects(&p.Spec.PodSelector)
}

// ciliumPolicyRestrictsEgress looks at spec, or at each entry of specs, for an
// endpointSelector that matches the sandbox pods next to egress rules.
func ciliumPolicyRestrictsEgress(p *unstructured.Unstructured) bool {
	var rules []map[string]any
	if spec, ok, _ := unstructured.NestedMap(p.Object, "spec"); ok {
		rules = append(rules, spec)
	}
	specs, _, _ := unstructured.NestedSlice(p.Object, "specs")
	for _, s := range specs {
		if rule, ok := s.(map[string]any); ok {
			rules = append(rules, rule)
		}
	}
	for _, rule := range rules {
		_, hasEgress := rule["egress"]
		_, hasEgressDeny := rule["egressDeny"]
		if !hasEgress && !hasEgressDeny {
			continue
		}
		raw, ok := rule["endpointSelector"].(map[string]any)
		if !ok {
			continue
		}
		var sel metav1.LabelSelector
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(raw, &sel); err != nil {
			continue
		}
		// Cilium accepts a label source in front of the key.
		for key, value := range sel.MatchLabels {
			if trimmed := trimLabelSource(key); trimmed != key {
				delete(sel.MatchLabels, key)
				sel.MatchLabels[trimmed] = value
			}
		}
		for i := range sel.MatchExpressions {
			sel.MatchExpressions[i].Key = trimLabelSource(sel.MatchExpressions[i].Key)
		}
		if selects(&sel) {
			return true
		}
	}
	return false
}

// trimLabelSource removes Cilium's "k8s:" or "any:" prefix from a label key.
func trimLabelSource(key string) string {
	for _, prefix := range []string{"k8s:", "any:"} {
		if rest, ok := strings.CutPrefix(key, prefix); ok {
			return rest
		}
	}
	return key
}

// selects reports whether sel matches the sandbox pods. An empty selector
// matches every pod in the namespace.
func selects(sel *metav1.LabelSelector) bool {
	s, err := metav1.LabelSelectorAsSelector(sel)
	return err == nil && s.Matches(sandboxPodLabels)
}
