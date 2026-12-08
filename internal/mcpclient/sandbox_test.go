//go:build unix

package mcpclient

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/sandbox/fake"
)

// fakeagent is the test/fakeagent binary, built once by TestMain.
var fakeagent string

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

func runTests(m *testing.M) int {
	dir, err := os.MkdirTemp("", "mcpclient-fakeagent-")
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "temp dir:", err)
		return 1
	}
	defer func() { _ = os.RemoveAll(dir) }()
	fakeagent = filepath.Join(dir, "fakeagent")
	out, err := exec.Command("go", "build", "-o", fakeagent, "github.com/xavidop/kojo/test/fakeagent").CombinedOutput()
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "build test/fakeagent: %v\n%s", err, out)
		return 1
	}
	return m.Run()
}

// localSandbox returns a sandbox of the fake local driver, whose Exec runs
// commands on the host, and a directory for a pipe's files. The local
// driver maps only the working directory, so the directory is a host path.
func localSandbox(t *testing.T) (*fake.Driver, sandbox.Sandbox, string) {
	t.Helper()
	for _, tool := range []string{"sh", "mkfifo", "cat"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("the pipes need %s on the host", tool)
		}
	}
	d := fake.NewLocal(t.TempDir())
	sb, err := d.Create(context.Background(), sandbox.SandboxSpec{SessionID: "s1"})
	require.NoError(t, err)
	return d, sb, t.TempDir()
}

func dialSandbox(t *testing.T, sb sandbox.Sandbox, dir string, env map[string]string, o Options) *Client {
	t.Helper()
	c, err := DialSandbox(context.Background(), sb, dir, []string{fakeagent, "mcp-server"}, env, o)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func args(t *testing.T, v any) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(v)
	require.NoError(t, err)
	return data
}

func TestServerPipeCallsATool(t *testing.T) {
	ctx := context.Background()
	d, sb, dir := localSandbox(t)
	c := dialSandbox(t, sb, dir, map[string]string{"TOKEN": "kojo-placeholder-x"}, Options{})

	tools, err := c.Tools(ctx)
	require.NoError(t, err)
	var names []string
	for _, tool := range tools {
		names = append(names, tool.Name)
	}
	assert.ElementsMatch(t, []string{"echo", "env", "fail", "exit", "cwd"}, names)

	res, err := c.Call(ctx, "env", json.RawMessage(`{"name":"TOKEN"}`))
	require.NoError(t, err)
	assert.Equal(t, "kojo-placeholder-x", res.Text)
	assert.False(t, res.IsError)

	res, err = c.Call(ctx, "fail", nil)
	require.NoError(t, err)
	assert.True(t, res.IsError)

	// Requests travel on stdin, never in a command line: every write is the
	// same fixed script with the directory as its one parameter.
	write := []string{"sh", "-c", `cat >>"$1/in"`, "sh", dir}
	writes := 0
	for _, e := range d.Execs() {
		for _, arg := range e.Request.Command {
			assert.NotContains(t, arg, "jsonrpc", "a JSON-RPC message in a command: %q", e.Request.Command)
		}
		assert.Empty(t, e.Request.Script)
		if strings.Contains(e.Stdin, `"tools/call"`) {
			assert.Equal(t, write, e.Request.Command)
			writes++
		}
	}
	assert.Equal(t, 2, writes)
}

func TestPipeWritesAreSerialized(t *testing.T) {
	_, sb, dir := localSandbox(t)
	c := dialSandbox(t, sb, dir, nil, Options{MaxResult: 1 << 20})

	// Each request is larger than PIPE_BUF and than a pipe's buffer (16 KiB
	// on macOS, 64 KiB on Linux), so two writers at once would interleave
	// their bytes.
	const calls = 50
	var wg sync.WaitGroup
	errs := make(chan error, calls)
	for i := range calls {
		wg.Go(func() {
			text := strings.Repeat(fmt.Sprintf("%02d", i), 40<<10)
			res, err := c.Call(context.Background(), "echo", args(t, map[string]string{"text": text}))
			switch {
			case err != nil:
				errs <- fmt.Errorf("call %d: %w", i, err)
			case res.Text != text:
				errs <- fmt.Errorf("call %d got another text back (%d bytes)", i, len(res.Text))
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestLargeLinesArriveWhole(t *testing.T) {
	// 1 MiB of text that differs along its length, so a lost or moved chunk
	// shows.
	var b strings.Builder
	for i := 0; b.Len() < 1<<20; i++ {
		fmt.Fprintf(&b, "%08d ", i)
	}
	big := b.String()

	t.Run("server", func(t *testing.T) {
		_, sb, dir := localSandbox(t)
		c := dialSandbox(t, sb, dir, nil, Options{MaxResult: 2 << 20})
		res, err := c.Call(context.Background(), "echo", args(t, map[string]string{"text": big}))
		require.NoError(t, err)
		assert.False(t, res.Truncated)
		assert.True(t, res.Text == big, "the echo differs from the request (%d bytes, want %d)", len(res.Text), len(big))
	})
	t.Run("relay", func(t *testing.T) {
		cs := relaySession(t)
		res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: "echo", Arguments: map[string]any{"text": big}})
		require.NoError(t, err)
		require.Len(t, res.Content, 1)
		got := res.Content[0].(*sdk.TextContent).Text
		assert.True(t, got == big, "the echo differs from the request (%d bytes, want %d)", len(got), len(big))
	})
}

func TestPipeCloseRemovesFIFOs(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		open  func(sandbox.Sandbox, string) (*Pipe, error)
		files []string
		long  func(dir string) []string
		// running returns once the far end has sent a line, so the long
		// Exec is running when Close cancels it.
		running func(t *testing.T, p *Pipe, dir string)
	}{
		{
			name: "server",
			open: func(sb sandbox.Sandbox, dir string) (*Pipe, error) {
				return OpenServerPipe(ctx, sb, dir, []string{fakeagent, "mcp-server"}, nil)
			},
			files: []string{"in"},
			long: func(dir string) []string {
				return []string{"sh", "-c", `cd "$1" || exit 1; exec 3<>"$1/in"; shift; exec "$@" <&3`, "sh", dir, fakeagent, "mcp-server"}
			},
			running: func(t *testing.T, p *Pipe, _ string) {
				require.NoError(t, p.Write(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)))
				receive(t, p)
			},
		},
		{
			name: "relay",
			open: func(sb sandbox.Sandbox, dir string) (*Pipe, error) {
				return OpenRelayPipe(ctx, sb, dir)
			},
			files: []string{"in", "out", "relay.sh"},
			long:  func(dir string) []string { return []string{"cat", dir + "/out"} },
			running: func(t *testing.T, p *Pipe, dir string) {
				// Stands in for relay.sh, and keeps out open past Close.
				f, err := os.OpenFile(filepath.Join(dir, "out"), os.O_WRONLY, 0)
				require.NoError(t, err)
				t.Cleanup(func() { _ = f.Close() })
				_, err = f.WriteString(`{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n")
				require.NoError(t, err)
				receive(t, p)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, sb, dir := localSandbox(t)
			p, err := tc.open(sb, dir)
			require.NoError(t, err)
			for _, f := range tc.files {
				info, err := os.Stat(filepath.Join(dir, f))
				require.NoError(t, err)
				if f != "relay.sh" {
					assert.Equal(t, os.ModeNamedPipe, info.Mode().Type(), f)
					assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), f)
				}
			}
			tc.running(t, p, dir)

			require.NoError(t, p.Close())
			res, err := sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"ls", "-A", dir}})
			require.NoError(t, err)
			assert.Empty(t, strings.TrimSpace(res.Stdout), "left in the directory")

			// The long Exec has returned: the driver records an Exec when it
			// returns, and Lines is closed.
			assert.True(t, slices.ContainsFunc(d.Execs(), func(e fake.ExecRecord) bool {
				return slices.Equal(e.Request.Command, tc.long(dir))
			}), "the long Exec has not returned")
			select {
			case <-p.done:
			default:
				t.Fatal("the long Exec has not returned")
			}
			select {
			case _, open := <-p.Lines():
				assert.False(t, open)
			default:
				t.Fatal("Lines is still open")
			}
			assert.NoError(t, p.Close(), "a second Close")
			err = p.Write(ctx, []byte(`{}`))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "closed")
		})
	}
}

// receive returns the pipe's next line.
func receive(t *testing.T, p *Pipe) []byte {
	t.Helper()
	select {
	case line, ok := <-p.Lines():
		require.True(t, ok, "Lines closed")
		return line
	case <-time.After(10 * time.Second):
		t.Fatal("no line from the far end")
		return nil
	}
}

func TestServerExitIsAnError(t *testing.T) {
	ctx := context.Background()
	t.Run("at once", func(t *testing.T) {
		_, sb, dir := localSandbox(t)
		start := time.Now()
		_, err := DialSandbox(ctx, sb, dir, []string{"sh", "-c", "echo 'cannot read config.toml' >&2; exit 3"}, nil,
			Options{Timeout: 30 * time.Second})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot read config.toml")
		assert.Contains(t, err.Error(), "code 3")
		assert.Less(t, time.Since(start), 10*time.Second, "waited for the timeout")
	})
	t.Run("after the handshake", func(t *testing.T) {
		_, sb, dir := localSandbox(t)
		stop := filepath.Join(t.TempDir(), "stop")
		// The server runs in the background until the file stop exists. It
		// reads the script's stdin through a copy on descriptor 4: a sh
		// without job control gives a background command /dev/null as its
		// stdin before the command's own redirections (POSIX), so in dash,
		// the sh of Debian and Ubuntu, "<&0 &" is /dev/null and the server
		// ends at once. bash keeps the stdin there, and is the sh of macOS.
		script := `exec 4<&0
"$0" mcp-server <&4 4<&- & pid=$!
while [ ! -e "$1" ]; do sleep 0.02; done
kill "$pid"; wait "$pid"
echo 'the server crashed' >&2; exit 3`
		c, err := DialSandbox(ctx, sb, dir, []string{"sh", "-c", script, fakeagent, stop}, nil, Options{Timeout: 30 * time.Second})
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.Close() })
		require.NoError(t, os.WriteFile(stop, nil, 0o600))
		select {
		case <-c.pipe.done:
		case <-time.After(10 * time.Second):
			t.Fatal("the long Exec did not return")
		}

		start := time.Now()
		_, err = c.Tools(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "the server crashed")
		err = c.pipe.Write(ctx, []byte(`{}`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "the server crashed")
		assert.Less(t, time.Since(start), 5*time.Second, "a write waited")

		// Once the session had ended, the SDK closed its connection, and
		// with it the pipe, by itself: the FIFO is gone before Client.Close,
		// which still succeeds.
		assert.Eventually(t, func() bool {
			_, err := os.Stat(filepath.Join(dir, "in"))
			return os.IsNotExist(err)
		}, 10*time.Second, 20*time.Millisecond, "the FIFO is still there")
		require.NoError(t, c.Close())
	})
}

func TestCloseLeavesNoGoroutine(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		run  func(t *testing.T)
	}{
		{"client", func(t *testing.T) {
			_, sb, dir := localSandbox(t)
			c, err := DialSandbox(ctx, sb, dir, []string{fakeagent, "mcp-server"}, nil, Options{})
			require.NoError(t, err)
			_, err = c.Call(ctx, "echo", json.RawMessage(`{"text":"x"}`))
			require.NoError(t, err)
			require.NoError(t, c.Close())
		}},
		{"failed start", func(t *testing.T) {
			_, sb, dir := localSandbox(t)
			_, err := DialSandbox(ctx, sb, dir, []string{"sh", "-c", "exit 1"}, nil, Options{})
			require.Error(t, err)
		}},
		{"relay never started", func(t *testing.T) {
			// A CLI that never starts its kojo server: the reading Exec
			// waits in open(2) until the session is closed.
			_, sb, dir := localSandbox(t)
			p, err := OpenRelayPipe(ctx, sb, dir)
			require.NoError(t, err)
			ss, err := sdk.NewServer(&sdk.Implementation{Name: "kojo", Version: "1"}, nil).Connect(ctx, p.Transport(), nil)
			require.NoError(t, err)
			require.NoError(t, ss.Close())
			select {
			case <-p.done:
			default:
				t.Fatal("the long Exec has not returned")
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := runtime.NumGoroutine()
			tc.run(t)
			// Not assert.Eventually: it runs its condition in a goroutine.
			for deadline := time.Now().Add(5 * time.Second); runtime.NumGoroutine() > before && time.Now().Before(deadline); {
				time.Sleep(20 * time.Millisecond)
			}
			assert.LessOrEqual(t, runtime.NumGoroutine(), before, "goroutines left")
		})
	}
}

// TestCallsFromTheFarEndAreBounded floods kōjō's server with calls it
// cannot answer yet, as any process in the sandbox could by opening out.
func TestCallsFromTheFarEndAreBounded(t *testing.T) {
	ctx := context.Background()
	_, sb, dir := localSandbox(t)
	p, err := OpenRelayPipe(ctx, sb, dir)
	require.NoError(t, err)
	ss, err := sdk.NewServer(&sdk.Implementation{Name: "kojo", Version: "1"}, nil).Connect(ctx, p.Transport(), nil)
	require.NoError(t, err)
	// The pipe first, as Transport says.
	t.Cleanup(func() { _ = ss.Close() })
	t.Cleanup(func() { _ = p.Close() })
	before := runtime.NumGoroutine()

	// Stands in for relay.sh without reading in, so every answer waits in
	// open(2) until its write timeout.
	out, err := os.OpenFile(filepath.Join(dir, "out"), os.O_WRONLY, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = out.Close() })
	const calls = 100_000
	var written atomic.Int64
	go func() {
		for i := range calls {
			if _, err := fmt.Fprintf(out, `{"jsonrpc":"2.0","id":%d,"method":"ping"}`+"\n", i); err != nil {
				return
			}
			written.Add(1)
		}
	}()

	// Wait until the far end stops getting anywhere.
	last := int64(-1)
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
		time.Sleep(300 * time.Millisecond)
		n := written.Load()
		if n == last || n == calls {
			break
		}
		last = n
	}
	assert.Less(t, written.Load(), int64(calls), "the far end was never held back")
	assert.LessOrEqual(t, goroutinesIn(t, "(*Pipe).Write+"), maxPendingCalls, "answers waiting to be written")
	assert.LessOrEqual(t, runtime.NumGoroutine()-before, 2*maxPendingCalls+20, "goroutines added by the flood")

	// Once the answers can go out, calls are taken again: the bound waits,
	// it does not lose calls or deadlock.
	in, err := os.OpenFile(filepath.Join(dir, "in"), os.O_RDWR, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = in.Close() })
	var answered atomic.Int64
	go func() {
		sc := bufio.NewScanner(in)
		for sc.Scan() {
			answered.Add(1)
		}
	}()
	stalled := written.Load()
	if !assert.Eventually(t, func() bool {
		return answered.Load() >= 2*maxPendingCalls && written.Load() > stalled
	}, 20*time.Second, 50*time.Millisecond, "calls are not answered") {
		t.Logf("answered %d, written %d (stalled at %d)", answered.Load(), written.Load(), stalled)
	}

	// With answers waiting in open(2) again, closing the pipe, then the
	// session, does not wait for their write timeout.
	require.NoError(t, in.Close())
	assert.Eventually(t, func() bool { return goroutinesIn(t, "(*Pipe).Write+") > 0 }, 10*time.Second, 20*time.Millisecond)
	start := time.Now()
	require.NoError(t, p.Close())
	require.NoError(t, ss.Close())
	assert.Less(t, time.Since(start), 10*time.Second, "Close waited for the answers")
}

// goroutinesIn counts the goroutines whose stack holds frame.
func goroutinesIn(t *testing.T, frame string) int {
	t.Helper()
	var b strings.Builder
	require.NoError(t, pprof.Lookup("goroutine").WriteTo(&b, 1))
	record := regexp.MustCompile(`^(\d+) @ `)
	n, count, counted := 0, 0, false
	for _, line := range strings.Split(b.String(), "\n") {
		if m := record.FindStringSubmatch(line); m != nil {
			count, _ = strconv.Atoi(m[1])
			counted = false
			continue
		}
		if !counted && strings.Contains(line, frame) {
			n += count
			counted = true
		}
	}
	return n
}

func TestWriteWithNoReaderFailsAtTheDeadline(t *testing.T) {
	// Nothing ever opens the relay's in: the write blocks in open(2) until
	// its deadline.
	_, sb, dir := localSandbox(t)
	p, err := OpenRelayPipe(context.Background(), sb, dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = p.Write(ctx, []byte(`{"jsonrpc":"2.0","method":"ping"}`))
	require.Error(t, err)
	assert.Less(t, time.Since(start), 5*time.Second)

	// The failed write may have left part of its line in the FIFO, so no
	// later line could be told apart from it.
	err = p.Write(context.Background(), []byte(`{"jsonrpc":"2.0","method":"ping"}`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "part of its line")
}

func TestLineTooLongEndsThePipe(t *testing.T) {
	_, sb, dir := localSandbox(t)
	// More than 16 MiB without a newline, then a server that stays up.
	p, err := OpenServerPipe(context.Background(), sb, dir,
		[]string{"sh", "-c", `head -c 17000000 /dev/zero | tr '\0' a; sleep 60`}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Close() })
	select {
	case _, ok := <-p.Lines():
		assert.False(t, ok, "a line arrived")
	case <-time.After(20 * time.Second):
		t.Fatal("the pipe did not end")
	}
	err = p.Write(context.Background(), []byte(`{}`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "longer than")
}

// A relay's far end is any process in the sandbox, and the SDK's decoding
// of a line can take many times its size: a relay's lines are bounded at
// 4 MiB, where a server's are at 16 MiB.
func TestRelayLinesAreBoundedLower(t *testing.T) {
	open := func(t *testing.T) (*Pipe, *os.File) {
		t.Helper()
		_, sb, dir := localSandbox(t)
		p, err := OpenRelayPipe(context.Background(), sb, dir)
		require.NoError(t, err)
		t.Cleanup(func() { _ = p.Close() })
		// Stands in for relay.sh, which writes the CLI's requests to out.
		out, err := os.OpenFile(filepath.Join(dir, "out"), os.O_WRONLY, 0)
		require.NoError(t, err)
		t.Cleanup(func() { _ = out.Close() })
		return p, out
	}
	t.Run("a line of 4 MiB arrives", func(t *testing.T) {
		p, out := open(t)
		go func() { _, _ = io.WriteString(out, strings.Repeat("a", relayMaxLine)+"\n") }()
		assert.Len(t, receive(t, p), relayMaxLine)
	})
	t.Run("a longer line ends the pipe", func(t *testing.T) {
		p, out := open(t)
		go func() { _, _ = io.WriteString(out, strings.Repeat("a", relayMaxLine+1)+"\n") }()
		select {
		case _, ok := <-p.Lines():
			assert.False(t, ok, "a line arrived")
		case <-time.After(20 * time.Second):
			t.Fatal("the pipe did not end")
		}
		err := p.Write(context.Background(), []byte(`{}`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), fmt.Sprintf("longer than %d bytes", relayMaxLine))
	})
}

func TestWriteTimeoutBoundsAWriteWithoutDeadline(t *testing.T) {
	// jsonrpc2 writes a server's answers with a context that never ends:
	// the pipe's own timeout is what bounds them.
	_, sb, dir := localSandbox(t)
	p, err := OpenRelayPipe(context.Background(), sb, dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Close() })
	p.SetWriteTimeout(300 * time.Millisecond)
	start := time.Now()
	err = p.Write(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 5*time.Second)
}

func TestClientCloseReportsAnErrorOnce(t *testing.T) {
	_, sb, dir := localSandbox(t)
	c, err := DialSandbox(context.Background(), sb, dir, []string{fakeagent, "mcp-server"}, nil, Options{})
	require.NoError(t, err)
	// rm cannot remove the FIFO from a directory it may not write to.
	require.NoError(t, os.Chmod(dir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	err = c.Close()
	require.Error(t, err)
	assert.Equal(t, 1, strings.Count(err.Error(), "remove the FIFOs"), err.Error())
}

func TestLineMayNotHoldANewline(t *testing.T) {
	_, sb, dir := localSandbox(t)
	p, err := OpenRelayPipe(context.Background(), sb, dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Close() })
	err = p.Write(context.Background(), []byte("{}\n{}"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "newline")
}

// failingSetup is a sandbox whose first Exec runs and then reports a
// failure: a setup that stopped after it had made some of its files.
type failingSetup struct {
	sandbox.Sandbox
	calls atomic.Int64
}

func (f *failingSetup) Exec(ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
	res, err := f.Sandbox.Exec(ctx, req)
	if f.calls.Add(1) == 1 && err == nil {
		res.ExitCode, res.Stderr = 1, "no space left on device"
	}
	return res, err
}

// A pipe that could not be opened leaves none of its files: nobody holds a
// Pipe to Close, and the FIFOs would stay until the sandbox ends.
func TestAPipeThatFailsToOpenLeavesNoFiles(t *testing.T) {
	ctx := context.Background()
	for name, open := range map[string]func(sandbox.Sandbox, string) (*Pipe, error){
		"server": func(sb sandbox.Sandbox, dir string) (*Pipe, error) {
			return OpenServerPipe(ctx, sb, dir, []string{fakeagent, "mcp-server"}, nil)
		},
		"relay": func(sb sandbox.Sandbox, dir string) (*Pipe, error) { return OpenRelayPipe(ctx, sb, dir) },
	} {
		t.Run(name, func(t *testing.T) {
			_, sb, dir := localSandbox(t)
			_, err := open(&failingSetup{Sandbox: sb}, dir)
			require.ErrorContains(t, err, "no space left on device")
			left, err := os.ReadDir(dir)
			require.NoError(t, err)
			var names []string
			for _, e := range left {
				names = append(names, e.Name())
			}
			assert.Empty(t, names, "the files of a pipe that never opened")
		})
	}
}

func TestPipeRefusesARelativeDirectory(t *testing.T) {
	_, sb, _ := localSandbox(t)
	_, err := OpenRelayPipe(context.Background(), sb, "agent")
	require.Error(t, err)
	_, err = OpenServerPipe(context.Background(), sb, "-x", []string{"true"}, nil)
	require.Error(t, err)
	_, err = OpenServerPipe(context.Background(), sb, t.TempDir(), nil, nil)
	require.Error(t, err, "no command")
}

func TestRelayPipe(t *testing.T) {
	cs := relaySession(t)
	res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: "echo", Arguments: map[string]any{"text": "through the relay"}})
	require.NoError(t, err)
	require.Len(t, res.Content, 1)
	assert.Equal(t, "through the relay", res.Content[0].(*sdk.TextContent).Text)
}

// relaySession serves an echo tool over a relay pipe and returns a client
// session that reaches it the way a CLI does: by starting relay.sh as a
// stdio server.
func relaySession(t *testing.T) *sdk.ClientSession {
	t.Helper()
	ctx := context.Background()
	_, sb, dir := localSandbox(t)
	p, err := OpenRelayPipe(ctx, sb, dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Close() })

	s := sdk.NewServer(&sdk.Implementation{Name: "kojo", Version: "1"}, nil)
	sdk.AddTool(s, &sdk.Tool{Name: "echo"}, func(_ context.Context, _ *sdk.CallToolRequest, in echoIn) (*sdk.CallToolResult, any, error) {
		return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: in.Text}}}, nil, nil
	})
	ss, err := s.Connect(ctx, p.Transport(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ss.Close() })

	// relay.sh leaves a cat running in the background; its own process
	// group lets the cleanup end it, as the CLI's end does in a sandbox.
	cmd := exec.Command("sh", filepath.Join(dir, "relay.sh"))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "cli", Version: "1"}, nil).Connect(ctx, &sdk.CommandTransport{Command: cmd}, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = cs.Close()
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
	})
	return cs
}

// rawRelay serves s over a relay pipe and opens out to write as relay.sh
// does. Nothing reads in until the test calls readIn, so until then every
// answer waits in open(2).
func rawRelay(t *testing.T, s *sdk.Server) (*Pipe, *sdk.ServerSession, string, *os.File) {
	t.Helper()
	return rawRelayVia(t, s, func(tr sdk.Transport) sdk.Transport { return tr })
}

// rawRelayVia is rawRelay with the session connected through via's wrapping
// of the pipe's transport.
func rawRelayVia(t *testing.T, s *sdk.Server, via func(sdk.Transport) sdk.Transport) (*Pipe, *sdk.ServerSession, string, *os.File) {
	t.Helper()
	ctx := context.Background()
	_, sb, dir := localSandbox(t)
	p, err := OpenRelayPipe(ctx, sb, dir)
	require.NoError(t, err)
	ss, err := s.Connect(ctx, via(p.Transport()), nil)
	require.NoError(t, err)
	// Cleanups run last first: out, then the pipe, then the session.
	t.Cleanup(func() { _ = ss.Close() })
	t.Cleanup(func() { _ = p.Close() })
	out, err := os.OpenFile(filepath.Join(dir, "out"), os.O_WRONLY, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = out.Close() })
	return p, ss, dir, out
}

// takenTransport counts in taken the far end's notifications that the
// connection has handed to the session: what kōjō has taken from the far
// end, as the connection's budget counts it. The far end's own count of its
// writes also holds what is on the way: in the FIFO, in the pipes and
// buffers of the cat that copies it, and in the Exec's stdout.
type takenTransport struct {
	sdk.Transport
	taken *atomic.Int64
}

func (t takenTransport) Connect(ctx context.Context) (sdk.Connection, error) {
	c, err := t.Transport.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return takenConn{c, t.taken}, nil
}

type takenConn struct {
	sdk.Connection
	taken *atomic.Int64
}

func (c takenConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	msg, err := c.Connection.Read(ctx)
	if req, ok := msg.(*jsonrpc.Request); ok && !req.IsCall() {
		c.taken.Add(1)
	}
	return msg, err
}

// readIn opens in as relay.sh does and returns the lines kōjō writes to it.
func readIn(t *testing.T, dir string) <-chan []byte {
	t.Helper()
	in, err := os.OpenFile(filepath.Join(dir, "in"), os.O_RDWR, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = in.Close() })
	ch := make(chan []byte)
	done := t.Context()
	go func() {
		sc := bufio.NewScanner(in)
		sc.Buffer(make([]byte, 0, 64<<10), 2*maxLine)
		for sc.Scan() {
			select {
			case ch <- slices.Clone(sc.Bytes()):
			case <-done.Done():
				return
			}
		}
	}()
	return ch
}

// send writes line to out as the far end, failing the test when kōjō has
// not taken it within 20 s. A write left blocked ends with the pipe, whose
// reading Exec is out's only reader.
func send(t *testing.T, out *os.File, line string) {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := io.WriteString(out, line+"\n")
		done <- err
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(20 * time.Second):
		require.FailNow(t, "kōjō stopped reading")
	}
}

type answer struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

func nextAnswer(t *testing.T, ch <-chan []byte) answer {
	t.Helper()
	select {
	case line := <-ch:
		var a answer
		require.NoError(t, json.Unmarshal(line, &a), "%.200s", line)
		return a
	case <-time.After(20 * time.Second):
		require.FailNow(t, "no answer")
		return answer{}
	}
}

// flood writes n copies of line to out, counting those written whole.
func flood(out *os.File, line string, n int) *atomic.Int64 {
	var written atomic.Int64
	go func() {
		for range n {
			if _, err := io.WriteString(out, line); err != nil {
				return
			}
			written.Add(1)
		}
	}()
	return &written
}

// stillAt waits until written stops moving for half a second, or reaches
// n, and returns it.
func stillAt(written *atomic.Int64, n int64) int64 {
	last := int64(-1)
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
		time.Sleep(500 * time.Millisecond)
		v := written.Load()
		if v == last || v == n {
			return v
		}
		last = v
	}
	return written.Load()
}

// heapPeak samples the heap until the returned function is called, and
// that function returns by how much it grew at most.
func heapPeak(t *testing.T) func() uint64 {
	t.Helper()
	var ms runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&ms)
	base := ms.HeapAlloc
	var peak atomic.Uint64
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		var ms runtime.MemStats
		for {
			runtime.ReadMemStats(&ms)
			if ms.HeapAlloc > base && ms.HeapAlloc-base > peak.Load() {
				peak.Store(ms.HeapAlloc - base)
			}
			select {
			case <-stop:
				return
			case <-tick.C:
			}
		}
	}()
	var once sync.Once
	end := func() uint64 {
		once.Do(func() { close(stop); <-stopped })
		return peak.Load()
	}
	t.Cleanup(func() { end() })
	return end
}

const initializeLine = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"cli","version":"1"}}}`

// reach waits until n is as ok wants, and fails with the count read after
// the wait, not one read before it.
func reach(t *testing.T, n *atomic.Int64, ok func(int64) bool, wait time.Duration, what string) {
	t.Helper()
	if !assert.Eventually(t, func() bool { return ok(n.Load()) }, wait, 5*time.Millisecond) {
		require.FailNowf(t, "not reached", "%d %s", n.Load(), what)
	}
}

// progressLine is a notification of about size bytes.
func progressLine(size int) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","method":"notifications/progress","params":{"progressToken":"t","progress":1,"message":%q}}`+"\n", strings.Repeat("x", size))
}

// A far end that leaves an answer unread and floods notifications behind
// it does not make kōjō hold them: jsonrpc2 answers initialize, and a call
// before it, in the one goroutine that also handles notifications.
func TestNotificationsBehindAnUnreadAnswerAreBounded(t *testing.T) {
	for _, tc := range []struct{ name, first, id string }{
		{"after initialize", initializeLine, "1"},
		{"after tools/list before initialize", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, dir, out := rawRelay(t, sdk.NewServer(&sdk.Implementation{Name: "kojo", Version: "1"}, nil))
			grew := heapPeak(t)
			send(t, out, tc.first)
			const n = 4000
			written := flood(out, progressLine(64<<10), n)
			// No handler waits on a write, so the session handles them while
			// the answer waits, and the far end gets all of them written.
			// That is waited for, not read off a count that stood still for
			// a while: on a loaded machine the flood pauses for longer than
			// any such while, and the test then read a count from the middle
			// of it. Were the notifications held up behind the unread
			// answer, the count would never get there.
			reach(t, written, func(v int64) bool { return v == n }, 120*time.Second,
				"of "+strconv.Itoa(n)+" notifications taken: they waited for the unread answer")
			peak := grew()
			t.Logf("%d notifications of 64 KiB taken; the heap grew by %d MiB at most", n, peak>>20)
			assert.Less(t, peak, uint64(128<<20), "the heap grew with the notifications")

			// Once in is read, the answer goes out and the session answers.
			in := readIn(t, dir)
			a := nextAnswer(t, in)
			assert.Equal(t, tc.id, string(a.ID))
			send(t, out, `{"jsonrpc":"2.0","id":2,"method":"ping"}`)
			a = nextAnswer(t, in)
			assert.Equal(t, "2", string(a.ID))
			assert.JSONEq(t, `{}`, string(a.Result))
		})
	}
}

// While kōjō's handler is busy, the far end's notifications stop being
// taken at the budget, the far end stops writing, and they are all handled
// once the handler is free again.
func TestNotificationsWaitingForAHandlerAreBounded(t *testing.T) {
	release := make(chan struct{})
	var handled, taken atomic.Int64
	s := sdk.NewServer(&sdk.Implementation{Name: "kojo", Version: "1"}, &sdk.ServerOptions{
		ProgressNotificationHandler: func(context.Context, *sdk.ProgressNotificationServerRequest) {
			<-release
			handled.Add(1)
		},
	})
	_, _, dir, out := rawRelayVia(t, s, func(tr sdk.Transport) sdk.Transport { return takenTransport{tr, &taken} })
	// A failed assertion must not leave the handler blocked: closing the
	// session waits for it.
	var unblock sync.Once
	t.Cleanup(func() { unblock.Do(func() { close(release) }) })
	line := progressLine(64 << 10)
	const n = 600
	written := flood(out, line, n)
	// No number here depends on scheduling.
	//
	// What kōjō takes is exact. A notification is charged its line, without
	// the newline, and requestOverhead, and nothing is released while the
	// handler is busy with the first one. So the connection hands the
	// session budget of them, however slowly the machine runs, and not one
	// more, however quickly.
	budget := int64(maxHeld / (len(line) - 1 + requestOverhead))
	// What the far end has written is that and what is on the way: the line
	// the connection has read and not admitted, and what the Exec's stdout,
	// the cat that copies out and the FIFO hold. The last three are the
	// system's, not kōjō's: 3 lines were on the way on macOS, 4 on Linux
	// with GNU cat and 19 on Ubuntu 26.04, whose cat (uutils) makes its
	// stdout a pipe of 1 MiB, where this test allowed 16 and failed. It
	// allows 4 MiB now. That the far end stops there, with 18 MiB of the
	// flood unwritten, is what shows that nothing on the way holds lines
	// without a bound.
	limit := budget + int64((4<<20)/len(line))
	reach(t, &taken, func(v int64) bool { return v >= budget }, 30*time.Second, "notifications taken, where the budget holds "+strconv.FormatInt(budget, 10))
	// Never only waits for something that cannot happen with the bound, so
	// a slow machine cannot fail it; without the bound the rest of the
	// flood is taken within the window. Waiting for the far end to stand
	// still instead, as this test once did, took half a second without
	// progress for the end of the flood: a loaded machine paused that long
	// and the test read a count taken in the middle of it.
	if !assert.Never(t, func() bool { return taken.Load() > budget || written.Load() > limit }, 2*time.Second, 5*time.Millisecond) {
		require.FailNowf(t, "taken past the budget", "kōjō took %d notifications, where the budget holds %d, and the far end wrote %d, where at most %d fit",
			taken.Load(), budget, written.Load(), limit)
	}
	t.Logf("of %d notifications of 64 KiB, kōjō took %d while the handler was busy (budget: %d) and the far end wrote %d (at most %d)",
		n, taken.Load(), budget, written.Load(), limit)

	unblock.Do(func() { close(release) })
	reach(t, written, func(v int64) bool { return v == n }, 60*time.Second, "of the far end's "+strconv.Itoa(n)+" writes done: it was not let go on")
	reach(t, &handled, func(v int64) bool { return v == n }, 60*time.Second, "notifications handled, of "+strconv.Itoa(n))
	// What confirmed them never reaches the far end: the first answer it
	// reads is its own call's.
	in := readIn(t, dir)
	send(t, out, `{"jsonrpc":"2.0","id":9,"method":"ping"}`)
	assert.Equal(t, "9", string(nextAnswer(t, in).ID))
}

// A far end that sends calls whose IDs look like kōjō's own probes, the
// ones its probes will have next and the one in flight, does not stall the
// pipe: each is answered once, and what follows it too.
func TestCallsWithProbeIDsAreAnswered(t *testing.T) {
	release := make(chan struct{})
	var handled, taken atomic.Int64
	s := sdk.NewServer(&sdk.Implementation{Name: "kojo", Version: "1"}, &sdk.ServerOptions{
		ProgressNotificationHandler: func(context.Context, *sdk.ProgressNotificationServerRequest) {
			<-release
			handled.Add(1)
		},
	})
	_, _, dir, out := rawRelayVia(t, s, func(tr sdk.Transport) sdk.Transport { return takenTransport{tr, &taken} })
	var unblock sync.Once
	t.Cleanup(func() { unblock.Do(func() { close(release) }) })
	in := readIn(t, dir)

	// The handler is busy with the first notification, so the probe sent
	// once 1 MiB of them wait stays in flight while the far end sends calls.
	const notifications, calls = 40, 4
	flood(out, progressLine(64<<10), notifications)
	// kōjō has read each of them once this returns; the 17th was not read
	// until probe 1 was in the session's queue, behind the first 16. The far
	// end's count of its own writes does not say as much: on Ubuntu 26.04,
	// whose cat keeps up to 1 MiB in its stdout, the far end had written
	// all 40 when kōjō had taken 22 to 26 of them, and the calls, written
	// then, met the probe in flight in 11 runs of 30.
	reach(t, &taken, func(v int64) bool { return v == notifications }, 30*time.Second, "notifications taken, of "+strconv.Itoa(notifications))
	var lines strings.Builder
	for i := range calls {
		fmt.Fprintf(&lines, `{"jsonrpc":"2.0","id":%q,"method":"ping"}`+"\n", probePrefix+strconv.Itoa(i+1))
	}
	lines.WriteString(`{"jsonrpc":"2.0","id":"last","method":"ping"}` + "\n")
	writeDone := make(chan error, 1)
	go func() {
		_, err := io.WriteString(out, lines.String())
		writeDone <- err
	}()
	// The calls are in the FIFO before the handler is let go, with nothing
	// ahead of them, so they meet the probe in flight (in 30 runs of 30, on
	// macOS and on Linux: the session has 40 notifications to get through
	// before it answers the probe). They are a few hundred bytes, which the
	// FIFO takes whether or not kōjō reads on.
	select {
	case err := <-writeDone:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		require.Fail(t, "the far end's calls were not written")
	}
	unblock.Do(func() { close(release) })

	want := []string{`"last"`}
	for i := range calls {
		want = append(want, strconv.Quote(probePrefix+strconv.Itoa(i+1)))
	}
	var got []string
	for range want {
		a := nextAnswer(t, in)
		assert.JSONEq(t, `{}`, string(a.Result))
		got = append(got, string(a.ID))
	}
	assert.ElementsMatch(t, want, got, "every call answered once")
	reach(t, &handled, func(v int64) bool { return v == notifications }, 20*time.Second, "notifications handled, of "+strconv.Itoa(notifications))
}

// A probe's ID is never the ID of the call whose arrival made kōjō send it:
// the answer to a probe is kept from the far end, so the call's own answer
// would be mistaken for it.
func TestAProbeDoesNotTakeTheIDOfTheCallThatWaitsForIt(t *testing.T) {
	next, err := jsonrpc.MakeID(probePrefix + "1")
	require.NoError(t, err)
	c := &pipeConn{changed: make(chan struct{}), ids: map[jsonrpc.ID]int{}}
	// A notification fills the budget, so the call that follows waits.
	probe, wait := c.admit(&jsonrpc.Request{Method: "notifications/progress"}, maxHeld)
	require.Nil(t, probe)
	require.Nil(t, wait)

	call := &jsonrpc.Request{ID: next, Method: "ping"}
	probe, wait = c.admit(call, 100)
	require.NotNil(t, probe, "a probe goes first, to learn that the notification was handled")
	assert.Nil(t, wait)
	assert.NotEqual(t, next, probe.ID, "the probe took the ID of the call that waits")
	want, err := jsonrpc.MakeID(probePrefix + "2")
	require.NoError(t, err)
	assert.Equal(t, want, probe.ID)

	// And an ID a call in flight has is skipped too.
	c = &pipeConn{changed: make(chan struct{}), ids: map[jsonrpc.ID]int{}}
	_, wait = c.admit(&jsonrpc.Request{ID: next, Method: "ping"}, 100)
	require.Nil(t, wait)
	_, wait = c.admit(&jsonrpc.Request{Method: "notifications/progress"}, 100)
	require.Nil(t, wait)
	probe = c.probeAfter(1)
	require.NotNil(t, probe)
	assert.Equal(t, want, probe.ID)
}

// Large calls count against the same budget: a far end that leaves the
// answers unread gets a few of them taken, not one line's worth per call.
func TestLargeCallsAreBounded(t *testing.T) {
	_, _, dir, out := rawRelay(t, sdk.NewServer(&sdk.Implementation{Name: "kojo", Version: "1"}, nil))
	// Each call's line just fits a relay's bound.
	const calls, size = maxPendingCalls, relayMaxLine - 1<<10
	pad := strings.Repeat("x", size)
	var written atomic.Int64
	go func() {
		for i := range calls {
			if _, err := fmt.Fprintf(out, `{"jsonrpc":"2.0","id":%d,"method":"ping","params":{"_meta":{"pad":%q}}}`+"\n", i+1, pad); err != nil {
				return
			}
			written.Add(1)
		}
	}()
	taken := stillAt(&written, calls)
	limit := int64(maxHeld/size) + 3
	t.Logf("%d of %d calls of 4 MiB taken with their answers unread (budget: %d)", taken, calls, limit)
	assert.LessOrEqual(t, taken, limit, "calls taken past the budget")

	in := readIn(t, dir)
	var ids []string
	for range calls {
		a := nextAnswer(t, in)
		assert.JSONEq(t, `{}`, string(a.Result))
		ids = append(ids, string(a.ID))
	}
	slices.Sort(ids)
	assert.Len(t, slices.Compact(ids), calls, "every call answered once")
}

// A call reusing the ID of one still unanswered waits for that answer
// instead of being dropped by jsonrpc2, so it is answered, and its place
// in the budget comes back.
func TestCallReusingAnIDInFlightIsAnswered(t *testing.T) {
	s := sdk.NewServer(&sdk.Implementation{Name: "kojo", Version: "1"}, nil)
	release := make(chan struct{})
	sdk.AddTool(s, &sdk.Tool{Name: "slow"}, func(context.Context, *sdk.CallToolRequest, none) (*sdk.CallToolResult, any, error) {
		<-release
		return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "done"}}}, nil, nil
	})
	_, _, dir, out := rawRelay(t, s)
	in := readIn(t, dir)
	send(t, out, initializeLine)
	assert.Equal(t, "1", string(nextAnswer(t, in).ID))
	send(t, out, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	for round := range maxPendingCalls + 1 {
		send(t, out, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"slow","arguments":{}}}`, 100+round))
		send(t, out, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"ping"}`, 100+round))
	}
	time.Sleep(200 * time.Millisecond)
	close(release)
	got := map[string][]string{}
	for range 2 * (maxPendingCalls + 1) {
		a := nextAnswer(t, in)
		kind := "ping"
		if strings.Contains(string(a.Result), "done") {
			kind = "tool"
		}
		got[string(a.ID)] = append(got[string(a.ID)], kind)
	}
	for round := range maxPendingCalls + 1 {
		assert.Equal(t, []string{"tool", "ping"}, got[strconv.Itoa(100+round)], "answers to id %d", 100+round)
	}
}

// Closing the pipe is the end of the stream, not an error the session
// reports.
func TestSessionWaitAfterThePipeClosesIsNil(t *testing.T) {
	p, ss, dir, out := rawRelay(t, sdk.NewServer(&sdk.Implementation{Name: "kojo", Version: "1"}, nil))
	in := readIn(t, dir)
	send(t, out, `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	assert.Equal(t, "1", string(nextAnswer(t, in).ID))
	require.NoError(t, p.Close())
	waited := make(chan error, 1)
	go func() { waited <- ss.Wait() }()
	select {
	case err := <-waited:
		assert.NoError(t, err)
	case <-time.After(10 * time.Second):
		assert.Fail(t, "the session did not end")
	}
}

// A write of kōjō's own that fails, with its context still live, ends the
// pipe: jsonrpc2 takes no more work on a broken stream, so a call of kōjō's
// that went out before it fails at once instead of waiting for an answer
// that may never be read.
func TestAFailedWriteEndsThePipe(t *testing.T) {
	p, ss, dir, _ := rawRelay(t, sdk.NewServer(&sdk.Implementation{Name: "kojo", Version: "1"}, nil))
	p.SetWriteTimeout(300 * time.Millisecond)
	in, err := os.OpenFile(filepath.Join(dir, "in"), os.O_RDWR, 0)
	require.NoError(t, err)
	first := make(chan error, 1)
	go func() { first <- ss.Ping(context.Background(), nil) }()
	line, err := bufio.NewReader(in).ReadString('\n')
	require.NoError(t, err)
	assert.Contains(t, line, `"ping"`)
	// Nobody reads in any more: the next write waits in open(2) and fails.
	require.NoError(t, in.Close())
	require.Error(t, ss.Ping(context.Background(), nil))
	select {
	case err := <-first:
		assert.ErrorContains(t, err, "a write failed")
	case <-time.After(10 * time.Second):
		assert.Fail(t, "kōjō's first call still waits")
	}
}
