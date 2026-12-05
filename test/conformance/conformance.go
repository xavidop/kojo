// Package conformance is the one test suite every sandbox driver must pass
// (design §11.3). It is what makes "a sandbox sees placeholders only and
// has no way out except the allowlisted proxy" a tested property of each
// driver, not a promise of its documentation.
//
// A driver's test file builds a Harness and calls Run:
//
//	func TestConformance(t *testing.T) {
//		conformance.Run(t, conformance.Harness{
//			NewDriver:    func(t *testing.T) sandbox.Driver { ... },
//			Image:        "alpine/curl",
//			Capabilities: conformance.Capabilities{EgressEnforced: true},
//			Egress:       egress,
//			Reap:         func(ctx context.Context, d sandbox.Driver) error { ... },
//		})
//	}
//
// Run covers: create, exec, copy and destroy; exit codes; environment;
// stdin; streaming; a timeout that kills the command; the output cap;
// workspace persistence across a new driver instance; ErrNotFound; egress
// allow and deny through the proxy and directly; credential placeholder to
// injection; no secret visible inside the sandbox; TTL cleanup.
//
// A case the driver cannot run is skipped with a reason that names the
// missing capability (a nil Egress, a nil Reap, Capabilities.EgressEnforced
// false). It is never passed silently, so a test report shows what a driver
// was not tested for.
//
// The suite runs commands with relative paths from the default working
// directory (the workspace), and names the workspace only in Dir, CopyIn
// and CopyOut. Inside the sandbox it needs sh, cat, printf, sleep, wc, kill,
// grep, tr and env, and curl for the egress cases.
//
// Drivers whose sandboxes can reach a proxy on the machine running the
// tests (docker, sbx) get the proxy, the upstream server and the Egress
// description from NewLocalEgress. A driver with a remote proxy (k8s)
// deploys its own and fills Egress by hand.
package conformance

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/sandbox"
)

// Harness is what a driver's test gives the suite.
type Harness struct {
	// NewDriver returns a new driver instance on the same backend. The suite
	// calls it several times: a second instance stands for kojo after a
	// restart and must find the sandboxes the first one created.
	NewDriver func(t *testing.T) sandbox.Driver
	// Image is the image of every sandbox the suite creates. Drivers
	// without images (fake) leave it empty.
	Image string
	// Capabilities say what the driver under test can do. The suite checks
	// that Driver.Health agrees with them.
	Capabilities Capabilities
	// Egress describes the proxy and the upstream the driver is wired to.
	// Nil skips the egress and credential cases.
	Egress *Egress
	// Reap triggers the driver's TTL cleanup, as the core does periodically.
	// It may return before the cleanup is done: the suite polls. Nil skips
	// the TTL case.
	Reap func(ctx context.Context, d sandbox.Driver) error
	// Timeout bounds one case, sandbox start included. Default 5 minutes.
	Timeout time.Duration
}

// Capabilities are the optional things a driver may support.
type Capabilities struct {
	// NeedsDocker: the driver gives a sandbox its own Docker daemon when
	// SandboxSpec.NeedsDocker is set. Without it, the suite checks that such
	// a spec is refused with sandbox.ErrUnavailable; with it, Image must
	// hold a docker CLI.
	NeedsDocker bool
	// EgressEnforced: a sandbox has no route out except the proxy. Without
	// it the direct-egress case is skipped, since it would fail by design.
	EgressEnforced bool
}

// Egress describes a proxy setup to the suite. The upstream behind
// AllowedURL and DeniedURL is one server that records, per request path,
// the credential header it received.
type Egress struct {
	// AllowedURL is the base URL of the upstream on the host the suite puts
	// on the allowlist: https://allowed.example:8443. The suite allows it
	// with its port (AllowedEntry), and on another port than 443 and 80
	// checks that the host alone does not allow it.
	AllowedURL string
	// DeniedURL is the base URL of the same upstream under a host that is
	// never allowlisted. A proxy that let it through would reach the
	// upstream, so a pass means the proxy refused.
	DeniedURL string
	// DirectURLs are base URLs under which a sandbox with a route out would
	// reach the upstream without the proxy (the host's address as a sandbox
	// sees it, a node IP). The suite requests them with the proxy disabled
	// and expects every one to fail.
	DirectURLs []string
	// Credential is the reference the suite puts in a policy. The driver's
	// CredentialSource must resolve it to a HostCredential for
	// AllowedEntry with the header Header, a value that contains Secret,
	// and Placeholder.
	Credential sandbox.CredentialRef
	// ReadOnlyCredential, when set, is a reference the driver's
	// CredentialSource resolves to a forge's clone credential: ReadOnly and
	// GitFetch, for AllowedEntry, with Header, Secret and Placeholder
	// as above. The suite then checks that it reaches git's fetch and
	// nothing else on that host.
	ReadOnlyCredential sandbox.CredentialRef
	// Header is the header the credential is injected in: Authorization.
	Header string
	// Placeholder is what the sandbox may see instead of the secret.
	Placeholder string
	// Secret is the secret part of the header value. The upstream must
	// receive it; nothing inside the sandbox may contain it.
	Secret string
	// Received returns the value of Header in the request the upstream got
	// for path, and false when no request for path arrived.
	Received func(path string) (value string, ok bool)
	// ScanPaths are the directories the suite greps for Secret inside the
	// sandbox, next to the workspace and every process environment.
	// Default: /etc, /tmp, /run, /root, /home.
	ScanPaths []string
}

// Run runs the suite against the driver h builds.
func Run(t *testing.T, h Harness) {
	t.Helper()
	require.NotNil(t, h.NewDriver, "conformance: Harness.NewDriver is required")
	if h.Timeout <= 0 {
		h.Timeout = 5 * time.Minute
	}
	s := &suite{h: h}
	t.Run("health", s.health)
	t.Run("lifecycle", s.lifecycle)
	t.Run("exec", s.exec)
	t.Run("persistence", s.persistence)
	t.Run("not_found", s.notFound)
	t.Run("needs_docker", s.needsDocker)
	t.Run("egress", s.egress)
	t.Run("ttl", s.ttl)
}

type suite struct {
	h Harness
}

func (s *suite) ctx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), s.h.Timeout)
	t.Cleanup(cancel)
	return ctx
}

// create makes a sandbox that is destroyed when the test ends.
func (s *suite) create(t *testing.T, d sandbox.Driver, tweak func(*sandbox.SandboxSpec)) sandbox.Sandbox {
	t.Helper()
	spec := sandbox.SandboxSpec{
		SessionID: "conformance-" + strings.ReplaceAll(t.Name(), "/", "-"),
		Skill:     "conformance",
		Image:     s.h.Image,
		TTL:       time.Hour,
	}
	if tweak != nil {
		tweak(&spec)
	}
	sb, err := d.Create(s.ctx(t), spec)
	require.NoError(t, err, "Create")
	require.NotEmpty(t, sb.ID())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := d.Destroy(ctx, sb.ID()); err != nil && !errors.Is(err, sandbox.ErrNotFound) {
			t.Errorf("cleanup: destroy sandbox %s: %v", sb.ID(), err)
		}
	})
	return sb
}

// run executes a script and requires that it could be run.
func run(t *testing.T, ctx context.Context, sb sandbox.Sandbox, req sandbox.ExecRequest) sandbox.ExecResult {
	t.Helper()
	if req.Timeout == 0 {
		req.Timeout = 2 * time.Minute
	}
	res, err := sb.Exec(ctx, req)
	require.NoError(t, err, "Exec %v", req.Argv())
	return res
}

// ok is run for a script that must exit 0.
func ok(t *testing.T, ctx context.Context, sb sandbox.Sandbox, script string) sandbox.ExecResult {
	t.Helper()
	res := run(t, ctx, sb, sandbox.ExecRequest{Script: script})
	require.Equal(t, 0, res.ExitCode, "script %q failed: stdout=%q stderr=%q", script, res.Stdout, res.Stderr)
	return res
}

func (s *suite) health(t *testing.T) {
	d := s.h.NewDriver(t)
	assert.NotEmpty(t, d.Name())
	h, err := d.Health(s.ctx(t))
	require.NoError(t, err)
	assert.NotEmpty(t, h.Isolation, "Health must say how the driver isolates")
	assert.NotEmpty(t, h.Detail)
	assert.Equal(t, s.h.Capabilities.EgressEnforced, h.EgressEnforced,
		"Health.EgressEnforced must match what the harness says about this setup: %s", h.Detail)
	assert.Equal(t, s.h.Capabilities.NeedsDocker, h.Docker, "Health.Docker must match the NeedsDocker capability")
}

func (s *suite) lifecycle(t *testing.T) {
	ctx := s.ctx(t)
	d := s.h.NewDriver(t)
	sb := s.create(t, d, nil)

	res := ok(t, ctx, sb, "echo hello")
	assert.Equal(t, "hello\n", res.Stdout)
	assert.Empty(t, res.Stderr)
	assert.False(t, res.TimedOut)

	same, err := d.Get(ctx, sb.ID())
	require.NoError(t, err, "Get of a sandbox this driver created")
	assert.Equal(t, sb.ID(), same.ID())

	// CopyIn creates the destination and keeps the tree.
	in := sandbox.WorkspacePath + "/in/nested"
	require.NoError(t, sb.CopyIn(ctx, in, tarOf(t, map[string]string{
		"a.txt":     "alpha\n",
		"dir/":      "",
		"dir/b.txt": "beta\n",
		"run.sh":    "#!/bin/sh\necho ran\n",
	})))
	res = ok(t, ctx, sb, "cat in/nested/a.txt in/nested/dir/b.txt")
	assert.Equal(t, "alpha\nbeta\n", res.Stdout)

	// A second CopyIn into the same directory adds to it.
	require.NoError(t, sb.CopyIn(ctx, in, tarOf(t, map[string]string{"c.txt": "gamma\n"})))
	res = ok(t, ctx, sb, "cat in/nested/a.txt in/nested/c.txt")
	assert.Equal(t, "alpha\ngamma\n", res.Stdout)

	// CopyOut of a directory: names relative to its parent.
	ok(t, ctx, sb, "mkdir -p out/sub && printf result > out/result.txt && printf deep > out/sub/deep.txt")
	rc, err := sb.CopyOut(ctx, sandbox.WorkspacePath+"/out")
	require.NoError(t, err)
	got := untar(t, rc)
	assert.Equal(t, "result", got["out/result.txt"])
	assert.Equal(t, "deep", got["out/sub/deep.txt"])
	for name := range got {
		assert.True(t, name == "out" || strings.HasPrefix(name, "out/"), "entry %q is not relative to the parent of the copied directory", name)
	}

	// CopyOut of one file.
	rc, err = sb.CopyOut(ctx, sandbox.WorkspacePath+"/out/result.txt")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"result.txt": "result"}, untar(t, rc))

	// CopyOut of something that is not there fails, at once or on read.
	if rc, err := sb.CopyOut(ctx, sandbox.WorkspacePath+"/no/such/path"); err == nil {
		_, err = io.Copy(io.Discard, rc)
		_ = rc.Close()
		require.Error(t, err, "CopyOut of a missing path must fail")
	}

	// A policy can be applied at any time.
	require.NoError(t, sb.ApplyPolicy(ctx, sandbox.Policy{}))

	require.NoError(t, d.Destroy(ctx, sb.ID()))
	_, err = d.Get(ctx, sb.ID())
	require.ErrorIs(t, err, sandbox.ErrNotFound, "Get after Destroy")
	require.ErrorIs(t, d.Destroy(ctx, sb.ID()), sandbox.ErrNotFound, "a second Destroy")
}

// exec runs the Exec cases in one sandbox, since starting one is the slow
// part on a microVM driver.
func (s *suite) exec(t *testing.T) {
	d := s.h.NewDriver(t)
	sb := s.create(t, d, func(spec *sandbox.SandboxSpec) {
		spec.Env = map[string]string{"KOJO_CONF_SPEC": "from-spec", "KOJO_CONF_BOTH": "from-spec"}
	})

	t.Run("exit_codes", func(t *testing.T) {
		ctx := s.ctx(t)
		for _, code := range []int{0, 1, 3, 42} {
			res := run(t, ctx, sb, sandbox.ExecRequest{Script: "exit " + itoa(code)})
			assert.Equal(t, code, res.ExitCode, "a non-zero exit is a result, not an error")
			assert.False(t, res.TimedOut)
		}
		res := run(t, ctx, sb, sandbox.ExecRequest{Command: []string{"sh", "-c", "echo out; echo err >&2; exit 9"}})
		assert.Equal(t, 9, res.ExitCode)
		assert.Equal(t, "out\n", res.Stdout)
		assert.Equal(t, "err\n", res.Stderr, "stdout and stderr are captured apart")
		assert.Positive(t, res.Duration)
	})

	t.Run("argv", func(t *testing.T) {
		res := run(t, s.ctx(t), sb, sandbox.ExecRequest{Command: []string{"printf", "%s|%s|%s", "a b", "$HOME", "c;d"}})
		require.Equal(t, 0, res.ExitCode, res.Stderr)
		assert.Equal(t, "a b|$HOME|c;d", res.Stdout, "Command is an argv: no shell splits or expands it")
	})

	t.Run("env", func(t *testing.T) {
		res := run(t, s.ctx(t), sb, sandbox.ExecRequest{
			Script: `printf '%s,%s,%s,%s' "$KOJO_CONF_SPEC" "$KOJO_CONF_BOTH" "$KOJO_CONF_REQ" "$KOJO_CONF_SPACES"`,
			Env:    map[string]string{"KOJO_CONF_REQ": "from-request", "KOJO_CONF_BOTH": "from-request", "KOJO_CONF_SPACES": "a b  'c' \"d\""},
		})
		require.Equal(t, 0, res.ExitCode, res.Stderr)
		assert.Equal(t, `from-spec,from-request,from-request,a b  'c' "d"`, res.Stdout,
			"the spec's environment reaches every Exec, and the request's wins")
		res = run(t, s.ctx(t), sb, sandbox.ExecRequest{Script: `printf '%s' "${KOJO_CONF_REQ:-unset}"`})
		assert.Equal(t, "unset", res.Stdout, "a request's environment does not leak into the next one")
	})

	t.Run("dir", func(t *testing.T) {
		ctx := s.ctx(t)
		ok(t, ctx, sb, "mkdir -p wd/inner && printf here > wd/inner/marker")
		for _, dir := range []string{sandbox.WorkspacePath + "/wd/inner", "wd/inner"} {
			res := run(t, ctx, sb, sandbox.ExecRequest{Command: []string{"cat", "marker"}, Dir: dir})
			require.Equal(t, 0, res.ExitCode, "Dir %q: %s", dir, res.Stderr)
			assert.Equal(t, "here", res.Stdout, "Dir %q", dir)
		}
	})

	t.Run("stdin", func(t *testing.T) {
		ctx := s.ctx(t)
		res := run(t, ctx, sb, sandbox.ExecRequest{Command: []string{"cat"}, Stdin: strings.NewReader("line one\nline two\n")})
		require.Equal(t, 0, res.ExitCode, res.Stderr)
		assert.Equal(t, "line one\nline two\n", res.Stdout)

		big := bytes.Repeat([]byte("0123456789abcdef"), 64<<10) // 1 MiB
		res = run(t, ctx, sb, sandbox.ExecRequest{Script: "wc -c", Stdin: bytes.NewReader(big)})
		require.Equal(t, 0, res.ExitCode, res.Stderr)
		assert.Equal(t, itoa(len(big)), strings.TrimSpace(res.Stdout), "stdin arrives whole and ends")

		res = run(t, ctx, sb, sandbox.ExecRequest{Script: "cat; echo done", Timeout: 30 * time.Second})
		assert.Equal(t, 0, res.ExitCode, "without Stdin a command reads end of file, it does not hang")
		assert.Equal(t, "done\n", res.Stdout)
	})

	t.Run("streaming", func(t *testing.T) {
		var out, errOut stampedBuffer
		res := run(t, s.ctx(t), sb, sandbox.ExecRequest{
			Script: "echo first; echo warn >&2; sleep 3; echo second",
			Stdout: &out, Stderr: &errOut,
		})
		done := time.Now()
		require.Equal(t, 0, res.ExitCode, res.Stderr)
		assert.Equal(t, "first\nsecond\n", out.String())
		assert.Equal(t, "warn\n", errOut.String())
		assert.Equal(t, "first\nsecond\n", res.Stdout, "output is streamed and captured")
		assert.Equal(t, "warn\n", res.Stderr)
		require.False(t, out.first().IsZero())
		assert.Greater(t, done.Sub(out.first()), 1500*time.Millisecond,
			"the first line must reach the writer while the command still runs, not when it ends")
		assert.Greater(t, done.Sub(errOut.first()), 1500*time.Millisecond, "stderr is streamed as well")
	})

	t.Run("timeout_kills", func(t *testing.T) {
		ctx := s.ctx(t)
		start := time.Now()
		res := run(t, ctx, sb, sandbox.ExecRequest{
			Script:  "sleep 600 &\necho $! > kojo-conf-child.pid\necho $$ > kojo-conf-self.pid\necho started\nwait",
			Timeout: 3 * time.Second,
		})
		elapsed := time.Since(start)
		assert.True(t, res.TimedOut, "TimedOut")
		assert.Equal(t, 124, res.ExitCode, "a timed-out command reports exit code 124")
		assert.Equal(t, "started\n", res.Stdout, "output produced before the timeout is kept")
		assert.GreaterOrEqual(t, elapsed, 3*time.Second)
		assert.Less(t, elapsed, 40*time.Second, "Exec returns soon after the timeout")

		// The command and what it started are dead inside the sandbox, not
		// just abandoned by the driver.
		const probe = `for f in kojo-conf-self.pid kojo-conf-child.pid; do if kill -0 "$(cat "$f")" 2>/dev/null; then echo "$f alive"; fi; done`
		var alive string
		require.Eventually(t, func() bool {
			alive = run(t, ctx, sb, sandbox.ExecRequest{Script: probe}).Stdout
			return alive == ""
		}, 20*time.Second, 500*time.Millisecond, "still running after the timeout: %s", alive)

		res = ok(t, ctx, sb, "echo still-usable")
		assert.Equal(t, "still-usable\n", res.Stdout, "the sandbox works after a timeout")
	})

	t.Run("output_cap", func(t *testing.T) {
		const limit = 4096
		var streamed countingWriter
		res := run(t, s.ctx(t), sb, sandbox.ExecRequest{
			Script: `echo HEAD-OF-OUTPUT
i=0
while [ $i -lt 3000 ]; do echo "0123456789012345678901234567890123456789012345678"; i=$((i+1)); done
echo TAIL-OF-OUTPUT
echo HEAD-OF-ERR >&2
i=0
while [ $i -lt 3000 ]; do echo "0123456789012345678901234567890123456789012345678" >&2; i=$((i+1)); done
echo TAIL-OF-ERR >&2`,
			MaxOutput: limit,
			Stdout:    &streamed,
		})
		require.Equal(t, 0, res.ExitCode)
		assert.LessOrEqual(t, len(res.Stdout), limit, "captured stdout stays within MaxOutput")
		assert.True(t, strings.HasPrefix(res.Stdout, "HEAD-OF-OUTPUT\n"), "the head is kept")
		assert.True(t, strings.HasSuffix(res.Stdout, "TAIL-OF-OUTPUT\n"), "the tail is kept: output is dropped from the middle")
		assert.LessOrEqual(t, len(res.Stderr), limit, "the cap applies to stderr on its own")
		assert.True(t, strings.HasPrefix(res.Stderr, "HEAD-OF-ERR\n"))
		assert.True(t, strings.HasSuffix(res.Stderr, "TAIL-OF-ERR\n"))
		assert.Equal(t, int64(3000*50+len("HEAD-OF-OUTPUT\nTAIL-OF-OUTPUT\n")), streamed.total(), "the stream is not capped")

		small := run(t, s.ctx(t), sb, sandbox.ExecRequest{Script: "printf abcdefghij", MaxOutput: limit})
		assert.Equal(t, "abcdefghij", small.Stdout, "output below the cap is untouched")
	})
}

func (s *suite) persistence(t *testing.T) {
	ctx := s.ctx(t)
	first := s.h.NewDriver(t)
	sb := s.create(t, first, func(spec *sandbox.SandboxSpec) {
		spec.Env = map[string]string{"KOJO_CONF_SPEC": "kept"}
	})
	ok(t, ctx, sb, "mkdir -p state && printf 'written before the restart' > state/note.txt")

	// A new driver instance is kojo after a restart: it has no memory of
	// the sandbox and must find it by ID.
	second := s.h.NewDriver(t)
	found, err := second.Get(ctx, sb.ID())
	require.NoError(t, err, "Get from a new driver instance")
	assert.Equal(t, sb.ID(), found.ID())
	res := ok(t, ctx, found, `cat state/note.txt; printf '|%s' "$KOJO_CONF_SPEC"`)
	assert.Equal(t, "written before the restart|kept", res.Stdout, "the workspace and the spec's environment survive")

	ok(t, ctx, found, "printf 'written after' > state/second.txt")
	res = ok(t, ctx, sb, "cat state/second.txt")
	assert.Equal(t, "written after", res.Stdout, "both handles see the same workspace")

	rc, err := found.CopyOut(ctx, sandbox.WorkspacePath+"/state")
	require.NoError(t, err)
	assert.Equal(t, "written before the restart", untar(t, rc)["state/note.txt"])

	require.NoError(t, second.Destroy(ctx, sb.ID()), "the new instance can destroy it")
	_, err = first.Get(ctx, sb.ID())
	require.ErrorIs(t, err, sandbox.ErrNotFound, "and the first instance sees that it is gone")
}

func (s *suite) notFound(t *testing.T) {
	ctx := s.ctx(t)
	d := s.h.NewDriver(t)
	for _, id := range []string{"kojo-conformance-no-such-sandbox", "0000000000000000", "../etc"} {
		_, err := d.Get(ctx, id)
		require.ErrorIs(t, err, sandbox.ErrNotFound, "Get(%q)", id)
		require.ErrorIs(t, d.Destroy(ctx, id), sandbox.ErrNotFound, "Destroy(%q)", id)
	}
}

func (s *suite) needsDocker(t *testing.T) {
	ctx := s.ctx(t)
	d := s.h.NewDriver(t)
	if !s.h.Capabilities.NeedsDocker {
		// Handing out a sandbox without Docker to a skill that asked for one
		// would fail much later and less clearly.
		sb, err := d.Create(ctx, sandbox.SandboxSpec{SessionID: "conformance-needs-docker", Image: s.h.Image, NeedsDocker: true, TTL: time.Hour})
		if err == nil {
			_ = d.Destroy(ctx, sb.ID())
		}
		require.ErrorIs(t, err, sandbox.ErrUnavailable, "a driver without the NeedsDocker capability must refuse a spec that needs Docker")
		return
	}
	sb := s.create(t, d, func(spec *sandbox.SandboxSpec) { spec.NeedsDocker = true })
	res := run(t, ctx, sb, sandbox.ExecRequest{Script: "docker version --format '{{.Server.Version}}'"})
	require.Equal(t, 0, res.ExitCode, "the sandbox's own Docker daemon must answer: %s", res.Stderr)
	assert.NotEmpty(t, strings.TrimSpace(res.Stdout))
}

func (s *suite) egress(t *testing.T) {
	e := s.h.Egress
	if e == nil {
		t.Skip("missing capability: the harness has no Egress, so the driver under test is not wired to kojo-proxy; egress and credential cases did not run")
	}
	allowedHost := hostOf(t, e.AllowedURL)
	d := s.h.NewDriver(t)
	sb := s.create(t, d, nil)
	nonce := 0
	path := func(label string) string {
		nonce++
		return "/conformance/" + label + "-" + sb.ID() + "-" + itoa(nonce)
	}
	// curl goes through the proxy from the environment the driver set.
	fetch := func(t *testing.T, target string, extra ...string) (code string, res sandbox.ExecResult) {
		t.Helper()
		args := append([]string{"curl", "--silent", "--show-error", "--max-time", "30", "--output", "/dev/null", "--write-out", "%{http_code}"}, extra...)
		res = run(t, s.ctx(t), sb, sandbox.ExecRequest{Command: append(args, target)})
		return strings.TrimSpace(res.Stdout), res
	}

	// Without a credential on a host the proxy tunnels blindly, and the
	// sandbox sees the upstream's own certificate, which a test upstream
	// cannot make trusted. Those cases are about reachability and skip the
	// verification; credential_injection does not.
	const blind = "--insecure"

	t.Run("deny_all_by_default", func(t *testing.T) {
		p := path("default")
		code, res := fetch(t, e.AllowedURL+p, blind)
		assert.NotEqual(t, "200", code, "a sandbox with an empty allowlist reached the upstream: %s", res.Stderr)
		_, got := e.Received(p)
		assert.False(t, got, "the request must not arrive")
	})

	t.Run("allow_and_deny", func(t *testing.T) {
		require.NoError(t, sb.ApplyPolicy(s.ctx(t), sandbox.Policy{EgressAllow: []string{allowedHost}}))

		p := path("allowed")
		code, res := fetch(t, e.AllowedURL+p, blind)
		require.Equal(t, "200", code, "an allowlisted host must be reachable through the proxy: exit %d, %s", res.ExitCode, res.Stderr)
		_, got := e.Received(p)
		assert.True(t, got, "the upstream must have received the request")

		p = path("denied")
		code, res = fetch(t, e.DeniedURL+p, blind)
		assert.NotEqual(t, "200", code, "a host that is not on the allowlist must be refused: %s", res.Stderr)
		_, got = e.Received(p)
		assert.False(t, got, "a refused request must not arrive")
	})

	t.Run("port_is_part_of_the_entry", func(t *testing.T) {
		u, err := url.Parse(e.AllowedURL)
		require.NoError(t, err)
		if p := u.Port(); p == "" || p == "443" || p == "80" {
			t.Skipf("AllowedURL is on port %q, which an entry without a port allows: this case cannot tell", p)
		}
		// The host without its port: that entry allows 443 and 80 only.
		require.NoError(t, sb.ApplyPolicy(s.ctx(t), sandbox.Policy{EgressAllow: []string{u.Hostname()}}))
		p := path("port")
		code, res := fetch(t, e.AllowedURL+p, blind)
		assert.NotEqual(t, "200", code, "an entry without a port let port %s through: %s", u.Port(), res.Stderr)
		_, got := e.Received(p)
		assert.False(t, got, "a request to a port off the allowlist must not arrive")
	})

	t.Run("policy_is_replaced", func(t *testing.T) {
		require.NoError(t, sb.ApplyPolicy(s.ctx(t), sandbox.Policy{EgressAllow: []string{"unrelated.invalid"}}))
		p := path("replaced")
		code, _ := fetch(t, e.AllowedURL+p, blind)
		assert.NotEqual(t, "200", code, "ApplyPolicy replaces the allowlist, it does not add to it")
		_, got := e.Received(p)
		assert.False(t, got)
	})

	t.Run("direct_egress_fails", func(t *testing.T) {
		if !s.h.Capabilities.EgressEnforced {
			t.Skip("missing capability: EgressEnforced is false for this setup, so a sandbox has a route out next to the proxy and this case would fail by design")
		}
		require.NotEmpty(t, e.DirectURLs, "Egress.DirectURLs must list how a sandbox would reach the upstream without the proxy")
		// The host is allowlisted, so only the missing route can stop this.
		require.NoError(t, sb.ApplyPolicy(s.ctx(t), sandbox.Policy{EgressAllow: []string{allowedHost}}))
		for _, direct := range e.DirectURLs {
			p := path("direct")
			code, res := fetch(t, direct+p, "--noproxy", "*", "--insecure", "--max-time", "8")
			assert.NotEqual(t, 0, res.ExitCode, "a direct connection to %s succeeded with HTTP %s", direct, code)
			_, got := e.Received(p)
			assert.False(t, got, "a request that bypassed the proxy reached the upstream at %s", direct)
		}
	})

	t.Run("credential_injection", func(t *testing.T) {
		require.NoError(t, sb.ApplyPolicy(s.ctx(t), sandbox.Policy{
			EgressAllow: []string{allowedHost},
			Credentials: []sandbox.CredentialRef{e.Credential},
		}))

		p := path("placeholder")
		code, res := fetch(t, e.AllowedURL+p, "--header", e.Header+": Bearer "+e.Placeholder)
		require.Equal(t, "200", code, "exit %d: %s", res.ExitCode, res.Stderr)
		value, got := e.Received(p)
		require.True(t, got)
		assert.Contains(t, value, e.Secret, "the upstream must receive the real credential in place of the placeholder")
		assert.NotContains(t, value, e.Placeholder)

		p = path("absent")
		code, res = fetch(t, e.AllowedURL+p)
		require.Equal(t, "200", code, "exit %d: %s", res.ExitCode, res.Stderr)
		value, got = e.Received(p)
		require.True(t, got)
		assert.Contains(t, value, e.Secret, "a request without the header gets the credential too")

		// The same request with certificate verification on, which the two
		// above had as well: the sandbox trusts the proxy's CA for hosts the
		// proxy terminates TLS for. Without that trust, nothing arrives.
		p = path("untrusted")
		_, res = fetch(t, e.AllowedURL+p, "--cacert", "/dev/null")
		assert.NotEqual(t, 0, res.ExitCode, "the connection to a credentialed host must be TLS the sandbox verifies")
	})

	t.Run("read_only_credential", func(t *testing.T) {
		if e.ReadOnlyCredential.Name == "" {
			t.Skip("missing capability: the harness has no Egress.ReadOnlyCredential, so a forge's clone credential was not checked")
		}
		require.NoError(t, sb.ApplyPolicy(s.ctx(t), sandbox.Policy{
			EgressAllow: []string{allowedHost},
			Credentials: []sandbox.CredentialRef{e.ReadOnlyCredential},
		}))
		// send makes one request with the placeholder, as git and API
		// clients in a sandbox do, and returns what the upstream received
		// for it. Each request gets a path of its own, ending in suffix.
		send := func(t *testing.T, method, suffix string) (string, bool) {
			t.Helper()
			p := path("read-only") + suffix
			args := []string{"--header", e.Header + ": Bearer " + e.Placeholder, "--request", method}
			if method != "GET" {
				args = append(args, "--data-binary", "0000")
			}
			_, res := fetch(t, e.AllowedURL+p, args...)
			require.Equal(t, 0, res.ExitCode, "%s %s: %s", method, p, res.Stderr)
			u, err := url.Parse(p)
			require.NoError(t, err)
			return e.Received(u.Path)
		}

		for _, c := range []struct{ method, suffix string }{
			{"GET", "/acme/api.git/info/refs?service=git-upload-pack"},
			{"POST", "/acme/api.git/git-upload-pack"},
		} {
			value, got := send(t, c.method, c.suffix)
			require.True(t, got, "%s %s: git's fetch must reach the upstream", c.method, c.suffix)
			assert.True(t, strings.Contains(value, e.Secret), "%s %s: git's fetch carries the credential", c.method, c.suffix)
		}

		// A driver whose own proxy refuses these instead (sbx) passes too:
		// what matters is that no request carries the secret.
		for _, c := range []struct{ method, suffix string }{
			{"GET", "/api/v4/projects/1/variables"},                     // GitLab CI/CD variables
			{"GET", "/api/v4/projects/1"},                               // its body has runners_token
			{"GET", "/api/v1/repos/acme/api/actions/variables"},         // Forgejo Actions variables
			{"GET", "/acme/api.git/info/refs?service=git-receive-pack"}, // a push's discovery
			{"POST", "/acme/api.git/git-receive-pack"},                  // a push
			{"PUT", "/api/v1/repos/acme/api/contents/x"},                // a writing API call
		} {
			value, _ := send(t, c.method, c.suffix)
			// Not NotContains: a failure would print the secret.
			assert.False(t, strings.Contains(value, e.Secret), "%s %s: only git's fetch may carry a read-only credential", c.method, c.suffix)
		}
	})

	t.Run("no_secret_in_sandbox", func(t *testing.T) {
		require.NoError(t, sb.ApplyPolicy(s.ctx(t), sandbox.Policy{
			EgressAllow: []string{allowedHost},
			Credentials: []sandbox.CredentialRef{e.Credential},
		}))
		paths := e.ScanPaths
		if len(paths) == 0 {
			paths = []string{"/etc", "/tmp", "/run", "/root", "/home"}
		}
		// The needle is put together inside the shell from two halves, so
		// the scan itself does not plant the string it looks for.
		scan := func(needle string, env map[string]string) string {
			half := len(needle) / 2
			req := sandbox.ExecRequest{
				Script: scanScript(paths),
				Env:    map[string]string{"KOJO_CONF_N1": needle[:half], "KOJO_CONF_N2": needle[half:]},
			}
			for k, v := range env {
				req.Env[k] = v
			}
			res := run(t, s.ctx(t), sb, req)
			require.Equal(t, 0, res.ExitCode, res.Stderr)
			require.True(t, strings.HasSuffix(res.Stdout, "scan-done\n"), "the scan did not finish: %q %q", res.Stdout, res.Stderr)
			return strings.TrimSuffix(res.Stdout, "scan-done\n")
		}

		// Control: the scan finds a string that is there, in the environment
		// and in a file.
		const canary = "kojo-conformance-canary-3f9a61c2"
		ok(t, s.ctx(t), sb, "printf '%s' 'kojo-conformance-''canary-3f9a61c2' > kojo-conf-canary.txt")
		found := scan(canary, map[string]string{"KOJO_CONF_CANARY": canary})
		require.Contains(t, found, "env", "the scan must be able to find a string in the environment")
		require.Contains(t, found, "proc", "the scan must be able to find a string in /proc/*/environ")
		require.Contains(t, found, "kojo-conf-canary.txt", "the scan must be able to find a string in a file")

		assert.Empty(t, scan(e.Secret, nil), "the real credential is visible inside the sandbox")
	})
}

// scanScript prints where the string $KOJO_CONF_N1$KOJO_CONF_N2 is visible:
// the environment, any process environment, files under the workspace and
// under paths. It ends with "scan-done".
func scanScript(paths []string) string {
	quoted := make([]string, 0, len(paths))
	for _, p := range paths {
		quoted = append(quoted, "'"+strings.ReplaceAll(p, "'", `'\''`)+"'")
	}
	return `needle="$KOJO_CONF_N1$KOJO_CONF_N2"
unset KOJO_CONF_N1 KOJO_CONF_N2
if env | grep -qF -- "$needle"; then echo env; fi
for p in /proc/[0-9]*; do
  if { tr '\0' '\n' < "$p/environ" | grep -qF -- "$needle"; } 2>/dev/null; then echo "proc $p"; fi
done
grep -rlF -- "$needle" . ` + strings.Join(quoted, " ") + ` 2>/dev/null
echo scan-done`
}

func (s *suite) ttl(t *testing.T) {
	if s.h.Reap == nil {
		t.Skip("missing capability: the harness has no Reap, so nothing triggers the driver's TTL cleanup; the TTL case did not run")
	}
	ctx := s.ctx(t)
	d := s.h.NewDriver(t)
	short := s.create(t, d, func(spec *sandbox.SandboxSpec) { spec.TTL = 2 * time.Second })
	long := s.create(t, d, func(spec *sandbox.SandboxSpec) { spec.TTL = time.Hour })

	// Starting a sandbox may take longer than the short TTL, so only the
	// long-lived one can show that Reap leaves live sandboxes alone.
	time.Sleep(3 * time.Second)
	require.Eventually(t, func() bool {
		if err := s.h.Reap(ctx, d); err != nil {
			t.Logf("reap: %v", err)
			return false
		}
		_, err := d.Get(ctx, short.ID())
		return errors.Is(err, sandbox.ErrNotFound)
	}, 90*time.Second, time.Second, "the sandbox is still there after its TTL")

	_, err := d.Get(ctx, long.ID())
	require.NoError(t, err, "a sandbox with time left is not reaped")
	res := ok(t, ctx, long, "echo alive")
	assert.Equal(t, "alive\n", res.Stdout)
}

// hostOf is the allowlist entry for rawURL's host: with its port unless
// that is 443 or 80 (sandbox.EgressHost).
func hostOf(t *testing.T, rawURL string) string {
	t.Helper()
	u, err := url.Parse(rawURL)
	require.NoError(t, err)
	require.NotEmpty(t, u.Hostname(), "URL %q has no host", rawURL)
	return sandbox.EgressHost(u)
}

// AllowedEntry is the allowlist entry for AllowedURL: its host, with its
// port unless that is 443 or 80.
func (e *Egress) AllowedEntry() string {
	u, err := url.Parse(e.AllowedURL)
	if err != nil {
		return ""
	}
	return sandbox.EgressHost(u)
}

func itoa(n int) string { return strconv.Itoa(n) }

// tarOf builds a tar stream from name → content. A name ending in "/" is a
// directory; a name ending in ".sh" is executable.
func tarOf(t *testing.T, files map[string]string) io.Reader {
	t.Helper()
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, name := range names {
		body := files[name]
		hdr := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg, ModTime: time.Now()}
		switch {
		case strings.HasSuffix(name, "/"):
			hdr.Typeflag, hdr.Mode, hdr.Size = tar.TypeDir, 0o755, 0
		case strings.HasSuffix(name, ".sh"):
			hdr.Mode = 0o755
		}
		require.NoError(t, tw.WriteHeader(hdr))
		if hdr.Typeflag == tar.TypeReg {
			_, err := tw.Write([]byte(body))
			require.NoError(t, err)
		}
	}
	require.NoError(t, tw.Close())
	return &buf
}

// untar reads a tar stream into name → content, without directories. Names
// lose a leading "./".
func untar(t *testing.T, rc io.ReadCloser) map[string]string {
	t.Helper()
	defer func() { _ = rc.Close() }()
	out := map[string]string{}
	tr := tar.NewReader(rc)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		require.NoError(t, err, "CopyOut must return a tar stream")
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		data, err := io.ReadAll(tr)
		require.NoError(t, err)
		out[strings.TrimPrefix(hdr.Name, "./")] = string(data)
	}
}

// stampedBuffer is a writer that remembers when the first byte arrived.
type stampedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	at  time.Time
}

func (b *stampedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.at.IsZero() && len(p) > 0 {
		b.at = time.Now()
	}
	return b.buf.Write(p)
}

func (b *stampedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *stampedBuffer) first() time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.at
}

// countingWriter counts what is written to it.
type countingWriter struct {
	mu sync.Mutex
	n  int64
}

func (w *countingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.n += int64(len(p))
	w.mu.Unlock()
	return len(p), nil
}

func (w *countingWriter) total() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.n
}
