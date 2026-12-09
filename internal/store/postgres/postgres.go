// Package postgres is kōjō's production store: one Postgres database holds
// the queue (FOR UPDATE SKIP LOCKED), sessions and checkpoints (JSONB), team
// memory (pgvector, with a full-text fallback), the append-only audit log,
// config revisions (hot reload through LISTEN/NOTIFY) and everything else.
package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/xavidop/kojo/internal/store"
)

// configChannel is the NOTIFY channel activations are announced on.
const configChannel = "kojo_config"

// Store is a store.Store on Postgres.
type Store struct {
	pool   *pgxpool.Pool
	log    *slog.Logger
	vector bool
	// holders is the budget of callers that hold a connection while they
	// need another: leads (TryLead), campaign updates and MCP login
	// updates, whose functions call the store. It has the pool's size
	// minus two places: one connection is the config watcher's LISTEN for
	// the life of the process (counted whether or not it runs), and one
	// always stays free, so a holder's own calls get a connection in the
	// end, however many holders wait.
	holders chan struct{}
	// campaignLocks runs this process's updates of one campaign one at a
	// time (campaign.go); loginLocks does the same for one MCP login, and
	// loginSlots keeps login updates, which may wait on an authorization
	// server, to half of the holders' places (at least one), so leads and
	// campaign updates keep the rest (mcplogin.go).
	campaignLocks store.IDLocks
	loginLocks    store.IDLocks
	loginSlots    chan struct{}
}

// minPool is the smallest pool Open accepts: the config watcher's LISTEN,
// one holder (holders) and one connection for that holder's calls.
const minPool = 3

// hold takes one of the holders' places, waiting for one until ctx ends.
func (s *Store) hold(ctx context.Context) (func(), error) {
	select {
	case s.holders <- struct{}{}:
		return func() { <-s.holders }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// tryHold takes one of the holders' places when one is free now.
func (s *Store) tryHold() (func(), bool) {
	select {
	case s.holders <- struct{}{}:
		return func() { <-s.holders }, true
	default:
		return nil, false
	}
}

var _ store.Store = (*Store)(nil)

// Options configure Open.
type Options struct {
	// URL is a Postgres connection string.
	URL string
	// MaxConns is the pool's size: pgx's default (or the URL's
	// pool_max_conns) when 0. It must be at least 3.
	MaxConns int
	Logger   *slog.Logger
}

// Open connects to Postgres. It does not migrate: call Migrate.
func Open(ctx context.Context, o Options) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(o.URL)
	if err != nil {
		return nil, fmt.Errorf("postgres: parse database url: %w", err)
	}
	if o.MaxConns > 0 {
		cfg.MaxConns = int32(o.MaxConns)
	}
	if cfg.MaxConns < minPool {
		return nil, fmt.Errorf("postgres: the connection pool needs at least %d connections, not %d: "+
			"the config watcher holds one, and a lead, a campaign update or a login update holds one while its calls need another",
			minPool, cfg.MaxConns)
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("postgres: connect: %w", err)
	}
	log := o.Logger
	if log == nil {
		log = slog.Default()
	}
	budget := int(cfg.MaxConns) - 2
	s := &Store{pool: pool, log: log, holders: make(chan struct{}, budget),
		loginSlots: make(chan struct{}, max(1, budget/2))}
	if err := s.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	s.vector = s.hasVector(ctx)
	return s, nil
}

// Migrate applies every migration that has not run yet and returns how many
// it applied. Replicas starting together serialize on an advisory lock.
func (s *Store) Migrate(ctx context.Context) (int, error) {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(hashtext('kojo_migrate'))`); err != nil {
		return 0, err
	}
	defer func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock(hashtext('kojo_migrate'))`)
	}()
	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS kojo_migrations (
		version integer PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return 0, err
	}
	var current int
	if err := conn.QueryRow(ctx, `SELECT coalesce(max(version), 0) FROM kojo_migrations`).Scan(&current); err != nil {
		return 0, err
	}
	applied := 0
	for i := current; i < len(migrations); i++ {
		tx, err := conn.Begin(ctx)
		if err != nil {
			return applied, err
		}
		if _, err := tx.Exec(ctx, migrations[i]); err != nil {
			_ = tx.Rollback(ctx)
			return applied, fmt.Errorf("postgres: migration %d: %w", i+1, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO kojo_migrations (version) VALUES ($1)`, i+1); err != nil {
			_ = tx.Rollback(ctx)
			return applied, err
		}
		if err := tx.Commit(ctx); err != nil {
			return applied, err
		}
		applied++
	}
	// pgvector is optional: without it memory search is full-text only.
	if _, err := conn.Exec(ctx, vectorMigration); err != nil {
		s.log.Warn("pgvector is not available: team memory uses full-text search only", "err", err)
	}
	s.vector = s.hasVector(ctx)
	return applied, nil
}

// PendingMigrations returns how many migrations have not been applied.
func (s *Store) PendingMigrations(ctx context.Context) (int, error) {
	var current int
	err := s.pool.QueryRow(ctx, `SELECT coalesce(max(version), 0) FROM kojo_migrations`).Scan(&current)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "42P01" { // undefined_table
			return len(migrations), nil
		}
		return 0, err
	}
	return len(migrations) - current, nil
}

// HasVector reports whether team memory can store embeddings (pgvector).
func (s *Store) HasVector() bool { return s.vector }

// PoolSize is how many connections the pool holds at most: Options'
// MaxConns, else the URL's pool_max_conns, else pgx's default. Doctor
// warns below 4.
func (s *Store) PoolSize() int { return int(s.pool.Config().MaxConns) }

func (s *Store) hasVector(ctx context.Context) bool {
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns
		WHERE table_name = 'memories' AND column_name = 'embedding')`).Scan(&ok)
	return err == nil && ok
}

// Ping implements store.Store.
func (s *Store) Ping(ctx context.Context) error {
	if err := s.pool.Ping(ctx); err != nil {
		return fmt.Errorf("postgres: ping: %w", err)
	}
	return nil
}

// Close implements store.Store.
func (s *Store) Close() { s.pool.Close() }

func isUnique(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return store.ErrNotFound
	}
	return err
}

// jsonb marshals v for a jsonb column; a nil or empty value becomes NULL.
func jsonb(v any) any {
	switch t := v.(type) {
	case nil:
		return nil
	case json.RawMessage:
		if len(t) == 0 {
			return nil
		}
		return []byte(t)
	}
	b, err := json.Marshal(v)
	if err != nil || string(b) == "null" {
		return nil
	}
	return b
}

func unjson(b []byte, v any) {
	if len(b) > 0 {
		_ = json.Unmarshal(b, v)
	}
}

func tsOrNil(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}

func ts(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}

const sessionCols = `s.id, s.request_id, r.body, s.status, s.repo, s.surface, s.trigger, s.title, s.actor, s.person,
	s.cost_usd, s.tokens_in, s.tokens_out, s.revisions, s.skill_shas, s.sandboxes, s.result, s.error,
	s.attempts, s.run_after, s.locked_by, s.locked_until, s.cancel_requested,
	s.created_at, s.started_at, s.ended_at, s.updated_at`

func scanSession(row pgx.Row, withCheckpoint bool) (*store.Session, error) {
	var (
		ses                               store.Session
		req, revs, shas, boxes, res, ckpt []byte
		lockedUntil, startedAt, endedAt   *time.Time
		status                            string
	)
	dest := []any{&ses.ID, &ses.RequestID, &req, &status, &ses.Repo, &ses.Surface, &ses.Trigger, &ses.Title, &ses.Actor, &ses.Person,
		&ses.CostUSD, &ses.TokensIn, &ses.TokensOut, &revs, &shas, &boxes, &res, &ses.Error,
		&ses.Attempts, &ses.RunAfter, &ses.LockedBy, &lockedUntil, &ses.CancelRequested,
		&ses.CreatedAt, &startedAt, &endedAt, &ses.UpdatedAt}
	if withCheckpoint {
		dest = append(dest, &ckpt)
	}
	if err := row.Scan(dest...); err != nil {
		return nil, notFound(err)
	}
	ses.Status = store.SessionStatus(status)
	unjson(req, &ses.Request)
	unjson(revs, &ses.Revisions)
	unjson(shas, &ses.SkillSHAs)
	unjson(boxes, &ses.Sandboxes)
	if len(res) > 0 {
		ses.Result = &store.SessionResult{}
		unjson(res, ses.Result)
	}
	ses.Checkpoint = ckpt
	ses.LockedUntil, ses.StartedAt, ses.EndedAt = ts(lockedUntil), ts(startedAt), ts(endedAt)
	return &ses, nil
}

// Enqueue implements store.Store.
func (s *Store) Enqueue(ctx context.Context, req store.Request) (*store.Session, error) {
	now := time.Now().UTC()
	if req.ID == "" {
		req.ID = store.NewID("req")
	}
	if req.CreatedAt.IsZero() {
		req.CreatedAt = now
	}
	var dedupe any
	if req.DedupeKey != "" {
		dedupe = req.DedupeKey
	}
	id := store.NewID("ses")
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `INSERT INTO requests (id, dedupe_key, body, created_at) VALUES ($1, $2, $3, $4)`,
		req.ID, dedupe, jsonb(req), req.CreatedAt); err != nil {
		if isUnique(err) {
			return nil, store.ErrDuplicate
		}
		return nil, err
	}
	// run_after is the database's now(): Claim compares it with now(), and
	// this process's clock may run ahead of the database's, which would
	// leave a new session unclaimable until the clocks agree.
	if _, err := tx.Exec(ctx, `INSERT INTO sessions
		(id, request_id, status, repo, surface, trigger, title, actor, person, run_after, created_at, updated_at)
		VALUES ($1, $2, 'queued', $3, $4, $5, $6, $7, $8, now(), $9, $9)`,
		id, req.ID, req.Repo, req.Surface, req.Kind, store.SessionTitle(req), req.Actor.ID, req.Person, now); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.GetSession(ctx, id)
}

// Claim implements store.Store.
func (s *Store) Claim(ctx context.Context, worker string, lease time.Duration) (*store.Session, error) {
	var id string
	err := s.pool.QueryRow(ctx, `
		UPDATE sessions SET status = 'running', locked_by = $1,
			locked_until = now() + make_interval(secs => $2),
			attempts = attempts + 1, started_at = coalesce(started_at, now()), updated_at = now()
		WHERE id = (
			SELECT id FROM sessions
			WHERE (status IN ('queued', 'waiting') AND run_after <= now())
			   OR (status = 'running' AND locked_until < now())
			ORDER BY run_after, id
			FOR UPDATE SKIP LOCKED
			LIMIT 1)
		RETURNING id`, worker, lease.Seconds()).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s.GetSession(ctx, id)
}

// Heartbeat implements store.Store.
func (s *Store) Heartbeat(ctx context.Context, sessionID, worker string, lease time.Duration) error {
	tag, err := s.pool.Exec(ctx, `UPDATE sessions SET locked_until = now() + make_interval(secs => $3)
		WHERE id = $1 AND locked_by = $2 AND status = 'running'`, sessionID, worker, lease.Seconds())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return store.ErrConflict
	}
	return nil
}

// Release implements store.Store.
func (s *Store) Release(ctx context.Context, sessionID, worker string, status store.SessionStatus, runAfter time.Time) error {
	if runAfter.IsZero() {
		runAfter = time.Now()
	}
	tag, err := s.pool.Exec(ctx, `UPDATE sessions SET status = $3, locked_by = '', locked_until = NULL,
			run_after = CASE WHEN $3 IN ('queued', 'waiting') THEN $4 ELSE run_after END,
			ended_at = CASE WHEN $3 IN ('succeeded', 'failed', 'cancelled') THEN now() ELSE ended_at END,
			updated_at = now()
		WHERE id = $1 AND locked_by = $2`, sessionID, worker, string(status), runAfter)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		if _, err := s.GetSession(ctx, sessionID); err != nil {
			return err
		}
		return store.ErrConflict
	}
	return nil
}

// GetSession implements store.Store.
func (s *Store) GetSession(ctx context.Context, id string) (*store.Session, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+sessionCols+`, s.checkpoint
		FROM sessions s JOIN requests r ON r.id = s.request_id WHERE s.id = $1`, id)
	return scanSession(row, true)
}

// ListSessions implements store.Store.
func (s *Store) ListSessions(ctx context.Context, f store.SessionFilter) ([]store.Session, error) {
	cols := sessionCols
	if f.WithoutDiff {
		// The large part of a result stays in the database.
		cols = strings.Replace(cols, "s.result,",
			"CASE WHEN jsonb_typeof(s.result) = 'object' THEN s.result - 'diff' - 'provenance' ELSE s.result END,", 1)
	}
	q := `SELECT ` + cols + ` FROM sessions s JOIN requests r ON r.id = s.request_id WHERE true`
	var args []any
	add := func(cond string, v any) {
		args = append(args, v)
		q += " AND " + strings.ReplaceAll(cond, "?", "$"+strconv.Itoa(len(args)))
	}
	if f.Status != "" {
		add("s.status = ?", string(f.Status))
	}
	if f.Repo != "" {
		add("s.repo = ?", f.Repo)
	}
	if f.Surface != "" {
		add("s.surface = ?", f.Surface)
	}
	if len(f.ExcludeTriggers) > 0 {
		add("NOT (s.trigger = ANY(?))", f.ExcludeTriggers)
	}
	if len(f.Triggers) > 0 {
		add("s.trigger = ANY(?)", f.Triggers)
	}
	if !f.Since.IsZero() {
		add("s.created_at >= ?", f.Since)
	}
	if f.Before != "" {
		add("s.id < ?", f.Before)
	}
	if f.Open {
		q += " AND s.status IN ('queued', 'running', 'waiting')"
	}
	if f.Number > 0 {
		add("r.body->>'number' = ?", strconv.Itoa(f.Number))
		add("coalesce(r.body->>'is_pr', 'false') = ?", strconv.FormatBool(f.IsPR))
	}
	if f.Thread != nil {
		add("r.body->'thread'->>'surface' = ?", f.Thread.Surface)
		add("r.body->'thread'->>'channel' = ?", f.Thread.Channel)
		add("coalesce(r.body->'thread'->>'thread_id', '') = ?", f.Thread.ThreadID)
	}
	if f.Ticket != nil {
		add("r.body->'ticket'->>'tracker' = ?", f.Ticket.Tracker)
		add("r.body->'ticket'->>'id' = ?", f.Ticket.ID)
	}
	if a := f.Alert; a != nil {
		add("r.body->'alert'->>'source' = ?", a.Source)
		for _, kv := range [][2]string{{"issue_id", a.IssueID}, {"entry", a.Entry}} {
			if kv[1] != "" {
				add("r.body->'alert'->>'"+kv[0]+"' = ?", kv[1])
			}
		}
	}
	if f.Campaign != "" {
		add("r.body->>'campaign' = ?", f.Campaign)
	}
	if f.DedupeKey != "" {
		add("r.dedupe_key = ?", f.DedupeKey)
	}
	if f.FollowUps {
		q += " AND r.body->'follow_up' IS NOT NULL"
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	args = append(args, limit)
	q += " ORDER BY s.id DESC LIMIT $" + strconv.Itoa(len(args))
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.Session
	for rows.Next() {
		ses, err := scanSession(rows, false)
		if err != nil {
			return nil, err
		}
		out = append(out, *ses)
	}
	return out, rows.Err()
}

// UpdateSession implements store.Store.
func (s *Store) UpdateSession(ctx context.Context, ses *store.Session) error {
	tag, err := s.pool.Exec(ctx, `UPDATE sessions SET status = $2, title = $3,
			cost_usd = $4, tokens_in = $5, tokens_out = $6, revisions = $7, skill_shas = $8, sandboxes = $9,
			result = $10, error = $11, checkpoint = $12, started_at = coalesce($13, started_at),
			ended_at = CASE WHEN $2 IN ('succeeded', 'failed', 'cancelled') THEN coalesce($14, ended_at, now()) ELSE $14 END,
			updated_at = now()
		WHERE id = $1`,
		ses.ID, string(ses.Status), ses.Title, ses.CostUSD, ses.TokensIn, ses.TokensOut,
		jsonb(ses.Revisions), jsonb(ses.SkillSHAs), jsonb(ses.Sandboxes), jsonb(ses.Result), ses.Error,
		jsonb(ses.Checkpoint), tsOrNil(ses.StartedAt), tsOrNil(ses.EndedAt))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return store.ErrNotFound
	}
	return nil
}

// RequestCancel implements store.Store.
func (s *Store) RequestCancel(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE sessions SET
			cancel_requested = CASE WHEN status IN ('succeeded', 'failed', 'cancelled') THEN cancel_requested ELSE true END,
			ended_at = CASE WHEN status IN ('queued', 'waiting') THEN now() ELSE ended_at END,
			status = CASE WHEN status IN ('queued', 'waiting') THEN 'cancelled' ELSE status END,
			updated_at = now()
		WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return store.ErrNotFound
	}
	return nil
}

// SpendSince implements store.Store.
func (s *Store) SpendSince(ctx context.Context, t time.Time) (float64, error) {
	var sum float64
	err := s.pool.QueryRow(ctx, `SELECT coalesce(sum(cost_usd), 0) FROM steps WHERE started_at >= $1 AND cost_usd > 0`, t).Scan(&sum)
	return sum, err
}

// AppendStep implements store.Store.
func (s *Store) AppendStep(ctx context.Context, st *store.Step) error {
	if st.ID == "" {
		st.ID = store.NewID("stp")
	}
	if st.StartedAt.IsZero() {
		st.StartedAt = time.Now().UTC()
	}
	// Seq is max+1; two appends racing on one session retry on the unique
	// constraint.
	for attempt := 0; ; attempt++ {
		err := s.pool.QueryRow(ctx, `INSERT INTO steps
			(id, session_id, seq, parent_id, kind, name, status, input, output, error, model, tokens_in, tokens_out, cost_usd, started_at, ended_at)
			VALUES ($1, $2, (SELECT coalesce(max(seq), 0) + 1 FROM steps WHERE session_id = $2),
				$3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
			RETURNING seq`,
			st.ID, st.SessionID, st.ParentID, string(st.Kind), st.Name, st.Status, jsonb(st.Input), jsonb(st.Output),
			st.Error, st.Model, st.TokensIn, st.TokensOut, st.CostUSD, st.StartedAt, tsOrNil(st.EndedAt)).Scan(&st.Seq)
		if err == nil {
			return nil
		}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23503" { // foreign_key_violation
			return store.ErrNotFound
		}
		if !isUnique(err) || attempt >= 5 {
			return err
		}
	}
}

// UpdateStep implements store.Store.
func (s *Store) UpdateStep(ctx context.Context, st *store.Step) error {
	tag, err := s.pool.Exec(ctx, `UPDATE steps SET status = $2, output = $3, error = $4, model = $5,
			tokens_in = $6, tokens_out = $7, cost_usd = $8, ended_at = $9
		WHERE id = $1`,
		st.ID, st.Status, jsonb(st.Output), st.Error, st.Model, st.TokensIn, st.TokensOut, st.CostUSD, tsOrNil(st.EndedAt))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return store.ErrNotFound
	}
	return nil
}

// ListSteps implements store.Store.
func (s *Store) ListSteps(ctx context.Context, sessionID string) ([]store.Step, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, session_id, seq, parent_id, kind, name, status, input, output,
			error, model, tokens_in, tokens_out, cost_usd, started_at, ended_at
		FROM steps WHERE session_id = $1 ORDER BY seq`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.Step
	for rows.Next() {
		var (
			st      store.Step
			kind    string
			in, o   []byte
			endedAt *time.Time
		)
		if err := rows.Scan(&st.ID, &st.SessionID, &st.Seq, &st.ParentID, &kind, &st.Name, &st.Status, &in, &o,
			&st.Error, &st.Model, &st.TokensIn, &st.TokensOut, &st.CostUSD, &st.StartedAt, &endedAt); err != nil {
			return nil, err
		}
		st.Kind, st.Input, st.Output, st.EndedAt = store.StepKind(kind), in, o, ts(endedAt)
		out = append(out, st)
	}
	return out, rows.Err()
}

// AppendAudit implements store.Store.
func (s *Store) AppendAudit(ctx context.Context, e store.AuditEntry) error {
	if e.ID == "" {
		e.ID = store.NewID("aud")
	}
	if e.At.IsZero() {
		e.At = time.Now().UTC()
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO audit_log (id, at, actor, session_id, action, target, detail)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, e.ID, e.At, e.Actor, e.SessionID, e.Action, e.Target, jsonb(e.Detail))
	return err
}

// ListAudit implements store.Store.
func (s *Store) ListAudit(ctx context.Context, f store.AuditFilter) ([]store.AuditEntry, error) {
	q := `SELECT id, at, actor, session_id, action, target, detail FROM audit_log WHERE true`
	var args []any
	add := func(cond string, v any) {
		args = append(args, v)
		q += " AND " + strings.ReplaceAll(cond, "?", "$"+strconv.Itoa(len(args)))
	}
	if f.Actor != "" {
		add("actor = ?", f.Actor)
	}
	if f.SessionID != "" {
		add("session_id = ?", f.SessionID)
	}
	switch {
	case strings.HasSuffix(f.Action, "."):
		add("action LIKE ?", strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(f.Action)+"%")
	case f.Action != "":
		add("action = ?", f.Action)
	}
	if f.Target != "" {
		add("target = ?", f.Target)
	}
	if !f.Since.IsZero() {
		add("at >= ?", f.Since)
	}
	if !f.Until.IsZero() {
		add("at <= ?", f.Until)
	}
	if f.Before != "" {
		add("id < ?", f.Before)
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	args = append(args, limit)
	q += " ORDER BY id DESC LIMIT $" + strconv.Itoa(len(args))
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.AuditEntry
	for rows.Next() {
		var (
			e      store.AuditEntry
			detail []byte
		)
		if err := rows.Scan(&e.ID, &e.At, &e.Actor, &e.SessionID, &e.Action, &e.Target, &detail); err != nil {
			return nil, err
		}
		e.Detail = detail
		out = append(out, e)
	}
	return out, rows.Err()
}

const revisionCols = `v.id, v.scope, v.object, v.content, v.author, v.parent_id, v.message, v.created_at,
	EXISTS (SELECT 1 FROM config_active a WHERE a.revision_id = v.id)`

func scanRevision(row pgx.Row) (*store.Revision, error) {
	var (
		r       store.Revision
		content []byte
	)
	if err := row.Scan(&r.ID, &r.Scope, &r.Object, &content, &r.Author, &r.ParentID, &r.Message, &r.CreatedAt, &r.Active); err != nil {
		return nil, notFound(err)
	}
	r.Content = content
	return &r, nil
}

// PutRevision implements store.Store.
func (s *Store) PutRevision(ctx context.Context, r store.Revision, activate bool) (*store.Revision, error) {
	if r.ID == "" {
		r.ID = store.NewID("rev")
	}
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now().UTC()
	}
	if len(r.Content) == 0 {
		r.Content = json.RawMessage("null")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if r.ParentID == "" {
		err := tx.QueryRow(ctx, `SELECT revision_id FROM config_active WHERE scope = $1 AND object = $2`,
			r.Scope, r.Object).Scan(&r.ParentID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO config_revisions (id, scope, object, content, author, parent_id, message, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		r.ID, r.Scope, r.Object, []byte(r.Content), r.Author, r.ParentID, r.Message, r.CreatedAt); err != nil {
		return nil, err
	}
	if activate {
		if err := activateTx(ctx, tx, r.Scope, r.Object, r.ID); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	r.Active = activate
	return &r, nil
}

// activateTx moves the active pointer and announces it. NOTIFY is delivered
// when the transaction commits.
func activateTx(ctx context.Context, tx pgx.Tx, scope, object, id string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO config_active (scope, object, revision_id) VALUES ($1, $2, $3)
		ON CONFLICT (scope, object) DO UPDATE SET revision_id = EXCLUDED.revision_id`, scope, object, id); err != nil {
		return err
	}
	payload, _ := json.Marshal(store.ConfigChange{Scope: scope, Object: object, RevisionID: id})
	_, err := tx.Exec(ctx, `SELECT pg_notify($1, $2)`, configChannel, string(payload))
	return err
}

// ActivateRevision implements store.Store.
func (s *Store) ActivateRevision(ctx context.Context, id string) (*store.Revision, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	r, err := scanRevision(tx.QueryRow(ctx, `SELECT `+revisionCols+` FROM config_revisions v WHERE v.id = $1`, id))
	if err != nil {
		return nil, err
	}
	if err := activateTx(ctx, tx, r.Scope, r.Object, r.ID); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	r.Active = true
	return r, nil
}

// GetRevision implements store.Store.
func (s *Store) GetRevision(ctx context.Context, id string) (*store.Revision, error) {
	return scanRevision(s.pool.QueryRow(ctx, `SELECT `+revisionCols+` FROM config_revisions v WHERE v.id = $1`, id))
}

// ActiveRevision implements store.Store.
func (s *Store) ActiveRevision(ctx context.Context, scope, object string) (*store.Revision, error) {
	return scanRevision(s.pool.QueryRow(ctx, `SELECT `+revisionCols+` FROM config_revisions v
		JOIN config_active a ON a.revision_id = v.id WHERE a.scope = $1 AND a.object = $2`, scope, object))
}

// ActiveRevisions implements store.Store.
func (s *Store) ActiveRevisions(ctx context.Context, scope string) ([]store.Revision, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+revisionCols+` FROM config_revisions v
		JOIN config_active a ON a.revision_id = v.id
		WHERE $1 = '' OR a.scope = $1 ORDER BY a.scope, a.object`, scope)
	if err != nil {
		return nil, err
	}
	return collectRevisions(rows)
}

// ListRevisions implements store.Store.
func (s *Store) ListRevisions(ctx context.Context, scope, object string, limit int) ([]store.Revision, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, `SELECT `+revisionCols+` FROM config_revisions v
		WHERE ($1 = '' OR v.scope = $1) AND ($2 = '' OR v.object = $2) ORDER BY v.id DESC LIMIT $3`, scope, object, limit)
	if err != nil {
		return nil, err
	}
	return collectRevisions(rows)
}

func collectRevisions(rows pgx.Rows) ([]store.Revision, error) {
	defer rows.Close()
	var out []store.Revision
	for rows.Next() {
		r, err := scanRevision(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// WatchConfig implements store.Store. It holds one connection on LISTEN. When
// that connection drops it reconnects and sends a change with Scope "*",
// which tells the receiver to reload everything it may have missed.
func (s *Store) WatchConfig(ctx context.Context) (<-chan store.ConfigChange, error) {
	conn, err := s.listen(ctx)
	if err != nil {
		return nil, err
	}
	ch := make(chan store.ConfigChange, 64)
	go func() {
		defer close(ch)
		for {
			err := s.pump(ctx, conn, ch)
			conn.Release()
			if ctx.Err() != nil {
				return
			}
			s.log.Warn("config watch connection lost, reconnecting", "err", err)
			for {
				select {
				case <-ctx.Done():
					return
				case <-time.After(2 * time.Second):
				}
				if conn, err = s.listen(ctx); err == nil {
					break
				}
			}
			select {
			case ch <- store.ConfigChange{Scope: "*"}:
			case <-ctx.Done():
				conn.Release()
				return
			}
		}
	}()
	return ch, nil
}

func (s *Store) listen(ctx context.Context) (*pgxpool.Conn, error) {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := conn.Exec(ctx, "LISTEN "+configChannel); err != nil {
		conn.Release()
		return nil, err
	}
	return conn, nil
}

func (s *Store) pump(ctx context.Context, conn *pgxpool.Conn, ch chan<- store.ConfigChange) error {
	for {
		n, err := conn.Conn().WaitForNotification(ctx)
		if err != nil {
			return err
		}
		var c store.ConfigChange
		if json.Unmarshal([]byte(n.Payload), &c) != nil {
			continue
		}
		select {
		case ch <- c:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// PutDraft implements store.Store.
func (s *Store) PutDraft(ctx context.Context, d *store.SkillDraft) error {
	now := time.Now().UTC()
	if d.ID == "" {
		d.ID = store.NewID("drf")
		d.Version = 1
		d.CreatedAt, d.UpdatedAt = now, now
		_, err := s.pool.Exec(ctx, `INSERT INTO skill_drafts
			(id, scope, name, base_revision, base_sha, files, author, version, tests, eval_run_id, created_at, updated_at, proposal_id, editors)
			VALUES ($1, $2, $3, $4, $5, $6, $7, 1, $8, $9, $10, $10, $11, $12)`,
			d.ID, d.Scope, d.Name, d.BaseRevision, d.BaseSHA, jsonb(d.Files), d.Author, jsonb(d.Tests), d.EvalRunID, now, d.ProposalID, jsonb(d.Editors))
		return err
	}
	tag, err := s.pool.Exec(ctx, `UPDATE skill_drafts SET name = $2, files = $3, tests = $4, eval_run_id = $5,
			version = version + 1, updated_at = $6, editors = $8
		WHERE id = $1 AND version = $7`,
		d.ID, d.Name, jsonb(d.Files), jsonb(d.Tests), d.EvalRunID, now, d.Version, jsonb(d.Editors))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		if _, err := s.GetDraft(ctx, d.ID); err != nil {
			return err
		}
		return store.ErrConflict
	}
	d.Version++
	d.UpdatedAt = now
	return nil
}

const draftCols = `id, scope, name, base_revision, base_sha, files, author, version, tests, eval_run_id, created_at, updated_at, proposal_id, editors`

func scanDraft(row pgx.Row) (*store.SkillDraft, error) {
	var (
		d                     store.SkillDraft
		files, tests, editors []byte
	)
	if err := row.Scan(&d.ID, &d.Scope, &d.Name, &d.BaseRevision, &d.BaseSHA, &files, &d.Author, &d.Version,
		&tests, &d.EvalRunID, &d.CreatedAt, &d.UpdatedAt, &d.ProposalID, &editors); err != nil {
		return nil, notFound(err)
	}
	unjson(files, &d.Files)
	unjson(tests, &d.Tests)
	unjson(editors, &d.Editors)
	return &d, nil
}

// GetDraft implements store.Store.
func (s *Store) GetDraft(ctx context.Context, id string) (*store.SkillDraft, error) {
	return scanDraft(s.pool.QueryRow(ctx, `SELECT `+draftCols+` FROM skill_drafts WHERE id = $1`, id))
}

// ListDrafts implements store.Store.
func (s *Store) ListDrafts(ctx context.Context, scope string) ([]store.SkillDraft, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+draftCols+` FROM skill_drafts
		WHERE $1 = '' OR scope = $1 ORDER BY updated_at DESC`, scope)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.SkillDraft
	for rows.Next() {
		d, err := scanDraft(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

// DeleteDraft implements store.Store.
func (s *Store) DeleteDraft(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM skill_drafts WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return store.ErrNotFound
	}
	return nil
}

// PutProposal implements store.Store. The partial unique index
// skill_proposals_open is what keeps one open proposal per skill and scope.
func (s *Store) PutProposal(ctx context.Context, p *store.Proposal) error {
	now := time.Now().UTC()
	if p.ID == "" {
		c := *p
		c.ID, c.Version, c.CreatedAt, c.UpdatedAt = store.NewID("prp"), 1, now, now
		_, err := s.pool.Exec(ctx, `INSERT INTO skill_proposals (id, scope, skill, status, version, body, created_at, updated_at)
			VALUES ($1, $2, $3, $4, 1, $5, $6, $6)`, c.ID, c.Scope, c.Skill, c.Status, jsonb(c), now)
		if isUnique(err) {
			return store.ErrConflict
		}
		if err != nil {
			return err
		}
		*p = c
		return nil
	}
	c := *p
	c.Version, c.UpdatedAt = p.Version+1, now
	tag, err := s.pool.Exec(ctx, `UPDATE skill_proposals SET status = $2, body = $3, version = version + 1, updated_at = $4
		WHERE id = $1 AND version = $5`, p.ID, c.Status, jsonb(c), now, p.Version)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		if _, err := s.GetProposal(ctx, p.ID); err != nil {
			return err
		}
		return store.ErrConflict
	}
	*p = c
	return nil
}

// scanProposal reads a proposal: the body, with the columns that are also
// stored on their own taken from the row.
func scanProposal(row pgx.Row) (*store.Proposal, error) {
	var (
		p    store.Proposal
		body []byte
		id   string
	)
	var scope, skill, status string
	var version int
	var created, updated time.Time
	if err := row.Scan(&id, &scope, &skill, &status, &version, &body, &created, &updated); err != nil {
		return nil, notFound(err)
	}
	unjson(body, &p)
	p.ID, p.Scope, p.Skill, p.Status, p.Version, p.CreatedAt, p.UpdatedAt = id, scope, skill, status, version, created, updated
	return &p, nil
}

const proposalCols = `id, scope, skill, status, version, body, created_at, updated_at`

// GetProposal implements store.Store.
func (s *Store) GetProposal(ctx context.Context, id string) (*store.Proposal, error) {
	return scanProposal(s.pool.QueryRow(ctx, `SELECT `+proposalCols+` FROM skill_proposals WHERE id = $1`, id))
}

// ListProposals implements store.Store.
func (s *Store) ListProposals(ctx context.Context, f store.ProposalFilter) ([]store.Proposal, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, `SELECT `+proposalCols+` FROM skill_proposals
		WHERE ($1 = '' OR scope = $1) AND ($2 = '' OR skill = $2)
		  AND (NOT $3 OR status IN ('proposing', 'evaluating', 'ready'))
		ORDER BY id DESC LIMIT $4`, f.Scope, f.Skill, f.Open, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.Proposal
	for rows.Next() {
		p, err := scanProposal(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

// ReplaceSkillIndex implements store.Store.
func (s *Store) ReplaceSkillIndex(ctx context.Context, repo string, entries []store.SkillIndexEntry) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `DELETE FROM skill_index WHERE repo = $1`, repo); err != nil {
		return err
	}
	now := time.Now().UTC()
	for _, e := range entries {
		at := e.UpdatedAt
		if at.IsZero() {
			at = now
		}
		if _, err := tx.Exec(ctx, `INSERT INTO skill_index (repo, name, layer, revision, sha, description, overrides, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			repo, e.Name, e.Layer, e.Revision, e.SHA, e.Description, jsonb(e.Overrides), at); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// ListSkillIndex implements store.Store.
func (s *Store) ListSkillIndex(ctx context.Context, repo string) ([]store.SkillIndexEntry, error) {
	rows, err := s.pool.Query(ctx, `SELECT repo, name, layer, revision, sha, description, overrides, updated_at
		FROM skill_index WHERE repo = $1 ORDER BY name`, repo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.SkillIndexEntry
	for rows.Next() {
		var (
			e  store.SkillIndexEntry
			ov []byte
		)
		if err := rows.Scan(&e.Repo, &e.Name, &e.Layer, &e.Revision, &e.SHA, &e.Description, &ov, &e.UpdatedAt); err != nil {
			return nil, err
		}
		unjson(ov, &e.Overrides)
		out = append(out, e)
	}
	return out, rows.Err()
}

// vectorLiteral writes an embedding in pgvector's text form: [1,2,3].
func vectorLiteral(v []float32) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, f := range v {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(float64(f), 'g', -1, 32))
	}
	b.WriteByte(']')
	return b.String()
}

// memoryColumns are the columns every memory read selects, in scanMemory's
// order.
const memoryColumns = `id, repo, person, topic, skill, source, url, content, created_at,
	kind, server, retired_at, superseded_by, reviewed_at, origins`

// visibleMemory is the rule of who sees a memory, as SQL over two
// parameters: the person asking and whether team memory is left out. It is
// store.Memory.Visible.
func visibleMemory(person, personOnly int) string {
	return fmt.Sprintf(`((person = '' AND NOT $%d) OR (person <> '' AND person = $%d))`, personOnly, person)
}

// searchedMemory is what SearchMemory may return: neither a retired memory
// nor a source note.
const searchedMemory = `(retired_at IS NULL AND kind <> 'source')`

func collectMemories(rows pgx.Rows, withScore bool) ([]store.Memory, error) {
	defer rows.Close()
	var out []store.Memory
	for rows.Next() {
		var (
			m                 store.Memory
			retired, reviewed *time.Time
			origins           []byte
		)
		dest := []any{&m.ID, &m.Repo, &m.Person, &m.Topic, &m.Skill, &m.Source, &m.URL, &m.Content, &m.CreatedAt,
			&m.Kind, &m.Server, &retired, &m.SupersededBy, &reviewed, &origins}
		if withScore {
			dest = append(dest, &m.Score)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		m.RetiredAt, m.ReviewedAt = ts(retired), ts(reviewed)
		unjson(origins, &m.Origins)
		out = append(out, m)
	}
	return out, rows.Err()
}

// AddMemory implements store.Store.
func (s *Store) AddMemory(ctx context.Context, m *store.Memory) error {
	if m.ID == "" {
		m.ID = store.NewID("mem")
	}
	if m.CreatedAt.IsZero() {
		m.CreatedAt = time.Now().UTC()
	}
	err := s.insertMemory(ctx, s.pool, m)
	if isSourceNoteTaken(err) {
		return store.ErrConflict
	}
	return err
}

// execer runs a statement: the pool, or a transaction.
type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// insertMemory writes m as it is through db.
func (s *Store) insertMemory(ctx context.Context, db execer, m *store.Memory) error {
	args := []any{m.ID, m.Repo, m.Person, m.Topic, m.Skill, m.Source, m.URL, m.Content, m.CreatedAt,
		m.Kind, m.Server, tsOrNil(m.RetiredAt), m.SupersededBy, tsOrNil(m.ReviewedAt), jsonb(m.Origins)}
	query := `INSERT INTO memories (` + memoryColumns + `)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)`
	if s.vector && len(m.Embedding) > 0 {
		query = `INSERT INTO memories (` + memoryColumns + `, embedding)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16::vector)`
		args = append(args, vectorLiteral(m.Embedding))
	}
	_, err := db.Exec(ctx, query, args...)
	return err
}

// isSourceNoteTaken reports whether err is memories_source_note refusing a
// row: its scope and server have a live note already.
func isSourceNoteTaken(err error) bool {
	var pgErr *pgconn.PgError
	return isUnique(err) && errors.As(err, &pgErr) && pgErr.ConstraintName == "memories_source_note"
}

// GetMemory implements store.Store.
func (s *Store) GetMemory(ctx context.Context, id string) (*store.Memory, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+memoryColumns+` FROM memories WHERE id = $1`, id)
	if err != nil {
		return nil, err
	}
	list, err := collectMemories(rows, false)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, store.ErrNotFound
	}
	return &list[0], nil
}

// SearchMemory implements store.Store.
func (s *Store) SearchMemory(ctx context.Context, q store.MemoryQuery) ([]store.Memory, error) {
	k := q.K
	if k <= 0 {
		k = 5
	}
	var (
		rows pgx.Rows
		err  error
	)
	switch {
	case s.vector && len(q.Embedding) > 0:
		// Cosine distance; rows embedded with another model (another
		// dimension) are skipped rather than failing the query.
		rows, err = s.pool.Query(ctx, `SELECT `+memoryColumns+`,
				1 - (embedding <=> $2::vector) AS score
			FROM memories
			WHERE (repo = $1 OR (repo = '' AND NOT $7)) AND `+visibleMemory(5, 6)+` AND `+searchedMemory+`
				AND embedding IS NOT NULL AND vector_dims(embedding) = $3
			ORDER BY embedding <=> $2::vector LIMIT $4`,
			q.Repo, vectorLiteral(q.Embedding), len(q.Embedding), k, q.Person, q.PersonOnly, q.Exact)
	case strings.TrimSpace(q.Text) != "":
		// Any query word may match (OR), ranked by how many do.
		rows, err = s.pool.Query(ctx, `WITH query AS (
				SELECT to_tsquery('simple', string_agg(quote_literal(w), ' | ')) AS tsq
				FROM regexp_split_to_table(lower($2), '[^[:alnum:]_]+') AS w WHERE w <> '')
			SELECT `+memoryColumns+`, ts_rank(tsv, query.tsq)::float8 AS score
			FROM memories, query
			WHERE (repo = $1 OR (repo = '' AND NOT $6)) AND `+visibleMemory(4, 5)+` AND `+searchedMemory+`
				AND tsv @@ query.tsq
			ORDER BY score DESC, id DESC LIMIT $3`, q.Repo, q.Text, k, q.Person, q.PersonOnly, q.Exact)
	default:
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return collectMemories(rows, true)
}

// ListMemory implements store.Store.
func (s *Store) ListMemory(ctx context.Context, f store.MemoryFilter) ([]store.Memory, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	// A source filter ending in ":" is a prefix (store.MatchSource).
	source, prefix := f.Source, strings.HasSuffix(f.Source, ":")
	order := `id DESC`
	if f.Order == store.OrderReview {
		order = `reviewed_at ASC NULLS FIRST, id DESC`
	}
	live, retired := true, false
	switch f.Retired {
	case store.RetiredOnly:
		live, retired = false, true
	case store.RetiredAll:
		retired = true
	}
	// A source note is listed only when the filter asks for its kind.
	rows, err := s.pool.Query(ctx, `SELECT `+memoryColumns+` FROM memories
		WHERE (repo = $1 OR ($1 = '' AND NOT $8)) AND `+visibleMemory(2, 3)+`
			AND ($4 = '' OR skill = $4)
			AND ($5 = '' OR (NOT $6 AND source = $5) OR ($6 AND starts_with(source, $5)))
			AND (kind = $9 OR ($9 = '' AND kind <> 'source'))
			AND ($10 = '' OR server = $10)
			AND ((retired_at IS NULL AND $11) OR (retired_at IS NOT NULL AND $12))
			AND (NOT $13 OR reviewed_at IS NULL)
			AND ($14::timestamptz IS NULL OR created_at >= $14)
		ORDER BY `+order+` LIMIT $7`,
		f.Repo, f.Person, f.PersonOnly, f.Skill, source, prefix, limit, f.Exact,
		f.Kind, f.Server, live, retired, f.Unreviewed, tsOrNil(f.Since))
	if err != nil {
		return nil, err
	}
	return collectMemories(rows, false)
}

// RetireMemory implements store.Store.
func (s *Store) RetireMemory(ctx context.Context, id, supersededBy string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE memories SET retired_at = $2, superseded_by = $3
		WHERE id = $1 AND retired_at IS NULL`, id, time.Now().UTC(), supersededBy)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	if err := s.memoryExists(ctx, id); err != nil {
		return err
	}
	return store.ErrConflict
}

// RestoreMemory implements store.Store.
func (s *Store) RestoreMemory(ctx context.Context, id string, retiredAt time.Time, supersededBy string) error {
	var at any // NULL: any time
	if !retiredAt.IsZero() {
		at = retiredAt
	}
	tag, err := s.pool.Exec(ctx, `UPDATE memories SET retired_at = NULL, superseded_by = ''
		WHERE id = $1 AND retired_at IS NOT NULL AND superseded_by = $3
			AND ($2::timestamptz IS NULL OR retired_at = $2::timestamptz)`, id, at, supersededBy)
	switch {
	case isSourceNoteTaken(err):
		return store.ErrConflict
	case err != nil:
		return err
	case tag.RowsAffected() == 1:
		return nil
	}
	if err := s.memoryExists(ctx, id); err != nil {
		return err
	}
	return store.ErrConflict
}

// MarkMemoryReviewed implements store.Store. Rows are locked in ID order (see
// "Lock order" in knowledge.go).
func (s *Store) MarkMemoryReviewed(ctx context.Context, ids []string, at time.Time) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := s.pool.Exec(ctx, `WITH named AS MATERIALIZED (
			SELECT id AS named_id FROM memories WHERE id = ANY($1) ORDER BY id FOR UPDATE)
		UPDATE memories SET reviewed_at = $2 FROM named WHERE id = named_id`, ids, at)
	return err
}

// SetMemoryEmbedding implements store.Store. Without pgvector there is no
// column to keep it in, and only the ID is checked.
func (s *Store) SetMemoryEmbedding(ctx context.Context, id string, v []float32) error {
	if !s.vector {
		return s.memoryExists(ctx, id)
	}
	var vec any
	if len(v) > 0 {
		vec = vectorLiteral(v)
	}
	tag, err := s.pool.Exec(ctx, `UPDATE memories SET embedding = $2::vector WHERE id = $1`, id, vec)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return store.ErrNotFound
	}
	return nil
}

// MemoriesToEmbed implements store.Store.
func (s *Store) MemoriesToEmbed(ctx context.Context, dims, limit int) ([]store.Memory, error) {
	if !s.vector {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT `+memoryColumns+` FROM memories
		WHERE retired_at IS NULL AND kind <> 'source'
			AND (embedding IS NULL OR ($1 > 0 AND vector_dims(embedding) <> $1))
		ORDER BY (embedding IS NULL) DESC, created_at DESC, id DESC LIMIT $2`, dims, limit)
	if err != nil {
		return nil, err
	}
	return collectMemories(rows, false)
}

// memoryExists returns ErrNotFound when no memory has the ID.
func (s *Store) memoryExists(ctx context.Context, id string) error {
	var ok bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM memories WHERE id = $1)`, id).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return store.ErrNotFound
	}
	return nil
}

// DeleteMemory implements store.Store.
func (s *Store) DeleteMemory(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM memories WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return store.ErrNotFound
	}
	return nil
}

const pullRequestColumns = `repo, number, session_id, skill, skills, branch, url, state, human_edited, opened_at, closed_at, updated_at`

func scanPullRequest(row pgx.Row) (*store.PullRequest, error) {
	var (
		pr     store.PullRequest
		skills []byte
		closed *time.Time
	)
	err := row.Scan(&pr.Repo, &pr.Number, &pr.SessionID, &pr.Skill, &skills, &pr.Branch, &pr.URL, &pr.State,
		&pr.HumanEdited, &pr.OpenedAt, &closed, &pr.UpdatedAt)
	if err != nil {
		return nil, notFound(err)
	}
	unjson(skills, &pr.Skills)
	pr.ClosedAt = ts(closed)
	return &pr, nil
}

// RecordPullRequest implements store.Store.
func (s *Store) RecordPullRequest(ctx context.Context, pr store.PullRequest) error {
	if pr.State == "" {
		pr.State = store.PROpen
	}
	now := time.Now().UTC()
	if pr.OpenedAt.IsZero() {
		pr.OpenedAt = now
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO pull_requests (`+pullRequestColumns+`)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12) ON CONFLICT (repo, number) DO NOTHING`,
		pr.Repo, pr.Number, pr.SessionID, pr.Skill, jsonb(pr.Skills), pr.Branch, pr.URL, pr.State, pr.HumanEdited,
		pr.OpenedAt, tsOrNil(pr.ClosedAt), now)
	return err
}

// GetPullRequest implements store.Store.
func (s *Store) GetPullRequest(ctx context.Context, repo string, number int) (*store.PullRequest, error) {
	return scanPullRequest(s.pool.QueryRow(ctx, `SELECT `+pullRequestColumns+` FROM pull_requests
		WHERE repo = $1 AND number = $2`, repo, number))
}

// UpdatePullRequest implements store.Store.
func (s *Store) UpdatePullRequest(ctx context.Context, pr *store.PullRequest) error {
	now := time.Now().UTC()
	tag, err := s.pool.Exec(ctx, `UPDATE pull_requests SET state = $3, human_edited = $4, closed_at = $5, updated_at = $6
		WHERE repo = $1 AND number = $2`, pr.Repo, pr.Number, pr.State, pr.HumanEdited, tsOrNil(pr.ClosedAt), now)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return store.ErrNotFound
	}
	pr.UpdatedAt = now
	return nil
}

// ListPullRequests implements store.Store.
func (s *Store) ListPullRequests(ctx context.Context, f store.PullRequestFilter) ([]store.PullRequest, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 500
	}
	rows, err := s.pool.Query(ctx, `SELECT `+pullRequestColumns+` FROM pull_requests
		WHERE ($1 = '' OR repo = $1) AND ($2::timestamptz IS NULL OR opened_at >= $2::timestamptz)
		ORDER BY opened_at DESC, number DESC LIMIT $3`, f.Repo, tsOrNil(f.Since), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.PullRequest
	for rows.Next() {
		pr, err := scanPullRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *pr)
	}
	return out, rows.Err()
}

// PutEvalRun implements store.Store.
func (s *Store) PutEvalRun(ctx context.Context, r *store.EvalRun) error {
	if r.ID == "" {
		r.ID = store.NewID("evl")
	}
	if r.Started.IsZero() {
		r.Started = time.Now().UTC()
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO eval_runs (id, skill, body, started_at) VALUES ($1, $2, $3, $4)
		ON CONFLICT (id) DO UPDATE SET body = EXCLUDED.body`, r.ID, r.Skill, jsonb(r), r.Started)
	return err
}

// GetEvalRun implements store.Store.
func (s *Store) GetEvalRun(ctx context.Context, id string) (*store.EvalRun, error) {
	var body []byte
	if err := s.pool.QueryRow(ctx, `SELECT body FROM eval_runs WHERE id = $1`, id).Scan(&body); err != nil {
		return nil, notFound(err)
	}
	var r store.EvalRun
	unjson(body, &r)
	return &r, nil
}

// ListEvalRuns implements store.Store.
func (s *Store) ListEvalRuns(ctx context.Context, skill string, limit int) ([]store.EvalRun, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `SELECT body FROM eval_runs WHERE $1 = '' OR skill = $1 ORDER BY id DESC LIMIT $2`, skill, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.EvalRun
	for rows.Next() {
		var body []byte
		if err := rows.Scan(&body); err != nil {
			return nil, err
		}
		var r store.EvalRun
		unjson(body, &r)
		out = append(out, r)
	}
	return out, rows.Err()
}

// UpsertUser implements store.Store.
func (s *Store) UpsertUser(ctx context.Context, u store.User) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO users (subject, email, name, last_seen, created_at)
		VALUES ($1, $2, $3, now(), now())
		ON CONFLICT (subject) DO UPDATE SET email = EXCLUDED.email, name = EXCLUDED.name, last_seen = now()`,
		u.Subject, u.Email, u.Name)
	return err
}

// ListUsers implements store.Store.
func (s *Store) ListUsers(ctx context.Context) ([]store.User, error) {
	rows, err := s.pool.Query(ctx, `SELECT subject, email, name, last_seen, created_at FROM users ORDER BY email`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.User
	for rows.Next() {
		var u store.User
		if err := rows.Scan(&u.Subject, &u.Email, &u.Name, &u.LastSeen, &u.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// PutApproval implements store.Store.
func (s *Store) PutApproval(ctx context.Context, a *store.Approval) error {
	if a.ID == "" {
		a.ID = store.NewID("apr")
	}
	if a.CreatedAt.IsZero() {
		a.CreatedAt = time.Now().UTC()
	}
	if a.Status == "" {
		a.Status = "pending"
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO approvals (id, session_id, status, body, created_at) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (id) DO UPDATE SET body = EXCLUDED.body`, a.ID, a.SessionID, a.Status, jsonb(a), a.CreatedAt)
	return err
}

// GetApproval implements store.Store.
func (s *Store) GetApproval(ctx context.Context, id string) (*store.Approval, error) {
	var (
		body   []byte
		status string
	)
	if err := s.pool.QueryRow(ctx, `SELECT body, status FROM approvals WHERE id = $1`, id).Scan(&body, &status); err != nil {
		return nil, notFound(err)
	}
	var a store.Approval
	unjson(body, &a)
	a.Status = status
	return &a, nil
}

// DecideApproval implements store.Store.
func (s *Store) DecideApproval(ctx context.Context, id, status, by string) (*store.Approval, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var (
		body []byte
		cur  string
	)
	if err := tx.QueryRow(ctx, `SELECT body, status FROM approvals WHERE id = $1 FOR UPDATE`, id).Scan(&body, &cur); err != nil {
		return nil, notFound(err)
	}
	if cur != "pending" {
		return nil, store.ErrConflict
	}
	var a store.Approval
	unjson(body, &a)
	a.Status, a.DecidedBy, a.DecidedAt = status, by, time.Now().UTC()
	if _, err := tx.Exec(ctx, `UPDATE approvals SET status = $2, body = $3 WHERE id = $1`, id, status, jsonb(a)); err != nil {
		return nil, err
	}
	// A decision makes the waiting session runnable again.
	if _, err := tx.Exec(ctx, `UPDATE sessions SET status = 'queued', run_after = now(), updated_at = now()
		WHERE id = $1 AND status = 'waiting'`, a.SessionID); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &a, nil
}

// AddSessionMessage implements store.Store. The session's row is locked
// while its state is checked and the message written, so the message
// cannot land after the worker wrote the session's last status, and two
// messages cannot take the same Seq.
func (s *Store) AddSessionMessage(ctx context.Context, m *store.SessionMessage, max int) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	ses := store.Session{}
	var status string
	if err := tx.QueryRow(ctx, `SELECT status, cancel_requested FROM sessions WHERE id = $1 FOR NO KEY UPDATE`, m.SessionID).
		Scan(&status, &ses.CancelRequested); err != nil {
		return notFound(err)
	}
	ses.Status = store.SessionStatus(status)
	if !ses.TakesMessages() {
		return store.ErrConflict
	}
	var n, last int
	if err := tx.QueryRow(ctx, `SELECT count(*), coalesce(max(seq), 0) FROM session_messages WHERE session_id = $1`, m.SessionID).
		Scan(&n, &last); err != nil {
		return err
	}
	if n >= max {
		return store.ErrLimit
	}
	m.ID, m.Seq, m.Status = store.NewID("msg"), last+1, store.MessagePending
	m.DeliveredTo, m.DeliveredAt = "", time.Time{}
	m.CreatedAt = time.Now().UTC()
	var dedupe any
	if m.DedupeKey != "" {
		dedupe = m.DedupeKey
	}
	if _, err := tx.Exec(ctx, `INSERT INTO session_messages (id, session_id, seq, status, dedupe_key, body, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, m.ID, m.SessionID, m.Seq, m.Status, dedupe, jsonb(m), m.CreatedAt); err != nil {
		if isUnique(err) {
			return store.ErrDuplicate
		}
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) sessionMessages(ctx context.Context, sessionID string, pendingOnly bool) ([]store.SessionMessage, error) {
	q := `SELECT seq, status, delivered_to, body, delivered_at FROM session_messages WHERE session_id = $1`
	if pendingOnly {
		q += ` AND status = 'pending'`
	}
	rows, err := s.pool.Query(ctx, q+` ORDER BY seq`, sessionID)
	if err != nil {
		return nil, err
	}
	return collectSessionMessages(rows)
}

func collectSessionMessages(rows pgx.Rows) ([]store.SessionMessage, error) {
	defer rows.Close()
	var out []store.SessionMessage
	for rows.Next() {
		m, err := scanSessionMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *m)
	}
	return out, rows.Err()
}

// ListSessionMessagesOf implements store.Store.
func (s *Store) ListSessionMessagesOf(ctx context.Context, sessionIDs []string) ([]store.SessionMessage, error) {
	if len(sessionIDs) > store.MaxMessageSessions {
		return nil, fmt.Errorf("%w: messages of %d sessions asked for, at most %d", store.ErrTooManySessions, len(sessionIDs), store.MaxMessageSessions)
	}
	if len(sessionIDs) == 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT seq, status, delivered_to, body, delivered_at FROM session_messages
		WHERE session_id = ANY($1) ORDER BY session_id, seq`, sessionIDs)
	if err != nil {
		return nil, err
	}
	return collectSessionMessages(rows)
}

func scanSessionMessage(row pgx.Row) (*store.SessionMessage, error) {
	var (
		m           store.SessionMessage
		seq         int
		status, to  string
		body        []byte
		deliveredAt *time.Time
	)
	if err := row.Scan(&seq, &status, &to, &body, &deliveredAt); err != nil {
		return nil, err
	}
	unjson(body, &m)
	m.Seq, m.Status, m.DeliveredTo, m.DeliveredAt = seq, status, to, ts(deliveredAt)
	return &m, nil
}

// ListSessionMessages implements store.Store.
func (s *Store) ListSessionMessages(ctx context.Context, sessionID string) ([]store.SessionMessage, error) {
	return s.sessionMessages(ctx, sessionID, false)
}

// UndeliveredMessages implements store.Store.
func (s *Store) UndeliveredMessages(ctx context.Context, sessionID string) ([]store.SessionMessage, error) {
	return s.sessionMessages(ctx, sessionID, true)
}

// MarkSessionMessages implements store.Store. The update only matches
// pending rows, so of two concurrent calls each message goes to one.
func (s *Store) MarkSessionMessages(ctx context.Context, sessionID string, ids []string, status, to string) ([]store.SessionMessage, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if status != store.MessageDelivered {
		to = ""
	}
	rows, err := s.pool.Query(ctx, `UPDATE session_messages SET status = $3, delivered_to = $4,
			delivered_at = CASE WHEN $3 = 'delivered' THEN now() END
		WHERE session_id = $1 AND id = ANY($2) AND status = 'pending'
		RETURNING seq, status, delivered_to, body, delivered_at`, sessionID, ids, status, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.SessionMessage
	for rows.Next() {
		m, err := scanSessionMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out, nil
}

// GetScheduleState implements store.Store.
func (s *Store) GetScheduleState(ctx context.Context, key string) (*store.ScheduleState, error) {
	var (
		st      store.ScheduleState
		lastRun *time.Time
	)
	if err := s.pool.QueryRow(ctx, `SELECT key, last_run, last_session FROM schedule_state WHERE key = $1`, key).
		Scan(&st.Key, &lastRun, &st.LastSession); err != nil {
		return nil, notFound(err)
	}
	st.LastRun = ts(lastRun)
	return &st, nil
}

// PutScheduleState implements store.Store.
func (s *Store) PutScheduleState(ctx context.Context, st store.ScheduleState) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO schedule_state (key, last_run, last_session) VALUES ($1, $2, $3)
		ON CONFLICT (key) DO UPDATE SET last_run = EXCLUDED.last_run, last_session = EXCLUDED.last_session`,
		st.Key, tsOrNil(st.LastRun), st.LastSession)
	return err
}

// TryLead implements store.Store with a session-level advisory lock held on
// a dedicated connection. If that connection dies Postgres frees the lock,
// so two replicas never lead at once for longer than a failed tick.
//
// The leader calls the store while it holds that connection, so a lead takes
// one of the holders' places first; when none is free this process is not
// the leader this time, as when another replica leads.
func (s *Store) TryLead(ctx context.Context, name string) (func(), bool, error) {
	unhold, ok := s.tryHold()
	if !ok {
		return nil, false, nil
	}
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		unhold()
		return nil, false, err
	}
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtext($1))`, "kojo_lead_"+name).Scan(&ok); err != nil {
		conn.Release()
		unhold()
		return nil, false, err
	}
	if !ok {
		conn.Release()
		unhold()
		return nil, false, nil
	}
	return func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock(hashtext($1))`, "kojo_lead_"+name)
		conn.Release()
		unhold()
	}, true, nil
}
