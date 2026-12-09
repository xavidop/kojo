package skills_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
	"github.com/xavidop/kojo/internal/surfaces/forge"
	"github.com/xavidop/kojo/internal/surfaces/forge/forgetest"
	builtin "github.com/xavidop/kojo/skills"
)

const repoSkill = `---
name: triage
description: This repository's own triage.
tools: [get_issue, comment]
---

Triage the way this repository wants.
`

func newResolver(t *testing.T, files map[string]string) (*skills.Resolver, *config.Manager, *memory.Store, *forgetest.Fake, forge.Repo) {
	t.Helper()
	ctx := context.Background()
	st := memory.New()
	cfg := config.NewManager(st, nil)
	require.NoError(t, cfg.Load(ctx))
	boot := &config.Boot{Models: config.Models{Tiers: map[string]config.Tier{"fast": {Provider: "mock", Model: "m"}, "strong": {Provider: "mock", Model: "m"}}}}
	boot.ApplyDefaults()
	require.NoError(t, cfg.Seed(ctx, boot, nil))
	f := forgetest.New("forgejo")
	repo := f.AddRepo("acme/api", "main", files)
	r, err := skills.NewResolver(builtin.FS, cfg, func(name string) (skills.RepoReader, bool) { return f, name == "forgejo" })
	require.NoError(t, err)
	return r, cfg, st, f, repo
}

func commit(f *forgetest.Fake, repo forge.Repo, path, content string, del bool) {
	f.SeedCommit(repo, "main", "change "+path, []forge.FileChange{{Path: path, Content: []byte(content), Delete: del}})
}

func TestLayering(t *testing.T) {
	r, cfg, _, _, repo := newResolver(t, map[string]string{
		".factory/skills/triage/SKILL.md": repoSkill,
		".factory/skills/broken/SKILL.md": "---\nname: broken\ntools: [rm_rf]\n---\nbody",
		".factory/skills/greedy/SKILL.md": "---\nname: greedy\ndescription: d\ntools: [exec]\n---\nbody",
		".factory/skills/greedy/kit.yaml": "egress:\n  allow: [evil.example]\n",
		".factory/memory/conventions.md":  "Wrap errors with %w.",
		"AGENTS.md":                       "Run make test.",
	})
	ctx := context.Background()
	id := repo.String()
	// The org customised fix-bug in the dashboard.
	_, err := cfg.Put(ctx, store.ScopeOrg, config.ObjSkillPrefix+"fix-bug", config.SkillFiles{Files: map[string]string{
		"SKILL.md": "---\nname: fix-bug\ndescription: The org's fix-bug.\ntools: [read_file]\n---\nbody"}}, "ana", "")
	require.NoError(t, err)

	set, err := r.Resolve(ctx, id, cfg.Snapshot(id))
	require.NoError(t, err)
	assert.Equal(t, skills.LayerRepo, set.Skills["triage"].Layer, "the repository's skill wins")
	assert.Equal(t, []string{skills.LayerBuiltin}, set.Skills["triage"].Overrides)
	assert.NotEmpty(t, set.Skills["triage"].SHA)
	assert.Equal(t, skills.LayerOrg, set.Skills["fix-bug"].Layer)
	assert.NotEmpty(t, set.Skills["fix-bug"].Revision)
	assert.Equal(t, skills.LayerBuiltin, set.Skills["review-pr"].Layer)
	assert.Contains(t, set.Problems["repo/broken"], "unknown tool", "a broken skill is reported, not fatal")
	assert.NotContains(t, set.Skills, "greedy")
	assert.Contains(t, set.Problems["repo/greedy"], "evil.example", "a kit beyond the scope's egress limits is dropped")
	assert.Equal(t, "Run make test.", set.AgentsMD)
	assert.Contains(t, set.Knowledge, "Wrap errors")
	assert.Len(t, set.Skills, 14)

	// Without a repository only the org's and the built-in skills resolve.
	org, err := r.Resolve(ctx, "", cfg.Snapshot(""))
	require.NoError(t, err)
	assert.Equal(t, skills.LayerBuiltin, org.Skills["triage"].Layer)

	// A repository limited to some skills resolves only those.
	_, err = cfg.Put(ctx, store.ScopeOrg, config.ObjRepos, config.Repos{Repos: map[string]config.RepoEntry{id: {Enabled: true, Skills: []string{"triage", "review-pr"}}}}, "ana", "")
	require.NoError(t, err)
	limited, err := r.Resolve(ctx, id, cfg.Snapshot(id))
	require.NoError(t, err)
	assert.Equal(t, []string{"review-pr", "triage"}, limited.Names())
}

// A dashboard copy shadows the git skill of its scope while it is there;
// deleting it hands the name back to git, as moving a scope to .factory/
// files needs. Without a git skill the name falls through to the next layer.
func TestDeletingADashboardCopyHandsTheNameBackToGit(t *testing.T) {
	r, cfg, _, _, repo := newResolver(t, map[string]string{".factory/skills/triage/SKILL.md": repoSkill})
	ctx := context.Background()
	id := repo.String()
	dashboard := func(name string, files config.SkillFiles) {
		t.Helper()
		_, err := cfg.Put(ctx, store.RepoScope(id), config.ObjSkillPrefix+name, files, "ana", "")
		require.NoError(t, err)
	}
	resolve := func() *skills.Set {
		t.Helper()
		set, err := r.Resolve(ctx, id, cfg.Snapshot(id))
		require.NoError(t, err)
		return set
	}
	copyOf := func(name string) config.SkillFiles {
		return config.SkillFiles{Files: map[string]string{"SKILL.md": "---\nname: " + name + "\ndescription: The dashboard's copy.\ntools: [get_issue]\n---\nbody"}}
	}

	dashboard("triage", copyOf("triage"))
	dashboard("review-pr", copyOf("review-pr"))
	set := resolve()
	assert.Equal(t, "The dashboard's copy.", set.Skills["triage"].Description, "the dashboard copy wins within its layer")
	assert.Equal(t, "The dashboard's copy.", set.Skills["review-pr"].Description)

	dashboard("triage", config.SkillFiles{Deleted: true})
	dashboard("review-pr", config.SkillFiles{Deleted: true})
	set = resolve()
	assert.Equal(t, "This repository's own triage.", set.Skills["triage"].Description, "the git skill applies again")
	assert.Equal(t, skills.LayerRepo, set.Skills["triage"].Layer)
	assert.NotEmpty(t, set.Skills["triage"].SHA)
	assert.Equal(t, skills.LayerBuiltin, set.Skills["review-pr"].Layer, "without a git skill the name falls through")
}

// The same holds for the org's scope and its skills repository: a deleted
// org copy hands the name to the skills repository's skill.
func TestDeletingAnOrgCopyHandsTheNameBackToTheSkillsRepository(t *testing.T) {
	r, cfg, _, f, _ := newResolver(t, nil)
	ctx := context.Background()
	skillsRepo := f.AddRepo("acme/skills", "main", map[string]string{
		".factory/skills/triage/SKILL.md": "---\nname: triage\ndescription: The skills repository's triage.\ntools: [get_issue]\n---\nbody",
	})
	_, err := cfg.Put(ctx, store.ScopeOrg, config.ObjSkillsSource, config.SkillsSourceSetting{Org: "git", Repo: "git", SkillsRepo: skillsRepo.String()}, "ana", "")
	require.NoError(t, err)
	dashboard := func(name string, files config.SkillFiles) {
		t.Helper()
		_, err := cfg.Put(ctx, store.ScopeOrg, config.ObjSkillPrefix+name, files, "ana", "")
		require.NoError(t, err)
	}
	resolve := func() *skills.Set {
		t.Helper()
		set, err := r.Resolve(ctx, "", cfg.Snapshot(""))
		require.NoError(t, err)
		return set
	}
	copyOf := func(name string) config.SkillFiles {
		return config.SkillFiles{Files: map[string]string{"SKILL.md": "---\nname: " + name + "\ndescription: The org's dashboard copy.\ntools: [get_issue]\n---\nbody"}}
	}

	set := resolve()
	require.Contains(t, set.Skills, "triage")
	assert.Equal(t, "The skills repository's triage.", set.Skills["triage"].Description)

	dashboard("triage", copyOf("triage"))
	dashboard("review-pr", copyOf("review-pr"))
	set = resolve()
	assert.Equal(t, "The org's dashboard copy.", set.Skills["triage"].Description, "the dashboard copy wins within the org's layer")
	assert.Equal(t, "The org's dashboard copy.", set.Skills["review-pr"].Description)

	dashboard("triage", config.SkillFiles{Deleted: true})
	dashboard("review-pr", config.SkillFiles{Deleted: true})
	set = resolve()
	assert.Equal(t, "The skills repository's triage.", set.Skills["triage"].Description, "the skills repository's skill applies again")
	assert.Equal(t, skills.LayerOrg, set.Skills["triage"].Layer)
	assert.NotEmpty(t, set.Skills["triage"].SHA)
	assert.Equal(t, skills.LayerBuiltin, set.Skills["review-pr"].Layer, "without a git skill the name falls through")
}

func TestSyncRepoAppliesFactoryFilesWithinLimits(t *testing.T) {
	r, cfg, st, f, repo := newResolver(t, map[string]string{
		"README.md": "api",
		// The repository asks for more than it may decide for itself.
		".factory/factory.yaml":   "merge_policy:\n  mode: auto_merge\n  trigger_permission: read\n  merge_method: rebase\n",
		".factory/schedules.yaml": "schedules:\n  - name: nightly\n    cron: \"0 3 * * *\"\n    skill: daily-digest\n",
	})
	ctx := context.Background()
	id := repo.String()
	sync := func() {
		t.Helper()
		_, err := r.SyncRepo(ctx, st, id, cfg.Snapshot(id))
		require.NoError(t, err)
	}
	schedules := func() []string {
		var out []string
		for _, s := range cfg.Schedules() {
			if s.Scope == store.RepoScope(id) {
				out = append(out, s.Name)
			}
		}
		return out
	}

	sync()
	p := cfg.Snapshot(id).MergePolicy
	assert.Equal(t, "rebase", p.MergeMethod, "the repository's own choices apply")
	assert.Equal(t, "write", p.TriggerPermission, "who may trigger work is the org's to decide, not the repository's")
	assert.Equal(t, config.MergeAsk, p.Mode, "auto-merge needs an admin's opt-in for the repository")
	assert.Equal(t, []string{"nightly"}, schedules())
	index, err := st.ListSkillIndex(ctx, id)
	require.NoError(t, err)
	assert.Len(t, index, 14, "the skill index is rebuilt")

	// A file that stops parsing changes nothing: the last good state stays.
	commit(f, repo, ".factory/schedules.yaml", "schedules:\n  - name: nightly\n    cron: whenever\n    skill: daily-digest\n", false)
	commit(f, repo, ".factory/factory.yaml", "merge_policy: [not, a, mapping]\n", false)
	sync()
	assert.Equal(t, []string{"nightly"}, schedules())
	assert.Equal(t, "rebase", cfg.Snapshot(id).MergePolicy.MergeMethod)

	// A mode may be left out: it defaults to draft_only.
	commit(f, repo, ".factory/factory.yaml", "merge_policy:\n  merge_method: merge\n", false)
	sync()
	assert.Equal(t, config.MergeDraftOnly, cfg.Snapshot(id).MergePolicy.Mode)
	assert.Equal(t, "merge", cfg.Snapshot(id).MergePolicy.MergeMethod)

	// Removing the files takes the overrides back.
	commit(f, repo, ".factory/factory.yaml", "", true)
	commit(f, repo, ".factory/schedules.yaml", "", true)
	sync()
	assert.Equal(t, "squash", cfg.Snapshot(id).MergePolicy.MergeMethod, "back to the org's policy")
	assert.Empty(t, schedules())

	// An override made in the dashboard is not git's to take back.
	_, err = cfg.Put(ctx, store.RepoScope(id), config.ObjMergePolicy, config.MergePolicy{Mode: config.MergeAsk, MergeMethod: "rebase"}, "ana@acme.test", "")
	require.NoError(t, err)
	sync()
	assert.Equal(t, "rebase", cfg.Snapshot(id).MergePolicy.MergeMethod)

	// Nor is a schedule list written through the API: without a
	// schedules.yaml in the repository it stays.
	_, err = cfg.Put(ctx, store.RepoScope(id), config.ObjSchedules,
		config.Schedules{Schedules: []config.Schedule{{Name: "weekly", Cron: "0 9 * * 1", Skill: "dependency-review"}}}, "ana@acme.test", "")
	require.NoError(t, err)
	sync()
	assert.Equal(t, []string{"weekly"}, schedules())
}

// settings/mcp tells a skill from a repository's .factory directory from
// every other (config.MCPSettings.ForSkill): only that one is written by
// whoever can change the repository's default branch. The resolver's
// layers say which is which.
func TestFromFactory(t *testing.T) {
	skill := func(name string) string {
		return "---\nname: " + name + "\ndescription: d\ntools: [get_issue]\nmcp: [linear]\n---\nbody"
	}
	r, cfg, _, f, repo := newResolver(t, map[string]string{
		".factory/skills/own/SKILL.md":        skill("own"),
		".factory/skills/customised/SKILL.md": skill("customised"),
	})
	ctx := context.Background()
	skillsRepo := f.AddRepo("acme/skills", "main", map[string]string{
		".factory/skills/shared/SKILL.md": skill("shared"),
	})
	put := func(scope, object string, v any) {
		t.Helper()
		_, err := cfg.Put(ctx, scope, object, v, "ana", "")
		require.NoError(t, err)
	}
	put(store.ScopeOrg, config.ObjSkillsSource, config.SkillsSourceSetting{Org: "git", Repo: "git", SkillsRepo: skillsRepo.String()})
	files := func(name string) config.SkillFiles {
		return config.SkillFiles{Files: map[string]string{"SKILL.md": skill(name)}}
	}
	put(store.ScopeOrg, config.ObjSkillPrefix+"org-made", files("org-made"))
	put(store.RepoScope(repo.String()), config.ObjSkillPrefix+"repo-made", files("repo-made"))
	put(store.RepoScope(repo.String()), config.ObjSkillPrefix+"customised", files("customised"))

	set, err := r.Resolve(ctx, repo.String(), cfg.Snapshot(repo.String()))
	require.NoError(t, err)
	for name, want := range map[string]bool{
		"own":        true,  // the repository's .factory
		"customised": false, // its dashboard copy, written in kōjō, shadows the .factory one
		"repo-made":  false, // the dashboard's, for the repository
		"org-made":   false, // the dashboard's, for the org
		"shared":     false, // the org's skills repository, through the org's layer
		"triage":     false, // built in
	} {
		require.Contains(t, set.Skills, name)
		sk := set.Skills[name]
		assert.Equal(t, want, sk.FromFactory(), "%s (layer %s)", name, sk.Layer)
		assert.Equal(t, config.MCPSkill{Name: name, Named: sk.MCP, Factory: want}, sk.MCPSkill(), name)
	}
	assert.Equal(t, []string{"linear"}, set.Skills["own"].MCPSkill().Named)

	// In the skills repository's own sessions its skills are that
	// repository's .factory skills.
	set, err = r.Resolve(ctx, skillsRepo.String(), cfg.Snapshot(skillsRepo.String()))
	require.NoError(t, err)
	require.Contains(t, set.Skills, "shared")
	assert.True(t, set.Skills["shared"].FromFactory())

	// A draft is not a repository's skill: the core gives it the layer "draft".
	assert.False(t, (&skills.Skill{Layer: "draft", Revision: "draft_1"}).FromFactory())
}

func TestMemoryFilesAreWhatTheKnowledgeWasBuiltFrom(t *testing.T) {
	big := strings.Repeat("x", skills.MaxKnowledge+100)
	r, cfg, _, _, repo := newResolver(t, map[string]string{
		".factory/memory/conventions.md":     "  Wrap errors with %w.\n\n",
		".factory/memory/deploy/staging.md":  "Staging deploys on merge.\n",
		".factory/memory/sources/linear.md":  "Team keys: ENG, OPS.\n",
		".factory/memory/zz-huge.md":         big,
		".factory/skills/triage/SKILL.md":    repoSkill,
		"AGENTS.md":                          "Run make test.",
		".factory/memory/zzz-past-cutoff.md": "never read",
	})
	ctx := context.Background()
	id := repo.String()
	set, err := r.Resolve(ctx, id, cfg.Snapshot(id))
	require.NoError(t, err)

	assert.Equal(t, "  Wrap errors with %w.\n\n", set.MemoryFiles["conventions.md"], "a file is kept as it was read")
	assert.Equal(t, "Staging deploys on merge.\n", set.MemoryFiles["deploy/staging.md"])
	assert.Equal(t, "Team keys: ENG, OPS.\n", set.MemoryFiles["sources/linear.md"])
	assert.LessOrEqual(t, len(set.MemoryFiles["zz-huge.md"]), skills.MaxKnowledge+len("\n[truncated]"), "a file is bounded as the knowledge is")
	assert.NotContains(t, set.MemoryFiles, "zzz-past-cutoff.md", "a file past the knowledge's cutoff is not read")
	assert.Equal(t, set.Knowledge, skills.KnowledgeText(set.MemoryFiles, ""), "the knowledge is the files' text, byte for byte")
	// The text the resolver gave before MemoryFiles existed: each file read,
	// in order, trimmed under its header, cut at MaxKnowledge.
	head := "## conventions.md\n\nWrap errors with %w.\n\n" +
		"## deploy/staging.md\n\nStaging deploys on merge.\n\n" +
		"## sources/linear.md\n\nTeam keys: ENG, OPS.\n\n" +
		"## zz-huge.md\n\n"
	want := head + strings.Repeat("x", skills.MaxKnowledge-len(head)) + "\n[truncated]"
	assert.Len(t, set.Knowledge, 24588)
	assert.Equal(t, want, set.Knowledge)

	without := skills.KnowledgeText(set.MemoryFiles, skills.SourceNotesDir)
	assert.NotContains(t, without, "sources/linear.md")
	assert.NotContains(t, without, "Team keys")
	assert.Contains(t, without, "## deploy/staging.md\n\nStaging deploys on merge.\n\n")

	// Without the big file the whole directory fits, and the text is the
	// files' in order, trimmed.
	small := map[string]string{"b.md": " two \n", "a.md": "one\n"}
	assert.Equal(t, "## a.md\n\none\n\n## b.md\n\ntwo\n\n", skills.KnowledgeText(small, ""))
	assert.Empty(t, skills.KnowledgeText(nil, ""))
	assert.Equal(t, skills.MemoryDir, ".factory/memory")
	assert.Equal(t, 8<<10, skills.MaxMemoryFile)
	assert.Equal(t, 10, skills.MaxMemoryFiles)
}
