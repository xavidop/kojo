package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/xavidop/kojo/internal/store"
)

// ClaimWithin implements store.Store.
//
// Without caps it is Claim. With caps, claims take turns: each one holds a
// transaction-scoped advisory lock while it counts the running sessions and
// marks the one it picks running, and commits before the next one counts.
// Under READ COMMITTED two claims that did not take turns would each count
// without seeing the other's uncommitted session, and both start one for a
// repository with one slot left. Running sessions are counted by
// repository, trigger and person, so a person's cap holds across every
// repository. The lock is per schema, so it covers every worker of every
// replica of one install. A claim holds it for one count
// and one update; FOR UPDATE SKIP LOCKED still keeps a claim from waiting
// on a session another statement holds.
func (s *Store) ClaimWithin(ctx context.Context, worker string, lease time.Duration, caps store.Caps) (*store.Session, error) {
	if caps.None() {
		return s.Claim(ctx, worker, lease)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('kojo_claim:' || current_schema()))`); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT repo, trigger, person, count(*) FROM sessions WHERE status = 'running' GROUP BY repo, trigger, person`)
	if err != nil {
		return nil, err
	}
	var counts []store.RunningCount
	for rows.Next() {
		var c store.RunningCount
		if err := rows.Scan(&c.Repo, &c.Trigger, &c.Person, &c.N); err != nil {
			rows.Close()
			return nil, err
		}
		counts = append(counts, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// No list is nil: repo = ANY(NULL) would be NULL and match nothing.
	repos, triggers, people := caps.Blocked(counts)
	var id string
	err = tx.QueryRow(ctx, `
		UPDATE sessions SET status = 'running', locked_by = $1,
			locked_until = now() + make_interval(secs => $2),
			attempts = attempts + 1, started_at = coalesce(started_at, now()), updated_at = now()
		WHERE id = (
			SELECT id FROM sessions
			WHERE (status IN ('queued', 'waiting') AND run_after <= now()
			       AND NOT (repo = ANY($3::text[])) AND NOT (trigger = ANY($4::text[]))
			       AND NOT (person = ANY($5::text[])))
			   OR (status = 'running' AND locked_until < now())
			ORDER BY run_after, id
			FOR UPDATE SKIP LOCKED
			LIMIT 1)
		RETURNING id`, worker, lease.Seconds(), repos, triggers, people).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.GetSession(ctx, id)
}

// SpendByRepo implements store.Store.
func (s *Store) SpendByRepo(ctx context.Context, from, to time.Time) (map[string]float64, error) {
	var upper any
	if !to.IsZero() {
		upper = to
	}
	rows, err := s.pool.Query(ctx, `SELECT s.repo, sum(st.cost_usd) FROM steps st JOIN sessions s ON s.id = st.session_id
		WHERE st.started_at >= $1 AND ($2::timestamptz IS NULL OR st.started_at < $2) AND st.cost_usd > 0
		GROUP BY s.repo`, from, upper)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]float64{}
	for rows.Next() {
		var repo string
		var sum float64
		if err := rows.Scan(&repo, &sum); err != nil {
			return nil, err
		}
		out[repo] = sum
	}
	return out, rows.Err()
}
