// Package memory is an in-process store.Store for unit tests and for
// `kojo eval --local`. It keeps everything in maps behind one mutex and
// forgets it on exit: production always runs on Postgres.
package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/xavidop/kojo/internal/store"
)

// Store is the in-memory store. The zero value is not usable: call New.
type Store struct {
	mu        sync.Mutex
	now       func() time.Time
	sessions  map[string]*store.Session
	order     []string // session IDs, oldest first
	dedupe    map[string]bool
	steps     map[string][]store.Step
	audit     []store.AuditEntry
	revisions map[string]*store.Revision
	revOrder  []string
	active    map[string]string // scope + "\x00" + object -> revision ID
	watchers  map[chan store.ConfigChange]struct{}
	drafts    map[string]*store.SkillDraft
	proposals map[string]*store.Proposal
	propOrder []string // proposal IDs, oldest first
	index     map[string][]store.SkillIndexEntry
	memories  []store.Memory
	pulls     map[string]*store.PullRequest // repo + "#" + number
	pullOrder []string
	evals     map[string]*store.EvalRun
	evalOrder []string
	users     map[string]store.User
	approvals map[string]*store.Approval
	messages  map[string][]store.SessionMessage // by session ID, in Seq order
	msgDedupe map[string]bool
	schedules map[string]store.ScheduleState
	leaders   map[string]bool
	flags     map[string]*store.Flag
	curations map[string]*store.Curation

	// Campaigns have a mutex of their own, and a lock per campaign that
	// UpdateCampaign holds while its function calls the store
	// (campaign.go).
	campMu    sync.Mutex
	campaigns map[string]*store.Campaign
	campLocks store.IDLocks

	// MCP logins are kept under mu, with a lock per login that
	// UpdateMCPLogin holds while its function runs (mcplogin.go).
	logins     map[string]*store.MCPLogin // scope + "\x00" + server
	loginLocks store.IDLocks
}

var _ store.Store = (*Store)(nil)

// New returns an empty store.
func New() *Store {
	return &Store{
		now:       time.Now,
		sessions:  map[string]*store.Session{},
		dedupe:    map[string]bool{},
		steps:     map[string][]store.Step{},
		revisions: map[string]*store.Revision{},
		active:    map[string]string{},
		watchers:  map[chan store.ConfigChange]struct{}{},
		drafts:    map[string]*store.SkillDraft{},
		proposals: map[string]*store.Proposal{},
		index:     map[string][]store.SkillIndexEntry{},
		pulls:     map[string]*store.PullRequest{},
		evals:     map[string]*store.EvalRun{},
		users:     map[string]store.User{},
		approvals: map[string]*store.Approval{},
		messages:  map[string][]store.SessionMessage{},
		msgDedupe: map[string]bool{},
		schedules: map[string]store.ScheduleState{},
		leaders:   map[string]bool{},
		flags:     map[string]*store.Flag{},
		curations: map[string]*store.Curation{},
		logins:    map[string]*store.MCPLogin{},
	}
}

// SetClock replaces the store's clock, for tests of leases and schedules.
func (s *Store) SetClock(now func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.now = now
}

func clone[T any](v T) T {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	var out T
	if err := json.Unmarshal(b, &out); err != nil {
		panic(err)
	}
	return out
}

func cloneSession(s *store.Session) *store.Session {
	c := clone(*s)
	return &c
}

// Enqueue implements store.Store.
func (s *Store) Enqueue(_ context.Context, req store.Request) (*store.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if req.DedupeKey != "" {
		if s.dedupe[req.DedupeKey] {
			return nil, store.ErrDuplicate
		}
		s.dedupe[req.DedupeKey] = true
	}
	now := s.now()
	if req.ID == "" {
		req.ID = store.NewID("req")
	}
	if req.CreatedAt.IsZero() {
		req.CreatedAt = now
	}
	ses := &store.Session{
		ID:        store.NewID("ses"),
		RequestID: req.ID,
		Request:   req,
		Status:    store.SessionQueued,
		Repo:      req.Repo,
		Surface:   req.Surface,
		Trigger:   req.Kind,
		Title:     store.SessionTitle(req),
		Actor:     req.Actor.ID,
		Person:    req.Person,
		RunAfter:  now,
		CreatedAt: now,
		UpdatedAt: now,
	}
	s.sessions[ses.ID] = ses
	s.order = append(s.order, ses.ID)
	return cloneSession(ses), nil
}

// Claim implements store.Store.
func (s *Store) Claim(ctx context.Context, worker string, lease time.Duration) (*store.Session, error) {
	return s.ClaimWithin(ctx, worker, lease, store.Caps{})
}

// Heartbeat implements store.Store.
func (s *Store) Heartbeat(_ context.Context, sessionID, worker string, lease time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ses, ok := s.sessions[sessionID]
	if !ok {
		return store.ErrNotFound
	}
	if ses.LockedBy != worker || ses.Status != store.SessionRunning {
		return store.ErrConflict
	}
	ses.LockedUntil = s.now().Add(lease)
	return nil
}

// Release implements store.Store.
func (s *Store) Release(_ context.Context, sessionID, worker string, status store.SessionStatus, runAfter time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ses, ok := s.sessions[sessionID]
	if !ok {
		return store.ErrNotFound
	}
	if ses.LockedBy != worker {
		return store.ErrConflict
	}
	now := s.now()
	ses.Status = status
	ses.LockedBy = ""
	ses.LockedUntil = time.Time{}
	if status == store.SessionQueued || status == store.SessionWaiting {
		ses.RunAfter = runAfter
	}
	if status.Terminal() {
		ses.EndedAt = now
	}
	ses.UpdatedAt = now
	return nil
}

// GetSession implements store.Store.
func (s *Store) GetSession(_ context.Context, id string) (*store.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ses, ok := s.sessions[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	return cloneSession(ses), nil
}

// ListSessions implements store.Store.
func (s *Store) ListSessions(_ context.Context, f store.SessionFilter) ([]store.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	var out []store.Session
	for i := len(s.order) - 1; i >= 0 && len(out) < limit; i-- {
		ses := s.sessions[s.order[i]]
		switch {
		case f.Status != "" && ses.Status != f.Status,
			f.Repo != "" && ses.Repo != f.Repo,
			f.Surface != "" && ses.Surface != f.Surface,
			slices.Contains(f.ExcludeTriggers, ses.Trigger),
			len(f.Triggers) > 0 && !slices.Contains(f.Triggers, ses.Trigger),
			!f.Since.IsZero() && ses.CreatedAt.Before(f.Since),
			f.Before != "" && ses.ID >= f.Before,
			!f.Match(ses):
			continue
		}
		c := cloneSession(ses)
		c.Checkpoint = nil // listings never carry checkpoints
		if f.WithoutDiff && c.Result != nil {
			c.Result.Diff, c.Result.Provenance = "", nil
		}
		out = append(out, *c)
	}
	return out, nil
}

// UpdateSession implements store.Store.
func (s *Store) UpdateSession(_ context.Context, in *store.Session) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ses, ok := s.sessions[in.ID]
	if !ok {
		return store.ErrNotFound
	}
	c := cloneSession(in)
	// Queue fields and the cancel flag belong to Claim/Release/RequestCancel.
	c.LockedBy, c.LockedUntil, c.Attempts, c.RunAfter = ses.LockedBy, ses.LockedUntil, ses.Attempts, ses.RunAfter
	c.CancelRequested = ses.CancelRequested
	c.Request, c.RequestID, c.CreatedAt = ses.Request, ses.RequestID, ses.CreatedAt
	c.UpdatedAt = s.now()
	if c.Status.Terminal() && c.EndedAt.IsZero() {
		c.EndedAt = c.UpdatedAt
	}
	s.sessions[in.ID] = c
	return nil
}

// RequestCancel implements store.Store.
func (s *Store) RequestCancel(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ses, ok := s.sessions[id]
	if !ok {
		return store.ErrNotFound
	}
	if ses.Status.Terminal() {
		return nil
	}
	ses.CancelRequested = true
	now := s.now()
	if ses.Status == store.SessionQueued || ses.Status == store.SessionWaiting {
		ses.Status = store.SessionCancelled
		ses.EndedAt = now
	}
	ses.UpdatedAt = now
	return nil
}

// SpendSince implements store.Store.
func (s *Store) SpendSince(_ context.Context, t time.Time) (float64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var sum float64
	for _, steps := range s.steps {
		for _, st := range steps {
			if !st.StartedAt.Before(t) {
				sum += st.CostUSD
			}
		}
	}
	return sum, nil
}

// AppendStep implements store.Store.
func (s *Store) AppendStep(_ context.Context, st *store.Step) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.sessions[st.SessionID]; !ok {
		return store.ErrNotFound
	}
	if st.ID == "" {
		st.ID = store.NewID("stp")
	}
	if st.StartedAt.IsZero() {
		st.StartedAt = s.now()
	}
	st.Seq = len(s.steps[st.SessionID]) + 1
	s.steps[st.SessionID] = append(s.steps[st.SessionID], clone(*st))
	return nil
}

// UpdateStep implements store.Store.
func (s *Store) UpdateStep(_ context.Context, st *store.Step) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	steps := s.steps[st.SessionID]
	for i := range steps {
		if steps[i].ID == st.ID {
			c := clone(*st)
			c.Seq = steps[i].Seq
			steps[i] = c
			return nil
		}
	}
	return store.ErrNotFound
}

// ListSteps implements store.Store.
func (s *Store) ListSteps(_ context.Context, sessionID string) ([]store.Step, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return clone(s.steps[sessionID]), nil
}

// AppendAudit implements store.Store.
func (s *Store) AppendAudit(_ context.Context, e store.AuditEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.ID == "" {
		e.ID = store.NewID("aud")
	}
	if e.At.IsZero() {
		e.At = s.now()
	}
	s.audit = append(s.audit, clone(e))
	return nil
}

// ListAudit implements store.Store.
func (s *Store) ListAudit(_ context.Context, f store.AuditFilter) ([]store.AuditEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	var out []store.AuditEntry
	for i := len(s.audit) - 1; i >= 0 && len(out) < limit; i-- {
		e := s.audit[i]
		switch {
		case f.Actor != "" && e.Actor != f.Actor,
			f.SessionID != "" && e.SessionID != f.SessionID,
			!store.MatchAction(f.Action, e.Action),
			f.Target != "" && e.Target != f.Target,
			!f.Since.IsZero() && e.At.Before(f.Since),
			!f.Until.IsZero() && e.At.After(f.Until),
			f.Before != "" && e.ID >= f.Before:
			continue
		}
		out = append(out, clone(e))
	}
	return out, nil
}

func activeKey(scope, object string) string { return scope + "\x00" + object }

// PutRevision implements store.Store.
func (s *Store) PutRevision(_ context.Context, r store.Revision, activate bool) (*store.Revision, error) {
	s.mu.Lock()
	if r.ID == "" {
		r.ID = store.NewID("rev")
	}
	if r.CreatedAt.IsZero() {
		r.CreatedAt = s.now()
	}
	if r.ParentID == "" {
		r.ParentID = s.active[activeKey(r.Scope, r.Object)]
	}
	r.Active = false
	c := clone(r)
	s.revisions[r.ID] = &c
	s.revOrder = append(s.revOrder, r.ID)
	if !activate {
		s.mu.Unlock()
		out := clone(r)
		return &out, nil
	}
	out := s.activateLocked(r.ID)
	s.mu.Unlock()
	return out, nil
}

// activateLocked moves the pointer and notifies watchers. s.mu is held.
func (s *Store) activateLocked(id string) *store.Revision {
	r := s.revisions[id]
	key := activeKey(r.Scope, r.Object)
	if old, ok := s.revisions[s.active[key]]; ok {
		old.Active = false
	}
	s.active[key] = id
	r.Active = true
	ch := store.ConfigChange{Scope: r.Scope, Object: r.Object, RevisionID: id}
	for w := range s.watchers {
		select {
		case w <- ch:
		default: // a slow watcher misses a change; the manager reloads all on gaps
		}
	}
	out := clone(*r)
	return &out
}

// ActivateRevision implements store.Store.
func (s *Store) ActivateRevision(_ context.Context, id string) (*store.Revision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.revisions[id]; !ok {
		return nil, store.ErrNotFound
	}
	return s.activateLocked(id), nil
}

// GetRevision implements store.Store.
func (s *Store) GetRevision(_ context.Context, id string) (*store.Revision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.revisions[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	out := clone(*r)
	return &out, nil
}

// ActiveRevision implements store.Store.
func (s *Store) ActiveRevision(_ context.Context, scope, object string) (*store.Revision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.revisions[s.active[activeKey(scope, object)]]
	if !ok {
		return nil, store.ErrNotFound
	}
	out := clone(*r)
	return &out, nil
}

// ActiveRevisions implements store.Store.
func (s *Store) ActiveRevisions(_ context.Context, scope string) ([]store.Revision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.Revision
	for _, id := range s.active {
		r := s.revisions[id]
		if scope == "" || r.Scope == scope {
			out = append(out, clone(*r))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Scope != out[j].Scope {
			return out[i].Scope < out[j].Scope
		}
		return out[i].Object < out[j].Object
	})
	return out, nil
}

// ListRevisions implements store.Store.
func (s *Store) ListRevisions(_ context.Context, scope, object string, limit int) ([]store.Revision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 {
		limit = 100
	}
	var out []store.Revision
	for i := len(s.revOrder) - 1; i >= 0 && len(out) < limit; i-- {
		r := s.revisions[s.revOrder[i]]
		if (scope == "" || r.Scope == scope) && (object == "" || r.Object == object) {
			out = append(out, clone(*r))
		}
	}
	return out, nil
}

// WatchConfig implements store.Store.
func (s *Store) WatchConfig(ctx context.Context) (<-chan store.ConfigChange, error) {
	ch := make(chan store.ConfigChange, 64)
	s.mu.Lock()
	s.watchers[ch] = struct{}{}
	s.mu.Unlock()
	go func() {
		<-ctx.Done()
		s.mu.Lock()
		delete(s.watchers, ch)
		s.mu.Unlock()
		close(ch)
	}()
	return ch, nil
}

// PutDraft implements store.Store.
func (s *Store) PutDraft(_ context.Context, d *store.SkillDraft) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if d.ID == "" {
		d.ID = store.NewID("drf")
		d.Version = 1
		d.CreatedAt, d.UpdatedAt = now, now
		c := clone(*d)
		s.drafts[d.ID] = &c
		return nil
	}
	old, ok := s.drafts[d.ID]
	if !ok {
		return store.ErrNotFound
	}
	if old.Version != d.Version {
		return store.ErrConflict
	}
	d.Version++
	// Whose draft it is never changes.
	d.CreatedAt, d.UpdatedAt, d.ProposalID = old.CreatedAt, now, old.ProposalID
	c := clone(*d)
	s.drafts[d.ID] = &c
	return nil
}

// GetDraft implements store.Store.
func (s *Store) GetDraft(_ context.Context, id string) (*store.SkillDraft, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.drafts[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	out := clone(*d)
	return &out, nil
}

// ListDrafts implements store.Store.
func (s *Store) ListDrafts(_ context.Context, scope string) ([]store.SkillDraft, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.SkillDraft
	for _, d := range s.drafts {
		if scope == "" || d.Scope == scope {
			out = append(out, clone(*d))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	return out, nil
}

// DeleteDraft implements store.Store.
func (s *Store) DeleteDraft(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.drafts[id]; !ok {
		return store.ErrNotFound
	}
	delete(s.drafts, id)
	return nil
}

// PutProposal implements store.Store.
func (s *Store) PutProposal(_ context.Context, p *store.Proposal) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if p.ID == "" {
		for _, other := range s.proposals {
			if other.Scope == p.Scope && other.Skill == p.Skill && store.ProposalOpen(other.Status) {
				return store.ErrConflict
			}
		}
		p.ID = store.NewID("prp")
		p.Version = 1
		p.CreatedAt, p.UpdatedAt = now, now
		c := clone(*p)
		s.proposals[p.ID] = &c
		s.propOrder = append(s.propOrder, p.ID)
		return nil
	}
	old, ok := s.proposals[p.ID]
	if !ok {
		return store.ErrNotFound
	}
	if old.Version != p.Version {
		return store.ErrConflict
	}
	p.Version++
	p.Scope, p.Skill, p.CreatedAt, p.UpdatedAt = old.Scope, old.Skill, old.CreatedAt, now
	c := clone(*p)
	s.proposals[p.ID] = &c
	return nil
}

// GetProposal implements store.Store.
func (s *Store) GetProposal(_ context.Context, id string) (*store.Proposal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.proposals[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	out := clone(*p)
	return &out, nil
}

// ListProposals implements store.Store.
func (s *Store) ListProposals(_ context.Context, f store.ProposalFilter) ([]store.Proposal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	var out []store.Proposal
	for i := len(s.propOrder) - 1; i >= 0 && len(out) < limit; i-- {
		p := s.proposals[s.propOrder[i]]
		if (f.Scope != "" && p.Scope != f.Scope) || (f.Skill != "" && p.Skill != f.Skill) || (f.Open && !store.ProposalOpen(p.Status)) {
			continue
		}
		out = append(out, clone(*p))
	}
	return out, nil
}

// ReplaceSkillIndex implements store.Store.
func (s *Store) ReplaceSkillIndex(_ context.Context, repo string, entries []store.SkillIndexEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	c := clone(entries)
	for i := range c {
		c[i].Repo = repo
		if c[i].UpdatedAt.IsZero() {
			c[i].UpdatedAt = now
		}
	}
	s.index[repo] = c
	return nil
}

// ListSkillIndex implements store.Store.
func (s *Store) ListSkillIndex(_ context.Context, repo string) ([]store.SkillIndexEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := clone(s.index[repo])
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// AddMemory implements store.Store.
func (s *Store) AddMemory(_ context.Context, m *store.Memory) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m.ID == "" {
		m.ID = store.NewID("mem")
	}
	if m.CreatedAt.IsZero() {
		m.CreatedAt = s.now()
	}
	if s.liveNoteBeside(*m) {
		return store.ErrConflict
	}
	s.memories = append(s.memories, copyMemory(*m))
	return nil
}

// copyMemory is m with slices of its own.
func copyMemory(m store.Memory) store.Memory {
	m.Embedding = slices.Clone(m.Embedding)
	m.Origins = slices.Clone(m.Origins)
	return m
}

// noteKey is the scope and server of a live team source note, the key of
// the unique index memories_source_note of the Postgres store; live is
// false for any other memory.
func noteKey(m store.Memory) (key string, live bool) {
	if m.Kind != store.MemorySource || m.Retired() || m.Person != "" {
		return "", false
	}
	return m.Repo + "\x00" + m.Server, true
}

// liveNoteBeside reports whether m is a live team source note and its scope
// and server already have another.
func (s *Store) liveNoteBeside(m store.Memory) bool {
	key, live := noteKey(m)
	if !live {
		return false
	}
	for _, o := range s.memories {
		if k, ok := noteKey(o); ok && o.ID != m.ID && k == key {
			return true
		}
	}
	return false
}

// listed reports whether ListMemory lists m for f, leaving Person and
// PersonOnly (store.Memory.Visible) and Limit aside.
func listed(m *store.Memory, f store.MemoryFilter) bool {
	if (f.Repo != "" || f.Exact) && m.Repo != f.Repo {
		return false
	}
	if m.Kind == store.MemorySource && f.Kind != store.MemorySource {
		return false
	}
	switch f.Retired {
	case store.RetiredAll:
	case store.RetiredOnly:
		if !m.Retired() {
			return false
		}
	default:
		if m.Retired() {
			return false
		}
	}
	return (f.Kind == "" || m.Kind == f.Kind) && (f.Server == "" || m.Server == f.Server) &&
		(f.Skill == "" || m.Skill == f.Skill) && store.MatchSource(f.Source, m.Source) &&
		(!f.Unreviewed || m.ReviewedAt.IsZero()) && (f.Since.IsZero() || !m.CreatedAt.Before(f.Since))
}

// SearchMemory implements store.Store.
func (s *Store) SearchMemory(_ context.Context, q store.MemoryQuery) ([]store.Memory, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := q.K
	if k <= 0 {
		k = 5
	}
	terms := strings.Fields(strings.ToLower(q.Text))
	var out []store.Memory
	for _, m := range s.memories {
		if (m.Repo != q.Repo && (q.Exact || m.Repo != "")) || !m.Visible(q.Person, q.PersonOnly) ||
			m.Retired() || m.Kind == store.MemorySource {
			continue
		}
		c := copyMemory(m)
		switch {
		case len(q.Embedding) > 0 && len(m.Embedding) == len(q.Embedding):
			c.Score = cosine(q.Embedding, m.Embedding)
		case len(terms) > 0:
			text := strings.ToLower(m.Topic + " " + m.Content)
			hits := 0
			for _, t := range terms {
				if strings.Contains(text, t) {
					hits++
				}
			}
			if hits == 0 {
				continue
			}
			c.Score = float64(hits) / float64(len(terms))
		default:
			continue
		}
		out = append(out, c)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Score > out[j].Score })
	if len(out) > k {
		out = out[:k]
	}
	return out, nil
}

func cosine(a, b []float32) float64 {
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

// GetMemory implements store.Store.
func (s *Store) GetMemory(_ context.Context, id string) (*store.Memory, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.memories {
		if m.ID == id {
			c := copyMemory(m)
			return &c, nil
		}
	}
	return nil, store.ErrNotFound
}

// ListMemory implements store.Store.
func (s *Store) ListMemory(_ context.Context, f store.MemoryFilter) ([]store.Memory, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	var out []store.Memory
	for i := len(s.memories) - 1; i >= 0; i-- {
		m := &s.memories[i]
		if !m.Visible(f.Person, f.PersonOnly) || !listed(m, f) {
			continue
		}
		out = append(out, copyMemory(*m))
	}
	if f.Order == store.OrderReview {
		// Never reviewed first, then the oldest review; the newest first
		// among equals, as out already is.
		sort.SliceStable(out, func(i, j int) bool {
			a, b := out[i].ReviewedAt, out[j].ReviewedAt
			if a.IsZero() || b.IsZero() {
				return a.IsZero() && !b.IsZero()
			}
			return a.Before(b)
		})
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// memoryAt returns the index of the memory id, or -1.
func (s *Store) memoryAt(id string) int {
	return slices.IndexFunc(s.memories, func(m store.Memory) bool { return m.ID == id })
}

// RetireMemory implements store.Store.
func (s *Store) RetireMemory(_ context.Context, id, supersededBy string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.memoryAt(id)
	switch {
	case i < 0:
		return store.ErrNotFound
	case s.memories[i].Retired():
		return store.ErrConflict
	}
	s.memories[i].RetiredAt = s.now().UTC()
	s.memories[i].SupersededBy = supersededBy
	return nil
}

// RestoreMemory implements store.Store.
func (s *Store) RestoreMemory(_ context.Context, id string, retiredAt time.Time, supersededBy string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.memoryAt(id)
	switch {
	case i < 0:
		return store.ErrNotFound
	case !s.memories[i].Retired(), s.memories[i].SupersededBy != supersededBy,
		!retiredAt.IsZero() && !s.memories[i].RetiredAt.Equal(retiredAt):
		return store.ErrConflict
	}
	restored := s.memories[i]
	restored.RetiredAt, restored.SupersededBy = time.Time{}, ""
	if s.liveNoteBeside(restored) {
		return store.ErrConflict
	}
	s.memories[i] = restored
	return nil
}

// MarkMemoryReviewed implements store.Store.
func (s *Store) MarkMemoryReviewed(_ context.Context, ids []string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		if i := s.memoryAt(id); i >= 0 {
			s.memories[i].ReviewedAt = at
		}
	}
	return nil
}

// SetMemoryEmbedding implements store.Store.
func (s *Store) SetMemoryEmbedding(_ context.Context, id string, v []float32) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.memoryAt(id)
	if i < 0 {
		return store.ErrNotFound
	}
	s.memories[i].Embedding = slices.Clone(v)
	return nil
}

// MemoriesToEmbed implements store.Store.
func (s *Store) MemoriesToEmbed(_ context.Context, dims, limit int) ([]store.Memory, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.Memory
	for _, m := range s.memories {
		if m.Retired() || m.Kind == store.MemorySource {
			continue
		}
		if n := len(m.Embedding); n == 0 || (dims > 0 && n != dims) {
			out = append(out, copyMemory(m))
		}
	}
	slices.SortStableFunc(out, func(a, b store.Memory) int {
		if na, nb := len(a.Embedding) == 0, len(b.Embedding) == 0; na != nb {
			if na {
				return -1
			}
			return 1
		}
		if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(b.ID, a.ID)
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// DeleteMemory implements store.Store.
func (s *Store) DeleteMemory(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, m := range s.memories {
		if m.ID == id {
			s.memories = append(s.memories[:i], s.memories[i+1:]...)
			return nil
		}
	}
	return store.ErrNotFound
}

func pullKey(repo string, number int) string { return repo + "#" + strconv.Itoa(number) }

// RecordPullRequest implements store.Store.
func (s *Store) RecordPullRequest(_ context.Context, pr store.PullRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := pullKey(pr.Repo, pr.Number)
	if _, ok := s.pulls[k]; ok {
		return nil
	}
	if pr.State == "" {
		pr.State = store.PROpen
	}
	if pr.OpenedAt.IsZero() {
		pr.OpenedAt = s.now()
	}
	pr.UpdatedAt = s.now()
	pr.Skills = clone(pr.Skills)
	s.pulls[k] = &pr
	s.pullOrder = append(s.pullOrder, k)
	return nil
}

// GetPullRequest implements store.Store.
func (s *Store) GetPullRequest(_ context.Context, repo string, number int) (*store.PullRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pr, ok := s.pulls[pullKey(repo, number)]
	if !ok {
		return nil, store.ErrNotFound
	}
	c := *pr
	c.Skills = clone(pr.Skills)
	return &c, nil
}

// UpdatePullRequest implements store.Store.
func (s *Store) UpdatePullRequest(_ context.Context, pr *store.PullRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.pulls[pullKey(pr.Repo, pr.Number)]
	if !ok {
		return store.ErrNotFound
	}
	cur.State, cur.HumanEdited, cur.ClosedAt, cur.UpdatedAt = pr.State, pr.HumanEdited, pr.ClosedAt, s.now()
	pr.UpdatedAt = cur.UpdatedAt
	return nil
}

// ListPullRequests implements store.Store.
func (s *Store) ListPullRequests(_ context.Context, f store.PullRequestFilter) ([]store.PullRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	limit := f.Limit
	if limit <= 0 {
		limit = 500
	}
	var out []store.PullRequest
	for _, k := range s.pullOrder {
		pr := s.pulls[k]
		if (f.Repo != "" && pr.Repo != f.Repo) || (!f.Since.IsZero() && pr.OpenedAt.Before(f.Since)) {
			continue
		}
		c := *pr
		c.Skills = clone(pr.Skills)
		out = append(out, c)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].OpenedAt.Equal(out[j].OpenedAt) {
			return out[i].OpenedAt.After(out[j].OpenedAt)
		}
		return out[i].Number > out[j].Number
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// PutEvalRun implements store.Store.
func (s *Store) PutEvalRun(_ context.Context, r *store.EvalRun) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.ID == "" {
		r.ID = store.NewID("evl")
	}
	if r.Started.IsZero() {
		r.Started = s.now()
	}
	if _, ok := s.evals[r.ID]; !ok {
		s.evalOrder = append(s.evalOrder, r.ID)
	}
	c := clone(*r)
	s.evals[r.ID] = &c
	return nil
}

// GetEvalRun implements store.Store.
func (s *Store) GetEvalRun(_ context.Context, id string) (*store.EvalRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.evals[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	out := clone(*r)
	return &out, nil
}

// ListEvalRuns implements store.Store.
func (s *Store) ListEvalRuns(_ context.Context, skill string, limit int) ([]store.EvalRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 {
		limit = 50
	}
	var out []store.EvalRun
	for i := len(s.evalOrder) - 1; i >= 0 && len(out) < limit; i-- {
		r := s.evals[s.evalOrder[i]]
		if skill == "" || r.Skill == skill {
			out = append(out, clone(*r))
		}
	}
	return out, nil
}

// UpsertUser implements store.Store.
func (s *Store) UpsertUser(_ context.Context, u store.User) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if old, ok := s.users[u.Subject]; ok {
		u.CreatedAt = old.CreatedAt
	} else {
		u.CreatedAt = now
	}
	u.LastSeen = now
	s.users[u.Subject] = u
	return nil
}

// ListUsers implements store.Store.
func (s *Store) ListUsers(_ context.Context) ([]store.User, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]store.User, 0, len(s.users))
	for _, u := range s.users {
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Email < out[j].Email })
	return out, nil
}

// PutApproval implements store.Store.
func (s *Store) PutApproval(_ context.Context, a *store.Approval) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a.ID == "" {
		a.ID = store.NewID("apr")
	}
	if a.CreatedAt.IsZero() {
		a.CreatedAt = s.now()
	}
	if a.Status == "" {
		a.Status = "pending"
	}
	c := clone(*a)
	s.approvals[a.ID] = &c
	return nil
}

// GetApproval implements store.Store.
func (s *Store) GetApproval(_ context.Context, id string) (*store.Approval, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.approvals[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	out := clone(*a)
	return &out, nil
}

// DecideApproval implements store.Store.
func (s *Store) DecideApproval(_ context.Context, id, status, by string) (*store.Approval, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.approvals[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	if a.Status != "pending" {
		return nil, store.ErrConflict
	}
	a.Status, a.DecidedBy, a.DecidedAt = status, by, s.now()
	// A decision makes the waiting session runnable again.
	if ses, ok := s.sessions[a.SessionID]; ok && ses.Status == store.SessionWaiting {
		ses.Status = store.SessionQueued
		ses.RunAfter = s.now()
		ses.UpdatedAt = s.now()
	}
	out := clone(*a)
	return &out, nil
}

// AddSessionMessage implements store.Store.
func (s *Store) AddSessionMessage(_ context.Context, m *store.SessionMessage, max int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ses, ok := s.sessions[m.SessionID]
	if !ok {
		return store.ErrNotFound
	}
	if !ses.TakesMessages() {
		return store.ErrConflict
	}
	if m.DedupeKey != "" && s.msgDedupe[m.DedupeKey] {
		return store.ErrDuplicate
	}
	list := s.messages[m.SessionID]
	if len(list) >= max {
		return store.ErrLimit
	}
	if m.DedupeKey != "" {
		s.msgDedupe[m.DedupeKey] = true
	}
	m.ID, m.Seq, m.Status = store.NewID("msg"), len(list)+1, store.MessagePending
	m.DeliveredTo, m.DeliveredAt = "", time.Time{}
	m.CreatedAt = s.now().UTC()
	s.messages[m.SessionID] = append(list, clone(*m))
	return nil
}

// ListSessionMessages implements store.Store.
func (s *Store) ListSessionMessages(_ context.Context, sessionID string) ([]store.SessionMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.SessionMessage
	for _, m := range s.messages[sessionID] {
		out = append(out, clone(m))
	}
	return out, nil
}

// ListSessionMessagesOf implements store.Store.
func (s *Store) ListSessionMessagesOf(_ context.Context, sessionIDs []string) ([]store.SessionMessage, error) {
	if len(sessionIDs) > store.MaxMessageSessions {
		return nil, fmt.Errorf("%w: messages of %d sessions asked for, at most %d", store.ErrTooManySessions, len(sessionIDs), store.MaxMessageSessions)
	}
	ids := slices.Clone(sessionIDs)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.SessionMessage
	for _, id := range ids {
		for _, m := range s.messages[id] {
			out = append(out, clone(m))
		}
	}
	return out, nil
}

// UndeliveredMessages implements store.Store.
func (s *Store) UndeliveredMessages(_ context.Context, sessionID string) ([]store.SessionMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.SessionMessage
	for _, m := range s.messages[sessionID] {
		if m.Status == store.MessagePending {
			out = append(out, clone(m))
		}
	}
	return out, nil
}

// MarkSessionMessages implements store.Store.
func (s *Store) MarkSessionMessages(_ context.Context, sessionID string, ids []string, status, to string) ([]store.SessionMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	now := s.now().UTC()
	var out []store.SessionMessage
	list := s.messages[sessionID]
	for i := range list {
		m := &list[i]
		if !want[m.ID] || m.Status != store.MessagePending {
			continue
		}
		m.Status = status
		if status == store.MessageDelivered {
			m.DeliveredTo, m.DeliveredAt = to, now
		}
		out = append(out, clone(*m))
	}
	return out, nil
}

// GetScheduleState implements store.Store.
func (s *Store) GetScheduleState(_ context.Context, key string) (*store.ScheduleState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.schedules[key]
	if !ok {
		return nil, store.ErrNotFound
	}
	return &st, nil
}

// PutScheduleState implements store.Store.
func (s *Store) PutScheduleState(_ context.Context, st store.ScheduleState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.schedules[st.Key] = st
	return nil
}

// TryLead implements store.Store.
func (s *Store) TryLead(_ context.Context, name string) (func(), bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.leaders[name] {
		return nil, false, nil
	}
	s.leaders[name] = true
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			delete(s.leaders, name)
			s.mu.Unlock()
		})
	}, true, nil
}

// Ping implements store.Store.
func (s *Store) Ping(context.Context) error { return nil }

// Close implements store.Store.
func (s *Store) Close() {}
