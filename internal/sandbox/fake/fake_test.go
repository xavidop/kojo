package fake

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/sandbox"
)

// tarOf builds a tar stream from name → content. A name ending in "/" is a
// directory.
func tarOf(t *testing.T, files map[string]string) io.Reader {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		body := files[name]
		hdr := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}
		if strings.HasSuffix(name, "/") {
			hdr.Typeflag, hdr.Mode, hdr.Size = tar.TypeDir, 0o755, 0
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

// untar reads a tar stream into name → content; directories map to "<dir>".
func untar(t *testing.T, r io.ReadCloser) map[string]string {
	t.Helper()
	defer func() { require.NoError(t, r.Close()) }()
	out := map[string]string{}
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		require.NoError(t, err)
		if hdr.Typeflag == tar.TypeDir {
			out[hdr.Name] = "<dir>"
			continue
		}
		data, err := io.ReadAll(tr)
		require.NoError(t, err)
		out[hdr.Name] = string(data)
	}
}

func TestMemoryLifecycle(t *testing.T) {
	ctx := context.Background()
	d := New()
	assert.Equal(t, "fake", d.Name())
	h, err := d.Health(ctx)
	require.NoError(t, err)
	assert.Equal(t, sandbox.IsolationNone, h.Isolation)
	assert.False(t, h.Isolation.Secure())
	assert.False(t, h.EgressEnforced)

	spec := sandbox.SandboxSpec{SessionID: "s1", Skill: "fix", NeedsDocker: true, Policy: sandbox.Policy{EgressAllow: []string{"github.com"}}}
	sb, err := d.Create(ctx, spec)
	require.NoError(t, err)
	assert.Equal(t, "fake-1", sb.ID())
	got, ok := d.Spec(sb.ID())
	require.True(t, ok)
	assert.Equal(t, "s1", got.SessionID)

	same, err := d.Get(ctx, sb.ID())
	require.NoError(t, err)
	assert.Equal(t, sb.ID(), same.ID())
	_, err = d.Get(ctx, "fake-99")
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	require.ErrorIs(t, d.Destroy(ctx, "fake-99"), sandbox.ErrNotFound)

	require.NoError(t, d.Destroy(ctx, sb.ID()))
	_, err = d.Get(ctx, sb.ID())
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	require.ErrorIs(t, d.Destroy(ctx, sb.ID()), sandbox.ErrNotFound)
	_, err = sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"true"}})
	require.ErrorIs(t, err, sandbox.ErrNotFound, "a destroyed sandbox's handle stops working")
	require.ErrorIs(t, sb.ApplyPolicy(ctx, sandbox.Policy{}), sandbox.ErrNotFound)
	require.ErrorIs(t, sb.CopyIn(ctx, "x", tarOf(t, nil)), sandbox.ErrNotFound)
	_, err = sb.CopyOut(ctx, "x")
	require.ErrorIs(t, err, sandbox.ErrNotFound)

	_, ok = d.Spec(sb.ID())
	assert.False(t, ok)
}

func TestMemoryExecHandlers(t *testing.T) {
	ctx := context.Background()
	d := New()
	sb, err := d.Create(ctx, sandbox.SandboxSpec{})
	require.NoError(t, err)

	res, err := sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"git", "status"}})
	require.NoError(t, err)
	assert.Equal(t, 127, res.ExitCode, "nothing is scripted yet")
	assert.Contains(t, res.Stderr, "no handler")

	d.OnExec(func(_ string, req sandbox.ExecRequest) (sandbox.ExecResult, bool) {
		if req.Argv()[0] != "git" {
			return sandbox.ExecResult{}, false
		}
		return sandbox.ExecResult{Stdout: "clean\n"}, true
	})
	d.OnExec(func(id string, req sandbox.ExecRequest) (sandbox.ExecResult, bool) {
		in, _ := io.ReadAll(req.Stdin)
		return sandbox.ExecResult{ExitCode: 3, Stdout: id + ":" + string(in), Stderr: "warn\n"}, true
	})

	var streamed, streamedErr bytes.Buffer
	res, err = sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"git", "status"}, Stdout: &streamed})
	require.NoError(t, err)
	assert.Equal(t, 0, res.ExitCode)
	assert.Equal(t, "clean\n", res.Stdout)
	assert.Equal(t, "clean\n", streamed.String(), "the result is streamed too")

	// The first handler passes on a script; the second reads stdin, which the
	// first handler could have read as well.
	res, err = sb.Exec(ctx, sandbox.ExecRequest{
		Script: "cat", Stdin: strings.NewReader("hello"), Env: map[string]string{"A": "1"},
		Stdout: &streamed, Stderr: &streamedErr,
	})
	require.NoError(t, err)
	assert.Equal(t, 3, res.ExitCode)
	assert.Equal(t, sb.ID()+":hello", res.Stdout)
	assert.Equal(t, "warn\n", streamedErr.String())

	execs := d.Execs()
	require.Len(t, execs, 3)
	assert.Equal(t, []string{"git", "status"}, execs[0].Request.Command)
	assert.Equal(t, 127, execs[0].Result.ExitCode)
	assert.Equal(t, "cat", execs[2].Request.Script)
	assert.Equal(t, "hello", execs[2].Stdin)
	assert.Equal(t, map[string]string{"A": "1"}, execs[2].Request.Env)
	assert.Nil(t, execs[2].Request.Stdin)
	assert.Nil(t, execs[2].Request.Stdout)
	assert.Equal(t, sb.ID(), execs[2].SandboxID)
}

func TestMemoryExecCapsOutput(t *testing.T) {
	ctx := context.Background()
	d := New()
	sb, err := d.Create(ctx, sandbox.SandboxSpec{})
	require.NoError(t, err)
	long := "HEAD" + strings.Repeat("x", 5000) + "TAIL"
	d.OnExec(func(string, sandbox.ExecRequest) (sandbox.ExecResult, bool) {
		return sandbox.ExecResult{Stdout: long}, true
	})
	var streamed bytes.Buffer
	res, err := sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"x"}, MaxOutput: 400, Stdout: &streamed})
	require.NoError(t, err)
	assert.LessOrEqual(t, len(res.Stdout), 400)
	assert.True(t, strings.HasPrefix(res.Stdout, "HEAD"))
	assert.True(t, strings.HasSuffix(res.Stdout, "TAIL"))
	assert.Contains(t, res.Stdout, "bytes dropped")
	assert.Equal(t, long, streamed.String(), "the stream is not capped")
}

func TestMemoryFiles(t *testing.T) {
	ctx := context.Background()
	d := New()
	sb, err := d.Create(ctx, sandbox.SandboxSpec{})
	require.NoError(t, err)

	require.NoError(t, sb.CopyIn(ctx, "/workspace/repo", tarOf(t, map[string]string{
		"README.md":      "# hi\n",
		"src/":           "",
		"src/main.go":    "package main\n",
		"src/deep/a.txt": "a",
	})))
	data, err := d.ReadFile(sb.ID(), "repo/src/main.go")
	require.NoError(t, err)
	assert.Equal(t, "package main\n", string(data))
	_, err = d.ReadFile(sb.ID(), "repo/nope")
	require.ErrorIs(t, err, fs.ErrNotExist)
	_, err = d.ReadFile(sb.ID(), "repo/src")
	require.ErrorIs(t, err, fs.ErrNotExist, "a directory is not a file")

	require.NoError(t, d.WriteFile(sb.ID(), "repo/new/file.txt", []byte("new")))

	rc, err := sb.CopyOut(ctx, "/workspace/repo")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		"repo/":               "<dir>",
		"repo/README.md":      "# hi\n",
		"repo/new/":           "<dir>",
		"repo/new/file.txt":   "new",
		"repo/src/":           "<dir>",
		"repo/src/deep/":      "<dir>",
		"repo/src/deep/a.txt": "a",
		"repo/src/main.go":    "package main\n",
	}, untar(t, rc))

	rc, err = sb.CopyOut(ctx, "repo/README.md")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"README.md": "# hi\n"}, untar(t, rc), "a single file, named relative to its parent")

	_, err = sb.CopyOut(ctx, "/workspace/missing")
	require.ErrorIs(t, err, fs.ErrNotExist)

	err = sb.CopyIn(ctx, "/workspace/repo", tarOf(t, map[string]string{"../escape.txt": "x"}))
	require.ErrorContains(t, err, "leaves the destination")
	err = sb.CopyIn(ctx, "/workspace/repo", strings.NewReader("this is not a tar stream, it is far too short"))
	require.Error(t, err)

	_, err = d.HostPath(sb.ID(), "repo")
	require.Error(t, err, "nothing in memory lives on the host")
}

func TestPoliciesAreRecorded(t *testing.T) {
	ctx := context.Background()
	d := New()
	first := sandbox.Policy{EgressAllow: []string{"github.com"}}
	sb, err := d.Create(ctx, sandbox.SandboxSpec{Policy: first})
	require.NoError(t, err)
	second := sandbox.Policy{
		EgressAllow: []string{"proxy.golang.org"},
		Credentials: []sandbox.CredentialRef{{Name: "github", Hosts: []string{"api.github.com"}}},
	}
	require.NoError(t, sb.ApplyPolicy(ctx, second))
	second.EgressAllow[0] = "changed-afterwards"

	got := d.Policies()
	require.Len(t, got, 2)
	assert.Equal(t, PolicyRecord{SandboxID: sb.ID(), Policy: first}, got[0])
	assert.Equal(t, []string{"proxy.golang.org"}, got[1].Policy.EgressAllow, "the record is a copy")
	assert.Equal(t, "github", got[1].Policy.Credentials[0].Name)
}

func TestMemoryReap(t *testing.T) {
	ctx := context.Background()
	d := New()
	short, err := d.Create(ctx, sandbox.SandboxSpec{TTL: time.Millisecond})
	require.NoError(t, err)
	long, err := d.Create(ctx, sandbox.SandboxSpec{TTL: time.Hour})
	require.NoError(t, err)
	forever, err := d.Create(ctx, sandbox.SandboxSpec{})
	require.NoError(t, err)

	time.Sleep(5 * time.Millisecond)
	reaped, err := d.Reap(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{short.ID()}, reaped)
	_, err = d.Get(ctx, short.ID())
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	for _, sb := range []sandbox.Sandbox{long, forever} {
		_, err := d.Get(ctx, sb.ID())
		require.NoError(t, err)
	}
}

func TestMemoryConcurrentUse(t *testing.T) {
	ctx := context.Background()
	d := New()
	d.OnExec(func(id string, _ sandbox.ExecRequest) (sandbox.ExecResult, bool) {
		return sandbox.ExecResult{Stdout: id}, true
	})
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			sb, err := d.Create(ctx, sandbox.SandboxSpec{})
			if !assert.NoError(t, err) {
				return
			}
			for j := range 10 {
				res, err := sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"x"}})
				assert.NoError(t, err)
				assert.Equal(t, sb.ID(), res.Stdout)
				name := fmt.Sprintf("f-%d-%d.txt", i, j)
				assert.NoError(t, d.WriteFile(sb.ID(), name, []byte("x")))
				assert.NoError(t, sb.ApplyPolicy(ctx, sandbox.Policy{}))
				rc, err := sb.CopyOut(ctx, "")
				if assert.NoError(t, err) {
					_ = rc.Close()
				}
				_ = d.Execs()
				_ = d.Policies()
			}
			assert.NoError(t, d.Destroy(ctx, sb.ID()))
		})
	}
	wg.Wait()
	assert.Len(t, d.Execs(), 160)
	assert.Len(t, d.Policies(), 16+160)
}

func TestCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	d := New()
	sb, err := d.Create(ctx, sandbox.SandboxSpec{})
	require.NoError(t, err)
	cancel()
	_, err = d.Create(ctx, sandbox.SandboxSpec{})
	require.ErrorIs(t, err, context.Canceled)
	_, err = sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"x"}})
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, sb.ApplyPolicy(ctx, sandbox.Policy{}), context.Canceled)
}

func TestCapBuffer(t *testing.T) {
	b := newCapBuffer(100)
	_, _ = b.Write([]byte(strings.Repeat("a", 60)))
	_, _ = b.Write([]byte(strings.Repeat("b", 40)))
	assert.Equal(t, strings.Repeat("a", 60)+strings.Repeat("b", 40), b.String(), "output that fits is kept whole")

	b = newCapBuffer(100)
	for range 1000 {
		_, _ = b.Write([]byte("0123456789"))
	}
	_, _ = b.Write([]byte("THE-END"))
	got := b.String()
	assert.LessOrEqual(t, len(got), 100)
	assert.True(t, strings.HasPrefix(got, "0123456789"))
	assert.True(t, strings.HasSuffix(got, "THE-END"))
	assert.Contains(t, got, "bytes dropped")

	tiny := newCapBuffer(8)
	_, _ = tiny.Write([]byte("abcdefghijklmnopqrstuvwxyz"))
	assert.Equal(t, "abcdwxyz", tiny.String(), "too small for a marker: both ends, nothing else")

	def := newCapBuffer(0)
	assert.Equal(t, sandbox.DefaultMaxOutput, def.max)
}

func newLocal(t *testing.T) (*Driver, sandbox.Sandbox) {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("the local fake needs sh on the host")
	}
	d := NewLocal(t.TempDir())
	sb, err := d.Create(context.Background(), sandbox.SandboxSpec{SessionID: "s1", Env: map[string]string{"FROM_SPEC": "spec"}})
	require.NoError(t, err)
	return d, sb
}

func TestLocalExec(t *testing.T) {
	ctx := context.Background()
	d, sb := newLocal(t)
	ws, err := d.HostPath(sb.ID(), "")
	require.NoError(t, err)
	realWS, err := filepath.EvalSymlinks(ws)
	require.NoError(t, err)

	res, err := sb.Exec(ctx, sandbox.ExecRequest{Script: `pwd -P; echo "$FROM_SPEC $FROM_REQ"; echo err >&2; exit 5`, Env: map[string]string{"FROM_REQ": "req"}})
	require.NoError(t, err)
	assert.Equal(t, 5, res.ExitCode)
	assert.Equal(t, realWS+"\nspec req\n", res.Stdout)
	assert.Equal(t, "err\n", res.Stderr)
	assert.Positive(t, res.Duration)

	// Dir: /workspace/... and relative paths both land under the workspace.
	require.NoError(t, d.WriteFile(sb.ID(), "sub/dir/f.txt", []byte("content")))
	for _, dir := range []string{"/workspace/sub/dir", "sub/dir"} {
		res, err = sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"cat", "f.txt"}, Dir: dir})
		require.NoError(t, err)
		assert.Equal(t, "content", res.Stdout, dir)
	}

	var out bytes.Buffer
	res, err = sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"cat"}, Stdin: strings.NewReader("from stdin"), Stdout: &out})
	require.NoError(t, err)
	assert.Equal(t, "from stdin", res.Stdout)
	assert.Equal(t, "from stdin", out.String())
	assert.Equal(t, "from stdin", d.Execs()[len(d.Execs())-1].Stdin)

	res, err = sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"kojo-no-such-command"}})
	require.NoError(t, err)
	assert.Equal(t, 127, res.ExitCode)

	_, err = sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"true"}, Dir: "/workspace/does/not/exist"})
	require.Error(t, err, "a command that cannot be started is an error, not an exit code")

	_, err = sb.Exec(ctx, sandbox.ExecRequest{})
	require.NoError(t, err, "an empty request is an empty script")

	// The developer's own home stays out of the command's environment.
	res, err = sb.Exec(ctx, sandbox.ExecRequest{Script: `echo "$HOME"`})
	require.NoError(t, err)
	home, _ := os.UserHomeDir()
	assert.NotEqual(t, home, strings.TrimSpace(res.Stdout))
}

func TestLocalTimeoutKillsTheProcessGroup(t *testing.T) {
	ctx := context.Background()
	_, sb := newLocal(t)
	start := time.Now()
	res, err := sb.Exec(ctx, sandbox.ExecRequest{
		Script:  `sleep 300 & echo $! > child.pid; echo $$ > self.pid; wait`,
		Timeout: 500 * time.Millisecond,
	})
	require.NoError(t, err)
	assert.True(t, res.TimedOut)
	assert.Equal(t, 124, res.ExitCode)
	assert.Less(t, time.Since(start), 10*time.Second)

	res, err = sb.Exec(ctx, sandbox.ExecRequest{Script: `kill -0 "$(cat self.pid)" 2>/dev/null && echo self-alive; kill -0 "$(cat child.pid)" 2>/dev/null && echo child-alive; true`})
	require.NoError(t, err)
	assert.Empty(t, res.Stdout, "the command and its child are gone")

	cctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	_, err = sb.Exec(cctx, sandbox.ExecRequest{Command: []string{"sleep", "300"}})
	require.ErrorIs(t, err, context.DeadlineExceeded, "the caller's own deadline is an error, not a timeout result")
}

func TestLocalOutputCap(t *testing.T) {
	ctx := context.Background()
	_, sb := newLocal(t)
	var streamed bytes.Buffer
	res, err := sb.Exec(ctx, sandbox.ExecRequest{
		Script:    `echo HEAD; i=0; while [ $i -lt 2000 ]; do echo "line $i padding padding padding"; i=$((i+1)); done; echo TAIL`,
		MaxOutput: 1024, Stdout: &streamed,
	})
	require.NoError(t, err)
	assert.LessOrEqual(t, len(res.Stdout), 1024)
	assert.True(t, strings.HasPrefix(res.Stdout, "HEAD\n"))
	assert.True(t, strings.HasSuffix(res.Stdout, "TAIL\n"))
	assert.Greater(t, streamed.Len(), 50_000)
}

func TestLocalCopyAndPersistence(t *testing.T) {
	ctx := context.Background()
	d, sb := newLocal(t)

	require.NoError(t, sb.CopyIn(ctx, "/workspace/repo", tarOf(t, map[string]string{
		"a.txt":     "A",
		"dir/":      "",
		"dir/b.txt": "B",
	})))
	res, err := sb.Exec(ctx, sandbox.ExecRequest{Script: "cat a.txt dir/b.txt && echo C > dir/c.txt", Dir: "repo"})
	require.NoError(t, err)
	require.Equal(t, 0, res.ExitCode, res.Stderr)
	assert.Equal(t, "AB", res.Stdout)

	rc, err := sb.CopyOut(ctx, "repo")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		"repo/": "<dir>", "repo/a.txt": "A", "repo/dir/": "<dir>", "repo/dir/b.txt": "B", "repo/dir/c.txt": "C\n",
	}, untar(t, rc))
	rc, err = sb.CopyOut(ctx, "/workspace/repo/a.txt")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"a.txt": "A"}, untar(t, rc))
	_, err = sb.CopyOut(ctx, "nope")
	require.ErrorIs(t, err, fs.ErrNotExist)

	err = sb.CopyIn(ctx, "repo", tarOf(t, map[string]string{"../../outside.txt": "x"}))
	require.ErrorContains(t, err, "leaves the destination")

	// A symlink in the archive cannot be used to write outside dst.
	var evil bytes.Buffer
	tw := tar.NewWriter(&evil)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "../..", Mode: 0o777}))
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "link/escaped.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1}))
	_, err = tw.Write([]byte("x"))
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.Error(t, sb.CopyIn(ctx, "repo", &evil))
	outside, err := d.HostPath(sb.ID(), "/escaped.txt")
	require.NoError(t, err)
	_, err = os.Stat(outside)
	require.ErrorIs(t, err, fs.ErrNotExist)

	// A second driver on the same root is a restarted process.
	again := NewLocal(d.root)
	found, err := again.Get(ctx, sb.ID())
	require.NoError(t, err)
	res, err = found.Exec(ctx, sandbox.ExecRequest{Script: `cat repo/dir/c.txt; echo "$FROM_SPEC"`})
	require.NoError(t, err)
	assert.Equal(t, "C\nspec\n", res.Stdout, "files and the spec's environment survive")

	_, err = again.Get(ctx, "fake-ffffffffffffffff")
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	_, err = again.Get(ctx, "../"+sb.ID())
	require.ErrorIs(t, err, sandbox.ErrNotFound, "an ID is never a path")

	require.NoError(t, again.Destroy(ctx, sb.ID()))
	_, err = d.Get(ctx, sb.ID())
	require.ErrorIs(t, err, sandbox.ErrNotFound, "the first instance sees that it is gone")
	_, err = os.Stat(filepath.Join(d.root, sb.ID()))
	require.ErrorIs(t, err, fs.ErrNotExist)
}

func TestLocalReapAndNeedsDocker(t *testing.T) {
	ctx := context.Background()
	d, keep := newLocal(t)
	short, err := d.Create(ctx, sandbox.SandboxSpec{TTL: time.Millisecond})
	require.NoError(t, err)
	time.Sleep(5 * time.Millisecond)

	// Reaping works from an instance that never saw the sandbox.
	reaped, err := NewLocal(d.root).Reap(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{short.ID()}, reaped)
	_, err = d.Get(ctx, short.ID())
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	_, err = d.Get(ctx, keep.ID())
	require.NoError(t, err)

	_, err = d.Create(ctx, sandbox.SandboxSpec{NeedsDocker: true})
	require.ErrorIs(t, err, sandbox.ErrUnavailable)
	h, err := d.Health(ctx)
	require.NoError(t, err)
	assert.False(t, h.Docker)
	assert.Contains(t, h.Detail, "without isolation")
}

func TestLocalGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	ctx := context.Background()
	_, sb := newLocal(t)
	res, err := sb.Exec(ctx, sandbox.ExecRequest{Script: `
set -e
git init -q -b main repo
cd repo
git config user.email kojo@example.com
git config user.name kojo
echo one > f.txt
git add f.txt
git commit -q -m first
echo two >> f.txt
git diff --stat
git status --porcelain
`})
	require.NoError(t, err)
	require.Equal(t, 0, res.ExitCode, res.Stderr)
	assert.Contains(t, res.Stdout, "f.txt")
	assert.Contains(t, res.Stdout, " M f.txt")
}
