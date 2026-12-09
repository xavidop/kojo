package postgres

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/xavidop/kojo/internal/store"
)

// A flag's repository, skill, status and time are columns; the body holds
// the whole store.Flag, the columns win when it is read.
const flagCols = `id, repo, skill, status, created_at, body`

// Lock order. Every writer that changes more than one row of memories or of
// knowledge_flags locks them in ID order before it changes them, and
// ApplyCuration takes its proposal's row, then its memories, then its flags.
// Two writers that need the same rows then wait for each other instead of
// each holding a row the other wants (40P01). An UPDATE alone locks rows in
// the order its plan visits them, which is not the IDs' order for a
// sequential scan or an approval's list, so the rows are locked first by a
// SELECT … ORDER BY id FOR UPDATE: in a CTE for a writer of one statement
// (the CTE names its column so that the UPDATE's columns stay unambiguous),
// and by lockInOrder in a transaction.

// lockInOrder locks the rows of table that ids names, in ID order.
func lockInOrder(ctx context.Context, tx pgx.Tx, table string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `SELECT 1 FROM `+table+` WHERE id = ANY($1) ORDER BY id FOR UPDATE`, ids)
	return err
}

func scanFlag(row pgx.Row) (*store.Flag, error) {
	var (
		f                       store.Flag
		id, repo, skill, status string
		created                 time.Time
		body                    []byte
	)
	if err := row.Scan(&id, &repo, &skill, &status, &created, &body); err != nil {
		return nil, notFound(err)
	}
	unjson(body, &f)
	f.ID, f.Repo, f.Skill, f.Status, f.CreatedAt = id, repo, skill, status, created
	return &f, nil
}

func collectFlags(rows pgx.Rows) ([]store.Flag, error) {
	defer rows.Close()
	var out []store.Flag
	for rows.Next() {
		f, err := scanFlag(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *f)
	}
	return out, rows.Err()
}

// decision is what deciding a flag writes over its body: the fields the
// memory store's decideFlag sets.
func decision(status, by, usedBy, reason string, at time.Time) any {
	patch := map[string]any{"status": status, "decided_at": at}
	if status == store.FlagDismissed {
		patch["dismissed_by"] = by
	}
	if usedBy != "" {
		patch["used_by"] = usedBy
	}
	if reason != "" {
		patch["reason"] = reason
	}
	return jsonb(patch)
}

// AddFlag implements store.Store.
func (s *Store) AddFlag(ctx context.Context, f *store.Flag) error {
	c := *f
	if c.ID == "" {
		c.ID = store.NewID("flag")
	}
	if c.CreatedAt.IsZero() {
		c.CreatedAt = time.Now().UTC()
	}
	if c.Status == "" {
		c.Status = store.FlagOpen
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO knowledge_flags (id, repo, skill, status, created_at, body)
		VALUES ($1, $2, $3, $4, $5, $6)`, c.ID, c.Repo, c.Skill, c.Status, c.CreatedAt, jsonb(c))
	if isUnique(err) {
		return store.ErrConflict
	}
	if err != nil {
		return err
	}
	*f = c
	return nil
}

// GetFlag implements store.Store.
func (s *Store) GetFlag(ctx context.Context, id string) (*store.Flag, error) {
	return scanFlag(s.pool.QueryRow(ctx, `SELECT `+flagCols+` FROM knowledge_flags WHERE id = $1`, id))
}

// ListFlags implements store.Store.
func (s *Store) ListFlags(ctx context.Context, f store.FlagFilter) ([]store.Flag, error) {
	q := `SELECT ` + flagCols + ` FROM knowledge_flags WHERE true`
	var args []any
	add := func(cond string, v any) {
		args = append(args, v)
		q += " AND " + strings.ReplaceAll(cond, "?", "$"+strconv.Itoa(len(args)))
	}
	for _, c := range []struct{ cond, v string }{
		{"body->>'scope' = ?", f.Scope},
		{"repo = ?", f.Repo},
		{"skill = ?", f.Skill},
		{"status = ?", f.Status},
		{"body->>'about' = ?", f.About},
		{"coalesce(body->>'about', '') <> ?", f.NotAbout},
		{"body->>'session_id' = ?", f.SessionID},
		{"id < ?", f.Before},
	} {
		if c.v != "" {
			add(c.cond, c.v)
		}
	}
	if f.Unread {
		q += " AND coalesce(body->>'read_by', '') = ''"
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
	return collectFlags(rows)
}

// DecideFlags implements store.Store. The update only matches open rows, so
// of two concurrent calls each flag goes to one. Rows are locked in ID order
// (see "Lock order").
func (s *Store) DecideFlags(ctx context.Context, ids []string, status, by, usedBy, reason string) ([]store.Flag, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `WITH named AS MATERIALIZED (
			SELECT id AS named_id FROM knowledge_flags WHERE id = ANY($1) AND status = 'open' ORDER BY id FOR UPDATE)
		UPDATE knowledge_flags SET status = $2, body = body || $3::jsonb
		FROM named WHERE id = named_id AND status = 'open' RETURNING `+flagCols,
		ids, status, decision(status, by, usedBy, reason, time.Now().UTC()))
	if err != nil {
		return nil, err
	}
	out, err := collectFlags(rows)
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	return out, nil
}

// MarkFlagsRead implements store.Store. Rows are locked in ID order (see
// "Lock order").
func (s *Store) MarkFlagsRead(ctx context.Context, ids []string, curationID string) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := s.pool.Exec(ctx, `WITH unread AS MATERIALIZED (
			SELECT id AS unread_id FROM knowledge_flags WHERE id = ANY($1) AND coalesce(body->>'read_by', '') = ''
			ORDER BY id FOR UPDATE)
		UPDATE knowledge_flags SET body = jsonb_set(body, '{read_by}', to_jsonb($2::text))
		FROM unread WHERE id = unread_id AND coalesce(body->>'read_by', '') = ''`, ids, curationID)
	return err
}

// ExpireFlags implements store.Store. Rows are locked in ID order (see "Lock
// order").
func (s *Store) ExpireFlags(ctx context.Context, before time.Time) (int, error) {
	tag, err := s.pool.Exec(ctx, `WITH due AS MATERIALIZED (
			SELECT id AS due_id FROM knowledge_flags WHERE status = 'open' AND created_at < $1 ORDER BY id FOR UPDATE)
		UPDATE knowledge_flags SET status = 'expired', body = body || $2::jsonb
		FROM due WHERE id = due_id AND status = 'open'`, before, decision(store.FlagExpired, "", "", "", time.Now().UTC()))
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// A curator's proposal's scope, status, version and times are columns; the
// body holds the whole store.Curation, the columns win when it is read.
const curationCols = `id, scope, status, version, body, created_at, updated_at`

func scanCuration(row pgx.Row) (*store.Curation, error) {
	var (
		c                 store.Curation
		id, scope, status string
		version           int
		body              []byte
		created, updated  time.Time
	)
	if err := row.Scan(&id, &scope, &status, &version, &body, &created, &updated); err != nil {
		return nil, notFound(err)
	}
	unjson(body, &c)
	c.ID, c.Scope, c.Status, c.Version, c.CreatedAt, c.UpdatedAt = id, scope, status, version, created, updated
	return &c, nil
}

// PutCuration implements store.Store. The partial unique index
// knowledge_proposals_open is what keeps one open proposal per scope.
func (s *Store) PutCuration(ctx context.Context, c *store.Curation) error {
	now := time.Now().UTC()
	n := *c
	if c.ID == "" {
		n.ID, n.Version, n.CreatedAt, n.UpdatedAt = store.NewID("cur"), 1, now, now
		_, err := s.pool.Exec(ctx, `INSERT INTO knowledge_proposals (id, scope, status, version, body, created_at, updated_at)
			VALUES ($1, $2, $3, 1, $4, $5, $5)`, n.ID, n.Scope, n.Status, jsonb(n), now)
		if isUnique(err) {
			return store.ErrConflict
		}
		if err != nil {
			return err
		}
		*c = n
		return nil
	}
	n.Version, n.UpdatedAt = c.Version+1, now
	err := s.pool.QueryRow(ctx, `UPDATE knowledge_proposals SET status = $2, body = $3, version = version + 1, updated_at = $4
		WHERE id = $1 AND version = $5 RETURNING scope, created_at`, c.ID, n.Status, jsonb(n), now, c.Version).
		Scan(&n.Scope, &n.CreatedAt)
	switch {
	case isUnique(err):
		return store.ErrConflict
	case errors.Is(err, pgx.ErrNoRows):
		if _, err := s.GetCuration(ctx, c.ID); err != nil {
			return err
		}
		return store.ErrConflict
	case err != nil:
		return err
	}
	*c = n
	return nil
}

// GetCuration implements store.Store.
func (s *Store) GetCuration(ctx context.Context, id string) (*store.Curation, error) {
	return scanCuration(s.pool.QueryRow(ctx, `SELECT `+curationCols+` FROM knowledge_proposals WHERE id = $1`, id))
}

// ListCurations implements store.Store.
func (s *Store) ListCurations(ctx context.Context, f store.CurationFilter) ([]store.Curation, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `SELECT `+curationCols+` FROM knowledge_proposals
		WHERE ($1 = '' OR scope = $1) AND ($2 = '' OR status = $2)
		  AND (NOT $3 OR status IN ('proposing', 'ready', 'approved'))
		ORDER BY id DESC LIMIT $4`, f.Scope, f.Status, f.Open, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.Curation
	for rows.Next() {
		c, err := scanCuration(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// ApplyCuration implements store.Store: one transaction, which locks the
// proposal's row first, so two decisions on one proposal are made one after
// the other and the second finds the version moved.
func (s *Store) ApplyCuration(ctx context.Context, a store.CurationApply) (*store.Curation, error) {
	at := a.At
	if at.IsZero() {
		at = time.Now().UTC()
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	c, err := scanCuration(tx.QueryRow(ctx, `SELECT `+curationCols+` FROM knowledge_proposals WHERE id = $1 FOR UPDATE`, a.ID))
	if err != nil {
		return nil, err
	}
	if c.Version != a.Version {
		return nil, store.ErrConflict
	}
	dismissedBy, reasons, err := a.Dismissals(c)
	if err != nil {
		return nil, err
	}
	// The proposal's row, then its memories, then its flags, each in ID
	// order (see "Lock order").
	memories := slices.Clone(a.Reviewed)
	for _, r := range a.Retire {
		memories = append(memories, r.ID)
	}
	if err := lockInOrder(ctx, tx, "memories", memories); err != nil {
		return nil, err
	}
	if err := lockInOrder(ctx, tx, "knowledge_flags", slices.Concat(a.FlagsUsed, a.FlagsDismissed)); err != nil {
		return nil, err
	}
	// Retire before adding: a note that replaces its scope's live note is
	// added once the old one is retired, or memories_source_note refuses it.
	for _, r := range a.Retire {
		tag, err := tx.Exec(ctx, `UPDATE memories SET retired_at = $2, superseded_by = $3
			WHERE id = $1 AND retired_at IS NULL`, r.ID, at, r.SupersededBy)
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() == 0 {
			return nil, store.ErrConflict // missing, or retired already
		}
	}
	for _, m := range a.Add {
		if m.ID == "" {
			m.ID = store.NewID("mem")
		}
		if m.CreatedAt.IsZero() {
			m.CreatedAt = at
		}
		m.ReviewedAt = at
		if err := s.insertMemory(ctx, tx, &m); err != nil {
			if isUnique(err) {
				return nil, store.ErrConflict
			}
			return nil, err
		}
	}
	if len(a.Reviewed) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE memories SET reviewed_at = $2 WHERE id = ANY($1)`, a.Reviewed, at); err != nil {
			return nil, err
		}
	}
	if len(a.FlagsUsed) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE knowledge_flags SET status = 'used', body = body || $2::jsonb
			WHERE id = ANY($1) AND status = 'open'`, a.FlagsUsed, decision(store.FlagUsed, "", a.ID, "", at)); err != nil {
			return nil, err
		}
	}
	for _, id := range a.FlagsDismissed {
		patch := decision(store.FlagDismissed, dismissedBy, "", reasons[id], at)
		if _, err := tx.Exec(ctx, `UPDATE knowledge_flags SET status = 'dismissed', body = body || $2::jsonb
			WHERE id = $1 AND status = 'open'`, id, patch); err != nil {
			return nil, err
		}
	}

	// A decision ends the claim of the approval at work.
	c.Status, c.Approving = a.Status, nil
	if a.Operations != nil {
		c.Operations = a.Operations
	}
	if a.PullRequest != nil {
		pr := *a.PullRequest
		c.PullRequest = &pr
	}
	if a.DecidedBy != "" {
		c.DecidedBy = a.DecidedBy
	}
	if !store.CurationOpen(a.Status) {
		c.ClosedAt = at
	}
	c.Version++
	c.UpdatedAt = time.Now().UTC()
	if _, err := tx.Exec(ctx, `UPDATE knowledge_proposals SET status = $2, body = $3, version = $4, updated_at = $5
		WHERE id = $1`, c.ID, c.Status, jsonb(c), c.Version, c.UpdatedAt); err != nil {
		if isUnique(err) {
			return nil, store.ErrConflict
		}
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return c, nil
}
