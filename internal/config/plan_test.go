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

func TestPlanSettingsValidate(t *testing.T) {
	for name, body := range map[string]string{
		"an unknown mode":           `{"mode":"sometimes"}`,
		"skills without a skill":    `{"mode":"skills"}`,
		"skills in another mode":    `{"mode":"always","skills":["fix-bug"]}`,
		"a skill twice":             `{"mode":"skills","skills":["fix-bug","fix-bug"]}`,
		"not a skill name":          `{"mode":"skills","skills":["fix bug"]}`,
		"too many revisions":        `{"max_revisions":11}`,
		"negative revisions":        `{"max_revisions":-1}`,
		"a label over two lines":    `{"label":"kojo\nplan"}`,
		"an unknown key":            `{"mode":"always","auto_approve":true}`,
		"a mode that is not a word": `{"mode":1}`,
	} {
		_, err := config.DecodeObject(config.ObjPlan, []byte(body))
		assert.Error(t, err, name)
	}
	v, err := config.DecodeObject(config.ObjPlan, []byte(`{"mode":"skills","skills":["build-feature"],"label":"needs-plan","max_revisions":5}`))
	require.NoError(t, err)
	s := v.(config.PlanSettings)
	assert.True(t, s.Covers("build-feature"))
	assert.False(t, s.Covers("fix-bug"), "only the skills it lists")
	assert.Equal(t, "needs-plan", s.LabelName())
	assert.Equal(t, 5, s.Revisions())

	assert.True(t, config.PlanSettings{Mode: config.PlanAlways}.Covers("fix-bug"))
	assert.False(t, config.PlanSettings{}.Covers("build-feature"), "off covers nothing")
	assert.Equal(t, config.DefaultPlanLabel, config.PlanSettings{}.LabelName())
	assert.Equal(t, config.DefaultPlanMaxRevisions, config.PlanSettings{}.Revisions())
}

// settings/plan is seeded off. A repository's object replaces the org's,
// and a session keeps the revision it started with.
func TestPlanSettingsOverrideAndPin(t *testing.T) {
	ctx := context.Background()
	m := config.NewManager(memory.New(), nil)
	require.NoError(t, m.Load(ctx))
	tiers := map[string]config.Tier{"fast": {Provider: "mock", Model: "replay"}, "strong": {Provider: "mock", Model: "replay"}}
	boot := &config.Boot{Models: config.Models{Tiers: tiers}}
	boot.ApplyDefaults()
	require.NoError(t, m.Seed(ctx, boot, nil))

	const repo = "github/acme/api"
	assert.Equal(t, config.PlanOff, m.Snapshot(repo).Plan.Mode, "seeded off")
	_, err := m.Put(ctx, store.ScopeOrg, config.ObjPlan, config.PlanSettings{Mode: config.PlanSkills, Skills: []string{"build-feature"}}, "admin", "")
	require.NoError(t, err)
	assert.True(t, m.Snapshot(repo).Plan.Covers("build-feature"))

	_, err = m.Put(ctx, store.RepoScope(repo), config.ObjPlan, config.PlanSettings{Mode: config.PlanAlways}, "admin", "")
	require.NoError(t, err)
	started := m.Snapshot(repo)
	assert.Equal(t, config.PlanAlways, started.Plan.Mode, "the repository's object replaces the org's")
	assert.Equal(t, config.PlanSkills, m.Snapshot("github/acme/web").Plan.Mode, "other repositories keep the org's")

	_, err = m.Put(ctx, store.RepoScope(repo), config.ObjPlan, config.PlanSettings{Mode: config.PlanOff}, "admin", "")
	require.NoError(t, err)
	assert.Equal(t, config.PlanAlways, m.SnapshotAt(ctx, repo, started.Revisions).Plan.Mode, "a session in flight keeps its revision")
	assert.Equal(t, config.PlanOff, m.Snapshot(repo).Plan.Mode)
}
