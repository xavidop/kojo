package gitlab

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

const (
	testToken  = "glpat-test-token"
	testSecret = "s3cret"
	testBot    = "project_42_bot_a1b2"
	// proj is the project of testRepo as the API wants it: URL-encoded.
	proj = "/projects/acme%2Ftools%2Fwidgets"
)

// testRepo sits in a subgroup, so every path needs its slashes encoded.
var testRepo = forge.Repo{Forge: Name, Path: "acme/tools/widgets"}

var testNow = time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

// obj is a JSON object literal.
type obj = map[string]any

// recorded is one request the fake API saw.
type recorded struct {
	Method string
	Path   string // escaped, below /api/v4
	Query  string
	Body   []byte
}

// fakeAPI is a GitLab API made of exact-path routes. Without a route it
// answers 404.
type fakeAPI struct {
	t   *testing.T
	srv *httptest.Server

	mu     sync.Mutex
	routes map[string]http.HandlerFunc
	calls  []recorded
}

// newFake starts a fake API that knows the token's user.
func newFake(t *testing.T) (*fakeAPI, *Forge) {
	t.Helper()
	api := &fakeAPI{t: t, routes: map[string]http.HandlerFunc{}}
	api.srv = httptest.NewServer(http.HandlerFunc(api.serve))
	t.Cleanup(api.srv.Close)
	api.json("GET /user", 200, obj{"id": 99, "username": testBot})

	f, err := New(config.GitLab{BaseURL: api.srv.URL, Token: testToken, WebhookSecret: testSecret},
		WithHTTPClient(api.srv.Client()), WithClock(func() time.Time { return testNow }),
		WithLogger(slog.New(slog.DiscardHandler)))
	require.NoError(t, err)
	return api, f
}

func (a *fakeAPI) handle(route string, h http.HandlerFunc) {
	a.mu.Lock()
	a.routes[route] = h
	a.mu.Unlock()
}

// json registers a route that answers with a fixed JSON value.
func (a *fakeAPI) json(route string, status int, v any) {
	a.handle(route, func(w http.ResponseWriter, _ *http.Request) { reply(w, status, v) })
}

func (a *fakeAPI) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	path, underAPI := strings.CutPrefix(r.URL.EscapedPath(), "/api/v4")
	route := r.Method + " " + path
	a.mu.Lock()
	a.calls = append(a.calls, recorded{Method: r.Method, Path: path, Query: r.URL.RawQuery, Body: body})
	h := a.routes[route]
	a.mu.Unlock()

	assert.True(a.t, underAPI, "%s is not below /api/v4", r.URL.Path)
	assert.Equal(a.t, "kojo", r.Header.Get("User-Agent"), route)
	assert.Equal(a.t, testToken, r.Header.Get("PRIVATE-TOKEN"), route)
	assert.Empty(a.t, r.Header.Get("Authorization"), route)
	if h == nil {
		reply(w, 404, obj{"message": "404 Not Found"})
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

// delivery builds a webhook request with the right secret token.
func delivery(hook string, payload any) (*http.Request, []byte) {
	body, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/webhooks/gitlab", strings.NewReader(string(body)))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(eventHeader, hook)
	r.Header.Set(eventUUIDHeader, "event-uuid-1")
	r.Header.Set(tokenHeader, testSecret)
	return r, body
}
