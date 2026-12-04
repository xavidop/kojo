package doctor_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/doctor"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
	"github.com/xavidop/kojo/internal/surfaces/alerts"
	"github.com/xavidop/kojo/internal/surfaces/alerts/alertstest"
	"github.com/xavidop/kojo/internal/surfaces/datadog"
)

// refusedSource is an alert source whose token does not work.
type refusedSource struct{ *alertstest.Fake }

func (refusedSource) Check(context.Context) error {
	return errors.New("sentry: the token was refused (HTTP 401)")
}

func TestAlertChecks(t *testing.T) {
	ctx := context.Background()
	newConfig := func(repos map[string]config.RepoEntry) *config.Manager {
		st := memory.New()
		cfg := config.NewManager(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
		require.NoError(t, cfg.Load(ctx))
		_, err := cfg.Put(ctx, store.ScopeOrg, config.ObjRepos, config.Repos{Repos: repos}, "test", "")
		require.NoError(t, err)
		return cfg
	}
	mapped := newConfig(map[string]config.RepoEntry{
		"forgejo/acme/api": {Enabled: true, Alerts: []config.AlertSource{{Source: "sentry", Project: "api"}}}})
	unmapped := newConfig(map[string]config.RepoEntry{
		"forgejo/acme/api": {Enabled: true},
		"forgejo/acme/old": {Enabled: false, Alerts: []config.AlertSource{{Source: "sentry", Project: "old"}}}})

	r := doctor.Run(ctx, doctor.Deps{Config: mapped, Alerts: map[string]alerts.Source{"sentry": alertstest.New("sentry")}})
	assert.Equal(t, doctor.OK, status(r, "alerts sentry"))
	r = doctor.Run(ctx, doctor.Deps{Config: unmapped, Alerts: map[string]alerts.Source{"sentry": alertstest.New("sentry")}})
	assert.Equal(t, doctor.Warn, status(r, "alerts sentry"), "only a disabled repository takes its alerts")
	r = doctor.Run(ctx, doctor.Deps{Config: mapped, Alerts: map[string]alerts.Source{"sentry": refusedSource{alertstest.New("sentry")}}})
	assert.Equal(t, doctor.Fail, status(r, "alerts sentry"))
}

// fakeDatadog is the Datadog adapter against a fake of the two calls its
// check makes, as Datadog's OpenAPI descriptions specify them: Validate
// (v1) and SearchIssues (v2), which answers searchStatus when it is set.
func fakeDatadog(t *testing.T, searchStatus int) alerts.Source {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Header.Get("DD-API-KEY") != "api-key":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"errors":["Forbidden"]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/validate":
			_, _ = w.Write([]byte(`{"valid":true}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/error-tracking/issues/search" && searchStatus != 0:
			w.WriteHeader(searchStatus)
			_, _ = w.Write([]byte(`{"errors":["Forbidden"]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/error-tracking/issues/search":
			_, _ = w.Write([]byte(`{"data":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	s, err := datadog.New(config.Datadog{BaseURL: srv.URL, APIKey: "api-key", AppKey: "app-key", WebhookSecret: strings.Repeat("s", 32)})
	require.NoError(t, err)
	return s
}

func TestDatadogAlertChecks(t *testing.T) {
	ctx := context.Background()
	st := memory.New()
	cfg := config.NewManager(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, cfg.Load(ctx))
	put := func(src string) {
		_, err := cfg.Put(ctx, store.ScopeOrg, config.ObjRepos, config.Repos{Repos: map[string]config.RepoEntry{
			"forgejo/acme/api": {Enabled: true, Alerts: []config.AlertSource{{Source: src, Project: "api"}}}}}, "test", "")
		require.NoError(t, err)
	}
	put("datadog")

	find := func(r *doctor.Report) doctor.Check {
		for _, c := range r.Checks {
			if c.Name == "alerts datadog" {
				return c
			}
		}
		t.Fatal("no alerts datadog check")
		return doctor.Check{}
	}
	c := find(doctor.Run(ctx, doctor.Deps{Config: cfg, Alerts: map[string]alerts.Source{"datadog": fakeDatadog(t, 0)}}))
	assert.Equal(t, doctor.OK, c.Status, c.Detail)
	assert.Equal(t, "the keys work; 1 enabled repositories take its alerts", c.Detail)

	c = find(doctor.Run(ctx, doctor.Deps{Config: cfg, Alerts: map[string]alerts.Source{"datadog": fakeDatadog(t, http.StatusForbidden)}}))
	assert.Equal(t, doctor.Fail, c.Status)
	assert.Contains(t, c.Detail, "error_tracking_read", "a key that cannot read Error Tracking")

	// A Sentry entry does not take Datadog's alerts.
	put("sentry")
	c = find(doctor.Run(ctx, doctor.Deps{Config: cfg, Alerts: map[string]alerts.Source{"datadog": fakeDatadog(t, 0)}}))
	assert.Equal(t, doctor.Warn, c.Status)
	assert.Contains(t, c.Detail, "map a service in the repos object")
}
