// Package datadog is Datadog Error Tracking as a source of production
// alerts. An Error Tracking monitor, grouped by issue and service, notifies
// a webhook of Datadog's Webhooks integration; the webhook's payload is a
// template of Datadog's variables that carries the event's and the
// monitor's IDs and the tags of the group that fired, and no text. kōjō
// reads the issue and a sample of its stack trace through Datadog's API
// with an API key and an application key that can read Error Tracking.
//
// Datadog does not sign webhooks. The webhook sends a secret in a custom
// header (from a custom variable hidden from view), and a delivery without
// it is refused.
//
// Datadog's documentation: https://docs.datadoghq.com/integrations/webhooks/,
// https://docs.datadoghq.com/monitors/types/error_tracking/ and the v2 API's
// "Get the details of an error tracking issue". What the adapter assumes
// beyond them is in assumptions.go.
package datadog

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
	"sync"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/alerts"
)

// Source is one Datadog organization.
type Source struct {
	cfg  config.Datadog
	api  string
	http *http.Client
	log  *slog.Logger
	now  func() time.Time

	mu sync.Mutex
	// warned are the monitors whose deliveries named no issue or service,
	// so that each is logged once.
	warned map[string]bool
}

var _ alerts.Source = (*Source)(nil)

// Option changes how New builds the source.
type Option func(*Source)

// WithLogger sets the logger.
func WithLogger(l *slog.Logger) Option { return func(s *Source) { s.log = l } }

// WithHTTPClient sets the HTTP client of API calls. New uses a copy that
// follows no redirect.
func WithHTTPClient(c *http.Client) Option { return func(s *Source) { s.http = c } }

// WithClock sets the clock the doctor's search window is read from.
func WithClock(now func() time.Time) Option { return func(s *Source) { s.now = now } }

// apiTimeout bounds one API call.
const apiTimeout = 10 * time.Second

// maxAnswer bounds an API answer. An issue's samples carry their raw event,
// which kōjō does not read but has to receive.
const maxAnswer = 8 << 20

// New returns the Datadog source of a kojo.yaml section.
func New(cfg config.Datadog, opts ...Option) (*Source, error) {
	if cfg.APIKey == "" || cfg.AppKey == "" || cfg.WebhookSecret == "" {
		return nil, errors.New("api_key, app_key and webhook_secret are required")
	}
	s := &Source{cfg: cfg, api: cfg.APIURL(), http: &http.Client{Timeout: apiTimeout}, log: slog.Default(), now: time.Now,
		warned: map[string]bool{}}
	for _, o := range opts {
		o(s)
	}
	// Redirects are not followed, whichever client is used: Go's client
	// sends custom headers, the keys included, on to the address a
	// redirect names, whatever its host. A 3xx is then an answer like any
	// other that is not 2xx, an error.
	c := *s.http
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	s.http = &c
	return s, nil
}

// Name implements alerts.Source.
func (s *Source) Name() string { return config.AlertDatadog }

// Check implements alerts.Source: the API key is valid ("Validate API
// key"), and the application key can read Error Tracking: a search for the
// issues of the last minute of a service that does not exist, which reads
// nothing and needs error_tracking_read.
func (s *Source) Check(ctx context.Context) error {
	var v struct {
		Valid bool `json:"valid"`
	}
	if err := s.call(ctx, http.MethodGet, "/api/v1/validate", nil, nil, false, &v); err != nil {
		var ae *apiError
		if errors.As(err, &ae) && (ae.Status == http.StatusForbidden || ae.Status == http.StatusUnauthorized) {
			return fmt.Errorf("datadog: the API key was refused (HTTP %d): check api_key and site", ae.Status)
		}
		return err
	}
	if !v.Valid {
		return errors.New("datadog: the API key is not valid: check api_key and site")
	}
	now := s.now()
	search := map[string]any{"data": map[string]any{"type": "search_request", "attributes": map[string]any{
		"query": "service:" + probeService, "from": now.Add(-time.Minute).UnixMilli(), "to": now.UnixMilli(), "persona": "ALL"}}}
	if err := s.call(ctx, http.MethodPost, "/api/v2/error-tracking/issues/search", nil, search, true, nil); err != nil {
		var ae *apiError
		if errors.As(err, &ae) && (ae.Status == http.StatusForbidden || ae.Status == http.StatusUnauthorized) {
			return fmt.Errorf("datadog: the application key cannot read Error Tracking (HTTP %d): "+
				"it needs the error_tracking_read permission (check app_key)", ae.Status)
		}
		return err
	}
	return nil
}

// probeService is the service Check searches the issues of: a name no
// service has, so the search finds nothing.
const probeService = "kojo-doctor-probe"

// apiError is an answer other than 2xx.
type apiError struct {
	Status int
	Path   string
	// Detail is the first of Datadog's error messages, if it gave one.
	Detail string
}

var _ alerts.StatusError = (*apiError)(nil)

// HTTPStatus implements alerts.StatusError.
func (e *apiError) HTTPStatus() int { return e.Status }

func (e *apiError) Error() string {
	msg := fmt.Sprintf("datadog: %s: HTTP %d", e.Path, e.Status)
	switch e.Status {
	case http.StatusNotFound:
		msg += ", not found"
	case http.StatusTooManyRequests:
		msg += ", rate limited"
	}
	if e.Detail != "" {
		msg += ": " + e.Detail
	}
	return msg
}

// call makes one API call with the API key, and with the application key
// when app is set. body, when not nil, is sent as JSON; the answer is read
// into out when it is not nil. The keys go only into the request's headers.
func (s *Source) call(ctx context.Context, method, path string, query url.Values, body any, app bool, out any) error {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	target := s.api + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, rd)
	if err != nil {
		return err
	}
	req.Header.Set("DD-API-KEY", s.cfg.APIKey)
	if app {
		req.Header.Set("DD-APPLICATION-KEY", s.cfg.AppKey)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return fmt.Errorf("datadog: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer+1))
	if err != nil {
		return fmt.Errorf("datadog: %s: %w", path, err)
	}
	if resp.StatusCode/100 != 2 {
		return &apiError{Status: resp.StatusCode, Path: path, Detail: errorDetail(raw)}
	}
	if len(raw) > maxAnswer {
		return fmt.Errorf("datadog: %s: the answer is larger than %d MiB", path, maxAnswer>>20)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("datadog: %s: %w", path, err)
	}
	return nil
}

// errorDetail is the first message of an error answer: {"errors": ["..."]}
// (APIErrorResponse) or JSON:API's {"errors": [{"detail": "..."}]}, one
// line of at most 200 bytes.
func errorDetail(raw []byte) string {
	var plain struct {
		Errors []string `json:"errors"`
	}
	if json.Unmarshal(raw, &plain) == nil && len(plain.Errors) > 0 {
		return oneLine(plain.Errors[0], 200)
	}
	var jsonapi struct {
		Errors []struct {
			Title  string `json:"title"`
			Detail string `json:"detail"`
		} `json:"errors"`
	}
	if json.Unmarshal(raw, &jsonapi) == nil && len(jsonapi.Errors) > 0 {
		e := jsonapi.Errors[0]
		if e.Detail != "" {
			return oneLine(e.Detail, 200)
		}
		return oneLine(e.Title, 200)
	}
	return ""
}
