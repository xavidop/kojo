package k8s

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/xavidop/kojo/internal/proxy"
	"github.com/xavidop/kojo/internal/sandbox"
)

// Name is the driver's key in kojo.yaml.
const Name = "k8s"

// DefaultControllerNamespace is where the Agent Sandbox release manifest
// installs its controller.
const DefaultControllerNamespace = "agent-sandbox-system"

// controllerDeployment is the name of the controller's Deployment in the
// release manifest.
const controllerDeployment = "agent-sandbox-controller"

// Options configure the driver.
type Options struct {
	// Namespace sandboxes run in. Default: the namespace kōjō runs in (in
	// cluster) or the kubeconfig context's namespace.
	Namespace string
	// RuntimeClass is the RuntimeClass of every sandbox pod: a Kata one
	// (microVM) or a gVisor one. Anything else is refused unless Dev is set
	// and the RuntimeClass is labelled kojo.dev/insecure-dev=true.
	RuntimeClass string
	// WarmPoolSize is the number of pre-warmed pods per template. Zero keeps
	// none: every sandbox starts cold.
	WarmPoolSize int
	// StorageClass of the workspace volumes. Empty means the cluster's
	// default.
	StorageClass string
	// Kubeconfig is used outside a cluster. Empty means in-cluster config.
	Kubeconfig string
	// Proxy is kojo-proxy. Required: without it a sandbox has no egress
	// policy and no credentials.
	Proxy proxy.Controller
	// Credentials resolves the credential references of a policy. It may be
	// nil when no skill uses credentials.
	Credentials sandbox.CredentialSource
	// Dev allows a RuntimeClass labelled kojo.dev/insecure-dev=true (runc on
	// kind).
	Dev bool
	// Logger receives one line per sandbox lifecycle step. Default: discard.
	Logger *slog.Logger
	// ReadyTimeout bounds Create: scheduling, image pull, volume and pod
	// start. Default 5 minutes.
	ReadyTimeout time.Duration
	// ControllerNamespace is where the Agent Sandbox controller runs. Health
	// reads its version there. Default "agent-sandbox-system".
	ControllerNamespace string
	// SystemRootsPEM is the CA bundle sandboxes trust besides the proxy CA.
	// Default: SystemRootsPEM(), the bundle of the machine kōjō runs on.
	SystemRootsPEM []byte

	// Kube, Dynamic and Exec replace the clients built from Kubeconfig.
	// When all three are set no cluster configuration is loaded; tests set
	// them to client-go fakes.
	Kube    kubernetes.Interface
	Dynamic dynamic.Interface
	Exec    Executor

	// PollInterval is how often Create looks at the claim. Default 1s.
	PollInterval time.Duration
	// Now is the clock. Default time.Now.
	Now func() time.Time
}

// Driver creates sandboxes with Kubernetes Agent Sandbox. It is safe for
// concurrent use and keeps no state outside the cluster.
type Driver struct {
	namespace           string
	runtimeClass        string
	warmPoolSize        int
	storageClass        string
	controllerNamespace string
	dev                 bool
	proxy               proxy.Controller
	creds               sandbox.CredentialSource
	log                 *slog.Logger
	readyTimeout        time.Duration
	pollInterval        time.Duration
	systemRoots         []byte
	now                 func() time.Time
	// killGrace is how long a killed command's stream gets to end before it
	// is closed.
	killGrace time.Duration
	// settleGrace is how long a new claim may report that its template or
	// warm pool does not exist before Create believes it.
	settleGrace time.Duration

	kube kubernetes.Interface
	dyn  dynamic.Interface
	exec Executor
}

var _ sandbox.Driver = (*Driver)(nil)

// New returns a driver. Building the clients does not contact the cluster:
// use Health to find out whether it is reachable and set up. An error wraps
// sandbox.ErrUnavailable when there is no cluster configuration to load.
func New(opts Options) (*Driver, error) {
	if opts.Proxy == nil {
		return nil, errors.New("k8s: Options.Proxy is required")
	}
	d := &Driver{
		namespace:           opts.Namespace,
		runtimeClass:        opts.RuntimeClass,
		warmPoolSize:        opts.WarmPoolSize,
		storageClass:        opts.StorageClass,
		controllerNamespace: opts.ControllerNamespace,
		dev:                 opts.Dev,
		proxy:               opts.Proxy,
		creds:               opts.Credentials,
		log:                 opts.Logger,
		readyTimeout:        opts.ReadyTimeout,
		pollInterval:        opts.PollInterval,
		systemRoots:         opts.SystemRootsPEM,
		now:                 opts.Now,
		kube:                opts.Kube,
		dyn:                 opts.Dynamic,
		exec:                opts.Exec,
	}
	if d.controllerNamespace == "" {
		d.controllerNamespace = DefaultControllerNamespace
	}
	if d.log == nil {
		d.log = slog.New(slog.DiscardHandler)
	}
	if d.readyTimeout <= 0 {
		d.readyTimeout = 5 * time.Minute
	}
	if d.pollInterval <= 0 {
		d.pollInterval = time.Second
	}
	if d.systemRoots == nil {
		d.systemRoots = SystemRootsPEM()
		if d.systemRoots == nil {
			d.log.Warn("no system CA bundle found; sandboxes will only trust the proxy CA")
		}
	}
	if d.now == nil {
		d.now = time.Now
	}

	if d.kube == nil || d.dyn == nil || d.exec == nil {
		config, namespace, err := loadConfig(opts.Kubeconfig)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", sandbox.ErrUnavailable, err)
		}
		if d.namespace == "" {
			d.namespace = namespace
		}
		if d.kube == nil {
			if d.kube, err = kubernetes.NewForConfig(config); err != nil {
				return nil, fmt.Errorf("k8s: build client: %w", err)
			}
		}
		if d.dyn == nil {
			if d.dyn, err = dynamic.NewForConfig(config); err != nil {
				return nil, fmt.Errorf("k8s: build dynamic client: %w", err)
			}
		}
		if d.exec == nil {
			d.exec = NewPodExecutor(config, d.kube)
		}
	}
	if d.namespace == "" {
		d.namespace = metav1.NamespaceDefault
	}
	d.killGrace = 10 * time.Second
	d.settleGrace = 20 * time.Second
	return d, nil
}

// inClusterNamespaceFile is where a pod finds its own namespace.
const inClusterNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

// loadConfig returns the cluster configuration and the namespace it implies:
// the kubeconfig context's, or the pod's own when running in a cluster.
func loadConfig(kubeconfig string) (*rest.Config, string, error) {
	if kubeconfig == "" {
		config, err := rest.InClusterConfig()
		if err != nil {
			return nil, "", fmt.Errorf("k8s: not running in a cluster and no kubeconfig is set: %w", err)
		}
		namespace, _ := os.ReadFile(inClusterNamespaceFile)
		return config, strings.TrimSpace(string(namespace)), nil
	}
	loader := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: kubeconfig},
		&clientcmd.ConfigOverrides{},
	)
	config, err := loader.ClientConfig()
	if err != nil {
		return nil, "", fmt.Errorf("k8s: load kubeconfig %s: %w", kubeconfig, err)
	}
	namespace, _, err := loader.Namespace()
	if err != nil {
		namespace = ""
	}
	return config, namespace, nil
}

// Name returns "k8s".
func (d *Driver) Name() string { return Name }

// Namespace returns the namespace sandboxes run in.
func (d *Driver) Namespace() string { return d.namespace }

// EnsureTemplate writes what every sandbox of spec's skill shares: the CA
// ConfigMap, the SandboxTemplate and its SandboxWarmPool. It returns the
// template's name. Objects that are already up to date are left alone, so it
// is cheap to call before every Create, and the core may call it ahead of
// time to fill a warm pool.
func (d *Driver) EnsureTemplate(ctx context.Context, spec sandbox.SandboxSpec) (string, error) {
	name, _, err := d.ensureTemplate(ctx, spec)
	return name, err
}

func (d *Driver) ensureTemplate(ctx context.Context, spec sandbox.SandboxSpec) (string, proxy.Endpoint, error) {
	var endpoint proxy.Endpoint
	iso, err := d.isolation(ctx)
	if err != nil {
		return "", endpoint, err
	}
	if spec.NeedsDocker {
		if err := checkDocker(iso, d.runtimeClass); err != nil {
			return "", endpoint, err
		}
	}
	if spec.Image == "" {
		return "", endpoint, errors.New("k8s: the sandbox spec has no image")
	}
	workspace, err := workspacePath(spec)
	if err != nil {
		return "", endpoint, err
	}

	endpoint, err = d.proxy.Endpoint(ctx)
	if err != nil {
		return "", endpoint, fmt.Errorf("k8s: proxy endpoint: %w", err)
	}
	if err := d.ensureCAConfigMap(ctx, endpoint.CACertPEM); err != nil {
		return "", endpoint, err
	}

	name := templateName(spec.Skill)
	size := spec.Workspace.Size
	if size == "" {
		size = spec.Resources.Disk
	}
	template, err := newTemplate(d.namespace, templateInput{
		Name:         name,
		Skill:        spec.Skill,
		Image:        spec.Image,
		RuntimeClass: d.runtimeClass,
		StorageClass: d.storageClass,
		Workspace:    workspace,
		Size:         size,
		Resources:    spec.Resources,
		Privileged:   spec.NeedsDocker,
	})
	if err != nil {
		return "", endpoint, err
	}
	if err := d.apply(ctx, templateGVR, template); err != nil {
		return "", endpoint, err
	}
	pool, err := newWarmPool(d.namespace, name, spec.Skill, d.warmPoolSize)
	if err != nil {
		return "", endpoint, err
	}
	if err := d.apply(ctx, warmPoolGVR, pool); err != nil {
		return "", endpoint, err
	}
	return name, endpoint, nil
}

// apply creates obj, or replaces it when its spec hash differs from the one
// in the cluster.
func (d *Driver) apply(ctx context.Context, gvr schema.GroupVersionResource, obj *unstructured.Unstructured) error {
	res := d.dyn.Resource(gvr).Namespace(d.namespace)
	var err error
	for range 3 {
		var got *unstructured.Unstructured
		got, err = res.Get(ctx, obj.GetName(), metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			_, err = res.Create(ctx, obj, metav1.CreateOptions{})
			if apierrors.IsAlreadyExists(err) {
				continue
			}
		case err != nil:
		case got.GetAnnotations()[annSpecHash] == obj.GetAnnotations()[annSpecHash]:
			return nil
		default:
			update := obj.DeepCopy()
			update.SetResourceVersion(got.GetResourceVersion())
			_, err = res.Update(ctx, update, metav1.UpdateOptions{})
			if apierrors.IsConflict(err) {
				continue
			}
		}
		break
	}
	if err != nil {
		return fmt.Errorf("k8s: write %s %s/%s: %w", obj.GetKind(), d.namespace, obj.GetName(), d.unavailable(err))
	}
	return nil
}

// Create makes sure the skill's template exists, registers the sandbox's
// policy with the proxy, creates a claim and waits until a command runs in
// the claimed pod.
func (d *Driver) Create(ctx context.Context, spec sandbox.SandboxSpec) (sandbox.Sandbox, error) {
	ctx, cancel := context.WithTimeout(ctx, d.readyTimeout)
	defer cancel()

	if err := validEnv(spec.Env); err != nil {
		return nil, err
	}
	template, endpoint, err := d.ensureTemplate(ctx, spec)
	if err != nil {
		return nil, err
	}
	creds, err := d.resolve(ctx, spec.SessionID, spec.Policy.Credentials)
	if err != nil {
		return nil, err
	}
	workspace, err := workspacePath(spec)
	if err != nil {
		return nil, err
	}
	id, err := randomHex("kojo-", 8)
	if err != nil {
		return nil, err
	}
	token, err := randomHex("", 24)
	if err != nil {
		return nil, err
	}
	meta := claimInput{
		ID:        id,
		WarmPool:  template,
		SessionID: spec.SessionID,
		Skill:     spec.Skill,
		Token:     token,
		Workspace: workspace,
		Env:       spec.Env,
	}
	for _, ref := range spec.Policy.Credentials {
		meta.Credentials = append(meta.Credentials, ref.Name)
	}
	if spec.TTL > 0 {
		meta.Expires = d.now().Add(spec.TTL)
	}
	claim, err := newClaim(d.namespace, meta)
	if err != nil {
		return nil, err
	}

	// The policy is in place before the pod can send its first packet.
	if err := d.proxy.Set(ctx, proxy.Policy{SandboxID: id, Token: token, EgressAllow: spec.Policy.EgressAllow, Credentials: creds,
		Refresh: d.refresh(id, spec.SessionID, spec.Policy.Credentials)}); err != nil {
		return nil, fmt.Errorf("k8s: set proxy policy: %w", err)
	}
	d.log.Info("creating sandbox claim", "sandbox", id, "session", spec.SessionID, "skill", spec.Skill, "template", template)
	if _, err := d.dyn.Resource(claimGVR).Namespace(d.namespace).Create(ctx, claim, metav1.CreateOptions{}); err != nil {
		d.cleanup(id)
		return nil, fmt.Errorf("k8s: create SandboxClaim %s/%s: %w", d.namespace, id, d.unavailable(err))
	}
	sb := d.attach(meta, endpoint.URL)
	if err := sb.waitReady(ctx); err != nil {
		d.cleanup(id)
		return nil, err
	}
	return sb, nil
}

// Get finds a sandbox by its claim. The claim may have been created by
// another kōjō replica.
func (d *Driver) Get(ctx context.Context, id string) (sandbox.Sandbox, error) {
	claim, err := d.claim(ctx, id)
	if err != nil {
		return nil, err
	}
	endpoint, err := d.proxy.Endpoint(ctx)
	if err != nil {
		return nil, fmt.Errorf("k8s: proxy endpoint: %w", err)
	}
	return d.attach(claimMeta(claim), endpoint.URL), nil
}

// Destroy deletes the claim. The controller then deletes the Sandbox, its pod
// and its workspace volume; the proxy forgets the sandbox's policy.
func (d *Driver) Destroy(ctx context.Context, id string) error {
	if _, err := d.claim(ctx, id); err != nil {
		if errors.Is(err, sandbox.ErrNotFound) {
			// Whatever the proxy still holds for it is stale.
			_ = d.proxy.Delete(ctx, id)
		}
		return err
	}
	policy := metav1.DeletePropagationBackground
	err := d.dyn.Resource(claimGVR).Namespace(d.namespace).Delete(ctx, id, metav1.DeleteOptions{PropagationPolicy: &policy})
	if apierrors.IsNotFound(err) {
		_ = d.proxy.Delete(ctx, id)
		return fmt.Errorf("%w: %q", sandbox.ErrNotFound, id)
	}
	if err != nil {
		return fmt.Errorf("k8s: delete SandboxClaim %s/%s: %w", d.namespace, id, d.unavailable(err))
	}
	d.log.Info("deleted sandbox claim", "sandbox", id)
	if err := d.proxy.Delete(ctx, id); err != nil {
		return fmt.Errorf("k8s: delete proxy policy of %s: %w", id, err)
	}
	return nil
}

// Reap deletes every claim whose kojo.dev/expires-at has passed and returns
// their IDs. Call it periodically. The Agent Sandbox controller deletes a
// claim ten minutes after its TTL by itself, but only Reap removes the proxy
// policy.
func (d *Driver) Reap(ctx context.Context) ([]string, error) {
	list, err := d.dyn.Resource(claimGVR).Namespace(d.namespace).List(ctx, metav1.ListOptions{LabelSelector: labelManagedBy + "=" + managedBy})
	if err != nil {
		return nil, fmt.Errorf("k8s: list SandboxClaims in %s: %w", d.namespace, d.unavailable(err))
	}
	now := d.now()
	var reaped []string
	var errs []error
	for i := range list.Items {
		claim := &list.Items[i]
		expires, err := time.Parse(time.RFC3339, claim.GetAnnotations()[annExpiresAt])
		if err != nil || now.Before(expires) {
			continue
		}
		err = d.Destroy(ctx, claim.GetName())
		if err != nil && !errors.Is(err, sandbox.ErrNotFound) {
			errs = append(errs, fmt.Errorf("reap %s: %w", claim.GetName(), err))
			continue
		}
		reaped = append(reaped, claim.GetName())
	}
	return reaped, errors.Join(errs...)
}

// claim returns the live claim of a sandbox, or sandbox.ErrNotFound when
// there is none, it is being deleted, or it is not one of kōjō's.
func (d *Driver) claim(ctx context.Context, id string) (*unstructured.Unstructured, error) {
	if !idPattern.MatchString(id) {
		return nil, fmt.Errorf("%w: %q", sandbox.ErrNotFound, id)
	}
	claim, err := d.dyn.Resource(claimGVR).Namespace(d.namespace).Get(ctx, id, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("%w: %q", sandbox.ErrNotFound, id)
	}
	if err != nil {
		return nil, fmt.Errorf("k8s: get SandboxClaim %s/%s: %w", d.namespace, id, d.unavailable(err))
	}
	if claim.GetDeletionTimestamp() != nil || claim.GetLabels()[labelManagedBy] != managedBy {
		return nil, fmt.Errorf("%w: %q", sandbox.ErrNotFound, id)
	}
	return claim, nil
}

// cleanup removes what a failed Create left behind. The caller's context may
// already be done, so it runs on its own.
func (d *Driver) cleanup(id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := d.dyn.Resource(claimGVR).Namespace(d.namespace).Delete(ctx, id, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		d.log.Warn("could not delete the claim of a sandbox that failed to start", "sandbox", id, "error", err)
	}
	if err := d.proxy.Delete(ctx, id); err != nil {
		d.log.Warn("could not delete the proxy policy of a sandbox that failed to start", "sandbox", id, "error", err)
	}
}

// resolve turns credential references into header values.
func (d *Driver) resolve(ctx context.Context, sessionID string, refs []sandbox.CredentialRef) ([]sandbox.HostCredential, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	if d.creds == nil {
		return nil, errors.New("k8s: the policy names credentials but the driver has no credential source")
	}
	var out []sandbox.HostCredential
	for _, ref := range refs {
		resolved, err := d.creds.Resolve(ctx, sessionID, ref)
		if err != nil {
			return nil, fmt.Errorf("k8s: resolve credential %q: %w", ref.Name, err)
		}
		out = append(out, resolved...)
	}
	return out, nil
}

// refresh is the proxy.Policy.Refresh of sandbox id's policy naming refs:
// it resolves them again while the sandbox's claim exists, and returns
// sandbox.ErrNotFound once it is gone. The core applies a policy right after
// Create, so a refresh that runs before the claim exists and forgets the
// policy is made good at once.
func (d *Driver) refresh(id, sessionID string, refs []sandbox.CredentialRef) func(context.Context) ([]sandbox.HostCredential, error) {
	return func(ctx context.Context) ([]sandbox.HostCredential, error) {
		if _, err := d.claim(ctx, id); err != nil {
			return nil, err
		}
		return d.resolve(ctx, sessionID, refs)
	}
}

// unavailable marks errors that mean the Agent Sandbox API is not there (the
// CRDs are not installed) as sandbox.ErrUnavailable.
func (d *Driver) unavailable(err error) error {
	var status apierrors.APIStatus
	if !errors.As(err, &status) || status.Status().Reason != metav1.StatusReasonNotFound {
		return err
	}
	// "Not found" about an object names it; about a resource type it does
	// not.
	if details := status.Status().Details; details != nil && details.Name != "" {
		return err
	}
	return fmt.Errorf("%w: the Agent Sandbox API is not installed: %w", sandbox.ErrUnavailable, err)
}

var (
	idPattern = regexp.MustCompile(`^kojo-[a-z0-9]{6,40}$`)
	envName   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	pathSafe  = regexp.MustCompile(`^(/[A-Za-z0-9._-]+)+$`)
)

// validEnv refuses names `env` would not take as an assignment.
func validEnv(env map[string]string) error {
	for name := range env {
		if !envName.MatchString(name) {
			return fmt.Errorf("k8s: invalid environment variable name %q", name)
		}
	}
	return nil
}

// workspacePath returns the workspace mount point of spec.
func workspacePath(spec sandbox.SandboxSpec) (string, error) {
	p := spec.Workspace.Path
	if p == "" {
		p = sandbox.WorkspacePath
	}
	if !pathSafe.MatchString(p) {
		return "", fmt.Errorf("k8s: invalid workspace path %q (want an absolute path of letters, digits, '.', '_' and '-')", p)
	}
	return p, nil
}

// randomHex returns prefix followed by n random bytes in hex.
func randomHex(prefix string, n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("k8s: generate id: %w", err)
	}
	return prefix + hex.EncodeToString(b), nil
}
