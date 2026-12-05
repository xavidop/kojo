package config_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/xavidop/kojo/internal/config"
)

func TestSkillListJSON(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]config.SkillList{
		`"review-pr"`:               {"review-pr"},
		`["review-pr","docs-sync"]`: {"review-pr", "docs-sync"},
		`null`:                      nil,
	} {
		var got config.SkillList
		require.NoError(t, json.Unmarshal([]byte(in), &got), in)
		assert.Equal(t, want, got, in)
	}
	var bad config.SkillList
	assert.Error(t, json.Unmarshal([]byte(`5`), &bad))

	one, err := json.Marshal(config.SkillList{"review-pr"})
	require.NoError(t, err)
	assert.JSONEq(t, `"review-pr"`, string(one), "one skill reads and exports as before lists")
	two, err := json.Marshal(config.SkillList{"review-pr", "docs-sync"})
	require.NoError(t, err)
	assert.JSONEq(t, `["review-pr","docs-sync"]`, string(two))

	assert.Equal(t, "review-pr", config.SkillList{"review-pr", "docs-sync"}.First())
	assert.Empty(t, config.SkillList(nil).First())
}

func TestSkillListYAML(t *testing.T) {
	t.Parallel()
	var v struct {
		Auto map[string]config.SkillList `yaml:"auto"`
	}
	require.NoError(t, yaml.Unmarshal([]byte("auto:\n  pr_opened: [review-pr, docs-sync]\n  issue_opened: triage\n"), &v))
	assert.Equal(t, config.SkillList{"review-pr", "docs-sync"}, v.Auto["pr_opened"])
	assert.Equal(t, config.SkillList{"triage"}, v.Auto["issue_opened"])
	out, err := yaml.Marshal(v)
	require.NoError(t, err)
	assert.Contains(t, string(out), "issue_opened: triage")
	assert.Error(t, yaml.Unmarshal([]byte("auto:\n  pr_opened: {a: b}\n"), &v))
}

func TestDecodeReposAuto(t *testing.T) {
	t.Parallel()
	decode := func(auto string) error {
		_, err := config.DecodeObject(config.ObjRepos, []byte(`{"repos": {"github/acme/api": {"enabled": true, "auto": `+auto+`}}}`))
		return err
	}
	require.NoError(t, decode(`{"pr_opened": ["review-pr", "docs-sync"]}`))
	require.NoError(t, decode(`{"pr_opened": "review-pr"}`))
	for auto, msg := range map[string]string{
		`{"pr_opened": []}`:         "event pr_opened names no skill",
		`{"pr_opened": ""}`:         "event pr_opened names no skill",
		`{"pr_opened": ["a", ""]}`:  "event pr_opened names no skill",
		`{"pr_opened": ["a", "a"]}`: "lists a twice",
	} {
		err := decode(auto)
		require.Error(t, err, auto)
		assert.Contains(t, err.Error(), msg, auto)
	}
}

// on_merge may name the repository itself: the session then runs there,
// after the merge.
func TestDecodeReposOnMergeAcceptsItself(t *testing.T) {
	t.Parallel()
	_, err := config.DecodeObject(config.ObjRepos, []byte(`{"repos": {"github/acme/api": {"enabled": true,
		"on_merge": [{"skill": "docs-sync", "repos": ["github/acme/api"]}]}}}`))
	require.NoError(t, err)
}
