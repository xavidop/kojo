// Package storetest is the behaviour every store.Store must have. The memory
// store runs it in the default build; the Postgres store runs it against a
// real database under -tags integration.
package storetest

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/store"
)

// Run runs the suite. newStore must return an empty store each time.
func Run(t *testing.T, newStore func(t *testing.T) store.Store) {
	t.Helper()
	cases := map[string]func(*testing.T, store.Store){
		"queue":     testQueue,
		"sessions":  testSessions,
		"steps":     testSteps,
		"audit":     testAudit,
		"revisions": testRevisions,
		"watch":     testWatch,
		"drafts":    testDrafts,
		"proposals": testProposals,
		"index":     testSkillIndex,
		"memory":    testMemory,
		"personal":  testPersonalMemory,
		"lessons":   testLessons,
		"knowledge": testKnowledgeMemory,
		"embed":     testMemoriesToEmbed,
		"pulls":     testPullRequests,
		"evals":     testEvals,
		"approvals": testApprovals,
		"messages":  testSessionMessages,
		"open":      testOpenSessions,
		"alerts":    testAlertSessions,
		"misc":      testMisc,
		"caps":      testCaps,
		"caps race": testCapsRace,
		"cancelled": testClaimCancelled,
		"spend":     testSpendByRepo,

		"spend by skill and person": testSpendBySkillAndPerson,

		"campaigns":                  testCampaigns,
		"campaign update":            testCampaignUpdate,
		"campaign update serializes": testCampaignUpdateSerializes,
		"campaign try update":        testCampaignTryUpdate,
		"campaign session filter":    testCampaignSessions,

		"flags":               testFlags,
		"curations":           testCurations,
		"apply curation":      testApplyCuration,
		"apply curation race": testApplyCurationRace,
		"apply dismissals":    testApplyCurationDismissals,
		"evidence reads":      testEvidenceReads,

		"mcp login update":            testMCPLoginUpdate,
		"mcp login sealed":            testMCPLoginSealed,
		"mcp login list":              testMCPLoginList,
		"mcp login delete":            testMCPLoginDelete,
		"mcp login delete waits":      testMCPLoginDeleteWaits,
		"mcp login update serializes": testMCPLoginUpdateSerializes,
	}
	for name, fn := range cases {
		t.Run(name, func(t *testing.T) { fn(t, newStore(t)) })
	}
}

func req(text string) store.Request {
	return store.Request{Surface: "cli", Kind: store.KindManual, Repo: "forgejo/acme/api", Text: text,
		Actor: store.Actor{ID: "ana", Trusted: true}}
}

func testQueue(t *testing.T, s store.Store) {
	ctx := context.Background()

	none, err := s.Claim(ctx, "w1", time.Minute)
	require.NoError(t, err)
	assert.Nil(t, none, "an empty queue has nothing to claim")

	r := req("fix the flaky test")
	r.DedupeKey = "delivery-1"
	first, err := s.Enqueue(ctx, r)
	require.NoError(t, err)
	assert.Equal(t, store.SessionQueued, first.Status)
	assert.Equal(t, "fix the flaky test", first.Title)
	assert.Equal(t, "forgejo/acme/api", first.Repo)

	_, err = s.Enqueue(ctx, r)
	assert.ErrorIs(t, err, store.ErrDuplicate, "the same delivery is enqueued once")

	second, err := s.Enqueue(ctx, req("second"))
	require.NoError(t, err)

	got, err := s.Claim(ctx, "w1", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, first.ID, got.ID, "oldest first")
	assert.Equal(t, store.SessionRunning, got.Status)
	assert.Equal(t, 1, got.Attempts)
	assert.Equal(t, "fix the flaky test", got.Request.Text)
	assert.False(t, got.StartedAt.IsZero())

	other, err := s.Claim(ctx, "w2", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, other)
	assert.Equal(t, second.ID, other.ID, "a claimed session is not handed out twice")

	require.NoError(t, s.Heartbeat(ctx, got.ID, "w1", time.Minute))
	assert.ErrorIs(t, s.Heartbeat(ctx, got.ID, "w2", time.Minute), store.ErrConflict)
	assert.ErrorIs(t, s.Release(ctx, got.ID, "w2", store.SessionSucceeded, time.Time{}), store.ErrConflict)

	// Requeue for later: not claimable until then.
	require.NoError(t, s.Release(ctx, got.ID, "w1", store.SessionQueued, time.Now().Add(time.Hour)))
	none, err = s.Claim(ctx, "w1", time.Minute)
	require.NoError(t, err)
	assert.Nil(t, none)

	require.NoError(t, s.Release(ctx, other.ID, "w2", store.SessionSucceeded, time.Time{}))
	done, err := s.GetSession(ctx, other.ID)
	require.NoError(t, err)
	assert.Equal(t, store.SessionSucceeded, done.Status)
	assert.False(t, done.EndedAt.IsZero())

	// A worker that died: its lease expires and another worker resumes.
	third, err := s.Enqueue(ctx, req("third"))
	require.NoError(t, err)
	dead, err := s.Claim(ctx, "w-dead", 10*time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, third.ID, dead.ID)
	time.Sleep(60 * time.Millisecond)
	resumed, err := s.Claim(ctx, "w3", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, resumed)
	assert.Equal(t, third.ID, resumed.ID)
	assert.Equal(t, 2, resumed.Attempts)
}

func testSessions(t *testing.T, s store.Store) {
	ctx := context.Background()
	_, err := s.GetSession(ctx, "ses_missing")
	assert.ErrorIs(t, err, store.ErrNotFound)

	a, err := s.Enqueue(ctx, req("a"))
	require.NoError(t, err)
	rb := req("b")
	rb.Repo = "github/acme/web"
	b, err := s.Enqueue(ctx, rb)
	require.NoError(t, err)

	a.Status = store.SessionRunning
	a.CostUSD, a.TokensIn, a.TokensOut = 1.25, 1000, 200
	a.Revisions = map[string]string{"org/settings/models": "rev_1"}
	a.Sandboxes = []string{"sbx-1"}
	a.Checkpoint = json.RawMessage(`{"phase":"fix"}`)
	a.Result = &store.SessionResult{Outcome: "draft_pr_opened", PRURL: "https://forge/pr/1", Passed: true,
		Diff: "--- a/page.ts\n+++ b/page.ts\n@@ -3 +3,3 @@\n-x\n+y\n+z\n+w\n",
		PullRequests: []store.PullRequestLink{
			{Repo: "github/acme/api", Number: 1, URL: "https://forge/pr/1", Branch: "kojo/x-1", Draft: true},
			{Repo: "github/acme/web", Number: 4, URL: "https://forge/web/pr/4", Branch: "kojo/x-1", Draft: true}},
		Provenance: &store.Provenance{Repos: []store.RepoProvenance{{Repo: "github/acme/web", Dir: ".kojo/linked/web",
			Files: []store.FileProvenance{{Path: "page.ts", Status: "M", Last: "stp_1",
				Added: []store.LineBlock{{Start: 3, End: 5, Step: "stp_1"}}, Removed: []store.LineBlock{{Start: 3, End: 3}}}}}},
			Steps: map[string]store.ProvenanceStep{"stp_1": {Seq: 4, Tool: "edit_file", Skill: "fix-bug", Intent: "round up"}}}}
	require.NoError(t, s.UpdateSession(ctx, a))

	got, err := s.GetSession(ctx, a.ID)
	require.NoError(t, err)
	assert.InDelta(t, 1.25, got.CostUSD, 1e-9)
	assert.Equal(t, int64(1000), got.TokensIn)
	assert.Equal(t, "rev_1", got.Revisions["org/settings/models"])
	assert.Equal(t, []string{"sbx-1"}, got.Sandboxes)
	assert.JSONEq(t, `{"phase":"fix"}`, string(got.Checkpoint))
	require.NotNil(t, got.Result)
	assert.Equal(t, "https://forge/pr/1", got.Result.PRURL)
	assert.Equal(t, a.Result.PullRequests, got.Result.PullRequests, "every pull request of a change across repositories is kept")
	assert.Equal(t, a.Result.Provenance, got.Result.Provenance, "where each changed line came from is kept with the result")
	assert.Equal(t, "a", got.Request.Text, "the request survives updates")

	all, err := s.ListSessions(ctx, store.SessionFilter{})
	require.NoError(t, err)
	require.Len(t, all, 2)
	assert.Equal(t, b.ID, all[0].ID, "newest first")
	assert.Empty(t, all[0].Checkpoint, "listings carry no checkpoint")

	byRepo, err := s.ListSessions(ctx, store.SessionFilter{Repo: "github/acme/web"})
	require.NoError(t, err)
	require.Len(t, byRepo, 1)
	assert.Equal(t, b.ID, byRepo[0].ID)

	paged, err := s.ListSessions(ctx, store.SessionFilter{Before: b.ID})
	require.NoError(t, err)
	require.Len(t, paged, 1)
	assert.Equal(t, a.ID, paged[0].ID)
	require.NotNil(t, paged[0].Result)
	assert.Equal(t, a.Result.Diff, paged[0].Result.Diff, "a listing carries the diff unless told not to")

	lean, err := s.ListSessions(ctx, store.SessionFilter{Before: b.ID, WithoutDiff: true})
	require.NoError(t, err)
	require.Len(t, lean, 1)
	require.NotNil(t, lean[0].Result)
	assert.Empty(t, lean[0].Result.Diff, "the diff is left out")
	assert.Nil(t, lean[0].Result.Provenance, "and where its lines came from")
	assert.Equal(t, "draft_pr_opened", lean[0].Result.Outcome, "the rest of the result stays")
	assert.Equal(t, a.Result.PullRequests, lean[0].Result.PullRequests)
	assert.InDelta(t, 1.25, lean[0].CostUSD, 1e-9)
	kept, err := s.GetSession(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, a.Result.Diff, kept.Result.Diff, "the session keeps them")
	assert.Equal(t, a.Result.Provenance, kept.Result.Provenance)
	unended, err := s.ListSessions(ctx, store.SessionFilter{Repo: "github/acme/web", WithoutDiff: true})
	require.NoError(t, err)
	require.Len(t, unended, 1)
	assert.Nil(t, unended[0].Result, "a session with no result has none")

	re := req("an eval case")
	re.Kind = store.KindEval
	ev, err := s.Enqueue(ctx, re)
	require.NoError(t, err)
	withEvals, err := s.ListSessions(ctx, store.SessionFilter{})
	require.NoError(t, err)
	assert.Len(t, withEvals, 3)
	noEvals, err := s.ListSessions(ctx, store.SessionFilter{ExcludeTriggers: []string{store.KindEval, store.KindSkillTest}})
	require.NoError(t, err)
	require.Len(t, noEvals, 2, "sessions an eval started are left out on request")
	assert.NotContains(t, []string{noEvals[0].ID, noEvals[1].ID}, ev.ID)
	onlyEvals, err := s.ListSessions(ctx, store.SessionFilter{Triggers: []string{store.KindEval}})
	require.NoError(t, err)
	require.Len(t, onlyEvals, 1, "only the sessions these triggers started")
	assert.Equal(t, ev.ID, onlyEvals[0].ID)
	require.NoError(t, s.RequestCancel(ctx, ev.ID))

	// Cancelling a queued session ends it; a running one is only flagged.
	require.NoError(t, s.RequestCancel(ctx, b.ID))
	cancelled, err := s.GetSession(ctx, b.ID)
	require.NoError(t, err)
	assert.Equal(t, store.SessionCancelled, cancelled.Status)

	require.NoError(t, s.RequestCancel(ctx, a.ID))
	flagged, err := s.GetSession(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, store.SessionRunning, flagged.Status)
	assert.True(t, flagged.CancelRequested)
	// UpdateSession must not clear the flag a worker has yet to see.
	flagged.CancelRequested = false
	require.NoError(t, s.UpdateSession(ctx, flagged))
	again, err := s.GetSession(ctx, a.ID)
	require.NoError(t, err)
	assert.True(t, again.CancelRequested)

	assert.ErrorIs(t, s.RequestCancel(ctx, "ses_missing"), store.ErrNotFound)
}

func testSteps(t *testing.T, s store.Store) {
	ctx := context.Background()
	ses, err := s.Enqueue(ctx, req("steps"))
	require.NoError(t, err)
	before := time.Now().Add(-time.Second)

	st1 := &store.Step{SessionID: ses.ID, Kind: store.StepOrchestrator, Name: "plan", Status: "running",
		Input: json.RawMessage(`{"q":1}`)}
	require.NoError(t, s.AppendStep(ctx, st1))
	st2 := &store.Step{SessionID: ses.ID, ParentID: st1.ID, Kind: store.StepExec, Name: "make test", Status: "ok"}
	require.NoError(t, s.AppendStep(ctx, st2))
	assert.Equal(t, 1, st1.Seq)
	assert.Equal(t, 2, st2.Seq)
	assert.NotEmpty(t, st1.ID)

	st1.Status, st1.Output = "ok", json.RawMessage(`{"a":2}`)
	st1.Model, st1.TokensIn, st1.TokensOut, st1.CostUSD = "anthropic/claude", 100, 20, 0.5
	st1.EndedAt = time.Now()
	require.NoError(t, s.UpdateStep(ctx, st1))

	steps, err := s.ListSteps(ctx, ses.ID)
	require.NoError(t, err)
	require.Len(t, steps, 2)
	assert.Equal(t, "ok", steps[0].Status)
	assert.JSONEq(t, `{"a":2}`, string(steps[0].Output))
	assert.JSONEq(t, `{"q":1}`, string(steps[0].Input))
	assert.Equal(t, st1.ID, steps[1].ParentID)
	assert.False(t, steps[0].EndedAt.IsZero())

	spend, err := s.SpendSince(ctx, before)
	require.NoError(t, err)
	assert.InDelta(t, 0.5, spend, 1e-9)
	spend, err = s.SpendSince(ctx, time.Now().Add(time.Hour))
	require.NoError(t, err)
	assert.Zero(t, spend)

	assert.ErrorIs(t, s.AppendStep(ctx, &store.Step{SessionID: "ses_missing", Kind: store.StepTool}), store.ErrNotFound)
	assert.ErrorIs(t, s.UpdateStep(ctx, &store.Step{ID: "stp_missing", SessionID: ses.ID}), store.ErrNotFound)
}

func testAudit(t *testing.T, s store.Store) {
	ctx := context.Background()
	for _, e := range []store.AuditEntry{
		{Actor: "ana", Action: "config.activate", Target: "org/settings/models"},
		{Actor: "kojo", SessionID: "ses_1", Action: "pr.open", Target: "forgejo/acme/api#7", Detail: json.RawMessage(`{"draft":true}`)},
		{Actor: "ana", Action: "config.rollback", Target: "org/settings/models"},
	} {
		require.NoError(t, s.AppendAudit(ctx, e))
	}
	all, err := s.ListAudit(ctx, store.AuditFilter{})
	require.NoError(t, err)
	require.Len(t, all, 3)
	assert.Equal(t, "config.rollback", all[0].Action, "newest first")

	cfg, err := s.ListAudit(ctx, store.AuditFilter{Action: "config."})
	require.NoError(t, err)
	assert.Len(t, cfg, 2)

	exact, err := s.ListAudit(ctx, store.AuditFilter{Action: "pr.open"})
	require.NoError(t, err)
	require.Len(t, exact, 1)
	assert.JSONEq(t, `{"draft":true}`, string(exact[0].Detail))

	bySession, err := s.ListAudit(ctx, store.AuditFilter{SessionID: "ses_1"})
	require.NoError(t, err)
	assert.Len(t, bySession, 1)

	byActor, err := s.ListAudit(ctx, store.AuditFilter{Actor: "ana", Limit: 1})
	require.NoError(t, err)
	assert.Len(t, byActor, 1)
}

func testRevisions(t *testing.T, s store.Store) {
	ctx := context.Background()
	_, err := s.ActiveRevision(ctx, store.ScopeOrg, "settings/models")
	assert.ErrorIs(t, err, store.ErrNotFound)

	r1, err := s.PutRevision(ctx, store.Revision{Scope: store.ScopeOrg, Object: "settings/models",
		Content: json.RawMessage(`{"v":1}`), Author: "ana"}, true)
	require.NoError(t, err)
	assert.True(t, r1.Active)
	assert.Empty(t, r1.ParentID)

	r2, err := s.PutRevision(ctx, store.Revision{Scope: store.ScopeOrg, Object: "settings/models",
		Content: json.RawMessage(`{"v":2}`), Author: "bo", Message: "cheaper model"}, true)
	require.NoError(t, err)
	assert.Equal(t, r1.ID, r2.ParentID, "a revision records what it replaced")

	// A stored but inactive revision does not move the pointer.
	r3, err := s.PutRevision(ctx, store.Revision{Scope: store.ScopeOrg, Object: "settings/models",
		Content: json.RawMessage(`{"v":3}`), Author: "bo"}, false)
	require.NoError(t, err)
	assert.False(t, r3.Active)

	active, err := s.ActiveRevision(ctx, store.ScopeOrg, "settings/models")
	require.NoError(t, err)
	assert.Equal(t, r2.ID, active.ID)
	assert.JSONEq(t, `{"v":2}`, string(active.Content))

	// Rollback is activating an older revision.
	back, err := s.ActivateRevision(ctx, r1.ID)
	require.NoError(t, err)
	assert.True(t, back.Active)
	active, err = s.ActiveRevision(ctx, store.ScopeOrg, "settings/models")
	require.NoError(t, err)
	assert.Equal(t, r1.ID, active.ID)
	old, err := s.GetRevision(ctx, r2.ID)
	require.NoError(t, err)
	assert.False(t, old.Active)

	_, err = s.PutRevision(ctx, store.Revision{Scope: store.RepoScope("forgejo/acme/api"), Object: "schedules",
		Content: json.RawMessage(`[]`), Author: "git"}, true)
	require.NoError(t, err)

	history, err := s.ListRevisions(ctx, store.ScopeOrg, "settings/models", 0)
	require.NoError(t, err)
	require.Len(t, history, 3)
	assert.Equal(t, r3.ID, history[0].ID, "newest first")

	org, err := s.ActiveRevisions(ctx, store.ScopeOrg)
	require.NoError(t, err)
	assert.Len(t, org, 1)
	everything, err := s.ActiveRevisions(ctx, "")
	require.NoError(t, err)
	assert.Len(t, everything, 2)

	_, err = s.ActivateRevision(ctx, "rev_missing")
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func testWatch(t *testing.T, s store.Store) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := s.WatchConfig(ctx)
	require.NoError(t, err)

	r, err := s.PutRevision(ctx, store.Revision{Scope: store.ScopeOrg, Object: "schedules",
		Content: json.RawMessage(`[]`), Author: "ana"}, true)
	require.NoError(t, err)
	select {
	case c := <-ch:
		assert.Equal(t, store.ConfigChange{Scope: store.ScopeOrg, Object: "schedules", RevisionID: r.ID}, c)
	case <-time.After(5 * time.Second):
		t.Fatal("no change delivered")
	}

	// Storing without activating announces nothing.
	_, err = s.PutRevision(ctx, store.Revision{Scope: store.ScopeOrg, Object: "schedules",
		Content: json.RawMessage(`[1]`), Author: "ana"}, false)
	require.NoError(t, err)
	select {
	case c := <-ch:
		t.Fatalf("unexpected change %+v", c)
	case <-time.After(200 * time.Millisecond):
	}

	cancel()
	select {
	case _, open := <-ch:
		assert.False(t, open, "the channel closes with the context")
	case <-time.After(5 * time.Second):
		t.Fatal("channel not closed")
	}
}

func testDrafts(t *testing.T, s store.Store) {
	ctx := context.Background()
	d := &store.SkillDraft{Scope: store.ScopeOrg, Name: "fix-bug", Author: "ana", Editors: []string{"ana"},
		Files: map[string]string{"SKILL.md": "---\nname: fix-bug\n---\nv1"}}
	require.NoError(t, s.PutDraft(ctx, d))
	require.NotEmpty(t, d.ID)
	assert.Equal(t, 1, d.Version)
	got, err := s.GetDraft(ctx, d.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"ana"}, got.Editors)

	stale := *d
	d.Files["SKILL.md"] = "---\nname: fix-bug\n---\nv2"
	d.Tests = []string{"ses_1"}
	d.Editors = []string{"ana", "bo"}
	require.NoError(t, s.PutDraft(ctx, d))
	assert.Equal(t, 2, d.Version)

	stale.Files = map[string]string{"SKILL.md": "lost update"}
	assert.ErrorIs(t, s.PutDraft(ctx, &stale), store.ErrConflict, "an edit of a stale version is refused")

	got, err = s.GetDraft(ctx, d.ID)
	require.NoError(t, err)
	assert.Contains(t, got.Files["SKILL.md"], "v2")
	assert.Equal(t, []string{"ses_1"}, got.Tests)
	assert.Equal(t, []string{"ana", "bo"}, got.Editors, "who wrote the draft is kept")

	list, err := s.ListDrafts(ctx, store.ScopeOrg)
	require.NoError(t, err)
	assert.Len(t, list, 1)
	none, err := s.ListDrafts(ctx, store.RepoScope("x/y/z"))
	require.NoError(t, err)
	assert.Empty(t, none)

	require.NoError(t, s.DeleteDraft(ctx, d.ID))
	_, err = s.GetDraft(ctx, d.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
	assert.ErrorIs(t, s.DeleteDraft(ctx, d.ID), store.ErrNotFound)
}

func testProposals(t *testing.T, s store.Store) {
	ctx := context.Background()
	api := store.RepoScope("forgejo/acme/api")
	p := &store.Proposal{Scope: store.ScopeOrg, Skill: "fix-bug", Status: store.ProposalProposing, Trigger: "manual", RequestedBy: "ana"}
	require.NoError(t, s.PutProposal(ctx, p))
	require.NotEmpty(t, p.ID)
	assert.Equal(t, 1, p.Version)
	assert.False(t, p.CreatedAt.IsZero())

	// One open proposal per skill and scope: a second one is refused while
	// the first is being written, measured or waiting for a person.
	second := &store.Proposal{Scope: store.ScopeOrg, Skill: "fix-bug", Status: store.ProposalProposing}
	assert.ErrorIs(t, s.PutProposal(ctx, second), store.ErrConflict)
	assert.Empty(t, second.ID, "a refused proposal gets no ID")
	// Another skill, or the same skill in another scope, is its own matter.
	require.NoError(t, s.PutProposal(ctx, &store.Proposal{Scope: store.ScopeOrg, Skill: "triage", Status: store.ProposalProposing}))
	inRepo := &store.Proposal{Scope: api, Skill: "fix-bug", Status: store.ProposalProposing}
	require.NoError(t, s.PutProposal(ctx, inRepo))

	// The proposal is written, measured and left for a person.
	stale := *p
	p.Status, p.DraftID, p.Summary = store.ProposalEvaluating, "drf_1", "Run the linter before finishing."
	p.Files = map[string]string{"SKILL.md": "---\nname: fix-bug\n---\nv2"}
	p.Rationale = []store.ProposalChange{{Change: "Tell the agent to run the linter.", Evidence: []string{"E1", "E2"}}}
	p.Evidence = []store.Evidence{
		{Ref: "E1", Kind: store.EvidenceCritic, SessionID: "ses_1", Text: "check \"lint\" failed"},
		{Ref: "E2", Kind: store.EvidenceLesson, MemoryID: "mem_1", Repo: "forgejo/acme/api", Number: 12, URL: "https://forge.test/pr/12#c1"},
	}
	p.Loosens = []string{"max_attempts raised from 3 to 5"}
	require.NoError(t, s.PutProposal(ctx, p))
	assert.Equal(t, 2, p.Version)
	stale.Status = store.ProposalFailed
	assert.ErrorIs(t, s.PutProposal(ctx, &stale), store.ErrConflict, "a write from a stale version is refused")

	p.Status, p.Measured, p.EvalRunID, p.BaselineRunID, p.PassRate, p.BaselinePassRate = store.ProposalReady, true, "evl_2", "evl_1", 1, 0.5
	require.NoError(t, s.PutProposal(ctx, p))
	assert.ErrorIs(t, s.PutProposal(ctx, &store.Proposal{Scope: store.ScopeOrg, Skill: "fix-bug", Status: store.ProposalProposing}),
		store.ErrConflict, "a proposal that waits for a person is still open")

	got, err := s.GetProposal(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ProposalReady, got.Status)
	assert.Equal(t, "drf_1", got.DraftID)
	assert.Equal(t, p.Rationale, got.Rationale)
	require.Len(t, got.Evidence, 2)
	assert.Equal(t, "mem_1", got.Evidence[1].MemoryID)
	assert.Equal(t, []string{"max_attempts raised from 3 to 5"}, got.Loosens)
	assert.True(t, got.Measured)
	assert.InDelta(t, 0.5, got.BaselinePassRate, 1e-9)
	assert.Equal(t, 3, got.Version)
	assert.Equal(t, "ana", got.RequestedBy)

	// A person rejects it with a reason. The record stays, and the skill can
	// be proposed for again.
	got.Status, got.DecidedBy, got.Reason, got.DraftID, got.ClosedAt = store.ProposalRejected, "bo@acme.test", "too long", "", time.Now().UTC()
	require.NoError(t, s.PutProposal(ctx, got))
	next := &store.Proposal{Scope: store.ScopeOrg, Skill: "fix-bug", Status: store.ProposalProposing}
	require.NoError(t, s.PutProposal(ctx, next))

	// Listings are newest first and narrow by scope, skill and openness.
	all, err := s.ListProposals(ctx, store.ProposalFilter{})
	require.NoError(t, err)
	require.Len(t, all, 4)
	assert.Equal(t, next.ID, all[0].ID)
	assert.Equal(t, p.ID, all[3].ID)
	forSkill, err := s.ListProposals(ctx, store.ProposalFilter{Scope: store.ScopeOrg, Skill: "fix-bug"})
	require.NoError(t, err)
	require.Len(t, forSkill, 2)
	assert.Equal(t, "too long", forSkill[1].Reason)
	assert.Equal(t, "bo@acme.test", forSkill[1].DecidedBy)
	assert.False(t, forSkill[1].ClosedAt.IsZero())
	open, err := s.ListProposals(ctx, store.ProposalFilter{Scope: store.ScopeOrg, Skill: "fix-bug", Open: true})
	require.NoError(t, err)
	require.Len(t, open, 1)
	assert.Equal(t, next.ID, open[0].ID)
	repoOnly, err := s.ListProposals(ctx, store.ProposalFilter{Scope: api})
	require.NoError(t, err)
	require.Len(t, repoOnly, 1)
	assert.Equal(t, inRepo.ID, repoOnly[0].ID)
	limited, err := s.ListProposals(ctx, store.ProposalFilter{Limit: 2})
	require.NoError(t, err)
	assert.Len(t, limited, 2)

	_, err = s.GetProposal(ctx, "prp_missing")
	assert.ErrorIs(t, err, store.ErrNotFound)
	assert.ErrorIs(t, s.PutProposal(ctx, &store.Proposal{ID: "prp_missing", Scope: store.ScopeOrg, Skill: "x", Version: 1}), store.ErrNotFound)

	// Every status but the three open ones lets the next proposal in.
	for _, status := range []string{store.ProposalApproved, store.ProposalRejected, store.ProposalDidNotHoldUp, store.ProposalRefused,
		store.ProposalNothing, store.ProposalFailed} {
		assert.False(t, store.ProposalOpen(status), status)
		cur := &store.Proposal{Scope: api, Skill: "review-pr", Status: store.ProposalProposing}
		require.NoError(t, s.PutProposal(ctx, cur), status)
		cur.Status = status
		require.NoError(t, s.PutProposal(ctx, cur), status)
	}

	// A draft kōjō wrote names its proposal, and keeps naming it.
	d := &store.SkillDraft{Scope: store.ScopeOrg, Name: "fix-bug", Author: store.ProposalAuthor, ProposalID: p.ID,
		Files: map[string]string{"SKILL.md": "v2"}}
	require.NoError(t, s.PutDraft(ctx, d))
	d.ProposalID, d.EvalRunID = "", "evl_2"
	require.NoError(t, s.PutDraft(ctx, d))
	saved, err := s.GetDraft(ctx, d.ID)
	require.NoError(t, err)
	assert.Equal(t, p.ID, saved.ProposalID, "an update cannot detach a draft from its proposal")
	assert.Equal(t, "evl_2", saved.EvalRunID)
	assert.Equal(t, store.ProposalAuthor, saved.Author)
}

func testSkillIndex(t *testing.T, s store.Store) {
	ctx := context.Background()
	repo := "forgejo/acme/api"
	require.NoError(t, s.ReplaceSkillIndex(ctx, repo, []store.SkillIndexEntry{
		{Name: "triage", Layer: "builtin"},
		{Name: "fix-bug", Layer: "repo", SHA: "abc123", Overrides: []string{"org", "builtin"}},
	}))
	got, err := s.ListSkillIndex(ctx, repo)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, "fix-bug", got[0].Name, "sorted by name")
	assert.Equal(t, []string{"org", "builtin"}, got[0].Overrides)

	require.NoError(t, s.ReplaceSkillIndex(ctx, repo, []store.SkillIndexEntry{{Name: "triage", Layer: "org", Revision: "rev_9"}}))
	got, err = s.ListSkillIndex(ctx, repo)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "org", got[0].Layer)
}

func testMemory(t *testing.T, s store.Store) {
	ctx := context.Background()
	api, web := "forgejo/acme/api", "forgejo/acme/web"
	for _, m := range []*store.Memory{
		{Repo: api, Topic: "testing", Content: "Run make test before pushing; integration tests need docker."},
		{Repo: api, Topic: "style", Content: "Errors are wrapped with fmt.Errorf and %w."},
		{Repo: web, Topic: "testing", Content: "The web repo uses vitest for testing."},
		{Topic: "org", Content: "Every pull request needs a changelog entry for testing notes."},
	} {
		require.NoError(t, s.AddMemory(ctx, m))
		require.NotEmpty(t, m.ID)
	}

	hits, err := s.SearchMemory(ctx, store.MemoryQuery{Repo: api, Text: "testing docker", K: 5})
	require.NoError(t, err)
	require.NotEmpty(t, hits)
	assert.Contains(t, hits[0].Content, "docker", "the best match comes first")
	for _, h := range hits {
		assert.NotEqual(t, web, h.Repo, "another repository's memory never leaks")
	}
	var sawOrg bool
	for _, h := range hits {
		sawOrg = sawOrg || h.Repo == ""
	}
	assert.True(t, sawOrg, "org-wide memories are searched too")

	nothing, err := s.SearchMemory(ctx, store.MemoryQuery{Repo: api, Text: "kubernetes"})
	require.NoError(t, err)
	assert.Empty(t, nothing)

	list, err := s.ListMemory(ctx, store.MemoryFilter{Repo: api})
	require.NoError(t, err)
	assert.Len(t, list, 2)
	all, err := s.ListMemory(ctx, store.MemoryFilter{})
	require.NoError(t, err)
	assert.Len(t, all, 4, "without a repository every team memory is listed")
	assert.Contains(t, all[0].Content, "changelog", "newest first")

	got, err := s.GetMemory(ctx, list[0].ID)
	require.NoError(t, err)
	assert.Equal(t, list[0].Content, got.Content)

	require.NoError(t, s.DeleteMemory(ctx, list[0].ID))
	assert.ErrorIs(t, s.DeleteMemory(ctx, list[0].ID), store.ErrNotFound)
	_, err = s.GetMemory(ctx, list[0].ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

// A personal memory is returned only when the query names its owner, in
// search and in listings alike, and team memory is unchanged by it.
func testPersonalMemory(t *testing.T, s store.Store) {
	ctx := context.Background()
	api := "forgejo/acme/api"
	ana, bo := store.PersonKey("email", "Ana@Example.com"), store.PersonKey("github", "bo")
	assert.Equal(t, "email:ana@example.com", ana)
	assert.Empty(t, store.PersonKey("github", " "), "no key without an id")
	for _, m := range []*store.Memory{
		{Repo: api, Topic: "testing", Content: "The team runs the review checklist before merging."},
		{Person: ana, Topic: "review", Content: "Ana wants pull requests under 200 lines for review."},
		{Person: ana, Repo: api, Topic: "review", Content: "In the api repository Ana owns the billing review."},
		{Person: bo, Topic: "review", Content: "Bo wants Rust lifetimes explained in every review."},
	} {
		require.NoError(t, s.AddMemory(ctx, m))
	}
	contents := func(list []store.Memory) []string {
		var out []string
		for _, m := range list {
			out = append(out, m.Content)
		}
		return out
	}

	team, err := s.SearchMemory(ctx, store.MemoryQuery{Repo: api, Text: "review", K: 10})
	require.NoError(t, err)
	require.Len(t, team, 1, "without a person only team memory is searched: %v", contents(team))
	assert.Empty(t, team[0].Person)

	mine, err := s.SearchMemory(ctx, store.MemoryQuery{Repo: api, Person: ana, Text: "review", K: 10})
	require.NoError(t, err)
	assert.Len(t, mine, 3, "the team's and Ana's own: %v", contents(mine))
	for _, m := range mine {
		assert.NotEqual(t, bo, m.Person, "another person's memory never leaks")
	}

	elsewhere, err := s.SearchMemory(ctx, store.MemoryQuery{Repo: "forgejo/acme/web", Person: ana, Text: "review", K: 10})
	require.NoError(t, err)
	require.Len(t, elsewhere, 1, "a personal memory tied to a repository stays there: %v", contents(elsewhere))
	assert.Contains(t, elsewhere[0].Content, "200 lines")

	only, err := s.SearchMemory(ctx, store.MemoryQuery{Repo: api, Person: ana, PersonOnly: true, Text: "review", K: 10})
	require.NoError(t, err)
	assert.Len(t, only, 2)

	nobody, err := s.SearchMemory(ctx, store.MemoryQuery{Repo: api, PersonOnly: true, Text: "review", K: 10})
	require.NoError(t, err)
	assert.Empty(t, nobody, "person-only without a person is nothing, not everything")

	list, err := s.ListMemory(ctx, store.MemoryFilter{})
	require.NoError(t, err)
	assert.Len(t, list, 1, "the default listing is team memory")
	list, err = s.ListMemory(ctx, store.MemoryFilter{Person: bo})
	require.NoError(t, err)
	assert.Len(t, list, 2, "the team's and Bo's")
	list, err = s.ListMemory(ctx, store.MemoryFilter{Person: bo, PersonOnly: true})
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, bo, list[0].Person)
	list, err = s.ListMemory(ctx, store.MemoryFilter{PersonOnly: true})
	require.NoError(t, err)
	assert.Empty(t, list)
	list, err = s.ListMemory(ctx, store.MemoryFilter{Person: "email:someone@else.example", PersonOnly: true})
	require.NoError(t, err)
	assert.Empty(t, list)

	got, err := s.GetMemory(ctx, list0(t, s, ana).ID)
	require.NoError(t, err)
	assert.Equal(t, ana, got.Person, "the owner is stored")
}

func list0(t *testing.T, s store.Store, person string) store.Memory {
	t.Helper()
	list, err := s.ListMemory(context.Background(), store.MemoryFilter{Person: person, PersonOnly: true, Limit: 1})
	require.NoError(t, err)
	require.Len(t, list, 1)
	return list[0]
}

// Lessons learned from reviews are team memory of kind lesson, with a skill
// and a source that names the pull request and the reviewer. A lesson the
// curator merged is a lesson too, whatever its source; a retired one is
// not listed.
func testLessons(t *testing.T, s store.Store) {
	ctx := context.Background()
	api, web := "forgejo/acme/api", "forgejo/acme/web"
	review := &store.Memory{Repo: api, Kind: store.MemoryLesson, Skill: "fix-bug", Source: store.ReviewSource(12, "ana"),
		URL: "https://forge.test/acme/api/pulls/12#c1", Topic: "testing",
		Content: "Never mock the database in this repository: tests run against a real one."}
	replaced := &store.Memory{Repo: api, Kind: store.MemoryLesson, Skill: "fix-bug", Source: store.ReviewSource(11, "bo"),
		URL: "https://forge.test/acme/api/pulls/11#c4", Topic: "errors", Content: "Wrap errors with %w."}
	for _, m := range []*store.Memory{
		review,
		{Repo: api, Kind: store.MemoryLesson, Skill: "build-feature", Source: store.ReviewSource(14, "bo"), Topic: "style",
			Content: "Public functions get a doc comment."},
		{Repo: web, Kind: store.MemoryLesson, Skill: "fix-bug", Source: store.ReviewSource(3, "ana"), Topic: "testing",
			Content: "Use vitest, not jest."},
		{Repo: api, Skill: "fix-bug", Source: "session:ses_1", Topic: "testing", Content: "A fact a session saved about fix-bug."},
		{Repo: api, Source: "user:ana@example.com", Topic: "testing", Content: "A fact added by hand."},
		replaced,
	} {
		require.NoError(t, s.AddMemory(ctx, m))
	}
	curated := &store.Memory{Repo: api, Kind: store.MemoryLesson, Skill: "fix-bug", Source: store.CuratorSource("cur_1"),
		Topic: "errors", Content: "Wrap every returned error with %w and say what failed.",
		Origins: []store.MemoryOrigin{{Source: replaced.Source, URL: replaced.URL, At: replaced.CreatedAt}}}
	require.NoError(t, s.AddMemory(ctx, curated))
	require.NoError(t, s.RetireMemory(ctx, replaced.ID, curated.ID))

	lessons, err := s.ListMemory(ctx, store.Lessons(api, "fix-bug"))
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{review.ID, curated.ID}, memoryIDs(lessons),
		"the lessons for one skill in one repository: a curated one is there, the one it retired is not")
	for _, l := range lessons {
		if l.ID != review.ID {
			continue
		}
		assert.Equal(t, "fix-bug", l.Skill)
		assert.Equal(t, store.MemoryLesson, l.Kind)
		assert.Equal(t, "https://forge.test/acme/api/pulls/12#c1", l.URL)
		n, reviewer, ok := store.ParseReviewSource(l.Source)
		assert.True(t, ok)
		assert.Equal(t, 12, n)
		assert.Equal(t, "ana", reviewer)
	}

	lessons, err = s.ListMemory(ctx, store.Lessons(api, ""))
	require.NoError(t, err)
	assert.Len(t, lessons, 3, "every live lesson of the repository")
	bySkill, err := s.ListMemory(ctx, store.MemoryFilter{Repo: api, Skill: "fix-bug"})
	require.NoError(t, err)
	assert.Len(t, bySkill, 3, "a skill filter alone also finds what sessions saved")
	exact, err := s.ListMemory(ctx, store.MemoryFilter{Source: "session:ses_1"})
	require.NoError(t, err)
	assert.Len(t, exact, 1, "a source without a trailing colon matches exactly")

	hits, err := s.SearchMemory(ctx, store.MemoryQuery{Repo: api, Text: "mock database"})
	require.NoError(t, err)
	require.NotEmpty(t, hits)
	assert.Equal(t, "fix-bug", hits[0].Skill, "a search returns the skill and the source too")
	assert.Equal(t, store.ReviewSource(12, "ana"), hits[0].Source)

	_, _, ok := store.ParseReviewSource("session:ses_1")
	assert.False(t, ok)
	_, _, ok = store.ParseReviewSource("review:x:ana")
	assert.False(t, ok)
}

func testPullRequests(t *testing.T, s store.Store) {
	ctx := context.Background()
	api := "forgejo/acme/api"
	_, err := s.GetPullRequest(ctx, api, 7)
	require.ErrorIs(t, err, store.ErrNotFound, "a pull request nobody recorded is not kōjō's")

	opened := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	pr := store.PullRequest{Repo: api, Number: 7, SessionID: "ses_1", Skill: "fix-bug", Skills: []string{"reproduce-bug", "fix-bug"},
		Branch: "kojo/fix-7", URL: "https://forge.test/acme/api/pulls/7", OpenedAt: opened}
	require.NoError(t, s.RecordPullRequest(ctx, pr))
	// Recording it again (a session resumed after a crash) changes nothing.
	again := pr
	again.Skill, again.SessionID = "other", "ses_2"
	require.NoError(t, s.RecordPullRequest(ctx, again))

	got, err := s.GetPullRequest(ctx, api, 7)
	require.NoError(t, err)
	assert.Equal(t, "ses_1", got.SessionID)
	assert.Equal(t, "fix-bug", got.Skill)
	assert.Equal(t, []string{"reproduce-bug", "fix-bug"}, got.Skills)
	assert.Equal(t, store.PROpen, got.State)
	assert.False(t, got.HumanEdited)
	assert.True(t, got.ClosedAt.IsZero())
	assert.WithinDuration(t, opened, got.OpenedAt, time.Millisecond)
	_, err = s.GetPullRequest(ctx, "forgejo/acme/web", 7)
	require.ErrorIs(t, err, store.ErrNotFound, "the number alone does not identify it")

	got.HumanEdited, got.State, got.ClosedAt = true, store.PRMerged, time.Now().UTC()
	require.NoError(t, s.UpdatePullRequest(ctx, got))
	got, err = s.GetPullRequest(ctx, api, 7)
	require.NoError(t, err)
	assert.Equal(t, store.PRMerged, got.State)
	assert.True(t, got.HumanEdited)
	assert.False(t, got.ClosedAt.IsZero())
	assert.Equal(t, "kojo/fix-7", got.Branch, "an update leaves what was recorded")
	assert.ErrorIs(t, s.UpdatePullRequest(ctx, &store.PullRequest{Repo: api, Number: 99, State: store.PRClosed}), store.ErrNotFound)

	require.NoError(t, s.RecordPullRequest(ctx, store.PullRequest{Repo: api, Number: 8, Skill: "build-feature", OpenedAt: opened.Add(30 * time.Minute)}))
	require.NoError(t, s.RecordPullRequest(ctx, store.PullRequest{Repo: "forgejo/acme/web", Number: 1, OpenedAt: opened.Add(-48 * time.Hour)}))
	list, err := s.ListPullRequests(ctx, store.PullRequestFilter{})
	require.NoError(t, err)
	require.Len(t, list, 3)
	assert.Equal(t, 8, list[0].Number, "newest first")
	list, err = s.ListPullRequests(ctx, store.PullRequestFilter{Repo: api})
	require.NoError(t, err)
	assert.Len(t, list, 2)
	list, err = s.ListPullRequests(ctx, store.PullRequestFilter{Since: opened.Add(-time.Minute)})
	require.NoError(t, err)
	assert.Len(t, list, 2, "only the ones opened since")
}

func testEvals(t *testing.T, s store.Store) {
	ctx := context.Background()
	run := &store.EvalRun{Skill: "fix-bug", Status: "running", Revision: "rev_1"}
	require.NoError(t, s.PutEvalRun(ctx, run))
	require.NotEmpty(t, run.ID)

	run.Status, run.PassRate = "done", 0.5
	run.Cases = []store.EvalCase{{Name: "off-by-one", Passed: true, Attempts: 1}, {Name: "nil-map", Passed: false, Attempts: 3}}
	require.NoError(t, s.PutEvalRun(ctx, run))
	require.NoError(t, s.PutEvalRun(ctx, &store.EvalRun{Skill: "triage", Status: "done", PassRate: 1}))

	got, err := s.GetEvalRun(ctx, run.ID)
	require.NoError(t, err)
	assert.Equal(t, "done", got.Status)
	assert.Len(t, got.Cases, 2)

	forSkill, err := s.ListEvalRuns(ctx, "fix-bug", 0)
	require.NoError(t, err)
	assert.Len(t, forSkill, 1)
	all, err := s.ListEvalRuns(ctx, "", 0)
	require.NoError(t, err)
	require.Len(t, all, 2)
	assert.Equal(t, "triage", all[0].Skill, "newest first")

	_, err = s.GetEvalRun(ctx, "evl_missing")
	assert.ErrorIs(t, err, store.ErrNotFound)

	// An eval from a repository's history keeps its part in the run, and
	// its sessions keep theirs in the request and the result.
	accepted := true
	hist := &store.EvalRun{Skill: "fix-bug", Status: store.EvalValidated, History: &store.HistoryRun{Repo: "github/acme/api", TestCmd: "go test ./...",
		Limit: 3, Since: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC), Scanned: 4, Skipped: []store.HistorySkip{{PR: 9, Reason: "it changes no test file"}},
		Estimate: &store.HistoryEstimate{Cases: 1, PerSessionUSD: 2, MaxCostUSD: 2}},
		Cases: []store.EvalCase{{Name: "#1", Similarity: -1, History: &store.HistoryCase{State: store.CaseValid, Issue: 1, PR: 2,
			FixSHA: "f1", BaseSHA: "b1", Tests: []string{"a_test.go"}, Code: []string{"a.go"}, CriticPassed: &accepted,
			TestRun: &store.TestRun{What: "the fix's tests", ExitCode: 1, Output: "FAIL"}}}}}
	require.NoError(t, s.PutEvalRun(ctx, hist))
	got, err = s.GetEvalRun(ctx, hist.ID)
	require.NoError(t, err)
	assert.Equal(t, hist.History, got.History)
	require.Len(t, got.Cases, 1)
	assert.Equal(t, hist.Cases[0].History, got.Cases[0].History)

	r := req("replay issue #1")
	r.History = &store.HistoryRequest{FixPR: 2, FixSHA: "f1", BaseSHA: "b1", Cutoff: time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC),
		Check: &store.HistoryCheck{TestCmd: "go test ./...", Tests: []string{"a_test.go"}, Code: []string{"a.go"}}}
	ses, err := s.Enqueue(ctx, r)
	require.NoError(t, err)
	ses.Result = &store.SessionResult{Outcome: "dry_run", History: &store.HistoryOutcome{BaseSHA: "b1", Runs: []store.TestRun{{What: "x", ExitCode: 0}}}}
	require.NoError(t, s.UpdateSession(ctx, ses))
	back, err := s.GetSession(ctx, ses.ID)
	require.NoError(t, err)
	assert.Equal(t, r.History, back.Request.History)
	assert.Equal(t, ses.Result.History, back.Result.History)
}

func testApprovals(t *testing.T, s store.Store) {
	ctx := context.Background()
	ses, err := s.Enqueue(ctx, req("approve me"))
	require.NoError(t, err)
	claimed, err := s.Claim(ctx, "w1", time.Minute)
	require.NoError(t, err)
	require.Equal(t, ses.ID, claimed.ID)

	deadline := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	a := &store.Approval{SessionID: ses.ID, Kind: "open_pr", Title: "Open PR?",
		Thread: &store.ThreadRef{Surface: "slack", Channel: "C1", ThreadID: "1.2"}, Deadline: deadline}
	require.NoError(t, s.PutApproval(ctx, a))
	require.NoError(t, s.Release(ctx, ses.ID, "w1", store.SessionWaiting, deadline))

	none, err := s.Claim(ctx, "w1", time.Minute)
	require.NoError(t, err)
	assert.Nil(t, none, "a waiting session is not runnable before its deadline")

	decided, err := s.DecideApproval(ctx, a.ID, "approved", "bo")
	require.NoError(t, err)
	assert.Equal(t, "approved", decided.Status)
	assert.Equal(t, "bo", decided.DecidedBy)
	assert.Equal(t, "C1", decided.Thread.Channel)
	assert.True(t, deadline.Equal(decided.Deadline), "the deadline is kept: %s", decided.Deadline)

	_, err = s.DecideApproval(ctx, a.ID, "denied", "cy")
	assert.ErrorIs(t, err, store.ErrConflict, "the first decision stands")

	got, err := s.GetApproval(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, "approved", got.Status)

	resumed, err := s.Claim(ctx, "w2", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, resumed, "a decision makes the session runnable again")
	assert.Equal(t, ses.ID, resumed.ID)

	_, err = s.DecideApproval(ctx, "apr_missing", "approved", "bo")
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Without a decision, a waiting session is runnable again once its
	// deadline has passed: the worker that claims it acts on the deadline.
	require.NoError(t, s.Release(ctx, ses.ID, "w2", store.SessionWaiting, time.Now().Add(-time.Minute)))
	woken, err := s.Claim(ctx, "w3", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, woken, "a waiting session wakes at its deadline")
	assert.Equal(t, ses.ID, woken.ID)
	none, err = s.Claim(ctx, "w4", time.Minute)
	require.NoError(t, err)
	assert.Nil(t, none, "one worker holds it")

	expired, err := s.DecideApproval(ctx, a.ID, "expired", "kojo")
	assert.ErrorIs(t, err, store.ErrConflict, "a decided approval does not expire")
	assert.Nil(t, expired)
}

func testMisc(t *testing.T, s store.Store) {
	ctx := context.Background()
	require.NoError(t, s.Ping(ctx))

	require.NoError(t, s.UpsertUser(ctx, store.User{Subject: "sub-1", Email: "ana@example.com", Name: "Ana"}))
	require.NoError(t, s.UpsertUser(ctx, store.User{Subject: "sub-1", Email: "ana@example.com", Name: "Ana B"}))
	users, err := s.ListUsers(ctx)
	require.NoError(t, err)
	require.Len(t, users, 1)
	assert.Equal(t, "Ana B", users[0].Name)

	_, err = s.GetScheduleState(ctx, "org/digest")
	assert.ErrorIs(t, err, store.ErrNotFound)
	at := time.Now().UTC().Truncate(time.Second)
	require.NoError(t, s.PutScheduleState(ctx, store.ScheduleState{Key: "org/digest", LastRun: at, LastSession: "ses_1"}))
	st, err := s.GetScheduleState(ctx, "org/digest")
	require.NoError(t, err)
	assert.True(t, at.Equal(st.LastRun))
	assert.Equal(t, "ses_1", st.LastSession)

	release, ok, err := s.TryLead(ctx, "scheduler")
	require.NoError(t, err)
	require.True(t, ok)
	_, ok2, err := s.TryLead(ctx, "scheduler")
	require.NoError(t, err)
	assert.False(t, ok2, "one leader at a time")
	release()
	release2, ok3, err := s.TryLead(ctx, "scheduler")
	require.NoError(t, err)
	require.True(t, ok3, "leadership is free again after release")
	release2()
}

// testAlertSessions covers the filter alert intake uses: the sessions of one
// issue of a source, and those of one project and environment.
func testAlertSessions(t *testing.T, s store.Store) {
	ctx := context.Background()
	// entry is the repos entry that took the alert, as the core writes it.
	alert := func(issue, project, env, entry string) store.Request {
		r := req("an alert")
		r.Surface, r.Kind = "sentry", store.KindAlert
		r.Alert = &store.AlertRef{Source: "sentry", IssueID: issue, ShortID: "API-" + issue, URL: "https://sentry.io/organizations/acme/issues/" + issue + "/",
			Project: project, Environment: env, Entry: entry, Title: "TypeError: x is undefined", Count: 37,
			FirstSeen: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC), Delivery: "d-" + issue}
		return r
	}
	onFirst := alert("101", "api", "production", "api/production")
	first, err := s.Enqueue(ctx, onFirst)
	require.NoError(t, err)
	second, err := s.Enqueue(ctx, alert("102", "api", "Production", "api/production"))
	require.NoError(t, err)
	other, err := s.Enqueue(ctx, alert("103", "api", "staging", "api/"))
	require.NoError(t, err)
	_, err = s.Enqueue(ctx, req("not an alert"))
	require.NoError(t, err)

	ids := func(f store.SessionFilter) []string {
		t.Helper()
		list, err := s.ListSessions(ctx, f)
		require.NoError(t, err)
		var out []string
		for _, ses := range list {
			out = append(out, ses.ID)
		}
		return out
	}
	// An issue is found by its source and ID.
	assert.Equal(t, []string{first.ID}, ids(store.SessionFilter{Alert: &store.AlertRef{Source: "sentry", IssueID: "101"}, Open: true}))
	assert.Empty(t, ids(store.SessionFilter{Alert: &store.AlertRef{Source: "datadog", IssueID: "101"}}))
	assert.Empty(t, ids(store.SessionFilter{Alert: &store.AlertRef{Source: "sentry", IssueID: "104"}}))
	// The entry that took them, for the daily bound, whatever the case the
	// events wrote their environment in.
	assert.ElementsMatch(t, []string{first.ID, second.ID}, ids(store.SessionFilter{Alert: &store.AlertRef{Source: "sentry", Entry: "api/production"}}))
	assert.Equal(t, []string{other.ID}, ids(store.SessionFilter{Alert: &store.AlertRef{Source: "sentry", Entry: "api/"}}))
	assert.Empty(t, ids(store.SessionFilter{Alert: &store.AlertRef{Source: "sentry", Entry: "web/"}}))
	assert.ElementsMatch(t, []string{first.ID, second.ID, other.ID}, ids(store.SessionFilter{Alert: &store.AlertRef{Source: "sentry"}}),
		"every alert of the source, and nothing else")
	got, err := s.GetSession(ctx, first.ID)
	require.NoError(t, err)
	assert.Equal(t, onFirst.Alert, got.Request.Alert, "the alert is kept with the request")
	assert.Equal(t, store.KindAlert, got.Trigger)

	require.NoError(t, s.RequestCancel(ctx, first.ID))
	assert.Empty(t, ids(store.SessionFilter{Alert: &store.AlertRef{Source: "sentry", IssueID: "101"}, Open: true}), "a session that is over is not open")
	assert.Equal(t, []string{first.ID}, ids(store.SessionFilter{Alert: &store.AlertRef{Source: "sentry", IssueID: "101"}}))
}

// testOpenSessions covers the filters intake uses to find the session a
// mention or a chat reply belongs to.
func testOpenSessions(t *testing.T, s store.Store) {
	ctx := context.Background()
	onIssue := req("fix it")
	onIssue.Number = 7
	issue, err := s.Enqueue(ctx, onIssue)
	require.NoError(t, err)
	onPR := req("review it")
	onPR.Number, onPR.IsPR = 7, true
	pr, err := s.Enqueue(ctx, onPR)
	require.NoError(t, err)
	inChat := req("a question")
	inChat.Thread = &store.ThreadRef{Surface: "slack", Channel: "C1", ThreadID: "100.1"}
	chat, err := s.Enqueue(ctx, inChat)
	require.NoError(t, err)
	onTicket := req("a ticket")
	onTicket.Ticket = &store.TicketRef{Tracker: "linear", ID: "9f1c", Key: "ENG-7", URL: "https://linear.app/acme/issue/ENG-7"}
	ticket, err := s.Enqueue(ctx, onTicket)
	require.NoError(t, err)

	ids := func(f store.SessionFilter) []string {
		t.Helper()
		list, err := s.ListSessions(ctx, f)
		require.NoError(t, err)
		var out []string
		for _, ses := range list {
			out = append(out, ses.ID)
		}
		return out
	}
	assert.Equal(t, []string{issue.ID}, ids(store.SessionFilter{Repo: onIssue.Repo, Number: 7, Open: true}),
		"an issue and a pull request with the same number are told apart")
	assert.Equal(t, []string{pr.ID}, ids(store.SessionFilter{Repo: onIssue.Repo, Number: 7, IsPR: true, Open: true}))
	assert.Empty(t, ids(store.SessionFilter{Repo: onIssue.Repo, Number: 8, Open: true}))
	assert.Equal(t, []string{chat.ID}, ids(store.SessionFilter{Thread: inChat.Thread, Open: true}))
	assert.Empty(t, ids(store.SessionFilter{Thread: &store.ThreadRef{Surface: "slack", Channel: "C1", ThreadID: "200.1"}}))
	// A ticket is found by its tracker and ID; key and URL do not matter.
	assert.Equal(t, []string{ticket.ID}, ids(store.SessionFilter{Ticket: &store.TicketRef{Tracker: "linear", ID: "9f1c"}, Open: true}))
	assert.Empty(t, ids(store.SessionFilter{Ticket: &store.TicketRef{Tracker: "jira", ID: "9f1c"}}))
	assert.Empty(t, ids(store.SessionFilter{Ticket: &store.TicketRef{Tracker: "linear", ID: "9f1d"}}))
	got, err := s.GetSession(ctx, ticket.ID)
	require.NoError(t, err)
	assert.Equal(t, onTicket.Ticket, got.Request.Ticket, "the ticket is kept with the request")

	require.NoError(t, s.RequestCancel(ctx, issue.ID))
	assert.Empty(t, ids(store.SessionFilter{Repo: onIssue.Repo, Number: 7, Open: true}), "a session that is over is not open")
	assert.Equal(t, []string{issue.ID}, ids(store.SessionFilter{Repo: onIssue.Repo, Number: 7}))

	// A follow-up on a pull request is listed with the pull request's
	// sessions, and keeps what intake knew and what it pushed.
	follow := req("address the review")
	follow.Number, follow.IsPR = 7, true
	follow.FollowUp = &store.FollowUp{Session: issue.ID, Branch: "kojo/fix-7", Trigger: store.FollowUpCheckFailed,
		Check: &store.CheckRef{Name: "unit", SHA: "abc", URL: "https://forge/runs/1"}, Thread: inChat.Thread}
	fu, err := s.Enqueue(ctx, follow)
	require.NoError(t, err)
	fu.Result = &store.SessionResult{Outcome: "pushed", Round: 2, Commit: "def", Passed: true}
	require.NoError(t, s.UpdateSession(ctx, fu))
	list, err := s.ListSessions(ctx, store.SessionFilter{Repo: onIssue.Repo, Number: 7, IsPR: true})
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, fu.ID, list[0].ID, "newest first")
	assert.Equal(t, follow.FollowUp, list[0].Request.FollowUp)
	require.NotNil(t, list[0].Result)
	assert.Equal(t, 2, list[0].Result.Round)
	assert.Equal(t, "def", list[0].Result.Commit)
	assert.Nil(t, list[1].Request.FollowUp)
}

func testSessionMessages(t *testing.T, s store.Store) {
	ctx := context.Background()
	ses, err := s.Enqueue(ctx, req("build the export"))
	require.NoError(t, err)

	add := func(text, dedupe string, max int) (*store.SessionMessage, error) {
		m := &store.SessionMessage{SessionID: ses.ID, Surface: "github", Author: store.Actor{ID: "ana", Trusted: true},
			Text: text, Number: 3, CommentID: "c-" + text, URL: "https://forge/c/" + text, DedupeKey: dedupe}
		return m, s.AddSessionMessage(ctx, m, max)
	}
	first, err := add("use CSV, not JSON", "github:d-1", 3)
	require.NoError(t, err)
	assert.NotEmpty(t, first.ID)
	assert.Equal(t, 1, first.Seq)
	assert.Equal(t, store.MessagePending, first.Status)
	assert.False(t, first.CreatedAt.IsZero())
	_, err = add("use CSV, not JSON", "github:d-1", 3)
	assert.ErrorIs(t, err, store.ErrDuplicate, "a redelivered event is stored once")

	// The session is claimed: a running session takes messages too.
	claimed, err := s.Claim(ctx, "w1", time.Minute)
	require.NoError(t, err)
	require.Equal(t, ses.ID, claimed.ID)
	second, err := add("keep the old endpoint", "", 3)
	require.NoError(t, err)
	assert.Equal(t, 2, second.Seq)
	third, err := add("and document it", "", 3)
	require.NoError(t, err)
	_, err = add("one too many", "", 3)
	assert.ErrorIs(t, err, store.ErrLimit)

	all, err := s.ListSessionMessages(ctx, ses.ID)
	require.NoError(t, err)
	require.Len(t, all, 3)
	assert.Equal(t, []int{1, 2, 3}, []int{all[0].Seq, all[1].Seq, all[2].Seq}, "oldest first")
	assert.Equal(t, "use CSV, not JSON", all[0].Text)
	assert.Equal(t, "ana", all[0].Author.ID)
	assert.Equal(t, 3, all[0].Number)
	assert.Equal(t, "https://forge/c/use CSV, not JSON", all[0].URL)

	// Delivery: each message changes state once, whoever asks first.
	marked, err := s.MarkSessionMessages(ctx, ses.ID, []string{first.ID, second.ID}, store.MessageDelivered, "orchestrator")
	require.NoError(t, err)
	require.Len(t, marked, 2)
	assert.Equal(t, store.MessageDelivered, marked[0].Status)
	assert.Equal(t, "orchestrator", marked[0].DeliveredTo)
	assert.False(t, marked[0].DeliveredAt.IsZero())
	again, err := s.MarkSessionMessages(ctx, ses.ID, []string{first.ID, second.ID}, store.MessageDelivered, "subagent:fix-bug")
	require.NoError(t, err)
	assert.Empty(t, again, "a delivered message is not delivered again")
	other, err := s.MarkSessionMessages(ctx, "ses_other", []string{third.ID}, store.MessageDelivered, "orchestrator")
	require.NoError(t, err)
	assert.Empty(t, other, "a message is only marked through its own session")

	pending, err := s.UndeliveredMessages(ctx, ses.ID)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Equal(t, third.ID, pending[0].ID)

	unread, err := s.MarkSessionMessages(ctx, ses.ID, []string{third.ID}, store.MessageUnread, "")
	require.NoError(t, err)
	require.Len(t, unread, 1)
	assert.Equal(t, store.MessageUnread, unread[0].Status)
	assert.True(t, unread[0].DeliveredAt.IsZero(), "an unread message was never delivered")
	pending, err = s.UndeliveredMessages(ctx, ses.ID)
	require.NoError(t, err)
	assert.Empty(t, pending)

	// Only a queued or running session that was not asked to stop takes
	// messages.
	_, err = s.ListSessionMessages(ctx, "ses_missing")
	require.NoError(t, err)
	assert.ErrorIs(t, s.AddSessionMessage(ctx, &store.SessionMessage{SessionID: "ses_missing", Text: "x"}, 3), store.ErrNotFound)

	waiting, err := s.Enqueue(ctx, req("wait"))
	require.NoError(t, err)
	_, err = s.Claim(ctx, "w2", time.Minute)
	require.NoError(t, err)
	require.NoError(t, s.Release(ctx, waiting.ID, "w2", store.SessionWaiting, time.Now().Add(time.Hour)))
	assert.ErrorIs(t, s.AddSessionMessage(ctx, &store.SessionMessage{SessionID: waiting.ID, Text: "x"}, 3), store.ErrConflict)

	stopping, err := s.Enqueue(ctx, req("stop"))
	require.NoError(t, err)
	_, err = s.Claim(ctx, "w3", time.Minute)
	require.NoError(t, err)
	require.NoError(t, s.RequestCancel(ctx, stopping.ID))
	assert.ErrorIs(t, s.AddSessionMessage(ctx, &store.SessionMessage{SessionID: stopping.ID, Text: "x"}, 3), store.ErrConflict)

	require.NoError(t, s.Release(ctx, ses.ID, "w1", store.SessionSucceeded, time.Time{}))
	assert.ErrorIs(t, s.AddSessionMessage(ctx, &store.SessionMessage{SessionID: ses.ID, Text: "x"}, 10), store.ErrConflict,
		"a session that is over takes no message")
}
