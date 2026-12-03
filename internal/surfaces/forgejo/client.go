package forgejo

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
	// pageSize is the page asked for. The server caps it at its own
	// MAX_RESPONSE_ITEMS (50 by default).
	pageSize = 50
	// maxPages stops a list that never ends.
	maxPages = 200
)

// request is one API call.
type request struct {
	method string
	// path is the escaped path below /api/v1, starting with "/".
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
	return fmt.Sprintf("forgejo: %s %s: %d: %s", e.method, e.path, e.status, msg)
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
			return nil, fmt.Errorf("forgejo: encoding the body of %s %s: %w", rq.method, rq.path, err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, rq.method, u, body)
	if err != nil {
		return nil, fmt.Errorf("forgejo: %s %s: %w", rq.method, rq.path, err)
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Authorization", "token "+f.token)
	if rq.raw {
		req.Header.Set("Accept", "*/*")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := f.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("forgejo: %s %s: %w", rq.method, rq.path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, fmt.Errorf("forgejo: reading the response of %s %s: %w", rq.method, rq.path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &apiError{method: rq.method, path: rq.path, status: resp.StatusCode, message: errorMessage(data)}
	}
	if len(data) > maxBody {
		return nil, fmt.Errorf("forgejo: the response of %s %s is larger than %d bytes", rq.method, rq.path, maxBody)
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
		return fmt.Errorf("forgejo: decoding the response of %s %s: %w", rq.method, rq.path, err)
	}
	return nil
}

// errorMessage extracts the forge's message from an error body:
// {"message": "...", "errors": ["..."]}.
func errorMessage(body []byte) string {
	var e struct {
		Message string   `json:"message"`
		Errors  []string `json:"errors"`
	}
	if json.Unmarshal(body, &e) != nil || (e.Message == "" && len(e.Errors) == 0) {
		return clip(strings.TrimSpace(string(body)), 300)
	}
	parts := e.Errors
	if e.Message != "" {
		parts = append([]string{e.Message}, parts...)
	}
	return clip(strings.Join(parts, "; "), 500)
}

// clip cuts s to at most n bytes without splitting a rune.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "…"
}

// list collects the pages of a list that answers with a JSON array.
//
// The server decides the page size, so a short page does not mean the last
// one. The list ends at an empty page, when X-Total-Count items are
// collected, at limit items (0 means all), at maxPages, or when a page
// repeats the one before: an endpoint that ignores "page".
func list[T any](ctx context.Context, f *Forge, rq request, limit int) ([]T, error) {
	return listWhere(ctx, f, rq, limit, func(T) bool { return true })
}

// listWhere is list for the items keep accepts. The limit counts those.
func listWhere[T any](ctx context.Context, f *Forge, rq request, limit int, keep func(T) bool) ([]T, error) {
	return listScan(ctx, f, rq, limit, func(item T) (bool, bool) { return keep(item), false })
}

// listScan is listWhere for a visit that can also end the list: it says
// whether to keep an item and whether to stop at it. An item it stops at is
// not kept, and no further page is asked for.
func listScan[T any](ctx context.Context, f *Forge, rq request, limit int, visit func(T) (keep, stop bool)) ([]T, error) {
	query := url.Values{}
	for k, v := range rq.query {
		query[k] = v
	}
	query.Set("limit", strconv.Itoa(pageSize))
	rq.query = query

	var all []T
	var previous []byte
	seen := 0
	for page := 1; ; page++ {
		rq.query.Set("page", strconv.Itoa(page))
		resp, err := f.send(ctx, rq)
		if err != nil {
			return nil, err
		}
		if page > 1 && bytes.Equal(resp.body, previous) {
			return all, nil
		}
		previous = resp.body
		var got []T
		if err := json.Unmarshal(resp.body, &got); err != nil {
			return nil, fmt.Errorf("forgejo: decoding the response of %s %s: %w", rq.method, rq.path, err)
		}
		seen += len(got)
		stopped := false
		for _, item := range got {
			keep, stop := visit(item)
			if stop {
				stopped = true
				break
			}
			if keep {
				all = append(all, item)
			}
		}
		if limit > 0 && len(all) >= limit {
			return all[:limit], nil
		}
		if stopped {
			return all, nil
		}
		if len(got) == 0 {
			return all, nil
		}
		if total, err := strconv.Atoi(resp.header.Get("X-Total-Count")); err == nil && seen >= total {
			return all, nil
		}
		if page == maxPages {
			f.log.WarnContext(ctx, "forgejo: list cut short", "path", rq.path, "pages", maxPages, "items", len(all))
			return all, nil
		}
	}
}

// repoPath is /repos/{owner}/{name}, escaped.
func repoPath(repo forge.Repo) (string, error) {
	owner, name, ok := strings.Cut(repo.Path, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return "", fmt.Errorf("forgejo: repository %q is not owner/name", repo.Path)
	}
	return "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name), nil
}

// repoSend performs a request below /repos/{owner}/{name}.
func (f *Forge) repoSend(ctx context.Context, repo forge.Repo, rq request) (*response, error) {
	base, err := repoPath(repo)
	if err != nil {
		return nil, err
	}
	rq.path = base + rq.path
	return f.send(ctx, rq)
}

// repoCall performs a request below /repos/{owner}/{name} and decodes its
// JSON answer.
func (f *Forge) repoCall(ctx context.Context, repo forge.Repo, rq request, out any) error {
	base, err := repoPath(repo)
	if err != nil {
		return err
	}
	rq.path = base + rq.path
	return f.call(ctx, rq, out)
}

// repoListWhere lists below /repos/{owner}/{name}, keeping what keep accepts.
func repoListWhere[T any](ctx context.Context, f *Forge, repo forge.Repo, rq request, limit int, keep func(T) bool) ([]T, error) {
	base, err := repoPath(repo)
	if err != nil {
		return nil, err
	}
	rq.path = base + rq.path
	return listWhere(ctx, f, rq, limit, keep)
}

// repoListScan lists below /repos/{owner}/{name} with listScan.
func repoListScan[T any](ctx context.Context, f *Forge, repo forge.Repo, rq request, limit int, visit func(T) (keep, stop bool)) ([]T, error) {
	base, err := repoPath(repo)
	if err != nil {
		return nil, err
	}
	rq.path = base + rq.path
	return listScan(ctx, f, rq, limit, visit)
}
