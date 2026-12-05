package factory_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/factory"
)

const repoScope = "repo:github/acme/api"

func TestPlanRepoScope(t *testing.T) {
	doc := &config.Export{Version: 1, Objects: []config.ExportObject{
		{Scope: "org", Object: config.ObjMergePolicy, Content: map[string]any{"mode": "draft_only", "trigger_permission": "write"}},
		{Scope: repoScope, Object: config.ObjMergePolicy, Content: map[string]any{"mode": "ask", "trigger_permission": "maintain", "approval_timeout": "30m"}},
		{Scope: repoScope, Object: config.ObjSchedules, Content: map[string]any{"schedules": []any{
			map[string]any{"name": "nightly", "cron": "0 3 * * *", "skill": "flaky-test-hunt"},
		}}},
		{Scope: repoScope, Object: config.ObjEgress, Content: map[string]any{"allow": []any{"proxy.golang.org"}}},
		{Scope: repoScope, Object: config.ObjSkillPrefix + "lint-fix", Content: map[string]any{"files": map[string]any{"SKILL.md": "---\nname: lint-fix\n---\nFix lint.\n"}}},
	}}
	files, kept, notes, err := factory.Plan(doc, repoScope)
	require.NoError(t, err)

	var paths []string
	for _, f := range files {
		paths = append(paths, f.Path)
	}
	assert.Equal(t, []string{"factory.yaml", "schedules.yaml", "skills/lint-fix/SKILL.md"}, paths)
	assert.Contains(t, string(files[0].Data), "mode: ask")
	assert.Contains(t, string(files[0].Data), "approval_timeout: 30m\n", "a duration is written as people type it, not 30m0s")
	assert.NotContains(t, string(files[0].Data), "trigger_permission")
	assert.Equal(t, []string{config.ObjEgress}, kept)
	require.NotEmpty(t, notes)
	assert.Contains(t, notes[0], "trigger_permission maintain is not written")
}

func TestPlanOrgScopeHasOnlySkills(t *testing.T) {
	doc := &config.Export{Version: 1, Objects: []config.ExportObject{
		{Scope: "org", Object: config.ObjMergePolicy, Content: map[string]any{"mode": "ask"}},
		{Scope: "org", Object: config.ObjSchedules, Content: map[string]any{"schedules": []any{
			map[string]any{"name": "nightly", "cron": "0 3 * * *", "skill": "flaky-test-hunt"},
		}}},
	}}
	files, kept, _, err := factory.Plan(doc, "org")
	require.NoError(t, err)
	assert.Empty(t, files)
	assert.Equal(t, []string{config.ObjSchedules, config.ObjMergePolicy}, kept)
}

func TestPlanRefusesUnsafePaths(t *testing.T) {
	doc := &config.Export{Version: 1, Objects: []config.ExportObject{
		{Scope: repoScope, Object: config.ObjSkillPrefix + "lint-fix", Content: map[string]any{"files": map[string]any{"../x": "boom"}}},
	}}
	_, _, _, err := factory.Plan(doc, repoScope)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "would not land inside")
}

func TestMarshalYAMLIndentsByTwo(t *testing.T) {
	out, err := factory.MarshalYAML(map[string]any{"a": map[string]any{"b": []string{"c"}}})
	require.NoError(t, err)
	assert.Equal(t, "a:\n  b:\n    - c\n", string(out))
}

func TestPaths(t *testing.T) {
	assert.Equal(t, ".factory/factory.yaml", factory.FactoryPath)
	assert.Equal(t, ".factory/schedules.yaml", factory.SchedulesPath)
}
