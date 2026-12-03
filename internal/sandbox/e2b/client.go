package e2b

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// maxErrorBody bounds what the client reads of an error answer.
const maxErrorBody = 64 << 10

// apiClient talks to the control API.
type apiClient struct {
	base *url.URL
	key  string
	hc   *http.Client
	// retryWait is the pause before the first retry; it doubles afterwards.
	retryWait time.Duration
}

// statusError is an answer of the control API or of the sandbox proxy with a
// status that is not 2xx.
type statusError struct {
	Op      string
	Status  int
	Message string
	// ErrorCode is the API's machine-readable code, when it sent one.
	ErrorCode string
}

func (e *statusError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	if e.ErrorCode != "" {
		msg += " (" + e.ErrorCode + ")"
	}
	return fmt.Sprintf("e2b: %s: HTTP %d: %s", e.Op, e.Status, msg)
}

// statusOf returns the HTTP status err carries, or 0.
func statusOf(err error) int {
	var se *statusError
	if errors.As(err, &se) {
		return se.Status
	}
	return 0
}

// retryable reports whether a call that failed with status may be repeated:
// the service asked to slow down or could not answer.
func retryable(status int) bool {
	switch status {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// do makes one control API call. in, when not nil, is sent as JSON; out,
// when not nil, receives the JSON answer. It returns the answer's headers.
//
// A call whose repetition changes nothing (idempotent) is tried up to three
// times when the service could not be reached or asked to come back later.
func (c *apiClient) do(ctx context.Context, op, method, path string, query url.Values, in, out any, idempotent bool) (http.Header, error) {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return nil, fmt.Errorf("e2b: %s: encode request: %w", op, err)
		}
	}
	attempts := 1
	if idempotent {
		attempts = 3
	}
	wait := c.retryWait
	var last error
	for attempt := range attempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, last
			case <-time.After(wait):
			}
			wait *= 2
		}
		header, err := c.once(ctx, op, method, path, query, body, out)
		if err == nil {
			return header, nil
		}
		last = err
		if ctx.Err() != nil {
			return nil, err
		}
		if status := statusOf(err); status != 0 && !retryable(status) {
			return nil, err
		}
	}
	return nil, last
}

func (c *apiClient) once(ctx context.Context, op, method, path string, query url.Values, body []byte, out any) (http.Header, error) {
	u := *c.base
	u.Path = strings.TrimSuffix(u.Path, "/") + path
	u.RawQuery = query.Encode()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
	if err != nil {
		return nil, fmt.Errorf("e2b: %s: %w", op, err)
	}
	req.Header.Set(headerAPIKey, c.key)
	req.Header.Set("Accept", contentJSON)
	if body != nil {
		req.Header.Set("Content-Type", contentJSON)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("e2b: %s: %w", op, scrub(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, readStatusError(op, resp)
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBody))
		return resp.Header, nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return nil, fmt.Errorf("e2b: %s: decode the answer: %w", op, err)
	}
	return resp.Header, nil
}

// readStatusError turns an answer that is not 2xx into a statusError. The
// control API and the sandbox proxy both answer {"code":..,"message":..};
// envd answers a Connect error, whose code is a string. Anything else is
// kept as text.
func readStatusError(op string, resp *http.Response) error {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	se := &statusError{Op: op, Status: resp.StatusCode}
	var parsed struct {
		Message   string `json:"message"`
		ErrorCode string `json:"error_code"`
		Code      any    `json:"code"`
	}
	if json.Unmarshal(data, &parsed) == nil && parsed.Message != "" {
		se.Message, se.ErrorCode = parsed.Message, parsed.ErrorCode
		if code, ok := parsed.Code.(string); ok && se.ErrorCode == "" {
			se.ErrorCode = code
		}
		return se
	}
	text := strings.TrimSpace(string(data))
	if strings.HasPrefix(text, "<") {
		// A page meant for a browser says nothing a log line needs.
		text = ""
	}
	if len(text) > 300 {
		text = text[:300]
	}
	se.Message = text
	return se
}

// scrub removes the URL from a transport error. A sandbox URL names the
// sandbox, which is fine, but the error of net/http repeats the whole
// request line, and the driver's own message already says what was called.
func scrub(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// create starts a sandbox. It is not repeated on failure: a second create
// could leave a second sandbox behind.
func (c *apiClient) create(ctx context.Context, body newSandbox) (sandboxInfo, error) {
	var info sandboxInfo
	if _, err := c.do(ctx, "create sandbox", http.MethodPost, pathCreate(), nil, body, &info, false); err != nil {
		return sandboxInfo{}, err
	}
	if info.SandboxID == "" {
		return sandboxInfo{}, errors.New("e2b: create sandbox: the service answered without a sandbox ID")
	}
	return info, nil
}

// get returns one sandbox.
func (c *apiClient) get(ctx context.Context, id string) (sandboxInfo, error) {
	var info sandboxInfo
	if _, err := c.do(ctx, "get sandbox "+id, http.MethodGet, pathSandbox(id), nil, nil, &info, true); err != nil {
		return sandboxInfo{}, err
	}
	return info, nil
}

// kill removes a sandbox.
func (c *apiClient) kill(ctx context.Context, id string) error {
	_, err := c.do(ctx, "kill sandbox "+id, http.MethodDelete, pathSandbox(id), nil, nil, nil, true)
	return err
}

// setNetwork replaces the egress rules of a running sandbox.
func (c *apiClient) setNetwork(ctx context.Context, id string, allow []string) error {
	closed := false
	body := networkUpdate{AllowOut: allow, DenyOut: []string{allTraffic}, AllowInternetAccess: &closed}
	_, err := c.do(ctx, "set the egress rules of sandbox "+id, http.MethodPut, pathNetwork(id), nil, body, nil, true)
	return err
}

// list returns every sandbox that carries the metadata pairs, in the given
// states, following the pages of the listing.
func (c *apiClient) list(ctx context.Context, metadata map[string]string, states []string) ([]sandboxInfo, error) {
	var all []sandboxInfo
	token := ""
	// The bound only stops a service that never ends its listing.
	for range 1000 {
		var page []sandboxInfo
		header, err := c.do(ctx, "list sandboxes", http.MethodGet, pathList(), listQuery(metadata, states, token), nil, &page, true)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		token = header.Get(headerNextToken)
		if token == "" {
			return all, nil
		}
	}
	return nil, errors.New("e2b: list sandboxes: the listing does not end")
}

// seconds converts a duration to the whole seconds the API takes, rounding
// up so that a sandbox never gets less than was asked for.
func seconds(d time.Duration) int32 {
	s := int64((d + time.Second - 1) / time.Second)
	if s < 1 {
		s = 1
	}
	if s > 1<<31-1 {
		s = 1<<31 - 1
	}
	return int32(s)
}
