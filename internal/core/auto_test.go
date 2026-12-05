package core_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
	"github.com/xavidop/kojo/internal/surfaces/forge/forgetest"
)

// An event whose automatic trigger lists several skills starts one session
// per skill, each with a dedupe key of its own, so a redelivery starts none.
func TestAutoRunsEverySkillOfTheList(t *testing.T) {
	t.Parallel()
	f, repo := newForge(t)
	h := newHarness(t, flowRecordings, map[string]forge.Forge{"forgejo": f}, nil)
	ctx := context.Background()
	enableRepo(t, h, config.RepoEntry{Auto: map[string]config.SkillList{"pr_opened": {"review-pr", "fix-add"}}})

	ev := &forge.Event{Kind: forge.EventPROpened, Repo: repo, Actor: "ana", Number: 1, IsPR: true, Title: "fix add", DeliveryID: "p-1"}
	require.NoError(t, h.engine.HandleForgeEvent(ctx, f, ev))
	list, err := h.store.ListSessions(ctx, store.SessionFilter{})
	require.NoError(t, err)
	require.Len(t, list, 2)
	keys := map[string]string{}
	for _, s := range list {
		keys[s.Request.Skill] = s.Request.DedupeKey
		assert.True(t, s.Request.Actor.Trusted, "ana may trigger write actions")
		assert.Equal(t, "pr_opened", s.Request.Kind)
	}
	assert.Equal(t, map[string]string{"review-pr": "forgejo:p-1", "fix-add": "forgejo:p-1:fix-add"}, keys)

	err = h.engine.HandleForgeEvent(ctx, f, ev)
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), "already handled")
	list, err = h.store.ListSessions(ctx, store.SessionFilter{})
	require.NoError(t, err)
	assert.Len(t, list, 2)
}

// New commits that kōjō's own account pushed to a pull request start
// nothing, and are not a person's edit: auto.pr_updated cannot loop on
// kōjō's own push.
func TestAutoPRUpdatedByKojoStartsNothing(t *testing.T) {
	t.Parallel()
	f, repo := newForge(t)
	h := newHarness(t, flowRecordings, map[string]forge.Forge{"forgejo": f}, nil)
	ctx := context.Background()
	enableRepo(t, h, config.RepoEntry{Auto: map[string]config.SkillList{"pr_updated": {"review-pr"}}})
	require.NoError(t, h.store.RecordPullRequest(ctx, store.PullRequest{Repo: repoID, Number: 2, Skill: "fix-add",
		Branch: "kojo/fix-add", State: store.PROpen, OpenedAt: time.Now().UTC()}))

	err := h.engine.HandleForgeEvent(ctx, f, &forge.Event{Kind: forge.EventPRUpdated, Repo: repo, Actor: forgetest.DefaultBotLogin,
		Number: 2, IsPR: true, DeliveryID: "u-1"})
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), "kōjō's own account")
	list, err := h.store.ListSessions(ctx, store.SessionFilter{})
	require.NoError(t, err)
	assert.Empty(t, list)
	pr, err := h.store.GetPullRequest(ctx, repoID, 2)
	require.NoError(t, err)
	assert.False(t, pr.HumanEdited)
	edits, err := h.store.ListAudit(ctx, store.AuditFilter{Action: "pr.edit"})
	require.NoError(t, err)
	assert.Empty(t, edits)

	require.NoError(t, h.engine.HandleForgeEvent(ctx, f, &forge.Event{Kind: forge.EventPRUpdated, Repo: repo, Actor: "ana",
		Number: 2, IsPR: true, DeliveryID: "u-2"}))
	list, err = h.store.ListSessions(ctx, store.SessionFilter{})
	require.NoError(t, err)
	assert.Len(t, list, 1)
	pr, err = h.store.GetPullRequest(ctx, repoID, 2)
	require.NoError(t, err)
	assert.True(t, pr.HumanEdited)
}
