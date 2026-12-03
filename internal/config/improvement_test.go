package config_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
)

func TestImprovementSettingsValidate(t *testing.T) {
	for name, body := range map[string]string{
		"one data point":    `{"enabled":true,"min_evidence":1}`,
		"too much evidence": `{"enabled":true,"min_evidence":1001}`,
		"a window too long": `{"window_days":366}`,
		"a cooldown < 0":    `{"cooldown_days":-1}`,
		"a skill twice":     `{"skills":["fix-bug","fix-bug"]}`,
		"not a skill name":  `{"skills":["fix bug"]}`,
		"an unknown key":    `{"enabled":true,"auto_approve":true}`,
	} {
		_, err := config.DecodeObject(config.ObjImprovement, []byte(body))
		assert.Error(t, err, name)
	}
	v, err := config.DecodeObject(config.ObjImprovement, []byte(`{"enabled":true,"skills":["fix-bug"],"min_evidence":2,"notify":"slack:C1"}`))
	require.NoError(t, err)
	s := v.(config.ImprovementSettings)
	assert.True(t, s.Covers("fix-bug"))
	assert.False(t, s.Covers("triage"), "only the skills it lists")
	assert.True(t, config.ImprovementSettings{Enabled: true}.Covers("triage"), "no list covers every skill")
	assert.False(t, config.ImprovementSettings{Skills: []string{"fix-bug"}}.Covers("fix-bug"), "nothing is covered while it is off")
}

// Self-improvement is seeded off, and each scope has its own object: a
// repository does not inherit the org's.
func TestImprovementIsOffAndPerScope(t *testing.T) {
	ctx := context.Background()
	m := config.NewManager(memory.New(), nil)
	require.NoError(t, m.Load(ctx))
	tiers := map[string]config.Tier{"fast": {Provider: "mock", Model: "replay"}, "strong": {Provider: "mock", Model: "replay"}}
	boot := &config.Boot{Models: config.Models{Tiers: tiers}}
	boot.ApplyDefaults()
	require.NoError(t, m.Seed(ctx, boot, nil))

	org := m.Improvement(store.ScopeOrg)
	assert.False(t, org.Enabled, "seeded off")
	assert.Equal(t, config.DefaultMinEvidence, org.MinEvidence)
	assert.Equal(t, config.DefaultWindowDays, org.WindowDays)
	assert.Equal(t, config.DefaultCooldownDays, org.CooldownDays)
	assert.Empty(t, m.ImprovementScopes())

	_, err := m.Put(ctx, store.ScopeOrg, config.ObjImprovement, config.ImprovementSettings{Enabled: true, MinEvidence: 4}, "admin", "")
	require.NoError(t, err)
	assert.True(t, m.Improvement(store.ScopeOrg).Enabled)
	assert.Equal(t, 4, m.Improvement(store.ScopeOrg).MinEvidence)
	repo := store.RepoScope("github/acme/api")
	assert.False(t, m.Improvement(repo).Enabled, "a repository does not inherit the org's")
	assert.Equal(t, []string{store.ScopeOrg}, m.ImprovementScopes())

	_, err = m.Put(ctx, repo, config.ObjImprovement, config.ImprovementSettings{Enabled: true}, "admin", "")
	require.NoError(t, err)
	assert.Equal(t, []string{store.ScopeOrg, repo}, m.ImprovementScopes())
	_, err = m.Put(ctx, store.ScopeOrg, config.ObjImprovement, config.ImprovementSettings{}, "admin", "")
	require.NoError(t, err)
	assert.Equal(t, []string{repo}, m.ImprovementScopes(), "turned off for the org, still on for the repository")
}
