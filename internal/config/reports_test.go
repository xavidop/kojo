package config_test

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
)

func TestReportSettingsValidate(t *testing.T) {
	for name, body := range map[string]string{
		"an unknown mode":   `{"mode":"public"}`,
		"a TTL too short":   `{"ttl":"30m"}`,
		"a TTL too long":    `{"ttl":"8761h"}`,
		"not a duration":    `{"ttl":"a month"}`,
		"an unknown key":    `{"mode":"all","private":true}`,
		"a mode of another": `{"mode":"draft_only"}`,
	} {
		_, err := config.DecodeObject(config.ObjReports, []byte(body))
		assert.Error(t, err, name)
	}
	v, err := config.DecodeObject(config.ObjReports, []byte(`{"mode":"all","ttl":"72h"}`))
	require.NoError(t, err)
	s := v.(config.ReportSettings)
	assert.Equal(t, config.ReportsAll, s.ModeOrDefault())
	assert.Equal(t, 72*time.Hour, s.Lifetime())

	var empty config.ReportSettings
	assert.Equal(t, config.ReportsPublicRepos, empty.ModeOrDefault(), "public repositories by default")
	assert.Equal(t, 30*24*time.Hour, empty.Lifetime())
}

// A repository's settings/reports overrides the org's key by key, and the
// seed writes the default.
func TestReportSettingsPerRepository(t *testing.T) {
	ctx := context.Background()
	st := memory.New()
	m := config.NewManager(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, m.Load(ctx))
	tiers := map[string]config.Tier{"fast": {Provider: "mock", Model: "replay"}, "strong": {Provider: "mock", Model: "replay"}}
	boot := &config.Boot{Models: config.Models{Tiers: tiers}}
	boot.ApplyDefaults()
	require.NoError(t, m.Seed(ctx, boot, nil))
	rev, ok := m.Active(store.ScopeOrg, config.ObjReports)
	require.True(t, ok, "seeded")
	assert.JSONEq(t, `{}`, string(rev.Content))
	assert.Equal(t, config.ReportsPublicRepos, m.Reports("github/acme/api").ModeOrDefault())

	_, err := m.Put(ctx, store.ScopeOrg, config.ObjReports, config.ReportSettings{Mode: config.ReportsOff, TTL: config.Duration(48 * time.Hour)}, "admin", "")
	require.NoError(t, err)
	_, err = m.Put(ctx, store.RepoScope("github/acme/private"), config.ObjReports, config.ReportSettings{Mode: config.ReportsAll}, "admin", "")
	require.NoError(t, err)

	assert.Equal(t, config.ReportsOff, m.Reports("github/acme/api").ModeOrDefault())
	got := m.Reports("github/acme/private")
	assert.Equal(t, config.ReportsAll, got.ModeOrDefault(), "the repository's mode")
	assert.Equal(t, 48*time.Hour, got.Lifetime(), "the org's TTL, which the repository does not set")
}
