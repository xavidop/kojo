package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/xavidop/kojo/internal/store"
)

// CreateCampaign implements store.Store.
func (s *Store) CreateCampaign(ctx context.Context, c *store.Campaign) error {
	now := time.Now().UTC()
	if c.ID == "" {
		c.ID = store.NewID("cmp")
	}
	if c.CreatedAt.IsZero() {
		c.CreatedAt = now
	}
	c.UpdatedAt = now
	tag, err := s.pool.Exec(ctx, `INSERT INTO campaigns (id, status, body, created_at) VALUES ($1, $2, $3, $4)
		ON CONFLICT (id) DO NOTHING`, c.ID, c.Status, jsonb(c), c.CreatedAt)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return store.ErrConflict
	}
	return nil
}

// GetCampaign implements store.Store.
func (s *Store) GetCampaign(ctx context.Context, id string) (*store.Campaign, error) {
	var body []byte
	if err := s.pool.QueryRow(ctx, `SELECT body FROM campaigns WHERE id = $1`, id).Scan(&body); err != nil {
		return nil, notFound(err)
	}
	var c store.Campaign
	unjson(body, &c)
	return &c, nil
}

// ListCampaigns implements store.Store.
func (s *Store) ListCampaigns(ctx context.Context, f store.CampaignFilter) ([]store.Campaign, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `SELECT body FROM campaigns WHERE ($1 = '' OR status = $1) AND ($2 = '' OR id < $2)
		ORDER BY id DESC LIMIT $3`, f.Status, f.Before, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.Campaign
	for rows.Next() {
		var body []byte
		if err := rows.Scan(&body); err != nil {
			return nil, err
		}
		var c store.Campaign
		unjson(body, &c)
		out = append(out, c)
	}
	return out, rows.Err()
}

// UpdateCampaign implements store.Store. The campaign's row stays locked
// (SELECT … FOR UPDATE) from the read to the commit, so an update on
// another replica waits for this one and reads what it wrote.
//
// fn's own store calls take other connections of the pool, while the
// update holds one for its transaction. Two things keep the pool from
// running dry: an update of this process waits for another of the same
// campaign before it takes a connection (campaignLocks), so at most one
// per campaign holds a connection while waiting for the row lock; and an
// update takes one of the holders' places before its connection (holders:
// the pool's size minus the config watcher's connection and one kept free),
// so fn always gets a connection in the end. That is why fn must not update
// a campaign, nor a login: it would wait for a second place, and at the
// smallest pool there is one, so it would wait until ctx ends.
func (s *Store) UpdateCampaign(ctx context.Context, id string, fn func(*store.Campaign) error) (*store.Campaign, error) {
	unlock, err := s.campaignLocks.Lock(ctx, id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return s.updateCampaign(ctx, id, false, fn)
}

// TryUpdateCampaign implements store.Store: UpdateCampaign with SKIP
// LOCKED on the row. When none of the holders' places is free it answers
// as for a held row.
func (s *Store) TryUpdateCampaign(ctx context.Context, id string, fn func(*store.Campaign) error) (*store.Campaign, error) {
	unlock, ok := s.campaignLocks.TryLock(id)
	if !ok {
		if _, err := s.GetCampaign(ctx, id); err != nil {
			return nil, err
		}
		return nil, store.ErrLocked
	}
	defer unlock()
	return s.updateCampaign(ctx, id, true, fn)
}

func (s *Store) updateCampaign(ctx context.Context, id string, skipLocked bool, fn func(*store.Campaign) error) (*store.Campaign, error) {
	var unhold func()
	if skipLocked {
		var ok bool
		if unhold, ok = s.tryHold(); !ok {
			if _, err := s.GetCampaign(ctx, id); err != nil {
				return nil, err
			}
			return nil, store.ErrLocked
		}
	} else {
		var err error
		if unhold, err = s.hold(ctx); err != nil {
			return nil, err
		}
	}
	defer unhold()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	query := `SELECT body FROM campaigns WHERE id = $1 FOR UPDATE`
	if skipLocked {
		query += ` SKIP LOCKED`
	}
	var body []byte
	if err := tx.QueryRow(ctx, query, id).Scan(&body); err != nil {
		if skipLocked && errors.Is(err, pgx.ErrNoRows) {
			// Locked by another replica, or not there at all.
			if _, err := s.GetCampaign(ctx, id); err != nil {
				return nil, err
			}
			return nil, store.ErrLocked
		}
		return nil, notFound(err)
	}
	var c store.Campaign
	unjson(body, &c)
	created := c.CreatedAt
	if err := fn(&c); err != nil {
		return nil, err
	}
	c.ID, c.CreatedAt, c.UpdatedAt = id, created, time.Now().UTC()
	if _, err := tx.Exec(ctx, `UPDATE campaigns SET status = $2, body = $3 WHERE id = $1`, id, c.Status, jsonb(c)); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &c, nil
}
