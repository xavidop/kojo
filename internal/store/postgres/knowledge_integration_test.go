//go:build integration

package postgres_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/postgres"
)

// TestKnowledgeWritersDoNotDeadlock sets up, for each writer of flags or
// memories that a proposal's approval can meet, the crossing that used to
// deadlock: the approval holds a row the writer wants next while it waits
// for a row the writer holds. A third connection holds one more row of the
// approval's, so both are seen waiting before they cross. Every writer takes
// its rows in ID order, the approval included, so both finish.
func TestKnowledgeWritersDoNotDeadlock(t *testing.T) {
	old := time.Now().UTC().Add(-100 * 24 * time.Hour)
	expiry := time.Now().UTC().Add(-90 * 24 * time.Hour)
	cases := []struct {
		name string
		// table is the table whose rows cross, and the approval's lists name
		// the rows 2, 3 and 1 in that order.
		table string
		write func(ctx context.Context, s *postgres.Store, ids []string) error
	}{
		{"DecideFlags", "knowledge_flags", func(ctx context.Context, s *postgres.Store, ids []string) error {
			_, err := s.DecideFlags(ctx, ids[:2], store.FlagUsed, "", "imp_1", "")
			return err
		}},
		{"ExpireFlags", "knowledge_flags", func(ctx context.Context, s *postgres.Store, _ []string) error {
			_, err := s.ExpireFlags(ctx, expiry)
			return err
		}},
		{"MarkFlagsRead", "knowledge_flags", func(ctx context.Context, s *postgres.Store, ids []string) error {
			return s.MarkFlagsRead(ctx, ids[:2], "cur_other")
		}},
		{"MarkMemoryReviewed", "memories", func(ctx context.Context, s *postgres.Store, ids []string) error {
			return s.MarkMemoryReviewed(ctx, ids[:2], time.Now().UTC())
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			s, admin, schema := openTest(t)
			api := "forgejo/acme/api"
			scope := store.RepoScope(api)

			// IDs in the order the rows are inserted, so a scan in either the
			// table's or the index's order meets 1 before 2.
			var ids []string
			apply := store.CurationApply{Status: store.CurationApplied, DecidedBy: "ana@acme.test"}
			var ops []store.CurationOp
			for _, n := range []string{"1", "2", "3"} {
				if tc.table == "memories" {
					m := &store.Memory{ID: "mem_k" + n, Repo: api, Kind: store.MemoryFact, Content: "Fact " + n + "."}
					require.NoError(t, s.AddMemory(ctx, m))
					ids = append(ids, m.ID)
					continue
				}
				f := &store.Flag{ID: "flag_k" + n, Repo: api, Scope: scope, Kind: "wrong", About: store.FlagAboutMemory,
					What: "Flag " + n + ".", CreatedAt: old}
				require.NoError(t, s.AddFlag(ctx, f))
				ids = append(ids, f.ID)
				ops = append(ops, store.CurationOp{ID: "op" + n, Op: store.OpDismiss, Flag: f.ID, Reason: "Not so.",
					Decision: store.OpApplied})
			}
			crossing := []string{ids[1], ids[2], ids[0]}
			if tc.table == "memories" {
				for _, id := range crossing {
					apply.Retire = append(apply.Retire, store.MemoryRetire{ID: id})
				}
			} else {
				apply.Operations, apply.FlagsDismissed = ops, crossing
			}
			c := &store.Curation{Scope: scope, Status: store.CurationProposing, Why: "flag"}
			require.NoError(t, s.PutCuration(ctx, c))
			c.Status = store.CurationReady
			require.NoError(t, s.PutCuration(ctx, c))
			apply.ID, apply.Version = c.ID, c.Version

			// The third connection holds row 3.
			hold, err := admin.Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = hold.Rollback(context.Background()) }()
			_, err = hold.Exec(ctx, "SELECT 1 FROM "+schema+"."+tc.table+" WHERE id = $1 FOR UPDATE", ids[2])
			require.NoError(t, err)

			watch, err := pgx.Connect(ctx, os.Getenv("KOJO_TEST_DATABASE_URL"))
			require.NoError(t, err)
			defer func() { _ = watch.Close(context.Background()) }()
			waiting := func(n int) func() bool {
				return func() bool {
					var got int
					err := watch.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
						WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%'||$1||'%'`,
						tc.table).Scan(&got)
					return err == nil && got == n
				}
			}

			applied := make(chan error, 1)
			go func() {
				_, err := s.ApplyCuration(ctx, apply)
				applied <- err
			}()
			require.Eventually(t, waiting(1), 10*time.Second, 5*time.Millisecond, "the approval waits for row 3")
			written := make(chan error, 1)
			go func() { written <- tc.write(ctx, s, ids) }()
			require.Eventually(t, waiting(2), 10*time.Second, 5*time.Millisecond, "the writer waits too")

			require.NoError(t, hold.Rollback(ctx))
			assert.NoError(t, <-applied, "the approval")
			assert.NoError(t, <-written, "the writer")
		})
	}
}
