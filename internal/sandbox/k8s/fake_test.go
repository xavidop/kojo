package k8s

import (
	"context"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/xavidop/kojo/internal/proxy"
	"github.com/xavidop/kojo/internal/sandbox"
)

const (
	testNamespace = "kojo"
	testProxyURL  = "http://kojo-proxy.kojo.svc:3128"
	testProxyCA   = "-----BEGIN CERTIFICATE-----\nPROXYCA\n-----END CERTIFICATE-----\n"
	testRoots     = "-----BEGIN CERTIFICATE-----\nSYSTEMROOT\n-----END CERTIFICATE-----\n"
	// secretValue must never reach the cluster or a pod.
	secretValue = "Bearer ghs_REAL_SECRET_VALUE"
	// unschedulableMessage is the scheduler's message on a pod that no node
	// of a one-node cluster has room for.
	unschedulableMessage = "0/1 nodes are available: 1 Insufficient cpu. preemption: 0/1 nodes are available: 1 No preemption victims found for incoming pod."
)

// fakeProxy is a proxy.Controller that records policies.
type fakeProxy struct {
	mu       sync.Mutex
	policies map[string]proxy.Policy
	sets     int
	deleted  []string
	ca       string
	setErr   error
}

func (p *fakeProxy) Set(_ context.Context, pol proxy.Policy) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.setErr != nil {
		return p.setErr
	}
	if p.policies == nil {
		p.policies = map[string]proxy.Policy{}
	}
	p.policies[pol.SandboxID] = pol
	p.sets++
	return nil
}

func (p *fakeProxy) Delete(_ context.Context, id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.policies, id)
	p.deleted = append(p.deleted, id)
	return nil
}

func (p *fakeProxy) Endpoint(context.Context) (proxy.Endpoint, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ca := p.ca
	if ca == "" {
		ca = testProxyCA
	}
	return proxy.Endpoint{URL: testProxyURL, CACertPEM: []byte(ca)}, nil
}

func (p *fakeProxy) policy(id string) (proxy.Policy, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pol, ok := p.policies[id]
	return pol, ok
}

// execCall is one command the driver ran in a pod.
type execCall struct {
	Target ExecTarget
	Argv   []string
}

// command returns what follows the wrapper: the argv the caller asked for.
func (c execCall) command() []string {
	i := slices.Index(c.Argv, "kojo-exec")
	if i < 0 {
		return c.Argv
	}
	return c.Argv[i+2:]
}

// env returns the NAME=VALUE arguments of the wrapper.
func (c execCall) env() []string {
	if len(c.Argv) == 0 || c.Argv[0] != "env" {
		return nil
	}
	return c.Argv[1:slices.Index(c.Argv, "sh")]
}

func (c execCall) envValue(name string) string {
	for _, kv := range c.env() {
		if v, ok := strings.CutPrefix(kv, name+"="); ok {
			return v
		}
	}
	return ""
}

// fakeExec is an Executor that records calls.
type fakeExec struct {
	mu    sync.Mutex
	calls []execCall
	// handler, when set, runs the command. command is the unwrapped argv.
	handler func(ctx context.Context, call execCall, stdin io.Reader, stdout, stderr io.Writer) (int, error)
}

func (e *fakeExec) Exec(ctx context.Context, target ExecTarget, argv []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	call := execCall{Target: target, Argv: slices.Clone(argv)}
	e.mu.Lock()
	e.calls = append(e.calls, call)
	handler := e.handler
	e.mu.Unlock()
	if handler != nil {
		return handler(ctx, call, stdin, stdout, stderr)
	}
	return 0, nil
}

func (e *fakeExec) recorded() []execCall {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.calls)
}

func (e *fakeExec) reset() {
	e.mu.Lock()
	e.calls = nil
	e.mu.Unlock()
}

// harness is a driver wired to client-go fakes, with a reactor standing in for
// the Agent Sandbox controller.
type harness struct {
	d     *Driver
	kube  *k8sfake.Clientset
	dyn   *dynamicfake.FakeDynamicClient
	proxy *fakeProxy
	exec  *fakeExec

	mu sync.Mutex
	// bind is what the fake controller does with a new claim: "cold" binds
	// it to a Sandbox of its own name, "warm" to an adopted one, anything
	// else leaves the claim pending with that Ready=False reason.
	bind string
}

type harnessOption func(*Options, *[]runtime.Object)

func withRuntimeClass(name, handler string, labels map[string]string) harnessOption {
	return func(o *Options, objs *[]runtime.Object) {
		o.RuntimeClass = name
		if handler != "" {
			*objs = append(*objs, &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}, Handler: handler})
		}
	}
}

func withOptions(f func(*Options)) harnessOption {
	return func(o *Options, _ *[]runtime.Object) { f(o) }
}

func withObjects(extra ...runtime.Object) harnessOption {
	return func(_ *Options, objs *[]runtime.Object) { *objs = append(*objs, extra...) }
}

var testCreds = sandbox.CredentialSourceFunc(func(_ context.Context, _ string, ref sandbox.CredentialRef) ([]sandbox.HostCredential, error) {
	var out []sandbox.HostCredential
	for _, h := range ref.Hosts {
		out = append(out, sandbox.HostCredential{Name: ref.Name, Host: h, Header: "Authorization", Value: secretValue, Placeholder: sandbox.Placeholder(ref.Name)})
	}
	return out, nil
})

// newHarness builds a driver on a gVisor RuntimeClass unless an option says
// otherwise.
func newHarness(t *testing.T, opts ...harnessOption) *harness {
	t.Helper()
	e := &harness{proxy: &fakeProxy{}, exec: &fakeExec{}, bind: "cold"}
	o := Options{
		Namespace:      testNamespace,
		Proxy:          e.proxy,
		Credentials:    testCreds,
		Exec:           e.exec,
		ReadyTimeout:   5 * time.Second,
		PollInterval:   5 * time.Millisecond,
		SystemRootsPEM: []byte(testRoots),
		// The proxy's name does not resolve, as outside a cluster: the
		// sandbox gets the name. Tests of the address set their own.
		LookupHost: func(context.Context, string) ([]string, error) {
			return nil, &net.DNSError{Err: "no such host", IsNotFound: true}
		},
	}
	objs := []runtime.Object{
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: controllerDeployment, Namespace: DefaultControllerNamespace},
			Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Name: "agent-sandbox-controller", Image: "registry.k8s.io/agent-sandbox/agent-sandbox-controller:v1.0.12"},
			}}}},
		},
	}
	if len(opts) == 0 {
		opts = []harnessOption{withRuntimeClass("gvisor", "runsc", nil)}
	}
	for _, opt := range opts {
		opt(&o, &objs)
	}

	e.kube = k8sfake.NewClientset(objs...)
	e.kube.Resources = []*metav1.APIResourceList{{GroupVersion: coreGroupVersion}, {GroupVersion: extensionsGroupVersion}}
	e.dyn = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		sandboxGVR:      "SandboxList",
		templateGVR:     "SandboxTemplateList",
		warmPoolGVR:     "SandboxWarmPoolList",
		claimGVR:        "SandboxClaimList",
		ciliumPolicyGVR: "CiliumNetworkPolicyList",
	})
	e.dyn.PrependReactor("create", "sandboxclaims", e.controller)
	o.Kube, o.Dynamic = e.kube, e.dyn

	d, err := New(o)
	require.NoError(t, err)
	d.killGrace = 20 * time.Millisecond
	d.settleGrace = 100 * time.Millisecond
	e.d = d
	return e
}

// controller plays the Agent Sandbox controller for a new claim.
func (e *harness) controller(action k8stesting.Action) (bool, runtime.Object, error) {
	claim := action.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured)
	e.mu.Lock()
	bind := e.bind
	e.mu.Unlock()

	if bind == "unschedulable" || bind == "unschedulable-unnamed" {
		// The controller made the Sandbox and its pod, and the scheduler
		// finds no node with room for the pod. "unschedulable-unnamed"
		// leaves the Sandbox out of the claim's status: the pod is then
		// found by the annotation the claim asks for.
		sb := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": coreGroupVersion, "kind": "Sandbox",
			"metadata": map[string]any{"name": claim.GetName(), "namespace": claim.GetNamespace()},
		}}
		if err := e.dyn.Tracker().Create(sandboxGVR, sb, claim.GetNamespace()); err != nil {
			return true, nil, err
		}
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: claim.GetName(), Namespace: claim.GetNamespace(),
				Labels:      map[string]string{LabelSandbox: "true", LabelSkill: claim.GetLabels()[LabelSkill]},
				Annotations: map[string]string{annPodSandboxID: claim.GetName()},
			},
			Status: corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{{
				Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable,
				Message: unschedulableMessage,
			}}},
		}
		if _, err := e.kube.CoreV1().Pods(claim.GetNamespace()).Create(context.Background(), pod, metav1.CreateOptions{}); err != nil {
			return true, nil, err
		}
		_ = unstructured.SetNestedSlice(claim.Object, []any{map[string]any{
			"type": "Ready", "status": "False", "reason": "SandboxNotReady", "message": "Sandbox is not ready",
		}}, "status", "conditions")
		if bind == "unschedulable" {
			_ = unstructured.SetNestedField(claim.Object, claim.GetName(), "status", "sandbox", "name")
		}
		return false, nil, nil
	}

	if bind != "cold" && bind != "warm" {
		_ = unstructured.SetNestedSlice(claim.Object, []any{map[string]any{
			"type": "Ready", "status": "False", "reason": bind, "message": "simulated " + bind,
		}}, "status", "conditions")
		return false, nil, nil
	}

	sandboxName := claim.GetName()
	annotations := map[string]any{}
	if bind == "warm" {
		// An adopted Sandbox keeps the warm pool's name, and one adopted by
		// an older controller names its pod in an annotation.
		sandboxName = "warm-pool-7xk2p"
		annotations[annLegacyPodName] = "warm-pool-7xk2p-pod"
	}
	sb := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": coreGroupVersion,
		"kind":       "Sandbox",
		"metadata":   map[string]any{"name": sandboxName, "namespace": claim.GetNamespace(), "annotations": annotations},
	}}
	if err := e.dyn.Tracker().Create(sandboxGVR, sb, claim.GetNamespace()); err != nil {
		return true, nil, err
	}
	_ = unstructured.SetNestedSlice(claim.Object, []any{map[string]any{
		"type": "Ready", "status": "True", "reason": "DependenciesReady", "message": "Pod is Ready",
	}}, "status", "conditions")
	_ = unstructured.SetNestedField(claim.Object, sandboxName, "status", "sandbox", "name")
	return false, nil, nil
}

// bindLater makes the first claim it finds ready, the way the controller
// does once its cache has caught up with a template that was just written.
func (e *harness) bindLater(t *testing.T, after time.Duration) {
	t.Helper()
	time.AfterFunc(after, func() {
		claims := e.dyn.Resource(claimGVR).Namespace(testNamespace)
		list, err := claims.List(context.Background(), metav1.ListOptions{})
		if err != nil || len(list.Items) == 0 {
			return
		}
		claim := &list.Items[0]
		sb := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": coreGroupVersion, "kind": "Sandbox",
			"metadata": map[string]any{"name": claim.GetName(), "namespace": testNamespace},
		}}
		_ = e.dyn.Tracker().Create(sandboxGVR, sb, testNamespace)
		_ = unstructured.SetNestedSlice(claim.Object, []any{map[string]any{
			"type": "Ready", "status": "True", "reason": "DependenciesReady", "message": "Pod is Ready",
		}}, "status", "conditions")
		_ = unstructured.SetNestedField(claim.Object, claim.GetName(), "status", "sandbox", "name")
		_, _ = claims.Update(context.Background(), claim, metav1.UpdateOptions{})
	})
}

// scheduleLater marks the first pod scheduled, the way the scheduler does
// once a node has room for it.
func (e *harness) scheduleLater(t *testing.T, after time.Duration) {
	t.Helper()
	time.AfterFunc(after, func() {
		pods := e.kube.CoreV1().Pods(testNamespace)
		list, err := pods.List(context.Background(), metav1.ListOptions{})
		if err != nil || len(list.Items) == 0 {
			return
		}
		pod := &list.Items[0]
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue}}
		_, _ = pods.UpdateStatus(context.Background(), pod, metav1.UpdateOptions{})
	})
}

// object fetches one custom resource.
func (e *harness) object(t *testing.T, gvr schema.GroupVersionResource, name string) *unstructured.Unstructured {
	t.Helper()
	obj, err := e.dyn.Resource(gvr).Namespace(testNamespace).Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	return obj
}

// writes counts the create, update, patch and delete calls on a resource
// since the last clear.
func (e *harness) writes(resource string) int {
	n := 0
	actions := append(e.dyn.Actions(), e.kube.Actions()...)
	for _, a := range actions {
		if a.GetResource().Resource == resource && a.GetVerb() != "get" && a.GetVerb() != "list" {
			n++
		}
	}
	return n
}

func (e *harness) clearActions() {
	e.dyn.ClearActions()
	e.kube.ClearActions()
}

func testSpec() sandbox.SandboxSpec {
	return sandbox.SandboxSpec{
		SessionID: "01JSESSIONULID",
		Skill:     "fix-bug",
		Image:     "ghcr.io/kojo-dev/toolchain-go:1.25",
		Resources: sandbox.Resources{CPU: "4", Memory: "8Gi", Disk: "40Gi"},
		Policy: sandbox.Policy{
			EgressAllow: []string{"proxy.golang.org", "github.com"},
			Credentials: []sandbox.CredentialRef{{Name: "github", Hosts: []string{"github.com", "api.github.com"}}},
		},
		TTL: time.Hour,
		Env: map[string]string{"CI": "true"},
	}
}
