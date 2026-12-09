package memory

import (
	"context"
	"sort"
	"time"

	"github.com/xavidop/kojo/internal/store"
)

// AddFlag implements store.Store.
func (s *Store) AddFlag(_ context.Context, f *store.Flag) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f.ID == "" {
		f.ID = store.NewID("flag")
	} else if _, taken := s.flags[f.ID]; taken {
		return store.ErrConflict
	}
	if f.CreatedAt.IsZero() {
		f.CreatedAt = s.now().UTC()
	}
	if f.Status == "" {
		f.Status = store.FlagOpen
	}
	c := clone(*f)
	s.flags[f.ID] = &c
	return nil
}

// GetFlag implements store.Store.
func (s *Store) GetFlag(_ context.Context, id string) (*store.Flag, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.flags[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	out := clone(*f)
	return &out, nil
}

// flagListed reports whether ListFlags lists f for the filter, leaving
// Limit aside.
func flagListed(f *store.Flag, by store.FlagFilter) bool {
	switch {
	case by.Scope != "" && f.Scope != by.Scope,
		by.Repo != "" && f.Repo != by.Repo,
		by.Skill != "" && f.Skill != by.Skill,
		by.Status != "" && f.Status != by.Status,
		by.About != "" && f.About != by.About,
		by.NotAbout != "" && f.About == by.NotAbout,
		by.SessionID != "" && f.SessionID != by.SessionID,
		by.Unread && f.ReadBy != "",
		by.Before != "" && f.ID >= by.Before:
		return false
	}
	return true
}

// newestFlagsFirst sorts flags by ID, newest first, as Postgres lists them.
func newestFlagsFirst(list []store.Flag) {
	sort.Slice(list, func(i, j int) bool { return list[i].ID > list[j].ID })
}

// ListFlags implements store.Store.
func (s *Store) ListFlags(_ context.Context, by store.FlagFilter) ([]store.Flag, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	limit := by.Limit
	if limit <= 0 {
		limit = 100
	}
	var out []store.Flag
	for _, f := range s.flags {
		if flagListed(f, by) {
			out = append(out, clone(*f))
		}
	}
	newestFlagsFirst(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// decideFlag moves f to status at the time at: the Postgres store writes the
// same fields (decision in postgres/knowledge.go).
func decideFlag(f *store.Flag, status, by, usedBy, reason string, at time.Time) {
	f.Status, f.DecidedAt = status, at
	if status == store.FlagDismissed {
		f.DismissedBy = by
	}
	if usedBy != "" {
		f.UsedBy = usedBy
	}
	if reason != "" {
		f.Reason = reason
	}
}

// DecideFlags implements store.Store.
func (s *Store) DecideFlags(_ context.Context, ids []string, status, by, usedBy, reason string) ([]store.Flag, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().UTC()
	var out []store.Flag
	for _, id := range ids {
		f, ok := s.flags[id]
		if !ok || f.Status != store.FlagOpen {
			continue
		}
		decideFlag(f, status, by, usedBy, reason, now)
		out = append(out, clone(*f))
	}
	newestFlagsFirst(out)
	return out, nil
}

// MarkFlagsRead implements store.Store.
func (s *Store) MarkFlagsRead(_ context.Context, ids []string, curationID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		if f, ok := s.flags[id]; ok && f.ReadBy == "" {
			f.ReadBy = curationID
		}
	}
	return nil
}

// ExpireFlags implements store.Store.
func (s *Store) ExpireFlags(_ context.Context, before time.Time) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().UTC()
	n := 0
	for _, f := range s.flags {
		if f.Status == store.FlagOpen && f.CreatedAt.Before(before) {
			decideFlag(f, store.FlagExpired, "", "", "", now)
			n++
		}
	}
	return n, nil
}

// openCurationBeside reports whether scope has an open curation other than
// id: the unique index knowledge_proposals_open of the Postgres store.
func (s *Store) openCurationBeside(scope, id string) bool {
	for _, c := range s.curations {
		if c.ID != id && c.Scope == scope && store.CurationOpen(c.Status) {
			return true
		}
	}
	return false
}

// PutCuration implements store.Store.
func (s *Store) PutCuration(_ context.Context, c *store.Curation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().UTC()
	if c.ID == "" {
		if store.CurationOpen(c.Status) && s.openCurationBeside(c.Scope, "") {
			return store.ErrConflict
		}
		c.ID, c.Version, c.CreatedAt, c.UpdatedAt = store.NewID("cur"), 1, now, now
		stored := clone(*c)
		s.curations[c.ID] = &stored
		return nil
	}
	old, ok := s.curations[c.ID]
	switch {
	case !ok:
		return store.ErrNotFound
	case old.Version != c.Version:
		return store.ErrConflict
	case store.CurationOpen(c.Status) && s.openCurationBeside(old.Scope, c.ID):
		return store.ErrConflict
	}
	c.Version++
	c.Scope, c.CreatedAt, c.UpdatedAt = old.Scope, old.CreatedAt, now
	stored := clone(*c)
	s.curations[c.ID] = &stored
	return nil
}

// GetCuration implements store.Store.
func (s *Store) GetCuration(_ context.Context, id string) (*store.Curation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.curations[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	out := clone(*c)
	return &out, nil
}

// ListCurations implements store.Store.
func (s *Store) ListCurations(_ context.Context, f store.CurationFilter) ([]store.Curation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	var out []store.Curation
	for _, c := range s.curations {
		if (f.Scope != "" && c.Scope != f.Scope) || (f.Status != "" && c.Status != f.Status) ||
			(f.Open && !store.CurationOpen(c.Status)) {
			continue
		}
		out = append(out, clone(*c))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ApplyCuration implements store.Store. Every check is made before the first
// write, under the store's mutex, so a conflict changes nothing.
func (s *Store) ApplyCuration(_ context.Context, a store.CurationApply) (*store.Curation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.curations[a.ID]
	switch {
	case !ok:
		return nil, store.ErrNotFound
	case c.Version != a.Version:
		return nil, store.ErrConflict
	case store.CurationOpen(a.Status) && s.openCurationBeside(c.Scope, c.ID):
		return nil, store.ErrConflict
	}
	dismissedBy, reasons, err := a.Dismissals(c)
	if err != nil {
		return nil, err
	}
	retiring := map[string]bool{}
	for _, r := range a.Retire {
		i := s.memoryAt(r.ID)
		if i < 0 || s.memories[i].Retired() || retiring[r.ID] {
			return nil, store.ErrConflict
		}
		retiring[r.ID] = true
	}
	// The notes live once the retirements are made, which the added ones
	// must not meet: the Postgres store retires before it adds.
	notes := map[string]bool{}
	for _, m := range s.memories {
		if key, live := noteKey(m); live && !retiring[m.ID] {
			notes[key] = true
		}
	}
	// added are the IDs a.Add gives, each once: the Postgres store's
	// primary key refuses a second row of one.
	added := map[string]bool{}
	for _, m := range a.Add {
		if m.ID != "" && (s.memoryAt(m.ID) >= 0 || added[m.ID]) {
			return nil, store.ErrConflict
		}
		added[m.ID] = true
		if key, live := noteKey(m); live {
			if notes[key] {
				return nil, store.ErrConflict
			}
			notes[key] = true
		}
	}

	at := a.At
	if at.IsZero() {
		at = s.now().UTC()
	}
	for _, r := range a.Retire {
		i := s.memoryAt(r.ID)
		s.memories[i].RetiredAt, s.memories[i].SupersededBy = at, r.SupersededBy
	}
	for _, m := range a.Add {
		if m.ID == "" {
			m.ID = store.NewID("mem")
		}
		if m.CreatedAt.IsZero() {
			m.CreatedAt = at
		}
		m.ReviewedAt = at
		s.memories = append(s.memories, copyMemory(m))
	}
	for _, id := range a.Reviewed {
		if i := s.memoryAt(id); i >= 0 {
			s.memories[i].ReviewedAt = at
		}
	}
	for _, id := range a.FlagsUsed {
		if f, ok := s.flags[id]; ok && f.Status == store.FlagOpen {
			decideFlag(f, store.FlagUsed, "", a.ID, "", at)
		}
	}
	for _, id := range a.FlagsDismissed {
		if f, ok := s.flags[id]; ok && f.Status == store.FlagOpen {
			decideFlag(f, store.FlagDismissed, dismissedBy, "", reasons[id], at)
		}
	}

	// A decision ends the claim of the approval at work.
	c.Status, c.Approving = a.Status, nil
	if a.Operations != nil {
		c.Operations = clone(a.Operations)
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
	c.UpdatedAt = s.now().UTC()
	out := clone(*c)
	return &out, nil
}
