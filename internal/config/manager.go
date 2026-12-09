package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"sort"
	"strings"
	"sync"

	"github.com/xavidop/kojo/internal/store"
)

// Manager serves the day-2 config. It keeps the active revision of every
// object in memory, follows activations made on any replica (LISTEN/NOTIFY
// through store.WatchConfig) and hands sessions an immutable Snapshot, so a
// session in flight keeps the revisions it started with.
type Manager struct {
	st  store.Store
	log *slog.Logger

	mu     sync.RWMutex
	active map[string]store.Revision // scope + "/" + object
	subs   []func(store.ConfigChange)
	// putMu serializes this replica's writes, so PutRawIf's check of the
	// active revision and its write are one step here.
	putMu sync.Mutex
}

// NewManager returns a manager over st. Call Load before using it.
func NewManager(st store.Store, log *slog.Logger) *Manager {
	if log == nil {
		log = slog.Default()
	}
	return &Manager{st: st, log: log, active: map[string]store.Revision{}}
}

func key(scope, object string) string { return scope + "/" + object }

// RevisionKey is the key under which a snapshot's Revisions, and a
// session's, name the revision of one object in one scope.
func RevisionKey(scope, object string) string { return key(scope, object) }

// Load reads every active revision.
func (m *Manager) Load(ctx context.Context) error {
	revs, err := m.st.ActiveRevisions(ctx, "")
	if err != nil {
		return fmt.Errorf("config: load revisions: %w", err)
	}
	active := make(map[string]store.Revision, len(revs))
	for _, r := range revs {
		active[key(r.Scope, r.Object)] = r
	}
	m.mu.Lock()
	m.active = active
	m.mu.Unlock()
	return nil
}

// Subscribe registers fn to be called after a change has been applied. It
// must be called before Run.
func (m *Manager) Subscribe(fn func(store.ConfigChange)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.subs = append(m.subs, fn)
}

// Run applies config changes as they are activated, until ctx ends. This is
// the hot reload: no restart, no redeploy.
func (m *Manager) Run(ctx context.Context) error {
	ch, err := m.st.WatchConfig(ctx)
	if err != nil {
		return fmt.Errorf("config: watch: %w", err)
	}
	for c := range ch {
		if c.Scope == "*" {
			// The watch connection was lost: reload whatever was missed.
			if err := m.Load(ctx); err != nil {
				m.log.Error("config reload failed", "err", err)
				continue
			}
		} else {
			rev, err := m.st.GetRevision(ctx, c.RevisionID)
			if err != nil {
				m.log.Error("config change names an unknown revision", "revision", c.RevisionID, "err", err)
				continue
			}
			m.mu.Lock()
			m.active[key(rev.Scope, rev.Object)] = *rev
			m.mu.Unlock()
			m.log.Info("config reloaded", "scope", c.Scope, "object", c.Object, "revision", c.RevisionID)
		}
		m.mu.RLock()
		subs := append([]func(store.ConfigChange){}, m.subs...)
		m.mu.RUnlock()
		for _, fn := range subs {
			fn(c)
		}
	}
	return ctx.Err()
}

// get decodes the active revision of an object into v and reports whether
// there is one.
func (m *Manager) get(scope, object string, v any) (string, bool) {
	m.mu.RLock()
	rev, ok := m.active[key(scope, object)]
	m.mu.RUnlock()
	if !ok {
		return "", false
	}
	if err := json.Unmarshal(rev.Content, v); err != nil {
		m.log.Error("stored config object does not decode", "scope", scope, "object", object, "revision", rev.ID, "err", err)
		return "", false
	}
	return rev.ID, true
}

// Snapshot is the config one session runs with.
type Snapshot struct {
	Repo         string              `json:"repo,omitempty"`
	Models       ModelSettings       `json:"models"`
	MergePolicy  MergePolicy         `json:"merge_policy"`
	Egress       EgressLimits        `json:"egress"`
	Activation   ActivationPolicy    `json:"activation"`
	SkillsSource SkillsSourceSetting `json:"skills_source"`
	Repos        Repos               `json:"repos"`
	RBAC         RBAC                `json:"rbac"`
	Memory       MemorySettings      `json:"memory"`
	Plan         PlanSettings        `json:"plan"`
	Agents       AgentSettings       `json:"agents"`
	MCP          MCPSettings         `json:"mcp"`
	// Revisions are the revision IDs the snapshot was built from, by
	// "scope/object".
	Revisions map[string]string `json:"revisions"`
}

// Snapshot resolves the config for a repository: its own overrides first,
// then the org's. An empty repo gives the org's config.
func (m *Manager) Snapshot(repo string) *Snapshot {
	s := &Snapshot{Repo: repo, Revisions: map[string]string{}}
	read := func(object string, v any, repoOverride bool) {
		if repoOverride && repo != "" {
			if id, ok := m.get(store.RepoScope(repo), object, v); ok {
				// An override that says "inherit" is no override.
				if mp, isPolicy := v.(*MergePolicy); !isPolicy || !mp.Inherit {
					s.Revisions[key(store.RepoScope(repo), object)] = id
					return
				}
				*v.(*MergePolicy) = MergePolicy{}
			}
		}
		if id, ok := m.get(store.ScopeOrg, object, v); ok {
			s.Revisions[key(store.ScopeOrg, object)] = id
		}
	}
	read(ObjModels, &s.Models, false)
	read(ObjMergePolicy, &s.MergePolicy, true)
	read(ObjEgress, &s.Egress, true)
	read(ObjActivation, &s.Activation, false)
	read(ObjSkillsSource, &s.SkillsSource, false)
	read(ObjRepos, &s.Repos, false)
	read(ObjRBAC, &s.RBAC, false)
	read(ObjPlan, &s.Plan, true)
	// Memory: the org's settings, with the repository's learning switch
	// over them. Identities and the personal switch are the org's alone.
	read(ObjMemory, &s.Memory, false)
	if repo != "" {
		var over MemorySettings
		if id, ok := m.get(store.RepoScope(repo), ObjMemory, &over); ok {
			s.Memory.overlay(over)
			s.Revisions[key(store.RepoScope(repo), ObjMemory)] = id
		}
	}
	// Agents: the org's object with the repository's laid over it key by key.
	var agentRevs map[string]string
	s.Agents, agentRevs = m.agentsAt(repo, func(scope string) (AgentSettings, string) {
		var v AgentSettings
		id, _ := m.get(scope, ObjAgents, &v)
		return v, id
	})
	maps.Copy(s.Revisions, agentRevs)
	// MCP servers: the org's, with the repository's added or replacing by name.
	var mcpRevs map[string]string
	s.MCP, mcpRevs = m.mcpAt(repo, func(scope string) (MCPSettings, string) {
		var v MCPSettings
		id, _ := m.get(scope, ObjMCP, &v)
		return v, id
	})
	maps.Copy(s.Revisions, mcpRevs)
	s.MergePolicy.ApplyDefaults()
	// auto_merge is opt-in per repository, by an admin.
	if s.MergePolicy.Mode == MergeAuto && !s.Repos.Repos[repo].AllowAutoMerge {
		s.MergePolicy.Mode = MergeAsk
	}
	return s
}

// RepoEnabled reports whether the factory works on repo.
func (s *Snapshot) RepoEnabled(repo string) bool { return s.Repos.Repos[repo].Enabled }

// SkillAllowed reports whether a repository may use a skill.
func (s *Snapshot) SkillAllowed(repo, skill string) bool {
	e := s.Repos.Repos[repo]
	if len(e.Skills) == 0 {
		return true
	}
	for _, n := range e.Skills {
		if n == skill {
			return true
		}
	}
	return false
}

// ScopedSkill is a dashboard-managed skill of one scope.
type ScopedSkill struct {
	Scope    string
	Name     string
	Revision string
	Files    map[string]string
	Deleted  bool
}

// Skills returns the dashboard-managed skills of a scope, by name.
func (m *Manager) Skills(scope string) map[string]ScopedSkill {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := map[string]ScopedSkill{}
	for _, rev := range m.active {
		if rev.Scope != scope || !strings.HasPrefix(rev.Object, ObjSkillPrefix) {
			continue
		}
		var f SkillFiles
		if json.Unmarshal(rev.Content, &f) != nil {
			continue
		}
		name := strings.TrimPrefix(rev.Object, ObjSkillPrefix)
		out[name] = ScopedSkill{Scope: scope, Name: name, Revision: rev.ID, Files: f.Files, Deleted: f.Deleted}
	}
	return out
}

// ScopedSchedule is a schedule with the scope that defines it.
type ScopedSchedule struct {
	Scope string `json:"scope"`
	Schedule
}

// Key identifies the schedule's run state.
func (s ScopedSchedule) Key() string { return s.Scope + "/" + s.Name }

// Schedules returns every schedule of every scope.
func (m *Manager) Schedules() []ScopedSchedule {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []ScopedSchedule
	for _, rev := range m.active {
		if rev.Object != ObjSchedules {
			continue
		}
		var s Schedules
		if json.Unmarshal(rev.Content, &s) != nil {
			continue
		}
		for _, sc := range s.Schedules {
			out = append(out, ScopedSchedule{Scope: rev.Scope, Schedule: sc})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key() < out[j].Key() })
	return out
}

// Improvement returns the self-improvement settings of one scope, with the
// defaults applied. Each scope has its own object: a repository does not
// inherit the org's, so turning it on for the org proposes for the org's
// skills only.
func (m *Manager) Improvement(scope string) ImprovementSettings {
	var v ImprovementSettings
	m.get(scope, ObjImprovement, &v)
	v.ApplyDefaults()
	return v
}

// ImprovementScopes returns the scopes where self-improvement is turned on,
// sorted.
func (m *Manager) ImprovementScopes() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []string
	for _, rev := range m.active {
		if rev.Object != ObjImprovement {
			continue
		}
		var v ImprovementSettings
		if json.Unmarshal(rev.Content, &v) == nil && v.Enabled {
			out = append(out, rev.Scope)
		}
	}
	sort.Strings(out)
	return out
}

// Active returns the active revision of an object.
func (m *Manager) Active(scope, object string) (store.Revision, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	r, ok := m.active[key(scope, object)]
	return r, ok
}

// ActiveAll returns every active revision, sorted by scope and object.
func (m *Manager) ActiveAll() []store.Revision {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]store.Revision, 0, len(m.active))
	for _, r := range m.active {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return key(out[i].Scope, out[i].Object) < key(out[j].Scope, out[j].Object) })
	return out
}

// ErrUnchanged is returned by Put when the content equals the active one.
var ErrUnchanged = errors.New("config: unchanged")

// Put validates value as the given object, stores it as a new revision and
// activates it. It returns ErrUnchanged, and writes nothing, when the object
// already has exactly this content.
func (m *Manager) Put(ctx context.Context, scope, object string, value any, author, message string) (*store.Revision, error) {
	content, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return m.PutRaw(ctx, scope, object, content, author, message)
}

// PutRaw is Put for content that is already JSON.
func (m *Manager) PutRaw(ctx context.Context, scope, object string, content json.RawMessage, author, message string) (*store.Revision, error) {
	m.putMu.Lock()
	defer m.putMu.Unlock()
	return m.putRaw(ctx, scope, object, content, author, message)
}

// PutRawIf is PutRaw for a change made from the revision base: when the
// object's active revision is another one (or the object has one and base
// is ""), someone else changed it since base was read, and it returns
// store.ErrConflict and writes nothing. The active revision is read from
// the store, not this replica's cache; writes are serialized within one
// replica only, so two replicas writing one object in the same instant can
// both pass the check.
func (m *Manager) PutRawIf(ctx context.Context, base, scope, object string, content json.RawMessage, author, message string) (*store.Revision, error) {
	m.putMu.Lock()
	defer m.putMu.Unlock()
	var cur string
	switch rev, err := m.st.ActiveRevision(ctx, scope, object); {
	case errors.Is(err, store.ErrNotFound):
	case err != nil:
		return nil, err
	default:
		cur = rev.ID
	}
	if cur != base {
		return nil, fmt.Errorf("%w: %s %s is at revision %s, not %s", store.ErrConflict, scope, object, orNone(cur), orNone(base))
	}
	return m.putRaw(ctx, scope, object, content, author, message)
}

func orNone(id string) string {
	if id == "" {
		return "(none)"
	}
	return id
}

func (m *Manager) putRaw(ctx context.Context, scope, object string, content json.RawMessage, author, message string) (*store.Revision, error) {
	if scope != store.ScopeOrg && !strings.HasPrefix(scope, "repo:") {
		return nil, fmt.Errorf("config: scope %q is not org or repo:<id>", scope)
	}
	if _, err := DecodeObject(object, content); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if cur, ok := m.Active(scope, object); ok && jsonEqual(cur.Content, content) {
		return &cur, ErrUnchanged
	}
	rev, err := m.st.PutRevision(ctx, store.Revision{Scope: scope, Object: object, Content: content, Author: author, Message: message}, true)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.active[key(scope, object)] = *rev
	m.mu.Unlock()
	m.audit(ctx, author, "config.activate", rev, message)
	return rev, nil
}

// Rollback activates an earlier revision of an object.
func (m *Manager) Rollback(ctx context.Context, revisionID, actor string) (*store.Revision, error) {
	rev, err := m.st.ActivateRevision(ctx, revisionID)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.active[key(rev.Scope, rev.Object)] = *rev
	m.mu.Unlock()
	m.audit(ctx, actor, "config.rollback", rev, "")
	return rev, nil
}

func (m *Manager) audit(ctx context.Context, actor, action string, rev *store.Revision, message string) {
	detail, _ := json.Marshal(map[string]string{"revision": rev.ID, "parent": rev.ParentID, "message": message})
	if err := m.st.AppendAudit(ctx, store.AuditEntry{Actor: actor, Action: action, Target: key(rev.Scope, rev.Object), Detail: detail}); err != nil {
		m.log.Error("audit write failed", "action", action, "err", err)
	}
}

func jsonEqual(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	ca, _ := json.Marshal(x)
	cb, _ := json.Marshal(y)
	return bytes.Equal(ca, cb)
}

// Seed writes the initial day-2 state from kojo.yaml. It only creates
// objects that do not exist yet, so it is safe on every start: after the
// first one the dashboard owns these values.
func (m *Manager) Seed(ctx context.Context, b *Boot, forgeHosts []string) error {
	mp := MergePolicy{Mode: b.Defaults.MergePolicy}
	mp.ApplyDefaults()
	admins := RBAC{Users: map[string][]string{}}
	for _, email := range b.Server.Auth.Admins {
		admins.Users[strings.ToLower(email)] = []string{RoleAdmin}
	}
	egress := DefaultEgress(forgeHosts)
	egress.AllowedCredentials = b.ForgeNames()
	if egress.AllowedCredentials == nil {
		egress.AllowedCredentials = []string{}
	}
	seeds := []struct {
		object string
		value  any
	}{
		{ObjModels, ModelSettings{Tiers: b.Models.Tiers, Budgets: b.Models.Budgets}},
		{ObjMergePolicy, mp},
		{ObjEgress, egress},
		{ObjActivation, ActivationPolicy{RequireEval: b.Seed.Activation.RequireEval, MinEvalPassRate: b.Seed.Activation.MinEvalPassRate}},
		{ObjSkillsSource, SkillsSourceSetting{Org: b.Seed.SkillsSource.Org, Repo: b.Seed.SkillsSource.Repo, SkillsRepo: b.Defaults.SkillsRepo}},
		{ObjRepos, Repos{Repos: map[string]RepoEntry{}}},
		{ObjRBAC, admins},
		{ObjSchedules, Schedules{Schedules: []Schedule{}}},
		// Empty means the defaults: learning and per-person memory on.
		{ObjMemory, MemorySettings{}},
		// Self-improvement is off until an admin turns it on.
		{ObjImprovement, ImprovementSettings{}},
		// Empty means the default: reports for public repositories only.
		{ObjReports, ReportSettings{}},
		// Empty means the defaults: flags offered, the curator off.
		{ObjKnowledge, KnowledgeSettings{}},
		// A plan only when a request asks for one.
		{ObjPlan, PlanSettings{Mode: PlanOff}},
		// No team or repository limit until an admin sets one.
		{ObjLimits, Limits{}},
	}
	for _, s := range seeds {
		if _, ok := m.Active(store.ScopeOrg, s.object); ok {
			continue
		}
		if s.object == ObjSkillsSource && b.Seed.SkillsSource.Org == "git" && b.Defaults.SkillsRepo == "" {
			return errors.New("config: seed.skills_source.org is git but defaults.skills_repo is not set")
		}
		if _, err := m.Put(ctx, store.ScopeOrg, s.object, s.value, "seed", "initial value from kojo.yaml"); err != nil {
			return fmt.Errorf("config: seed %s: %w", s.object, err)
		}
	}
	return nil
}

// Export is the full runtime config as a document: what `kojo config export`
// writes and `kojo config apply` reads.
type Export struct {
	Version int            `json:"version" yaml:"version"`
	Objects []ExportObject `json:"objects" yaml:"objects"`
}

// ExportObject is one active config object.
type ExportObject struct {
	Scope   string `json:"scope" yaml:"scope"`
	Object  string `json:"object" yaml:"object"`
	Content any    `json:"content" yaml:"content"`
}

// Export returns every active object.
func (m *Manager) Export() (*Export, error) {
	out := &Export{Version: 1}
	for _, rev := range m.ActiveAll() {
		var content any
		if err := json.Unmarshal(rev.Content, &content); err != nil {
			return nil, fmt.Errorf("config: %s: %w", key(rev.Scope, rev.Object), err)
		}
		out.Objects = append(out.Objects, ExportObject{Scope: rev.Scope, Object: rev.Object, Content: content})
	}
	return out, nil
}

// ApplyResult says what Apply did to one object.
type ApplyResult struct {
	Scope    string `json:"scope"`
	Object   string `json:"object"`
	Revision string `json:"revision,omitempty"`
	Changed  bool   `json:"changed"`
}

// Apply loads an export: every object that differs from the active one
// becomes a new active revision. Everything is validated before anything is
// written. With dryRun nothing is written at all.
func (m *Manager) Apply(ctx context.Context, e *Export, author string, dryRun bool) ([]ApplyResult, error) {
	if e.Version != 1 {
		return nil, fmt.Errorf("config: export version %d is not supported", e.Version)
	}
	contents := make([]json.RawMessage, len(e.Objects))
	var errs []error
	for i, o := range e.Objects {
		b, err := json.Marshal(o.Content)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		contents[i] = b
		if _, err := DecodeObject(o.Object, b); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", key(o.Scope, o.Object), err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("config: nothing applied: %w", err)
	}
	var out []ApplyResult
	for i, o := range e.Objects {
		res := ApplyResult{Scope: o.Scope, Object: o.Object}
		cur, ok := m.Active(o.Scope, o.Object)
		if ok && jsonEqual(cur.Content, contents[i]) {
			res.Revision = cur.ID
			out = append(out, res)
			continue
		}
		res.Changed = true
		if !dryRun {
			rev, err := m.PutRaw(ctx, o.Scope, o.Object, contents[i], author, "kojo config apply")
			if err != nil {
				return out, err
			}
			res.Revision = rev.ID
		}
		out = append(out, res)
	}
	return out, nil
}

// SnapshotAt rebuilds the snapshot a session started with from the revision
// IDs it recorded, so a resumed session keeps its config even if the
// dashboard changed it meanwhile. Revisions that cannot be read fall back to
// the active ones.
func (m *Manager) SnapshotAt(ctx context.Context, repo string, revisions map[string]string) *Snapshot {
	s := m.Snapshot(repo)
	// The memory settings are built from up to two revisions (the org's and
	// the repository's), so the pinned ones are collected and applied after
	// the loop.
	pinnedMemory := map[string]*store.Revision{}
	pinnedAgents := map[string]*store.Revision{}
	pinnedMCP := map[string]*store.Revision{}
	for k, id := range revisions {
		if s.Revisions[k] == id {
			continue
		}
		rev, err := m.st.GetRevision(ctx, id)
		if err != nil {
			m.log.Warn("a session's config revision is gone, using the active one", "object", k, "revision", id, "err", err)
			continue
		}
		var target any
		switch rev.Object {
		case ObjModels:
			target = &s.Models
		case ObjMergePolicy:
			s.MergePolicy = MergePolicy{}
			target = &s.MergePolicy
		case ObjEgress:
			s.Egress = EgressLimits{}
			target = &s.Egress
		case ObjActivation:
			target = &s.Activation
		case ObjSkillsSource:
			target = &s.SkillsSource
		case ObjRepos:
			s.Repos = Repos{}
			target = &s.Repos
		case ObjRBAC:
			s.RBAC = RBAC{}
			target = &s.RBAC
		case ObjMemory:
			pinnedMemory[rev.Scope] = rev
			continue
		case ObjPlan:
			s.Plan = PlanSettings{}
			target = &s.Plan
		case ObjAgents:
			pinnedAgents[rev.Scope] = rev
			continue
		case ObjMCP:
			pinnedMCP[rev.Scope] = rev
			continue
		default:
			continue
		}
		if json.Unmarshal(rev.Content, target) == nil {
			s.Revisions[k] = id
		}
	}
	if len(pinnedMemory) > 0 {
		pick := func(scope string) MemorySettings {
			var v MemorySettings
			if rev, ok := pinnedMemory[scope]; ok && json.Unmarshal(rev.Content, &v) == nil {
				s.Revisions[key(scope, ObjMemory)] = rev.ID
				return v
			}
			m.get(scope, ObjMemory, &v)
			return v
		}
		s.Memory = pick(store.ScopeOrg)
		if repo != "" {
			s.Memory.overlay(pick(store.RepoScope(repo)))
		}
	}
	if len(pinnedAgents) > 0 {
		var agentRevs map[string]string
		s.Agents, agentRevs = m.agentsAt(repo, func(scope string) (AgentSettings, string) {
			var v AgentSettings
			if rev, ok := pinnedAgents[scope]; ok && json.Unmarshal(rev.Content, &v) == nil {
				return v, rev.ID
			}
			id, _ := m.get(scope, ObjAgents, &v)
			return v, id
		})
		maps.Copy(s.Revisions, agentRevs)
	}
	if len(pinnedMCP) > 0 {
		var mcpRevs map[string]string
		s.MCP, mcpRevs = m.mcpAt(repo, func(scope string) (MCPSettings, string) {
			var v MCPSettings
			if rev, ok := pinnedMCP[scope]; ok && json.Unmarshal(rev.Content, &v) == nil {
				return v, rev.ID
			}
			id, _ := m.get(scope, ObjMCP, &v)
			return v, id
		})
		maps.Copy(s.Revisions, mcpRevs)
	}
	s.MergePolicy.ApplyDefaults()
	if s.MergePolicy.Mode == MergeAuto && !s.Repos.Repos[repo].AllowAutoMerge {
		s.MergePolicy.Mode = MergeAsk
	}
	return s
}

// AgentsFor puts into s the settings/agents a session of repo reads: the
// repository's object laid over the org's, whatever repository s is of. It
// is for a session that has no repository and still runs a skill as that
// repository's sessions would: the eval of a draft of its scope. pinned
// holds the revisions an earlier call recorded in s.Revisions, which a
// session in flight keeps; nil reads the active ones. A pinned revision
// that is gone gives way to the active one, as in SnapshotAt.
func (m *Manager) AgentsFor(ctx context.Context, s *Snapshot, repo string, pinned map[string]string) {
	var revs map[string]string
	s.Agents, revs = m.agentsAt(repo, func(scope string) (AgentSettings, string) {
		var v AgentSettings
		active, _ := m.get(scope, ObjAgents, &v)
		id := pinned[key(scope, ObjAgents)]
		if id == "" || id == active {
			return v, active
		}
		rev, err := m.st.GetRevision(ctx, id)
		var old AgentSettings
		if err == nil {
			err = json.Unmarshal(rev.Content, &old)
		}
		if err != nil {
			m.log.Warn("a session's config revision is gone, using the active one", "object", key(scope, ObjAgents), "revision", id, "err", err)
			return v, active
		}
		return old, id
	})
	maps.Copy(s.Revisions, revs)
}
