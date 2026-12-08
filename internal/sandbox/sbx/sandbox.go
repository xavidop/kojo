package sbx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/sandbox"
)

// sbxSandbox is one sandbox. It holds no state of its own: everything is read
// from the driver's state file, so two processes can work on one sandbox.
type sbxSandbox struct {
	d  *Driver
	id string
}

var _ sandbox.Sandbox = (*sbxSandbox)(nil)

// ID returns the sandbox name in sbx.
func (s *sbxSandbox) ID() string { return s.id }

// Exec runs a command with `sbx exec`. Besides the request's environment the
// command sees the spec's environment and a KOJO_CRED_<NAME> placeholder per
// credential.
func (s *sbxSandbox) Exec(ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
	if len(req.Command) == 0 && req.Script == "" {
		return sandbox.ExecResult{}, errors.New("sbx: exec needs a command or a script")
	}
	st, err := s.d.loadState(s.id)
	if err != nil {
		return sandbox.ExecResult{}, err
	}
	env := map[string]string{}
	maps.Copy(env, st.Env)
	maps.Copy(env, req.Env)
	// After the request's own git configuration, not instead of it.
	own, _ := strconv.Atoi(env["GIT_CONFIG_COUNT"])
	maps.Copy(env, loopbackGitEnv(minus(append(slices.Clone(st.KitAllow), st.ExtraAllow...), st.Denied), max(own, 0)))
	for _, name := range st.Credentials {
		env[placeholderEnv(name)] = sandbox.Placeholder(name)
	}
	dir := st.Workspace
	if req.Dir != "" {
		dir = absolute(st.Workspace, req.Dir)
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = sandbox.DefaultExecTimeout
	}
	maxOutput := req.MaxOutput
	if maxOutput <= 0 {
		maxOutput = sandbox.DefaultMaxOutput
	}
	stdout, stderr := newCapture(maxOutput, req.Stdout), newCapture(maxOutput, req.Stderr)

	start := time.Now()
	code, timedOut, err := s.exec(ctx, timeout, execOptions{Dir: dir, Env: env, Stdin: req.Stdin != nil}, req.Argv(), req.Stdin, stdout, stderr)
	res := sandbox.ExecResult{
		ExitCode: code,
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
		TimedOut: timedOut,
		Duration: time.Since(start),
	}
	if err != nil {
		return res, err
	}
	if code == exitCannotRun {
		// sbx could not run the command. Tell a vanished sandbox apart from
		// everything else.
		if exists, lsErr := s.d.exists(ctx, s.id); lsErr == nil && !exists {
			return res, fmt.Errorf("%w: %q", sandbox.ErrNotFound, s.id)
		}
		return res, fmt.Errorf("sbx: could not run the command in %s: %s", s.id, cliMessage(res.Stderr))
	}
	return res, nil
}

// exec runs argv in the sandbox, tagged so that a timeout or a cancelled ctx
// can kill it and everything it started. timeout zero means no limit besides
// ctx.
func (s *sbxSandbox) exec(ctx context.Context, timeout time.Duration, o execOptions, argv []string, stdin io.Reader, stdout, stderr io.Writer) (code int, timedOut bool, err error) {
	marker, err := randomName("", 12)
	if err != nil {
		return -1, false, err
	}
	env := maps.Clone(o.Env)
	if env == nil {
		env = map[string]string{}
	}
	env[execMarker] = marker
	o.Env = env

	// The CLI gets its own context: killing it does not stop the command in
	// the VM, so on a timeout the command is killed first and the CLI is left
	// to exit by itself.
	cliCtx, stopCLI := context.WithCancel(context.WithoutCancel(ctx))
	defer stopCLI()
	done := make(chan struct{})
	go func() {
		defer close(done)
		code, err = s.d.runner.Run(cliCtx, Command{Args: execArgs(s.id, o, argv), Stdin: stdin, Stdout: stdout, Stderr: stderr})
	}()

	var deadline <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		deadline = timer.C
	}
	select {
	case <-done:
		return code, false, err
	case <-deadline:
		timedOut = true
	case <-ctx.Done():
	}
	s.kill(marker)
	select {
	case <-done:
	case <-time.After(s.d.killGrace):
		stopCLI()
		<-done
	}
	if ctx.Err() != nil {
		return -1, false, ctx.Err()
	}
	return 124, true, nil
}

// kill ends every process of one Exec. It runs on its own context: the one
// that started the command has just ended.
func (s *sbxSandbox) kill(marker string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	args := execArgs(s.id, execOptions{}, []string{"sh", "-c", killScript, "kojo-kill", marker})
	if _, _, code, err := s.d.run(ctx, args, nil); err != nil || code != 0 {
		s.d.log.Warn("could not kill a timed out command", "sandbox", s.id, "exit", code, "error", err)
	}
}

// CopyIn extracts a tar stream into dst, through `tar` in the sandbox.
func (s *sbxSandbox) CopyIn(ctx context.Context, dst string, r io.Reader) error {
	st, err := s.d.loadState(s.id)
	if err != nil {
		return err
	}
	dst = absolute(st.Workspace, dst)
	stderr := newCapture(maxCLIOutput, nil)
	code, _, err := s.exec(ctx, 0, execOptions{Stdin: true}, []string{"sh", "-c", copyInScript, "kojo-copy", dst}, r, io.Discard, stderr)
	if err != nil {
		return fmt.Errorf("sbx: copy into %s: %w", dst, err)
	}
	if code != 0 {
		return fmt.Errorf("sbx: copy into %s: tar exited %d: %s", dst, code, lastLine(stderr.String()))
	}
	return nil
}

// CopyOut streams src as a tar archive, through `tar` in the sandbox. A
// failure after the stream started is reported by Read.
func (s *sbxSandbox) CopyOut(ctx context.Context, src string) (io.ReadCloser, error) {
	st, err := s.d.loadState(s.id)
	if err != nil {
		return nil, err
	}
	src = absolute(st.Workspace, src)
	probe := newCapture(maxCLIOutput, nil)
	code, _, err := s.exec(ctx, 0, execOptions{}, []string{"test", "-e", src}, nil, io.Discard, probe)
	if err != nil {
		return nil, fmt.Errorf("sbx: copy out of %s: %w", src, err)
	}
	if code != 0 {
		return nil, fmt.Errorf("sbx: copy out of %s: no such file or directory in sandbox %s", src, s.id)
	}

	ctx, cancel := context.WithCancel(ctx)
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		stderr := newCapture(maxCLIOutput, nil)
		argv := []string{"tar", "-cf", "-", "-C", path.Dir(src), "--", path.Base(src)}
		code, _, err := s.exec(ctx, 0, execOptions{}, argv, nil, pw, stderr)
		switch {
		case err != nil:
			_ = pw.CloseWithError(fmt.Errorf("sbx: copy out of %s: %w", src, err))
		case code != 0:
			_ = pw.CloseWithError(fmt.Errorf("sbx: copy out of %s: tar exited %d: %s", src, code, lastLine(stderr.String())))
		default:
			_ = pw.Close()
		}
	}()
	return &copyStream{PipeReader: pr, cancel: cancel, done: done}, nil
}

// copyStream is the reader CopyOut returns. Close stops the tar in the
// sandbox when the caller did not read to the end.
type copyStream struct {
	*io.PipeReader
	cancel context.CancelFunc
	done   chan struct{}
}

// Close ends the stream and waits for the tar command to be gone.
func (c *copyStream) Close() error {
	err := c.PipeReader.Close()
	c.cancel()
	<-c.done
	return err
}

// ApplyPolicy brings the sandbox's rules in line with p and stores fresh
// credential values. The kit's allowlist and credential routes are fixed when
// the sandbox is created, so the difference is expressed as sandbox-scoped
// rules: extra hosts are allowed, kit hosts p no longer lists are denied. A
// credential the kit did not declare is an error.
func (s *sbxSandbox) ApplyPolicy(ctx context.Context, p sandbox.Policy) error {
	mu := s.d.lock(s.id)
	mu.Lock()
	defer mu.Unlock()

	st, err := s.d.loadState(s.id)
	if err != nil {
		return err
	}
	creds, err := s.d.resolve(ctx, st.SessionID, p.Credentials)
	if err != nil {
		return err
	}
	wantServices, err := kitServices(creds)
	if err != nil {
		return err
	}
	for _, w := range wantServices {
		i := slices.IndexFunc(st.Services, func(k Service) bool { return k.Name == w.Name })
		if i < 0 {
			return fmt.Errorf("sbx: credential %q on %s is not in the kit sandbox %s was created with; sbx fixes credential routes at creation, so this needs a new sandbox created with it: %w", w.Credential, w.Host, s.id, sandbox.ErrCredentialFixed)
		}
		if !strings.EqualFold(st.Services[i].Header, w.Header) {
			return fmt.Errorf("sbx: credential %q on %s now uses header %s, the sandbox was created with %s; this needs a new sandbox: %w", w.Credential, w.Host, w.Header, st.Services[i].Header, sandbox.ErrCredentialFixed)
		}
	}
	want, err := kitAllow(p.EgressAllow, wantServices)
	if err != nil {
		return err
	}

	// Rules. A host is in at most one of ExtraAllow and Denied, so a new
	// rule never meets the opposite rule in the sandbox's scope (which sbx
	// refuses).
	steps := []struct {
		what  string
		hosts []string
		args  func(string, []string) []string
	}{
		{"drop allow rules", minus(st.ExtraAllow, want), policyRemoveArgs},
		{"drop deny rules", intersect(st.Denied, want), policyRemoveArgs},
		{"add allow rules", minus(minus(want, st.KitAllow), st.ExtraAllow), policyAllowArgs},
		{"add deny rules", minus(minus(st.KitAllow, want), st.Denied), policyDenyArgs},
	}
	for _, step := range steps {
		if len(step.hosts) == 0 {
			continue
		}
		if err := s.d.must(ctx, step.what, step.args(s.id, step.hosts), nil); err != nil {
			return err
		}
	}
	st.ExtraAllow = minus(want, st.KitAllow)
	st.Denied = minus(st.KitAllow, want)
	if err := s.d.states.save(st); err != nil {
		return err
	}

	// Read-only rules go in before a credential's value is stored, and come
	// out only after it is gone, so a read-only credential is never set on
	// a write.
	readOnly := readOnlyHosts(creds)
	if err := s.addReadOnlyRules(ctx, &st, readOnly); err != nil {
		return err
	}
	if err := s.syncSecrets(ctx, &st, creds); err != nil {
		return err
	}
	if err := s.removeReadOnlyRules(ctx, &st, staleReadOnly(st, readOnly)); err != nil {
		return err
	}
	st.Credentials = st.Credentials[:0]
	for _, ref := range p.Credentials {
		st.Credentials = append(st.Credentials, ref.Name)
	}
	return s.d.states.save(st)
}

// storeSecrets hands the values of creds to sbx for a sandbox that was just
// created.
func (s *sbxSandbox) storeSecrets(ctx context.Context, creds []sandbox.HostCredential) error {
	mu := s.d.lock(s.id)
	mu.Lock()
	defer mu.Unlock()
	st, err := s.d.loadState(s.id)
	if err != nil {
		return err
	}
	if err := s.syncSecrets(ctx, &st, creds); err != nil {
		return err
	}
	return s.d.states.save(st)
}

// syncSecrets stores the value of every credential in sbx's secret store,
// scoped to this sandbox, and removes the ones that are no longer wanted. The
// value travels on stdin: it is in no command line, log or file kōjō writes.
func (s *sbxSandbox) syncSecrets(ctx context.Context, st *state, creds []sandbox.HostCredential) error {
	var kept []string
	for _, c := range creds {
		if c.Value == "" {
			return fmt.Errorf("sbx: credential %q resolved to an empty value for %s", c.Name, c.Host)
		}
		service := serviceName(c.Name, c.Host)
		if err := s.d.must(ctx, "store credential "+c.Name, secretSetArgs(s.id, service), []byte(c.Value)); err != nil {
			return err
		}
		kept = append(kept, service)
	}
	for _, service := range minus(st.Secrets, kept) {
		if err := s.d.must(ctx, "remove credential", secretRemoveArgs(s.id, service), nil); err != nil {
			return err
		}
	}
	slices.Sort(kept)
	st.Secrets = slices.Compact(kept)
	return nil
}

// waitReady runs a no-op until it succeeds: `sbx create` returns once the
// sandbox exists, and its first exec boots the VM.
func (s *sbxSandbox) waitReady(ctx context.Context) error {
	var last string
	for {
		stderr := newCapture(maxCLIOutput, nil)
		code, _, err := s.exec(ctx, 0, execOptions{}, []string{"true"}, nil, io.Discard, stderr)
		if err == nil && code == 0 {
			return nil
		}
		if err != nil {
			last = err.Error()
		} else {
			last = fmt.Sprintf("exit %d: %s", code, cliMessage(stderr.String()))
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("sbx: sandbox %s did not become ready: %s", s.id, last)
		case <-time.After(2 * time.Second):
		}
	}
}

// placeholderEnv is the variable that carries a credential's placeholder:
// KOJO_CRED_GITHUB for "github".
func placeholderEnv(name string) string {
	var b strings.Builder
	b.WriteString("KOJO_CRED_")
	for _, r := range strings.ToUpper(name) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// absolute resolves p against the workspace when it is relative.
func absolute(workspace, p string) string {
	if !path.IsAbs(p) {
		p = path.Join(workspace, p)
	}
	return path.Clean(p)
}

// minus returns the sorted elements of a that are not in b.
func minus(a, b []string) []string {
	var out []string
	for _, x := range a {
		if !slices.Contains(b, x) {
			out = append(out, x)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// intersect returns the sorted elements of a that are also in b.
func intersect(a, b []string) []string {
	var out []string
	for _, x := range a {
		if slices.Contains(b, x) {
			out = append(out, x)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}
