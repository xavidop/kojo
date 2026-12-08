package storetest

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/store"
)

func memoryIDs(list []store.Memory) []string {
	out := make([]string, 0, len(list))
	for _, m := range list {
		out = append(out, m.ID)
	}
	return out
}

func listIDs(t *testing.T, s store.Store, f store.MemoryFilter) []string {
	t.Helper()
	list, err := s.ListMemory(context.Background(), f)
	require.NoError(t, err)
	return memoryIDs(list)
}

func searchIDs(t *testing.T, s store.Store, q store.MemoryQuery) []string {
	t.Helper()
	hits, err := s.SearchMemory(context.Background(), q)
	require.NoError(t, err)
	return memoryIDs(hits)
}

func addMemories(t *testing.T, s store.Store, list ...*store.Memory) {
	t.Helper()
	for _, m := range list {
		require.NoError(t, s.AddMemory(context.Background(), m))
		require.NotEmpty(t, m.ID)
	}
}

// testKnowledgeMemory: memories have a kind and can be retired and restored;
// source notes are listed only when asked for by kind, one live note per
// scope and server; listings filter by exact scope, review state, kind,
// server and age.
func testKnowledgeMemory(t *testing.T, s store.Store) {
	ctx := context.Background()
	api := "forgejo/acme/api"
	ana := store.PersonKey("email", "ana@example.com")

	// Retiring and restoring.
	old := &store.Memory{Repo: api, Kind: store.MemoryFact, Topic: "deploys", Content: "Deploys go out with make release on Fridays."}
	newer := &store.Memory{Repo: api, Kind: store.MemoryFact, Topic: "deploys", Source: store.CuratorSource("kp_1"),
		Content: "Deploys go out with make ship on any weekday."}
	addMemories(t, s, old, newer)
	assert.Equal(t, "curator:kp_1", newer.Source)
	require.NoError(t, s.RetireMemory(ctx, old.ID, newer.ID))

	assert.NotContains(t, listIDs(t, s, store.MemoryFilter{}), old.ID, "a retired memory is not listed")
	assert.NotContains(t, listIDs(t, s, store.MemoryFilter{Repo: api}), old.ID)
	hits := searchIDs(t, s, store.MemoryQuery{Repo: api, Text: "deploys release fridays", K: 10})
	assert.NotContains(t, hits, old.ID, "a retired memory is not searched")
	assert.Contains(t, hits, newer.ID)

	retired, err := s.ListMemory(ctx, store.MemoryFilter{Retired: store.RetiredOnly})
	require.NoError(t, err)
	require.Equal(t, []string{old.ID}, memoryIDs(retired), "retired memories are listed when asked for")
	assert.False(t, retired[0].RetiredAt.IsZero())
	assert.Equal(t, newer.ID, retired[0].SupersededBy)
	both := listIDs(t, s, store.MemoryFilter{Repo: api, Retired: store.RetiredAll})
	assert.ElementsMatch(t, []string{old.ID, newer.ID}, both)

	got, err := s.GetMemory(ctx, old.ID)
	require.NoError(t, err, "a retired memory can still be read")
	assert.True(t, got.Retired())
	assert.Equal(t, newer.ID, got.SupersededBy)
	assert.ErrorIs(t, s.RetireMemory(ctx, old.ID, ""), store.ErrConflict, "a memory is retired once")
	assert.ErrorIs(t, s.RetireMemory(ctx, "mem_missing", ""), store.ErrNotFound)

	require.NoError(t, s.RestoreMemory(ctx, old.ID))
	got, err = s.GetMemory(ctx, old.ID)
	require.NoError(t, err)
	assert.False(t, got.Retired())
	assert.True(t, got.RetiredAt.IsZero())
	assert.Empty(t, got.SupersededBy)
	assert.Contains(t, listIDs(t, s, store.MemoryFilter{Repo: api}), old.ID, "a restored memory is listed again")
	require.NoError(t, s.RestoreMemory(ctx, old.ID), "restoring a live memory changes nothing")
	assert.ErrorIs(t, s.RestoreMemory(ctx, "mem_missing"), store.ErrNotFound)

	// Source notes.
	note := &store.Memory{Repo: api, Kind: store.MemorySource, Server: "linear",
		Content: "The api team's issues live in Linear project API; trust Linear over the wiki for status."}
	addMemories(t, s, note)
	assert.NotContains(t, searchIDs(t, s, store.MemoryQuery{Repo: api, Text: "linear wiki status issues", K: 10}), note.ID,
		"a source note is never a search hit")
	for name, f := range map[string]store.MemoryFilter{
		"zero":         {},
		"exact repo":   {Repo: api, Exact: true},
		"unreviewed":   {Unreviewed: true},
		"review order": {Order: store.OrderReview},
		"another kind": {Kind: store.MemoryFact},
		"server":       {Server: "linear"},
	} {
		assert.NotContains(t, listIDs(t, s, f), note.ID, "a source note is listed only by its kind: %s", name)
	}
	assert.Equal(t, []string{note.ID}, listIDs(t, s, store.SourceNotes(api)))

	second := &store.Memory{Repo: api, Kind: store.MemorySource, Server: "linear", Content: "Linear project API, team key API."}
	assert.ErrorIs(t, s.AddMemory(ctx, second), store.ErrConflict, "one live note per scope and server")
	orgNote := &store.Memory{Kind: store.MemorySource, Server: "linear", Content: "The org's Linear workspace."}
	sentryNote := &store.Memory{Repo: api, Kind: store.MemorySource, Server: "sentry", Content: "Sentry project api."}
	addMemories(t, s, orgNote, sentryNote)
	assert.Equal(t, []string{orgNote.ID}, listIDs(t, s, store.SourceNotes("")), "the org's notes are a scope of their own")
	require.NoError(t, s.RetireMemory(ctx, note.ID, ""))
	second.ID = ""
	addMemories(t, s, second)
	assert.ElementsMatch(t, []string{second.ID, sentryNote.ID}, listIDs(t, s, store.SourceNotes(api)),
		"a scope's live notes, one per server")
	assert.Equal(t, []string{second.ID},
		listIDs(t, s, store.MemoryFilter{Repo: api, Exact: true, Kind: store.MemorySource, Server: "linear"}))
	assert.NotContains(t, listIDs(t, s, store.MemoryFilter{Retired: store.RetiredOnly}), note.ID,
		"a retired source note is listed only by its kind")
	assert.NotContains(t, listIDs(t, s, store.MemoryFilter{Retired: store.RetiredAll}), note.ID)
	assert.Equal(t, []string{note.ID}, listIDs(t, s, store.MemoryFilter{Kind: store.MemorySource, Retired: store.RetiredOnly}))
	assert.ErrorIs(t, s.RestoreMemory(ctx, note.ID), store.ErrConflict, "its scope and server have a live note")
	got, err = s.GetMemory(ctx, note.ID)
	require.NoError(t, err)
	assert.True(t, got.Retired(), "a refused restore leaves the note retired")

	// Exact scope.
	org := &store.Memory{Kind: store.MemoryFact, Content: "Every service logs JSON to stdout."}
	apiLogs := &store.Memory{Repo: api, Kind: store.MemoryFact, Content: "The api logs JSON through slog."}
	mine := &store.Memory{Person: ana, Content: "Ana reads the JSON logs with jq."}
	mineInAPI := &store.Memory{Person: ana, Repo: api, Content: "In the api Ana reads the JSON logs with jq."}
	addMemories(t, s, org, apiLogs, mine, mineInAPI)
	orgOnly, err := s.ListMemory(ctx, store.MemoryFilter{Exact: true})
	require.NoError(t, err)
	assert.Contains(t, memoryIDs(orgOnly), org.ID)
	for _, m := range orgOnly {
		assert.Empty(t, m.Repo, "an exact empty repository lists org-wide rows only")
		assert.Empty(t, m.Person)
	}
	apiOnly, err := s.ListMemory(ctx, store.MemoryFilter{Repo: api, Exact: true})
	require.NoError(t, err)
	assert.Contains(t, memoryIDs(apiOnly), apiLogs.ID)
	for _, m := range apiOnly {
		assert.Equal(t, api, m.Repo)
		assert.Empty(t, m.Person)
	}
	exact := searchIDs(t, s, store.MemoryQuery{Repo: api, Exact: true, Text: "logs json stdout", K: 10})
	assert.Contains(t, exact, apiLogs.ID)
	assert.NotContains(t, exact, org.ID, "an exact search leaves org-wide rows out")
	assert.NotContains(t, exact, mineInAPI.ID, "a personal memory needs its person")
	assert.Contains(t, searchIDs(t, s, store.MemoryQuery{Repo: api, Text: "logs json stdout", K: 10}), org.ID,
		"without Exact org-wide rows are searched")

	// Review state and order.
	rev := "forgejo/acme/review"
	a := &store.Memory{Repo: rev, Kind: store.MemoryFact, Content: "a"}
	b := &store.Memory{Repo: rev, Kind: store.MemoryFact, Content: "b"}
	c := &store.Memory{Repo: rev, Kind: store.MemoryFact, Content: "c"}
	addMemories(t, s, a, b, c)
	assert.ElementsMatch(t, []string{a.ID, b.ID, c.ID}, listIDs(t, s, store.MemoryFilter{Repo: rev, Unreviewed: true}))
	// Newest first is c, b, a; the review order is a (never), b, c.
	t0 := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	t1 := t0.Add(time.Hour)
	require.NoError(t, s.MarkMemoryReviewed(ctx, []string{c.ID, "mem_missing"}, t1), "an unknown ID is skipped")
	require.NoError(t, s.MarkMemoryReviewed(ctx, []string{b.ID}, t0))
	require.NoError(t, s.MarkMemoryReviewed(ctx, nil, t0))
	assert.Equal(t, []string{a.ID}, listIDs(t, s, store.MemoryFilter{Repo: rev, Unreviewed: true}))
	assert.Equal(t, []string{c.ID, b.ID, a.ID}, listIDs(t, s, store.MemoryFilter{Repo: rev}), "newest first")
	assert.Equal(t, []string{a.ID, b.ID, c.ID}, listIDs(t, s, store.MemoryFilter{Repo: rev, Order: store.OrderReview}),
		"never reviewed first, then the oldest review")
	got, err = s.GetMemory(ctx, c.ID)
	require.NoError(t, err)
	assert.True(t, got.ReviewedAt.Equal(t1), "reviewed at %s, want %s", got.ReviewedAt, t1)
	assert.Equal(t, []string{a.ID},
		listIDs(t, s, store.MemoryFilter{Repo: rev, Order: store.OrderReview, Limit: 1}), "the order applies before the limit")

	// Kind, server and age; what survives a round trip.
	kinds := "forgejo/acme/kinds"
	at := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	proc := &store.Memory{Repo: kinds, Kind: store.MemoryProcedure, Content: "Release: tag, then make release.",
		Origins: []store.MemoryOrigin{
			{Source: store.ReviewSource(12, "alice"), URL: "https://forge.example/acme/kinds/pulls/12#c1", At: at},
			{Source: "session:ses_1", At: at.Add(time.Hour)},
		}}
	fact := &store.Memory{Repo: kinds, Kind: store.MemoryFact, Content: "The release branch is main.",
		CreatedAt: time.Now().UTC().Add(-48 * time.Hour)}
	sentry := &store.Memory{Repo: kinds, Kind: store.MemorySource, Server: "sentry", Content: "Sentry project kinds."}
	linear := &store.Memory{Repo: kinds, Kind: store.MemorySource, Server: "linear", Content: "Linear project KND."}
	addMemories(t, s, proc, fact, sentry, linear)
	assert.Equal(t, []string{proc.ID}, listIDs(t, s, store.MemoryFilter{Repo: kinds, Kind: store.MemoryProcedure}))
	assert.Equal(t, []string{fact.ID}, listIDs(t, s, store.MemoryFilter{Repo: kinds, Kind: store.MemoryFact}))
	assert.Equal(t, []string{sentry.ID}, listIDs(t, s, store.MemoryFilter{Repo: kinds, Kind: store.MemorySource, Server: "sentry"}))
	recent := listIDs(t, s, store.MemoryFilter{Repo: kinds, Since: time.Now().UTC().Add(-24 * time.Hour)})
	assert.Contains(t, recent, proc.ID)
	assert.NotContains(t, recent, fact.ID, "created before Since")
	got, err = s.GetMemory(ctx, proc.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MemoryProcedure, got.Kind)
	require.Len(t, got.Origins, 2)
	for i, o := range proc.Origins {
		assert.Equal(t, o.Source, got.Origins[i].Source)
		assert.Equal(t, o.URL, got.Origins[i].URL)
		assert.True(t, o.At.Equal(got.Origins[i].At), "origin %d at %s, want %s", i, got.Origins[i].At, o.At)
	}
	got, err = s.GetMemory(ctx, sentry.ID)
	require.NoError(t, err)
	assert.Equal(t, "sentry", got.Server)

	// An embedding set after the memory was stored.
	assert.ErrorIs(t, s.SetMemoryEmbedding(ctx, "mem_missing", []float32{1, 0, 0}), store.ErrNotFound)
	if v, ok := s.(interface{ HasVector() bool }); ok && !v.HasVector() {
		return // no vector search: nothing more to see
	}
	vec := "forgejo/acme/vec"
	plain := &store.Memory{Repo: vec, Kind: store.MemoryFact, Content: "stored without an embedding"}
	vecNote := &store.Memory{Repo: vec, Kind: store.MemorySource, Server: "linear", Content: "a note", Embedding: []float32{1, 0, 0}}
	addMemories(t, s, plain, vecNote)
	query := store.MemoryQuery{Repo: vec, Embedding: []float32{1, 0, 0}, K: 10}
	assert.Empty(t, searchIDs(t, s, query), "no embedding, no vector hit; a note is never a hit")
	require.NoError(t, s.SetMemoryEmbedding(ctx, plain.ID, []float32{1, 0, 0}))
	vhits, err := s.SearchMemory(ctx, query)
	require.NoError(t, err)
	require.Equal(t, []string{plain.ID}, memoryIDs(vhits))
	assert.InDelta(t, 1.0, vhits[0].Score, 1e-6)
	require.NoError(t, s.RetireMemory(ctx, plain.ID, ""))
	assert.NotContains(t, searchIDs(t, s, query), plain.ID, "a retired memory is no vector hit")
}
