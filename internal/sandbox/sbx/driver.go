package sbx

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/xavidop/kojo/internal/sandbox"
)

// Name is the driver's key in kojo.yaml.
const Name = "sbx"

// Options configure the driver. The zero value drives the `sbx` on PATH.
type Options struct {
	// Binary is the sbx CLI. Default "sbx" on PATH. Ignored when Runner is
	// set.
	Binary string
	// KitsDir is where the generated kits and the driver's per-sandbox state
	// are written. Default: <user config dir>/kojo/sbx-kits. Every kōjō
	// process that should see the same sandboxes must share it.
	KitsDir string
	// BindingsFile is sbx's credential approvals file. Default:
	// ~/.config/sbx/credentials.yaml.
	BindingsFile string
	// Credentials resolves the credential references of a policy. It may be
	// nil when no skill uses credentials.
	Credentials sandbox.CredentialSource
	// ReadyTimeout bounds Create: building the kit, pulling its image and
	// booting the VM. Default 15 minutes.
	ReadyTimeout time.Duration
	// Logger receives one line per sandbox lifecycle step. Default: discard.
	Logger *slog.Logger
	// Runner runs sbx commands. Default: NewExecRunner(Binary). Tests set a
	// fake.
	Runner Runner
	// Virtualization reports why the host cannot run microVMs, or nil when
	// it can. Default: HardwareVirtualization.
	Virtualization func() error
	// Now is the clock. Default time.Now.
	Now func() time.Time
	// KitRetention is how long Reap keeps a kit no sandbox uses, and the
	// template image sbx built from it. Default 24 hours: long enough that
	// a Create which has written its kit but not yet its state keeps it,
	// and that a skill used every day is not rebuilt every day.
	KitRetention time.Duration
	// MaxResources is the most CPU and memory a sandbox gets
	// (sandbox.max_resources). A spec that asks for more gets a kit with
	// this much. sbx has no disk setting.
	MaxResources sandbox.Resources
}

// Driver creates sandboxes with Docker Sandboxes. It is safe for concurrent
// use.
type Driver struct {
	binary       string
	kitsDir      string
	bindingsFile string
	creds        sandbox.CredentialSource
	readyTimeout time.Duration
	log          *slog.Logger
	runner       Runner
	virt         func() error
	now          func() time.Time
	kitRetention time.Duration
	maxResources sandbox.Resources
	states       stateStore
	// killGrace is how long a killed command's CLI gets to exit before it is
	// killed too.
	killGrace time.Duration

	// bindingsMu serialises edits of the bindings file.
	bindingsMu sync.Mutex
	// locks holds one mutex per sandbox ID, guarding its state file.
	locks sync.Map
}

var _ sandbox.Driver = (*Driver)(nil)

// New returns a driver. It does not touch sbx: use Health to find out whether
// the backend is usable.
func New(opts Options) (*Driver, error) {
	d := &Driver{
		binary:       opts.Binary,
		kitsDir:      opts.KitsDir,
		bindingsFile: opts.BindingsFile,
		creds:        opts.Credentials,
		readyTimeout: opts.ReadyTimeout,
		log:          opts.Logger,
		runner:       opts.Runner,
		virt:         opts.Virtualization,
		now:          opts.Now,
		kitRetention: opts.KitRetention,
		maxResources: opts.MaxResources,
	}
	if err := d.maxResources.Validate(); err != nil {
		return nil, fmt.Errorf("sbx: max resources: %w", err)
	}
	if d.kitRetention <= 0 {
		d.kitRetention = 24 * time.Hour
	}
	if d.binary == "" {
		d.binary = "sbx"
	}
	if d.kitsDir == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return nil, fmt.Errorf("sbx: locate config directory: %w", err)
		}
		d.kitsDir = filepath.Join(dir, "kojo", "sbx-kits")
	}
	abs, err := filepath.Abs(d.kitsDir)
	if err != nil {
		return nil, fmt.Errorf("sbx: kits directory: %w", err)
	}
	d.kitsDir = abs
	if d.bindingsFile == "" {
		if d.bindingsFile, err = DefaultBindingsFile(); err != nil {
			return nil, err
		}
	}
	if d.readyTimeout <= 0 {
		d.readyTimeout = 15 * time.Minute
	}
	if d.log == nil {
		d.log = slog.New(slog.DiscardHandler)
	}
	if d.runner == nil {
		d.runner = NewExecRunner(d.binary)
	}
	if d.virt == nil {
		d.virt = HardwareVirtualization
	}
	if d.now == nil {
		d.now = time.Now
	}
	d.states = stateStore{dir: filepath.Join(d.kitsDir, ".state")}
	d.killGrace = 10 * time.Second
	return d, nil
}

// Name returns "sbx".
func (d *Driver) Name() string { return Name }

// Create generates the skill's kit, creates a sandbox from it, stores the
// resolved credentials in sbx's secret store and waits until a command runs.
func (d *Driver) Create(ctx context.Context, spec sandbox.SandboxSpec) (sandbox.Sandbox, error) {
	ctx, cancel := context.WithTimeout(ctx, d.readyTimeout)
	defer cancel()

	resources, lowered, err := spec.Resources.Capped(d.maxResources)
	if err != nil {
		return nil, fmt.Errorf("sbx: %w", err)
	}
	if len(lowered) > 0 {
		d.log.Info("sandbox resources lowered to sandbox.max_resources", "session", spec.SessionID, "skill", spec.Skill, "lowered", lowered)
	}
	spec.Resources = resources
	creds, err := d.resolve(ctx, spec.SessionID, spec.Policy.Credentials)
	if err != nil {
		return nil, err
	}
	kit, err := GenerateKit(spec, creds)
	if err != nil {
		return nil, err
	}
	kitDir, err := kit.Write(d.kitsDir)
	if err != nil {
		return nil, err
	}
	d.bindingsMu.Lock()
	err = ensureBindings(d.bindingsFile, kit.Services)
	d.bindingsMu.Unlock()
	if err != nil {
		return nil, err
	}

	workspace, err := workspacePath(spec)
	if err != nil {
		return nil, err
	}
	id, err := newID()
	if err != nil {
		return nil, err
	}
	now := d.now().UTC()
	st := state{
		ID:        id,
		SessionID: spec.SessionID,
		Skill:     spec.Skill,
		Kit:       kit.Name,
		Workspace: workspace,
		Env:       spec.Env,
		KitAllow:  kit.Allow,
		Services:  kit.Services,
		CreatedAt: now,
	}
	for _, ref := range spec.Policy.Credentials {
		st.Credentials = append(st.Credentials, ref.Name)
	}
	if spec.TTL > 0 {
		st.ExpiresAt = now.Add(spec.TTL)
	}
	// Written before the sandbox exists, so a sandbox whose creation is
	// interrupted is still found by Reap.
	if err := d.states.save(st); err != nil {
		return nil, err
	}

	d.log.Info("creating sbx sandbox", "sandbox", id, "session", spec.SessionID, "skill", spec.Skill, "kit", kit.Name)
	if err := d.must(ctx, "create sandbox", createArgs(id, kitDir), nil); err != nil {
		d.cleanup(id)
		return nil, err
	}
	sb := &sbxSandbox{d: d, id: id}
	// sbx's proxy would set a read-only credential on every request to its
	// host: its deny rules go in before the value does.
	if err := sb.restrictReadOnly(ctx, creds); err != nil {
		d.cleanup(id)
		return nil, err
	}
	if err := sb.storeSecrets(ctx, creds); err != nil {
		d.cleanup(id)
		return nil, err
	}
	if err := sb.waitReady(ctx); err != nil {
		d.cleanup(id)
		return nil, err
	}
	return sb, nil
}

// Get finds a sandbox this driver created, in this process or another one
// sharing KitsDir.
func (d *Driver) Get(ctx context.Context, id string) (sandbox.Sandbox, error) {
	if !validID(id) {
		return nil, fmt.Errorf("%w: %q", sandbox.ErrNotFound, id)
	}
	exists, err := d.exists(ctx, id)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("%w: %q", sandbox.ErrNotFound, id)
	}
	return &sbxSandbox{d: d, id: id}, nil
}

// Destroy removes the sandbox, its workspace, its rules and its secrets.
func (d *Driver) Destroy(ctx context.Context, id string) error {
	if !validID(id) {
		return fmt.Errorf("%w: %q", sandbox.ErrNotFound, id)
	}
	exists, err := d.exists(ctx, id)
	if err != nil {
		return err
	}
	if !exists {
		if err := d.states.remove(id); err != nil {
			return err
		}
		return fmt.Errorf("%w: %q", sandbox.ErrNotFound, id)
	}
	if err := d.must(ctx, "remove sandbox", removeArgs(id), nil); err != nil {
		return err
	}
	d.locks.Delete(id)
	d.log.Info("removed sbx sandbox", "sandbox", id)
	return d.states.remove(id)
}

// Health checks the sbx binary, hardware virtualization and the global
// network preset. A host that cannot run sandboxes yields an error wrapping
// sandbox.ErrUnavailable that says why.
func (d *Driver) Health(ctx context.Context) (sandbox.Health, error) {
	h := sandbox.Health{Isolation: sandbox.IsolationMicroVM, Docker: true}

	out, _, code, err := d.run(ctx, versionArgs(), nil)
	if err != nil {
		if errors.Is(err, sandbox.ErrUnavailable) {
			return h, err
		}
		return h, fmt.Errorf("%w: %w", sandbox.ErrUnavailable, err)
	}
	if code != 0 {
		return h, fmt.Errorf("%w: `%s version` exited %d", sandbox.ErrUnavailable, d.binary, code)
	}
	h.Version = parseVersion(out)
	if h.Version != "" && versionLess(h.Version, MinVersion) {
		return h, fmt.Errorf("%w: sbx %s is older than %s, the oldest release the generated kits work with", sandbox.ErrUnavailable, h.Version, MinVersion)
	}
	if err := d.virt(); err != nil {
		return h, fmt.Errorf("%w: no hardware virtualization: %w", sandbox.ErrUnavailable, err)
	}

	stdout, stderr, code, err := d.run(ctx, policyCheckArgs(egressProbeHost), nil)
	if err != nil {
		return h, fmt.Errorf("%w: %w", sandbox.ErrUnavailable, err)
	}
	if notSignedIn(stdout + stderr) {
		// Nothing works until someone signs in: say so, instead of letting
		// the first session find out.
		return h, fmt.Errorf("%w: sbx %s is installed but not signed in to Docker: run `sbx login` as the user kōjō runs as, then `sbx policy init deny-all` once", sandbox.ErrUnavailable, h.Version)
	}
	if policyUninitialized(stdout + stderr) {
		// sbx refuses to create a sandbox until the preset is chosen.
		return h, fmt.Errorf("%w: sbx %s has no global network policy yet: run `sbx policy init deny-all` once, as the user kōjō runs as", sandbox.ErrUnavailable, h.Version)
	}
	denied, ok := policyDenied(code, stdout+stderr)
	switch {
	case !ok:
		h.Detail = "sbx " + h.Version + ": the network policy could not be checked (is sandboxd running, and was `sbx policy init deny-all` run?): " + cliMessage(stderr)
	case denied:
		h.EgressEnforced = true
		h.Detail = "sbx " + h.Version + ": microVM per session, egress denied unless a kit or sandbox rule allows it"
	default:
		h.Detail = "sbx " + h.Version + ": the global network preset allows every host; run `sbx policy reset --force && sbx policy init deny-all`"
	}
	return h, nil
}

// Reap destroys every sandbox whose TTL has passed and removes generated kits
// no sandbox uses any more. It returns the IDs it destroyed. Call it
// periodically: sbx has no TTL for local sandboxes.
func (d *Driver) Reap(ctx context.Context) ([]string, error) {
	states, err := d.states.list()
	if err != nil {
		return nil, err
	}
	now := d.now()
	var reaped []string
	var errs []error
	inUse := map[string]bool{}
	for _, st := range states {
		if st.ExpiresAt.IsZero() || now.Before(st.ExpiresAt) {
			inUse[st.Kit] = true
			continue
		}
		err := d.Destroy(ctx, st.ID)
		if err != nil && !errors.Is(err, sandbox.ErrNotFound) {
			inUse[st.Kit] = true
			errs = append(errs, fmt.Errorf("reap %s: %w", st.ID, err))
			continue
		}
		reaped = append(reaped, st.ID)
	}
	d.pruneKits(ctx, inUse, now)
	return reaped, errors.Join(errs...)
}

// pruneKits removes the kit directories no sandbox uses any more and that
// are older than the retention, with the template images sbx built from them.
func (d *Driver) pruneKits(ctx context.Context, inUse map[string]bool, now time.Time) {
	entries, err := os.ReadDir(d.kitsDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "kojo-") || inUse[e.Name()] {
			continue
		}
		info, err := e.Info()
		if err != nil || now.Sub(info.ModTime()) < d.kitRetention {
			continue
		}
		// The image first: if it cannot be removed, the directory stays and
		// the next Reap tries again.
		if err := d.removeKitTemplates(ctx, e.Name()); err != nil {
			d.log.Warn("could not remove the template image of an unused sbx kit", "kit", e.Name(), "error", err)
			continue
		}
		if err := os.RemoveAll(filepath.Join(d.kitsDir, e.Name())); err != nil {
			d.log.Warn("could not remove unused sbx kit", "kit", e.Name(), "error", err)
		}
	}
}

// template is one entry of `sbx template ls --json`.
type template struct {
	ID         string `json:"id"`
	Repository string `json:"repository"`
	Tag        string `json:"tag"`
}

func (t template) ref() string { return t.Repository + ":" + t.Tag }

// removeKitTemplates deletes the template images sbx built from the kit
// named kit. sbx keeps one per built kit (several hundred megabytes each)
// and never removes it itself, so a skill whose kit changes would otherwise
// leave one behind per version. The image has two names, the build's and the
// one `sbx create` adds; it is only freed when both are gone. The second
// name does not say which kit it belongs to, so it is matched by image ID
// and left alone while another kit's build still has that image.
func (d *Driver) removeKitTemplates(ctx context.Context, kit string) error {
	out, stderr, code, err := d.run(ctx, templateListArgs(), nil)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("`%s template ls` exited %d: %s", d.binary, code, cliMessage(stderr))
	}
	var all []template
	if strings.TrimSpace(out) != "" {
		if err := json.Unmarshal([]byte(out), &all); err != nil {
			return fmt.Errorf("`%s template ls --json`: %w", d.binary, err)
		}
	}
	mine, others := map[string]bool{}, map[string]bool{}
	var remove []string
	for _, t := range all {
		if path.Base(t.Repository) != kitTemplateRepo {
			continue
		}
		if strings.HasPrefix(t.Tag, kit+"-") {
			mine[t.ID] = true
			remove = append(remove, t.ref())
		} else {
			others[t.ID] = true
		}
	}
	for _, t := range all {
		if path.Base(t.Repository) == assembledTemplateRepo && mine[t.ID] && !others[t.ID] {
			remove = append(remove, t.ref())
		}
	}
	var errs []error
	for _, ref := range remove {
		if err := d.must(ctx, "remove kit template", templateRemoveArgs(ref), nil); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// resolve turns credential references into header values.
func (d *Driver) resolve(ctx context.Context, sessionID string, refs []sandbox.CredentialRef) ([]sandbox.HostCredential, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	if d.creds == nil {
		return nil, errors.New("sbx: the policy names credentials but the driver has no credential source")
	}
	var out []sandbox.HostCredential
	for _, ref := range refs {
		resolved, err := d.creds.Resolve(ctx, sessionID, ref)
		if err != nil {
			return nil, fmt.Errorf("sbx: resolve credential %q: %w", ref.Name, err)
		}
		out = append(out, resolved...)
	}
	return out, nil
}

// exists reports whether sbx lists a sandbox named id.
func (d *Driver) exists(ctx context.Context, id string) (bool, error) {
	out, stderr, code, err := d.run(ctx, listArgs(), nil)
	if err != nil {
		return false, err
	}
	if code != 0 {
		return false, fmt.Errorf("sbx: list sandboxes: exit %d: %s", code, cliMessage(stderr))
	}
	return slices.Contains(strings.Fields(out), id), nil
}

// cleanup removes a half-created sandbox. The caller's context may already be
// done, so it runs on its own.
func (d *Driver) cleanup(id string) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, _, _, err := d.run(ctx, removeArgs(id), nil); err != nil {
		d.log.Warn("could not remove half-created sbx sandbox", "sandbox", id, "error", err)
	}
	d.locks.Delete(id)
	if err := d.states.remove(id); err != nil {
		d.log.Warn("could not remove sbx sandbox state", "sandbox", id, "error", err)
	}
}

// maxCLIOutput bounds what the driver keeps of the CLI's own output.
const maxCLIOutput = 64 << 10

// run runs one sbx command and returns its output and exit code.
func (d *Driver) run(ctx context.Context, args []string, stdin []byte) (stdout, stderr string, exitCode int, err error) {
	out, errOut := newCapture(maxCLIOutput, nil), newCapture(maxCLIOutput, nil)
	cmd := Command{Args: args, Stdout: out, Stderr: errOut}
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	code, err := d.runner.Run(ctx, cmd)
	return out.String(), errOut.String(), code, err
}

// must runs one sbx command that has to succeed. args must not hold a secret:
// they end up in the error.
func (d *Driver) must(ctx context.Context, what string, args []string, stdin []byte) error {
	_, err := d.mustOutput(ctx, what, args, stdin)
	return err
}

// mustOutput is must for a command whose output matters: it returns what the
// command printed, stdout then stderr.
func (d *Driver) mustOutput(ctx context.Context, what string, args []string, stdin []byte) (string, error) {
	stdout, stderr, code, err := d.run(ctx, args, stdin)
	if err != nil {
		return "", fmt.Errorf("sbx: %s: %w", what, err)
	}
	if code != 0 {
		err := fmt.Errorf("sbx: %s: `%s %s` exited %d: %s", what, d.binary, strings.Join(args, " "), code, cliMessage(stderr))
		if notSignedIn(stderr) || policyUninitialized(stderr) {
			// Not a failure a retry fixes.
			return "", fmt.Errorf("%w: %w", sandbox.ErrUnavailable, err)
		}
		return "", err
	}
	return stdout + stderr, nil
}

// lock returns the mutex guarding the state of one sandbox.
func (d *Driver) lock(id string) *sync.Mutex {
	mu, _ := d.locks.LoadOrStore(id, &sync.Mutex{})
	return mu.(*sync.Mutex)
}

// loadState returns the stored state of id, or defaults for a sandbox whose
// state file is gone.
func (d *Driver) loadState(id string) (state, error) {
	st, found, err := d.states.load(id)
	if err != nil {
		return state{}, err
	}
	if !found {
		st = state{ID: id, Workspace: sandbox.WorkspacePath}
	}
	return st, nil
}

var idPattern = regexp.MustCompile(`^kojo-[a-z0-9]{6,40}$`)

// validID reports whether id is one this driver hands out. It keeps Get and
// Destroy away from sandboxes a person created with sbx.
func validID(id string) bool { return idPattern.MatchString(id) }

// newID returns a sandbox name sbx accepts: letters, digits and hyphens.
func newID() (string, error) {
	return randomName("kojo-", 8)
}

func randomName(prefix string, n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("sbx: generate id: %w", err)
	}
	return prefix + hex.EncodeToString(b), nil
}

// lastLine returns the last non-empty line of s, which is where a CLI puts
// its error.
func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}
