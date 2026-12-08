package mcpclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"strconv"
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
	// serverScript runs a command with in as its stdin, held read-write,
	// in the pipe's directory: not the workspace, whose files (.npmrc,
	// node_modules/.bin, .env) must not shape a third-party server, and
	// where what the server writes would join the session's change. A cd
	// rather than ExecRequest.Dir, which the fake local driver maps into its
	// sandbox directory although $HOME there is already a host path.
	serverScript = `cd "$1" || exit 1; exec 3<>"$1/in"; shift; exec "$@" <&3`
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
	// maxLine bounds one line from a server's far end, as the SDK's stdio
	// transport bounds a frame. A longer line ends the pipe.
	maxLine = sdk.DefaultMaxLineLength
	// relayMaxLine bounds one line from a relay's far end instead: any
	// process in the sandbox can write to out, and the SDK's decoding of a
	// line can take many times its size (a call's _meta of 15 MiB of
	// empty objects held about 431 MiB). kōjō's tools and the MCP tools it
	// passes on take far smaller arguments.
	relayMaxLine = 4 << 20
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
	// yet answered: the handler goroutines jsonrpc2 runs for them, and the
	// answers waiting to be written, which kōjō makes and the byte budget
	// does not count. A CLI runs a handful of tool calls at once and a
	// command server rarely calls its client, so 16 leaves room for both.
	maxPendingCalls = 16
	// maxHeld bounds the bytes of the far end's requests that kōjō has read
	// and not yet released (see Transport). It is 16 MiB, maxLine: one
	// maximal line of a server's far end, and three maximal lines of a
	// relay's (relayMaxLine, 4 MiB; a fourth does not fit, since each is
	// charged requestOverhead on top). A request is always taken when kōjō
	// holds nothing else, so a single call as large as a line still goes
	// through, and smaller requests, which is nearly all of them, rarely
	// wait on each other. Lower, moderately large tool arguments would queue
	// behind one another; higher, each pipe could hold more for a far end
	// that does not read its answers.
	maxHeld = maxLine
	// requestOverhead is charged for each request on top of its line: what
	// jsonrpc2 allocates per request it queues (the decoded message, its
	// context, its place in the queue). It bounds the count of small
	// requests as maxHeld bounds their bytes: at most 16,384 at once.
	requestOverhead = 1 << 10
	// probeAfter is how many bytes of the far end's notifications may wait
	// unconfirmed before Read sends a probe to confirm them.
	probeAfter = 1 << 20
	// probePrefix starts the IDs of the probes, so a log shows what they are.
	probePrefix = "kojo-pipe-probe-"
)

// errClosed is the end of a pipe kōjō closed. Like an exit, it wraps io.EOF:
// for a session over the pipe it is the end of the stream, not an error.
var errClosed error = closedError{}

type closedError struct{}

func (closedError) Error() string { return "mcp pipe: closed" }
func (closedError) Unwrap() error { return io.EOF }

// Pipe is a line channel to a process in a sandbox: lines arrive through
// one long Exec whose stdout streams, and go out through short Execs
// appending to a FIFO the far end holds open read-write.
type Pipe struct {
	sb    sandbox.Sandbox
	dir   string
	files []string        // removed by Close
	bg    context.Context // the opening context's values, for Close
	// maxLine bounds one line from the far end: maxLine, or relayMaxLine
	// for a relay.
	maxLine int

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
// starts relay.sh as its stdio server. ctx bounds the opening only. Its
// lines are bounded at relayMaxLine, not maxLine.
//
// Until the CLI has started relay.sh, nothing reads in: a write blocks in
// open(2) until its deadline, then fails, which ends the pipe and the
// session served over it. So the server must send nothing before the CLI's
// first request: no keepalive pings, and no list-changed notifications from
// tools added after it connected.
func OpenRelayPipe(ctx context.Context, sb sandbox.Sandbox, dir string) (*Pipe, error) {
	p, err := newPipe(ctx, sb, dir, relaySetup, relayScript, "in", "out", "relay.sh")
	if err != nil {
		return nil, err
	}
	p.maxLine = relayMaxLine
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
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = path.Join(dir, f)
	}
	res, err := sb.Exec(ctx, req)
	if err == nil && res.ExitCode != 0 {
		err = fmt.Errorf("exit code %d: %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	if err != nil {
		// The setup may have stopped after it made some of the files, and
		// nobody will hold a Pipe to Close: they are removed here, as well
		// as that can be done (the opening's context may be over).
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
		defer cancel()
		_, _ = sb.Exec(rctx, sandbox.ExecRequest{Command: append([]string{"rm", "-f", "--"}, paths...), Timeout: closeTimeout, MaxOutput: smallOutput})
		return nil, fmt.Errorf("mcp pipe: make the FIFOs in %s: %w", dir, err)
	}
	p := &Pipe{
		sb:      sb,
		dir:     dir,
		bg:      context.WithoutCancel(ctx),
		maxLine: maxLine,
		lines:   make(chan []byte),
		done:    make(chan struct{}),
		sem:     make(chan struct{}, 1),
		closed:  make(chan struct{}),
	}
	p.writeTimeout.Store(int64(defaultTimeout))
	p.files = paths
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
		if len(w.buf)+len(chunk) > w.p.maxLine {
			w.finished, w.buf = true, nil
			w.p.endNow(fmt.Errorf("mcp pipe: the process in the sandbox wrote a line longer than %d bytes", w.p.maxLine))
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
// The far end cannot make kōjō read more from it than a bound: the bytes of
// its requests that kōjō has read and not yet dealt with (maxHeld, 16 MiB,
// with requestOverhead charged for each: one maximal line of a server's far
// end, three of a relay's), and its calls not yet answered
// (maxPendingCalls). The bound counts the bytes of the lines, not the
// memory they decode to: the session decodes a request's parameters into Go
// values, which for a line made of many small JSON values (an array of
// empty objects) take many times the line's bytes. At the bound the connection reads nothing
// more, so the reading Exec stops copying and the far end blocks on its own
// output, until kōjō has dealt with what it holds: a call is dealt with once
// its answer is written, a notification once the session has handled it.
// A request is always taken when kōjō holds nothing else, so one call as
// large as a line works.
//
// So a handler of the session must not wait for the far end: not for the
// answer to a call of its own, nor for anything else the far end sends,
// which may be waiting behind the bound for that very handler. The session
// handles notifications one at a time in the order they came, and the
// bound counts them until they are handled, so a slow notification handler
// holds up the far end's later messages, answers to kōjō's own calls among
// them. kōjō's handlers do not wait.
//
// Answers go out from a goroutine of the connection, so no handler, and not
// the session's handling of notifications, waits on a write. An answer the
// far end leaves unread past the pipe's write timeout (SetWriteTimeout) ends
// the pipe: the far end would wait for it forever.
//
// To learn that the session has handled the far end's notifications, the
// connection now and then hands the session a ping of its own, with an ID
// that starts kojo-pipe-probe-, and keeps the answer: the session handles
// requests in order, so once the ping is answered every notification before
// it has been handled. Receiving middleware sees these pings.
//
// To end a session, close the pipe before the session: the session's Close
// waits for kōjō's calls in flight and for its handlers, and for a far end
// that has stopped only the pipe's end ends them.
func (p *Pipe) Transport() sdk.Transport { return pipeTransport{p} }

type pipeTransport struct{ p *Pipe }

func (t pipeTransport) Connect(context.Context) (sdk.Connection, error) {
	if !t.p.connected.CompareAndSwap(false, true) {
		return nil, errors.New("mcp pipe: already connected")
	}
	c := &pipeConn{
		p:       t.p,
		closed:  make(chan struct{}),
		changed: make(chan struct{}),
		ids:     make(map[jsonrpc.ID]int),
		wake:    make(chan struct{}, 1),
	}
	go c.writeAnswers()
	return c, nil
}

// fail ends the pipe with err, unless it has ended already.
func (p *Pipe) fail(err error) {
	p.endNow(err)
	p.cancel()
}

// pipeConn is the connection of Transport. Its budget is what Transport's
// doc describes: held counts the bytes of the far end's requests that Read
// returned and that are not yet released, calls its calls among them.
type pipeConn struct {
	p      *Pipe
	closed chan struct{}
	once   sync.Once

	// next is a request read from the pipe that does not fit the budget
	// yet. Only Read uses it, and jsonrpc2 calls Read from one goroutine.
	next     *jsonrpc.Request
	nextCost int

	mu sync.Mutex
	// changed is closed, and replaced, whenever part of the budget is
	// released or an ID becomes free again.
	changed chan struct{}
	held    int
	calls   int
	// ids holds what each of the far end's calls that Read returned is
	// charged, until its answer reaches Write. jsonrpc2 forgets a call's ID
	// before it writes the answer, so every ID jsonrpc2 holds is in ids.
	ids map[jsonrpc.ID]int
	// unconfirmed is the bytes of the notifications taken since the last
	// probe was sent.
	unconfirmed int
	probe       *pendingProbe
	probes      uint64 // probes sent, to number their IDs
	// answers wait for writeAnswers, in order; at most one per call taken,
	// so at most maxPendingCalls.
	answers []pendingAnswer
	stopped bool          // writeAnswers has stopped: the pipe has ended
	wake    chan struct{} // tells writeAnswers that answers wait
}

// pendingProbe is a ping of the connection's own in the session's queue. Its
// answer confirms the notifications taken before it.
type pendingProbe struct {
	id     jsonrpc.ID
	covers int // bytes of notifications it confirms
}

// pendingAnswer is an answer to one of the far end's calls on its way out,
// with what the call holds of the budget until the answer is written.
type pendingAnswer struct {
	line []byte
	cost int
	call bool // the call was charged: false for an ID Read never returned
}

// Read returns the next message. Responses to kōjō's own calls are never
// held back. A request from the far end is returned once it fits the
// budget, and until then nothing after it is read; a call is also held
// while another call with its ID is unanswered, which jsonrpc2 would drop
// without an answer. Read may return a probe first (see Transport).
//
// When the far end has ended, its error wraps io.EOF for an exit, so calls
// in flight fail with the end of the far end's stderr instead of waiting.
func (c *pipeConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	for {
		if c.next == nil {
			if probe := c.probeAfter(probeAfter); probe != nil {
				return probe, nil
			}
			msg, cost, err := c.readLine(ctx)
			if err != nil {
				return nil, err
			}
			req, ok := msg.(*jsonrpc.Request)
			if !ok {
				return msg, nil
			}
			c.next, c.nextCost = req, cost
		}
		probe, wait := c.admit(c.next, c.nextCost)
		if probe != nil {
			return probe, nil
		}
		if wait == nil {
			req := c.next
			c.next = nil
			return req, nil
		}
		select {
		case <-wait:
		case <-c.closed:
			return nil, io.EOF
		case <-c.p.end.Done():
			return nil, context.Cause(c.p.end)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// readLine reads and decodes the far end's next line, and says what it
// costs the budget if it is a request.
func (c *pipeConn) readLine(ctx context.Context) (jsonrpc.Message, int, error) {
	var line []byte
	select {
	case l, ok := <-c.p.lines:
		if !ok {
			return nil, 0, context.Cause(c.p.end)
		}
		line = l
	case <-c.closed:
		return nil, 0, io.EOF
	case <-ctx.Done():
		return nil, 0, ctx.Err()
	}
	msg, err := jsonrpc.DecodeMessage(line)
	if err != nil {
		return nil, 0, fmt.Errorf("mcp pipe: a line from the sandbox is not a JSON-RPC message: %w", err)
	}
	return msg, len(line) + requestOverhead, nil
}

// admit charges req to the budget, or says what to wait for: a probe to
// hand the session first, or a channel closed once something is released.
// The first request is always admitted, whatever its size.
func (c *pipeConn) admit(req *jsonrpc.Request, cost int) (*jsonrpc.Request, <-chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	call := req.IsCall()
	if call {
		if _, inFlight := c.ids[req.ID]; inFlight || (c.probe != nil && c.probe.id == req.ID) {
			return nil, c.changed
		}
		if c.calls >= maxPendingCalls {
			return nil, c.changed
		}
	}
	if c.held > 0 && c.held+cost > maxHeld {
		if probe := c.probeLocked(1, req.ID); probe != nil {
			return probe, nil
		}
		return nil, c.changed
	}
	c.held += cost
	if call {
		c.calls++
		c.ids[req.ID] = cost
	} else {
		c.unconfirmed += cost
	}
	return nil, nil
}

func (c *pipeConn) probeAfter(unconfirmed int) *jsonrpc.Request {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.probeLocked(unconfirmed, jsonrpc.ID{})
}

// probeLocked starts a probe when none is in flight and at least
// unconfirmed bytes of notifications wait for one. Its ID is not one the
// far end has a call in flight with, nor avoid.
func (c *pipeConn) probeLocked(unconfirmed int, avoid jsonrpc.ID) *jsonrpc.Request {
	if c.probe != nil || c.unconfirmed == 0 || c.unconfirmed < unconfirmed {
		return nil
	}
	var id jsonrpc.ID
	for {
		c.probes++
		id, _ = jsonrpc.MakeID(probePrefix + strconv.FormatUint(c.probes, 10))
		if _, taken := c.ids[id]; !taken && id != avoid {
			break
		}
	}
	c.probe = &pendingProbe{id: id, covers: c.unconfirmed}
	c.unconfirmed = 0
	return &jsonrpc.Request{ID: id, Method: "ping"}
}

// Write sends msg. kōjō's own calls and notifications are written before
// Write returns. One that fails while ctx is live ends the pipe: jsonrpc2
// takes such a failure for a broken stream and from then on handles nothing
// the far end sends, so waiting on the reading side could only hold up
// kōjō's calls in flight. An answer to the far end is queued for
// writeAnswers, so the handler that made it never waits for the far end;
// its call keeps its part of the budget until the answer is written, or has
// failed. The answer to a probe confirms it and goes nowhere.
//
// pipeConn is not a jsonrpc2.ResponseDropper, so jsonrpc2 answers every
// call Read returned, through Write, until the connection shuts down: the
// budget counts on it.
func (c *pipeConn) Write(ctx context.Context, msg jsonrpc.Message) error {
	resp, ok := msg.(*jsonrpc.Response)
	if !ok {
		data, err := jsonrpc.EncodeMessage(msg)
		if err != nil {
			return fmt.Errorf("mcp pipe: encode a message: %w", err)
		}
		if err := c.p.Write(ctx, data); err != nil {
			if ctx.Err() == nil {
				c.p.fail(err)
			}
			return err
		}
		return nil
	}
	// Encoded before the lock, but the ID is freed and the answer queued in
	// one hold of it: a call reusing the ID is admitted once it is free, and
	// its answer must not be queued ahead of this one.
	data, err := jsonrpc.EncodeMessage(msg)
	c.mu.Lock()
	defer c.mu.Unlock()
	a, isProbe := c.answeredLocked(resp.ID)
	if isProbe {
		return nil
	}
	if err != nil {
		c.releaseLocked(a)
		return fmt.Errorf("mcp pipe: encode a message: %w", err)
	}
	a.line = data
	if c.stopped {
		c.releaseLocked(a)
		return context.Cause(c.p.end)
	}
	c.answers = append(c.answers, a)
	select {
	case c.wake <- struct{}{}:
	default:
	}
	return nil
}

// answeredLocked frees the ID of the call answered, and returns what the
// call holds of the budget. For a probe's answer it releases what the probe
// confirms instead, and reports it.
func (c *pipeConn) answeredLocked(id jsonrpc.ID) (pendingAnswer, bool) {
	if c.probe != nil && c.probe.id == id {
		c.held -= c.probe.covers
		c.probe = nil
		c.signalLocked()
		return pendingAnswer{}, true
	}
	cost, ok := c.ids[id]
	if !ok {
		return pendingAnswer{}, false
	}
	delete(c.ids, id)
	c.signalLocked()
	return pendingAnswer{cost: cost, call: true}, false
}

// writeAnswers writes the queued answers in order until the pipe ends. An
// answer that cannot be written ends the pipe: the far end would wait for it
// forever, and part of it may be in the FIFO.
func (c *pipeConn) writeAnswers() {
	for {
		select {
		case <-c.wake:
		case <-c.p.end.Done():
			c.stop()
			return
		}
		for {
			c.mu.Lock()
			if len(c.answers) == 0 {
				c.mu.Unlock()
				break
			}
			a := c.answers[0]
			c.answers[0] = pendingAnswer{}
			c.answers = c.answers[1:]
			c.mu.Unlock()
			err := c.p.Write(context.Background(), a.line)
			c.release(a)
			if err != nil {
				c.p.fail(fmt.Errorf("mcp pipe: an answer could not be written: %w", err))
			}
		}
	}
}

// stop releases the answers left once the pipe has ended; Write releases
// any later one at once.
func (c *pipeConn) stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopped = true
	for _, a := range c.answers {
		c.releaseLocked(a)
	}
	c.answers = nil
}

func (c *pipeConn) release(a pendingAnswer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.releaseLocked(a)
}

func (c *pipeConn) releaseLocked(a pendingAnswer) {
	if !a.call {
		return
	}
	c.held -= a.cost
	c.calls--
	c.signalLocked()
}

func (c *pipeConn) signalLocked() {
	close(c.changed)
	c.changed = make(chan struct{})
}

func (c *pipeConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.p.Close()
}

func (c *pipeConn) SessionID() string { return "" }
