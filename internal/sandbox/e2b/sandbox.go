package e2b

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/xavidop/kojo/internal/proxy"
	"github.com/xavidop/kojo/internal/sandbox"
)

const (
	// caDir is where the driver writes inside the sandbox. Nothing in it is
	// secret: a CA certificate and a bundle of certificates.
	caDir = "/etc/kojo"
	// CABundlePath is the bundle every Exec's TLS variables point at: the
	// template's system roots plus the proxy CA.
	CABundlePath = caDir + "/ca-bundle.crt"
	// execMarker tags the processes of one Exec, so a timeout can find and
	// kill all of them inside the sandbox.
	execMarker = "KOJO_EXEC_ID"
	// killGrace bounds the cleanup after a timeout.
	killGrace = 15 * time.Second
	// stdinPrefix starts the path of the file a command's input is put in.
	stdinPrefix = "/tmp/kojo-stdin-"
	// shell is the shell the driver's own scripts run under. envd runs every
	// process through it as well.
	shell = "/bin/sh"
)

// caVars are the variables common tools read to find trusted roots.
var caVars = []string{"SSL_CERT_FILE", "GIT_SSL_CAINFO", "CURL_CA_BUNDLE", "REQUESTS_CA_BUNDLE", "NODE_EXTRA_CA_CERTS"}

// e2bSandbox is one sandbox. Everything it knows comes from what the service
// stores about the sandbox, so a handle from Get in another process is as
// good as the one Create returned.
type e2bSandbox struct {
	d      *Driver
	id     string
	target envdTarget
	// proxyToken is the sandbox's password at kojo-proxy.
	proxyToken string
	session    string
	workspace  string
}

var _ sandbox.Sandbox = (*e2bSandbox)(nil)

// ID returns the service's sandbox ID.
func (s *e2bSandbox) ID() string { return s.id }

// abs resolves a path inside the sandbox: relative paths start at the
// workspace.
func (s *e2bSandbox) abs(p string) string {
	if p == "" {
		return s.workspace
	}
	if !path.IsAbs(p) {
		p = path.Join(s.workspace, p)
	}
	return path.Clean(p)
}

// waitReady polls envd until it answers.
func (s *e2bSandbox) waitReady(ctx context.Context) error {
	for {
		attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := s.d.envd.health(attempt, s.target)
		cancel()
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("e2b: sandbox %s did not become ready: %w", s.id, err)
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// resolvConf is the sandbox's resolver configuration.
const resolvConf = "/etc/resolv.conf"

// prepareScript creates the workspace $1 for the owner $2. With a third
// argument it also empties that file, the resolver configuration: a sandbox
// that may only reach the proxy has no name server it can ask, and a lookup
// that waits for one takes half a minute to fail. E2B's documentation
// recommends exactly this for a sandbox without DNS.
const prepareScript = `mkdir -p -- "$1" && chown "$2" "$1" || exit 1
if [ -n "$3" ]; then { : > "$3"; } 2>/dev/null || true; fi`

// prepare creates the workspace directory and gives it to the template's
// default user, who runs every command. lockedDown says that the sandbox
// can only reach the proxy.
func (s *e2bSandbox) prepare(ctx context.Context, lockedDown bool) error {
	var out bytes.Buffer
	res, err := s.run(ctx, runSpec{argv: []string{shell, "-c", `echo "$(id -u):$(id -g)"`}, dir: "/", stdout: &out})
	if err != nil {
		return fmt.Errorf("e2b: sandbox %s: the template needs sh and id: %w", s.id, err)
	}
	owner := strings.TrimSpace(out.String())
	if res.code != 0 || !ownerPattern.MatchString(owner) {
		return fmt.Errorf("e2b: sandbox %s: the template needs sh and id (exit %d)", s.id, res.code)
	}
	argv := []string{shell, "-c", prepareScript, "kojo-prepare", s.workspace, owner}
	if lockedDown {
		argv = append(argv, resolvConf)
	}
	stderr := newCapBuffer(4096)
	res, err = s.run(ctx, runSpec{argv: argv, dir: "/", user: rootUser, stderr: stderr})
	if err != nil {
		return fmt.Errorf("e2b: create the workspace of sandbox %s: %w", s.id, err)
	}
	if res.code != 0 {
		return fmt.Errorf("e2b: create the workspace of sandbox %s: exit %d: %s", s.id, res.code, firstLine(stderr.String()))
	}
	return nil
}

var ownerPattern = regexp.MustCompile(`^[0-9]+:[0-9]+$`)

// ApplyPolicy resolves the policy's credentials, hands the allowlist and the
// credentials to the proxy, and makes sure the sandbox trusts the proxy's CA
// and may reach the proxy's current address. The sandbox receives
// placeholders only.
func (s *e2bSandbox) ApplyPolicy(ctx context.Context, p sandbox.Policy) error {
	info, err := s.d.lookup(ctx, s.id)
	if err != nil {
		return err
	}
	return s.apply(ctx, info, p)
}

func (s *e2bSandbox) apply(ctx context.Context, info sandboxInfo, p sandbox.Policy) error {
	if s.proxyToken == "" {
		return fmt.Errorf("e2b: sandbox %s has no proxy token in its metadata", s.id)
	}
	creds, credEnv, err := s.resolve(ctx, p.Credentials)
	if err != nil {
		return err
	}
	pt, err := s.d.proxyTarget(ctx)
	if err != nil {
		return err
	}
	if err := s.syncEgress(ctx, info, pt); err != nil {
		return err
	}
	if err := s.installCA(ctx, pt.ca); err != nil {
		return err
	}
	err = s.d.opts.Proxy.Set(ctx, proxy.Policy{
		SandboxID:   s.id,
		Token:       s.proxyToken,
		EgressAllow: p.EgressAllow,
		Credentials: creds,
		Refresh:     s.refresh(p.Credentials),
	})
	if err != nil {
		return fmt.Errorf("e2b: set proxy policy: %w", err)
	}
	s.d.mu.Lock()
	st := s.d.stateOf(s.id)
	st.credEnv, st.proxyAddr = credEnv, pt.addr
	s.d.mu.Unlock()
	return nil
}

// resolve turns credential references into header values for the proxy and
// the KOJO_CRED_<NAME> placeholders for the sandbox.
func (s *e2bSandbox) resolve(ctx context.Context, refs []sandbox.CredentialRef) ([]sandbox.HostCredential, map[string]string, error) {
	var creds []sandbox.HostCredential
	credEnv := map[string]string{}
	for _, ref := range refs {
		if s.d.opts.Credentials == nil {
			return nil, nil, fmt.Errorf("e2b: the policy names credential %q and the driver has no credential source", ref.Name)
		}
		resolved, err := s.d.opts.Credentials.Resolve(ctx, s.session, ref)
		if err != nil {
			return nil, nil, fmt.Errorf("e2b: resolve credential %q: %w", ref.Name, err)
		}
		for _, hc := range resolved {
			creds = append(creds, hc)
			if hc.Placeholder != "" {
				credEnv[credentialVar(hc.Name)] = hc.Placeholder
			}
		}
	}
	return creds, credEnv, nil
}

// refresh is the proxy.Policy.Refresh of a policy naming refs: it resolves
// them again while the service still has the sandbox, and returns
// sandbox.ErrNotFound once it is gone.
func (s *e2bSandbox) refresh(refs []sandbox.CredentialRef) func(context.Context) ([]sandbox.HostCredential, error) {
	return func(ctx context.Context) ([]sandbox.HostCredential, error) {
		if _, err := s.d.lookup(ctx, s.id); err != nil {
			return nil, err
		}
		creds, _, err := s.resolve(ctx, refs)
		return creds, err
	}
}

// syncEgress replaces the sandbox's egress rules when they do not name the
// proxy's current addresses: the proxy has moved since the sandbox was
// created.
func (s *e2bSandbox) syncEgress(ctx context.Context, info sandboxInfo, pt proxyTarget) error {
	if ok, _ := lockedDown(info, pt.allow); ok {
		return nil
	}
	if v := s.d.verdict(); v != nil && !v.enforced && s.d.opts.AllowOpenEgress {
		// The service does not restrict sandboxes: there is nothing to keep
		// in step.
		return nil
	}
	err := s.d.api.setNetwork(ctx, s.id, pt.allow)
	if err == nil {
		s.d.log.Info("e2b: the sandbox's egress rules now name the proxy", "sandbox", s.id, "proxy", strings.Join(pt.allow, ","))
		return nil
	}
	if s.d.opts.AllowOpenEgress {
		s.d.setVerdict(false, "egress is not enforced: the service did not take new egress rules: "+err.Error())
		s.d.log.Warn("e2b: the sandbox's egress is not restricted to kojo-proxy", "sandbox", s.id, "error", err.Error())
		return nil
	}
	return fmt.Errorf("e2b: sandbox %s is not restricted to kojo-proxy at %s and its egress rules could not be replaced: %w", s.id, strings.Join(pt.allow, ", "), err)
}

// credentialVar is the variable that holds a credential's placeholder:
// KOJO_CRED_GITHUB for "github".
func credentialVar(name string) string {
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

// installCAScript writes the proxy CA and a bundle of the template's roots
// plus that CA into the directory $1. The CA arrives on stdin. Tools are
// pointed at the bundle with environment variables, so the template's own
// trust store is left alone.
const installCAScript = `set -e
umask 022
dir="$1"
mkdir -p -- "$dir"
cat > "$dir/proxy-ca.crt.tmp"
{
  for f in /etc/ssl/certs/ca-certificates.crt /etc/pki/tls/certs/ca-bundle.crt /etc/ssl/ca-bundle.pem /etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem /etc/ssl/cert.pem; do
    if [ -s "$f" ]; then cat "$f"; echo; break; fi
  done
  cat "$dir/proxy-ca.crt.tmp"
} > "$dir/ca-bundle.crt.tmp"
mv "$dir/proxy-ca.crt.tmp" "$dir/proxy-ca.crt"
mv "$dir/ca-bundle.crt.tmp" "$dir/ca-bundle.crt"
`

// installCA puts the proxy CA into the sandbox, once per CA.
func (s *e2bSandbox) installCA(ctx context.Context, caPEM []byte) error {
	if len(caPEM) == 0 {
		return errors.New("e2b: the proxy advertises no CA certificate")
	}
	sum := sha256.Sum256(caPEM)
	want := hex.EncodeToString(sum[:])
	s.d.mu.Lock()
	have := s.d.stateOf(s.id).caSum
	s.d.mu.Unlock()
	if have == want {
		return nil
	}
	// As root: the template's user may not be able to write under /etc.
	stderr := newCapBuffer(4096)
	res, err := s.run(ctx, runSpec{
		argv:  []string{shell, "-c", installCAScript, "kojo-install-ca", caDir},
		dir:   "/",
		user:  rootUser,
		stdin: bytes.NewReader(caPEM), stderr: stderr,
		timeout: time.Minute,
	})
	if err == nil && res.code != 0 {
		err = fmt.Errorf("exit %d: %s", res.code, firstLine(stderr.String()))
	}
	if err != nil {
		return fmt.Errorf("e2b: install the proxy CA in sandbox %s: %w", s.id, err)
	}
	s.d.mu.Lock()
	s.d.stateOf(s.id).caSum = want
	s.d.mu.Unlock()
	return nil
}

// execEnv is the environment an Exec adds to the sandbox's own (the spec's,
// which the service holds): the proxy with this sandbox's ID and token, the
// CA bundle, the credential placeholders, then the request's variables. The
// token only selects this sandbox's policy on the proxy; it opens nothing
// else.
func (s *e2bSandbox) execEnv(ctx context.Context, extra map[string]string) (map[string]string, error) {
	s.d.mu.Lock()
	st := s.d.stateOf(s.id)
	addr, credEnv := st.proxyAddr, maps.Clone(st.credEnv)
	s.d.mu.Unlock()
	if addr == "" {
		// A handle from Get, before its first ApplyPolicy.
		pt, err := s.d.proxyTarget(ctx)
		if err != nil {
			return nil, err
		}
		addr = pt.addr
		s.d.mu.Lock()
		s.d.stateOf(s.id).proxyAddr = addr
		s.d.mu.Unlock()
	}
	env := map[string]string{"KOJO_SANDBOX_ID": s.id}
	if s.proxyToken != "" {
		u := url.URL{Scheme: "http", User: url.UserPassword(s.id, s.proxyToken), Host: addr}
		for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
			env[k] = u.String()
		}
		// Only what stays inside the sandbox bypasses the proxy.
		const local = "localhost,127.0.0.1,::1"
		env["NO_PROXY"], env["no_proxy"] = local, local
		// git otherwise sends its first request without the credentials to
		// learn the proxy's method (http.proxyAuthMethod anyauth), which the
		// proxy refuses and records as an unauthenticated refusal.
		env["GIT_HTTP_PROXY_AUTHMETHOD"] = "basic"
	}
	for _, k := range caVars {
		env[k] = CABundlePath
	}
	maps.Copy(env, credEnv)
	for k, v := range extra {
		if !envNamePattern.MatchString(k) {
			return nil, fmt.Errorf("e2b: invalid environment variable name %q", k)
		}
		env[k] = v
	}
	return env, nil
}

// Exec runs a command as the template's default user.
func (s *e2bSandbox) Exec(ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
	if err := ctx.Err(); err != nil {
		return sandbox.ExecResult{}, err
	}
	if len(req.Command) == 0 && req.Script == "" {
		return sandbox.ExecResult{}, errors.New("e2b: exec needs a command or a script")
	}
	env, err := s.execEnv(ctx, req.Env)
	if err != nil {
		return sandbox.ExecResult{}, err
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = sandbox.DefaultExecTimeout
	}
	stdout, stderr := newCapBuffer(req.MaxOutput), newCapBuffer(req.MaxOutput)
	start := time.Now()
	res, err := s.run(ctx, runSpec{
		argv:    req.Argv(),
		dir:     s.abs(req.Dir),
		env:     env,
		stdin:   req.Stdin,
		stdout:  io.MultiWriter(stdout, lenient(req.Stdout)),
		stderr:  io.MultiWriter(stderr, lenient(req.Stderr)),
		timeout: timeout,
	})
	out := sandbox.ExecResult{Stdout: stdout.String(), Stderr: stderr.String(), Duration: time.Since(start)}
	if err != nil {
		return out, err
	}
	out.ExitCode, out.TimedOut = res.code, res.timedOut
	return out, nil
}

// runSpec is one process to run in the sandbox.
type runSpec struct {
	argv []string
	// dir is the working directory, absolute.
	dir string
	env map[string]string
	// stdin, when not nil, is the command's standard input. It is read to
	// its end before the command starts.
	stdin          io.Reader
	stdout, stderr io.Writer
	// timeout zero means no limit besides ctx.
	timeout time.Duration
	// user is the Linux user; empty means the template's default user.
	user string
}

type runResult struct {
	code     int
	timedOut bool
}

// Scripts that hand a command its standard input and replace themselves
// with it. envd offers writing to a process over the API; a file works with
// every envd version, ends by itself, and is one upload instead of a call
// per chunk.
const (
	// stdinScript: $0 is the file with the input. It is removed as soon as
	// it is open.
	stdinScript = `exec 0<"$0" || exit 126; rm -f -- "$0"; exec "$@"`
	// noStdinScript gives the command an empty input.
	noStdinScript = `exec "$@" </dev/null`
)

// wrapArgv builds the process that runs argv with its input.
func wrapArgv(stdinPath string, argv []string) processConfig {
	if stdinPath == "" {
		return processConfig{Cmd: shell, Args: append([]string{"-c", noStdinScript, "kojo-exec"}, argv...)}
	}
	return processConfig{Cmd: shell, Args: append([]string{"-c", stdinScript, stdinPath}, argv...)}
}

// run starts a process and waits for it. A timeout or a cancelled ctx kills
// it and everything it started.
func (s *e2bSandbox) run(ctx context.Context, spec runSpec) (runResult, error) {
	marker, err := randomHex(12)
	if err != nil {
		return runResult{}, err
	}
	runCtx, cancel := ctx, context.CancelFunc(func() {})
	if spec.timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, spec.timeout)
	}
	defer cancel()
	timedOut := func() bool { return ctx.Err() == nil && errors.Is(runCtx.Err(), context.DeadlineExceeded) }

	stdinPath := ""
	if spec.stdin != nil {
		stdinPath = stdinPrefix + marker
		if err := s.d.envd.upload(runCtx, s.target, stdinPath, spec.user, spec.stdin); err != nil {
			s.removeFile(stdinPath)
			switch {
			case ctx.Err() != nil:
				return runResult{}, ctx.Err()
			case timedOut():
				return runResult{code: 124, timedOut: true}, nil
			}
			return runResult{}, s.missing(ctx, err)
		}
	}

	proc := wrapArgv(stdinPath, spec.argv)
	proc.Cwd = spec.dir
	proc.Envs = maps.Clone(spec.env)
	if proc.Envs == nil {
		proc.Envs = map[string]string{}
	}
	proc.Envs[execMarker] = marker
	stdout, stderr := lenient(spec.stdout), lenient(spec.stderr)

	// The stream gets its own context: ending it does not stop the process
	// in the sandbox, so on a timeout the process is killed first and the
	// stream is left to end by itself.
	streamCtx, closeStream := context.WithCancel(context.WithoutCancel(ctx))
	defer closeStream()
	var (
		pid       atomic.Uint32
		end       *processEnd
		streamErr error
	)
	done := make(chan struct{})
	go func() {
		defer close(done)
		end, streamErr = s.d.envd.start(streamCtx, s.target, spec.user, startRequest{Process: proc}, func(ev processEvent) {
			switch e := ev.Event; {
			case e.Start != nil:
				pid.Store(e.Start.PID)
			case e.Data != nil:
				if len(e.Data.Stdout) > 0 {
					_, _ = stdout.Write(e.Data.Stdout)
				}
				if len(e.Data.Stderr) > 0 {
					_, _ = stderr.Write(e.Data.Stderr)
				}
			}
		})
	}()

	stopped := false
	select {
	case <-done:
	case <-runCtx.Done():
		select {
		case <-done:
			// The command ended at the same moment: its result stands.
		default:
			stopped = true
		}
	}
	if stopped {
		s.kill(marker, pid.Load())
		select {
		case <-done:
		case <-time.After(killGrace):
			// Still running: it may have started after the first look.
			s.kill(marker, pid.Load())
			closeStream()
			<-done
		}
		if ctx.Err() != nil {
			return runResult{}, ctx.Err()
		}
		return runResult{code: 124, timedOut: true}, nil
	}
	if streamErr != nil {
		// Whatever the command was doing, nobody is listening any more.
		if pid.Load() != 0 {
			s.kill(marker, pid.Load())
		} else if stdinPath != "" {
			s.removeFile(stdinPath)
		}
		if rpcCode(streamErr) == codeInvalidArgument {
			// envd refused the request itself: a working directory that
			// does not exist, mostly.
			return runResult{}, fmt.Errorf("e2b: exec in sandbox %s: %w", s.id, streamErr)
		}
		return runResult{}, s.missing(ctx, streamErr)
	}
	return runResult{code: exitCodeOf(end)}, nil
}

// missing turns err into sandbox.ErrNotFound when the sandbox no longer
// exists. An envd call to a sandbox that is gone fails at the service's
// sandbox proxy in ways that differ between services; the control API says
// it plainly.
func (s *e2bSandbox) missing(ctx context.Context, err error) error {
	check, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if _, lerr := s.d.lookup(check, s.id); errors.Is(lerr, sandbox.ErrNotFound) {
		return fmt.Errorf("%w: sandbox %s: %w", sandbox.ErrNotFound, s.id, err)
	}
	return err
}

// killScript kills every process whose environment carries the marker value
// in $1, and looks again until none is left: a process that was starting a
// child when it died leaves it behind. It runs as root, who can read every
// process's environment in the sandbox.
const killScript = `for round in 1 2 3 4 5; do
  found=0
  for p in /proc/[0-9]*; do
    pid="${p#/proc/}"
    if [ "$pid" = "$$" ]; then continue; fi
    if { tr '\0' '\n' < "$p/environ" | grep -qx "` + execMarker + `=$1"; } 2>/dev/null; then
      kill -KILL "$pid" 2>/dev/null && found=1
    fi
  done
  if [ "$found" = 0 ]; then break; fi
done
exit 0
`

// kill ends the processes of one run inside the sandbox. envd keeps a
// process running when its client goes away, and its signal call reaches one
// process, not the ones it started: the script finds them all by the marker,
// and the signal is the backstop for a template without the tools the script
// needs. It runs on its own context: the one that started the command has
// just ended.
func (s *e2bSandbox) kill(marker string, pid uint32) {
	ctx, cancel := context.WithTimeout(context.Background(), killGrace)
	defer cancel()
	proc := processConfig{Cmd: shell, Args: []string{"-c", killScript, "kojo-kill", marker}, Cwd: "/"}
	if _, err := s.d.envd.start(ctx, s.target, rootUser, startRequest{Process: proc}, func(processEvent) {}); err != nil {
		s.d.log.Warn("e2b: could not run the cleanup of a stopped command", "sandbox", s.id, "error", err.Error())
	}
	if pid == 0 {
		return
	}
	if err := s.d.envd.signalKill(ctx, s.target, pid); err != nil {
		s.d.log.Warn("e2b: could not signal a stopped command", "sandbox", s.id, "error", err.Error())
	}
}

// removeFile deletes a file the driver left in the sandbox, as root. It is
// best effort.
func (s *e2bSandbox) removeFile(p string) {
	ctx, cancel := context.WithTimeout(context.Background(), killGrace)
	defer cancel()
	proc := processConfig{Cmd: shell, Args: []string{"-c", `rm -f -- "$1"`, "kojo-rm", p}, Cwd: "/"}
	_, _ = s.d.envd.start(ctx, s.target, rootUser, startRequest{Process: proc}, func(processEvent) {})
}

func randomHex(n int) (string, error) {
	raw := make([]byte, n)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("e2b: random: %w", err)
	}
	return hex.EncodeToString(raw), nil
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return line
}

// CopyIn extracts a tar stream into the directory dst, creating it. Files
// belong to the template's user whatever the archive says, so that git does
// not refuse a repository as owned by someone else.
func (s *e2bSandbox) CopyIn(ctx context.Context, dst string, r io.Reader) error {
	dst = s.abs(dst)
	const script = `mkdir -p -- "$1" && exec tar -xof - -C "$1"`
	stderr := newCapBuffer(4096)
	res, err := s.run(ctx, runSpec{argv: []string{shell, "-c", script, "kojo-copy-in", dst}, dir: "/", stdin: r, stderr: stderr})
	if err != nil {
		return fmt.Errorf("e2b: copy into sandbox %s at %s: %w", s.id, dst, err)
	}
	if res.code != 0 {
		return fmt.Errorf("e2b: copy into sandbox %s at %s: tar exited %d: %s", s.id, dst, res.code, firstLine(stderr.String()))
	}
	return nil
}

// copyOutMissing is the exit code of the CopyOut script for a missing src.
const copyOutMissing = 44

// copyOutScript writes $2 in the directory $1 as a tar stream.
const copyOutScript = `cd -- "$1" 2>/dev/null || exit 44
if [ ! -e "$2" ] && [ ! -L "$2" ]; then exit 44; fi
exec tar -cf - -- "$2"`

// CopyOut returns a tar stream of the file or directory src, with entry
// names relative to src's parent. A missing src is an error that wraps
// fs.ErrNotExist. Closing the stream early stops the transfer.
func (s *e2bSandbox) CopyOut(ctx context.Context, src string) (io.ReadCloser, error) {
	src = s.abs(src)
	parent, base := path.Dir(src), path.Base(src)
	if src == "/" {
		base = "."
	}
	what := fmt.Sprintf("sandbox %s at %s", s.id, src)
	runCtx, cancel := context.WithCancel(ctx)
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		stderr := newCapBuffer(4096)
		res, err := s.run(runCtx, runSpec{argv: []string{shell, "-c", copyOutScript, "kojo-copy-out", parent, base}, dir: "/", stdout: pw, stderr: stderr})
		switch {
		case err != nil:
			_ = pw.CloseWithError(fmt.Errorf("e2b: copy out of %s: %w", what, err))
		case res.code == copyOutMissing:
			_ = pw.CloseWithError(&os.PathError{Op: "copy out", Path: what, Err: fs.ErrNotExist})
		case res.code != 0:
			_ = pw.CloseWithError(fmt.Errorf("e2b: copy out of %s: tar exited %d: %s", what, res.code, firstLine(stderr.String())))
		default:
			_ = pw.Close()
		}
	}()
	stream := &copyStream{Reader: bufio.NewReaderSize(pr, 64<<10), pipe: pr, cancel: cancel, done: done}
	// Wait for the first bytes, so a missing path is an error here and not
	// somewhere in the middle of the caller's read.
	if _, err := stream.Peek(1); err != nil {
		_ = stream.Close()
		if errors.Is(err, io.EOF) {
			err = fmt.Errorf("e2b: copy out of %s: empty archive", what)
		}
		return nil, err
	}
	return stream, nil
}

// copyStream is the tar stream of a CopyOut. Its end reports how the tar
// inside the sandbox ended.
type copyStream struct {
	*bufio.Reader
	pipe   *io.PipeReader
	cancel context.CancelFunc
	done   chan struct{}
}

// Close stops the transfer and waits for the tar command to be gone.
func (c *copyStream) Close() error {
	_ = c.pipe.Close()
	c.cancel()
	<-c.done
	return nil
}
