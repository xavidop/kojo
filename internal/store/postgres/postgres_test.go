//go:build integration

package postgres_test

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/postgres"
	"github.com/xavidop/kojo/internal/store/storetest"
)

// testPool is the pool size the suite opens its stores with. pgx's default is
// the larger of 4 and the number of CPUs, so a 4-CPU runner gets 4: kōjō then
// lets one login update run at a time (max(1, (4-2)/2) places), and the
// shared suite's "another login is not held" case, which needs a second
// login's update to go through while the first is inside its function,
// cannot pass. A fixed size keeps the suite from depending on the host.
const testPool = 8

// TestPostgresStore runs the shared suite against the database named by
// KOJO_TEST_DATABASE_URL (scripts/integration.sh starts one). Every case gets
// a schema of its own, dropped afterwards.
func TestPostgresStore(t *testing.T) {
	url := os.Getenv("KOJO_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("KOJO_TEST_DATABASE_URL is not set: the Postgres store suite did not run")
	}
	n := 0
	storetest.Run(t, func(t *testing.T) store.Store {
		ctx := context.Background()
		n++
		schema := "kojo_test_" + store.NewID("s")[2:]
		admin, err := pgx.Connect(ctx, url)
		require.NoError(t, err)
		_, err = admin.Exec(ctx, "CREATE SCHEMA "+schema)
		require.NoError(t, err)
		cfg, err := pgx.ParseConfig(url)
		require.NoError(t, err)
		sep := "?"
		if len(cfg.RuntimeParams) > 0 || containsQuery(url) {
			sep = "&"
		}
		s, err := postgres.Open(ctx, postgres.Options{URL: url + sep + "search_path=" + schema + ",public", MaxConns: testPool})
		require.NoError(t, err)
		applied, err := s.Migrate(ctx)
		require.NoError(t, err)
		require.Positive(t, applied)
		again, err := s.Migrate(ctx)
		require.NoError(t, err)
		require.Zero(t, again, "migrating twice applies nothing")
		t.Cleanup(func() {
			s.Close()
			_, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
			_ = admin.Close(ctx)
		})
		return s
	})
}

func containsQuery(url string) bool {
	for i := 0; i < len(url); i++ {
		if url[i] == '?' {
			return true
		}
	}
	return false
}

func openTest(t *testing.T) (*postgres.Store, *pgx.Conn, string) {
	t.Helper()
	url := os.Getenv("KOJO_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("KOJO_TEST_DATABASE_URL is not set: the Postgres store suite did not run")
	}
	ctx := context.Background()
	schema := "kojo_test_" + store.NewID("s")[2:]
	admin, err := pgx.Connect(ctx, url)
	require.NoError(t, err)
	_, err = admin.Exec(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	sep := "?"
	if containsQuery(url) {
		sep = "&"
	}
	s, err := postgres.Open(ctx, postgres.Options{URL: url + sep + "search_path=" + schema + ",public", MaxConns: testPool})
	require.NoError(t, err)
	_, err = s.Migrate(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		s.Close()
		_, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		_ = admin.Close(ctx)
	})
	return s, admin, schema
}

// openTwo opens two Stores on one schema, as two kōjō processes would: two
// pools, and no lock of one process known to the other.
func openTwo(t *testing.T, maxConns int) (*postgres.Store, *postgres.Store) {
	t.Helper()
	url := os.Getenv("KOJO_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("KOJO_TEST_DATABASE_URL is not set: the Postgres store suite did not run")
	}
	ctx := context.Background()
	schema := "kojo_test_" + store.NewID("s")[2:]
	admin, err := pgx.Connect(ctx, url)
	require.NoError(t, err)
	_, err = admin.Exec(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	sep := "?"
	if containsQuery(url) {
		sep = "&"
	}
	open := func() *postgres.Store {
		s, err := postgres.Open(ctx, postgres.Options{URL: url + sep + "search_path=" + schema + ",public", MaxConns: maxConns})
		require.NoError(t, err)
		return s
	}
	a := open()
	_, err = a.Migrate(ctx)
	require.NoError(t, err)
	b := open()
	t.Cleanup(func() {
		a.Close()
		b.Close()
		_, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		_ = admin.Close(ctx)
	})
	return a, b
}

// TestCampaignUpdatesAcrossProcesses checks what the shared suite cannot,
// since its updates run in one process: that the row lock alone keeps two
// processes from losing each other's updates. Small pools and a store call
// inside fn also check that waiting updates do not take every connection.
func TestCampaignUpdatesAcrossProcesses(t *testing.T) {
	a, b := openTwo(t, 3)
	ctx := context.Background()
	c := &store.Campaign{Title: "two writers", Status: store.CampaignRunning}
	require.NoError(t, a.CreateCampaign(ctx, c))
	const n = 40
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		s := a
		if i%2 == 1 {
			s = b
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			_, err := s.UpdateCampaign(cctx, c.ID, func(c *store.Campaign) error {
				if _, err := s.ListSessions(cctx, store.SessionFilter{Limit: 1}); err != nil {
					return err
				}
				time.Sleep(2 * time.Millisecond)
				c.Items = append(c.Items, store.CampaignItem{Repo: fmt.Sprintf("forgejo/acme/r%d", i), State: store.ItemPending})
				return nil
			})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	got, err := a.GetCampaign(ctx, c.ID)
	require.NoError(t, err)
	require.Len(t, got.Items, n, "every update of either process is kept")
}

// TestCampaignTryUpdateAcrossProcesses: while one process holds a
// campaign's row, the other's TryUpdateCampaign skips it (SKIP LOCKED)
// instead of waiting.
func TestCampaignTryUpdateAcrossProcesses(t *testing.T) {
	a, b := openTwo(t, testPool)
	ctx := context.Background()
	c := &store.Campaign{Title: "held", Status: store.CampaignRunning}
	require.NoError(t, a.CreateCampaign(ctx, c))

	inside, gate := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	// A failed assertion must not leave the holder parked on a connection:
	// the store's close, which runs after this cleanup, would wait for it.
	t.Cleanup(release)
	held := make(chan error, 1)
	go func() {
		_, err := a.UpdateCampaign(ctx, c.ID, func(c *store.Campaign) error {
			close(inside)
			<-gate
			c.Title = "held and changed"
			return nil
		})
		held <- err
	}()
	<-inside

	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ran := false
	_, err := b.TryUpdateCampaign(cctx, c.ID, func(*store.Campaign) error {
		ran = true
		return nil
	})
	require.ErrorIs(t, err, store.ErrLocked, "the other process skips the held row")
	assert.False(t, ran)
	_, err = b.TryUpdateCampaign(cctx, "cmp_missing", func(*store.Campaign) error { return nil })
	require.ErrorIs(t, err, store.ErrNotFound)

	release()
	require.NoError(t, <-held)
	got, err := b.TryUpdateCampaign(cctx, c.ID, func(c *store.Campaign) error {
		c.Status = store.CampaignPaused
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, "held and changed", got.Title)
}

// TestVectorMemory covers what the shared suite cannot: similarity search on
// pgvector, and that rows embedded with another model are skipped.
func TestVectorMemory(t *testing.T) {
	s, _, _ := openTest(t)
	if !s.HasVector() {
		t.Skip("pgvector is not installed in the test database: vector search did not run")
	}
	ctx := context.Background()
	repo := "github/acme/api"
	for _, m := range []*store.Memory{
		{Repo: repo, Content: "tests", Embedding: []float32{1, 0, 0}},
		{Repo: repo, Content: "style", Embedding: []float32{0, 1, 0}},
		{Repo: repo, Content: "mostly tests", Embedding: []float32{0.9, 0.1, 0}},
		{Repo: repo, Content: "other model", Embedding: []float32{1, 0}},
		{Repo: "github/acme/web", Content: "another repository", Embedding: []float32{1, 0, 0}},
		{Repo: repo, Content: "no embedding"},
	} {
		require.NoError(t, s.AddMemory(ctx, m))
	}
	hits, err := s.SearchMemory(ctx, store.MemoryQuery{Repo: repo, Embedding: []float32{1, 0, 0}, K: 2})
	require.NoError(t, err)
	require.Len(t, hits, 2)
	assert.Equal(t, "tests", hits[0].Content)
	assert.Equal(t, "mostly tests", hits[1].Content)
	assert.InDelta(t, 1.0, hits[0].Score, 1e-6)

	all, err := s.SearchMemory(ctx, store.MemoryQuery{Repo: repo, Embedding: []float32{1, 0, 0}, K: 10})
	require.NoError(t, err)
	assert.Len(t, all, 3, "another dimension, another repository and rows without an embedding are left out")
}

// TestAuditLogIsAppendOnly checks the database itself refuses to rewrite the
// audit log, whoever asks.
func TestAuditLogIsAppendOnly(t *testing.T) {
	s, admin, schema := openTest(t)
	ctx := context.Background()
	require.NoError(t, s.AppendAudit(ctx, store.AuditEntry{Actor: "ana", Action: "config.activate", Target: "org/settings/models"}))
	_, err := admin.Exec(ctx, "UPDATE "+schema+".audit_log SET actor = 'mallory'")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "append-only")
	_, err = admin.Exec(ctx, "DELETE FROM "+schema+".audit_log")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "append-only")
	_, err = admin.Exec(ctx, "TRUNCATE "+schema+".audit_log")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "append-only")
	entries, err := s.ListAudit(ctx, store.AuditFilter{})
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "ana", entries[0].Actor)

	pending, err := s.PendingMigrations(ctx)
	require.NoError(t, err)
	assert.Zero(t, pending)
}

// TestUpgradeToPerPersonMemoryAndPullRequests replays migration 2 over a
// database that already holds sessions and memories, the way an install that
// ran version 1 meets it: the memories become team memories, and the pull
// requests those sessions opened are recorded from their results.
func TestUpgradeToPerPersonMemoryAndPullRequests(t *testing.T) {
	s, admin, schema := openTest(t)
	ctx := context.Background()

	// Sessions that ended before the upgrade: one opened a pull request, one
	// had its pull request merged by the merge policy, one opened none.
	opened, err := s.Enqueue(ctx, store.Request{Surface: "github", Kind: store.KindMention, Repo: "github/acme/api", Text: "fix"})
	require.NoError(t, err)
	opened.Status, opened.Result = store.SessionSucceeded, &store.SessionResult{Outcome: "draft_pr_opened", PRNumber: 12,
		PRURL: "https://github.com/acme/api/pull/12", Branch: "kojo/fix-12", Passed: true}
	require.NoError(t, s.UpdateSession(ctx, opened))
	merged, err := s.Enqueue(ctx, store.Request{Surface: "github", Kind: store.KindMention, Repo: "github/acme/api", Text: "fix more"})
	require.NoError(t, err)
	merged.Status, merged.Result = store.SessionSucceeded, &store.SessionResult{Outcome: "merged", PRNumber: 13, Passed: true}
	require.NoError(t, s.UpdateSession(ctx, merged))
	answered, err := s.Enqueue(ctx, store.Request{Surface: "github", Kind: store.KindMention, Repo: "github/acme/api", Text: "what is this"})
	require.NoError(t, err)
	answered.Status, answered.Result = store.SessionSucceeded, &store.SessionResult{Outcome: "answered", Passed: true}
	require.NoError(t, s.UpdateSession(ctx, answered))
	require.NoError(t, s.AddMemory(ctx, &store.Memory{Repo: "github/acme/api", Topic: "testing", Source: "seed", Content: "Run make test."}))
	draft := &store.SkillDraft{Scope: store.ScopeOrg, Name: "triage", Author: "ana", Files: map[string]string{"SKILL.md": "v1"}}
	require.NoError(t, s.PutDraft(ctx, draft))

	// Take the database back to version 1.
	for _, stmt := range []string{
		"DROP TABLE " + schema + ".mcp_logins",
		"DROP TABLE " + schema + ".knowledge_proposals",
		"DROP TABLE " + schema + ".knowledge_flags",
		"DROP INDEX " + schema + ".memories_source_note",
		"ALTER TABLE " + schema + ".memories DROP COLUMN kind, DROP COLUMN server, DROP COLUMN retired_at," +
			" DROP COLUMN superseded_by, DROP COLUMN reviewed_at, DROP COLUMN origins",
		"DROP INDEX " + schema + ".sessions_person",
		"ALTER TABLE " + schema + ".sessions DROP COLUMN person",
		"DROP TABLE " + schema + ".campaigns",
		"DROP INDEX " + schema + ".requests_campaign",
		"DROP TABLE " + schema + ".session_messages",
		"DROP TABLE " + schema + ".skill_proposals",
		"ALTER TABLE " + schema + ".skill_drafts DROP COLUMN proposal_id, DROP COLUMN editors",
		"DROP TABLE " + schema + ".pull_requests",
		"DROP INDEX " + schema + ".memories_person",
		"DROP INDEX " + schema + ".memories_skill",
		"ALTER TABLE " + schema + ".memories DROP COLUMN person, DROP COLUMN skill, DROP COLUMN url",
		"DELETE FROM " + schema + ".kojo_migrations WHERE version >= 2",
	} {
		_, err := admin.Exec(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	pending, err := s.PendingMigrations(ctx)
	require.NoError(t, err)
	require.Positive(t, pending)

	applied, err := s.Migrate(ctx)
	require.NoError(t, err)
	require.Equal(t, pending, applied)

	pr, err := s.GetPullRequest(ctx, "github/acme/api", 12)
	require.NoError(t, err, "the pull request of an earlier session is recorded")
	assert.Equal(t, opened.ID, pr.SessionID)
	assert.Equal(t, store.PROpen, pr.State)
	assert.Equal(t, "kojo/fix-12", pr.Branch)
	assert.Equal(t, "https://github.com/acme/api/pull/12", pr.URL)
	assert.Empty(t, pr.Skill, "which skill produced it was not recorded then")
	assert.False(t, pr.OpenedAt.IsZero())
	pr, err = s.GetPullRequest(ctx, "github/acme/api", 13)
	require.NoError(t, err)
	assert.Equal(t, store.PRMerged, pr.State, "one the merge policy merged is recorded as merged")
	assert.False(t, pr.ClosedAt.IsZero())
	all, err := s.ListPullRequests(ctx, store.PullRequestFilter{})
	require.NoError(t, err)
	assert.Len(t, all, 2, "a session without a pull request records none")

	team, err := s.ListMemory(ctx, store.MemoryFilter{Repo: "github/acme/api"})
	require.NoError(t, err)
	require.Len(t, team, 1, "what was remembered before is team memory")
	assert.Empty(t, team[0].Person)
	assert.Equal(t, "Run make test.", team[0].Content)

	// Migration 3: a draft written before it is a person's draft, and
	// proposals can be stored.
	old, err := s.GetDraft(ctx, draft.ID)
	require.NoError(t, err)
	assert.Empty(t, old.ProposalID)
	assert.Equal(t, "ana", old.Author)
	// Migration 6: it has no editors; its author is who wrote it.
	assert.Empty(t, old.Editors)
	// Migration 7: a session from before it counts against no one.
	before, err := s.GetSession(ctx, opened.ID)
	require.NoError(t, err)
	assert.Empty(t, before.Person, "a session from before migration 7 counts against no one")
	require.NoError(t, s.PutProposal(ctx, &store.Proposal{Scope: store.ScopeOrg, Skill: "triage", Status: store.ProposalProposing}))
}

// TestUpgradeToKnowledge replays migration 8 over memories written by version
// 7: a lesson learned from a review becomes kind lesson, anything else keeps
// no kind, and both stay live. A scope has one open knowledge proposal.
func TestUpgradeToKnowledge(t *testing.T) {
	s, admin, schema := openTest(t)
	ctx := context.Background()

	// Take the database back to version 7.
	for _, stmt := range []string{
		"DROP TABLE " + schema + ".mcp_logins",
		"DROP TABLE " + schema + ".knowledge_proposals",
		"DROP TABLE " + schema + ".knowledge_flags",
		"DROP INDEX " + schema + ".memories_source_note",
		"ALTER TABLE " + schema + ".memories DROP COLUMN kind, DROP COLUMN server, DROP COLUMN retired_at," +
			" DROP COLUMN superseded_by, DROP COLUMN reviewed_at, DROP COLUMN origins",
		"DELETE FROM " + schema + ".kojo_migrations WHERE version >= 8",
	} {
		_, err := admin.Exec(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	// Memories as version 7 wrote them.
	repo := "github/acme/api"
	lesson, saved := store.NewID("mem"), store.NewID("mem")
	for _, row := range [][]any{
		{lesson, repo, "fix-bug", store.ReviewSource(12, "alice"), "Wrap errors with %w."},
		{saved, repo, "", "session:x", "Run make test before pushing."},
	} {
		_, err := admin.Exec(ctx, "INSERT INTO "+schema+".memories (id, repo, skill, source, content, created_at)"+
			" VALUES ($1, $2, $3, $4, $5, now())", row...)
		require.NoError(t, err)
	}
	pending, err := s.PendingMigrations(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, pending)
	applied, err := s.Migrate(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, applied)

	got, err := s.GetMemory(ctx, lesson)
	require.NoError(t, err)
	assert.Equal(t, store.MemoryLesson, got.Kind, "a lesson learned from a review")
	assert.False(t, got.Retired())
	got, err = s.GetMemory(ctx, saved)
	require.NoError(t, err)
	assert.Empty(t, got.Kind, "a memory from before kinds has none")
	assert.False(t, got.Retired())
	live, err := s.ListMemory(ctx, store.MemoryFilter{Repo: repo})
	require.NoError(t, err)
	assert.Len(t, live, 2, "both are live")

	// One open proposal per scope.
	propose := func(status string) error {
		_, err := admin.Exec(ctx, "INSERT INTO "+schema+".knowledge_proposals (id, scope, status, body, created_at, updated_at)"+
			" VALUES ($1, $2, $3, '{}', now(), now())", store.NewID("kp"), "repo:"+repo, status)
		return err
	}
	require.NoError(t, propose("ready"))
	require.NoError(t, propose("rejected"), "a closed proposal is not open")
	err = propose("ready")
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, "23505", pgErr.Code)
	assert.Equal(t, "knowledge_proposals_open", pgErr.ConstraintName)
}

// PoolSize is the pool's size as Open set it, from Options' MaxConns or
// else from the URL's pool_max_conns: what doctor compares with 4.
func TestPoolSize(t *testing.T) {
	a, _ := openTwo(t, 3)
	assert.Equal(t, 3, a.PoolSize())
	url := os.Getenv("KOJO_TEST_DATABASE_URL")
	sep := "?"
	if containsQuery(url) {
		sep = "&"
	}
	s, err := postgres.Open(context.Background(), postgres.Options{URL: url + sep + "pool_max_conns=5"})
	require.NoError(t, err)
	defer s.Close()
	assert.Equal(t, 5, s.PoolSize())
}
