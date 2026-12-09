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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/postgres"
)

// TestMCPLoginUpdatesAcrossProcesses checks what the shared suite cannot,
// since its updates run in one process: that the row lock alone keeps two
// processes from losing each other's updates of one login. With pools of 3,
// each process has one login slot, so its other updates wait for it before
// they take a connection.
func TestMCPLoginUpdatesAcrossProcesses(t *testing.T) {
	a, b := openTwo(t, 3)
	ctx := context.Background()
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
			_, err := s.UpdateMCPLogin(cctx, store.ScopeOrg, "tracker", func(l *store.MCPLogin) error {
				scopes := append([]string(nil), l.Scopes...)
				time.Sleep(2 * time.Millisecond)
				l.Status = store.MCPLoginConnected
				l.Scopes = append(scopes, fmt.Sprintf("scope-%d", i))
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
	got, err := b.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
	require.NoError(t, err)
	require.Len(t, got.Scopes, n, "every update of either process is kept")
}

// TestMCPLoginUpdateAfterADelete: an update that waits for the row while
// another process deletes it creates the row again, as it does when there is
// none, instead of finding nothing.
func TestMCPLoginUpdateAfterADelete(t *testing.T) {
	s, admin, schema := openTest(t)
	ctx := context.Background()
	_, err := s.UpdateMCPLogin(ctx, store.ScopeOrg, "tracker", func(l *store.MCPLogin) error {
		l.Status = store.MCPLoginConnected
		l.ClientID = "old-client"
		return nil
	})
	require.NoError(t, err)

	// Another process holds the row, and will delete it.
	tx, err := admin.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, "SELECT 1 FROM "+schema+".mcp_logins WHERE scope = $1 AND server = $2 FOR UPDATE", store.ScopeOrg, "tracker")
	require.NoError(t, err)

	type result struct {
		seen store.MCPLogin
		err  error
	}
	done := make(chan result, 1)
	go func() {
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		var seen store.MCPLogin
		_, err := s.UpdateMCPLogin(cctx, store.ScopeOrg, "tracker", func(l *store.MCPLogin) error {
			seen = *l
			l.Status = store.MCPLoginRegistered
			l.ClientID = "new-client"
			return nil
		})
		done <- result{seen, err}
	}()

	// Wait until the update waits for the row lock.
	watch, err := pgx.Connect(ctx, os.Getenv("KOJO_TEST_DATABASE_URL"))
	require.NoError(t, err)
	defer func() { _ = watch.Close(ctx) }()
	require.Eventually(t, func() bool {
		var waiting int
		err := watch.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE wait_event_type = 'Lock' AND query LIKE '%FROM mcp_logins%FOR UPDATE%'`).Scan(&waiting)
		return err == nil && waiting == 1
	}, 10*time.Second, 10*time.Millisecond, "the update waits for the row")

	_, err = tx.Exec(ctx, "DELETE FROM "+schema+".mcp_logins WHERE scope = $1 AND server = $2", store.ScopeOrg, "tracker")
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))

	r := <-done
	require.NoError(t, r.err)
	assert.Equal(t, store.MCPLogin{Scope: store.ScopeOrg, Server: "tracker"}, r.seen, "fn gets a new row, not the deleted one")
	got, err := s.GetMCPLogin(ctx, store.ScopeOrg, "tracker")
	require.NoError(t, err)
	assert.Equal(t, store.MCPLoginRegistered, got.Status)
	assert.Equal(t, "new-client", got.ClientID)
}

// TestMigrationNine: a database at version 8, the knowledge plan's, migrates
// to 9, which creates mcp_logins.
func TestMigrationNine(t *testing.T) {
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
	t.Cleanup(func() {
		s.Close()
		_, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		_ = admin.Close(ctx)
	})

	// mcp_logins is the last migration, 9, and on a new database every
	// migration is pending.
	require.Equal(t, 9, postgres.Migrations, "mcp_logins is migration 9, the last")
	pending, err := s.PendingMigrations(ctx)
	require.NoError(t, err)
	require.Equal(t, postgres.Migrations, pending)
	applied, err := s.Migrate(ctx)
	require.NoError(t, err)
	require.Equal(t, postgres.Migrations, applied)

	// Take the database back to version 8.
	for _, stmt := range []string{
		"DROP TABLE " + schema + ".mcp_logins",
		"DELETE FROM " + schema + ".kojo_migrations WHERE version >= 9",
	} {
		_, err := admin.Exec(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	var exists bool
	require.NoError(t, admin.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", schema+".mcp_logins").Scan(&exists))
	require.False(t, exists)
	pending, err = s.PendingMigrations(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, pending)

	applied, err = s.Migrate(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, applied)
	require.NoError(t, admin.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", schema+".mcp_logins").Scan(&exists))
	assert.True(t, exists, "migration 9 creates mcp_logins")
	var version int
	require.NoError(t, admin.QueryRow(ctx, "SELECT max(version) FROM "+schema+".kojo_migrations").Scan(&version))
	assert.Equal(t, 9, version)
	pending, err = s.PendingMigrations(ctx)
	require.NoError(t, err)
	assert.Zero(t, pending)

	rows, err := admin.Query(ctx, `SELECT column_name, data_type, is_nullable FROM information_schema.columns
		WHERE table_schema = $1 AND table_name = 'mcp_logins' ORDER BY ordinal_position`, schema)
	require.NoError(t, err)
	var columns []string
	for rows.Next() {
		var name, typ, nullable string
		require.NoError(t, rows.Scan(&name, &typ, &nullable))
		columns = append(columns, name+" "+typ+" "+nullable)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []string{
		"scope text NO",
		"server text NO",
		"status text NO",
		"key_id text NO",
		"body jsonb NO",
		"sealed bytea YES",
		"pending bytea YES",
		"updated_at timestamp with time zone NO",
	}, columns)

	_, err = s.UpdateMCPLogin(ctx, store.ScopeOrg, "tracker", func(l *store.MCPLogin) error {
		l.Status = store.MCPLoginRegistered
		return nil
	})
	require.NoError(t, err, "the store writes the new table")
}
