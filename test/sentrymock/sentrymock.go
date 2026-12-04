// Package sentrymock is a fake of the part of Sentry's web API that kōjō
// reads (internal/surfaces/sentry): an organization and its issues. The
// development stacks run it (cmd/sentrymock) as alerts.sentry.base_url, so
// an alert that the end-to-end scenarios deliver is enriched as Sentry
// would enrich it, with no Sentry account.
//
// Every issue whose ID is a number exists in the configured organization:
// its short ID is the prefix followed by the number, it is unresolved, and
// it was seen 3 times by 2 users. The API answers only the configured
// bearer token. Webhook deliveries are not sent from here: the scenarios
// sign and send them themselves, so they can also send a bad signature.
package sentrymock

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// DefaultShortIDPrefix starts every issue's short ID when Options sets none.
const DefaultShortIDPrefix = "E2E-"

// Options configures the mock.
type Options struct {
	// Org is the organization slug the API answers for. Required.
	Org string
	// Token is the only bearer token the API accepts; any token when empty.
	Token string
	// ShortIDPrefix starts each issue's short ID (DefaultShortIDPrefix when
	// empty).
	ShortIDPrefix string
	Logger        *slog.Logger
}

// Mock is the fake API, an http.Handler.
type Mock struct {
	opts Options
	mux  *http.ServeMux
	now  func() time.Time

	mu    sync.Mutex
	reads map[string]int // issue ID -> how many times it was read
}

// New returns the mock.
func New(o Options) *Mock {
	if o.ShortIDPrefix == "" {
		o.ShortIDPrefix = DefaultShortIDPrefix
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	m := &Mock{opts: o, mux: http.NewServeMux(), now: time.Now, reads: map[string]int{}}
	m.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	m.mux.HandleFunc("GET /api/0/organizations/{org}/{$}", m.organization)
	m.mux.HandleFunc("GET /api/0/organizations/{org}/issues/{id}/{$}", m.issue)
	return m
}

func (m *Mock) ServeHTTP(w http.ResponseWriter, r *http.Request) { m.mux.ServeHTTP(w, r) }

// Reads reports how many times the API answered for the issue.
func (m *Mock) Reads(id string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reads[id]
}

// authorized answers 401 and returns false unless the request carries the
// token, and 404 unless it names the organization.
func (m *Mock) authorized(w http.ResponseWriter, r *http.Request) bool {
	if m.opts.Token != "" && r.Header.Get("Authorization") != "Bearer "+m.opts.Token {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"detail": "Invalid token"})
		return false
	}
	if r.PathValue("org") != m.opts.Org {
		writeJSON(w, http.StatusNotFound, map[string]string{"detail": "The requested resource does not exist"})
		return false
	}
	return true
}

func (m *Mock) organization(w http.ResponseWriter, r *http.Request) {
	if !m.authorized(w, r) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": "1", "slug": m.opts.Org, "name": m.opts.Org})
}

func (m *Mock) issue(w http.ResponseWriter, r *http.Request) {
	if !m.authorized(w, r) {
		return
	}
	id := r.PathValue("id")
	if !digits(id) {
		writeJSON(w, http.StatusNotFound, map[string]string{"detail": "The requested resource does not exist"})
		return
	}
	m.mu.Lock()
	m.reads[id]++
	m.mu.Unlock()
	m.opts.Logger.Info("sentrymock: issue read", "issue", id)
	now := m.now().UTC().Truncate(time.Second)
	writeJSON(w, http.StatusOK, map[string]any{
		"id":        id,
		"shortId":   m.opts.ShortIDPrefix + id,
		"permalink": "http://" + r.Host + "/organizations/" + m.opts.Org + "/issues/" + id + "/",
		"status":    "unresolved",
		"count":     "3", // Sentry sends the count as a string
		"userCount": 2,
		"firstSeen": now.Add(-time.Hour).Format(time.RFC3339),
		"lastSeen":  now.Format(time.RFC3339),
	})
}

func digits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
