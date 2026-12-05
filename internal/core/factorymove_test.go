package core_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
)

// put writes a revision in the repository's scope, as the dashboard does.
func (x *factoryEnv) put(object string, content any) {
	x.t.Helper()
	_, err := x.cfg.Put(x.ctx, x.scope(), object, content, "ana@acme.test", "")
	require.NoError(x.t, err)
}

func TestMoveCreatesBothFiles(t *testing.T) {
	x := newFactoryEnv(t, nil)
	x.sync()
	x.put(config.ObjMergePolicy, config.MergePolicy{Mode: config.MergeAsk, ApprovalTimeout: config.Duration(30 * time.Minute)})
	x.put(config.ObjSchedules, schedules("nightly"))

	mv, err := x.e.MoveFactory(x.ctx, x.id, "ana@acme.test")
	require.NoError(t, err)
	require.NotNil(t, mv.PullRequest)
	assert.Equal(t, []string{".factory/factory.yaml", ".factory/schedules.yaml"}, mv.Created)
	assert.Empty(t, mv.LeftAlone)

	pr := x.pr(mv.PullRequest.Number)
	assert.True(t, strings.HasPrefix(pr.Head, core.BranchMove), pr.Head)
	assert.Equal(t, "Keep kōjō's settings for this repository in .factory/", pr.Title)
	assert.Equal(t, "main", pr.Base)
	assert.False(t, pr.Draft)
	assert.Contains(t, pr.Body, "ana@acme.test")
	assert.Contains(t, pr.Body, "Merging this makes these settings git-managed: later edits in kōjō open pull requests.")

	commits := x.calls("CommitFiles")
	require.Len(t, commits, 1, "one commit")
	assert.Equal(t, pr.Head, commits[0].Branch)
	assert.True(t, strings.HasPrefix(commits[0].Text, "Move kōjō's settings for this repository to .factory/"), commits[0].Text)

	files := x.fake.Files(x.repo, pr.Head)
	fy := files[".factory/factory.yaml"]
	assert.Contains(t, fy, "mode: ask")
	assert.NotContains(t, fy, "trigger_permission")
	_, err = skills.ParseFactory([]byte(fy))
	require.NoError(t, err)
	got, err := skills.ParseSchedules([]byte(files[".factory/schedules.yaml"]))
	require.NoError(t, err)
	assert.Equal(t, schedules("nightly"), *got)

	entries, err := x.store.ListAudit(x.ctx, store.AuditFilter{Action: "config.move"})
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "ana@acme.test", entries[0].Actor)
	assert.Equal(t, "repo:github/acme/api", entries[0].Target)
	var detail struct {
		PullRequest string   `json:"pull_request"`
		Created     []string `json:"created"`
		LeftAlone   []string `json:"left_alone"`
	}
	require.NoError(t, json.Unmarshal(entries[0].Detail, &detail))
	assert.Equal(t, pr.HTMLURL, detail.PullRequest)
	assert.Equal(t, mv.Created, detail.Created)
	x.proposals(`kojo_config_proposals_total{object="move",outcome="opened"} 1` + "\n")

	require.NoError(t, x.fake.MergePR(x.ctx, x.repo, pr.Number, "squash", ""))
	x.sync()
	for _, object := range []string{config.ObjMergePolicy, config.ObjSchedules} {
		st, err := x.e.FactoryState(x.ctx, x.id, object)
		require.NoError(t, err)
		assert.True(t, st.GitManaged, "%s is git-managed after the merge", object)
	}
	// A revision the file repeats exactly is not written again (Put writes
	// no unchanged revision), so only the merge policy, which gains the
	// org's trigger_permission, has a revision from git.
	rev, _ := x.cfg.Active(x.scope(), config.ObjMergePolicy)
	assert.True(t, strings.HasPrefix(rev.Author, "git:"), rev.Author)
	live := x.livePolicy()
	assert.Equal(t, config.MergeAsk, live.Mode)
	assert.Equal(t, config.Duration(30*time.Minute), live.ApprovalTimeout)
}

func TestMoveAddsTheKeyToAnExistingFactoryYAML(t *testing.T) {
	x := newFactoryEnv(t, map[string]string{".factory/factory.yaml": "# kōjō settings live here.\n"})
	x.sync()
	x.put(config.ObjMergePolicy, config.MergePolicy{Mode: config.MergeAsk})

	mv, err := x.e.MoveFactory(x.ctx, x.id, "ana@acme.test")
	require.NoError(t, err)
	assert.Equal(t, []string{".factory/factory.yaml"}, mv.Created)
	assert.Empty(t, mv.LeftAlone)
	fy := x.fake.Files(x.repo, mv.PullRequest.Head)[".factory/factory.yaml"]
	assert.True(t, strings.HasPrefix(fy, "# kōjō settings live here.\nmerge_policy:\n"), fy)
	f, err := skills.ParseFactory([]byte(fy))
	require.NoError(t, err)
	require.NotNil(t, f.MergePolicy)
	assert.Equal(t, config.MergeAsk, f.MergePolicy.Mode)
}

func TestMoveLeavesExistingFilesAlone(t *testing.T) {
	x := newFactoryEnv(t, map[string]string{".factory/schedules.yaml": scheduleA})
	x.sync()
	x.put(config.ObjMergePolicy, config.MergePolicy{Mode: config.MergeAsk})

	mv, err := x.e.MoveFactory(x.ctx, x.id, "ana@acme.test")
	require.NoError(t, err)
	assert.Equal(t, []string{".factory/factory.yaml"}, mv.Created)
	assert.Equal(t, []string{".factory/schedules.yaml"}, mv.LeftAlone)
	assert.Equal(t, scheduleA, x.fake.Files(x.repo, mv.PullRequest.Head)[".factory/schedules.yaml"])
	commits := x.calls("CommitFiles")
	require.Len(t, commits, 1)
	require.Len(t, commits[0].Changes, 1, "only the created file is written")
	assert.Equal(t, ".factory/factory.yaml", commits[0].Changes[0].Path)
	body := x.pr(mv.PullRequest.Number).Body
	assert.Contains(t, body, "Left alone")
	assert.Contains(t, body, "`.factory/schedules.yaml`")
}

func TestMoveRefusals(t *testing.T) {
	t.Run("nothing to move", func(t *testing.T) {
		x := newFactoryEnv(t, nil)
		x.sync()
		_, err := x.e.MoveFactory(x.ctx, x.id, "ana@acme.test")
		require.ErrorIs(t, err, core.ErrFactoryConflict)
		assert.Contains(t, err.Error(), "nothing to move: repo:github/acme/api has no merge policy of its own and no schedules")

		x.put(config.ObjMergePolicy, config.MergePolicy{Inherit: true})
		x.put(config.ObjSchedules, config.Schedules{})
		_, err = x.e.MoveFactory(x.ctx, x.id, "ana@acme.test")
		require.ErrorIs(t, err, core.ErrFactoryConflict)
		assert.Contains(t, err.Error(), "nothing to move")
		assert.Zero(t, x.writes())
		x.proposals(`kojo_config_proposals_total{object="move",outcome="refused"} 2` + "\n")
	})
	t.Run("both files already hold them", func(t *testing.T) {
		x := newFactoryEnv(t, map[string]string{
			".factory/factory.yaml":   commentedFactory,
			".factory/schedules.yaml": scheduleA,
		})
		x.sync()
		_, err := x.e.MoveFactory(x.ctx, x.id, "ana@acme.test")
		require.ErrorIs(t, err, core.ErrFactoryConflict)
		assert.Contains(t, err.Error(), "nothing to move")
		assert.Contains(t, err.Error(), ".factory/factory.yaml already holds")
		assert.Zero(t, x.writes())
	})
	t.Run("a trigger override", func(t *testing.T) {
		x := newFactoryEnv(t, nil)
		x.sync()
		x.put(config.ObjMergePolicy, config.MergePolicy{Mode: config.MergeAsk, TriggerPermission: "admin"})
		_, err := x.e.MoveFactory(x.ctx, x.id, "ana@acme.test")
		require.ErrorIs(t, err, core.ErrFactoryConflict)
		assert.Contains(t, err.Error(), "trigger_permission is admin")
		assert.Zero(t, x.writes())
	})
	t.Run("a move already open", func(t *testing.T) {
		x := newFactoryEnv(t, nil)
		x.sync()
		x.put(config.ObjMergePolicy, config.MergePolicy{Mode: config.MergeAsk})
		first, err := x.e.MoveFactory(x.ctx, x.id, "ana@acme.test")
		require.NoError(t, err)
		writes := x.writes()
		_, err = x.e.MoveFactory(x.ctx, x.id, "ben@acme.test")
		require.ErrorIs(t, err, core.ErrFactoryConflict)
		assert.Contains(t, err.Error(), "a move to the repository is already open: "+first.PullRequest.HTMLURL)
		assert.Equal(t, writes, x.writes())
	})
	t.Run("a file that does not parse", func(t *testing.T) {
		x := newFactoryEnv(t, map[string]string{".factory/factory.yaml": "merge_policy: [\n"})
		x.sync()
		x.put(config.ObjMergePolicy, config.MergePolicy{Mode: config.MergeAsk})
		_, err := x.e.MoveFactory(x.ctx, x.id, "ana@acme.test")
		require.ErrorIs(t, err, core.ErrFactoryUnparsable)
		assert.Contains(t, err.Error(), "fix .factory/factory.yaml first")
		assert.Zero(t, x.writes())
	})
	t.Run("a forge that is not configured", func(t *testing.T) {
		x := newFactoryEnv(t, nil)
		_, err := x.e.MoveFactory(x.ctx, "gitlab/acme/api", "ana@acme.test")
		require.ErrorIs(t, err, core.ErrRejected)
	})
}

func TestMoveAfterAClosedMoveOpensANewOne(t *testing.T) {
	x := newFactoryEnv(t, nil)
	x.sync()
	x.put(config.ObjMergePolicy, config.MergePolicy{Mode: config.MergeAsk})
	first, err := x.e.MoveFactory(x.ctx, x.id, "ana@acme.test")
	require.NoError(t, err)
	x.fake.ClosePR(x.repo, first.PullRequest.Number)

	second, err := x.e.MoveFactory(x.ctx, x.id, "ana@acme.test")
	require.NoError(t, err)
	assert.NotEqual(t, first.PullRequest.Number, second.PullRequest.Number)
	assert.NotEqual(t, first.PullRequest.Head, second.PullRequest.Head)
	assert.True(t, strings.HasPrefix(second.PullRequest.Head, core.BranchMove), second.PullRequest.Head)
}

func TestFactoryFiles(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  core.FactoryFiles
	}{
		{"none", nil, core.FactoryFiles{Movable: true}},
		{"factory.yaml without the key", map[string]string{".factory/factory.yaml": "# later\n"},
			core.FactoryFiles{FactoryYAML: true, Movable: true}},
		{"factory.yaml with the key", map[string]string{".factory/factory.yaml": commentedFactory},
			core.FactoryFiles{FactoryYAML: true, MergePolicyKey: true}},
		{"only schedules.yaml", map[string]string{".factory/schedules.yaml": scheduleA},
			core.FactoryFiles{SchedulesYAML: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newFactoryEnv(t, tc.files)
			got, err := x.e.FactoryFiles(x.ctx, x.id)
			require.NoError(t, err)
			assert.Equal(t, tc.want, *got)
		})
	}
	t.Run("a file that does not parse", func(t *testing.T) {
		x := newFactoryEnv(t, map[string]string{".factory/schedules.yaml": "schedules: [\n"})
		_, err := x.e.FactoryFiles(x.ctx, x.id)
		require.ErrorIs(t, err, core.ErrFactoryUnparsable)
	})
}

func TestEditWhileAMoveIsOpenIsRefused(t *testing.T) {
	x := newFactoryEnv(t, nil)
	x.sync()
	x.put(config.ObjMergePolicy, config.MergePolicy{Mode: config.MergeAsk})
	x.put(config.ObjSchedules, config.Schedules{Schedules: []config.Schedule{{Name: "A", Cron: "0 3 * * *", Skill: "daily-digest"}}})
	mv, err := x.e.MoveFactory(x.ctx, x.id, "ana@acme.test")
	require.NoError(t, err)
	writes := x.writes()
	revisions := func(object string) int {
		list, err := x.store.ListRevisions(x.ctx, x.scope(), object, 100)
		require.NoError(t, err)
		return len(list)
	}
	before := revisions(config.ObjMergePolicy) + revisions(config.ObjSchedules)

	for object, content := range map[string]any{
		config.ObjMergePolicy: config.MergePolicy{Mode: config.MergeDraftOnly},
		config.ObjSchedules:   config.Schedules{},
	} {
		_, err := x.propose(object, content, "bo@acme.test", "")
		require.ErrorIs(t, err, core.ErrFactoryConflict, object)
		assert.Contains(t, err.Error(), mv.PullRequest.HTMLURL, object)
	}
	assert.Equal(t, writes, x.writes(), "nothing is pushed")
	assert.Equal(t, before, revisions(config.ObjMergePolicy)+revisions(config.ObjSchedules), "no revision either: the move's merge would replace it")

	x.fake.ClosePR(x.repo, mv.PullRequest.Number)
	res, err := x.propose(config.ObjMergePolicy, config.MergePolicy{Mode: config.MergeDraftOnly}, "bo@acme.test", "")
	require.NoError(t, err)
	assert.False(t, res.GitManaged, "once the move is closed, an edit is a revision again")
}

func TestEditOfAnObjectTheOpenMoveDoesNotWrite(t *testing.T) {
	x := newFactoryEnv(t, nil)
	x.sync()
	x.put(config.ObjSchedules, config.Schedules{Schedules: []config.Schedule{{Name: "A", Cron: "0 3 * * *", Skill: "daily-digest"}}})
	mv, err := x.e.MoveFactory(x.ctx, x.id, "ana@acme.test")
	require.NoError(t, err)
	require.Equal(t, []string{".factory/schedules.yaml"}, mv.Created)

	res, err := x.propose(config.ObjMergePolicy, config.MergePolicy{Mode: config.MergeAsk}, "bo@acme.test", "")
	require.NoError(t, err)
	assert.False(t, res.GitManaged, "the move writes no factory.yaml, so the merge policy stays in kōjō")
}
