package doctor_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/doctor"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
	"github.com/xavidop/kojo/internal/surfaces/alerts"
	"github.com/xavidop/kojo/internal/surfaces/alerts/alertstest"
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
