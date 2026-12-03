// Package asana is Asana as an issue tracker: webhooks established with
// the X-Hook-Secret handshake and signed with X-Hook-Signature, and the REST
// API reached with the token of the Asana user or service account kōjō acts
// as.
//
// Asana's documentation: https://developers.asana.com/docs/webhooks-guide
// and https://developers.asana.com/reference.
package asana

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

// DefaultAPIURL is Asana's REST API.
const DefaultAPIURL = "https://app.asana.com/api/1.0"

// Tracker is an Asana workspace.
type Tracker struct {
	cfg  config.Asana
	api  string
	http *http.Client
	log  *slog.Logger

	mu sync.Mutex
	me *user
}

var _ tracker.Tracker = (*Tracker)(nil)

// Option changes how New builds the tracker.
type Option func(*Tracker)

// WithLogger sets the logger.
func WithLogger(l *slog.Logger) Option { return func(t *Tracker) { t.log = l } }

// WithHTTPClient sets the HTTP client of API calls.
func WithHTTPClient(c *http.Client) Option { return func(t *Tracker) { t.http = c } }

// New returns the Asana tracker of a kojo.yaml section.
func New(cfg config.Asana, opts ...Option) (*Tracker, error) {
	if cfg.Token == "" {
		return nil, errors.New("token is required")
	}
	t := &Tracker{cfg: cfg, api: strings.TrimRight(cfg.APIURL, "/"), http: &http.Client{Timeout: 30 * time.Second}, log: slog.Default()}
	if t.api == "" {
		t.api = DefaultAPIURL
	}
	for _, o := range opts {
		o(t)
	}
	return t, nil
}

// Name implements tracker.Tracker.
func (t *Tracker) Name() string { return config.TrackerAsana }

// user is an Asana user as the API's compact record shows it.
type user struct {
	GID  string `json:"gid"`
	Name string `json:"name"`
}

// self returns kōjō's user, read once.
func (t *Tracker) self(ctx context.Context) (*user, error) {
	t.mu.Lock()
	me := t.me
	t.mu.Unlock()
	if me != nil {
		return me, nil
	}
	var u user
	if err := call(ctx, t.http, t.api, t.cfg.Token, http.MethodGet, "/users/me?opt_fields=name", nil, &u); err != nil {
		return nil, err
	}
	if u.GID == "" {
		return nil, errors.New("asana: /users/me returned no user")
	}
	t.mu.Lock()
	t.me = &u
	t.mu.Unlock()
	return &u, nil
}

// Check implements tracker.Tracker: the token reads its own user, and at
// least one webhook secret is configured.
func (t *Tracker) Check(ctx context.Context) error {
	if _, err := t.self(ctx); err != nil {
		return err
	}
	if len(t.cfg.WebhookSecrets) == 0 {
		return errors.New("asana: no webhook secret is configured (trackers.asana.webhook_secrets), so every delivery is refused: kojo setup asana creates the webhooks and writes their secrets")
	}
	return nil
}

// person is an Asana user as kōjō knows them: the email kojo.yaml maps them
// to, or none.
func (t *Tracker) person(u *user) tracker.Person {
	if u == nil {
		return tracker.Person{}
	}
	return tracker.Person{ID: u.GID, Name: u.Name, Email: strings.ToLower(t.cfg.Users[u.GID])}
}

// call makes one API call with a bearer token. Bodies go in and come out in
// Asana's {"data": ...} envelope.
func call(ctx context.Context, c *http.Client, api, token, method, path string, in, out any) error {
	_, err := callRaw(ctx, c, api, token, method, path, in, out)
	return err
}

// callRaw is call that also returns the whole answer, for the fields beside
// "data" (the webhook secret of a new webhook).
func callRaw(ctx context.Context, c *http.Client, api, token, method, path string, in, out any) ([]byte, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(map[string]any{"data": in})
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, api+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, fmt.Errorf("asana: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("asana: %w", err)
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, fmt.Errorf("%w: %s %s", tracker.ErrNotFound, method, strings.SplitN(path, "?", 2)[0])
	case resp.StatusCode/100 != 2:
		var e struct {
			Errors []struct {
				Message string `json:"message"`
			} `json:"errors"`
		}
		_ = json.Unmarshal(raw, &e)
		msg := ""
		if len(e.Errors) > 0 {
			msg = e.Errors[0].Message
		}
		return nil, fmt.Errorf("asana: %s %s: HTTP %d %s", method, strings.SplitN(path, "?", 2)[0], resp.StatusCode, msg)
	}
	if out != nil {
		var env struct {
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil, fmt.Errorf("asana: %w", err)
		}
		if len(env.Data) > 0 {
			if err := json.Unmarshal(env.Data, out); err != nil {
				return nil, fmt.Errorf("asana: %w", err)
			}
		}
	}
	return raw, nil
}
