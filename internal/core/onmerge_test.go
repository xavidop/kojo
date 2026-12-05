package core_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

const touchDocsSkill = `---
name: touch-docs
description: Bring the docs up to date with a merged pull request.
model_tier: strong
tools: [get_pr_diff, read_file, edit_file]
---

Update the docs.
`

const touchDocsRecordings = `
- purpose: subagent:touch-docs
  turns:
    - tool_calls:
        - { name: get_pr_diff, input: { number: 1 } }
    - tool_calls:
        - { name: edit_file, input: { path: AGENTS.md, old_string: "sh test.sh", new_string: "sh test.sh (add.sh adds)" } }
    - text: "AGENTS.md says what add.sh does now."
`

// on_merge may name the repository itself: after a merge, a session on its
// default branch reads what the pull request changed and opens a pull
// request of its own against the default branch. Its own pull request,
// merged, starts nothing.
func TestOnMergeOfItselfOpensAPullRequestAgainstTheDefaultBranch(t *testing.T) {
	t.Parallel()
	f, repo := newForge(t)
	h := newHarness(t, touchDocsRecordings, map[string]forge.Forge{"forgejo": f}, nil)
	ctx := context.Background()
	h.putSkill("touch-docs", map[string]string{"SKILL.md": touchDocsSkill, "goals.yaml": "max_attempts: 1\n"})
	enableRepo(t, h, config.RepoEntry{OnMerge: []config.FollowUp{{Skill: "touch-docs", Repos: []string{repoID}}}})
	f.SeedCommit(repo, "feature", "fix add", []forge.FileChange{{Path: "add.sh", Content: []byte("#!/bin/sh\necho $(( $1 + $2 ))\n")}})
	n := f.AddPR(repo, forge.PullRequest{Title: "fix add", Author: "ana", Head: "feature", Base: "main"})
	require.Equal(t, 1, n, "the recording reads pull request #1")
	f.SetPRDiff(repo, n, "--- a/add.sh\n+++ b/add.sh\n@@ -1,2 +1,2 @@\n #!/bin/sh\n-echo $(( $1 - $2 ))\n+echo $(( $1 + $2 ))\n")

	// The merged pull request is not kōjō's, so its fate is not recorded;
	// the follow-up is queued before that.
	err := h.engine.HandleForgeEvent(ctx, f, &forge.Event{Kind: forge.EventPRClosed, Repo: repo, Actor: "ana", Number: n, IsPR: true,
		Merged: true, Title: "fix add", DeliveryID: "m-1"})
	require.ErrorIs(t, err, core.ErrRejected)
	h.drain()

	list, err := h.store.ListSessions(ctx, store.SessionFilter{})
	require.NoError(t, err)
	require.Len(t, list, 1)
	ses := h.session(list[0].ID)
	require.Equal(t, store.SessionSucceeded, ses.Status, ses.Error)
	assert.True(t, ses.Request.AfterMerge)
	assert.True(t, ses.Request.IsPR)
	assert.Equal(t, n, ses.Request.Number)
	assert.Equal(t, core.KindPRMerged, ses.Request.Kind)
	assert.Empty(t, ses.Request.Inputs, "no reference repository: the session is on the repository itself")
	var read bool
	for _, st := range h.steps(ses.ID) {
		if st.Name == "get_pr_diff" {
			read = true
			assert.Empty(t, st.Error)
		}
	}
	assert.True(t, read, "the session read the merged pull request")

	opened := calls(f, "OpenPR")
	require.Len(t, opened, 1)
	assert.Equal(t, "main", opened[0].PR.Base)
	assert.Contains(t, opened[0].PR.Body, "Follows #1")
	assert.NotContains(t, opened[0].PR.Body, "Fixes #1")

	// kōjō's own pull request is merged in turn: no session follows it.
	_ = h.engine.HandleForgeEvent(ctx, f, &forge.Event{Kind: forge.EventPRClosed, Repo: repo, Actor: "ana", Number: opened[0].Number,
		IsPR: true, Merged: true, Title: opened[0].PR.Title, DeliveryID: "m-2"})
	h.drain()
	list, err = h.store.ListSessions(ctx, store.SessionFilter{})
	require.NoError(t, err)
	assert.Len(t, list, 1)
}

// A pull request merged into another branch (a feature or release branch,
// or kōjō's own stacked pull request merged into the person's) is not on
// the default branch, so on_merge on the repository itself starts nothing.
func TestOnMergeOfItselfIgnoresMergesIntoOtherBranches(t *testing.T) {
	t.Parallel()
	f, repo := newForge(t)
	h := newHarness(t, touchDocsRecordings, map[string]forge.Forge{"forgejo": f}, nil)
	ctx := context.Background()
	h.putSkill("touch-docs", map[string]string{"SKILL.md": touchDocsSkill, "goals.yaml": "max_attempts: 1\n"})
	enableRepo(t, h, config.RepoEntry{OnMerge: []config.FollowUp{{Skill: "touch-docs", Repos: []string{repoID}}}})
	f.SeedCommit(repo, "feature", "fix add", []forge.FileChange{{Path: "add.sh", Content: []byte("#!/bin/sh\necho $(( $1 + $2 ))\n")}})
	f.SeedCommit(repo, "docs-for-feature", "docs", []forge.FileChange{{Path: "AGENTS.md", Content: []byte("add.sh adds\n")}})
	n := f.AddPR(repo, forge.PullRequest{Title: "docs for the fix", Author: "ana", Head: "docs-for-feature", Base: "feature"})

	_ = h.engine.HandleForgeEvent(ctx, f, &forge.Event{Kind: forge.EventPRClosed, Repo: repo, Actor: "ana", Number: n, IsPR: true,
		Merged: true, Title: "docs for the fix", DeliveryID: "m-1"})
	h.drain()

	list, err := h.store.ListSessions(ctx, store.SessionFilter{})
	require.NoError(t, err)
	assert.Empty(t, list, "the default branch does not hold the change")
}
