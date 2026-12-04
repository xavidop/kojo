package postgres

import (
	"context"
	"time"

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
	rows, err := s.pool.Query(ctx, `SELECT body FROM campaigns WHERE $1 = '' OR status = $1 ORDER BY id DESC LIMIT $2`,
		f.Status, limit)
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
// fn's own store calls take other connections of the pool. Were several
// updates of this process to wait for the row lock, each holding a
// connection, they could take the whole pool and leave none for the update
// holding the lock: so a process runs its campaign updates one at a time,
// and those waiting for their turn hold no connection.
func (s *Store) UpdateCampaign(ctx context.Context, id string, fn func(*store.Campaign) error) (*store.Campaign, error) {
	s.campaignMu.Lock()
	defer s.campaignMu.Unlock()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var body []byte
	if err := tx.QueryRow(ctx, `SELECT body FROM campaigns WHERE id = $1 FOR UPDATE`, id).Scan(&body); err != nil {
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
