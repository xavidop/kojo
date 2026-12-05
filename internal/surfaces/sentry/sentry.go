// Package sentry is Sentry as a source of production alerts: an issue alert
// rule whose action is kōjō's internal integration sends a webhook signed
// with the integration's Client Secret, and kōjō reads the alert's issue
// through Sentry's API with a token of the same integration.
//
// Sentry's documentation: https://docs.sentry.io/organization/integrations/integration-platform/webhooks/
// and https://docs.sentry.io/api/events/retrieve-an-issue/.
package sentry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/alerts"
)

// Source is one Sentry organization.
type Source struct {
	cfg  config.Sentry
	http *http.Client
	log  *slog.Logger
}

var _ alerts.Source = (*Source)(nil)

// Option changes how New builds the source.
type Option func(*Source)

// WithLogger sets the logger.
func WithLogger(l *slog.Logger) Option { return func(s *Source) { s.log = l } }

// WithHTTPClient sets the HTTP client of API calls.
func WithHTTPClient(c *http.Client) Option { return func(s *Source) { s.http = c } }

// apiTimeout bounds one API call.
const apiTimeout = 10 * time.Second

// New returns the Sentry source of a kojo.yaml section.
func New(cfg config.Sentry, opts ...Option) (*Source, error) {
	if cfg.Org == "" || cfg.ClientSecret == "" || cfg.Token == "" {
		return nil, errors.New("org, client_secret and token are required")
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = config.DefaultSentryURL
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	s := &Source{cfg: cfg, http: &http.Client{Timeout: apiTimeout}, log: slog.Default()}
	for _, o := range opts {
		o(s)
	}
	return s, nil
}

// Name implements alerts.Source.
func (s *Source) Name() string { return config.AlertSentry }

// Check implements alerts.Source: the token reads its organization.
func (s *Source) Check(ctx context.Context) error {
	return s.get(ctx, "/api/0/organizations/"+url.PathEscape(s.cfg.Org)+"/", nil)
}

// get reads one API path with the token, into out when it is not nil.
func (s *Source) get(ctx context.Context, path string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.cfg.BaseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+s.cfg.Token)
	req.Header.Set("Accept", "application/json")
	resp, err := s.http.Do(req)
	if err != nil {
		return fmt.Errorf("sentry: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("sentry: %w", err)
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("sentry: the token was refused (HTTP %d)", resp.StatusCode)
	case resp.StatusCode == http.StatusNotFound:
		return fmt.Errorf("sentry: %s: HTTP 404, not found", path)
	case resp.StatusCode/100 != 2:
		return fmt.Errorf("sentry: %s: HTTP %d", path, resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("sentry: %s: %w", path, err)
	}
	return nil
}
