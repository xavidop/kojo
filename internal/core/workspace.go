package core

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
)

// Limits on what the core reads back from a sandbox. The sandbox is
// untrusted: nothing it produces is taken without a bound.
const (
	maxFileBytes   = 1 << 20  // one file read by a tool or pushed
	maxDiffBytes   = 2 << 20  // a diff kept for the critic and the result
	maxPushBytes   = 16 << 20 // everything pushed by one session
	maxPushedFiles = 500
)

// sandboxRef is a sandbox the session owns, as its checkpoint remembers it.
type sandboxRef struct {
	ID    string `json:"id"`
	Image string `json:"image"`
	// Created is when the sandbox was asked for: its lifetime (sandbox.ttl)
	// counts from about then.
	Created time.Time `json:"created,omitempty"`
	// Ready is set once the repository is cloned in it.
	Ready bool `json:"ready"`
	// Setup lists the skills whose kit setup commands ran in it.
	Setup []string `json:"setup,omitempty"`
}

// workspace holds the live handles of the session's sandboxes. Which one has
// the latest state of the workspace is in the checkpoint (state.Current).
type workspace struct {
	live map[string]sandbox.Sandbox // by sandbox ID
}

// gitEnv makes git usable for the core's own commands in any image: no
// prompts, and no "dubious ownership" refusal on the mounted workspace.
var gitEnv = map[string]string{
	"GIT_TERMINAL_PROMPT": "0",
	"GIT_CONFIG_COUNT":    "2",
	"GIT_CONFIG_KEY_0":    "safe.directory",
	"GIT_CONFIG_VALUE_0":  "*",
	"GIT_CONFIG_KEY_1":    "advice.detachedHead",
	"GIT_CONFIG_VALUE_1":  "false",
}

// sh runs one of the core's own shell commands in a sandbox and returns its
// stdout. A non-zero exit is an error carrying stderr.
func sh(ctx context.Context, sb sandbox.Sandbox, script string, env map[string]string, maxOutput int) (string, error) {
	full := map[string]string{}
	for k, v := range gitEnv {
		full[k] = v
	}
	for k, v := range env {
		full[k] = v
	}
	res, err := sb.Exec(ctx, sandbox.ExecRequest{Script: script, Dir: sandbox.WorkspacePath, Env: full,
		Timeout: 10 * time.Minute, MaxOutput: maxOutput})
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		msg := strings.TrimSpace(res.Stderr)
		if msg == "" {
			msg = strings.TrimSpace(res.Stdout)
		}
		return res.Stdout, fmt.Errorf("exit %d: %s", res.ExitCode, clip(msg, 2000))
	}
	return res.Stdout, nil
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// policyFor is the skill's kit policy plus what cloning the session's
// repository needs: its git host and the forge's read-only clone credential.
func (r *run) policyFor(sk *skills.Skill) sandbox.Policy {
	if r.historyOf() != nil {
		// The forge is reachable only while the core fetches (history.go).
		return r.historyPolicy(sk)
	}
	p := sk.Policy()
	if r.st.CloneURL == "" {
		return p
	}
	u, err := url.Parse(r.st.CloneURL)
	if err != nil || u.Hostname() == "" {
		return p
	}
	// With the port when the forge is not on 443 or 80: an entry without
	// one allows only those.
	host := sandbox.EgressHost(u)
	if !contains(p.EgressAllow, host) {
		p.EgressAllow = append(p.EgressAllow, host)
	}
	forgeName, _, _ := strings.Cut(r.ses.Repo, "/")
	for i, c := range p.Credentials {
		if c.Name == forgeName {
			if !contains(c.Hosts, host) {
				p.Credentials[i].Hosts = append(c.Hosts, host)
			}
			return p
		}
	}
	p.Credentials = append(p.Credentials, sandbox.CredentialRef{Name: forgeName, Hosts: []string{host}, Scope: "contents:read"})
	return p
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// sandboxFor returns the sandbox a skill runs in, creating it and preparing
// the workspace on first use. A session has one sandbox per image; when a
// skill needs another image the workspace is carried over.
func (r *run) sandboxFor(ctx context.Context, parent string, sk *skills.Skill) (sandbox.Sandbox, error) {
	spec := sk.Spec(r.ses.ID, r.e.DefaultImage, r.e.SandboxTTL)
	spec.Policy = r.policyFor(sk)
	if spec.Image == "" {
		return nil, errors.New("the skill's kit names no image and the deployment has no default (sandbox.image)")
	}
	// A kit's needs_docker is a wish the driver may not be able to grant
	// (gVisor, plain containers). The skill then runs without Docker and
	// its subagent is told so, instead of the skill being unusable there.
	if spec.NeedsDocker && !r.e.dockerAvailable(ctx) {
		spec.NeedsDocker = false
	}
	if r.ws == nil {
		r.ws = &workspace{live: map[string]sandbox.Sandbox{}}
	}
	if r.st.Sandboxes == nil {
		r.st.Sandboxes = map[string]*sandboxRef{}
	}

	ref := r.st.Sandboxes[spec.Image]
	var sb sandbox.Sandbox
	if ref != nil {
		if live, ok := r.ws.live[ref.ID]; ok {
			sb = live
		} else {
			got, err := r.e.Driver.Get(ctx, ref.ID)
			switch {
			case errors.Is(err, sandbox.ErrNotFound):
				r.log.Warn("the session's sandbox is gone, creating a new one", "sandbox", ref.ID)
				delete(r.st.Sandboxes, spec.Image)
				ref = nil
			case err != nil:
				return nil, fmt.Errorf("sandbox %s: %w", ref.ID, err)
			default:
				sb = got
				// kōjō stopped while the session used this sandbox, maybe
				// in the middle of an on_base check.
				if ref.Ready {
					if err := r.undoOnBaseSwap(ctx, sb); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	if ref == nil {
		// Some drivers (sbx) fix a sandbox's credential routes when it is
		// created: later skills can refresh a credential but not add one.
		// So the sandbox is created knowing every credential the session's
		// skills on this image may need. The egress allowlist stays this
		// skill's, and is narrowed again before each skill runs.
		createSpec := spec
		createSpec.Policy.Credentials = r.withHistoryCredentials(r.withLinkedCredentials(r.withReferenceCredentials(r.credentialsFor(ctx, spec.Image, spec.Policy.Credentials))))
		_, done := r.step(ctx, parent, store.StepSandbox, "create sandbox", map[string]any{
			"driver": r.e.Driver.Name(), "image": spec.Image, "skill": sk.Name, "needs_docker": spec.NeedsDocker,
			"egress": spec.Policy.EgressAllow})
		started, asked := time.Now(), r.e.now()
		created, err := r.e.Driver.Create(ctx, createSpec)
		if err != nil {
			done(nil, err)
			return nil, fmt.Errorf("create sandbox: %w", err)
		}
		r.e.Metrics.sandboxStarted(r.e.Driver.Name(), time.Since(started))
		done(map[string]any{"sandbox": created.ID(), "seconds": time.Since(started).Seconds()}, nil)
		r.audit(ctx, "sandbox.create", created.ID(), map[string]any{"image": spec.Image, "skill": sk.Name})
		sb = created
		ref = &sandboxRef{ID: created.ID(), Image: spec.Image, Created: asked}
		r.st.Sandboxes[spec.Image] = ref
		r.save(ctx)
	}
	r.ws.live[ref.ID] = sb

	// Applied before every skill: it narrows the sandbox to this skill's
	// allowlist and refreshes short-lived tokens.
	if err := sb.ApplyPolicy(ctx, spec.Policy); err != nil {
		return nil, fmt.Errorf("apply sandbox policy: %w", err)
	}

	if !ref.Ready {
		// A workspace carried over from another sandbox of the session
		// brings its reference and linked repositories along.
		carried := r.st.Current != "" && r.st.Current != sb.ID()
		if err := r.prepare(ctx, parent, sb, sk); err != nil {
			return nil, err
		}
		if !carried {
			if err := r.prepareReferences(ctx, parent, sb, spec.Policy); err != nil {
				return nil, err
			}
			if err := r.prepareLinked(ctx, parent, sb, spec.Policy); err != nil {
				return nil, err
			}
		}
		ref.Ready = true
		r.save(ctx)
	} else if r.st.Current != "" && r.st.Current != ref.ID {
		from, err := r.attach(ctx, r.st.Current)
		if err != nil {
			return nil, err
		}
		if err := r.carryOver(ctx, from, sb); err != nil {
			return nil, err
		}
	}
	r.st.Current = ref.ID
	return sb, nil
}

// attach returns the live handle of one of the session's sandboxes.
func (r *run) attach(ctx context.Context, id string) (sandbox.Sandbox, error) {
	if r.ws == nil {
		r.ws = &workspace{live: map[string]sandbox.Sandbox{}}
	}
	if sb, ok := r.ws.live[id]; ok {
		return sb, nil
	}
	sb, err := r.e.Driver.Get(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("sandbox %s: %w", id, err)
	}
	r.ws.live[id] = sb
	return sb, nil
}

// currentSandbox is the sandbox with the latest state of the workspace, or
// nil when the session never used one.
func (r *run) currentSandbox(ctx context.Context) (sandbox.Sandbox, error) {
	if r.st.Current == "" {
		return nil, nil
	}
	return r.attach(ctx, r.st.Current)
}

// credentialsFor returns the union of the credentials the session's usable
// skills may give sandboxes of the given image, starting from base.
func (r *run) credentialsFor(ctx context.Context, image string, base []sandbox.CredentialRef) []sandbox.CredentialRef {
	fork := sync.OnceValue(func() bool { return r.holdsForkCode(ctx) })
	out := make([]sandbox.CredentialRef, 0, len(base))
	for _, c := range base {
		out = mergeCredential(out, c)
	}
	for _, sk := range r.usable() {
		img := sk.Kit.Image
		if img == "" {
			img = r.e.DefaultImage
		}
		if img != image {
			continue
		}
		for _, c := range r.skillCredentials(ctx, sk, fork) {
			out = mergeCredential(out, c)
		}
	}
	return out
}

// skillCredentials are the credentials a skill's run may give its sandbox:
// its kit's (with the forge's clone credential), and those its run adds
// later, the command servers' of settings/mcp it may use and the key of the
// coding-agent CLI it runs on (agentrun.go). fork says whether the
// workspace holds a fork's code (holdsForkCode); it is asked only when a
// credential depends on it.
func (r *run) skillCredentials(ctx context.Context, sk *skills.Skill, fork func() bool) []sandbox.CredentialRef {
	out := append(slices.Clone(r.policyFor(sk).Credentials), r.mcpCredentials(sk, fork)...)
	return append(out, r.engineCredentials(ctx, sk, fork)...)
}

// mergeCredential adds c to refs: a new name is appended, a known one gets
// the hosts it lacks (keeping its scope). refs is changed in place; the
// host lists of its entries and of c are copied, never written to, so a
// list shared with a kit or a policy stays as it was.
//
// A reference with a header of its own (an engine's key, sent the way its
// CLI sends it) stays apart from one of the same name that uses the
// credential's header, and on the hosts they share it wins: a credential is
// sent one way on a host (sbx refuses one resolved twice for a host, and
// kojo-proxy would set both headers there). A reference left with no host
// is dropped.
func mergeCredential(refs []sandbox.CredentialRef, c sandbox.CredentialRef) []sandbox.CredentialRef {
	c.Hosts = slices.Clone(c.Hosts)
	shared := func(hosts []string) func(string) bool {
		return func(h string) bool { return contains(hosts, h) }
	}
	taken := false // every host of c is another reference's
	out := refs[:0]
	for _, x := range refs {
		if x.Name == c.Name && (x.Header != c.Header || x.Format != c.Format) {
			switch {
			case c.Header != "" && x.Header == "" && slices.ContainsFunc(x.Hosts, shared(c.Hosts)):
				x.Hosts = slices.DeleteFunc(slices.Clone(x.Hosts), shared(c.Hosts))
				if len(x.Hosts) == 0 {
					continue
				}
			case x.Header != "" && slices.ContainsFunc(c.Hosts, shared(x.Hosts)):
				c.Hosts = slices.DeleteFunc(c.Hosts, shared(x.Hosts))
				taken = len(c.Hosts) == 0
			}
		}
		out = append(out, x)
	}
	refs = out
	if taken {
		return refs
	}
	i := slices.IndexFunc(refs, func(x sandbox.CredentialRef) bool {
		return x.Name == c.Name && x.Header == c.Header && x.Format == c.Format
	})
	if i < 0 {
		return append(refs, c)
	}
	merged := refs[i]
	merged.Hosts = slices.Clone(merged.Hosts)
	for _, h := range c.Hosts {
		if !contains(merged.Hosts, h) {
			merged.Hosts = append(merged.Hosts, h)
		}
	}
	refs[i] = merged
	return refs
}

// carryOver copies the workspace from the sandbox that has its latest state
// into another one.
func (r *run) carryOver(ctx context.Context, from, to sandbox.Sandbox) error {
	if from == nil {
		return nil
	}
	rc, err := from.CopyOut(ctx, sandbox.WorkspacePath)
	if err != nil {
		return fmt.Errorf("carry the workspace over: %w", err)
	}
	defer func() { _ = rc.Close() }()
	if _, err := sh(ctx, to, `find . -mindepth 1 -maxdepth 1 -exec rm -rf {} +`, nil, 0); err != nil {
		return fmt.Errorf("carry the workspace over: %w", err)
	}
	// CopyOut names entries relative to the workspace's parent.
	if err := to.CopyIn(ctx, path.Dir(sandbox.WorkspacePath), rc); err != nil {
		return fmt.Errorf("carry the workspace over: %w", err)
	}
	return nil
}

// prepare fills a new sandbox's workspace: from another sandbox of the
// session, from an eval fixture, or by cloning the repository.
func (r *run) prepare(ctx context.Context, parent string, sb sandbox.Sandbox, sk *skills.Skill) error {
	_, done := r.step(ctx, parent, store.StepSandbox, "prepare workspace", map[string]any{"sandbox": sb.ID()})
	err := r.prepareWorkspace(ctx, sb)
	done(map[string]any{"base_sha": r.st.BaseSHA}, err)
	return err
}

// runSetup runs a kit's setup commands, once per skill and sandbox.
func (r *run) runSetup(ctx context.Context, parent string, sb sandbox.Sandbox, sk *skills.Skill) error {
	if len(sk.Kit.Setup) == 0 {
		return nil
	}
	var ref *sandboxRef
	for _, candidate := range r.st.Sandboxes {
		if candidate.ID == sb.ID() {
			ref = candidate
		}
	}
	if ref == nil || contains(ref.Setup, sk.Name) {
		return nil
	}
	for _, cmd := range sk.Kit.Setup {
		_, done := r.step(ctx, parent, store.StepExec, "kit setup", map[string]any{"command": cmd})
		_, err := sh(ctx, sb, cmd, nil, 0)
		done(nil, err)
		if err != nil {
			return fmt.Errorf("kit setup %q: %w", clip(cmd, 80), err)
		}
	}
	ref.Setup = append(ref.Setup, sk.Name)
	r.save(ctx)
	return nil
}

const identity = `git config user.name kojo && git config user.email kojo@users.noreply.invalid`

func (r *run) prepareWorkspace(ctx context.Context, sb sandbox.Sandbox) error {
	if r.st.Current != "" && r.st.Current != sb.ID() {
		from, err := r.attach(ctx, r.st.Current)
		if err != nil {
			return err
		}
		return r.carryOver(ctx, from, sb)
	}
	req := r.ses.Request
	switch {
	case req.History != nil:
		// An issue from the repository's history: the commit before its
		// fix, and nothing after it (history.go).
		return r.cloneHistory(ctx, sb)
	case req.Inputs["KOJO_FIXTURE"] != "":
		if r.e.Fixtures == nil {
			return errors.New("the request names an eval fixture but this process has none")
		}
		fsys, err := r.e.Fixtures(req.Inputs["KOJO_FIXTURE"])
		if err != nil {
			return err
		}
		buf, err := tarFS(fsys)
		if err != nil {
			return err
		}
		if err := sb.CopyIn(ctx, sandbox.WorkspacePath, buf); err != nil {
			return fmt.Errorf("seed the fixture: %w", err)
		}
		out, err := sh(ctx, sb, `set -e
git init -q .
`+identity+`
git add -A .
git commit -q --allow-empty -m "fixture"
git rev-parse HEAD`, nil, 0)
		if err != nil {
			return fmt.Errorf("seed the fixture: %w", err)
		}
		r.st.BaseSHA = lastLine(out)
		// A case on a pull request with a diff: a base commit under the
		// fixture, for on_base checks (onbase.go).
		if err := r.seedFixturePR(ctx, sb); err != nil {
			return err
		}
	case r.st.CloneURL != "":
		// The URL carries no credentials: the proxy adds the read-only
		// token on the way out. URL and ref travel as environment, never as
		// shell text.
		out, err := sh(ctx, sb, `set -e
if [ ! -d .git ]; then
  git init -q .
  git remote add origin "$KOJO_CLONE_URL"
fi
`+identity+`
git fetch -q --depth 50 origin "$KOJO_REF"
git checkout -q -B kojo-work FETCH_HEAD
git rev-parse HEAD`, map[string]string{"KOJO_CLONE_URL": r.st.CloneURL, "KOJO_REF": r.st.Ref}, 0)
		if err != nil {
			return fmt.Errorf("clone %s: %w", r.ses.Repo, err)
		}
		r.st.BaseSHA = lastLine(out)
	default:
		out, err := sh(ctx, sb, `set -e
git init -q .
`+identity+`
git commit -q --allow-empty -m "empty"
git rev-parse HEAD`, nil, 0)
		if err != nil {
			return fmt.Errorf("init the workspace: %w", err)
		}
		r.st.BaseSHA = lastLine(out)
	}
	return nil
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return strings.TrimSpace(s[i+1:])
	}
	return s
}

// tarFS writes a file system as a tar stream.
func tarFS(fsys fs.FS) (*bytes.Buffer, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == "." {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			return tw.WriteHeader(&tar.Header{Name: p + "/", Typeflag: tar.TypeDir, Mode: 0o755})
		}
		b, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		mode := int64(0o644)
		if info.Mode()&0o111 != 0 {
			mode = 0o755
		}
		if err := tw.WriteHeader(&tar.Header{Name: p, Typeflag: tar.TypeReg, Mode: mode, Size: int64(len(b))}); err != nil {
			return err
		}
		_, err = tw.Write(b)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &buf, tw.Close()
}

// tarFile writes one file as a tar stream, for CopyIn.
func tarFile(name string, content []byte, mode int64) *bytes.Buffer {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: mode, Size: int64(len(content))})
	_, _ = tw.Write(content)
	_ = tw.Close()
	return &buf
}

// errTooLarge is returned when a sandbox file exceeds a core limit.
var errTooLarge = errors.New("file is too large")

// readFile reads one regular file of the workspace through CopyOut, with a
// size bound. It returns the content and the git file mode.
func readFile(ctx context.Context, sb sandbox.Sandbox, rel string, limit int64) ([]byte, string, error) {
	rc, err := sb.CopyOut(ctx, path.Join(sandbox.WorkspacePath, rel))
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = rc.Close() }()
	tr := tar.NewReader(rc)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil, "", fmt.Errorf("%s: not a regular file", rel)
		}
		if err != nil {
			return nil, "", err
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		if h.Size > limit {
			return nil, "", fmt.Errorf("%s: %w (%d bytes, limit %d)", rel, errTooLarge, h.Size, limit)
		}
		b, err := io.ReadAll(io.LimitReader(tr, limit+1))
		if err != nil {
			return nil, "", err
		}
		mode := "100644"
		if h.Mode&0o111 != 0 {
			mode = "100755"
		}
		return b, mode, nil
	}
}

// cleanRel validates a path a model gave: relative, inside the workspace.
func cleanRel(p string) (string, error) {
	p = strings.TrimSpace(p)
	p = strings.TrimPrefix(p, sandbox.WorkspacePath+"/")
	if p == "" || p == sandbox.WorkspacePath {
		return ".", nil
	}
	if strings.ContainsRune(p, 0) {
		return "", errors.New("path contains a NUL byte")
	}
	c := path.Clean(p)
	if path.IsAbs(c) || c == ".." || strings.HasPrefix(c, "../") {
		return "", fmt.Errorf("path %q is outside the workspace", p)
	}
	if c == ".git" || strings.HasPrefix(c, ".git/") {
		return "", errors.New("the .git directory is off limits")
	}
	return c, nil
}

// change is one changed file of a diff.
type change struct {
	Path    string
	Status  string // A, M, D
	Added   int
	Removed int
}

// diffInfo describes the workspace's changes since a base (a commit or a
// tree).
type diffInfo struct {
	Files   []change
	Added   int
	Removed int
	// Patch is the unified diff, truncated at maxDiffBytes.
	Patch string
}

func (d *diffInfo) paths() []string {
	out := make([]string, len(d.Files))
	for i, f := range d.Files {
		out[i] = f.Path
	}
	return out
}

// snapshotTree stages everything and returns the tree: a marker a later diff
// is measured from.
func snapshotTree(ctx context.Context, sb sandbox.Sandbox) (string, error) {
	out, err := sh(ctx, sb, `git add -A . && git write-tree`, nil, 0)
	if err != nil {
		return "", fmt.Errorf("snapshot the workspace: %w", err)
	}
	return lastLine(out), nil
}

// diffSince stages everything and diffs it against base. The reference
// repositories (.kojo/refs) are ignored by git when they are staged, and
// left out of the diff by the core's own pathspec whatever the index holds:
// what a session read from another repository is never part of its change.
// The linked repositories (.kojo/linked) are left out the same way; each is
// diffed on its own with diffIn.
func diffSince(ctx context.Context, sb sandbox.Sandbox, base string, withPatch bool) (*diffInfo, error) {
	return diffIn(ctx, sb, "", base, withPatch)
}

// diffIn is diffSince in a directory of the workspace: "" for the session's
// repository, or a linked repository's checkout, which is a git repository
// of its own. Paths are relative to that repository; its patch names them
// as the workspace does (.kojo/linked/web/...), so patches of several
// repositories read as one.
func diffIn(ctx context.Context, sb sandbox.Sandbox, dir, base string, withPatch bool) (*diffInfo, error) {
	env := map[string]string{"KOJO_BASE": base}
	cd, pathspec, prefix := "", notReferences, ""
	if dir != "" {
		env["KOJO_DIR"] = dir
		cd, pathspec = `cd "$KOJO_DIR" && `, "--"
		prefix = ` --src-prefix="a/$KOJO_DIR/" --dst-prefix="b/$KOJO_DIR/"`
	}
	out, err := sh(ctx, sb, cd+`git add -A . && git diff --cached --no-renames --name-status -z "$KOJO_BASE" `+pathspec+` && printf '\001' && git diff --cached --no-renames --numstat -z "$KOJO_BASE" `+pathspec, env, 4<<20)
	if err != nil {
		return nil, fmt.Errorf("diff the workspace: %w", err)
	}
	names, stats, _ := strings.Cut(out, "\x01")
	d := &diffInfo{}
	byPath := map[string]*change{}
	fields := strings.Split(names, "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		status, p := strings.TrimSpace(fields[i]), fields[i+1]
		if status == "" || p == "" || (dir == "" && (isReferencePath(p) || isLinkedPath(p))) {
			continue
		}
		d.Files = append(d.Files, change{Path: p, Status: status[:1]})
	}
	for i := range d.Files {
		byPath[d.Files[i].Path] = &d.Files[i]
	}
	for _, rec := range strings.Split(stats, "\x00") {
		parts := strings.SplitN(strings.TrimSpace(rec), "\t", 3)
		if len(parts) != 3 {
			continue
		}
		c, ok := byPath[parts[2]]
		if !ok {
			continue
		}
		c.Added, _ = strconv.Atoi(parts[0]) // "-" for binary files: 0
		c.Removed, _ = strconv.Atoi(parts[1])
		d.Added += c.Added
		d.Removed += c.Removed
	}
	if withPatch && len(d.Files) > 0 {
		patch, err := sh(ctx, sb, cd+`git diff --cached --no-renames --no-color --no-ext-diff`+prefix+` "$KOJO_BASE" `+pathspec, env, maxDiffBytes)
		if err != nil {
			return nil, fmt.Errorf("diff the workspace: %w", err)
		}
		d.Patch = patch
	}
	return d, nil
}
