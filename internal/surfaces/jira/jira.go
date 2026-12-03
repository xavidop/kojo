// Package jira is Jira Cloud as an issue tracker: webhooks signed with the
// webhook's secret (X-Hub-Signature), and the REST API v3 reached with the
// API token of the Atlassian account kōjō acts as.
//
// Atlassian's documentation:
// https://developer.atlassian.com/cloud/jira/platform/webhooks/ and
// https://developer.atlassian.com/cloud/jira/platform/rest/v3/.
package jira

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/tracker"
)

// Tracker is a Jira Cloud site.
type Tracker struct {
	cfg  config.Jira
	base string
	http *http.Client
	log  *slog.Logger

	mu sync.Mutex
	me *account
}

var _ tracker.Tracker = (*Tracker)(nil)

// Option changes how New builds the tracker.
type Option func(*Tracker)

// WithLogger sets the logger.
func WithLogger(l *slog.Logger) Option { return func(t *Tracker) { t.log = l } }

// WithHTTPClient sets the HTTP client of API calls.
func WithHTTPClient(c *http.Client) Option { return func(t *Tracker) { t.http = c } }

// New returns the Jira tracker of a kojo.yaml section.
func New(cfg config.Jira, opts ...Option) (*Tracker, error) {
	if cfg.BaseURL == "" || cfg.Email == "" || cfg.APIToken == "" || cfg.WebhookSecret == "" {
		return nil, errors.New("base_url, email, api_token and webhook_secret are required")
	}
	u, err := url.Parse(cfg.BaseURL)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("base_url %q is not a URL", cfg.BaseURL)
	}
	t := &Tracker{cfg: cfg, base: strings.TrimRight(cfg.BaseURL, "/"), http: &http.Client{Timeout: 30 * time.Second}, log: slog.Default()}
	for _, o := range opts {
		o(t)
	}
	return t, nil
}

// Name implements tracker.Tracker.
func (t *Tracker) Name() string { return config.TrackerJira }

// account is an Atlassian account as the REST API shows it. It carries no
// email kōjō relies on: webhooks leave it out, and the API hides it unless
// the person chose to show it.
type account struct {
	AccountID   string `json:"accountId"`
	DisplayName string `json:"displayName"`
	AccountType string `json:"accountType"`
}

// self returns kōjō's account, read once.
func (t *Tracker) self(ctx context.Context) (*account, error) {
	t.mu.Lock()
	me := t.me
	t.mu.Unlock()
	if me != nil {
		return me, nil
	}
	var a account
	if err := t.do(ctx, http.MethodGet, "/rest/api/3/myself", nil, &a); err != nil {
		return nil, err
	}
	if a.AccountID == "" {
		return nil, errors.New("jira: /myself returned no account")
	}
	t.mu.Lock()
	t.me = &a
	t.mu.Unlock()
	return &a, nil
}

// Check implements tracker.Tracker: the token reads its own account.
func (t *Tracker) Check(ctx context.Context) error {
	_, err := t.self(ctx)
	return err
}

// person is an Atlassian account as kōjō knows it: the email kojo.yaml maps
// it to, or none.
func (t *Tracker) person(a *account) tracker.Person {
	if a == nil {
		return tracker.Person{}
	}
	return tracker.Person{ID: a.AccountID, Name: a.DisplayName, Email: strings.ToLower(t.cfg.Users[a.AccountID])}
}

// do calls the REST API with basic authentication (the account's email and
// API token).
func (t *Tracker) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, t.base+path, body)
	if err != nil {
		return err
	}
	req.SetBasicAuth(t.cfg.Email, t.cfg.APIToken)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := t.http.Do(req)
	if err != nil {
		return fmt.Errorf("jira: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("jira: %w", err)
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return fmt.Errorf("%w: %s %s", tracker.ErrNotFound, method, path)
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("jira: the account's email and API token were refused for %s %s (HTTP %d)", method, path, resp.StatusCode)
	case resp.StatusCode/100 != 2:
		var e struct {
			ErrorMessages []string          `json:"errorMessages"`
			Errors        map[string]string `json:"errors"`
		}
		_ = json.Unmarshal(raw, &e)
		msg := strings.Join(e.ErrorMessages, "; ")
		for k, v := range e.Errors {
			msg = strings.TrimPrefix(msg+"; "+k+": "+v, "; ")
		}
		return fmt.Errorf("jira: %s %s: HTTP %d %s", method, path, resp.StatusCode, msg)
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// browse is the address of an issue in Jira's web UI.
func (t *Tracker) browse(key string) string { return t.base + "/browse/" + url.PathEscape(key) }
