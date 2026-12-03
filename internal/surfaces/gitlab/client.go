package gitlab

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/xavidop/kojo/internal/surfaces/forge"
)

const (
	// maxBody is the largest response the adapter reads. A file or a diff
	// beyond it is an error, not a truncated result.
	maxBody = 32 << 20
	// pageSize is GitLab's largest page.
	pageSize = 100
	// maxPages stops a list that never ends.
	maxPages = 100
)

// request is one API call.
type request struct {
	method string
	// path is the escaped path below /api/v4, starting with "/".
	path  string
	query url.Values
	// body is sent as JSON when it is not nil.
	body any
	// raw asks for the bytes of a file or a diff instead of JSON.
	raw bool
}

// response is a successful (2xx) answer.
type response struct {
	status int
	header http.Header
	body   []byte
}

// apiError is a non-2xx answer. It matches forge.ErrNotFound for 404 and
// forge.ErrUnauthorized for 401 and 403.
type apiError struct {
	method, path string
	status       int
	message      string
}

func (e *apiError) Error() string {
	msg := e.message
	if msg == "" {
		msg = http.StatusText(e.status)
	}
	return fmt.Sprintf("gitlab: %s %s: %d: %s", e.method, e.path, e.status, msg)
}

// Is maps the status onto the forge package's sentinel errors.
func (e *apiError) Is(target error) bool {
	switch target {
	case forge.ErrNotFound:
		return e.status == http.StatusNotFound
	case forge.ErrUnauthorized:
		return e.status == http.StatusUnauthorized || e.status == http.StatusForbidden
	}
	return false
}

// send performs one request.
func (f *Forge) send(ctx context.Context, rq request) (*response, error) {
	u := f.api + rq.path
	if len(rq.query) > 0 {
		u += "?" + rq.query.Encode()
	}
	var body io.Reader
	if rq.body != nil {
		b, err := json.Marshal(rq.body)
		if err != nil {
			return nil, fmt.Errorf("gitlab: encoding the body of %s %s: %w", rq.method, rq.path, err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, rq.method, u, body)
	if err != nil {
		return nil, fmt.Errorf("gitlab: %s %s: %w", rq.method, rq.path, err)
	}
	req.Header.Set("User-Agent", userAgent)
	if rq.raw {
		req.Header.Set("Accept", "*/*")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	req.Header.Set("PRIVATE-TOKEN", f.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := f.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gitlab: %s %s: %w", rq.method, rq.path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, fmt.Errorf("gitlab: reading the response of %s %s: %w", rq.method, rq.path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &apiError{method: rq.method, path: rq.path, status: resp.StatusCode, message: errorMessage(data)}
	}
	if len(data) > maxBody {
		return nil, fmt.Errorf("gitlab: the response of %s %s is larger than %d bytes", rq.method, rq.path, maxBody)
	}
	return &response{status: resp.StatusCode, header: resp.Header, body: data}, nil
}

// call performs rq and decodes the JSON answer into out, when out is set.
func (f *Forge) call(ctx context.Context, rq request, out any) error {
	resp, err := f.send(ctx, rq)
	if err != nil {
		return err
	}
	if out == nil || len(resp.body) == 0 {
		return nil
	}
	if err := json.Unmarshal(resp.body, out); err != nil {
		return fmt.Errorf("gitlab: decoding the response of %s %s: %w", rq.method, rq.path, err)
	}
	return nil
}

// errorMessage extracts GitLab's message from an error body. GitLab uses
// "message" (a string, or an object of field errors) and "error".
func errorMessage(body []byte) string {
	var e struct {
		Message          json.RawMessage `json:"message"`
		Error            string          `json:"error"`
		ErrorDescription string          `json:"error_description"`
	}
	if json.Unmarshal(body, &e) != nil {
		return clip(strings.TrimSpace(string(body)), 300)
	}
	var msg string
	switch {
	case len(e.Message) > 0 && json.Unmarshal(e.Message, &msg) == nil:
	case len(e.Message) > 0:
		msg = string(e.Message)
	case e.ErrorDescription != "":
		msg = strings.TrimSpace(e.Error + ": " + e.ErrorDescription)
	default:
		msg = e.Error
	}
	if msg == "" {
		msg = strings.TrimSpace(string(body))
	}
	return clip(msg, 500)
}

// clip cuts s to at most n bytes without splitting a rune.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "…"
}

// list collects the pages of a list that answers with a JSON array, until
// it ends, limit items are collected (0 means all) or maxPages is reached.
// It follows X-Next-Page, which GitLab sets on every offset-paginated list.
func list[T any](ctx context.Context, f *Forge, rq request, limit int) ([]T, error) {
	query := url.Values{}
	for k, v := range rq.query {
		query[k] = v
	}
	query.Set("per_page", strconv.Itoa(pageSize))
	rq.query = query

	var all []T
	for page := 1; ; page++ {
		resp, err := f.send(ctx, rq)
		if err != nil {
			return nil, err
		}
		var got []T
		if err := json.Unmarshal(resp.body, &got); err != nil {
			return nil, fmt.Errorf("gitlab: decoding the response of %s %s: %w", rq.method, rq.path, err)
		}
		all = append(all, got...)
		if limit > 0 && len(all) >= limit {
			return all[:limit], nil
		}
		next := strings.TrimSpace(resp.header.Get("X-Next-Page"))
		if _, err := strconv.Atoi(next); err != nil {
			return all, nil
		}
		if page == maxPages {
			f.log.WarnContext(ctx, "gitlab: list cut short", "path", rq.path, "pages", maxPages, "items", len(all))
			return all, nil
		}
		rq.query.Set("page", next)
	}
}

// projectPath is /projects/{id}, where the ID is the URL-encoded full path
// of the project: group%2Fsubgroup%2Fproject.
func projectPath(repo forge.Repo) (string, error) {
	p := repo.Path
	if p == "" || strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") || strings.Contains(p, "//") {
		return "", fmt.Errorf("gitlab: repository %q is not a project path (group/project)", repo.Path)
	}
	return "/projects/" + url.PathEscape(p), nil
}

// projectCall performs a request below /projects/{id}.
func (f *Forge) projectCall(ctx context.Context, repo forge.Repo, rq request, out any) error {
	base, err := projectPath(repo)
	if err != nil {
		return err
	}
	rq.path = base + rq.path
	return f.call(ctx, rq, out)
}

// projectList lists below /projects/{id}.
func projectList[T any](ctx context.Context, f *Forge, repo forge.Repo, rq request, limit int) ([]T, error) {
	base, err := projectPath(repo)
	if err != nil {
		return nil, err
	}
	rq.path = base + rq.path
	return list[T](ctx, f, rq, limit)
}
