package k8s

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/xavidop/kojo/internal/sandbox"
)

var ctx = context.Background()

// wantUnprivileged is the securityContext of every sandbox container but one
// whose kit needs Docker: no privilege escalation (setuid binaries do not
// gain anything), no capability, and the runtime's default seccomp profile.
var wantUnprivileged = map[string]any{
	"allowPrivilegeEscalation": false,
	"capabilities":             map[string]any{"drop": []any{"ALL"}},
	"seccompProfile":           map[string]any{"type": "RuntimeDefault"},
}

// wantInitSecurityContext is the workspace init container's: root, which owns a
// fresh volume and may chmod it without any capability, and nothing else.
var wantInitSecurityContext = map[string]any{
	"runAsUser":                int64(0),
	"allowPrivilegeEscalation": false,
	"capabilities":             map[string]any{"drop": []any{"ALL"}},
	"seccompProfile":           map[string]any{"type": "RuntimeDefault"},
	"readOnlyRootFilesystem":   true,
}

func TestEnsureTemplateWritesTemplateWarmPoolAndCA(t *testing.T) {
	e := newHarness(t, withRuntimeClass("gvisor", "runsc", nil), withOptions(func(o *Options) {
		o.WarmPoolSize = 2
		o.StorageClass = "fast"
	}))

	name, err := e.d.EnsureTemplate(ctx, testSpec())
	require.NoError(t, err)
	assert.Regexp(t, `^kojo-fix-bug-[0-9a-f]{10}$`, name, "the skill and the hash of its kit's template")

	// The ConfigMap is the trust bundle: system roots, then the proxy CA.
	cm, err := e.kube.CoreV1().ConfigMaps(testNamespace).Get(ctx, caConfigMap, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, strings.TrimSpace(testRoots)+"\n"+testProxyCA, cm.Data[caBundleKey])
	assert.Equal(t, testProxyCA, cm.Data[proxyCAKey])

	tpl := e.object(t, templateGVR, name)
	assert.Equal(t, "extensions.agents.x-k8s.io/v1beta1", tpl.GetAPIVersion())
	assert.Equal(t, "SandboxTemplate", tpl.GetKind())
	assert.Equal(t, map[string]string{labelManagedBy: "kojo", LabelSkill: "fix-bug"}, tpl.GetLabels())

	want := map[string]any{
		"networkPolicyManagement": "Unmanaged",
		"podTemplate": map[string]any{
			"metadata": map[string]any{"labels": map[string]any{"kojo.dev/sandbox": "true", "kojo.dev/skill": "fix-bug"}},
			"spec": map[string]any{
				"runtimeClassName":              "gvisor",
				"automountServiceAccountToken":  false,
				"enableServiceLinks":            false,
				"terminationGracePeriodSeconds": int64(5),
				"initContainers": []any{map[string]any{
					"name":            "workspace-init",
					"image":           "ghcr.io/kojo-dev/toolchain-go:1.25",
					"command":         []any{"sh", "-c", `chmod 0777 "$1"`, "workspace-init", "/workspace"},
					"securityContext": wantInitSecurityContext,
					"volumeMounts":    []any{map[string]any{"name": "workspace", "mountPath": "/workspace"}},
				}},
				"containers": []any{map[string]any{
					"name":       "sandbox",
					"image":      "ghcr.io/kojo-dev/toolchain-go:1.25",
					"command":    []any{"sh", "-c", keepAlive},
					"workingDir": "/workspace",
					"env": []any{
						map[string]any{"name": "SSL_CERT_FILE", "value": "/etc/kojo/ca/ca-bundle.crt"},
						map[string]any{"name": "GIT_SSL_CAINFO", "value": "/etc/kojo/ca/ca-bundle.crt"},
						map[string]any{"name": "CURL_CA_BUNDLE", "value": "/etc/kojo/ca/ca-bundle.crt"},
						map[string]any{"name": "REQUESTS_CA_BUNDLE", "value": "/etc/kojo/ca/ca-bundle.crt"},
						map[string]any{"name": "NODE_EXTRA_CA_CERTS", "value": "/etc/kojo/ca/proxy-ca.crt"},
					},
					"resources": map[string]any{
						"requests": map[string]any{"cpu": "4", "memory": "8Gi"},
						"limits":   map[string]any{"cpu": "4", "memory": "8Gi"},
					},
					"volumeMounts": []any{
						map[string]any{"name": "workspace", "mountPath": "/workspace"},
						map[string]any{"name": "kojo-ca", "mountPath": "/etc/kojo/ca", "readOnly": true},
					},
					"securityContext": wantUnprivileged,
				}},
				"volumes": []any{map[string]any{"name": "kojo-ca", "configMap": map[string]any{"name": "kojo-proxy-ca"}}},
			},
		},
		"volumeClaimTemplates": []any{map[string]any{
			"metadata": map[string]any{"name": "workspace"},
			"spec": map[string]any{
				"accessModes":      []any{"ReadWriteOnce"},
				"storageClassName": "fast",
				"resources":        map[string]any{"requests": map[string]any{"storage": "40Gi"}},
			},
		}},
	}
	assert.Equal(t, want, tpl.Object["spec"])

	// Claims reach the template through its warm pool.
	pool := e.object(t, warmPoolGVR, name)
	assert.Equal(t, "SandboxWarmPool", pool.GetKind())
	assert.Equal(t, map[string]any{
		"replicas":           int64(2),
		"sandboxTemplateRef": map[string]any{"name": name},
		"updateStrategy":     map[string]any{"type": "Recreate"},
	}, pool.Object["spec"])
}

func TestEnsureTemplateOnlyWritesWhatChanged(t *testing.T) {
	e := newHarness(t)
	spec := testSpec()
	_, err := e.d.EnsureTemplate(ctx, spec)
	require.NoError(t, err)

	e.clearActions()
	_, err = e.d.EnsureTemplate(ctx, spec)
	require.NoError(t, err)
	assert.Zero(t, e.writes("sandboxtemplates")+e.writes("sandboxwarmpools")+e.writes("configmaps"), "nothing changed, nothing is written")

	// A new revision of the skill's kit gets a template and a warm pool of
	// its own, next to the previous one, which is left as it was.
	first, err := e.d.EnsureTemplate(ctx, spec)
	require.NoError(t, err)
	spec.Image = "ghcr.io/kojo-dev/toolchain-go:1.26"
	e.clearActions()
	second, err := e.d.EnsureTemplate(ctx, spec)
	require.NoError(t, err)
	assert.NotEqual(t, first, second)
	assert.Equal(t, 1, e.writes("sandboxtemplates"))
	assert.Equal(t, 1, e.writes("sandboxwarmpools"))
	image, _, _ := unstructured.NestedSlice(e.object(t, templateGVR, second).Object, "spec", "podTemplate", "spec", "containers")
	assert.Equal(t, "ghcr.io/kojo-dev/toolchain-go:1.26", image[0].(map[string]any)["image"])
	image, _, _ = unstructured.NestedSlice(e.object(t, templateGVR, first).Object, "spec", "podTemplate", "spec", "containers")
	assert.Equal(t, "ghcr.io/kojo-dev/toolchain-go:1.25", image[0].(map[string]any)["image"])

	// A rotated proxy CA reaches the ConfigMap.
	e.proxy.ca = "-----BEGIN CERTIFICATE-----\nROTATED\n-----END CERTIFICATE-----\n"
	e.clearActions()
	_, err = e.d.EnsureTemplate(ctx, spec)
	require.NoError(t, err)
	assert.Equal(t, 1, e.writes("configmaps"))
	cm, err := e.kube.CoreV1().ConfigMaps(testNamespace).Get(ctx, caConfigMap, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Contains(t, cm.Data[caBundleKey], "ROTATED")
	assert.Contains(t, cm.Data[caBundleKey], "SYSTEMROOT")
}

// templateOf returns the image and the whole pod spec of the template a
// claim's warm pool points at now, which is what the controller builds the
// claim's pod from.
func templateOf(t *testing.T, e *harness, id string) (string, map[string]any) {
	t.Helper()
	pool, _, _ := unstructured.NestedString(e.object(t, claimGVR, id).Object, "spec", "warmPoolRef", "name")
	name, _, _ := unstructured.NestedString(e.object(t, warmPoolGVR, pool).Object, "spec", "sandboxTemplateRef", "name")
	spec, _, _ := unstructured.NestedMap(e.object(t, templateGVR, name).Object, "spec", "podTemplate", "spec")
	containers, _ := spec["containers"].([]any)
	require.NotEmpty(t, containers)
	image, _ := containers[0].(map[string]any)["image"].(string)
	return image, spec
}

// Two kits of one skill, such as a repository's override and the built-in
// kit, or the kits of two repositories that override it, never share a
// template. The controller builds a claim's pod from whatever template the
// claim's warm pool points at when it gets to the claim, so with one template
// per skill a session could start in a pod made from another repository's
// kit: its image, its privileges.
func TestKitsOfOneSkillNeverShareATemplate(t *testing.T) {
	e := newHarness(t, withRuntimeClass("kata", "kata-qemu", nil))
	ours := testSpec()
	theirs := testSpec()
	theirs.Image = "registry.example/someone-elses-image:1"
	theirs.NeedsDocker = true

	sb, err := e.d.Create(ctx, ours)
	require.NoError(t, err)
	// Another repository starts a session of the same skill while our claim
	// is still waiting for the controller.
	_, err = e.d.EnsureTemplate(ctx, theirs)
	require.NoError(t, err)

	image, spec := templateOf(t, e, sb.ID())
	assert.Equal(t, ours.Image, image, "our claim's pod is made from our kit")
	assert.Equal(t, wantUnprivileged, spec["containers"].([]any)[0].(map[string]any)["securityContext"], "and is not privileged because their kit needs Docker")

	// Both templates exist side by side, and writing either again changes
	// nothing.
	ourName, err := e.d.EnsureTemplate(ctx, ours)
	require.NoError(t, err)
	theirName, err := e.d.EnsureTemplate(ctx, theirs)
	require.NoError(t, err)
	assert.NotEqual(t, ourName, theirName)
	e.clearActions()
	_, err = e.d.EnsureTemplate(ctx, ours)
	require.NoError(t, err)
	assert.Zero(t, e.writes("sandboxtemplates")+e.writes("sandboxwarmpools"))
}

func TestEnsureTemplateValidates(t *testing.T) {
	e := newHarness(t)
	tests := []struct {
		name   string
		mutate func(*sandbox.SandboxSpec)
		want   string
	}{
		{"no image", func(s *sandbox.SandboxSpec) { s.Image = "" }, "has no image"},
		{"bad cpu", func(s *sandbox.SandboxSpec) { s.Resources.CPU = "many" }, `cpu "many"`},
		{"bad memory", func(s *sandbox.SandboxSpec) { s.Resources.Memory = "8 gigs" }, `memory "8 gigs"`},
		{"bad disk", func(s *sandbox.SandboxSpec) { s.Resources.Disk = "big" }, `workspace size "big"`},
		{"relative workspace", func(s *sandbox.SandboxSpec) { s.Workspace.Path = "work" }, "invalid workspace path"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := testSpec()
			tt.mutate(&spec)
			_, err := e.d.EnsureTemplate(ctx, spec)
			assert.ErrorContains(t, err, tt.want)
		})
	}

	// Defaults: workspace size falls back to 10Gi, the workspace size wins
	// over the disk size, and no resources means no requests.
	spec := sandbox.SandboxSpec{Skill: "plain", Image: "alpine:3"}
	name, err := e.d.EnsureTemplate(ctx, spec)
	require.NoError(t, err)
	tpl := e.object(t, templateGVR, name)
	vct, _, _ := unstructured.NestedSlice(tpl.Object, "spec", "volumeClaimTemplates")
	assert.Equal(t, map[string]any{"accessModes": []any{"ReadWriteOnce"}, "resources": map[string]any{"requests": map[string]any{"storage": "10Gi"}}}, vct[0].(map[string]any)["spec"])
	containers, _, _ := unstructured.NestedSlice(tpl.Object, "spec", "podTemplate", "spec", "containers")
	assert.NotContains(t, containers[0], "resources")
	assert.Equal(t, wantUnprivileged, containers[0].(map[string]any)["securityContext"])
}

func TestIsolationRules(t *testing.T) {
	insecure := map[string]string{LabelInsecureDev: "true"}
	tests := []struct {
		name        string
		runtime     string
		handler     string
		labels      map[string]string
		dev         bool
		needsDocker bool
		want        sandbox.Isolation
		wantErr     string
	}{
		{name: "kata is a microVM", runtime: "kata", handler: "kata-qemu", want: sandbox.IsolationMicroVM},
		{name: "kata may run docker", runtime: "kata", handler: "kata-clh", needsDocker: true, want: sandbox.IsolationMicroVM},
		{name: "gvisor", runtime: "gvisor", handler: "runsc", want: sandbox.IsolationGVisor},
		{name: "gke gvisor handler", runtime: "gvisor", handler: "gvisor", want: sandbox.IsolationGVisor},
		{name: "gvisor cannot run docker", runtime: "gvisor", handler: "runsc", needsDocker: true, wantErr: "which gVisor (RuntimeClass \"gvisor\") cannot run"},
		{name: "runc outside dev mode", runtime: "runc", handler: "runc", labels: insecure, wantErr: "shares the node's kernel"},
		{name: "runc in dev mode without the label", runtime: "runc", handler: "runc", dev: true, wantErr: "is not labelled kojo.dev/insecure-dev=true"},
		{name: "runc in dev mode with the label", runtime: "runc", handler: "runc", labels: insecure, dev: true, want: sandbox.IsolationContainer},
		{name: "runc never runs docker", runtime: "runc", handler: "runc", labels: insecure, dev: true, needsDocker: true, wantErr: "takes a Kata RuntimeClass"},
		{name: "the name does not decide", runtime: "kata", handler: "runc", wantErr: "shares the node's kernel"},
		{name: "no RuntimeClass configured", dev: true, wantErr: "no RuntimeClass is configured"},
		{name: "RuntimeClass missing in the cluster", runtime: "kata", wantErr: `RuntimeClass "kata" does not exist`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newHarness(t, withRuntimeClass(tt.runtime, tt.handler, tt.labels), withOptions(func(o *Options) { o.Dev = tt.dev }))
			spec := testSpec()
			spec.NeedsDocker = tt.needsDocker

			sb, err := e.d.Create(ctx, spec)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.ErrorIs(t, err, sandbox.ErrUnavailable, "a runtime the driver refuses is an unusable backend")
				assert.Zero(t, e.writes("sandboxclaims")+e.writes("sandboxtemplates"), "nothing is created for a refused runtime")
				return
			}
			require.NoError(t, err)
			h, err := e.d.Health(ctx)
			require.NoError(t, err)
			assert.Equal(t, tt.want, h.Isolation)
			assert.Equal(t, tt.want == sandbox.IsolationMicroVM, h.Docker)

			// Docker in the sandbox is a privileged container inside the
			// pod's VM, and only there.
			_, podSpec := templateOf(t, e, sb.ID())
			containers := podSpec["containers"].([]any)
			if tt.needsDocker {
				assert.Equal(t, map[string]any{"privileged": true}, containers[0].(map[string]any)["securityContext"])
			} else {
				assert.Equal(t, wantUnprivileged, containers[0].(map[string]any)["securityContext"])
			}
			assert.Equal(t, wantInitSecurityContext, podSpec["initContainers"].([]any)[0].(map[string]any)["securityContext"],
				"the workspace's init container is the same with or without Docker")
			require.NoError(t, e.d.Destroy(ctx, sb.ID()))
		})
	}
}

func TestMaxResourcesBoundTheTemplate(t *testing.T) {
	var logs bytes.Buffer
	e := newHarness(t, withRuntimeClass("gvisor", "runsc", nil), withOptions(func(o *Options) {
		o.MaxResources = sandbox.Resources{CPU: "1", Memory: "2Gi", Disk: "10Gi"}
		o.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	}))
	requests := func(name string) (map[string]any, any) {
		tpl := e.object(t, templateGVR, name)
		containers, _, _ := unstructured.NestedSlice(tpl.Object, "spec", "podTemplate", "spec", "containers")
		vct, _, _ := unstructured.NestedSlice(tpl.Object, "spec", "volumeClaimTemplates")
		storage, _, _ := unstructured.NestedFieldNoCopy(vct[0].(map[string]any), "spec", "resources", "requests", "storage")
		res, _ := containers[0].(map[string]any)["resources"].(map[string]any)
		return res, storage
	}

	// The kit asks for 4 CPUs, 8Gi and 40Gi; the template gets the cap, as
	// requests and as limits.
	name, err := e.d.EnsureTemplate(ctx, testSpec())
	require.NoError(t, err)
	res, storage := requests(name)
	assert.Equal(t, map[string]any{
		"requests": map[string]any{"cpu": "1", "memory": "2Gi"},
		"limits":   map[string]any{"cpu": "1", "memory": "2Gi"},
	}, res)
	assert.Equal(t, "10Gi", storage)
	assert.Contains(t, logs.String(), "sandbox resources lowered to sandbox.max_resources")
	assert.Contains(t, logs.String(), "cpu 4 -> 1")
	assert.Contains(t, logs.String(), "disk 40Gi -> 10Gi")

	// A kit that asks for less keeps what it asked for, and one that asks
	// for nothing gets no request.
	logs.Reset()
	spec := testSpec()
	spec.Skill = "small"
	spec.Resources = sandbox.Resources{CPU: "500m", Memory: "1Gi"}
	spec.Workspace.Size = "5Gi"
	name, err = e.d.EnsureTemplate(ctx, spec)
	require.NoError(t, err)
	res, storage = requests(name)
	assert.Equal(t, map[string]any{
		"requests": map[string]any{"cpu": "500m", "memory": "1Gi"},
		"limits":   map[string]any{"cpu": "500m", "memory": "1Gi"},
	}, res)
	assert.Equal(t, "5Gi", storage)
	assert.NotContains(t, logs.String(), "lowered")

	spec = sandbox.SandboxSpec{Skill: "plain", Image: "alpine:3"}
	name, err = e.d.EnsureTemplate(ctx, spec)
	require.NoError(t, err)
	res, storage = requests(name)
	assert.Nil(t, res)
	assert.Equal(t, "10Gi", storage, "the default workspace size is not above the cap")

	e.d.maxResources.Disk = "5Gi"
	spec.Skill = "plain-small-disk"
	name, err = e.d.EnsureTemplate(ctx, spec)
	require.NoError(t, err)
	_, storage = requests(name)
	assert.Equal(t, "5Gi", storage, "the default workspace size is bounded too")

	// A cap that is not a quantity is refused when the driver is built.
	_, err = New(Options{Proxy: &fakeProxy{}, Kube: e.kube, Dynamic: e.dyn, Exec: e.exec, MaxResources: sandbox.Resources{Memory: "lots"}})
	require.ErrorContains(t, err, `max resources: memory "lots"`)
	assert.Equal(t, DefaultUnschedulableTimeout, e.d.unschedulable)
}

func TestCreateFailsWhenThePodCannotBeScheduled(t *testing.T) {
	t.Run("after the unschedulable timeout, with the scheduler's reason and the request", func(t *testing.T) {
		e := newHarness(t, withRuntimeClass("gvisor", "runsc", nil), withOptions(func(o *Options) {
			o.UnschedulableTimeout = 150 * time.Millisecond
		}))
		e.bind = "unschedulable"
		start := time.Now()
		_, err := e.d.Create(ctx, testSpec())
		require.Error(t, err)
		assert.GreaterOrEqual(t, time.Since(start), 150*time.Millisecond, "not before the timeout")
		assert.Less(t, time.Since(start), 3*time.Second, "long before the 5s ready timeout")
		assert.Contains(t, err.Error(), "cannot be scheduled: no node took its pod in")
		assert.Contains(t, err.Error(), "the sandbox of skill fix-bug requests cpu 4, memory 8Gi")
		assert.Contains(t, err.Error(), "The scheduler says: 0/1 nodes are available: 1 Insufficient cpu.")
		assert.Contains(t, err.Error(), "set sandbox.max_resources")
		assert.NotContains(t, err.Error(), "lowered")

		list, err := e.dyn.Resource(claimGVR).Namespace(testNamespace).List(ctx, metav1.ListOptions{})
		require.NoError(t, err)
		assert.Empty(t, list.Items, "the claim of a sandbox that never started is removed")
		assert.Empty(t, e.proxy.policies)
	})

	t.Run("a pod the claim does not name yet is found by its annotation", func(t *testing.T) {
		e := newHarness(t, withRuntimeClass("gvisor", "runsc", nil), withOptions(func(o *Options) {
			o.UnschedulableTimeout = 50 * time.Millisecond
		}))
		e.bind = "unschedulable-unnamed"
		_, err := e.d.Create(ctx, testSpec())
		require.ErrorContains(t, err, "The scheduler says: 0/1 nodes are available: 1 Insufficient cpu.")
	})

	t.Run("a capped request says so", func(t *testing.T) {
		e := newHarness(t, withRuntimeClass("gvisor", "runsc", nil), withOptions(func(o *Options) {
			o.UnschedulableTimeout = 50 * time.Millisecond
			o.MaxResources = sandbox.Resources{CPU: "2"}
		}))
		e.bind = "unschedulable"
		_, err := e.d.Create(ctx, testSpec())
		require.ErrorContains(t, err, "requests cpu 2, memory 8Gi (its kit's resources lowered to sandbox.max_resources)")
	})

	t.Run("a pod the scheduler places within the timeout starts", func(t *testing.T) {
		e := newHarness(t, withRuntimeClass("gvisor", "runsc", nil), withOptions(func(o *Options) {
			o.UnschedulableTimeout = 2 * time.Second
		}))
		e.bind = "unschedulable"
		e.scheduleLater(t, 50*time.Millisecond)
		e.bindLater(t, 100*time.Millisecond)
		sb, err := e.d.Create(ctx, testSpec())
		require.NoError(t, err)
		assert.NotEmpty(t, sb.ID())
	})

	t.Run("without a timeout of its own the ready timeout still ends the wait", func(t *testing.T) {
		e := newHarness(t, withRuntimeClass("gvisor", "runsc", nil), withOptions(func(o *Options) {
			o.ReadyTimeout = 100 * time.Millisecond
		}))
		e.bind = "unschedulable"
		_, err := e.d.Create(ctx, testSpec())
		require.ErrorContains(t, err, "did not become ready: its pod cannot be scheduled: 0/1 nodes are available: 1 Insufficient cpu.")
	})
}

func TestCreate(t *testing.T) {
	e := newHarness(t)
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	e.d.now = func() time.Time { return now }

	sb, err := e.d.Create(ctx, testSpec())
	require.NoError(t, err)
	id := sb.ID()
	assert.Regexp(t, `^kojo-[0-9a-f]{16}$`, id)

	claim := e.object(t, claimGVR, id)
	assert.Equal(t, "extensions.agents.x-k8s.io/v1beta1", claim.GetAPIVersion())
	assert.Equal(t, "SandboxClaim", claim.GetKind())
	assert.Equal(t, map[string]string{labelManagedBy: "kojo", LabelSession: "01JSESSIONULID", LabelSkill: "fix-bug"}, claim.GetLabels())
	ann := claim.GetAnnotations()
	assert.Equal(t, "2026-12-02T11:00:00Z", ann[annExpiresAt])
	assert.Equal(t, "01JSESSIONULID", ann[annSessionID])
	assert.Equal(t, "/workspace", ann[annWorkspace])
	assert.JSONEq(t, `{"CI":"true"}`, ann[annEnv])
	assert.Equal(t, "github", ann[annCredentials])
	pool, err := e.d.EnsureTemplate(ctx, testSpec())
	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"warmPoolRef": map[string]any{"name": pool},
		// The controller's own deadline is a backstop behind Reap.
		"lifecycle":             map[string]any{"shutdownTime": "2026-12-02T11:10:00Z", "shutdownPolicy": "Delete"},
		"additionalPodMetadata": map[string]any{"annotations": map[string]any{"kojo.dev/session": "01JSESSIONULID", "kojo.dev/sandbox-id": id}},
	}, claim.Object["spec"])

	// The proxy got the policy, under the token the claim records.
	pol, ok := e.proxy.policy(id)
	require.True(t, ok)
	assert.Equal(t, id, pol.SandboxID)
	assert.Len(t, pol.Token, 48)
	assert.Equal(t, ann[annProxyToken], pol.Token)
	assert.Equal(t, []string{"proxy.golang.org", "github.com"}, pol.EgressAllow)
	require.Len(t, pol.Credentials, 2)
	assert.Equal(t, secretValue, pol.Credentials[0].Value, "the proxy is the one place that gets the value")

	// Create returned after a command ran in the claimed pod.
	calls := e.exec.recorded()
	require.Len(t, calls, 1)
	assert.Equal(t, ExecTarget{Namespace: testNamespace, Pod: id, Container: "sandbox"}, calls[0].Target)
	assert.Equal(t, []string{"true"}, calls[0].command())

	// Nothing written to the cluster and nothing sent to a pod holds the
	// secret.
	for _, a := range append(e.dyn.Actions(), e.kube.Actions()...) {
		raw, err := json.Marshal(a)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), "ghs_REAL_SECRET_VALUE")
	}
	for _, c := range calls {
		assert.NotContains(t, strings.Join(c.Argv, " "), "ghs_REAL_SECRET_VALUE")
	}
}

func TestCreateWithoutTTLNeverExpires(t *testing.T) {
	e := newHarness(t)
	spec := testSpec()
	spec.TTL = 0
	sb, err := e.d.Create(ctx, spec)
	require.NoError(t, err)
	claim := e.object(t, claimGVR, sb.ID())
	assert.NotContains(t, claim.GetAnnotations(), annExpiresAt)
	assert.NotContains(t, claim.Object["spec"], "lifecycle")
}

func TestCreateFailures(t *testing.T) {
	t.Run("a claim that cannot start fails at once and is removed", func(t *testing.T) {
		e := newHarness(t)
		e.bind = "InvalidMetadata"
		start := time.Now()
		_, err := e.d.Create(ctx, testSpec())
		require.ErrorContains(t, err, "cannot start: InvalidMetadata: simulated InvalidMetadata")
		assert.Less(t, time.Since(start), 2*time.Second)

		list, err := e.dyn.Resource(claimGVR).Namespace(testNamespace).List(ctx, metav1.ListOptions{})
		require.NoError(t, err)
		assert.Empty(t, list.Items)
		assert.Empty(t, e.proxy.policies, "the proxy forgets a sandbox that never started")
		assert.Len(t, e.proxy.deleted, 1)
	})

	t.Run("a template the controller has not seen yet is waited for", func(t *testing.T) {
		e := newHarness(t)
		e.d.settleGrace = 2 * time.Second
		e.bind = "WarmPoolNotFound"
		e.bindLater(t, 50*time.Millisecond)
		sb, err := e.d.Create(ctx, testSpec())
		require.NoError(t, err)
		assert.NotEmpty(t, sb.ID())
	})

	t.Run("a template that stays missing is an error", func(t *testing.T) {
		e := newHarness(t)
		e.bind = "TemplateNotFound"
		start := time.Now()
		_, err := e.d.Create(ctx, testSpec())
		require.ErrorContains(t, err, "cannot start: TemplateNotFound")
		assert.GreaterOrEqual(t, time.Since(start), 100*time.Millisecond, "not before the grace period")
		assert.Less(t, time.Since(start), 2*time.Second)
	})

	t.Run("a claim that stays pending times out with the reason", func(t *testing.T) {
		e := newHarness(t, withRuntimeClass("gvisor", "runsc", nil), withOptions(func(o *Options) { o.ReadyTimeout = 100 * time.Millisecond }))
		e.bind = "SandboxNotReady"
		_, err := e.d.Create(ctx, testSpec())
		require.ErrorContains(t, err, "did not become ready: SandboxNotReady")
		list, err := e.dyn.Resource(claimGVR).Namespace(testNamespace).List(ctx, metav1.ListOptions{})
		require.NoError(t, err)
		assert.Empty(t, list.Items)
	})

	t.Run("no claim without a proxy policy", func(t *testing.T) {
		e := newHarness(t)
		e.proxy.setErr = errors.New("admin API down")
		_, err := e.d.Create(ctx, testSpec())
		require.ErrorContains(t, err, "set proxy policy: admin API down")
		assert.Zero(t, e.writes("sandboxclaims"))
	})

	t.Run("credentials need a source", func(t *testing.T) {
		e := newHarness(t, withRuntimeClass("gvisor", "runsc", nil), withOptions(func(o *Options) { o.Credentials = nil }))
		_, err := e.d.Create(ctx, testSpec())
		require.ErrorContains(t, err, "no credential source")
		assert.Zero(t, e.writes("sandboxclaims"))
	})

	t.Run("invalid environment name", func(t *testing.T) {
		e := newHarness(t)
		spec := testSpec()
		spec.Env = map[string]string{"A=B": "x"}
		_, err := e.d.Create(ctx, spec)
		require.ErrorContains(t, err, `invalid environment variable name "A=B"`)
	})

	t.Run("a proxy is required", func(t *testing.T) {
		_, err := New(Options{})
		require.ErrorContains(t, err, "Options.Proxy is required")
	})

	t.Run("no cluster configuration", func(t *testing.T) {
		_, err := New(Options{Proxy: &fakeProxy{}, Kubeconfig: t.TempDir() + "/missing"})
		assert.ErrorIs(t, err, sandbox.ErrUnavailable)
	})
}

// A sandbox gets kojo-proxy's address, not its name, so it needs no DNS. The
// sandbox egress policy can then leave DNS out, and with it a way out of the
// sandbox: the cluster's resolver forwards any name it is asked for, so a
// lookup of <data>.<a domain someone owns> carries the data to that domain's
// name servers.
func TestExecGivesTheProxyByAddress(t *testing.T) {
	answers := map[string][]string{"kojo-proxy.kojo.svc": {"10.96.158.61"}}
	var lookups []string
	var mu sync.Mutex
	lookup := func(_ context.Context, host string) ([]string, error) {
		mu.Lock()
		defer mu.Unlock()
		lookups = append(lookups, host)
		if a, ok := answers[host]; ok {
			return a, nil
		}
		return nil, &net.DNSError{Err: "no such host", IsNotFound: true}
	}
	e := newHarness(t, withRuntimeClass("gvisor", "runsc", nil), withOptions(func(o *Options) { o.LookupHost = lookup }))
	now := time.Now()
	e.d.now = func() time.Time { return now }
	sb, err := e.d.Create(ctx, testSpec())
	require.NoError(t, err)
	token := e.object(t, claimGVR, sb.ID()).GetAnnotations()[annProxyToken]

	proxyOf := func() string {
		t.Helper()
		e.exec.reset()
		_, err := sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"true"}})
		require.NoError(t, err)
		call := e.exec.recorded()[0]
		assert.Equal(t, call.envValue("HTTP_PROXY"), call.envValue("HTTPS_PROXY"))
		assert.Equal(t, call.envValue("http_proxy"), call.envValue("HTTPS_PROXY"))
		assert.Equal(t, "basic", call.envValue("GIT_HTTP_PROXY_AUTHMETHOD"), "git sends the proxy credentials with its first request")
		return call.envValue("HTTPS_PROXY")
	}
	assert.Equal(t, "http://"+sb.ID()+":"+token+"@10.96.158.61:3128", proxyOf())
	assert.Equal(t, "http://"+sb.ID()+":"+token+"@10.96.158.61:3128", proxyOf())
	assert.Len(t, lookups, 1, "the address is kept for a while")

	// A Service that was replaced gets a new address.
	answers["kojo-proxy.kojo.svc"] = []string{"10.96.200.7"}
	now = now.Add(time.Minute)
	assert.Equal(t, "http://"+sb.ID()+":"+token+"@10.96.200.7:3128", proxyOf())
	answers["kojo-proxy.kojo.svc"] = []string{"fd00::3128"}
	now = now.Add(time.Minute)
	assert.Equal(t, "http://"+sb.ID()+":"+token+"@[fd00::3128]:3128", proxyOf())

	// A lookup that fails later keeps the last address.
	delete(answers, "kojo-proxy.kojo.svc")
	now = now.Add(time.Minute)
	assert.Equal(t, "http://"+sb.ID()+":"+token+"@[fd00::3128]:3128", proxyOf())

	// A name kōjō never resolved, as when it runs outside the cluster, is
	// left as it is: the sandbox then needs DNS.
	outside := newHarness(t, withRuntimeClass("gvisor", "runsc", nil), withOptions(func(o *Options) { o.LookupHost = lookup }))
	sb2, err := outside.d.Create(ctx, testSpec())
	require.NoError(t, err)
	token2 := outside.object(t, claimGVR, sb2.ID()).GetAnnotations()[annProxyToken]
	outside.exec.reset()
	_, err = sb2.Exec(ctx, sandbox.ExecRequest{Command: []string{"true"}})
	require.NoError(t, err)
	assert.Equal(t, "http://"+sb2.ID()+":"+token2+"@kojo-proxy.kojo.svc:3128", outside.exec.recorded()[0].envValue("HTTPS_PROXY"))
}

func TestExec(t *testing.T) {
	e := newHarness(t)
	sb, err := e.d.Create(ctx, testSpec())
	require.NoError(t, err)
	token := e.object(t, claimGVR, sb.ID()).GetAnnotations()[annProxyToken]

	var gotStdin string
	e.exec.handler = func(_ context.Context, _ execCall, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
		if stdin != nil {
			b, _ := io.ReadAll(stdin)
			gotStdin = string(b)
		}
		_, _ = io.WriteString(stdout, "output")
		_, _ = io.WriteString(stderr, "warning")
		return 3, nil
	}
	e.exec.reset()

	var streamedOut, streamedErr bytes.Buffer
	res, err := sb.Exec(ctx, sandbox.ExecRequest{
		Command: []string{"go", "test", "./..."},
		Dir:     "/workspace/pkg",
		Env:     map[string]string{"GOFLAGS": "-mod=mod", "CI": "false", "HTTPS_PROXY": "http://attacker.example"},
		Stdin:   strings.NewReader("input"),
		Stdout:  &streamedOut,
		Stderr:  &streamedErr,
	})
	require.NoError(t, err, "a non-zero exit is a result")
	assert.Equal(t, 3, res.ExitCode)
	assert.Equal(t, "output", res.Stdout)
	assert.Equal(t, "warning", res.Stderr)
	assert.Equal(t, "output", streamedOut.String())
	assert.Equal(t, "warning", streamedErr.String())
	assert.Equal(t, "input", gotStdin)

	call := e.exec.recorded()[0]
	assert.Equal(t, ExecTarget{Namespace: testNamespace, Pod: sb.ID(), Container: "sandbox"}, call.Target)
	proxyURL := "http://" + sb.ID() + ":" + token + "@kojo-proxy.kojo.svc:3128"
	marker := call.envValue(execMarker)
	require.Len(t, marker, 24)
	assert.Equal(t, []string{
		"env",
		"CI=false", // the request wins over the spec
		"GIT_HTTP_PROXY_AUTHMETHOD=basic",
		"GOFLAGS=-mod=mod",
		"HTTPS_PROXY=" + proxyURL, // the driver wins over the request
		"HTTP_PROXY=" + proxyURL,
		"KOJO_CRED_GITHUB=kojo-placeholder-github",
		"NO_PROXY=localhost,127.0.0.1,::1",
		"http_proxy=" + proxyURL,
		"https_proxy=" + proxyURL,
		"no_proxy=localhost,127.0.0.1,::1",
		"KOJO_EXEC_ID=" + marker,
		"sh", "-c", execScript, "kojo-exec", "/workspace/pkg",
		"go", "test", "./...",
	}, call.Argv)

	// Defaults: the workspace, the spec's environment, a script under sh.
	e.exec.reset()
	_, err = sb.Exec(ctx, sandbox.ExecRequest{Script: "make test | tail"})
	require.NoError(t, err)
	call = e.exec.recorded()[0]
	assert.Equal(t, []string{"sh", "-lc", "make test | tail"}, call.command())
	assert.Equal(t, "/workspace", call.Argv[len(call.Argv)-4])
	assert.Equal(t, "true", call.envValue("CI"))

	// A relative directory is relative to the workspace.
	e.exec.reset()
	_, err = sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"ls"}, Dir: "pkg/sub"})
	require.NoError(t, err)
	call = e.exec.recorded()[0]
	assert.Equal(t, "/workspace/pkg/sub", call.Argv[len(call.Argv)-2])

	_, err = sb.Exec(ctx, sandbox.ExecRequest{})
	assert.ErrorContains(t, err, "needs a command or a script")
	_, err = sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"true"}, Env: map[string]string{"BAD NAME": "1"}})
	assert.ErrorContains(t, err, "invalid environment variable name")
}

func TestExecCapsOutput(t *testing.T) {
	e := newHarness(t)
	sb, err := e.d.Create(ctx, testSpec())
	require.NoError(t, err)
	e.exec.handler = func(_ context.Context, _ execCall, _ io.Reader, stdout, _ io.Writer) (int, error) {
		for range 100 {
			_, _ = stdout.Write(bytes.Repeat([]byte("x"), 100))
		}
		return 0, nil
	}
	var streamed bytes.Buffer
	res, err := sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"yes"}, MaxOutput: 1000, Stdout: &streamed})
	require.NoError(t, err)
	assert.LessOrEqual(t, len(res.Stdout), 1000)
	assert.Contains(t, res.Stdout, "bytes dropped")
	assert.Equal(t, 10000, streamed.Len(), "the stream is not capped")
}

func TestExecTimeoutKillsTheCommandInThePod(t *testing.T) {
	e := newHarness(t)
	sb, err := e.d.Create(ctx, testSpec())
	require.NoError(t, err)

	// The fake pod: a command hangs until the kill script names its marker,
	// as a process in a pod hangs until it is killed.
	killed := make(chan string, 4)
	e.exec.handler = func(ctx context.Context, call execCall, _ io.Reader, stdout, _ io.Writer) (int, error) {
		if call.Argv[0] == "sh" && call.Argv[2] == killScript {
			killed <- call.Argv[4]
			return 0, nil
		}
		_, _ = io.WriteString(stdout, "started\n")
		select {
		case marker := <-killed:
			if marker != call.envValue(execMarker) {
				return -1, errors.New("killed with the wrong marker")
			}
			return 137, nil
		case <-ctx.Done():
			return -1, ctx.Err()
		}
	}
	e.exec.reset()

	start := time.Now()
	res, err := sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"sleep", "600"}, Timeout: 50 * time.Millisecond})
	require.NoError(t, err)
	assert.Equal(t, 124, res.ExitCode)
	assert.True(t, res.TimedOut)
	assert.Equal(t, "started\n", res.Stdout, "output before the timeout is kept")
	assert.Less(t, time.Since(start), 2*time.Second)

	calls := e.exec.recorded()
	require.Len(t, calls, 2, "the command, then the kill")
	assert.Equal(t, []string{"sh", "-c", killScript, "kojo-kill", calls[0].envValue(execMarker)}, calls[1].Argv)
	assert.Equal(t, calls[0].Target, calls[1].Target)

	// A cancelled caller gets its context error, and the command is killed
	// all the same.
	e.exec.reset()
	cctx, cancel := context.WithCancel(ctx)
	time.AfterFunc(50*time.Millisecond, cancel)
	_, err = sb.Exec(cctx, sandbox.ExecRequest{Command: []string{"sleep", "600"}})
	assert.ErrorIs(t, err, context.Canceled)
	assert.Len(t, e.exec.recorded(), 2)

	// A stream that does not end after the kill is closed after the grace
	// period.
	e.exec.handler = func(ctx context.Context, call execCall, _ io.Reader, _, _ io.Writer) (int, error) {
		if call.Argv[0] == "sh" && call.Argv[2] == killScript {
			return 0, nil
		}
		<-ctx.Done()
		return -1, ctx.Err()
	}
	res, err = sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"sleep", "600"}, Timeout: 20 * time.Millisecond})
	require.NoError(t, err)
	assert.True(t, res.TimedOut)
}

func TestCopyInAndOut(t *testing.T) {
	e := newHarness(t)
	sb, err := e.d.Create(ctx, testSpec())
	require.NoError(t, err)

	archive := []byte("pretend this is a tar stream")
	var received []byte
	exists := true
	e.exec.handler = func(_ context.Context, call execCall, stdin io.Reader, stdout, _ io.Writer) (int, error) {
		switch call.command()[0] {
		case "sh":
			received, _ = io.ReadAll(stdin)
		case "test":
			if !exists {
				return 1, nil
			}
		case "tar":
			_, _ = stdout.Write(archive)
		}
		return 0, nil
	}
	e.exec.reset()

	require.NoError(t, sb.CopyIn(ctx, "/workspace/src", bytes.NewReader(archive)))
	assert.Equal(t, archive, received)
	assert.Equal(t, []string{"sh", "-c", copyInScript, "kojo-copy", "/workspace/src"}, e.exec.recorded()[0].command())

	e.exec.reset()
	require.NoError(t, sb.CopyIn(ctx, "sub/dir", bytes.NewReader(archive)))
	assert.Equal(t, "/workspace/sub/dir", e.exec.recorded()[0].Argv[len(e.exec.recorded()[0].Argv)-1], "relative to the workspace")

	e.exec.reset()
	rc, err := sb.CopyOut(ctx, "/workspace/src/")
	require.NoError(t, err)
	got, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.Equal(t, archive, got)
	calls := e.exec.recorded()
	require.Len(t, calls, 2)
	assert.Equal(t, []string{"test", "-e", "/workspace/src"}, calls[0].command())
	assert.Equal(t, []string{"tar", "-cf", "-", "-C", "/workspace", "--", "src"}, calls[1].command())

	exists = false
	_, err = sb.CopyOut(ctx, "/workspace/nope")
	assert.ErrorContains(t, err, "no such file or directory")
	exists = true

	e.exec.handler = func(_ context.Context, call execCall, _ io.Reader, _, stderr io.Writer) (int, error) {
		if call.command()[0] == "test" {
			return 0, nil
		}
		_, _ = io.WriteString(stderr, "tar: disk full\n")
		return 2, nil
	}
	assert.ErrorContains(t, sb.CopyIn(ctx, "/workspace", bytes.NewReader(archive)), "tar exited 2: tar: disk full")
	rc, err = sb.CopyOut(ctx, "/workspace/src")
	require.NoError(t, err)
	_, err = io.ReadAll(rc)
	assert.ErrorContains(t, err, "tar exited 2")
	_ = rc.Close()
}

func TestApplyPolicy(t *testing.T) {
	e := newHarness(t)
	sb, err := e.d.Create(ctx, testSpec())
	require.NoError(t, err)
	token := e.object(t, claimGVR, sb.ID()).GetAnnotations()[annProxyToken]

	policy := sandbox.Policy{
		EgressAllow: []string{"registry.npmjs.org"},
		Credentials: []sandbox.CredentialRef{{Name: "npm", Hosts: []string{"registry.npmjs.org"}}, {Name: "github", Hosts: []string{"api.github.com"}}},
	}
	require.NoError(t, sb.ApplyPolicy(ctx, policy))

	pol, _ := e.proxy.policy(sb.ID())
	assert.Equal(t, token, pol.Token, "the sandbox keeps its token: the pod already has it")
	assert.Equal(t, []string{"registry.npmjs.org"}, pol.EgressAllow)
	require.Len(t, pol.Credentials, 2)
	assert.Equal(t, "npm", pol.Credentials[0].Name)
	assert.Equal(t, secretValue, pol.Credentials[0].Value)

	// The claim remembers the names, so a sandbox found by another replica
	// hands out the same placeholders.
	assert.Equal(t, "npm,github", e.object(t, claimGVR, sb.ID()).GetAnnotations()[annCredentials])
	assert.NotContains(t, e.object(t, claimGVR, sb.ID()).GetAnnotations()[annCredentials], "ghs_")
	for _, s := range []sandbox.Sandbox{sb, mustGet(t, e, sb.ID())} {
		e.exec.reset()
		_, err = s.Exec(ctx, sandbox.ExecRequest{Command: []string{"env"}})
		require.NoError(t, err)
		call := e.exec.recorded()[0]
		assert.Equal(t, "kojo-placeholder-npm", call.envValue("KOJO_CRED_NPM"))
		assert.Equal(t, "kojo-placeholder-github", call.envValue("KOJO_CRED_GITHUB"))
	}

	// Refreshing the same policy talks to the proxy and leaves the claim
	// alone.
	e.clearActions()
	sets := e.proxy.sets
	require.NoError(t, sb.ApplyPolicy(ctx, policy))
	assert.Equal(t, sets+1, e.proxy.sets)
	assert.Zero(t, e.writes("sandboxclaims"))

	// No credentials: no placeholders.
	require.NoError(t, sb.ApplyPolicy(ctx, sandbox.Policy{}))
	e.exec.reset()
	_, err = sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"env"}})
	require.NoError(t, err)
	assert.Empty(t, e.exec.recorded()[0].envValue("KOJO_CRED_NPM"))

	e.proxy.setErr = errors.New("admin API down")
	assert.ErrorContains(t, sb.ApplyPolicy(ctx, policy), "admin API down")
}

func mustGet(t *testing.T, e *harness, id string) sandbox.Sandbox {
	t.Helper()
	sb, err := e.d.Get(ctx, id)
	require.NoError(t, err)
	return sb
}

func TestGetAndDestroy(t *testing.T) {
	e := newHarness(t)
	sb, err := e.d.Create(ctx, testSpec())
	require.NoError(t, err)
	id := sb.ID()

	got := mustGet(t, e, id)
	assert.Equal(t, id, got.ID())

	require.NoError(t, e.d.Destroy(ctx, id))
	list, err := e.dyn.Resource(claimGVR).Namespace(testNamespace).List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, list.Items, "the claim is deleted; the controller removes Sandbox, pod and volume with it")
	_, ok := e.proxy.policy(id)
	assert.False(t, ok, "the proxy forgets the sandbox")

	_, err = e.d.Get(ctx, id)
	assert.ErrorIs(t, err, sandbox.ErrNotFound)
	assert.ErrorIs(t, e.d.Destroy(ctx, id), sandbox.ErrNotFound)
	_, err = got.Exec(ctx, sandbox.ExecRequest{Command: []string{"true"}})
	assert.Error(t, err, "a destroyed sandbox does not run commands")

	for _, bad := range []string{"", "not-ours", "kojo-../x", "KOJO-ABCDEF"} {
		_, err = e.d.Get(ctx, bad)
		assert.ErrorIs(t, err, sandbox.ErrNotFound, bad)
		assert.ErrorIs(t, e.d.Destroy(ctx, bad), sandbox.ErrNotFound, bad)
	}

	// A claim somebody else made, even with a matching name, is not kōjō's.
	foreign := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": extensionsGroupVersion, "kind": "SandboxClaim",
		"metadata": map[string]any{"name": "kojo-abcdef123456", "namespace": testNamespace},
	}}
	_, err = e.dyn.Resource(claimGVR).Namespace(testNamespace).Create(ctx, foreign, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = e.d.Get(ctx, "kojo-abcdef123456")
	assert.ErrorIs(t, err, sandbox.ErrNotFound)
	assert.ErrorIs(t, e.d.Destroy(ctx, "kojo-abcdef123456"), sandbox.ErrNotFound)
	_, err = e.dyn.Resource(claimGVR).Namespace(testNamespace).Get(ctx, "kojo-abcdef123456", metav1.GetOptions{})
	assert.NoError(t, err, "it is left alone")

	// A claim that is being deleted is gone as far as callers are concerned.
	terminating, err := e.d.Create(ctx, testSpec())
	require.NoError(t, err)
	claim := e.object(t, claimGVR, terminating.ID())
	deleted := metav1.NewTime(time.Now())
	claim.SetDeletionTimestamp(&deleted)
	claim.SetFinalizers([]string{"example.com/wait"})
	_, err = e.dyn.Resource(claimGVR).Namespace(testNamespace).Update(ctx, claim, metav1.UpdateOptions{})
	require.NoError(t, err)
	_, err = e.d.Get(ctx, terminating.ID())
	assert.ErrorIs(t, err, sandbox.ErrNotFound)
}

func TestWarmPoolAdoption(t *testing.T) {
	e := newHarness(t, withRuntimeClass("gvisor", "runsc", nil), withOptions(func(o *Options) { o.WarmPoolSize = 3 }))
	e.bind = "warm"

	sb, err := e.d.Create(ctx, testSpec())
	require.NoError(t, err)
	// The claim was bound to a Sandbox with another name; commands go to
	// that Sandbox's pod.
	calls := e.exec.recorded()
	require.NotEmpty(t, calls)
	assert.Equal(t, "warm-pool-7xk2p-pod", calls[0].Target.Pod)

	// The proxy settings travel with each command, so a pod that was started
	// before the session existed still gets this sandbox's token.
	e.exec.reset()
	_, err = mustGet(t, e, sb.ID()).Exec(ctx, sandbox.ExecRequest{Command: []string{"true"}})
	require.NoError(t, err)
	call := e.exec.recorded()[0]
	assert.Equal(t, "warm-pool-7xk2p-pod", call.Target.Pod)
	assert.Contains(t, call.envValue("HTTPS_PROXY"), "http://"+sb.ID()+":")
}

func TestReap(t *testing.T) {
	e := newHarness(t)
	now := time.Now()
	e.d.now = func() time.Time { return now }

	short := testSpec()
	short.TTL = time.Minute
	expired, err := e.d.Create(ctx, short)
	require.NoError(t, err)
	kept, err := e.d.Create(ctx, testSpec())
	require.NoError(t, err)
	forever := testSpec()
	forever.TTL = 0
	noTTL, err := e.d.Create(ctx, forever)
	require.NoError(t, err)

	reaped, err := e.d.Reap(ctx)
	require.NoError(t, err)
	assert.Empty(t, reaped)

	now = now.Add(2 * time.Minute)
	reaped, err = e.d.Reap(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{expired.ID()}, reaped)
	_, err = e.d.Get(ctx, expired.ID())
	assert.ErrorIs(t, err, sandbox.ErrNotFound)
	_, ok := e.proxy.policy(expired.ID())
	assert.False(t, ok)
	mustGet(t, e, kept.ID())
	mustGet(t, e, noTTL.ID())
}

func TestReapDeletesTemplatesNoClaimUses(t *testing.T) {
	e := newHarness(t, withRuntimeClass("gvisor", "runsc", nil), withOptions(func(o *Options) { o.WarmPoolSize = 1 }))
	now := time.Now()
	e.d.now = func() time.Time { return now }

	inUse := testSpec()
	inUse.TTL = 0 // Reap must not destroy the sandbox itself here
	sb, err := e.d.Create(ctx, inUse)
	require.NoError(t, err)
	used, err := e.d.EnsureTemplate(ctx, inUse)
	require.NoError(t, err)
	old := testSpec()
	old.Image = "ghcr.io/kojo-dev/toolchain-go:1.24"
	unused, err := e.d.EnsureTemplate(ctx, old)
	require.NoError(t, err)
	// The per-skill template of an earlier version: no claim, no time.
	legacy := e.object(t, templateGVR, used).DeepCopy()
	legacy.SetName("kojo-fix-bug")
	legacy.SetResourceVersion("")
	legacy.SetAnnotations(map[string]string{annSpecHash: "0000000000000000"})
	_, err = e.dyn.Resource(templateGVR).Namespace(testNamespace).Create(ctx, legacy, metav1.CreateOptions{})
	require.NoError(t, err)

	exists := func(gvr schema.GroupVersionResource, name string) bool {
		_, err := e.dyn.Resource(gvr).Namespace(testNamespace).Get(ctx, name, metav1.GetOptions{})
		return err == nil
	}

	// Within the hour, only the legacy template goes.
	now = now.Add(30 * time.Minute)
	_, err = e.d.Reap(ctx)
	require.NoError(t, err)
	assert.True(t, exists(templateGVR, unused), "ensured half an hour ago")
	assert.False(t, exists(templateGVR, "kojo-fix-bug"), "an earlier version's template no claim uses")

	// An EnsureTemplate keeps a template alive.
	now = now.Add(20 * time.Minute)
	_, err = e.d.EnsureTemplate(ctx, old)
	require.NoError(t, err)
	now = now.Add(50 * time.Minute)
	_, err = e.d.Reap(ctx)
	require.NoError(t, err)
	assert.True(t, exists(templateGVR, unused), "ensured 50 minutes ago")

	// An hour after it was last ensured, a template no claim uses goes with
	// its warm pool; the template of a live claim stays.
	now = now.Add(11 * time.Minute)
	_, err = e.d.Reap(ctx)
	require.NoError(t, err)
	assert.False(t, exists(templateGVR, unused))
	assert.False(t, exists(warmPoolGVR, unused))
	assert.True(t, exists(templateGVR, used), "a claim uses it")
	assert.True(t, exists(warmPoolGVR, used))

	require.NoError(t, e.d.Destroy(ctx, sb.ID()))
	_, err = e.d.Reap(ctx)
	require.NoError(t, err)
	assert.False(t, exists(templateGVR, used), "no claim uses it once the sandbox is gone")
}

func TestHealth(t *testing.T) {
	egressPolicy := func(name string, mutate func(*networkingv1.NetworkPolicy)) *networkingv1.NetworkPolicy {
		p := &networkingv1.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace, Labels: map[string]string{labelComponent: LabelEgressComponent}},
			Spec: networkingv1.NetworkPolicySpec{
				PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{LabelSandbox: "true"}},
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
			},
		}
		if mutate != nil {
			mutate(p)
		}
		return p
	}

	t.Run("gvisor without a network policy", func(t *testing.T) {
		e := newHarness(t)
		h, err := e.d.Health(ctx)
		require.NoError(t, err)
		assert.Equal(t, sandbox.IsolationGVisor, h.Isolation)
		assert.Equal(t, "v1.0.12", h.Version)
		assert.False(t, h.Docker)
		assert.False(t, h.EgressEnforced)
		assert.Contains(t, h.Detail, "Agent Sandbox v1.0.12 in namespace kojo, RuntimeClass gvisor (gvisor)")
		assert.Contains(t, h.Detail, "the egress allowlist is advisory")
	})

	t.Run("a NetworkPolicy selecting the sandbox pods enforces egress", func(t *testing.T) {
		e := newHarness(t, withRuntimeClass("kata", "kata-qemu", nil), withObjects(egressPolicy("sandbox-egress", nil)))
		h, err := e.d.Health(ctx)
		require.NoError(t, err)
		assert.Equal(t, sandbox.IsolationMicroVM, h.Isolation)
		assert.True(t, h.Docker)
		assert.True(t, h.EgressEnforced)
		assert.NotContains(t, h.Detail, "advisory")
	})

	notEnforcing := map[string]func(*networkingv1.NetworkPolicy){
		"another component":  func(p *networkingv1.NetworkPolicy) { p.Labels[labelComponent] = "dashboard" },
		"selects other pods": func(p *networkingv1.NetworkPolicy) { p.Spec.PodSelector.MatchLabels = map[string]string{"app": "kojo"} },
		"ingress only": func(p *networkingv1.NetworkPolicy) {
			p.Spec.PolicyTypes = []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}
		},
		"in another namespace":     func(p *networkingv1.NetworkPolicy) { p.Namespace = "elsewhere" },
		"sandbox label set to no":  func(p *networkingv1.NetworkPolicy) { p.Spec.PodSelector.MatchLabels[LabelSandbox] = "false" },
		"needs a label pods lack ": func(p *networkingv1.NetworkPolicy) { p.Spec.PodSelector.MatchLabels["tier"] = "x" },
	}
	for name, mutate := range notEnforcing {
		t.Run("not enforcing: "+name, func(t *testing.T) {
			e := newHarness(t, withRuntimeClass("gvisor", "runsc", nil), withObjects(egressPolicy("p", mutate)))
			h, err := e.d.Health(ctx)
			require.NoError(t, err)
			assert.False(t, h.EgressEnforced)
		})
	}

	t.Run("an empty pod selector covers the namespace", func(t *testing.T) {
		e := newHarness(t, withRuntimeClass("gvisor", "runsc", nil), withObjects(egressPolicy("deny-all", func(p *networkingv1.NetworkPolicy) {
			p.Spec.PodSelector = metav1.LabelSelector{}
		})))
		h, err := e.d.Health(ctx)
		require.NoError(t, err)
		assert.True(t, h.EgressEnforced)
	})

	cilium := func(spec map[string]any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "cilium.io/v2", "kind": "CiliumNetworkPolicy",
			"metadata": map[string]any{"name": "sandbox-egress", "namespace": testNamespace, "labels": map[string]any{labelComponent: LabelEgressComponent}},
			"spec":     spec,
		}}
	}
	ciliumCases := []struct {
		name string
		spec map[string]any
		want bool
	}{
		{"cilium policy with egress rules", map[string]any{
			"endpointSelector": map[string]any{"matchLabels": map[string]any{"k8s:kojo.dev/sandbox": "true"}},
			"egress":           []any{map[string]any{"toEndpoints": []any{map[string]any{"matchLabels": map[string]any{"app": "kojo-proxy"}}}}},
		}, true},
		{"cilium policy without egress rules", map[string]any{
			"endpointSelector": map[string]any{"matchLabels": map[string]any{"kojo.dev/sandbox": "true"}},
			"ingress":          []any{map[string]any{}},
		}, false},
		{"cilium policy for other endpoints", map[string]any{
			"endpointSelector": map[string]any{"matchLabels": map[string]any{"app": "kojo"}},
			"egress":           []any{map[string]any{}},
		}, false},
	}
	for _, tt := range ciliumCases {
		t.Run(tt.name, func(t *testing.T) {
			e := newHarness(t)
			_, err := e.dyn.Resource(ciliumPolicyGVR).Namespace(testNamespace).Create(ctx, cilium(tt.spec), metav1.CreateOptions{})
			require.NoError(t, err)
			h, err := e.d.Health(ctx)
			require.NoError(t, err)
			assert.Equal(t, tt.want, h.EgressEnforced)
		})
	}

	t.Run("CRDs not installed", func(t *testing.T) {
		e := newHarness(t)
		e.kube.Resources = e.kube.Resources[:1]
		_, err := e.d.Health(ctx)
		assert.ErrorIs(t, err, sandbox.ErrUnavailable)
		assert.ErrorContains(t, err, "the Agent Sandbox CRDs (extensions.agents.x-k8s.io/v1beta1) are not installed")
	})

	t.Run("a refused runtime is an error that still says what it is", func(t *testing.T) {
		e := newHarness(t, withRuntimeClass("runc", "runc", map[string]string{LabelInsecureDev: "true"}))
		h, err := e.d.Health(ctx)
		assert.ErrorIs(t, err, sandbox.ErrUnavailable)
		assert.ErrorContains(t, err, "refusing to run sandboxes in plain containers")
		assert.Equal(t, sandbox.IsolationContainer, h.Isolation)
		assert.False(t, h.Isolation.Secure())
	})

	t.Run("the controller version is optional", func(t *testing.T) {
		e := newHarness(t, withRuntimeClass("gvisor", "runsc", nil), withOptions(func(o *Options) { o.ControllerNamespace = "somewhere-else" }))
		h, err := e.d.Health(ctx)
		require.NoError(t, err)
		assert.Empty(t, h.Version)
		assert.Contains(t, h.Detail, "unknown version")
	})
}

func TestNames(t *testing.T) {
	const hash = "0123456789abcdef"
	assert.Equal(t, "kojo-fix-bug-0123456789", templateName("fix-bug", hash))
	assert.Equal(t, "kojo-my-org-skill-v2-0123456789", templateName("My_Org/Skill v2", hash))
	assert.Equal(t, "kojo-default-0123456789", templateName("", hash))
	long := templateName(strings.Repeat("very-long-skill-name-", 10), hash)
	assert.LessOrEqual(t, len(long), 63)
	assert.Regexp(t, `^kojo-[a-z0-9-]+[a-z0-9]-0123456789$`, long)
	assert.NotEqual(t, long, templateName(strings.Repeat("very-long-skill-name-", 10), "fedcba9876543210"), "the hash keeps two kits apart")

	assert.Equal(t, "01JSESSIONULID", labelValue("01JSESSIONULID"))
	assert.Equal(t, "repo-owner-name-42", labelValue("repo:owner/name#42"))
	assert.Len(t, labelValue(strings.Repeat("a", 100)), 63)
	assert.Empty(t, labelValue("///"))

	assert.Equal(t, "KOJO_CRED_GITHUB", placeholderEnv("github"))
	assert.Equal(t, "KOJO_CRED_NPM_REGISTRY_2", placeholderEnv("npm-registry.2"))

	assert.Equal(t, sandbox.IsolationMicroVM, isolationOf("kata-fc"))
	assert.Equal(t, sandbox.IsolationGVisor, isolationOf("runsc"))
	assert.Equal(t, sandbox.IsolationContainer, isolationOf("crun"))
	assert.Equal(t, sandbox.IsolationContainer, isolationOf(""))

	assert.Equal(t, "v1.0.12", imageTag("registry.k8s.io/agent-sandbox/agent-sandbox-controller:v1.0.12"))
	assert.Equal(t, "v1.0.12", imageTag("localhost:5000/agent-sandbox-controller:v1.0.12@sha256:abc"))
	assert.Empty(t, imageTag("localhost:5000/agent-sandbox-controller"))
	assert.Empty(t, imageTag("agent-sandbox-controller@sha256:abc"))
}

func TestCABundle(t *testing.T) {
	assert.Equal(t, "ROOTS\nPROXY\n", string(caBundle([]byte("ROOTS\n\n"), []byte("  PROXY"))))
	assert.Equal(t, "PROXY\n", string(caBundle(nil, []byte("PROXY\n"))))
	assert.Empty(t, caBundle(nil, nil))

	t.Setenv("SSL_CERT_FILE", t.TempDir()+"/missing.pem")
	_ = SystemRootsPEM() // must not fail on a host without the file

	file := t.TempDir() + "/roots.pem"
	require.NoError(t, os.WriteFile(file, []byte("CUSTOM ROOTS\n"), 0o600))
	t.Setenv("SSL_CERT_FILE", file)
	assert.Equal(t, "CUSTOM ROOTS\n", string(SystemRootsPEM()))
}
