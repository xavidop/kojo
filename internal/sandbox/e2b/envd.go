package e2b

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// maxEnvelope bounds one message of a process stream. envd sends output in
// chunks of a few kilobytes; a length far beyond that is not a message.
const maxEnvelope = 16 << 20

// envdTarget is how to reach the envd of one sandbox.
type envdTarget struct {
	id string
	// base is the URL envd answers under, without a trailing slash.
	base string
	// token is the sandbox's envd access token.
	token string
	// legacyUser is set for an envd that has no default user of its own
	// (assumption 6): every call then names one.
	legacyUser string
}

// rpcError is an error envd reported on a process stream.
type rpcError struct {
	Op      string
	Code    string
	Message string
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("e2b: %s: %s: %s", e.Op, e.Code, e.Message)
}

// rpcCode returns the Connect error code err carries, or "". A unary call
// reports it in the body of an HTTP error, a stream in its last message.
func rpcCode(err error) string {
	var re *rpcError
	if errors.As(err, &re) {
		return re.Code
	}
	var se *statusError
	if errors.As(err, &se) {
		return se.ErrorCode
	}
	return ""
}

// envdClient talks to envd through the service's sandbox proxy.
type envdClient struct {
	hc *http.Client
}

// user returns the Linux user a call acts as: the one asked for, or the
// one an old envd needs to be told, or "" for the sandbox's default user.
func (t envdTarget) user(asked string) string {
	if asked != "" {
		return asked
	}
	return t.legacyUser
}

// request builds an envd request. basicUser, when not empty, is sent the way
// envd reads the user of a process call: basic authentication with an empty
// password.
func (e *envdClient) request(ctx context.Context, t envdTarget, method, path string, query url.Values, body io.Reader, basicUser string) (*http.Request, error) {
	u := t.base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	if t.token != "" {
		req.Header.Set(headerAccessToken, t.token)
	}
	req.Header.Set(headerSandboxID, t.id)
	req.Header.Set(headerSandboxPort, strconv.Itoa(envdPort))
	if basicUser != "" {
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(basicUser+":")))
	}
	return req, nil
}

// health reports whether envd answers.
func (e *envdClient) health(ctx context.Context, t envdTarget) error {
	const op = "envd health"
	req, err := e.request(ctx, t, http.MethodGet, pathEnvdHealth, nil, nil, "")
	if err != nil {
		return fmt.Errorf("e2b: %s: %w", op, err)
	}
	resp, err := e.hc.Do(req)
	if err != nil {
		return fmt.Errorf("e2b: %s: %w", op, scrub(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return readStatusError(op, resp)
	}
	return nil
}

// start runs a process and calls on for every event until it ends. It
// returns the end event. Cancelling ctx ends the stream, not the process:
// envd keeps a process running when its client goes away.
func (e *envdClient) start(ctx context.Context, t envdTarget, user string, msg startRequest, on func(processEvent)) (*processEnd, error) {
	const op = "start a process"
	payload, err := json.Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("e2b: %s: encode request: %w", op, err)
	}
	req, err := e.request(ctx, t, http.MethodPost, pathProcessStart, nil, bytes.NewReader(envelope(payload)), t.user(user))
	if err != nil {
		return nil, fmt.Errorf("e2b: %s: %w", op, err)
	}
	req.Header.Set("Content-Type", contentConnectJSON)
	req.Header.Set(headerConnectVersion, "1")
	req.Header.Set(headerKeepalive, strconv.Itoa(keepaliveSeconds))
	// No transport compression: the events must arrive as they are sent.
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := e.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("e2b: %s: %w", op, scrub(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, readStatusError(op, resp)
	}

	rd := bufio.NewReaderSize(resp.Body, 64<<10)
	var end *processEnd
	for {
		flags, data, err := readEnvelope(rd)
		if err != nil {
			if end != nil && errors.Is(err, io.EOF) {
				// The process ended and the stream was closed without the
				// closing message. The end event is what matters.
				return end, nil
			}
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return nil, fmt.Errorf("e2b: %s: the stream ended before the process did: %w", op, scrub(err))
		}
		if flags&flagCompressed != 0 {
			return nil, fmt.Errorf("e2b: %s: envd sent a compressed message although none was asked for", op)
		}
		if flags&flagEndStream != 0 {
			var last endOfStream
			if err := json.Unmarshal(data, &last); err != nil {
				return nil, fmt.Errorf("e2b: %s: decode the end of the stream: %w", op, err)
			}
			if last.Error != nil {
				return nil, &rpcError{Op: op, Code: last.Error.Code, Message: last.Error.Message}
			}
			if end == nil {
				return nil, fmt.Errorf("e2b: %s: the stream ended without an end event", op)
			}
			return end, nil
		}
		var ev processEvent
		if err := json.Unmarshal(data, &ev); err != nil {
			return nil, fmt.Errorf("e2b: %s: decode an event: %w", op, err)
		}
		if ev.Event.End != nil {
			end = ev.Event.End
		}
		on(ev)
	}
}

// signalKill sends SIGKILL to one process. A process that is already gone
// is not an error.
func (e *envdClient) signalKill(ctx context.Context, t envdTarget, pid uint32) error {
	const op = "signal a process"
	payload, err := json.Marshal(signalRequest{Process: processSelector{PID: pid}, Signal: signalKill})
	if err != nil {
		return fmt.Errorf("e2b: %s: encode request: %w", op, err)
	}
	req, err := e.request(ctx, t, http.MethodPost, pathProcessSignal, nil, bytes.NewReader(payload), t.user(""))
	if err != nil {
		return fmt.Errorf("e2b: %s: %w", op, err)
	}
	req.Header.Set("Content-Type", contentJSON)
	req.Header.Set(headerConnectVersion, "1")
	resp, err := e.hc.Do(req)
	if err != nil {
		return fmt.Errorf("e2b: %s: %w", op, scrub(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		err := readStatusError(op, resp)
		if rpcCode(err) == codeNotFound {
			return nil
		}
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBody))
	return nil
}

// uploadWaitDelay is how long an upload that is over waits for the copy of
// its content to notice.
const uploadWaitDelay = 2 * time.Second

// errUploadEnded is what the copy of an upload gets when the request is
// over before the content was sent.
var errUploadEnded = errors.New("the upload ended")

// upload writes r to the file at path, as user, creating the parent
// directories. The content is streamed: nothing is buffered here. The file
// API takes its user from the query.
func (e *envdClient) upload(ctx context.Context, t envdTarget, path, user string, r io.Reader) error {
	op := "upload " + path
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	copied := make(chan error, 1)
	go func() {
		part, err := mw.CreateFormFile("file", "upload")
		if err == nil {
			_, err = io.Copy(part, r)
		}
		if err == nil {
			err = mw.Close()
		}
		_ = pw.CloseWithError(err)
		copied <- err
	}()
	// finish ends the copy and returns the error of reading the caller's
	// data, if that is what went wrong. A reader that is stuck in a Read
	// cannot be interrupted from here: after a moment it is left behind, and
	// its next bytes go nowhere.
	finish := func() error {
		_ = pr.CloseWithError(errUploadEnded)
		select {
		case err := <-copied:
			if errors.Is(err, errUploadEnded) || errors.Is(err, io.ErrClosedPipe) {
				return nil
			}
			return err
		case <-time.After(uploadWaitDelay):
			return nil
		}
	}

	// net/http waits for the request body's Read to return before it gives
	// up on a cancelled request, and that Read waits for the caller's
	// reader. Closing the pipe when ctx ends is what lets the call return.
	stop := context.AfterFunc(ctx, func() { _ = pr.CloseWithError(errUploadEnded) })
	defer stop()

	req, err := e.request(ctx, t, http.MethodPost, pathEnvdFiles, filesQuery(path, t.user(user)), pr, "")
	if err != nil {
		_ = finish()
		return fmt.Errorf("e2b: %s: %w", op, err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := e.hc.Do(req)
	if err != nil {
		if rerr := finish(); rerr != nil {
			return fmt.Errorf("e2b: %s: read the content: %w", op, rerr)
		}
		return fmt.Errorf("e2b: %s: %w", op, scrub(err))
	}
	defer func() { _ = resp.Body.Close() }()
	rerr := finish()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return readStatusError(op, resp)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBody))
	if rerr != nil {
		return fmt.Errorf("e2b: %s: read the content: %w", op, rerr)
	}
	return nil
}

// envelope frames one message of a Connect stream.
func envelope(payload []byte) []byte {
	out := make([]byte, 5+len(payload))
	binary.BigEndian.PutUint32(out[1:5], uint32(len(payload)))
	copy(out[5:], payload)
	return out
}

// readEnvelope reads one framed message. It returns io.EOF when the stream
// ends between two messages.
func readEnvelope(r io.Reader) (flags byte, payload []byte, err error) {
	var head [5]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(head[1:5])
	if n > maxEnvelope {
		return 0, nil, fmt.Errorf("a message of %d bytes is larger than the driver accepts", n)
	}
	payload = make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return 0, nil, err
	}
	return head[0], payload, nil
}
