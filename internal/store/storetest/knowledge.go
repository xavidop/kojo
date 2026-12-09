package storetest

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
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

	// restore restores the retirement the memory has now, as a caller that
	// has just read it.
	restore := func(id string) error {
		m, err := s.GetMemory(ctx, id)
		if err != nil {
			return err
		}
		return s.RestoreMemory(ctx, id, m.RetiredAt, m.SupersededBy)
	}
	require.NoError(t, restore(old.ID))
	got, err = s.GetMemory(ctx, old.ID)
	require.NoError(t, err)
	assert.False(t, got.Retired())
	assert.True(t, got.RetiredAt.IsZero())
	assert.Empty(t, got.SupersededBy)
	assert.Contains(t, listIDs(t, s, store.MemoryFilter{Repo: api}), old.ID, "a restored memory is listed again")
	assert.ErrorIs(t, restore(old.ID), store.ErrConflict, "a live memory is not restored")
	got, err = s.GetMemory(ctx, old.ID)
	require.NoError(t, err)
	assert.False(t, got.Retired(), "a refused restore leaves a live memory live")
	assert.ErrorIs(t, s.RestoreMemory(ctx, "mem_missing", time.Time{}, ""), store.ErrNotFound)

	// Two restores at once: one makes the memory live, the other finds it
	// live and changes nothing.
	require.NoError(t, s.RetireMemory(ctx, old.ID, newer.ID))
	read, err := s.GetMemory(ctx, old.ID)
	require.NoError(t, err)
	errs := make(chan error, 2)
	for range 2 {
		go func() { errs <- s.RestoreMemory(ctx, old.ID, read.RetiredAt, read.SupersededBy) }()
	}
	var won, lost int
	for range 2 {
		switch err := <-errs; {
		case err == nil:
			won++
		case errors.Is(err, store.ErrConflict):
			lost++
		default:
			t.Errorf("a restore that lost the race: %v", err)
		}
	}
	assert.Equal(t, 1, won, "one restore wins")
	assert.Equal(t, 1, lost, "the other is a conflict")
	got, err = s.GetMemory(ctx, old.ID)
	require.NoError(t, err)
	assert.False(t, got.Retired())

	// A restore that read one retirement changes nothing once the memory
	// was restored and retired again since: by another replacement, or by
	// none at another time.
	require.NoError(t, s.RetireMemory(ctx, old.ID, newer.ID))
	read, err = s.GetMemory(ctx, old.ID)
	require.NoError(t, err)
	require.NoError(t, restore(old.ID))
	require.NoError(t, s.RetireMemory(ctx, old.ID, "mem_other"))
	assert.ErrorIs(t, s.RestoreMemory(ctx, old.ID, read.RetiredAt, read.SupersededBy), store.ErrConflict,
		"retired since by another replacement")
	got, err = s.GetMemory(ctx, old.ID)
	require.NoError(t, err)
	assert.True(t, got.Retired(), "a stale restore leaves the newer retirement")
	assert.Equal(t, "mem_other", got.SupersededBy)
	require.NoError(t, restore(old.ID))
	require.NoError(t, s.RetireMemory(ctx, old.ID, ""))
	read, err = s.GetMemory(ctx, old.ID)
	require.NoError(t, err)
	require.NoError(t, restore(old.ID))
	time.Sleep(2 * time.Millisecond) // a retirement at another time
	require.NoError(t, s.RetireMemory(ctx, old.ID, ""))
	assert.ErrorIs(t, s.RestoreMemory(ctx, old.ID, read.RetiredAt, ""), store.ErrConflict, "retired since at another time")
	got, err = s.GetMemory(ctx, old.ID)
	require.NoError(t, err)
	assert.True(t, got.Retired())
	// Without a time, the replacement alone names the retirement: what a
	// caller gives back that it retired itself under a new ID.
	require.NoError(t, restore(old.ID))
	require.NoError(t, s.RetireMemory(ctx, old.ID, "mem_mine"))
	assert.ErrorIs(t, s.RestoreMemory(ctx, old.ID, time.Time{}, "mem_theirs"), store.ErrConflict)
	require.NoError(t, s.RestoreMemory(ctx, old.ID, time.Time{}, "mem_mine"))
	got, err = s.GetMemory(ctx, old.ID)
	require.NoError(t, err)
	assert.False(t, got.Retired())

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
	assert.ErrorIs(t, restore(note.ID), store.ErrConflict, "its scope and server have a live note")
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

// testMemoriesToEmbed: the live memories without an embedding, team and
// personal, newest first, notes on sources left out; one given its
// embedding leaves the list. With the embedder's dimension, the memories
// embedded at another one follow, newest first, within the same limit. A
// store without vector search lists none.
func testMemoriesToEmbed(t *testing.T, s store.Store) {
	ctx := context.Background()
	api := "forgejo/acme/api"
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	stale := &store.Memory{Repo: api, Content: "Embedded by the embedder before.", Embedding: []float32{1, 0}, CreatedAt: at.Add(-2 * time.Minute)}
	staler := &store.Memory{Repo: api, Content: "Embedded before that.", Embedding: []float32{0, 1}, CreatedAt: at.Add(-3 * time.Minute)}
	older := &store.Memory{Repo: api, Kind: store.MemoryFact, Content: "Older.", CreatedAt: at}
	newer := &store.Memory{Repo: api, Kind: store.MemoryFact, Content: "Newer.", CreatedAt: at.Add(time.Minute)}
	mine := &store.Memory{Person: "email:ana@acme.test", Content: "Mine.", CreatedAt: at.Add(2 * time.Minute)}
	embedded := &store.Memory{Repo: api, Content: "Embedded.", Embedding: []float32{1, 0, 0}, CreatedAt: at.Add(3 * time.Minute)}
	note := &store.Memory{Repo: api, Kind: store.MemorySource, Server: "linear", Content: "A note.", CreatedAt: at.Add(4 * time.Minute)}
	staleNote := &store.Memory{Repo: api, Kind: store.MemorySource, Server: "sentry", Content: "An old note.", Embedding: []float32{1, 0}, CreatedAt: at.Add(4 * time.Minute)}
	gone := &store.Memory{Repo: api, Content: "Gone.", CreatedAt: at.Add(5 * time.Minute)}
	staleGone := &store.Memory{Repo: api, Content: "Gone before.", Embedding: []float32{1, 0}, CreatedAt: at.Add(6 * time.Minute)}
	addMemories(t, s, stale, staler, older, newer, mine, embedded, note, staleNote, gone, staleGone)
	require.NoError(t, s.RetireMemory(ctx, gone.ID, ""))
	require.NoError(t, s.RetireMemory(ctx, staleGone.ID, ""))
	toEmbed := func(dims, limit int) []string {
		t.Helper()
		list, err := s.MemoriesToEmbed(ctx, dims, limit)
		require.NoError(t, err)
		for _, m := range list {
			assert.NotEmpty(t, m.Content, "a memory comes with the text to embed")
		}
		return memoryIDs(list)
	}
	if v, ok := s.(interface{ HasVector() bool }); ok && !v.HasVector() {
		assert.Empty(t, toEmbed(0, 10), "no vector search: nothing to embed")
		assert.Empty(t, toEmbed(3, 10), "no vector search: nothing to embed again")
		return
	}
	assert.Equal(t, []string{mine.ID, newer.ID, older.ID}, toEmbed(0, 10), "no dimension known: the memories without an embedding")
	assert.Equal(t, []string{mine.ID, newer.ID}, toEmbed(0, 2))
	assert.Equal(t, []string{mine.ID, newer.ID, older.ID, stale.ID, staler.ID}, toEmbed(3, 10),
		"those without an embedding, then those of another dimension")
	assert.Equal(t, []string{mine.ID, newer.ID, older.ID, stale.ID}, toEmbed(3, 4), "bounded by the limit")
	assert.Equal(t, []string{mine.ID, newer.ID, older.ID, embedded.ID}, toEmbed(2, 10), "another embedder: the 3-dimension one is stale")
	require.NoError(t, s.SetMemoryEmbedding(ctx, newer.ID, []float32{0, 1, 0}))
	require.NoError(t, s.SetMemoryEmbedding(ctx, stale.ID, []float32{0, 0, 1}))
	assert.Equal(t, []string{mine.ID, older.ID}, toEmbed(0, 10))
	assert.Equal(t, []string{mine.ID, older.ID, staler.ID}, toEmbed(3, 10))
}

func flagIDs(list []store.Flag) []string {
	out := make([]string, 0, len(list))
	for _, f := range list {
		out = append(out, f.ID)
	}
	return out
}

func listFlagIDs(t *testing.T, s store.Store, f store.FlagFilter) []string {
	t.Helper()
	list, err := s.ListFlags(context.Background(), f)
	require.NoError(t, err)
	return flagIDs(list)
}

func getFlag(t *testing.T, s store.Store, id string) *store.Flag {
	t.Helper()
	f, err := s.GetFlag(context.Background(), id)
	require.NoError(t, err)
	return f
}

// testFlags: a flag keeps what it was given, is listed newest first and
// narrowed by each filter field alone; deciding changes open flags only,
// once; the first pass that reads a flag stays its reader; open flags older
// than a time expire.
func testFlags(t *testing.T, s store.Store) {
	ctx := context.Background()
	api, web := "forgejo/acme/api", "forgejo/acme/web"
	old := time.Now().UTC().Add(-100 * 24 * time.Hour)

	a := &store.Flag{Repo: api, Skill: "fix-bug", Scope: store.RepoScope(api), SessionID: "ses_a", StepID: "stp_a",
		RequestKind: store.KindMention, Engine: "kojo", Kind: "wrong", About: store.FlagAboutRepository,
		Subject: "Makefile", What: "The memory says make release; the Makefile has no such target.",
		Correction: "Releases are made with make ship.", HowKnown: "Read the Makefile.", CreatedAt: old}
	b := &store.Flag{Repo: api, Skill: "triage", Scope: store.RepoScope(api), SessionID: "ses_b", Kind: "missing",
		About: store.FlagAboutSkill, Subject: "triage", What: "The skill does not say which labels exist.", CreatedAt: old}
	c := &store.Flag{Repo: web, Skill: "fix-bug", Scope: store.ScopeOrg, SessionID: "ses_c", Kind: "outdated",
		About: store.FlagAboutMemory, Subject: "mem_1", What: "The org memory names the old CI."}
	d := &store.Flag{Scope: store.ScopeOrg, SessionID: "ses_d", Kind: "missing", About: store.FlagAboutOther,
		What: "Nothing says who owns the staging cluster."}
	for _, f := range []*store.Flag{a, b, c, d} {
		require.NoError(t, s.AddFlag(ctx, f))
	}
	assert.True(t, strings.HasPrefix(a.ID, "flag_"), a.ID)
	assert.Equal(t, store.FlagOpen, a.Status, "a new flag is open")
	assert.WithinDuration(t, old, a.CreatedAt, time.Millisecond, "a time given is kept")
	assert.False(t, d.CreatedAt.IsZero(), "a flag gets its time")
	assert.ErrorIs(t, s.AddFlag(ctx, &store.Flag{ID: a.ID, Scope: store.ScopeOrg, What: "again"}), store.ErrConflict)

	got := getFlag(t, s, a.ID)
	assert.Equal(t, api, got.Repo)
	assert.Equal(t, "fix-bug", got.Skill)
	assert.Equal(t, store.FlagOpen, got.Status)
	assert.WithinDuration(t, old, got.CreatedAt, time.Millisecond)
	assert.Equal(t, store.RepoScope(api), got.Scope)
	assert.Equal(t, "ses_a", got.SessionID)
	assert.Equal(t, "stp_a", got.StepID)
	assert.Equal(t, store.KindMention, got.RequestKind)
	assert.Equal(t, "kojo", got.Engine)
	assert.Equal(t, "wrong", got.Kind)
	assert.Equal(t, store.FlagAboutRepository, got.About)
	assert.Equal(t, "Makefile", got.Subject)
	assert.Equal(t, a.What, got.What)
	assert.Equal(t, a.Correction, got.Correction)
	assert.Equal(t, a.HowKnown, got.HowKnown)
	assert.Empty(t, got.UsedBy)
	assert.Empty(t, got.ReadBy)
	assert.True(t, got.DecidedAt.IsZero())
	_, err := s.GetFlag(ctx, "flag_missing")
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Each filter field alone.
	assert.Equal(t, []string{d.ID, c.ID, b.ID, a.ID}, listFlagIDs(t, s, store.FlagFilter{}), "newest first")
	assert.Equal(t, []string{d.ID, c.ID}, listFlagIDs(t, s, store.FlagFilter{Scope: store.ScopeOrg}),
		"a flag's scope is whose it is, not where it was raised")
	assert.Equal(t, []string{b.ID, a.ID}, listFlagIDs(t, s, store.FlagFilter{Scope: store.RepoScope(api)}))
	assert.Equal(t, []string{b.ID, a.ID}, listFlagIDs(t, s, store.FlagFilter{Repo: api}))
	assert.Equal(t, []string{c.ID, a.ID}, listFlagIDs(t, s, store.FlagFilter{Skill: "fix-bug"}))
	assert.Equal(t, []string{b.ID}, listFlagIDs(t, s, store.FlagFilter{About: store.FlagAboutSkill}))
	assert.Equal(t, []string{d.ID, c.ID, a.ID}, listFlagIDs(t, s, store.FlagFilter{NotAbout: store.FlagAboutSkill}))
	assert.Equal(t, []string{c.ID}, listFlagIDs(t, s, store.FlagFilter{SessionID: "ses_c"}))
	assert.Equal(t, []string{b.ID, a.ID}, listFlagIDs(t, s, store.FlagFilter{Before: c.ID}))
	assert.Equal(t, []string{d.ID}, listFlagIDs(t, s, store.FlagFilter{Limit: 1}))
	assert.Equal(t, []string{d.ID, c.ID, b.ID, a.ID}, listFlagIDs(t, s, store.FlagFilter{Status: store.FlagOpen}))
	assert.Equal(t, []string{d.ID, c.ID, b.ID, a.ID}, listFlagIDs(t, s, store.FlagFilter{Unread: true}))

	// The first pass that reads a flag stays its reader.
	require.NoError(t, s.MarkFlagsRead(ctx, []string{a.ID, b.ID}, "cur_1"))
	require.NoError(t, s.MarkFlagsRead(ctx, []string{a.ID, c.ID, "flag_missing"}, "cur_2"))
	require.NoError(t, s.MarkFlagsRead(ctx, nil, "cur_3"))
	assert.Equal(t, "cur_1", getFlag(t, s, a.ID).ReadBy)
	assert.Equal(t, "cur_1", getFlag(t, s, b.ID).ReadBy)
	assert.Equal(t, "cur_2", getFlag(t, s, c.ID).ReadBy)
	assert.Equal(t, []string{d.ID}, listFlagIDs(t, s, store.FlagFilter{Unread: true}))

	// Deciding: only open flags change, and each once.
	dismissed, err := s.DecideFlags(ctx, []string{c.ID}, store.FlagDismissed, "bo@acme.test", "", "Already covered by mem_2.")
	require.NoError(t, err)
	require.Len(t, dismissed, 1)
	assert.Equal(t, store.FlagDismissed, dismissed[0].Status)
	assert.Equal(t, "bo@acme.test", dismissed[0].DismissedBy)
	assert.Equal(t, "Already covered by mem_2.", dismissed[0].Reason)
	assert.False(t, dismissed[0].DecidedAt.IsZero())

	used, err := s.DecideFlags(ctx, []string{a.ID, b.ID, c.ID}, store.FlagUsed, "ana@acme.test", "prp_1", "")
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{a.ID, b.ID}, flagIDs(used), "a dismissed flag is not used")
	for _, f := range used {
		assert.Equal(t, store.FlagUsed, f.Status)
		assert.Equal(t, "prp_1", f.UsedBy)
		assert.False(t, f.DecidedAt.IsZero())
		assert.Equal(t, "cur_1", f.ReadBy, "deciding keeps the rest of the flag")
		assert.NotEmpty(t, f.What)
	}
	again, err := s.DecideFlags(ctx, []string{a.ID, b.ID, c.ID}, store.FlagUsed, "ana@acme.test", "prp_2", "")
	require.NoError(t, err)
	assert.Empty(t, again, "a flag is decided once")
	assert.Equal(t, "prp_1", getFlag(t, s, a.ID).UsedBy)
	stillDismissed := getFlag(t, s, c.ID)
	assert.Equal(t, store.FlagDismissed, stillDismissed.Status)
	assert.Empty(t, stillDismissed.UsedBy)
	none, err := s.DecideFlags(ctx, nil, store.FlagUsed, "", "prp_1", "")
	require.NoError(t, err)
	assert.Empty(t, none)

	assert.Equal(t, []string{b.ID, a.ID}, listFlagIDs(t, s, store.FlagFilter{Status: store.FlagUsed}))
	assert.Equal(t, []string{c.ID}, listFlagIDs(t, s, store.FlagFilter{Status: store.FlagDismissed}))
	assert.Equal(t, []string{d.ID}, listFlagIDs(t, s, store.FlagFilter{Status: store.FlagOpen}))

	// Open flags created before a time expire; decided ones stay.
	e := &store.Flag{Repo: api, Scope: store.RepoScope(api), Kind: "wrong", About: store.FlagAboutOther,
		What: "old and still open", CreatedAt: old}
	f := &store.Flag{Repo: api, Scope: store.RepoScope(api), Kind: "missing", About: store.FlagAboutOther,
		What: "new and open"}
	require.NoError(t, s.AddFlag(ctx, e))
	require.NoError(t, s.AddFlag(ctx, f))
	t0 := time.Now().UTC().Add(-90 * 24 * time.Hour)
	n, err := s.ExpireFlags(ctx, t0)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "only open flags created before the time expire")
	expired := getFlag(t, s, e.ID)
	assert.Equal(t, store.FlagExpired, expired.Status)
	assert.False(t, expired.DecidedAt.IsZero())
	assert.Equal(t, "old and still open", expired.What)
	assert.Equal(t, store.FlagUsed, getFlag(t, s, a.ID).Status, "a used flag does not expire")
	assert.Equal(t, store.FlagOpen, getFlag(t, s, f.ID).Status)
	assert.Equal(t, store.FlagOpen, getFlag(t, s, d.ID).Status)
	n, err = s.ExpireFlags(ctx, t0)
	require.NoError(t, err)
	assert.Zero(t, n)
}

func curationIDs(list []store.Curation) []string {
	out := make([]string, 0, len(list))
	for _, c := range list {
		out = append(out, c.ID)
	}
	return out
}

func listCurationIDs(t *testing.T, s store.Store, f store.CurationFilter) []string {
	t.Helper()
	list, err := s.ListCurations(context.Background(), f)
	require.NoError(t, err)
	return curationIDs(list)
}

// testCurations: one open curator proposal per scope (proposing, ready or
// approved); an update names the version it read; listings are newest first.
func testCurations(t *testing.T, s store.Store) {
	ctx := context.Background()
	api := store.RepoScope("forgejo/acme/api")

	c := &store.Curation{Scope: api, Status: store.CurationProposing, Trigger: "schedule", Why: "flag"}
	require.NoError(t, s.PutCuration(ctx, c))
	assert.True(t, strings.HasPrefix(c.ID, "cur_"), c.ID)
	assert.Equal(t, 1, c.Version)
	assert.False(t, c.CreatedAt.IsZero())
	assert.False(t, c.UpdatedAt.IsZero())

	second := &store.Curation{Scope: api, Status: store.CurationProposing, Why: "manual"}
	assert.ErrorIs(t, s.PutCuration(ctx, second), store.ErrConflict, "one open proposal per scope")
	assert.Empty(t, second.ID, "a refused proposal gets no ID")
	org := &store.Curation{Scope: store.ScopeOrg, Status: store.CurationProposing, Trigger: "manual", Why: "manual",
		RequestedBy: "ana@acme.test"}
	require.NoError(t, s.PutCuration(ctx, org), "another scope is its own matter")

	// The pass writes the proposal.
	at := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	ops := []store.CurationOp{
		{ID: "op1", Op: store.OpMerge, IDs: []string{"mem_1", "mem_2"}, Content: "Deploys go out with make ship.",
			Topic: "deploys", Kind: store.MemoryFact,
			Origins:  []store.MemoryOrigin{{Source: "session:ses_1", URL: "https://forge.example/acme/api/pulls/3", At: at}},
			Evidence: []string{"F1", "M1"}},
		{ID: "op2", Op: store.OpNote, Server: "linear", Content: "Team KND; labels bug and chore.", Evidence: []string{"S1"}},
		{ID: "op3", Op: store.OpDismiss, Flag: "flag_1", Reason: "Covered by mem_3."},
		{ID: "op4", Op: store.OpForPeople, Flag: "flag_2", Content: "Ask the platform team who owns staging."},
	}
	stale := *c
	c.Status, c.SessionID, c.Summary = store.CurationReady, "ses_9", "Merge two deploy notes; note Linear."
	c.WorkingSet, c.Flags = []string{"mem_1", "mem_2", "mem_3"}, []string{"flag_1", "flag_2"}
	c.Evidence = []store.Evidence{
		{Ref: "F1", Kind: store.EvidenceFlag, FlagID: "flag_1"},
		{Ref: "S1", Kind: store.EvidenceSource, Server: "linear"},
	}
	c.Operations, c.ReadyAt = ops, at
	require.NoError(t, s.PutCuration(ctx, c))
	assert.Equal(t, 2, c.Version)
	stale.Status = store.CurationFailed
	assert.ErrorIs(t, s.PutCuration(ctx, &stale), store.ErrConflict, "a write from a stale copy is refused")

	got, err := s.GetCuration(ctx, c.ID)
	require.NoError(t, err)
	assert.Equal(t, store.CurationReady, got.Status)
	assert.Equal(t, 2, got.Version)
	assert.Equal(t, api, got.Scope)
	assert.Equal(t, "schedule", got.Trigger)
	assert.Equal(t, "flag", got.Why)
	assert.Equal(t, "ses_9", got.SessionID)
	assert.Equal(t, c.Summary, got.Summary)
	assert.Equal(t, c.WorkingSet, got.WorkingSet)
	assert.Equal(t, c.Flags, got.Flags)
	assert.Equal(t, c.Evidence, got.Evidence)
	assert.True(t, at.Equal(got.ReadyAt))
	require.Len(t, got.Operations, 4)
	assert.Equal(t, ops[1:], got.Operations[1:])
	assert.Equal(t, ops[0].IDs, got.Operations[0].IDs)
	assert.Equal(t, ops[0].Evidence, got.Operations[0].Evidence)
	require.Len(t, got.Operations[0].Origins, 1)
	assert.True(t, at.Equal(got.Operations[0].Origins[0].At))
	assert.Equal(t, ops[0].Origins[0].URL, got.Operations[0].Origins[0].URL)
	_, err = s.GetCuration(ctx, "cur_missing")
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Approved (git mode: its pull request is open) still blocks a new one.
	got.Status, got.Git, got.BaseSHA = store.CurationApproved, true, "abc123"
	got.BaseFiles = map[string]string{".factory/memory/deploys.md": "Deploys use make release.\n"}
	got.PullRequest = &store.CurationPR{Number: 12, URL: "https://forge.example/acme/api/pulls/12",
		Branch: "kojo/knowledge-x", HeadSHA: "def456"}
	require.NoError(t, s.PutCuration(ctx, got))
	assert.Equal(t, 3, got.Version)
	assert.ErrorIs(t, s.PutCuration(ctx, &store.Curation{Scope: api, Status: store.CurationProposing}), store.ErrConflict,
		"an approved proposal is still open")
	approved, err := s.GetCuration(ctx, c.ID)
	require.NoError(t, err)
	assert.True(t, approved.Git)
	assert.Equal(t, "abc123", approved.BaseSHA)
	assert.Equal(t, got.BaseFiles, approved.BaseFiles)
	assert.Equal(t, got.PullRequest, approved.PullRequest)

	// Applied does not.
	approved.Status, approved.DecidedBy, approved.ClosedAt = store.CurationApplied, "ana@acme.test", time.Now().UTC()
	require.NoError(t, s.PutCuration(ctx, approved))
	next := &store.Curation{Scope: api, Status: store.CurationProposing, Why: "time"}
	require.NoError(t, s.PutCuration(ctx, next))
	reopened := *approved
	reopened.Status = store.CurationReady
	assert.ErrorIs(t, s.PutCuration(ctx, &reopened), store.ErrConflict,
		"a closed proposal cannot open again while another is open")

	// Listings: newest first, narrowed by scope, status and openness.
	assert.Equal(t, []string{next.ID, org.ID, c.ID}, listCurationIDs(t, s, store.CurationFilter{}))
	assert.Equal(t, []string{next.ID, c.ID}, listCurationIDs(t, s, store.CurationFilter{Scope: api}))
	assert.Equal(t, []string{c.ID}, listCurationIDs(t, s, store.CurationFilter{Status: store.CurationApplied}))
	assert.Equal(t, []string{next.ID, org.ID}, listCurationIDs(t, s, store.CurationFilter{Open: true}))
	assert.Equal(t, []string{org.ID}, listCurationIDs(t, s, store.CurationFilter{Scope: store.ScopeOrg, Open: true}))
	assert.Equal(t, []string{next.ID}, listCurationIDs(t, s, store.CurationFilter{Limit: 1}))

	for status, open := range map[string]bool{
		store.CurationProposing: true, store.CurationReady: true, store.CurationApproved: true,
		store.CurationApplied: false, store.CurationPartlyApplied: false, store.CurationRejected: false,
		store.CurationNothing: false, store.CurationFailed: false, store.CurationExpired: false,
	} {
		assert.Equal(t, open, store.CurationOpen(status), status)
	}
}

// testApplyCuration: applying a proposal is one transaction. Either every
// row is added, retired and marked, every flag decided and the proposal
// written, or, on a conflict, nothing changes.
func testApplyCuration(t *testing.T, s store.Store) {
	ctx := context.Background()
	api := "forgejo/acme/api"
	scope := store.RepoScope(api)
	old := &store.Memory{Repo: api, Kind: store.MemoryFact, Topic: "deploys", Content: "Deploys go out with make release."}
	seen := &store.Memory{Repo: api, Kind: store.MemoryFact, Topic: "ci", Content: "CI runs on Forgejo Actions."}
	gone := &store.Memory{Repo: api, Kind: store.MemoryFact, Content: "The staging cluster is k3s."}
	note := &store.Memory{Repo: api, Kind: store.MemorySource, Server: "linear", Content: "Linear: the API team."}
	addMemories(t, s, old, seen, gone, note)
	require.NoError(t, s.RetireMemory(ctx, gone.ID, ""))
	flag := func(what string) *store.Flag {
		f := &store.Flag{Repo: api, Scope: scope, Kind: "wrong", About: store.FlagAboutMemory, What: what}
		require.NoError(t, s.AddFlag(ctx, f))
		return f
	}
	ready := func() *store.Curation {
		c := &store.Curation{Scope: scope, Status: store.CurationProposing, Why: "flag"}
		require.NoError(t, s.PutCuration(ctx, c))
		c.Status = store.CurationReady
		require.NoError(t, s.PutCuration(ctx, c))
		return c
	}
	_, err := s.ApplyCuration(ctx, store.CurationApply{ID: "cur_missing", Version: 1, Status: store.CurationApplied})
	assert.ErrorIs(t, err, store.ErrNotFound)

	// The happy case.
	used, dismissed := flag("make release is gone"), flag("CI is GitHub Actions")
	c := ready()
	at := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
	ship := store.Memory{ID: store.NewID("mem"), Repo: api, Kind: store.MemoryFact, Topic: "deploys",
		Source: store.CuratorSource(c.ID), Content: "Deploys go out with make ship.",
		Origins: []store.MemoryOrigin{{Source: "session:ses_1", At: at}}}
	ops := []store.CurationOp{
		{ID: "op1", Op: store.OpRewrite, IDs: []string{old.ID}, Content: ship.Content, Topic: ship.Topic, Evidence: []string{"F1"},
			Decision: store.OpApplied, New: []string{ship.ID},
			// A person's edit: kept with what the curator wrote.
			EditedBy: "ana@acme.test", Original: "Deploys go out with make deploy.", OriginalTopic: "deploy"},
		{ID: "op2", Op: store.OpDismiss, Flag: dismissed.ID, Reason: "CI moved to Forgejo Actions in 2025.",
			Decision: store.OpApplied},
	}
	applied, err := s.ApplyCuration(ctx, store.CurationApply{ID: c.ID, Version: c.Version, Status: store.CurationApplied,
		DecidedBy: "ana@acme.test", Operations: ops, Add: []store.Memory{ship},
		Retire:   []store.MemoryRetire{{ID: old.ID, SupersededBy: ship.ID}},
		Reviewed: []string{seen.ID}, FlagsUsed: []string{used.ID}, FlagsDismissed: []string{dismissed.ID}, At: at})
	require.NoError(t, err)
	assert.Equal(t, store.CurationApplied, applied.Status)
	assert.Equal(t, c.Version+1, applied.Version)
	assert.Equal(t, "ana@acme.test", applied.DecidedBy)
	assert.WithinDuration(t, at, applied.ClosedAt, time.Millisecond)
	stored, err := s.GetCuration(ctx, c.ID)
	require.NoError(t, err)
	assert.Equal(t, store.CurationApplied, stored.Status)
	assert.Equal(t, c.Version+1, stored.Version)
	assert.Equal(t, "ana@acme.test", stored.DecidedBy)
	assert.WithinDuration(t, at, stored.ClosedAt, time.Millisecond)
	assert.Equal(t, ops, stored.Operations)

	added, err := s.GetMemory(ctx, ship.ID)
	require.NoError(t, err)
	assert.False(t, added.Retired())
	assert.Equal(t, store.CuratorSource(c.ID), added.Source)
	assert.Equal(t, ship.Content, added.Content)
	assert.Equal(t, store.MemoryFact, added.Kind)
	assert.WithinDuration(t, at, added.ReviewedAt, time.Millisecond, "what the curator wrote counts as reviewed")
	require.Len(t, added.Origins, 1)
	assert.Equal(t, "session:ses_1", added.Origins[0].Source)
	retired, err := s.GetMemory(ctx, old.ID)
	require.NoError(t, err)
	assert.True(t, retired.Retired())
	assert.Equal(t, ship.ID, retired.SupersededBy)
	assert.WithinDuration(t, at, retired.RetiredAt, time.Millisecond)
	reviewed, err := s.GetMemory(ctx, seen.ID)
	require.NoError(t, err)
	assert.WithinDuration(t, at, reviewed.ReviewedAt, time.Millisecond)
	assert.False(t, reviewed.Retired())
	live := listIDs(t, s, store.MemoryFilter{Repo: api, Exact: true})
	assert.Contains(t, live, ship.ID)
	assert.NotContains(t, live, old.ID)
	u := getFlag(t, s, used.ID)
	assert.Equal(t, store.FlagUsed, u.Status)
	assert.Equal(t, c.ID, u.UsedBy)
	assert.WithinDuration(t, at, u.DecidedAt, time.Millisecond)
	dm := getFlag(t, s, dismissed.ID)
	assert.Equal(t, store.FlagDismissed, dm.Status)
	assert.Equal(t, "ana@acme.test", dm.DismissedBy)
	assert.Equal(t, ops[1].Reason, dm.Reason, "the dismiss operation's reason goes to its flag")
	assert.Empty(t, dm.UsedBy)

	// A conflict changes nothing.
	c2 := ready()
	f3, f4 := flag("three"), flag("four")
	fresh := store.Memory{ID: store.NewID("mem"), Repo: api, Kind: store.MemoryFact, Content: "Staging runs k3s 1.33."}
	base := func() store.CurationApply {
		return store.CurationApply{ID: c2.ID, Version: c2.Version, Status: store.CurationApplied, DecidedBy: "ana@acme.test",
			Add: []store.Memory{fresh}, Retire: []store.MemoryRetire{{ID: seen.ID, SupersededBy: fresh.ID}},
			Reviewed: []string{ship.ID}, FlagsUsed: []string{f3.ID}, FlagsDismissed: []string{f4.ID}, At: time.Now().UTC(),
			Operations: []store.CurationOp{{ID: "O1", Op: store.OpDismiss, Flag: f4.ID, Reason: "Four is covered."}}}
	}
	refused := func(name string, a store.CurationApply) {
		t.Helper()
		_, err := s.ApplyCuration(ctx, a)
		require.ErrorIs(t, err, store.ErrConflict, name)
		_, err = s.GetMemory(ctx, fresh.ID)
		assert.ErrorIs(t, err, store.ErrNotFound, "%s: nothing is added", name)
		m, err := s.GetMemory(ctx, seen.ID)
		require.NoError(t, err)
		assert.False(t, m.Retired(), "%s: nothing is retired", name)
		m, err = s.GetMemory(ctx, ship.ID)
		require.NoError(t, err)
		assert.WithinDuration(t, at, m.ReviewedAt, time.Millisecond, "%s: nothing is marked reviewed", name)
		for _, f := range []*store.Flag{f3, f4} {
			assert.Equal(t, store.FlagOpen, getFlag(t, s, f.ID).Status, "%s: the flags stay open", name)
		}
		cur, err := s.GetCuration(ctx, c2.ID)
		require.NoError(t, err)
		assert.Equal(t, store.CurationReady, cur.Status, name)
		assert.Equal(t, c2.Version, cur.Version, name)
		assert.True(t, cur.ClosedAt.IsZero(), name)
	}
	a := base()
	a.Retire = append(a.Retire, store.MemoryRetire{ID: gone.ID, SupersededBy: fresh.ID})
	refused("a row already retired", a)
	a = base()
	a.Retire = append(a.Retire, store.MemoryRetire{ID: "mem_missing"})
	refused("a row that is missing", a)
	a = base()
	a.Retire = append(a.Retire, store.MemoryRetire{ID: seen.ID})
	refused("a row retired twice", a)
	a = base()
	a.Version = c2.Version - 1
	refused("a stale version", a)
	a = base()
	a.Add = append(a.Add, fresh)
	refused("an added ID twice", a)
	a = base()
	a.Add = append(a.Add, store.Memory{ID: store.NewID("mem"), Repo: api, Kind: store.MemorySource, Server: "linear",
		Content: "Linear: another note."})
	refused("an added note beside a live one", a)

	// A note replaced in one apply: the old one is retired before the new one
	// is added.
	newNote := store.Memory{ID: store.NewID("mem"), Repo: api, Kind: store.MemorySource, Server: "linear",
		Content: "Linear: team KND."}
	done, err := s.ApplyCuration(ctx, store.CurationApply{ID: c2.ID, Version: c2.Version, Status: store.CurationPartlyApplied,
		DecidedBy: "bo@acme.test", Add: []store.Memory{newNote},
		Retire: []store.MemoryRetire{{ID: note.ID, SupersededBy: newNote.ID}}, FlagsUsed: []string{f3.ID}})
	require.NoError(t, err)
	assert.Equal(t, store.CurationPartlyApplied, done.Status)
	assert.False(t, done.ClosedAt.IsZero(), "a closed proposal gets its time")
	assert.Equal(t, []string{newNote.ID}, listIDs(t, s, store.SourceNotes(api)))
	assert.Equal(t, c2.ID, getFlag(t, s, f3.ID).UsedBy)
	assert.Equal(t, store.FlagOpen, getFlag(t, s, f4.ID).Status, "a flag the apply does not name stays open")

	// An open status (approved, its pull request open) has no closing time,
	// and the decision ends the claim of the approval that made it.
	c3 := ready()
	c3.Approving = &store.CurationClaim{By: "ana@acme.test", Token: "apv_1", At: time.Now().UTC().Truncate(time.Second), BaseSHA: "abc"}
	require.NoError(t, s.PutCuration(ctx, c3))
	claimed, err := s.GetCuration(ctx, c3.ID)
	require.NoError(t, err)
	require.NotNil(t, claimed.Approving)
	assert.Equal(t, c3.Approving.At, claimed.Approving.At.UTC())
	pr := &store.CurationPR{Number: 7, URL: "https://forge.example/acme/api/pulls/7", Branch: "kojo/knowledge-c3", HeadSHA: "abc"}
	open, err := s.ApplyCuration(ctx, store.CurationApply{ID: c3.ID, Version: c3.Version, Status: store.CurationApproved,
		DecidedBy: "ana@acme.test", PullRequest: pr, FlagsDismissed: []string{f4.ID},
		Operations: []store.CurationOp{{ID: "O1", Op: store.OpDismiss, Flag: f4.ID, Reason: "Four is covered.", Decision: store.OpApproved}}})
	require.NoError(t, err)
	assert.Equal(t, store.CurationApproved, open.Status)
	assert.True(t, open.ClosedAt.IsZero())
	reread, err := s.GetCuration(ctx, c3.ID)
	require.NoError(t, err)
	assert.Equal(t, pr, reread.PullRequest)
	assert.Nil(t, reread.Approving, "a decision ends the claim")
	assert.Nil(t, open.Approving)
	assert.True(t, reread.ClosedAt.IsZero())
	assert.Equal(t, []string{c3.ID}, listCurationIDs(t, s, store.CurationFilter{Scope: scope, Open: true}))
	assert.Equal(t, "ana@acme.test", getFlag(t, s, f4.ID).DismissedBy)
	assert.Equal(t, "Four is covered.", getFlag(t, s, f4.ID).Reason)
}

// testApplyCurationDismissals: a flag a decision dismisses records who
// dismissed it and why as the proposal holds them once the decision is
// written: the decision's decider and the dismiss operation of its
// operations, or the proposal's own where the decision leaves them out (the
// merge of a git-mode proposal applies without repeating its approval). A
// dismissal with nobody to name or no dismiss operation that gives a reason
// is refused, and changes nothing.
func testApplyCurationDismissals(t *testing.T, s store.Store) {
	ctx := context.Background()
	api := "forgejo/acme/api"
	scope := store.RepoScope(api)
	flag := func() *store.Flag {
		t.Helper()
		f := &store.Flag{Repo: api, Scope: scope, Kind: "missing", About: store.FlagAboutRepository, What: "no word on releases"}
		require.NoError(t, s.AddFlag(ctx, f))
		return f
	}
	proposal := func(status, decidedBy string, ops []store.CurationOp) *store.Curation {
		t.Helper()
		c := &store.Curation{Scope: scope, Status: status, Why: "manual", DecidedBy: decidedBy, Operations: ops}
		require.NoError(t, s.PutCuration(ctx, c))
		return c
	}
	dismiss := func(f *store.Flag, reason string) store.CurationOp {
		return store.CurationOp{ID: "O1", Op: store.OpDismiss, Flag: f.ID, Reason: reason, Evidence: []string{"F1"}}
	}

	// As the decision gives them.
	given := flag()
	c := proposal(store.CurationReady, "", []store.CurationOp{dismiss(given, "What the curator wrote.")})
	_, err := s.ApplyCuration(ctx, store.CurationApply{ID: c.ID, Version: c.Version, Status: store.CurationApplied,
		DecidedBy: "ana@acme.test", Operations: []store.CurationOp{dismiss(given, "The README covers it.")},
		FlagsDismissed: []string{given.ID}})
	require.NoError(t, err)
	got := getFlag(t, s, given.ID)
	assert.Equal(t, store.FlagDismissed, got.Status)
	assert.Equal(t, "ana@acme.test", got.DismissedBy)
	assert.Equal(t, "The README covers it.", got.Reason, "the decision's operations, as the proposal now holds them")

	// Left out of the decision: the proposal's own decider and operations.
	kept := flag()
	c = proposal(store.CurationApproved, "bo@acme.test", []store.CurationOp{dismiss(kept, "Covered by the runbook.")})
	_, err = s.ApplyCuration(ctx, store.CurationApply{ID: c.ID, Version: c.Version, Status: store.CurationApplied,
		FlagsDismissed: []string{kept.ID}})
	require.NoError(t, err)
	got = getFlag(t, s, kept.ID)
	assert.Equal(t, store.FlagDismissed, got.Status)
	assert.Equal(t, "bo@acme.test", got.DismissedBy, "the proposal's decider, not nobody")
	assert.Equal(t, "Covered by the runbook.", got.Reason, "the proposal's dismiss operation, not no reason")

	// Nobody, or no reason: refused.
	open := flag()
	other := flag()
	c = proposal(store.CurationReady, "", []store.CurationOp{dismiss(open, "Covered.")})
	for _, tc := range []struct {
		name string
		a    store.CurationApply
	}{
		{"nobody decides", store.CurationApply{FlagsDismissed: []string{open.ID}}},
		{"no dismiss operation names the flag", store.CurationApply{DecidedBy: "ana@acme.test",
			Operations: []store.CurationOp{dismiss(other, "Another flag.")}, FlagsDismissed: []string{open.ID}}},
		{"operations given as none", store.CurationApply{DecidedBy: "ana@acme.test", Operations: []store.CurationOp{},
			FlagsDismissed: []string{open.ID}}},
		{"a dismiss operation without a reason", store.CurationApply{DecidedBy: "ana@acme.test",
			Operations: []store.CurationOp{dismiss(open, "")}, FlagsDismissed: []string{open.ID}}},
	} {
		tc.a.ID, tc.a.Version, tc.a.Status = c.ID, c.Version, store.CurationApplied
		tc.a.Add = []store.Memory{{ID: store.NewID("mem"), Repo: api, Kind: store.MemoryFact, Content: "Releases are tagged."}}
		_, err := s.ApplyCuration(ctx, tc.a)
		require.Error(t, err, tc.name)
		assert.NotErrorIs(t, err, store.ErrConflict, "%s: a refusal, not a race to retry", tc.name)
		f := getFlag(t, s, open.ID)
		assert.Equal(t, store.FlagOpen, f.Status, tc.name)
		assert.Empty(t, f.DismissedBy, tc.name)
		_, err = s.GetMemory(ctx, tc.a.Add[0].ID)
		assert.ErrorIs(t, err, store.ErrNotFound, "%s: nothing is added", tc.name)
		cur, err := s.GetCuration(ctx, c.ID)
		require.NoError(t, err)
		assert.Equal(t, store.CurationReady, cur.Status, tc.name)
		assert.Equal(t, c.Version, cur.Version, tc.name)
	}
}

// testApplyCurationRace: decisions made at once on one version of a
// proposal: one is written, the others find the version moved and change
// nothing.
func testApplyCurationRace(t *testing.T, s store.Store) {
	ctx := context.Background()
	api := "forgejo/acme/api"
	const deciders = 6
	for round := range 5 {
		c := &store.Curation{Scope: store.RepoScope(api), Status: store.CurationReady, Why: "manual"}
		require.NoError(t, s.PutCuration(ctx, c), "round %d", round)
		var (
			wg    sync.WaitGroup
			start = make(chan struct{})
			won   = make([]bool, deciders)
			added = make([]string, deciders)
		)
		for i := range deciders {
			added[i] = store.NewID("mem")
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				_, err := s.ApplyCuration(ctx, store.CurationApply{ID: c.ID, Version: c.Version, Status: store.CurationApplied,
					Add: []store.Memory{{ID: added[i], Repo: api, Kind: store.MemoryFact, Content: "decision " + strconv.Itoa(i)}}})
				if err == nil {
					won[i] = true
					return
				}
				assert.ErrorIs(t, err, store.ErrConflict)
			}(i)
		}
		close(start)
		wg.Wait()
		winners := 0
		for i := range deciders {
			_, err := s.GetMemory(ctx, added[i])
			if won[i] {
				winners++
				assert.NoError(t, err)
			} else {
				assert.ErrorIs(t, err, store.ErrNotFound, "a decision that lost adds nothing")
			}
		}
		assert.Equal(t, 1, winners, "round %d: one decision wins", round)
		got, err := s.GetCuration(ctx, c.ID)
		require.NoError(t, err)
		assert.Equal(t, c.Version+1, got.Version)
	}
}

// testEvidenceReads: the reads self-improvement and the curator gather
// evidence with: messages of many sessions at once, the sessions that are
// follow-ups, and audit entries by target.
func testEvidenceReads(t *testing.T, s store.Store) {
	ctx := context.Background()
	one, err := s.Enqueue(ctx, req("one"))
	require.NoError(t, err)
	two, err := s.Enqueue(ctx, req("two"))
	require.NoError(t, err)
	_, err = s.Enqueue(ctx, req("three, no messages"))
	require.NoError(t, err)
	say := func(sessionID, text string) {
		t.Helper()
		require.NoError(t, s.AddSessionMessage(ctx, &store.SessionMessage{SessionID: sessionID, Surface: "dashboard",
			Author: store.Actor{ID: "ana", Trusted: true}, Text: text}, 10))
	}
	say(two.ID, "b1")
	say(one.ID, "a1")
	say(two.ID, "b2")
	say(one.ID, "a2")

	msgs, err := s.ListSessionMessagesOf(ctx, []string{two.ID, "ses_unknown", one.ID})
	require.NoError(t, err)
	var texts []string
	for _, m := range msgs {
		texts = append(texts, m.Text)
	}
	assert.Equal(t, []string{"a1", "a2", "b1", "b2"}, texts, "by session, then in order")
	require.Len(t, msgs, 4)
	assert.Equal(t, one.ID, msgs[0].SessionID)
	assert.Equal(t, 2, msgs[1].Seq)
	assert.Equal(t, store.MessagePending, msgs[2].Status)
	none, err := s.ListSessionMessagesOf(ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, none)
	many := make([]string, 501)
	for i := range many {
		many[i] = store.NewID("ses")
	}
	_, err = s.ListSessionMessagesOf(ctx, many)
	assert.ErrorIs(t, err, store.ErrTooManySessions, "at most 500 sessions at once")
	_, err = s.ListSessionMessagesOf(ctx, many[:500])
	assert.NoError(t, err)

	// Follow-ups.
	r := req("also handle the empty case")
	r.Number, r.IsPR = 7, true
	r.FollowUp = &store.FollowUp{Session: one.ID, Branch: "kojo/fix-7", Trigger: "mention"}
	follow, err := s.Enqueue(ctx, r)
	require.NoError(t, err)
	list, err := s.ListSessions(ctx, store.SessionFilter{FollowUps: true})
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, follow.ID, list[0].ID)
	require.NotNil(t, list[0].Request.FollowUp)
	assert.Equal(t, "mention", list[0].Request.FollowUp.Trigger)
	all, err := s.ListSessions(ctx, store.SessionFilter{})
	require.NoError(t, err)
	assert.Len(t, all, 4)

	// Audit entries by target.
	for _, e := range []store.AuditEntry{
		{Actor: "kojo", SessionID: one.ID, Action: "skill.run", Target: "fix-bug"},
		{Actor: "kojo", SessionID: two.ID, Action: "skill.run", Target: "triage"},
		{Actor: "kojo", SessionID: two.ID, Action: "skill.stop", Target: "fix-bug"},
	} {
		require.NoError(t, s.AppendAudit(ctx, e))
	}
	runs, err := s.ListAudit(ctx, store.AuditFilter{Action: "skill.run", Target: "fix-bug"})
	require.NoError(t, err)
	require.Len(t, runs, 1)
	assert.Equal(t, one.ID, runs[0].SessionID)
	byTarget, err := s.ListAudit(ctx, store.AuditFilter{Target: "fix-bug"})
	require.NoError(t, err)
	assert.Len(t, byTarget, 2)
	prefix, err := s.ListAudit(ctx, store.AuditFilter{Action: "skill.", Target: "fix"})
	require.NoError(t, err)
	assert.Empty(t, prefix, "a target matches exactly")
}
