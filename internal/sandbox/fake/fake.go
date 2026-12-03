// Package fake is the sandbox driver unit tests use. It isolates nothing.
//
// New returns a driver whose sandboxes live in memory: a file tree for
// CopyIn and CopyOut and an Exec that only answers what a test scripted with
// OnExec. Nothing runs, so it is safe anywhere.
//
// NewLocal returns a driver with the same API whose sandboxes are plain
// directories on the host, and whose Exec RUNS THE COMMAND ON THE HOST with
// os/exec, as the user running the tests, with the host's network and the
// host's files in reach. It exists so the core's tests can exercise real
// file edits and a real git. It is not a sandbox: never give it code or
// commands you would not run yourself, and never wire it into a deployment.
// Its isolation level is sandbox.IsolationNone, which kojo doctor refuses
// outside dev mode.
//
// Both drivers record every Exec and every policy, so a test can assert what
// the core asked for. The egress allowlist and the credentials of a policy
// are recorded and not enforced: there is no proxy in front of a fake.
package fake

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/xavidop/kojo/internal/sandbox"
)

// Name is the driver's key in kojo.yaml.
const Name = "fake"

// ExecHandler scripts the in-memory driver's Exec. It returns the result of
// req and true, or false to let the next handler try. The request's Stdin is
// already read into memory and can be read again by every handler.
type ExecHandler func(sandboxID string, req sandbox.ExecRequest) (sandbox.ExecResult, bool)

// ExecRecord is one Exec a fake sandbox received.
type ExecRecord struct {
	SandboxID string
	// Request is the request as received, with Stdin, Stdout and Stderr
	// cleared.
	Request sandbox.ExecRequest
	// Stdin is what the request's Stdin held. The local driver records it
	// only for commands that read it.
	Stdin  string
	Result sandbox.ExecResult
	// Err is the error Exec returned.
	Err error
}

// PolicyRecord is one policy a fake sandbox received: the one in its spec at
// Create, then one per ApplyPolicy.
type PolicyRecord struct {
	SandboxID string
	Policy    sandbox.Policy
}

// Driver is the fake sandbox driver. It is safe for concurrent use.
type Driver struct {
	local bool
	root  string

	mu       sync.Mutex
	seq      int
	boxes    map[string]*box
	handlers []ExecHandler
	execs    []ExecRecord
	policies []PolicyRecord
}

var _ sandbox.Driver = (*Driver)(nil)

// New returns the in-memory driver.
func New() *Driver {
	return &Driver{boxes: map[string]*box{}}
}

// NewLocal returns the driver that runs commands on the host, in one
// directory per sandbox under root. It has NO ISOLATION and is for tests
// only: see the package comment. A second NewLocal on the same root finds
// the sandboxes of the first with Get, as a restarted process would.
func NewLocal(root string) *Driver {
	return &Driver{local: true, root: root, boxes: map[string]*box{}}
}

// Name returns "fake".
func (d *Driver) Name() string { return Name }

// Health reports IsolationNone and an unenforced allowlist. The in-memory
// driver accepts specs that need Docker (nothing runs anyway); the local one
// refuses them.
func (d *Driver) Health(context.Context) (sandbox.Health, error) {
	h := sandbox.Health{Isolation: sandbox.IsolationNone, Version: "fake", Docker: !d.local}
	if d.local {
		h.Detail = "fake local driver: commands run on the host without isolation; tests only"
	} else {
		h.Detail = "fake in-memory driver: nothing runs; tests only"
	}
	return h, nil
}

// OnExec adds a handler for the in-memory driver's Exec. Handlers are tried
// in the order they were added; a command none of them handles exits 127.
// The local driver runs commands for real and ignores handlers.
func (d *Driver) OnExec(h ExecHandler) {
	d.mu.Lock()
	d.handlers = append(d.handlers, h)
	d.mu.Unlock()
}

// Execs returns every Exec received so far, oldest first.
func (d *Driver) Execs() []ExecRecord {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.execs)
}

// Policies returns every policy received so far, oldest first.
func (d *Driver) Policies() []PolicyRecord {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.policies)
}

// Spec returns the spec a sandbox was created with. The local driver knows
// it only for sandboxes this instance created.
func (d *Driver) Spec(id string) (sandbox.SandboxSpec, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	b, ok := d.boxes[id]
	if !ok || !b.hasSpec {
		return sandbox.SandboxSpec{}, false
	}
	return b.spec, true
}

// meta is what the local driver stores next to a sandbox directory, so that
// another driver instance can find the sandbox again.
type meta struct {
	ID        string            `json:"id"`
	SessionID string            `json:"session_id,omitempty"`
	Skill     string            `json:"skill,omitempty"`
	Workspace string            `json:"workspace"`
	Env       map[string]string `json:"env,omitempty"`
	Expires   time.Time         `json:"expires,omitzero"`
}

// box is one fake sandbox.
type box struct {
	d       *Driver
	meta    meta
	spec    sandbox.SandboxSpec
	hasSpec bool

	// In memory: the file tree, guarded by Driver.mu.
	files map[string]*memFile
	// Local: the sandbox directory, <root>/<id>.
	dir string

	gone bool
}

var _ sandbox.Sandbox = (*box)(nil)

// ID returns the sandbox ID.
func (b *box) ID() string { return b.meta.ID }

var idPattern = regexp.MustCompile(`^fake-[a-z0-9]+$`)

// Create makes a sandbox. Its policy is recorded, not enforced.
func (d *Driver) Create(ctx context.Context, spec sandbox.SandboxSpec) (sandbox.Sandbox, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if d.local && spec.NeedsDocker {
		return nil, fmt.Errorf("fake: the local driver has no private Docker daemon: %w", sandbox.ErrUnavailable)
	}
	ws := spec.Workspace.Path
	if ws == "" {
		ws = sandbox.WorkspacePath
	}
	if !path.IsAbs(ws) {
		return nil, fmt.Errorf("fake: workspace path %q is not absolute", ws)
	}
	b := &box{d: d, spec: spec, hasSpec: true}
	b.meta = meta{SessionID: spec.SessionID, Skill: spec.Skill, Workspace: path.Clean(ws), Env: maps.Clone(spec.Env)}
	if spec.TTL > 0 {
		b.meta.Expires = time.Now().Add(spec.TTL)
	}

	if d.local {
		raw := make([]byte, 8)
		if _, err := rand.Read(raw); err != nil {
			return nil, fmt.Errorf("fake: generate sandbox ID: %w", err)
		}
		b.meta.ID = "fake-" + hex.EncodeToString(raw)
		b.dir = filepath.Join(d.root, b.meta.ID)
		for _, p := range []string{b.meta.Workspace, "/home", "/tmp"} {
			if err := os.MkdirAll(b.hostPath(p), 0o755); err != nil {
				return nil, fmt.Errorf("fake: create sandbox directory: %w", err)
			}
		}
		if err := b.writeMeta(); err != nil {
			return nil, err
		}
	}

	d.mu.Lock()
	if !d.local {
		d.seq++
		b.meta.ID = "fake-" + strconv.Itoa(d.seq)
		b.files = map[string]*memFile{}
		b.mkdirAll(b.meta.Workspace)
	}
	d.boxes[b.meta.ID] = b
	d.policies = append(d.policies, PolicyRecord{SandboxID: b.meta.ID, Policy: clonePolicy(spec.Policy)})
	d.mu.Unlock()
	return b, nil
}

// Get finds a sandbox. The local driver also finds sandboxes another
// instance created under the same root.
func (d *Driver) Get(ctx context.Context, id string) (sandbox.Sandbox, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.mu.Lock()
	b, ok := d.boxes[id]
	d.mu.Unlock()
	if ok {
		if d.local {
			if _, err := os.Stat(b.dir); err != nil {
				d.forget(id)
				return nil, sandbox.ErrNotFound
			}
		}
		return b, nil
	}
	if !d.local || !idPattern.MatchString(id) {
		return nil, sandbox.ErrNotFound
	}
	b = &box{d: d, dir: filepath.Join(d.root, id)}
	data, err := os.ReadFile(filepath.Join(b.dir, metaFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, sandbox.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("fake: read sandbox metadata: %w", err)
	}
	if err := json.Unmarshal(data, &b.meta); err != nil || b.meta.ID != id {
		return nil, fmt.Errorf("fake: sandbox %s has unreadable metadata", id)
	}
	d.mu.Lock()
	if known, ok := d.boxes[id]; ok {
		b = known
	} else {
		d.boxes[id] = b
	}
	d.mu.Unlock()
	return b, nil
}

func (d *Driver) forget(id string) {
	d.mu.Lock()
	if b, ok := d.boxes[id]; ok {
		b.gone = true
		delete(d.boxes, id)
	}
	d.mu.Unlock()
}

// Destroy removes a sandbox and its workspace.
func (d *Driver) Destroy(ctx context.Context, id string) error {
	b, err := d.Get(ctx, id)
	if err != nil {
		return err
	}
	d.forget(id)
	if d.local {
		if err := os.RemoveAll(b.(*box).dir); err != nil {
			return fmt.Errorf("fake: remove sandbox directory: %w", err)
		}
	}
	return nil
}

// Reap destroys the sandboxes whose TTL has passed and returns their IDs.
// The local driver also reaps sandboxes another instance left under its
// root.
func (d *Driver) Reap(ctx context.Context) ([]string, error) {
	now := time.Now()
	ids := map[string]time.Time{}
	d.mu.Lock()
	for id, b := range d.boxes {
		ids[id] = b.meta.Expires
	}
	d.mu.Unlock()
	if d.local {
		entries, err := os.ReadDir(d.root)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("fake: list sandboxes: %w", err)
		}
		for _, e := range entries {
			if _, known := ids[e.Name()]; known || !e.IsDir() {
				continue
			}
			if b, err := d.Get(ctx, e.Name()); err == nil {
				ids[e.Name()] = b.(*box).meta.Expires
			}
		}
	}
	var reaped []string
	for id, expires := range ids {
		if expires.IsZero() || now.Before(expires) {
			continue
		}
		if err := d.Destroy(ctx, id); err != nil && !errors.Is(err, sandbox.ErrNotFound) {
			return reaped, err
		}
		reaped = append(reaped, id)
	}
	slices.Sort(reaped)
	return reaped, nil
}

// WriteFile puts a file into a sandbox, creating its directories. A relative
// path is relative to the workspace. It is a shortcut for tests: the core
// uses CopyIn.
func (d *Driver) WriteFile(id, name string, data []byte) error {
	b, err := d.Get(context.Background(), id)
	if err != nil {
		return err
	}
	bx := b.(*box)
	p := bx.abs(name)
	if d.local {
		host := bx.hostPath(p)
		if err := os.MkdirAll(filepath.Dir(host), 0o755); err != nil {
			return err
		}
		return os.WriteFile(host, data, 0o644)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	bx.mkdirAll(path.Dir(p))
	bx.files[p] = &memFile{data: slices.Clone(data), mode: 0o644, modTime: time.Now()}
	return nil
}

// ReadFile returns a file of a sandbox. A relative path is relative to the
// workspace. A missing file is an error that wraps fs.ErrNotExist.
func (d *Driver) ReadFile(id, name string) ([]byte, error) {
	b, err := d.Get(context.Background(), id)
	if err != nil {
		return nil, err
	}
	bx := b.(*box)
	p := bx.abs(name)
	if d.local {
		return os.ReadFile(bx.hostPath(p))
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	f, ok := bx.files[p]
	if !ok || f.dir {
		return nil, &os.PathError{Op: "open", Path: p, Err: os.ErrNotExist}
	}
	return slices.Clone(f.data), nil
}

// HostPath returns where a sandbox path lives on the host. Only the local
// driver has one.
func (d *Driver) HostPath(id, name string) (string, error) {
	if !d.local {
		return "", errors.New("fake: the in-memory driver has no host paths")
	}
	b, err := d.Get(context.Background(), id)
	if err != nil {
		return "", err
	}
	bx := b.(*box)
	return bx.hostPath(bx.abs(name)), nil
}

// abs resolves a sandbox path: relative paths start at the workspace.
func (b *box) abs(name string) string {
	if name == "" {
		return b.meta.Workspace
	}
	if !path.IsAbs(name) {
		name = path.Join(b.meta.Workspace, name)
	}
	return path.Clean(name)
}

// alive reports ErrNotFound for a sandbox that was destroyed.
func (b *box) alive() error {
	b.d.mu.Lock()
	gone := b.gone
	b.d.mu.Unlock()
	if gone {
		return sandbox.ErrNotFound
	}
	return nil
}

// ApplyPolicy records the policy. A fake has no proxy, so nothing enforces
// it.
func (b *box) ApplyPolicy(ctx context.Context, p sandbox.Policy) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := b.alive(); err != nil {
		return err
	}
	b.d.mu.Lock()
	b.d.policies = append(b.d.policies, PolicyRecord{SandboxID: b.meta.ID, Policy: clonePolicy(p)})
	b.d.mu.Unlock()
	return nil
}

func clonePolicy(p sandbox.Policy) sandbox.Policy {
	out := sandbox.Policy{EgressAllow: slices.Clone(p.EgressAllow)}
	for _, c := range p.Credentials {
		c.Hosts = slices.Clone(c.Hosts)
		out.Credentials = append(out.Credentials, c)
	}
	return out
}

// Exec answers from the OnExec handlers (in memory) or runs the command on
// the host (local).
func (b *box) Exec(ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
	if err := ctx.Err(); err != nil {
		return sandbox.ExecResult{}, err
	}
	if err := b.alive(); err != nil {
		return sandbox.ExecResult{}, err
	}
	rec := ExecRecord{SandboxID: b.meta.ID, Request: req}
	rec.Request.Stdin, rec.Request.Stdout, rec.Request.Stderr = nil, nil, nil
	rec.Request.Command = slices.Clone(req.Command)
	rec.Request.Env = maps.Clone(req.Env)

	var stdin recordingReader
	if req.Stdin != nil {
		stdin.r = req.Stdin
		req.Stdin = &stdin
	}
	if b.d.local {
		rec.Result, rec.Err = b.execLocal(ctx, req)
	} else {
		rec.Result, rec.Err = b.execMemory(req)
	}
	rec.Stdin = stdin.String()
	b.d.mu.Lock()
	b.d.execs = append(b.d.execs, rec)
	b.d.mu.Unlock()
	return rec.Result, rec.Err
}

// execMemory asks the handlers. Stdin is read up front so every handler can
// read it.
func (b *box) execMemory(req sandbox.ExecRequest) (sandbox.ExecResult, error) {
	start := time.Now()
	var input []byte
	if req.Stdin != nil {
		data, err := io.ReadAll(req.Stdin)
		if err != nil {
			return sandbox.ExecResult{}, fmt.Errorf("fake: read stdin: %w", err)
		}
		input = data
	}
	b.d.mu.Lock()
	handlers := slices.Clone(b.d.handlers)
	b.d.mu.Unlock()

	res := sandbox.ExecResult{ExitCode: 127, Stderr: fmt.Sprintf("fake: no handler for command %q\n", req.Argv())}
	for _, h := range handlers {
		if req.Stdin != nil {
			req.Stdin = &replayReader{data: input}
		}
		if got, ok := h(b.meta.ID, req); ok {
			res = got
			break
		}
	}
	_, _ = io.WriteString(lenient(req.Stdout), res.Stdout)
	_, _ = io.WriteString(lenient(req.Stderr), res.Stderr)
	out, errOut := newCapBuffer(req.MaxOutput), newCapBuffer(req.MaxOutput)
	_, _ = io.WriteString(out, res.Stdout)
	_, _ = io.WriteString(errOut, res.Stderr)
	res.Stdout, res.Stderr = out.String(), errOut.String()
	if res.Duration == 0 {
		res.Duration = time.Since(start)
	}
	return res, nil
}

// replayReader reads the same bytes for each handler.
type replayReader struct {
	data []byte
	off  int
}

func (r *replayReader) Read(p []byte) (int, error) {
	if r.off >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.off:])
	r.off += n
	return n, nil
}

// recordingReader remembers what was read through it.
type recordingReader struct {
	r   io.Reader
	mu  sync.Mutex
	buf []byte
}

func (r *recordingReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 {
		r.mu.Lock()
		r.buf = append(r.buf, p[:n]...)
		r.mu.Unlock()
	}
	return n, err
}

func (r *recordingReader) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return string(r.buf)
}
