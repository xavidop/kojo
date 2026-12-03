package github

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

const (
	testAppID  = "4242"
	testSecret = "s3cret"
	testSlug   = "kojo"
)

var testRepo = forge.Repo{Forge: Name, Path: "acme/widgets"}

// testKey is generated once: RSA key generation is slow under -race.
var testKey = sync.OnceValues(func() (*rsa.PrivateKey, string) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	block := &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}
	return key, string(pem.EncodeToMemory(block))
})

// clock is a settable clock.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// recorded is one request the fake API saw.
type recorded struct {
	Method string
	Path   string // escaped path
	Query  string
	Auth   string
	Accept string
	Body   []byte
}

// fakeAPI is a GitHub API made of exact-path routes. Without a route it
// answers 404, as GitHub does.
type fakeAPI struct {
	t     *testing.T
	srv   *httptest.Server
	clock *clock

	mu     sync.Mutex
	routes map[string]http.HandlerFunc
	calls  []recorded
	tokens int
}

// newFake starts a fake API with the App endpoints every test needs: the
// App itself, the installation of acme/widgets and its tokens.
func newFake(t *testing.T) (*fakeAPI, *Forge) {
	t.Helper()
	api := &fakeAPI{
		t:      t,
		clock:  &clock{t: time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)},
		routes: map[string]http.HandlerFunc{},
	}
	api.srv = httptest.NewServer(http.HandlerFunc(api.serve))
	t.Cleanup(api.srv.Close)

	api.handle("GET /app", func(w http.ResponseWriter, r *http.Request) {
		api.requireJWT(r)
		reply(w, 200, map[string]any{"slug": testSlug, "name": "Kojo"})
	})
	api.handle("GET /repos/acme/widgets/installation", func(w http.ResponseWriter, r *http.Request) {
		api.requireJWT(r)
		reply(w, 200, map[string]any{"id": 7})
	})
	api.handle("POST /app/installations/7/access_tokens", api.issueToken)

	_, keyPEM := testKey()
	f, err := New(config.GitHub{
		AppID: testAppID, PrivateKey: keyPEM, WebhookSecret: testSecret, BaseURL: api.srv.URL,
	}, WithHTTPClient(api.srv.Client()), WithClock(api.clock.now), WithLogger(slog.New(slog.DiscardHandler)))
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
	route := r.Method + " " + r.URL.EscapedPath()
	a.mu.Lock()
	a.calls = append(a.calls, recorded{
		Method: r.Method, Path: r.URL.EscapedPath(), Query: r.URL.RawQuery,
		Auth: r.Header.Get("Authorization"), Accept: r.Header.Get("Accept"), Body: body,
	})
	h := a.routes[route]
	a.mu.Unlock()

	assert.Equal(a.t, "kojo", r.Header.Get("User-Agent"), route)
	if h == nil {
		reply(w, 404, map[string]any{"message": "Not Found"})
		return
	}
	r.Body = io.NopCloser(strings.NewReader(string(body)))
	h(w, r)
}

// issueToken answers POST /app/installations/{id}/access_tokens with a new
// token that expires in an hour.
func (a *fakeAPI) issueToken(w http.ResponseWriter, r *http.Request) {
	a.requireJWT(r)
	a.mu.Lock()
	a.tokens++
	n := a.tokens
	a.mu.Unlock()
	reply(w, 201, map[string]any{
		"token":      "ghs_token" + string(rune('0'+n)),
		"expires_at": a.clock.now().Add(time.Hour).Format(time.RFC3339),
	})
}

// requireJWT fails the test unless the request carries a JWT signed by the
// App's key, with the App's ID and a lifetime GitHub accepts.
func (a *fakeAPI) requireJWT(r *http.Request) {
	a.t.Helper()
	key, _ := testKey()
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !assert.True(a.t, ok, "%s %s: no bearer JWT", r.Method, r.URL.Path) {
		return
	}
	var claims jwt.RegisteredClaims
	_, err := jwt.ParseWithClaims(raw, &claims, func(*jwt.Token) (any, error) { return &key.PublicKey, nil },
		jwt.WithValidMethods([]string{"RS256"}), jwt.WithTimeFunc(a.clock.now))
	if !assert.NoError(a.t, err) {
		return
	}
	assert.Equal(a.t, testAppID, claims.Issuer)
	assert.LessOrEqual(a.t, claims.ExpiresAt.Sub(claims.IssuedAt.Time), 10*time.Minute)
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
	a.t.Fatalf("no request to %s; saw %d requests", route, len(a.calls))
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

// sign is the X-Hub-Signature-256 value of body.
func sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// delivery builds a signed webhook request.
func delivery(event string, payload any) (*http.Request, []byte) {
	body, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	r := httptest.NewRequest(http.MethodPost, WebhookPath, strings.NewReader(string(body)))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(eventHeader, event)
	r.Header.Set(deliveryHeader, "delivery-1")
	r.Header.Set(signatureHeader, sign(testSecret, body))
	return r, body
}
