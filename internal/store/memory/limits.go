package memory

import (
	"context"
	"slices"
	"time"

	"github.com/xavidop/kojo/internal/store"
)

// ClaimWithin implements store.Store. The store's one mutex makes the count
// of running sessions and the claim one step. A context that has ended
// claims nothing, as on Postgres.
func (s *Store) ClaimWithin(ctx context.Context, worker string, lease time.Duration, caps store.Caps) (*store.Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var blockedRepos, blockedTriggers, blockedPeople []string
	if !caps.None() {
		var running []store.Session
		for _, ses := range s.sessions {
			if ses.Status == store.SessionRunning {
				running = append(running, *ses)
			}
		}
		blockedRepos, blockedTriggers, blockedPeople = caps.Blocked(store.CountRunning(running))
	}
	for _, id := range s.order {
		ses := s.sessions[id]
		startable := (ses.Status == store.SessionQueued || ses.Status == store.SessionWaiting) && !ses.RunAfter.After(now) &&
			!slices.Contains(blockedRepos, ses.Repo) && !slices.Contains(blockedTriggers, ses.Trigger) &&
			!slices.Contains(blockedPeople, ses.Person)
		lost := ses.Status == store.SessionRunning && ses.LockedUntil.Before(now)
		if !startable && !lost {
			continue
		}
		ses.Status = store.SessionRunning
		ses.LockedBy = worker
		ses.LockedUntil = now.Add(lease)
		ses.Attempts++
		if ses.StartedAt.IsZero() {
			ses.StartedAt = now
		}
		ses.UpdatedAt = now
		return cloneSession(ses), nil
	}
	return nil, nil
}

// SpendByRepo implements store.Store.
func (s *Store) SpendByRepo(_ context.Context, from, to time.Time) (map[string]float64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]float64{}
	for id, steps := range s.steps {
		ses, ok := s.sessions[id]
		if !ok {
			continue
		}
		for _, st := range steps {
			if st.CostUSD > 0 && !st.StartedAt.Before(from) && (to.IsZero() || st.StartedAt.Before(to)) {
				out[ses.Repo] += st.CostUSD
			}
		}
	}
	return out, nil
}

// SpendBySkill implements store.Store.
func (s *Store) SpendBySkill(_ context.Context, from, to time.Time) (map[string]float64, error) {
	return s.spendBy(from, to, func(ses *store.Session, st *store.Step) string {
		if ses.Request.DryRun {
			return ""
		}
		return store.SkillOfPurpose(st.Name)
	}), nil
}

// SpendByPerson implements store.Store.
func (s *Store) SpendByPerson(_ context.Context, from, to time.Time) (map[string]float64, error) {
	return s.spendBy(from, to, func(ses *store.Session, _ *store.Step) string { return ses.Person }), nil
}

// spendBy sums the cost of the steps started in [from, to) by the key of
// each step; steps whose key is "" are left out.
func (s *Store) spendBy(from, to time.Time, key func(*store.Session, *store.Step) string) map[string]float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]float64{}
	for id, steps := range s.steps {
		ses, ok := s.sessions[id]
		if !ok {
			continue
		}
		for i := range steps {
			st := &steps[i]
			if st.CostUSD <= 0 || st.StartedAt.Before(from) || (!to.IsZero() && !st.StartedAt.Before(to)) {
				continue
			}
			if k := key(ses, st); k != "" {
				out[k] += st.CostUSD
			}
		}
	}
	return out
}
