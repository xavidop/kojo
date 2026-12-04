package memory

import (
	"context"
	"time"

	"github.com/xavidop/kojo/internal/store"
)

// CreateCampaign implements store.Store.
func (s *Store) CreateCampaign(_ context.Context, c *store.Campaign) error {
	now := s.clock()
	s.campMu.Lock()
	defer s.campMu.Unlock()
	if c.ID == "" {
		c.ID = store.NewID("cmp")
	}
	if c.CreatedAt.IsZero() {
		c.CreatedAt = now
	}
	c.UpdatedAt = now
	if s.campaigns == nil {
		s.campaigns = map[string]*store.Campaign{}
	}
	if _, ok := s.campaigns[c.ID]; ok {
		return store.ErrConflict
	}
	cp := clone(*c)
	s.campaigns[c.ID] = &cp
	s.campOrder = append(s.campOrder, c.ID)
	return nil
}

// GetCampaign implements store.Store.
func (s *Store) GetCampaign(_ context.Context, id string) (*store.Campaign, error) {
	s.campMu.Lock()
	defer s.campMu.Unlock()
	c, ok := s.campaigns[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	out := clone(*c)
	return &out, nil
}

// ListCampaigns implements store.Store.
func (s *Store) ListCampaigns(_ context.Context, f store.CampaignFilter) ([]store.Campaign, error) {
	s.campMu.Lock()
	defer s.campMu.Unlock()
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	var out []store.Campaign
	for i := len(s.campOrder) - 1; i >= 0 && len(out) < limit; i-- {
		c := s.campaigns[s.campOrder[i]]
		if f.Status == "" || c.Status == f.Status {
			out = append(out, clone(*c))
		}
	}
	return out, nil
}

// UpdateCampaign implements store.Store. The campaigns' own mutex is held
// while fn runs, so fn may call the rest of the store (but not the
// campaign methods).
func (s *Store) UpdateCampaign(_ context.Context, id string, fn func(*store.Campaign) error) (*store.Campaign, error) {
	s.campMu.Lock()
	defer s.campMu.Unlock()
	cur, ok := s.campaigns[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	c := clone(*cur)
	if err := fn(&c); err != nil {
		return nil, err
	}
	c.ID, c.CreatedAt, c.UpdatedAt = cur.ID, cur.CreatedAt, s.clock()
	saved := clone(c)
	s.campaigns[id] = &saved
	return &c, nil
}

// clock reads the store's clock, which SetClock may replace.
func (s *Store) clock() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.now()
}
