package memory

import (
	"context"
	"sort"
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
	for _, c := range s.campaigns {
		if (f.Status == "" || c.Status == f.Status) && (f.Before == "" || c.ID < f.Before) {
			out = append(out, clone(*c))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// UpdateCampaign implements store.Store. Each campaign has a lock of its
// own, held while fn runs; campMu is not, so fn may call the rest of the
// store and read campaigns. As store.Store says, fn must not update a
// campaign: this store would let it update another, Postgres would not.
func (s *Store) UpdateCampaign(ctx context.Context, id string, fn func(*store.Campaign) error) (*store.Campaign, error) {
	unlock, err := s.campLocks.Lock(ctx, id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return s.updateCampaign(id, fn)
}

// TryUpdateCampaign implements store.Store.
func (s *Store) TryUpdateCampaign(ctx context.Context, id string, fn func(*store.Campaign) error) (*store.Campaign, error) {
	unlock, ok := s.campLocks.TryLock(id)
	if !ok {
		if _, err := s.GetCampaign(ctx, id); err != nil {
			return nil, err
		}
		return nil, store.ErrLocked
	}
	defer unlock()
	return s.updateCampaign(id, fn)
}

// updateCampaign runs fn on a copy of the campaign and saves it. The
// caller holds the campaign's lock.
func (s *Store) updateCampaign(id string, fn func(*store.Campaign) error) (*store.Campaign, error) {
	s.campMu.Lock()
	cur, ok := s.campaigns[id]
	if !ok {
		s.campMu.Unlock()
		return nil, store.ErrNotFound
	}
	c := clone(*cur)
	s.campMu.Unlock()
	if err := fn(&c); err != nil {
		return nil, err
	}
	c.ID, c.CreatedAt, c.UpdatedAt = cur.ID, cur.CreatedAt, s.clock()
	saved := clone(c)
	s.campMu.Lock()
	s.campaigns[id] = &saved
	s.campMu.Unlock()
	return &c, nil
}

// clock reads the store's clock, which SetClock may replace.
func (s *Store) clock() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.now()
}
