package github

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
	// pageSize is GitHub's largest page.
	pageSize = 100
	// maxPages stops a list that never ends.
	maxPages = 100

	acceptJSON = "application/vnd.github+json"
	acceptDiff = "application/vnd.github.diff"
	acceptSHA  = "application/vnd.github.sha"
	apiVersion = "2022-11-28"
)

// request is one API call.
type request struct {
	method string
	// path is the escaped path below the API root, starting with "/".
	path  string
	query url.Values
	// body is sent as JSON when it is not nil.
	body   any
	accept string
	// auth is the whole Authorization header value.
	auth string
}

// response is a successful (2xx) answer.
type response struct {
	status int
	header http.Header
	body   []byte
}

// apiError is a non-2xx answer. It matches forge.ErrNotFound for 404 and
// forge.ErrUnauthorized for 401 and 403, unless the 403 is a rate limit.
type apiError struct {
	method, path string
	status       int
	message      string
	rateLimited  bool
}

func (e *apiError) Error() string {
	msg := e.message
	if msg == "" {
		msg = http.StatusText(e.status)
	}
	return fmt.Sprintf("github: %s %s: %d: %s", e.method, e.path, e.status, msg)
}

// Is maps the status onto the forge package's sentinel errors.
func (e *apiError) Is(target error) bool {
	switch target {
	case forge.ErrNotFound:
		return e.status == http.StatusNotFound
	case forge.ErrUnauthorized:
		return (e.status == http.StatusUnauthorized || e.status == http.StatusForbidden) && !e.rateLimited
	}
	return false
}

// send performs one request against the API root.
func (f *Forge) send(ctx context.Context, rq request) (*response, error) {
	u := f.api + rq.path
	if len(rq.query) > 0 {
		u += "?" + rq.query.Encode()
	}
	return f.sendURL(ctx, u, rq)
}

// sendURL performs rq against a full URL (the GraphQL endpoint is not below
// the API root on Enterprise Server).
func (f *Forge) sendURL(ctx context.Context, u string, rq request) (*response, error) {
	var body io.Reader
	if rq.body != nil {
		b, err := json.Marshal(rq.body)
		if err != nil {
			return nil, fmt.Errorf("github: encoding the body of %s %s: %w", rq.method, rq.path, err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, rq.method, u, body)
	if err != nil {
		return nil, fmt.Errorf("github: %s %s: %w", rq.method, rq.path, err)
	}
	accept := rq.accept
	if accept == "" {
		accept = acceptJSON
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", accept)
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if rq.auth != "" {
		req.Header.Set("Authorization", rq.auth)
	}

	resp, err := f.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("github: %s %s: %w", rq.method, rq.path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, fmt.Errorf("github: reading the response of %s %s: %w", rq.method, rq.path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &apiError{
			method: rq.method, path: rq.path, status: resp.StatusCode,
			message:     errorMessage(data),
			rateLimited: rateLimited(resp),
		}
	}
	if len(data) > maxBody {
		return nil, fmt.Errorf("github: the response of %s %s is larger than %d bytes", rq.method, rq.path, maxBody)
	}
	return &response{status: resp.StatusCode, header: resp.Header, body: data}, nil
}

// call performs rq and decodes the JSON answer into out, when out is set.
func (f *Forge) call(ctx context.Context, rq request, out any) error {
	resp, err := f.send(ctx, rq)
	if err != nil {
		return err
	}
	return decode(rq, resp.body, out)
}

func decode(rq request, body []byte, out any) error {
	if out == nil || len(body) == 0 {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("github: decoding the response of %s %s: %w", rq.method, rq.path, err)
	}
	return nil
}

// rateLimited tells a rate-limit answer from a permission problem: GitHub
// uses 403 for both.
func rateLimited(resp *http.Response) bool {
	if resp.StatusCode == http.StatusTooManyRequests {
		return true
	}
	return resp.StatusCode == http.StatusForbidden &&
		(resp.Header.Get("Retry-After") != "" || resp.Header.Get("X-RateLimit-Remaining") == "0")
}

// errorMessage extracts GitHub's message from an error body.
func errorMessage(body []byte) string {
	var e struct {
		Message string            `json:"message"`
		Errors  []json.RawMessage `json:"errors"`
	}
	if json.Unmarshal(body, &e) != nil || e.Message == "" {
		return clip(strings.TrimSpace(string(body)), 300)
	}
	msg := e.Message
	for _, raw := range e.Errors {
		var detail struct {
			Message string `json:"message"`
			Code    string `json:"code"`
			Field   string `json:"field"`
		}
		var text string
		switch {
		case json.Unmarshal(raw, &text) == nil:
		case json.Unmarshal(raw, &detail) != nil:
			continue
		case detail.Message != "":
			text = detail.Message
		default:
			text = strings.TrimSpace(detail.Field + " " + detail.Code)
		}
		if text != "" {
			msg += "; " + text
		}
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

// errLastPage is what an items function of paginate returns for a page past
// which nothing is wanted: the items it returns with it are kept, and no
// further page is asked for.
var errLastPage = errors.New("github: last page wanted")

// paginate follows the Link header of a list until it ends, limit items are
// collected (0 means all), maxPages is reached or items returns errLastPage.
// items extracts one page.
func paginate[T any](ctx context.Context, f *Forge, rq request, limit int, items func([]byte) ([]T, error)) ([]T, error) {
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
		got, err := items(resp.body)
		last := errors.Is(err, errLastPage)
		if err != nil && !last {
			return nil, fmt.Errorf("github: decoding the response of %s %s: %w", rq.method, rq.path, err)
		}
		all = append(all, got...)
		if limit > 0 && len(all) >= limit {
			return all[:limit], nil
		}
		next := nextQuery(resp.header.Get("Link"))
		if next == nil || last {
			return all, nil
		}
		if page == maxPages {
			f.log.WarnContext(ctx, "github: list cut short", "path", rq.path, "pages", maxPages, "items", len(all))
			return all, nil
		}
		rq.query = next
	}
}

// array decodes a page that is a JSON array.
func array[T any](body []byte) ([]T, error) {
	var v []T
	err := json.Unmarshal(body, &v)
	return v, err
}

// nextQuery returns the query of the rel="next" link of a Link header, or
// nil on the last page. Only the query is used: the next request goes to the
// configured API root, never to a host named by the response.
func nextQuery(link string) url.Values {
	for link != "" {
		open := strings.IndexByte(link, '<')
		if open < 0 {
			return nil
		}
		end := strings.IndexByte(link[open:], '>')
		if end < 0 {
			return nil
		}
		target := link[open+1 : open+end]
		params := link[open+end+1:]
		link = ""
		if i := strings.IndexByte(params, '<'); i >= 0 {
			params, link = params[:i], params[i:]
		}
		if !strings.Contains(params, `rel="next"`) {
			continue
		}
		u, err := url.Parse(target)
		if err != nil {
			return nil
		}
		return u.Query()
	}
	return nil
}

// repoPath is /repos/{owner}/{name}, escaped.
func repoPath(repo forge.Repo) (string, error) {
	owner, name, ok := strings.Cut(repo.Path, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return "", fmt.Errorf("github: repository %q is not owner/name", repo.Path)
	}
	return "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name), nil
}
