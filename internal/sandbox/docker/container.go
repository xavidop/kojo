package docker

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
	"os/exec"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/xavidop/kojo/internal/proxy"
	"github.com/xavidop/kojo/internal/sandbox"
)

const (
	// caDir is where the driver writes inside the container. Nothing in it
	// is secret: a CA certificate and a bundle of certificates.
	caDir = "/etc/kojo"
	// CABundlePath is the bundle every Exec's TLS variables point at: the
	// image's system roots plus the proxy CA.
	CABundlePath = caDir + "/ca-bundle.crt"
	// execIDVar marks the processes of one Exec, so a timeout can find and
	// kill all of them inside the container.
	execIDVar = "KOJO_EXEC_ID"
	// killGrace bounds the cleanup after a timeout.
	killGrace = 15 * time.Second
)

// caVars are the variables common tools read to find trusted roots.
var caVars = []string{"SSL_CERT_FILE", "GIT_SSL_CAINFO", "CURL_CA_BUNDLE", "REQUESTS_CA_BUNDLE", "NODE_EXTRA_CA_CERTS"}

var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// container is one sandbox. Everything it knows comes from the container's
// labels, so a handle from Get in another process is as good as the one
// Create returned.
type container struct {
	d         *Driver
	id        string
	token     string
	session   string
	workspace string
}

var _ sandbox.Sandbox = (*container)(nil)

// ID returns the sandbox ID, which is also the container's name.
func (c *container) ID() string { return c.id }

// abs resolves a path inside the sandbox: relative paths start at the
// workspace.
func (c *container) abs(p string) string {
	if p == "" {
		return c.workspace
	}
	if !path.IsAbs(p) {
		p = path.Join(c.workspace, p)
	}
	return path.Clean(p)
}

// installCAScript writes the proxy CA and a bundle of the image's roots plus
// that CA. The CA arrives on stdin. Tools are pointed at the bundle with
// environment variables, so the image's own trust store is left alone.
const installCAScript = `set -e
umask 022
mkdir -p ` + caDir + `
cat > ` + caDir + `/proxy-ca.crt.tmp
{
  for f in /etc/ssl/certs/ca-certificates.crt /etc/pki/tls/certs/ca-bundle.crt /etc/ssl/ca-bundle.pem /etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem /etc/ssl/cert.pem; do
    if [ -s "$f" ]; then cat "$f"; echo; break; fi
  done
  cat ` + caDir + `/proxy-ca.crt.tmp
} > ` + CABundlePath + `.tmp
mv ` + caDir + `/proxy-ca.crt.tmp ` + caDir + `/proxy-ca.crt
mv ` + CABundlePath + `.tmp ` + CABundlePath + `
`

// ApplyPolicy resolves the policy's credentials on the host, hands the
// allowlist and the credentials to the proxy, and installs the proxy CA in
// the container. The container receives placeholders only.
func (c *container) ApplyPolicy(ctx context.Context, p sandbox.Policy) error {
	if _, err := c.d.inspect(ctx, c.id); err != nil {
		return err
	}
	if c.token == "" {
		return fmt.Errorf("docker: sandbox %s has no proxy token label", c.id)
	}
	creds, credEnv, err := c.resolve(ctx, p.Credentials)
	if err != nil {
		return err
	}
	ep, err := c.d.opts.Proxy.Endpoint(ctx)
	if err != nil {
		return fmt.Errorf("docker: proxy endpoint: %w", err)
	}
	if _, err := c.d.topology(ctx, ep.URL, false); err != nil {
		return err
	}
	if err := c.installCA(ctx, ep.CACertPEM); err != nil {
		return err
	}
	err = c.d.opts.Proxy.Set(ctx, proxy.Policy{
		SandboxID:   c.id,
		Token:       c.token,
		EgressAllow: p.EgressAllow,
		Credentials: creds,
		Refresh:     c.refresh(p.Credentials),
	})
	if err != nil {
		return fmt.Errorf("docker: set proxy policy: %w", err)
	}
	c.d.mu.Lock()
	c.d.stateOf(c.id).credEnv = credEnv
	c.d.mu.Unlock()
	return nil
}

// resolve turns credential references into header values for the proxy and
// the KOJO_CRED_<NAME> placeholders for the container.
func (c *container) resolve(ctx context.Context, refs []sandbox.CredentialRef) ([]sandbox.HostCredential, map[string]string, error) {
	var creds []sandbox.HostCredential
	credEnv := map[string]string{}
	for _, ref := range refs {
		if c.d.opts.Credentials == nil {
			return nil, nil, fmt.Errorf("docker: the policy names credential %q and the driver has no credential source", ref.Name)
		}
		resolved, err := c.d.opts.Credentials.Resolve(ctx, c.session, ref)
		if err != nil {
			return nil, nil, fmt.Errorf("docker: resolve credential %q: %w", ref.Name, err)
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
// them again while the container exists, and returns sandbox.ErrNotFound
// once it is gone.
func (c *container) refresh(refs []sandbox.CredentialRef) func(context.Context) ([]sandbox.HostCredential, error) {
	return func(ctx context.Context) ([]sandbox.HostCredential, error) {
		if _, err := c.d.inspect(ctx, c.id); err != nil {
			return nil, err
		}
		creds, _, err := c.resolve(ctx, refs)
		return creds, err
	}
}

// stateOf returns the cached state of a sandbox. The caller holds d.mu.
func (d *Driver) stateOf(id string) *state {
	s, ok := d.states[id]
	if !ok {
		s = &state{}
		d.states[id] = s
	}
	return s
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

// installCA puts the proxy CA into the container, once per CA.
func (c *container) installCA(ctx context.Context, caPEM []byte) error {
	if len(caPEM) == 0 {
		return errors.New("docker: the proxy advertises no CA certificate")
	}
	sum := sha256.Sum256(caPEM)
	want := hex.EncodeToString(sum[:])
	c.d.mu.Lock()
	have := c.d.stateOf(c.id).caSum
	c.d.mu.Unlock()
	if have == want {
		return nil
	}
	// As root: the image's user may not be able to write under /etc.
	_, err := c.d.cli.runIn(ctx, bytes.NewReader(caPEM), "exec", "--interactive", "--user", "0", c.id, "sh", "-c", installCAScript)
	if err != nil {
		return fmt.Errorf("docker: install the proxy CA in sandbox %s: %w", c.id, err)
	}
	c.d.mu.Lock()
	c.d.stateOf(c.id).caSum = want
	c.d.mu.Unlock()
	return nil
}

// proxyEnv is the environment every Exec carries: the proxy with this
// sandbox's ID and token, the CA bundle, and the credential placeholders.
// The token only selects this sandbox's policy on the proxy; it opens
// nothing else.
func (c *container) proxyEnv(t *topology) map[string]string {
	env := map[string]string{"KOJO_SANDBOX_ID": c.id}
	if c.token != "" {
		u := url.URL{Scheme: "http", User: url.UserPassword(c.id, c.token), Host: t.proxyHost}
		for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
			env[k] = u.String()
		}
		// Nothing bypasses the proxy.
		env["NO_PROXY"], env["no_proxy"] = "", ""
		// git otherwise sends its first request without the credentials to
		// learn the proxy's method (http.proxyAuthMethod anyauth), which the
		// proxy refuses and records as an unauthenticated refusal.
		env["GIT_HTTP_PROXY_AUTHMETHOD"] = "basic"
	}
	for _, k := range caVars {
		env[k] = CABundlePath
	}
	c.d.mu.Lock()
	if s, ok := c.d.states[c.id]; ok {
		maps.Copy(env, s.credEnv)
	}
	c.d.mu.Unlock()
	return env
}

// Exec runs a command with docker exec, as the image's user.
func (c *container) Exec(ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
	if err := ctx.Err(); err != nil {
		return sandbox.ExecResult{}, err
	}
	topo, err := c.d.cachedTopology(ctx)
	if err != nil {
		return sandbox.ExecResult{}, err
	}
	execID, err := randomHex(12)
	if err != nil {
		return sandbox.ExecResult{}, err
	}
	env := c.proxyEnv(topo)
	for k, v := range req.Env {
		if !envNamePattern.MatchString(k) {
			return sandbox.ExecResult{}, fmt.Errorf("docker: invalid environment variable name %q", k)
		}
		env[k] = v
	}
	env[execIDVar] = execID

	args := []string{"exec", "--workdir", c.abs(req.Dir)}
	if req.Stdin != nil {
		args = append(args, "--interactive")
	}
	for _, k := range sortedKeys(env) {
		args = append(args, "--env", k+"="+env[k])
	}
	args = append(args, c.id)
	args = append(args, req.Argv()...)

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = sandbox.DefaultExecTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, c.d.cli.bin, args...)
	cmd.Stdin = req.Stdin
	stdout, stderr := newCapBuffer(req.MaxOutput), newCapBuffer(req.MaxOutput)
	cmd.Stdout = io.MultiWriter(stdout, lenient(req.Stdout))
	cmd.Stderr = io.MultiWriter(stderr, lenient(req.Stderr))
	// Killing the docker client leaves the command running in the container.
	// On a timeout or a cancel, kill it there first; the client then exits
	// by itself.
	cmd.Cancel = func() error {
		c.kill(context.WithoutCancel(ctx), execID)
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		return nil
	}
	cmd.WaitDelay = 5 * time.Second

	start := time.Now()
	runErr := cmd.Run()
	res := sandbox.ExecResult{Stdout: stdout.String(), Stderr: stderr.String(), Duration: time.Since(start)}
	switch {
	case ctx.Err() != nil:
		return res, ctx.Err()
	case errors.Is(runCtx.Err(), context.DeadlineExceeded):
		res.ExitCode, res.TimedOut = 124, true
		return res, nil
	case runErr == nil:
		return res, nil
	}
	var exit *exec.ExitError
	if !errors.As(runErr, &exit) {
		if errors.Is(runErr, exec.ErrWaitDelay) {
			return res, nil
		}
		return res, fmt.Errorf("docker: exec in sandbox %s: %w", c.id, runErr)
	}
	res.ExitCode = exit.ExitCode()
	if err := c.execFailure(ctx, &res); err != nil {
		return res, err
	}
	return res, nil
}

// ociFailure starts the message docker exec prints, on standard output,
// when the runtime could not start the command at all.
const ociFailure = "OCI runtime exec failed"

// execFailure tells a command that exited non-zero from a command that
// never ran. Docker reports both through the exit code of docker exec, so
// the driver reads its message, and checks the container when it says the
// daemon refused. A binary that does not exist stays a result (exit 127, as
// a shell reports it), with the runtime's message moved to Stderr.
func (c *container) execFailure(ctx context.Context, res *sandbox.ExecResult) error {
	if (res.ExitCode == 126 || res.ExitCode == 127) && strings.HasPrefix(res.Stdout, ociFailure) {
		msg := firstLine(res.Stdout)
		if strings.Contains(msg, "chdir") || strings.Contains(msg, "cwd") {
			return fmt.Errorf("docker: exec in sandbox %s: the working directory does not exist: %s", c.id, msg)
		}
		res.Stderr, res.Stdout = res.Stdout+res.Stderr, ""
		return nil
	}
	msg := res.Stderr
	daemon := strings.Contains(msg, "Error response from daemon") || strings.Contains(msg, "No such container") ||
		strings.Contains(msg, "is not running")
	if !daemon && res.ExitCode != 125 {
		return nil
	}
	info, err := c.d.inspect(ctx, c.id)
	if err != nil {
		return err
	}
	if !info.running {
		return fmt.Errorf("docker: sandbox %s is not running: %s", c.id, firstLine(msg))
	}
	if res.ExitCode == 125 {
		return fmt.Errorf("docker: exec in sandbox %s: %s", c.id, firstLine(msg))
	}
	return nil
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return line
}

// killScript kills the processes of one Exec. Its first argument is the
// Exec's marker; the rest are session IDs already known to belong to it. It
// prints the session IDs it knows at the end.
//
// A process belongs to the Exec when its environment carries the marker,
// which also finds children that started their own session, or when it is in
// one of the Exec's sessions (docker exec makes each command a session
// leader), which also finds children running as a user whose environment the
// caller may not read.
const killScript = `id="$1"; shift
sids=" $* "
for round in 1 2 3; do
  found=0
  for p in /proc/[0-9]*; do
    pid="${p#/proc/}"
    if [ "$pid" = "$$" ] || [ "$pid" = 1 ]; then continue; fi
    sid="$(sed 's/^.*) //' "$p/stat" 2>/dev/null | cut -d' ' -f4)"
    case "$sid" in ''|0|1) sid=none;; esac
    hit=0
    case "$sids" in *" $sid "*) hit=1;; esac
    if [ "$hit" = 0 ] && { tr '\0' '\n' < "$p/environ" | grep -qx "` + execIDVar + `=$id"; } 2>/dev/null; then
      hit=1
      if [ "$sid" != none ]; then sids="$sids$sid "; fi
    fi
    if [ "$hit" = 1 ]; then kill -9 "$pid" 2>/dev/null && found=1; fi
  done
  if [ "$found" = 0 ]; then break; fi
done
echo "$sids"
`

// kill ends the processes of one Exec inside the container. It looks twice:
// as the image's user, who can read the environment of the command it
// started, and as root, who can signal everyone but, without CAP_SYS_PTRACE,
// reads only root's environments.
func (c *container) kill(ctx context.Context, execID string) {
	ctx, cancel := context.WithTimeout(ctx, killGrace)
	defer cancel()
	out, err := c.d.cli.run(ctx, "exec", c.id, "sh", "-c", killScript, "kojo-kill", execID)
	if err != nil {
		c.d.log.Warn("docker: could not kill a timed-out command as the image's user", "sandbox", c.id, "error", err.Error())
	}
	args := []string{"exec", "--user", "0", c.id, "sh", "-c", killScript, "kojo-kill", execID}
	for sid := range strings.FieldsSeq(out) {
		if sessionPattern.MatchString(sid) {
			args = append(args, sid)
		}
	}
	if _, err := c.d.cli.run(ctx, args...); err != nil {
		c.d.log.Warn("docker: could not kill a timed-out command in the sandbox", "sandbox", c.id, "error", err.Error())
	}
}

var sessionPattern = regexp.MustCompile(`^[0-9]+$`)

func randomHex(n int) (string, error) {
	raw := make([]byte, n)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("docker: random: %w", err)
	}
	return hex.EncodeToString(raw), nil
}

// CopyIn extracts a tar stream into the directory dst, creating it. Files
// belong to the image's user whatever the archive says, so that git does not
// refuse a repository as owned by someone else.
func (c *container) CopyIn(ctx context.Context, dst string, r io.Reader) error {
	dst = c.abs(dst)
	const script = `mkdir -p -- "$1" && exec tar -xof - -C "$1"`
	_, err := c.d.cli.runIn(ctx, r, "exec", "--interactive", c.id, "sh", "-c", script, "kojo-copy-in", dst)
	if err == nil {
		return nil
	}
	if _, ierr := c.d.inspect(ctx, c.id); ierr != nil {
		return ierr
	}
	return fmt.Errorf("docker: copy into sandbox %s at %s: %w", c.id, dst, err)
}

// copyOutMissing is the exit code of the CopyOut script for a missing src.
const copyOutMissing = 44

// CopyOut returns a tar stream of the file or directory src, with entry
// names relative to src's parent. A missing src is an error that wraps
// fs.ErrNotExist. Closing the stream early stops the transfer.
func (c *container) CopyOut(ctx context.Context, src string) (io.ReadCloser, error) {
	src = c.abs(src)
	parent, base := path.Dir(src), path.Base(src)
	if src == "/" {
		base = "."
	}
	const script = `cd -- "$1" 2>/dev/null || exit 44
if [ ! -e "$2" ] && [ ! -L "$2" ]; then exit 44; fi
exec tar -cf - -- "$2"`
	runCtx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(runCtx, c.d.cli.bin, "exec", c.id, "sh", "-c", script, "kojo-copy-out", parent, base)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("docker: copy out of sandbox %s: %w", c.id, err)
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("docker: copy out of sandbox %s: %w", c.id, err)
	}
	stream := &copyStream{r: bufio.NewReaderSize(out, 64<<10), cmd: cmd, cancel: cancel, stderr: &stderr, what: fmt.Sprintf("sandbox %s at %s", c.id, src)}
	// Wait for the first bytes, so a missing path is an error here and not
	// somewhere in the middle of the caller's read.
	if _, err := stream.r.Peek(1); err != nil {
		werr := stream.wait()
		_ = stream.Close()
		if _, ierr := c.d.inspect(ctx, c.id); ierr != nil {
			return nil, ierr
		}
		if werr == nil {
			werr = errors.New("empty archive")
		}
		return nil, werr
	}
	return stream, nil
}

// copyStream is the tar stream of a CopyOut. The end of the stream reports
// how the tar inside the container ended.
type copyStream struct {
	r      *bufio.Reader
	cmd    *exec.Cmd
	cancel context.CancelFunc
	stderr *bytes.Buffer
	what   string

	once    sync.Once
	waitErr error
}

func (s *copyStream) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if errors.Is(err, io.EOF) {
		if werr := s.wait(); werr != nil {
			return n, werr
		}
	}
	return n, err
}

// wait reaps the docker client once and turns its exit status into an error.
func (s *copyStream) wait() error {
	s.once.Do(func() {
		err := s.cmd.Wait()
		if err == nil {
			return
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == copyOutMissing {
			s.waitErr = &os.PathError{Op: "copy out", Path: s.what, Err: fs.ErrNotExist}
			return
		}
		s.waitErr = fmt.Errorf("docker: copy out of %s: %w: %s", s.what, err, firstLine(s.stderr.String()))
	})
	return s.waitErr
}

// Close stops the transfer and releases the docker client.
func (s *copyStream) Close() error {
	s.cancel()
	_ = s.wait()
	return nil
}
