package mcpclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/xavidop/kojo/internal/sandbox"
)

// MCP's stdio transport carries one JSON-RPC message per line. A Pipe
// carries those lines between kōjō and a process in a sandbox using only
// what every driver offers (docs/design.md §17.10): one long Exec whose
// stdout streams brings the far end's lines, and each line to the far end is
// one short Exec that appends it to a FIFO, <dir>/in, with the line on the
// Exec's stdin. The far end holds in open read-write, so it never reads
// end-of-file between two writes, and opening in to write does not block
// while the far end lives.
//
// Scripts take the directory and the command as positional parameters:
// nothing a model or a server wrote ever becomes shell syntax.
const (
	// serverSetup and relaySetup make fresh FIFOs, readable by their owner
	// only. relaySetup also writes relay.sh from its stdin.
	serverSetup = `mkdir -p -m 700 "$1" && rm -f "$1/in" && mkfifo -m 600 "$1/in"`
	relaySetup  = `mkdir -p -m 700 "$1" && rm -f "$1/in" "$1/out" "$1/relay.sh" && mkfifo -m 600 "$1/in" "$1/out" && cat >"$1/relay.sh" && chmod 700 "$1/relay.sh"`
	// serverScript runs a command with in as its stdin, held read-write.
	serverScript = `exec 3<>"$1/in"; shift; exec "$@" <&3`
	// writeScript appends its stdin, one line, to in.
	writeScript = `cat >>"$1/in"`
)

// relayScript is what a coding-agent CLI starts as its stdio MCP server
// named kojo. It copies the CLI's requests into out, which kōjō reads, and
// kōjō's answers from in to the CLI.
const relayScript = `#!/bin/sh
d=$(dirname "$0")
exec 3<>"$d/in"
cat <&3 &
exec cat >"$d/out"
`

const (
	// maxLine bounds one line from the far end, as the SDK's stdio
	// transport bounds a frame. A longer line ends the pipe.
	maxLine = sdk.DefaultMaxLineLength
	// longExecTimeout bounds the reading Exec. A pipe lives until Close or
	// until the far end exits; the sandbox's TTL ends it sooner.
	longExecTimeout = 24 * time.Hour
	// closeTimeout bounds the opening's setup Exec, and in Close both the
	// wait for the Execs it cancelled and the removal of the files.
	closeTimeout = 30 * time.Second
	// stderrTail is how much of the far end's stderr an error quotes.
	stderrTail = 2048
	// smallOutput caps what the driver keeps of the output of the Execs
	// whose output is not read from the result.
	smallOutput = 4096
	// maxPendingCalls bounds the far end's calls that kōjō has read and not
	// yet answered. jsonrpc2 queues every call it reads, and each answer
	// waits for the pipe's one write slot with no deadline of its own, so
	// without a bound any process in the sandbox that can write to the pipe
	// could make kōjō hold a goroutine and a pending answer for each line,
	// without limit. At the bound Read stops reading, the reading Exec stops
	// copying, and the far end blocks on its own stdout. A CLI runs a
	// handful of tool calls at once and a command server rarely calls its
	// client, so 16 leaves room for both while it keeps at most 16 answers
	// (and their requests, up to maxLine each) in memory.
	maxPendingCalls = 16
)

var errClosed = errors.New("mcp pipe: closed")

// Pipe is a line channel to a process in a sandbox: lines arrive through
// one long Exec whose stdout streams, and go out through short Execs
// appending to a FIFO the far end holds open read-write.
type Pipe struct {
	sb    sandbox.Sandbox
	dir   string
	files []string        // removed by Close
	bg    context.Context // the opening context's values, for Close

	lines  chan []byte
	out    *lineWriter
	stderr tailWriter
	cancel context.CancelFunc // ends the long Exec
	done   chan struct{}      // closed once the long Exec has returned and lines is closed
	// end is done, with the reason as its cause, once the far end has ended
	// or the pipe is closed, whichever came first.
	end    context.Context
	endNow context.CancelCauseFunc

	writeTimeout atomic.Int64 // nanoseconds; see SetWriteTimeout
	// sem is held by the one write in flight, and by Close.
	sem chan struct{}
	// broken is why no line can be written any more; guarded by sem.
	broken error

	closed    chan struct{}
	closeOnce sync.Once
	closeErr  error
	connected atomic.Bool
}

// OpenServerPipe runs command in the sandbox with <dir>/in as its stdin and
// its stdout streaming to Lines: the pipe of an MCP server started with a
// command. env is the command's extra environment. ctx bounds the opening
// only; the command runs until Close or until it exits.
func OpenServerPipe(ctx context.Context, sb sandbox.Sandbox, dir string, command []string, env map[string]string) (*Pipe, error) {
	if len(command) == 0 || command[0] == "" {
		return nil, errors.New("mcp pipe: no command")
	}
	p, err := newPipe(ctx, sb, dir, serverSetup, "", "in")
	if err != nil {
		return nil, err
	}
	argv := append([]string{"sh", "-c", serverScript, "sh", p.dir}, command...)
	p.start(ctx, sandbox.ExecRequest{Command: argv, Env: maps.Clone(env)})
	return p, nil
}

// OpenRelayPipe makes the FIFOs in and out and the script relay.sh in dir,
// and reads out until Close: the pipe of kōjō's own server for a CLI, which
// starts relay.sh as its stdio server. ctx bounds the opening only.
//
// Until the CLI has started relay.sh, nothing reads in: a write blocks in
// open(2) until its deadline, then fails and breaks the pipe like any failed
// write, which ends the session served over it. So the server must send
// nothing before the CLI's first request: no keepalive pings, and no
// list-changed notifications from tools added after it connected.
func OpenRelayPipe(ctx context.Context, sb sandbox.Sandbox, dir string) (*Pipe, error) {
	p, err := newPipe(ctx, sb, dir, relaySetup, relayScript, "in", "out", "relay.sh")
	if err != nil {
		return nil, err
	}
	p.start(ctx, sandbox.ExecRequest{Command: []string{"cat", path.Join(p.dir, "out")}})
	return p, nil
}

func newPipe(ctx context.Context, sb sandbox.Sandbox, dir, setup, stdin string, files ...string) (*Pipe, error) {
	if !path.IsAbs(dir) {
		return nil, fmt.Errorf("mcp pipe: directory %q is not absolute", dir)
	}
	dir = path.Clean(dir)
	req := sandbox.ExecRequest{Command: []string{"sh", "-c", setup, "sh", dir}, Timeout: closeTimeout, MaxOutput: smallOutput}
	if stdin != "" {
		req.Stdin = strings.NewReader(stdin)
	}
	res, err := sb.Exec(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("mcp pipe: make the FIFOs in %s: %w", dir, err)
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("mcp pipe: make the FIFOs in %s: exit code %d: %s", dir, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	p := &Pipe{
		sb:     sb,
		dir:    dir,
		bg:     context.WithoutCancel(ctx),
		lines:  make(chan []byte),
		done:   make(chan struct{}),
		sem:    make(chan struct{}, 1),
		closed: make(chan struct{}),
	}
	p.writeTimeout.Store(int64(defaultTimeout))
	for _, f := range files {
		p.files = append(p.files, path.Join(dir, f))
	}
	p.end, p.endNow = context.WithCancelCause(context.Background())
	p.out = &lineWriter{p: p}
	return p, nil
}

// start runs the long Exec in the background. Its context is the opening
// context without its cancellation, so the Exec ends at Close, not when the
// opening's deadline passes.
func (p *Pipe) start(ctx context.Context, req sandbox.ExecRequest) {
	lctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	p.cancel = cancel
	req.Stdout, req.Stderr = p.out, &p.stderr
	req.Timeout, req.MaxOutput = longExecTimeout, smallOutput
	go p.run(lctx, req)
}

func (p *Pipe) run(ctx context.Context, req sandbox.ExecRequest) {
	res, err := p.sb.Exec(ctx, req)
	p.out.finish()
	// The first reason wins: Close, or a line too long, may have come first.
	switch {
	case err != nil:
		p.endNow(fmt.Errorf("mcp pipe: the process in the sandbox could not run: %w", err))
	case res.TimedOut:
		p.endNow(fmt.Errorf("mcp pipe: the process in the sandbox was stopped after %s", longExecTimeout))
	default:
		p.endNow(&exitError{code: res.ExitCode, stderr: p.stderr.String()})
	}
	close(p.lines)
	close(p.done)
}

// Lines returns the far end's lines, in order and without their newline.
// It is closed once the long Exec has returned: the far end exited, or the
// pipe was closed. Do not read it from a pipe whose Transport is connected.
func (p *Pipe) Lines() <-chan []byte { return p.lines }

// Write sends one line, which must not hold a newline, to the far end. Writes
// are serialized, so a line of any length arrives whole. A write that has not
// finished by ctx's deadline, or by the pipe's own timeout (SetWriteTimeout),
// fails; it fails at once when the far end has ended, with the end of its
// stderr. A write that failed may have left part of its line in the FIFO, so
// every later write fails too.
func (p *Pipe) Write(ctx context.Context, line []byte) error {
	if bytes.IndexByte(line, '\n') >= 0 {
		return errors.New("mcp pipe: a line may not hold a newline")
	}
	select {
	case p.sem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-p.closed:
		// errClosed, or why the far end ended when that came first.
		return context.Cause(p.end)
	}
	defer func() { <-p.sem }()
	if err := p.writeErr(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	timeout := time.Duration(p.writeTimeout.Load())
	wctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// The far end ending, or Close, ends a write blocked in opening in.
	stop := context.AfterFunc(p.end, cancel)
	defer stop()
	res, err := p.sb.Exec(wctx, sandbox.ExecRequest{
		Command:   []string{"sh", "-c", writeScript, "sh", p.dir},
		Stdin:     io.MultiReader(bytes.NewReader(line), strings.NewReader("\n")),
		Timeout:   timeout,
		MaxOutput: smallOutput,
	})
	if err == nil && res.ExitCode == 0 {
		return nil
	}
	if p.end.Err() != nil {
		return context.Cause(p.end)
	}
	switch {
	case err != nil:
		p.broken = fmt.Errorf("mcp pipe: a write failed, and part of its line may be in the FIFO: %w", err)
	default:
		p.broken = fmt.Errorf("mcp pipe: a write failed with exit code %d, and part of its line may be in the FIFO: %s",
			res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return p.broken
}

// SetWriteTimeout sets how long one write may take whatever its context
// says; zero or less restores the default, 60s. It is the only bound on the
// answers of a server over the pipe, which jsonrpc2 writes with a context
// that never ends.
func (p *Pipe) SetWriteTimeout(d time.Duration) {
	if d <= 0 {
		d = defaultTimeout
	}
	p.writeTimeout.Store(int64(d))
}

// writeErr is why no write can start: the pipe is closed, the far end has
// ended, or an earlier write broke the stream. The caller holds sem.
func (p *Pipe) writeErr() error {
	if p.end.Err() != nil {
		return context.Cause(p.end)
	}
	return p.broken
}

// Close ends the long Exec, waits for it and for a write in flight to
// return, and removes the pipe's files. It is safe to call more than once.
func (p *Pipe) Close() error {
	p.closeOnce.Do(func() { p.closeErr = p.close() })
	return p.closeErr
}

func (p *Pipe) close() error {
	p.endNow(errClosed)
	close(p.closed)
	p.cancel()

	var errs []error
	wait, stop := context.WithTimeout(context.Background(), closeTimeout)
	defer stop()
	select {
	case <-p.done:
	case <-wait.Done():
		errs = append(errs, errors.New("mcp pipe: the reading Exec did not return after it was cancelled"))
	}
	// Taken for good: no write starts after this.
	select {
	case p.sem <- struct{}{}:
	case <-wait.Done():
		errs = append(errs, errors.New("mcp pipe: a write did not return after it was cancelled"))
	}

	ctx, cancel := context.WithTimeout(p.bg, closeTimeout)
	defer cancel()
	res, err := p.sb.Exec(ctx, sandbox.ExecRequest{
		Command:   append([]string{"rm", "-f", "--"}, p.files...),
		Timeout:   closeTimeout,
		MaxOutput: smallOutput,
	})
	switch {
	case errors.Is(err, sandbox.ErrNotFound):
		// The sandbox is gone, and its files with it.
	case err != nil:
		errs = append(errs, fmt.Errorf("mcp pipe: remove the FIFOs: %w", err))
	case res.ExitCode != 0:
		errs = append(errs, fmt.Errorf("mcp pipe: remove the FIFOs: exit code %d: %s", res.ExitCode, strings.TrimSpace(res.Stderr)))
	}
	return errors.Join(errs...)
}

// exitError says the far end exited. It wraps io.EOF: the stream ended.
type exitError struct {
	code   int
	stderr string
}

func (e *exitError) Error() string {
	msg := fmt.Sprintf("mcp pipe: the process in the sandbox exited with code %d", e.code)
	if e.stderr != "" {
		msg += ": " + e.stderr
	}
	return msg
}

func (e *exitError) Unwrap() error { return io.EOF }

// lineWriter is the long Exec's stdout. It cuts the stream into lines and
// hands each to Lines, waiting for the reader, so a slow reader slows the
// far end instead of filling memory.
type lineWriter struct {
	p *Pipe

	mu       sync.Mutex
	buf      []byte
	finished bool
}

func (w *lineWriter) Write(b []byte) (int, error) {
	n := len(b)
	w.mu.Lock()
	defer w.mu.Unlock()
	for len(b) > 0 && !w.finished {
		i := bytes.IndexByte(b, '\n')
		chunk := b
		if i >= 0 {
			chunk = b[:i]
		}
		if len(w.buf)+len(chunk) > maxLine {
			w.finished, w.buf = true, nil
			w.p.endNow(fmt.Errorf("mcp pipe: the process in the sandbox wrote a line longer than %d bytes", maxLine))
			w.p.cancel()
			break
		}
		w.buf = append(w.buf, chunk...)
		if i < 0 {
			break
		}
		b = b[i+1:]
		line := w.buf
		w.buf = nil
		w.send(line)
	}
	// Never an error: the driver keeps copying, and the far end is not
	// failed for kōjō's side closing.
	return n, nil
}

// send hands a line to Lines, unless it is blank or the pipe closes first.
func (w *lineWriter) send(line []byte) {
	if len(bytes.TrimSpace(line)) == 0 {
		return
	}
	select {
	case w.p.lines <- line:
	case <-w.p.closed:
		w.finished = true
	}
}

// finish hands over a last line that had no newline, and drops anything
// written after it.
func (w *lineWriter) finish() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.finished && len(w.buf) > 0 {
		w.send(w.buf)
	}
	w.finished, w.buf = true, nil
}

// tailWriter keeps the last stderrTail bytes written to it.
type tailWriter struct {
	mu  sync.Mutex
	buf []byte
}

func (w *tailWriter) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(b) >= stderrTail {
		w.buf = append(w.buf[:0], b[len(b)-stderrTail:]...)
		return len(b), nil
	}
	if over := len(w.buf) + len(b) - stderrTail; over > 0 {
		w.buf = append(w.buf[:0], w.buf[over:]...)
	}
	w.buf = append(w.buf, b...)
	return len(b), nil
}

// String is the tail, cut to whole characters and trimmed.
func (w *tailWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	b := w.buf
	for len(b) > 0 && !utf8.RuneStart(b[0]) {
		b = b[1:]
	}
	return strings.TrimSpace(strings.ToValidUTF8(string(b), ""))
}

// Transport is JSON-RPC over the pipe, for an sdk.Client or an sdk.Server.
// It connects once. The connection owns the pipe: closing it closes the
// pipe. Reading Lines as well is not allowed.
//
// To end a session, close the pipe before the session: the session's Close
// waits for the answers it is writing, and only the pipe's Close or their
// write timeout ends a write the far end does not read.
func (p *Pipe) Transport() sdk.Transport { return pipeTransport{p} }

type pipeTransport struct{ p *Pipe }

func (t pipeTransport) Connect(context.Context) (sdk.Connection, error) {
	if !t.p.connected.CompareAndSwap(false, true) {
		return nil, errors.New("mcp pipe: already connected")
	}
	return &pipeConn{p: t.p, closed: make(chan struct{}), calls: make(chan struct{}, maxPendingCalls)}, nil
}

type pipeConn struct {
	p      *Pipe
	closed chan struct{}
	once   sync.Once
	// calls holds one token per call from the far end that Read returned
	// and Write has not answered yet (maxPendingCalls).
	calls chan struct{}
}

// Read returns the next message. A call from the far end waits while
// maxPendingCalls of its calls are unanswered; notifications and responses
// to kōjō's own calls do not count, and one that comes next is never held
// back. A handler that waited for the far end while answering a call could
// deadlock against the bound; kōjō's handlers do not.
//
// When the far end has ended, its error wraps io.EOF for an exit, so calls
// in flight fail with the end of the far end's stderr instead of waiting.
func (c *pipeConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	var line []byte
	select {
	case l, ok := <-c.p.lines:
		if !ok {
			return nil, context.Cause(c.p.end)
		}
		line = l
	case <-c.closed:
		return nil, io.EOF
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	msg, err := jsonrpc.DecodeMessage(line)
	if err != nil {
		return nil, fmt.Errorf("mcp pipe: a line from the sandbox is not a JSON-RPC message: %w", err)
	}
	if req, ok := msg.(*jsonrpc.Request); ok && req.IsCall() {
		select {
		case c.calls <- struct{}{}:
		case <-c.closed:
			return nil, io.EOF
		case <-c.p.end.Done():
			return nil, context.Cause(c.p.end)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return msg, nil
}

// Write sends msg. A response frees its call's place among the unanswered
// ones once it is written, or has failed: the count stays bounded by the
// answers actually waiting, not by the calls read.
func (c *pipeConn) Write(ctx context.Context, msg jsonrpc.Message) error {
	if _, ok := msg.(*jsonrpc.Response); ok {
		defer func() {
			select {
			case <-c.calls:
			default:
			}
		}()
	}
	data, err := jsonrpc.EncodeMessage(msg)
	if err != nil {
		return fmt.Errorf("mcp pipe: encode a message: %w", err)
	}
	return c.p.Write(ctx, data)
}

func (c *pipeConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.p.Close()
}

func (c *pipeConn) SessionID() string { return "" }
