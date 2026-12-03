// Package linear is the Linear issue tracker: webhooks signed with HMAC
// (Linear-Signature), and the GraphQL API reached with the personal API key
// of the Linear user kōjō acts as.
//
// Linear's documentation: https://linear.app/developers/webhooks and
// https://linear.app/developers/graphql.
package linear

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/tracker"
)

// DefaultAPIURL is Linear's GraphQL endpoint.
const DefaultAPIURL = "https://api.linear.app/graphql"

// Tracker is a Linear workspace.
type Tracker struct {
	cfg  config.Linear
	api  string
	http *http.Client
	log  *slog.Logger
	now  func() time.Time

	mu sync.Mutex
	me *viewer
}

var _ tracker.Tracker = (*Tracker)(nil)

// Option changes how New builds the tracker.
type Option func(*Tracker)

// WithLogger sets the logger.
func WithLogger(l *slog.Logger) Option { return func(t *Tracker) { t.log = l } }

// WithHTTPClient sets the HTTP client of API calls.
func WithHTTPClient(c *http.Client) Option { return func(t *Tracker) { t.http = c } }

// WithClock sets the clock webhook timestamps are checked against.
func WithClock(now func() time.Time) Option { return func(t *Tracker) { t.now = now } }

// New returns the Linear tracker of a kojo.yaml section.
func New(cfg config.Linear, opts ...Option) (*Tracker, error) {
	if cfg.APIKey == "" || cfg.WebhookSecret == "" {
		return nil, errors.New("api_key and webhook_secret are required")
	}
	t := &Tracker{cfg: cfg, api: cfg.APIURL, http: &http.Client{Timeout: 30 * time.Second}, log: slog.Default(), now: time.Now}
	if t.api == "" {
		t.api = DefaultAPIURL
	}
	for _, o := range opts {
		o(t)
	}
	return t, nil
}

// Name implements tracker.Tracker.
func (t *Tracker) Name() string { return config.TrackerLinear }

// viewer is the Linear user the API key belongs to: kōjō.
type viewer struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
	URL         string `json:"url"`
	Org         struct {
		ID string `json:"id"`
	} `json:"organization"`
}

// self returns kōjō's Linear user, read once.
func (t *Tracker) self(ctx context.Context) (*viewer, error) {
	t.mu.Lock()
	me := t.me
	t.mu.Unlock()
	if me != nil {
		return me, nil
	}
	var out struct {
		Viewer viewer `json:"viewer"`
	}
	if err := t.query(ctx, `query { viewer { id name displayName url organization { id } } }`, nil, &out); err != nil {
		return nil, err
	}
	if out.Viewer.ID == "" {
		return nil, errors.New("linear: the API key has no user")
	}
	t.mu.Lock()
	t.me = &out.Viewer
	t.mu.Unlock()
	return &out.Viewer, nil
}

// Check implements tracker.Tracker: the API key reads its user.
func (t *Tracker) Check(ctx context.Context) error {
	_, err := t.self(ctx)
	return err
}

// gqlError is one error of a GraphQL answer. Linear answers 200 for a query
// that partly failed, so errors are read from the body.
type gqlError struct {
	Message    string `json:"message"`
	Extensions struct {
		Code string `json:"code"`
		Type string `json:"type"`
	} `json:"extensions"`
}

// query runs a GraphQL query or mutation. The personal API key goes in the
// Authorization header as it is: Linear takes no Bearer prefix for one.
func (t *Tracker) query(ctx context.Context, q string, vars map[string]any, out any) error {
	body, err := json.Marshal(map[string]any{"query": q, "variables": vars})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.api, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", t.cfg.APIKey)
	resp, err := t.http.Do(req)
	if err != nil {
		return fmt.Errorf("linear: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("linear: %w", err)
	}
	var env struct {
		Data   json.RawMessage `json:"data"`
		Errors []gqlError      `json:"errors"`
	}
	_ = json.Unmarshal(raw, &env)
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("linear: the API key was refused (HTTP %d)", resp.StatusCode)
	case len(env.Errors) > 0:
		e := env.Errors[0]
		if strings.Contains(strings.ToLower(e.Message), "not found") {
			return fmt.Errorf("%w: %s", tracker.ErrNotFound, e.Message)
		}
		return fmt.Errorf("linear: %s", e.Message)
	case resp.StatusCode/100 != 2:
		return fmt.Errorf("linear: HTTP %d", resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(env.Data, out)
}

// person is a Linear user as kōjō knows them: the email Linear reports, or
// the one kojo.yaml maps the user to.
func (t *Tracker) person(id, name, email string) tracker.Person {
	if mapped := t.cfg.Users[id]; mapped != "" {
		email = mapped
	}
	return tracker.Person{ID: id, Name: name, Email: strings.ToLower(strings.TrimSpace(email))}
}
