package skills_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
	"github.com/xavidop/kojo/internal/surfaces/forge/forgetest"
	builtin "github.com/xavidop/kojo/skills"
)

func TestParseFactoryMatchesReadRepo(t *testing.T) {
	f, err := skills.ParseFactory([]byte("merge_policy:\n  mode: ask\n"))
	require.NoError(t, err)
	require.NotNil(t, f.MergePolicy)
	assert.Equal(t, config.MergeAsk, f.MergePolicy.Mode)
	assert.Equal(t, "squash", f.MergePolicy.MergeMethod)
	assert.Equal(t, config.Duration(2*time.Hour), f.MergePolicy.ApprovalTimeout)
	assert.Equal(t, "write", f.MergePolicy.TriggerPermission)

	for _, empty := range []string{"", "# x\n"} {
		f, err := skills.ParseFactory([]byte(empty))
		require.NoError(t, err, "%q", empty)
		assert.Nil(t, f.MergePolicy, "%q", empty)
	}

	_, err = skills.ParseFactory([]byte("other: 1\n"))
	require.Error(t, err, "an unknown key is an error")
	_, err = skills.ParseFactory([]byte("merge_policy:\n  mode: sometimes\n"))
	require.Error(t, err, "an invalid policy is an error")
}

func TestSyncedMergePolicyTakesTheOrgsTrigger(t *testing.T) {
	mp := skills.SyncedMergePolicy(config.MergePolicy{Mode: config.MergeAsk, TriggerPermission: "admin", Inherit: true}, "write")
	assert.Equal(t, "write", mp.TriggerPermission)
	assert.False(t, mp.Inherit)
	assert.Equal(t, "squash", mp.MergeMethod, "defaults applied")
	assert.Equal(t, config.MergeAsk, mp.Mode)
}

// flakyReader is a forge whose GetFile fails for some paths.
type flakyReader struct {
	*forgetest.Fake
	mu   sync.Mutex
	fail map[string]error
}

func (r *flakyReader) setFail(path string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err == nil {
		delete(r.fail, path)
		return
	}
	r.fail[path] = err
}

func (r *flakyReader) GetFile(ctx context.Context, repo forge.Repo, ref, path string) ([]byte, error) {
	r.mu.Lock()
	err := r.fail[path]
	r.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return r.Fake.GetFile(ctx, repo, ref, path)
}

func newFlakyResolver(t *testing.T, files map[string]string) (*skills.Resolver, *config.Manager, *flakyReader, forge.Repo) {
	t.Helper()
	_, cfg, _, _, _ := newResolver(t, nil)
	f := &flakyReader{Fake: forgetest.New("forgejo"), fail: map[string]error{}}
	repo := f.AddRepo("acme/api", "main", files)
	r, err := skills.NewResolver(builtin.FS, cfg, func(name string) (skills.RepoReader, bool) { return f, name == "forgejo" })
	require.NoError(t, err)
	return r, cfg, f, repo
}

func TestReadRepoRecordsAnUnreadableFile(t *testing.T) {
	r, _, f, repo := newFlakyResolver(t, map[string]string{
		".factory/schedules.yaml": "schedules:\n  - name: nightly\n    cron: \"0 3 * * *\"\n    skill: daily-digest\n",
	})
	ctx := context.Background()
	f.setFail(".factory/schedules.yaml", errors.New("upstream 502"))

	layer, err := r.ReadRepo(ctx, repo.String())
	require.NoError(t, err)
	assert.Contains(t, layer.Unreadable["schedules.yaml"], "upstream 502")
	assert.Nil(t, layer.Schedules)

	f.setFail(".factory/schedules.yaml", nil)
	layer, err = r.ReadRepo(ctx, repo.String())
	require.NoError(t, err)
	assert.Empty(t, layer.Unreadable, "a layer with an unreadable file is not cached")
	require.NotNil(t, layer.Schedules)
	assert.Equal(t, "nightly", layer.Schedules.Schedules[0].Name)
}

func TestSyncRepoKeepsSchedulesWhenTheFileCannotBeRead(t *testing.T) {
	r, cfg, f, repo := newFlakyResolver(t, map[string]string{
		".factory/schedules.yaml": "schedules:\n  - name: nightly\n    cron: \"0 3 * * *\"\n    skill: daily-digest\n",
		".factory/factory.yaml":   "merge_policy:\n  merge_method: rebase\n",
	})
	ctx := context.Background()
	id := repo.String()
	_, err := r.SyncRepo(ctx, nil, id, cfg.Snapshot(id))
	require.NoError(t, err)
	schedules, ok := cfg.Active(store.RepoScope(id), config.ObjSchedules)
	require.True(t, ok)
	policy, ok := cfg.Active(store.RepoScope(id), config.ObjMergePolicy)
	require.True(t, ok)

	// A new commit, so the cached layer is not used, whose files cannot be read.
	f.SeedCommit(repo, "main", "readme", []forge.FileChange{{Path: "README.md", Content: []byte("api")}})
	f.setFail(".factory/schedules.yaml", errors.New("timeout"))
	f.setFail(".factory/factory.yaml", errors.New("timeout"))
	_, err = r.SyncRepo(ctx, nil, id, cfg.Snapshot(id))
	require.NoError(t, err)

	now, _ := cfg.Active(store.RepoScope(id), config.ObjSchedules)
	assert.Equal(t, schedules.ID, now.ID, "no empty list is written for a file that could not be read")
	now, _ = cfg.Active(store.RepoScope(id), config.ObjMergePolicy)
	assert.Equal(t, policy.ID, now.ID, "the merge policy is not taken back either")
}
