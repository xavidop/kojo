package k8s

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/xavidop/kojo/internal/sandbox"
)

// This file is the only place that knows the shape of the Agent Sandbox
// custom resources (v1.0.12: every kind is served as v1beta1).

// API groups and versions of Agent Sandbox.
const (
	coreGroupVersion       = "agents.x-k8s.io/v1beta1"
	extensionsGroupVersion = "extensions.agents.x-k8s.io/v1beta1"
)

var (
	sandboxGVR  = schema.GroupVersionResource{Group: "agents.x-k8s.io", Version: "v1beta1", Resource: "sandboxes"}
	templateGVR = schema.GroupVersionResource{Group: "extensions.agents.x-k8s.io", Version: "v1beta1", Resource: "sandboxtemplates"}
	warmPoolGVR = schema.GroupVersionResource{Group: "extensions.agents.x-k8s.io", Version: "v1beta1", Resource: "sandboxwarmpools"}
	claimGVR    = schema.GroupVersionResource{Group: "extensions.agents.x-k8s.io", Version: "v1beta1", Resource: "sandboxclaims"}
	// ciliumPolicyGVR is only read, by Health.
	ciliumPolicyGVR = schema.GroupVersionResource{Group: "cilium.io", Version: "v2", Resource: "ciliumnetworkpolicies"}
)

// Labels and annotations the driver writes.
const (
	// LabelSandbox is on every sandbox pod. The Helm chart's network
	// policies select it.
	LabelSandbox = "kojo.dev/sandbox"
	// LabelSession and LabelSkill are on every claim, and LabelSkill on the
	// template, the warm pool and the pods.
	LabelSession = "kojo.dev/session"
	LabelSkill   = "kojo.dev/skill"
	// LabelInsecureDev marks a RuntimeClass that shares the node's kernel
	// and may only be used in dev mode.
	LabelInsecureDev = "kojo.dev/insecure-dev"
	// LabelEgressComponent is the app.kubernetes.io/component value of the
	// network policies that force sandbox traffic through kojo-proxy.
	LabelEgressComponent = "sandbox-egress"

	labelManagedBy   = "app.kubernetes.io/managed-by"
	labelComponent   = "app.kubernetes.io/component"
	managedBy        = "kojo"
	annExpiresAt     = "kojo.dev/expires-at"
	annSessionID     = "kojo.dev/session-id"
	annProxyToken    = "kojo.dev/proxy-token"
	annEnv           = "kojo.dev/env"
	annWorkspace     = "kojo.dev/workspace"
	annCredentials   = "kojo.dev/credentials"
	annSpecHash      = "kojo.dev/spec-hash"
	annEnsuredAt     = "kojo.dev/ensured-at"
	annPodSession    = "kojo.dev/session"
	annPodSandboxID  = "kojo.dev/sandbox-id"
	annLegacyPodName = "agents.x-k8s.io/pod-name"
)

// Names inside the sandbox pod.
const (
	containerName   = "sandbox"
	workspaceVolume = "workspace"
	caVolume        = "kojo-ca"
	caMountPath     = "/etc/kojo/ca"
	caBundleKey     = "ca-bundle.crt"
	proxyCAKey      = "proxy-ca.crt"
	// caConfigMap holds the CA bundle sandboxes trust. It is public
	// material: certificates, no key.
	caConfigMap = "kojo-proxy-ca"
	// defaultWorkspaceSize is the workspace volume size when the kit gives
	// neither a workspace size nor a disk size.
	defaultWorkspaceSize = "10Gi"
)

// shutdownGrace is how long after a sandbox's TTL the Agent Sandbox
// controller deletes its claim. Reap deletes it at the TTL; the controller's
// deadline is later so that Reap, which also clears the proxy policy, comes
// first, and so that a sandbox with a TTL shorter than its start-up time is
// not deleted while it starts.
const shutdownGrace = 10 * time.Minute

// keepAlive is the sandbox container's command: it does nothing, reaps the
// children Exec leaves behind and exits at once on SIGTERM. The work happens
// in Exec.
const keepAlive = `trap 'exit 0' TERM INT; while :; do sleep 3600 & wait $!; done`

// templateIdle is how long a template that no claim uses is kept after the
// last EnsureTemplate of it. Reap deletes it, and its warm pool, after that.
const templateIdle = time.Hour

// ensuredRefresh is how often EnsureTemplate writes the time it last saw a
// template it did not otherwise change: well inside templateIdle, so that a
// template in use is never idle, and rare enough to cost nothing.
const ensuredRefresh = 10 * time.Minute

// templateInput is what a SandboxTemplate is built from.
type templateInput struct {
	Skill        string
	Image        string
	RuntimeClass string
	StorageClass string
	Workspace    string
	Size         string
	Resources    sandbox.Resources
	Privileged   bool
}

// templateName is the name of the SandboxTemplate and SandboxWarmPool of one
// kit of a skill: the skill and the hash of the template's spec. Two kits of
// one skill (a repository's override and the built-in kit, two repositories'
// overrides, two revisions) get two templates. They must not share one: the
// controller builds a claim's pod from whatever template the claim's warm
// pool points at when it gets to the claim, so a shared template could start
// one repository's session in a pod of another repository's kit.
func templateName(skill, hash string) string {
	s := slug(skill)
	if s == "" {
		s = "default"
	}
	suffix := "-" + hash[:min(len(hash), 10)]
	name := "kojo-" + s
	if len(name)+len(suffix) > 63 {
		name = strings.TrimRight(name[:63-len(suffix)], "-")
	}
	return name + suffix
}

// specHash is the hash of an object's spec that its name (for a template)
// and its annSpecHash annotation carry.
func specHash(spec map[string]any) (string, error) {
	raw, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])[:16], nil
}

// newTemplate builds the SandboxTemplate of a skill's kit. Its name comes
// from its spec; see templateName.
func newTemplate(namespace string, in templateInput) (*unstructured.Unstructured, error) {
	resources, err := containerResources(in.Resources)
	if err != nil {
		return nil, err
	}
	size := in.Size
	if size == "" {
		size = defaultWorkspaceSize
	}
	if _, err := resource.ParseQuantity(size); err != nil {
		return nil, fmt.Errorf("k8s: workspace size %q: %w", size, err)
	}

	workspaceMount := map[string]any{"name": workspaceVolume, "mountPath": in.Workspace}
	container := map[string]any{
		"name":       containerName,
		"image":      in.Image,
		"command":    []any{"sh", "-c", keepAlive},
		"workingDir": in.Workspace,
		"env":        caEnv(),
		"volumeMounts": []any{
			workspaceMount,
			map[string]any{"name": caVolume, "mountPath": caMountPath, "readOnly": true},
		},
	}
	if len(resources) > 0 {
		container["resources"] = map[string]any{"requests": resources, "limits": resources}
	}
	if in.Privileged {
		// Only reached with a Kata RuntimeClass: the privilege is inside the
		// pod's own VM, where the session's Docker daemon needs it. dockerd
		// needs what privileged gives and none of the settings below allow:
		// every capability (SYS_ADMIN for its mounts and cgroups, NET_ADMIN
		// for its bridge and iptables), the devices, and no seccomp filter.
		// Kubernetes also refuses allowPrivilegeEscalation: false next to
		// privileged.
		container["securityContext"] = map[string]any{"privileged": true}
	} else {
		// Code in the sandbox needs no privilege: no setuid binary may raise
		// it (allowPrivilegeEscalation), a root image gets no capability,
		// and the runtime's default seccomp profile applies. A kit whose
		// setup must install system packages (apt-get switches users and
		// changes owners) brings them in its image instead.
		container["securityContext"] = unprivileged()
	}

	podSpec := map[string]any{
		"automountServiceAccountToken":  false,
		"enableServiceLinks":            false,
		"terminationGracePeriodSeconds": int64(5),
		// A fresh volume belongs to root. The image's user must be able to
		// write to its workspace, whoever that is, so root opens it up. As the
		// directory's owner, root needs no capability to chmod it, so the
		// container keeps none and cannot write its own filesystem.
		"initContainers": []any{map[string]any{
			"name":            "workspace-init",
			"image":           in.Image,
			"command":         []any{"sh", "-c", `chmod 0777 "$1"`, "workspace-init", in.Workspace},
			"securityContext": initSecurityContext(),
			"volumeMounts":    []any{workspaceMount},
		}},
		"containers": []any{container},
		"volumes": []any{map[string]any{
			"name":      caVolume,
			"configMap": map[string]any{"name": caConfigMap},
		}},
	}
	if in.RuntimeClass != "" {
		podSpec["runtimeClassName"] = in.RuntimeClass
	}

	claimSpec := map[string]any{
		"accessModes": []any{"ReadWriteOnce"},
		"resources":   map[string]any{"requests": map[string]any{"storage": size}},
	}
	if in.StorageClass != "" {
		claimSpec["storageClassName"] = in.StorageClass
	}

	spec := map[string]any{
		// Agent Sandbox's managed default policy only allows public
		// addresses, which cuts the sandbox off from kojo-proxy. The policy
		// that forces traffic through the proxy comes with the Helm chart.
		"networkPolicyManagement": "Unmanaged",
		"podTemplate": map[string]any{
			"metadata": map[string]any{"labels": map[string]any{LabelSandbox: "true", LabelSkill: labelValue(in.Skill)}},
			"spec":     podSpec,
		},
		// The controller turns this into one volume claim per Sandbox and
		// deletes it with the Sandbox.
		"volumeClaimTemplates": []any{map[string]any{
			"metadata": map[string]any{"name": workspaceVolume},
			"spec":     claimSpec,
		}},
	}
	hash, err := specHash(spec)
	if err != nil {
		return nil, fmt.Errorf("k8s: encode SandboxTemplate: %w", err)
	}
	return newObject(extensionsGroupVersion, "SandboxTemplate", namespace, templateName(in.Skill, hash), in.Skill, spec)
}

// unprivileged is the securityContext of a sandbox container whose kit does
// not need Docker.
func unprivileged() map[string]any {
	return map[string]any{
		"allowPrivilegeEscalation": false,
		"capabilities":             map[string]any{"drop": []any{"ALL"}},
		"seccompProfile":           map[string]any{"type": "RuntimeDefault"},
	}
}

// initSecurityContext is the securityContext of the workspace init
// container: root without capabilities, on a read-only root filesystem.
func initSecurityContext() map[string]any {
	sc := unprivileged()
	sc["runAsUser"] = int64(0)
	sc["readOnlyRootFilesystem"] = true
	return sc
}

// newWarmPool builds the SandboxWarmPool that links claims to a template.
func newWarmPool(namespace, name, skill string, replicas int) (*unstructured.Unstructured, error) {
	spec := map[string]any{
		"replicas":           int64(max(replicas, 0)),
		"sandboxTemplateRef": map[string]any{"name": name},
		// Replace warm pods as soon as the template changes: a session must
		// not start on the previous revision of a skill's kit.
		"updateStrategy": map[string]any{"type": "Recreate"},
	}
	return newObject(extensionsGroupVersion, "SandboxWarmPool", namespace, name, skill, spec)
}

// newObject builds one of the driver's objects with its labels and the hash
// of its spec. The hash is how EnsureTemplate notices that an object needs to
// be written again without comparing against server-side defaults.
func newObject(apiVersion, kind, namespace, name, skill string, spec map[string]any) (*unstructured.Unstructured, error) {
	hash, err := specHash(spec)
	if err != nil {
		return nil, fmt.Errorf("k8s: encode %s: %w", kind, err)
	}
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": apiVersion,
		"kind":       kind,
		"metadata": map[string]any{
			"name":        name,
			"namespace":   namespace,
			"labels":      map[string]any{labelManagedBy: managedBy, LabelSkill: labelValue(skill)},
			"annotations": map[string]any{annSpecHash: hash},
		},
		"spec": spec,
	}}
	return obj, nil
}

// claimInput is what a SandboxClaim is built from.
type claimInput struct {
	ID          string
	WarmPool    string
	SessionID   string
	Skill       string
	Token       string
	Workspace   string
	Env         map[string]string
	Credentials []string
	Expires     time.Time
}

// newClaim builds the SandboxClaim of one sandbox. Besides binding a pod it is
// where the driver keeps what Get needs to find the sandbox again: nothing in
// it is a secret (the proxy token only selects this sandbox's policy, and the
// sandbox knows it anyway).
func newClaim(namespace string, in claimInput) (*unstructured.Unstructured, error) {
	env, err := json.Marshal(in.Env)
	if err != nil {
		return nil, fmt.Errorf("k8s: encode environment: %w", err)
	}
	annotations := map[string]any{
		annSessionID:   in.SessionID,
		annProxyToken:  in.Token,
		annWorkspace:   in.Workspace,
		annEnv:         string(env),
		annCredentials: strings.Join(in.Credentials, ","),
	}
	spec := map[string]any{
		"warmPoolRef": map[string]any{"name": in.WarmPool},
		// Annotations, not labels: the controller only lets a claim add pod
		// labels from an allowlisted domain, and the pod's labels already
		// come from the template.
		"additionalPodMetadata": map[string]any{"annotations": map[string]any{
			annPodSession:   in.SessionID,
			annPodSandboxID: in.ID,
		}},
	}
	if !in.Expires.IsZero() {
		annotations[annExpiresAt] = in.Expires.UTC().Format(time.RFC3339)
		// The backstop: the controller deletes the claim, and with it the
		// Sandbox, its pod and its volume, when kōjō did not get to it.
		spec["lifecycle"] = map[string]any{
			"shutdownTime":   in.Expires.Add(shutdownGrace).UTC().Format(time.RFC3339),
			"shutdownPolicy": "Delete",
		}
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": extensionsGroupVersion,
		"kind":       "SandboxClaim",
		"metadata": map[string]any{
			"name":      in.ID,
			"namespace": namespace,
			"labels": map[string]any{
				labelManagedBy: managedBy,
				LabelSession:   labelValue(in.SessionID),
				LabelSkill:     labelValue(in.Skill),
			},
			"annotations": annotations,
		},
		"spec": spec,
	}}, nil
}

// caEnv points the usual TLS stacks at the mounted CA bundle. Node only takes
// extra certificates, so it gets the proxy CA alone.
func caEnv() []any {
	bundle := caMountPath + "/" + caBundleKey
	env := []any{}
	for _, name := range []string{"SSL_CERT_FILE", "GIT_SSL_CAINFO", "CURL_CA_BUNDLE", "REQUESTS_CA_BUNDLE"} {
		env = append(env, map[string]any{"name": name, "value": bundle})
	}
	return append(env, map[string]any{"name": "NODE_EXTRA_CA_CERTS", "value": caMountPath + "/" + proxyCAKey})
}

// containerResources turns the kit's resources into a requests/limits map.
func containerResources(r sandbox.Resources) (map[string]any, error) {
	out := map[string]any{}
	for name, value := range map[string]string{"cpu": r.CPU, "memory": r.Memory} {
		if value == "" {
			continue
		}
		if _, err := resource.ParseQuantity(value); err != nil {
			return nil, fmt.Errorf("k8s: %s %q: %w", name, value, err)
		}
		out[name] = value
	}
	return out, nil
}

var (
	notSlug       = regexp.MustCompile(`[^a-z0-9]+`)
	notLabelValue = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
)

// slug lowercases s and replaces every run of other characters with a hyphen,
// which makes it usable in an object name.
func slug(s string) string {
	return strings.Trim(notSlug.ReplaceAllString(strings.ToLower(s), "-"), "-")
}

// labelValue makes s a valid label value: at most 63 characters of letters,
// digits, '.', '_' and '-', starting and ending with a letter or digit.
func labelValue(s string) string {
	s = notLabelValue.ReplaceAllString(s, "-")
	if len(s) > 63 {
		s = s[:63]
	}
	return strings.Trim(s, "-_.")
}
