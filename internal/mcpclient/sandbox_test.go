//go:build unix

package mcpclient

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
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
	assert.ElementsMatch(t, []string{"echo", "env", "fail"}, names)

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
				return []string{"sh", "-c", `exec 3<>"$1/in"; shift; exec "$@" <&3`, "sh", dir, fakeagent, "mcp-server"}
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
		// The server runs in the background until the file stop exists.
		script := `"$0" mcp-server <&0 & pid=$!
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
