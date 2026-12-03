package bitbucket

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	// pageSize is the page asked for. Bitbucket's pages hold 10 to 100
	// items, and some lists (pull requests) stop at 50.
	pageSize = 50
	// maxPages stops a list that never ends.
	maxPages = 200
)

// request is one API call.
type request struct {
	method string
	// path is the escaped path below the API root (/2.0), starting with
	// "/". It is ignored when url is set.
	path  string
	query url.Values
	// url is an absolute URL the API gave: the next page of a list, or
	// where to poll a merge. It must be on the API's own origin.
	url string
	// body is sent as JSON when it is not nil.
	body any
	// form is a multipart body, sent as it is, with formType.
	form     []byte
	formType string
	// raw asks for the bytes of a file, a diff or a log instead of JSON.
	raw bool
	// header holds extra request headers (Range).
	header http.Header
}

func (rq request) name() string {
	if rq.url != "" {
		return rq.method + " " + rq.url
	}
	return rq.method + " " + rq.path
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
	request string
	status  int
	message string
}

func (e *apiError) Error() string {
	msg := e.message
	if msg == "" {
		msg = http.StatusText(e.status)
	}
	return fmt.Sprintf("bitbucket: %s: %d: %s", e.request, e.status, msg)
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

// statusOf is the HTTP status of an API error, 0 for any other error.
func statusOf(err error) int {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.status
	}
	return 0
}

// target builds the URL of rq. An absolute URL must be on the API's own
// origin, under its root: the token is never sent anywhere else.
func (f *Forge) target(rq request) (string, error) {
	if rq.url == "" {
		u := f.api + rq.path
		if len(rq.query) > 0 {
			u += "?" + rq.query.Encode()
		}
		return u, nil
	}
	u, err := url.Parse(rq.url)
	if err != nil || u.Scheme != f.apiURL.Scheme || u.Host != f.apiURL.Host || u.User != nil ||
		!strings.HasPrefix(u.EscapedPath(), f.apiURL.EscapedPath()+"/") {
		return "", fmt.Errorf("bitbucket: refusing to follow %q: it is not below %s", rq.url, f.api)
	}
	return u.String(), nil
}

// send performs one request.
func (f *Forge) send(ctx context.Context, rq request) (*response, error) {
	target, err := f.target(rq)
	if err != nil {
		return nil, err
	}
	var body io.Reader
	contentType := ""
	switch {
	case rq.form != nil:
		body, contentType = bytes.NewReader(rq.form), rq.formType
	case rq.body != nil:
		b, err := json.Marshal(rq.body)
		if err != nil {
			return nil, fmt.Errorf("bitbucket: encoding the body of %s: %w", rq.name(), err)
		}
		body, contentType = bytes.NewReader(b), "application/json"
	}
	req, err := http.NewRequestWithContext(ctx, rq.method, target, body)
	if err != nil {
		return nil, fmt.Errorf("bitbucket: %s: %w", rq.name(), err)
	}
	for k, v := range rq.header {
		req.Header[k] = v
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Authorization", "Bearer "+f.token)
	if rq.raw {
		req.Header.Set("Accept", "*/*")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}

	resp, err := f.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("bitbucket: %s: %w", rq.name(), err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, fmt.Errorf("bitbucket: reading the response of %s: %w", rq.name(), err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &apiError{request: rq.name(), status: resp.StatusCode, message: errorMessage(data)}
	}
	if len(data) > maxBody {
		return nil, fmt.Errorf("bitbucket: the response of %s is larger than %d bytes", rq.name(), maxBody)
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
		return fmt.Errorf("bitbucket: decoding the response of %s: %w", rq.name(), err)
	}
	return nil
}

// errorMessage extracts Bitbucket's message from an error body:
// {"type": "error", "error": {"message": "...", "detail": "..."}}.
func errorMessage(body []byte) string {
	var e struct {
		Error struct {
			Message string          `json:"message"`
			Detail  json.RawMessage `json:"detail"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) != nil || e.Error.Message == "" {
		return clip(strings.TrimSpace(string(body)), 300)
	}
	msg := e.Error.Message
	var detail string
	if json.Unmarshal(e.Error.Detail, &detail) == nil && detail != "" {
		msg += ": " + detail
	} else if present(e.Error.Detail) {
		msg += ": " + string(e.Error.Detail)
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

// page is one page of a paginated list.
type page[T any] struct {
	Values []T    `json:"values"`
	Next   string `json:"next"`
}

// list collects the pages of a list, following each page's next link,
// which Bitbucket asks clients to treat as opaque. It stops at the last
// page (no next link), at limit items (0 means all), or at maxPages.
func list[T any](ctx context.Context, f *Forge, rq request, limit int) ([]T, error) {
	return listScan(ctx, f, rq, limit, func(T) (bool, bool) { return true, false })
}

// listScan is list for a visit that says whether to keep an item and
// whether to stop at it. An item it stops at is not kept, and no further
// page is asked for. The limit counts the kept items.
func listScan[T any](ctx context.Context, f *Forge, rq request, limit int, visit func(T) (keep, stop bool)) ([]T, error) {
	query := url.Values{}
	for k, v := range rq.query {
		query[k] = v
	}
	if query.Get("pagelen") == "" {
		query.Set("pagelen", strconv.Itoa(pageSize))
	}
	rq.query = query

	var all []T
	for n := 1; ; n++ {
		resp, err := f.send(ctx, rq)
		if err != nil {
			return nil, err
		}
		var p page[T]
		if err := json.Unmarshal(resp.body, &p); err != nil {
			return nil, fmt.Errorf("bitbucket: decoding the response of %s: %w", rq.name(), err)
		}
		for _, item := range p.Values {
			keep, stop := visit(item)
			if stop {
				return all, nil
			}
			if keep {
				all = append(all, item)
				if limit > 0 && len(all) >= limit {
					return all, nil
				}
			}
		}
		if p.Next == "" || len(p.Values) == 0 {
			return all, nil
		}
		if n == maxPages {
			f.log.WarnContext(ctx, "bitbucket: list cut short", "request", rq.name(), "pages", maxPages, "items", len(all))
			return all, nil
		}
		rq = request{method: http.MethodGet, url: p.Next, raw: rq.raw, header: rq.header}
	}
}

// repoPath is /repositories/{workspace}/{repo_slug}, escaped.
func repoPath(repo forge.Repo) (string, error) {
	ws, slug, ok := strings.Cut(repo.Path, "/")
	if !ok || ws == "" || slug == "" || strings.Contains(slug, "/") {
		return "", fmt.Errorf("bitbucket: repository %q is not workspace/repository", repo.Path)
	}
	return "/repositories/" + url.PathEscape(ws) + "/" + url.PathEscape(slug), nil
}

// repoSend performs a request below /repositories/{workspace}/{repo_slug}.
func (f *Forge) repoSend(ctx context.Context, repo forge.Repo, rq request) (*response, error) {
	base, err := repoPath(repo)
	if err != nil {
		return nil, err
	}
	rq.path = base + rq.path
	return f.send(ctx, rq)
}

// repoCall performs a request below /repositories/{workspace}/{repo_slug}
// and decodes its JSON answer.
func (f *Forge) repoCall(ctx context.Context, repo forge.Repo, rq request, out any) error {
	base, err := repoPath(repo)
	if err != nil {
		return err
	}
	rq.path = base + rq.path
	return f.call(ctx, rq, out)
}

// repoList lists below /repositories/{workspace}/{repo_slug}.
func repoList[T any](ctx context.Context, f *Forge, repo forge.Repo, rq request, limit int) ([]T, error) {
	return repoListScan(ctx, f, repo, rq, limit, func(T) (bool, bool) { return true, false })
}

// repoListScan lists below /repositories/{workspace}/{repo_slug} with
// listScan.
func repoListScan[T any](ctx context.Context, f *Forge, repo forge.Repo, rq request, limit int, visit func(T) (keep, stop bool)) ([]T, error) {
	base, err := repoPath(repo)
	if err != nil {
		return nil, err
	}
	rq.path = base + rq.path
	return listScan(ctx, f, rq, limit, visit)
}
