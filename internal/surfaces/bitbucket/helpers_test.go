package bitbucket

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

const (
	testToken     = "bb-test-token-0123456789abcdef"
	testSecret    = "It's a Secret to Everybody"
	testWorkspace = "acme"
	// testBot is the bot's Atlassian account ID.
	testBot     = "557058:c0b72ad0-1cb5-4018-9cdc-0cde8492c443"
	testBotUUID = "{d301aafa-d676-4ee0-88be-962be7417567}"
	repoBase    = "/repositories/acme/widgets"
	// Commit hashes: full, and as Bitbucket abbreviates them in a pull
	// request.
	headSHA  = "d3022fc0ca3d65c7f6654eea129d6bf0cf0ee08e"
	baseSHA  = "ce5965ddd289d6bf0cf0ee08e3022fc0ca3d65c7"
	mergeSHA = "764413d85e29d65c7f6654eea129d6bf0cf0ee08"
)

var testRepo = forge.Repo{Forge: Name, Path: "acme/widgets"}

// obj is a JSON object literal.
type obj = map[string]any

// short is a hash as Bitbucket abbreviates it in a pull request.
func short(sha string) string { return sha[:12] }

// recorded is one request the fake API saw.
type recorded struct {
	Method string
	Path   string // escaped, below /2.0
	Query  string
	Header http.Header
	Body   []byte
}

// fakeAPI is a Bitbucket API made of exact-path routes. Without a route it
// answers 404 with Bitbucket's error body.
type fakeAPI struct {
	t   *testing.T
	srv *httptest.Server

	mu     sync.Mutex
	routes map[string]http.HandlerFunc
	calls  []recorded
}

// newFake starts a fake API that knows the token's account.
func newFake(t *testing.T) (*fakeAPI, *Forge) {
	t.Helper()
	api := &fakeAPI{t: t, routes: map[string]http.HandlerFunc{}}
	api.srv = httptest.NewServer(http.HandlerFunc(api.serve))
	t.Cleanup(api.srv.Close)
	api.json("GET /user", 200, obj{"type": "user", "account_id": testBot, "uuid": testBotUUID, "nickname": "kojo", "display_name": "kōjō"})

	f, err := New(config.Bitbucket{Workspace: testWorkspace, Token: testToken, WebhookSecret: testSecret},
		WithAPIURL(api.srv.URL+"/2.0"), WithHTTPClient(api.srv.Client()), WithLogger(slog.New(slog.DiscardHandler)))
	require.NoError(t, err)
	return api, f
}

// url is an absolute URL of the fake API, below /2.0.
func (a *fakeAPI) url(p string) string { return a.srv.URL + "/2.0" + p }

func (a *fakeAPI) handle(route string, h http.HandlerFunc) {
	a.mu.Lock()
	a.routes[route] = h
	a.mu.Unlock()
}

// json registers a route that answers with a fixed JSON value.
func (a *fakeAPI) json(route string, status int, v any) {
	a.handle(route, func(w http.ResponseWriter, _ *http.Request) { reply(w, status, v) })
}

// commits registers GET /commit/{abbreviated} for each full hash, as
// Bitbucket expands them.
func (a *fakeAPI) commits(full ...string) {
	for _, sha := range full {
		a.json("GET "+repoBase+"/commit/"+short(sha), 200, obj{"type": "commit", "hash": sha})
	}
}

func (a *fakeAPI) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	path, underAPI := strings.CutPrefix(r.URL.EscapedPath(), "/2.0")
	route := r.Method + " " + path
	a.mu.Lock()
	a.calls = append(a.calls, recorded{Method: r.Method, Path: path, Query: r.URL.RawQuery, Header: r.Header.Clone(), Body: body})
	h := a.routes[route]
	a.mu.Unlock()

	assert.True(a.t, underAPI, "%s is not below /2.0", r.URL.Path)
	assert.Equal(a.t, "kojo", r.Header.Get("User-Agent"), route)
	assert.Equal(a.t, "Bearer "+testToken, r.Header.Get("Authorization"), route)
	if h == nil {
		reply(w, 404, obj{"type": "error", "error": obj{"message": "Resource not found"}})
		return
	}
	r.Body = io.NopCloser(strings.NewReader(string(body)))
	h(w, r)
}

// seen returns the requests so far, as "METHOD /path" lines.
func (a *fakeAPI) seen() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]string, len(a.calls))
	for i, c := range a.calls {
		out[i] = c.Method + " " + c.Path
	}
	return out
}

// last returns the most recent request to route.
func (a *fakeAPI) last(route string) recorded {
	a.t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := len(a.calls) - 1; i >= 0; i-- {
		if a.calls[i].Method+" "+a.calls[i].Path == route {
			return a.calls[i]
		}
	}
	a.t.Fatalf("no request to %s", route)
	return recorded{}
}

// count is how many requests went to route.
func (a *fakeAPI) count(route string) int {
	n := 0
	for _, c := range a.seen() {
		if c == route {
			n++
		}
	}
	return n
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// bodyOf decodes a recorded JSON body.
func bodyOf(t *testing.T, r recorded) map[string]any {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal(r.Body, &m), "body: %s", r.Body)
	return m
}

// account is an account as the API shows a user.
func account(id, nickname string) obj {
	return obj{"type": "user", "account_id": id, "uuid": "{" + id + "-uuid}", "nickname": nickname, "display_name": nickname}
}

// pull is a pull request as the API answers it: commits abbreviated.
func pull(id int, state string, draft bool) obj {
	return obj{
		"type": "pullrequest", "id": id, "title": "Fix the widget", "description": "Fixes the widget.",
		"state": state, "draft": draft, "author": account("557058:alice", "alice"),
		"source":      obj{"branch": obj{"name": "kojo/fix-12"}, "commit": obj{"hash": short(headSHA)}, "repository": obj{"type": "repository", "full_name": "acme/widgets"}},
		"destination": obj{"branch": obj{"name": "main", "merge_strategies": []string{"merge_commit", "squash", "fast_forward"}}, "commit": obj{"hash": short(baseSHA)}, "repository": obj{"type": "repository", "full_name": "acme/widgets"}},
		"links":       obj{"html": obj{"href": "https://bitbucket.org/acme/widgets/pull-requests/" + strconv.Itoa(id)}},
		"created_on":  "2026-11-30T10:00:00.000000+00:00", "updated_on": "2026-12-01T10:00:00.000000+00:00",
	}
}

// sign is the X-Hub-Signature of body.
func sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// delivery builds a signed webhook request with Bitbucket's headers.
func delivery(event string, body []byte) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/webhooks/bitbucket", strings.NewReader(string(body)))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Event-Key", event)
	r.Header.Set("X-Request-UUID", "afe9d1a8-8a7b-4f4a-8a1d-1b2c3d4e5f60")
	r.Header.Set("X-Hook-UUID", "{a9c9b6c2-7c0f-4d2b-9e1d-5e7f1f9c2d10}")
	r.Header.Set("X-Attempt-Number", "1")
	r.Header.Set("X-Hub-Signature", sign(testSecret, body))
	return r
}

// payload reads a delivery body from testdata.
func payload(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	return b
}

// edit decodes a JSON payload, lets change edit it, and encodes it again.
func edit(t *testing.T, raw []byte, change func(m map[string]any)) []byte {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	change(m)
	out, err := json.Marshal(m)
	require.NoError(t, err)
	return out
}
