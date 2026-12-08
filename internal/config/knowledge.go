package config

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/xavidop/kojo/internal/store"
)

// ObjKnowledge is KnowledgeSettings: whether sessions may flag team
// knowledge, when the curator reviews it, which MCP servers it may read, and
// whether a repository's curated knowledge goes to git. A repository takes
// the org's curate keys one by one; its sources and git are its own.
const ObjKnowledge = "settings/knowledge"

// Values of KnowledgeSettings.Git.
const (
	// KnowledgeGitOff keeps a repository's curated knowledge in Postgres.
	KnowledgeGitOff = "off"
	// KnowledgeGitPR makes an approved proposal a pull request that
	// changes the repository's .factory/memory files.
	KnowledgeGitPR = "pull_request"
)

// Bounds and defaults of CurateSettings.
const (
	DefaultCurateEvery    = 168 * time.Hour
	MinCurateEvery        = 24 * time.Hour
	MaxCurateEvery        = 720 * time.Hour
	DefaultCurateCooldown = 24 * time.Hour
	MinCurateCooldown     = time.Hour
	MaxCurateCooldown     = 168 * time.Hour
	DefaultCurateExpire   = 336 * time.Hour
	MinCurateExpire       = 24 * time.Hour
	MaxCurateExpire       = 2160 * time.Hour
	// MaxCurateSources bounds the sources of one scope.
	MaxCurateSources = 8
	// MaxSourceAbout bounds a source's about, in characters.
	MaxSourceAbout = 500
)

// KnowledgeSettings is the settings/knowledge object. Only an admin edits
// it.
type KnowledgeSettings struct {
	// Flags offers flag_knowledge to working sessions: on when unset. Only
	// the organization's object may set it.
	Flags *bool `json:"flags,omitempty" yaml:"flags,omitempty"`
	// Curate is when the curator reviews the scope's team memory.
	Curate CurateSettings `json:"curate,omitzero" yaml:"curate,omitempty"`
	// Git is off (the default) or pull_request: an approved proposal
	// changes the repository's .factory/memory through a pull request.
	// Only a repository's object may set it.
	Git string `json:"git,omitempty" yaml:"git,omitempty"`
}

// CurateSettings is when the curator runs and what it may read.
type CurateSettings struct {
	// Enabled turns the curator on. A pointer, so that a repository's
	// false turns it off under an organization that has it on.
	Enabled *bool `json:"enabled,omitempty" yaml:"enabled,omitempty"`
	// Every is how long after the last pass a new memory starts one:
	// default 168h, 24h to 720h.
	Every Duration `json:"every,omitempty" yaml:"every,omitempty"`
	// Cooldown is the least time between two passes of the scope: default
	// 24h, 1h to 168h.
	Cooldown Duration `json:"cooldown,omitempty" yaml:"cooldown,omitempty"`
	// Expire is how long a proposal waits for a person before it expires:
	// default 336h, 24h to 2160h.
	Expire Duration `json:"expire,omitempty" yaml:"expire,omitempty"`
	// Notify is the chat channel told when a proposal is ready: a channel
	// ID, or surface:channel, as for a schedule.
	Notify string `json:"notify,omitempty" yaml:"notify,omitempty"`
	// Sources are the MCP servers the curator may read. Not inherited: a
	// repository's are its own.
	Sources []CurateSource `json:"sources,omitempty" yaml:"sources,omitempty"`
}

// CurateSource is one MCP server the curator may read: an admin's grant to
// the curator alone, whatever the server's skills list says.
type CurateSource struct {
	// Server names a url server of the scope's settings/mcp.
	Server string `json:"server" yaml:"server"`
	// About says what to look for there, in up to 500 characters.
	About string `json:"about,omitempty" yaml:"about,omitempty"`
	// Tools narrows the server's tools; empty means all it offers.
	Tools []string `json:"tools,omitempty" yaml:"tools,omitempty"`
}

// FlagsOn reports whether flag_knowledge is offered.
func (k KnowledgeSettings) FlagsOn() bool { return k.Flags == nil || *k.Flags }

// GitPR reports whether approved proposals become pull requests.
func (k KnowledgeSettings) GitPR() bool { return k.Git == KnowledgeGitPR }

// On reports whether the curator runs.
func (c CurateSettings) On() bool { return c.Enabled != nil && *c.Enabled }

// EveryOrDefault is Every, 168h when unset.
func (c CurateSettings) EveryOrDefault() time.Duration { return orDefault(c.Every, DefaultCurateEvery) }

// CooldownOrDefault is Cooldown, 24h when unset.
func (c CurateSettings) CooldownOrDefault() time.Duration {
	return orDefault(c.Cooldown, DefaultCurateCooldown)
}

// ExpireOrDefault is Expire, 336h when unset.
func (c CurateSettings) ExpireOrDefault() time.Duration {
	return orDefault(c.Expire, DefaultCurateExpire)
}

func orDefault(d Duration, def time.Duration) time.Duration {
	if d == 0 {
		return def
	}
	return d.D()
}

// Validate checks the durations, git, notify and the sources' shape. Which
// keys a scope may hold is ValidateFor's, and whether the sources are
// servers of the scope is CheckSources'.
func (k KnowledgeSettings) Validate() error {
	var errs []error
	c := k.Curate
	for _, d := range []struct {
		key      string
		v        Duration
		min, max time.Duration
	}{
		{"every", c.Every, MinCurateEvery, MaxCurateEvery},
		{"cooldown", c.Cooldown, MinCurateCooldown, MaxCurateCooldown},
		{"expire", c.Expire, MinCurateExpire, MaxCurateExpire},
	} {
		if d.v != 0 && (d.v.D() < d.min || d.v.D() > d.max) {
			errs = append(errs, fmt.Errorf("curate.%s: %s is outside %s to %s", d.key, d.v.D(), d.min, d.max))
		}
	}
	if c.Notify != "" && !validNotify(c.Notify) {
		errs = append(errs, fmt.Errorf("curate.notify: %q is not a channel (a channel ID, or surface:channel)", c.Notify))
	}
	if len(c.Sources) > MaxCurateSources {
		errs = append(errs, fmt.Errorf("curate.sources: %d entries; at most %d", len(c.Sources), MaxCurateSources))
	}
	seen := map[string]bool{}
	for i, s := range c.Sources {
		where := fmt.Sprintf("curate.sources[%d]", i)
		switch {
		case s.Server == "":
			errs = append(errs, fmt.Errorf("%s.server is required: the name of a url server of settings/mcp", where))
		case !MCPNameRE.MatchString(s.Server):
			errs = append(errs, fmt.Errorf("%s.server: %q is not a server name", where, s.Server))
		case seen[s.Server]:
			errs = append(errs, fmt.Errorf("%s: %s has an earlier entry; one entry per server", where, s.Server))
		}
		seen[s.Server] = true
		if n := utf8.RuneCountInString(s.About); n > MaxSourceAbout {
			errs = append(errs, fmt.Errorf("%s.about is %d characters; at most %d", where, n, MaxSourceAbout))
		}
		for j, t := range s.Tools {
			if t == "" {
				errs = append(errs, fmt.Errorf("%s.tools[%d] is empty", where, j))
			}
		}
	}
	switch k.Git {
	case "", KnowledgeGitOff, KnowledgeGitPR:
	default:
		errs = append(errs, fmt.Errorf("git: %q is not %s or %s", k.Git, KnowledgeGitOff, KnowledgeGitPR))
	}
	return errors.Join(errs...)
}

// ValidateFor checks the keys a scope may hold: flags only the
// organization's object, git only a repository's.
func (k KnowledgeSettings) ValidateFor(scope string) error {
	switch {
	case scope == store.ScopeOrg:
		if k.Git != "" {
			return errors.New("git is a repository's key: set it in the repository's settings/knowledge (scope repo:<forge/owner/name>)")
		}
	case strings.HasPrefix(scope, "repo:"):
		if k.Flags != nil {
			return errors.New("flags is the organization's key: set it in the org scope's settings/knowledge, which every repository follows")
		}
	default:
		return fmt.Errorf("scope %q is not org or repo:<forge/owner/name>", scope)
	}
	return nil
}

// CheckSources checks each source against the MCP servers the scope's
// sessions see: it is a url server (the curator has no sandbox for a
// command server) and offers every tool the source names. It returns one
// error per failing source, in the order of the sources, each naming its
// server, and nil when all pass.
func (k KnowledgeSettings) CheckSources(mcp MCPSettings) []error {
	var errs []error
	for i, s := range k.Curate.Sources {
		where := fmt.Sprintf("curate.sources[%d]", i)
		srv, ok := mcp.Servers[s.Server]
		switch {
		case !ok:
			errs = append(errs, fmt.Errorf("%s: %s is not a server of settings/mcp", where, s.Server))
			continue
		case srv.URL == "":
			errs = append(errs, fmt.Errorf("%s: %s is a command server: the curator has no sandbox to run it in", where, s.Server))
			continue
		}
		var missing []string
		for _, t := range s.Tools {
			if !srv.Allows(t) {
				missing = append(missing, t)
			}
		}
		if len(missing) > 0 {
			errs = append(errs, fmt.Errorf("%s: %s does not offer %s in settings/mcp", where, s.Server, strings.Join(missing, ", ")))
		}
	}
	return errs
}

// overlay applies a repository's curate keys over the org's, key by key.
// Sources are not among them.
func (c *CurateSettings) overlay(repo CurateSettings) {
	if repo.Enabled != nil {
		c.Enabled = repo.Enabled
	}
	if repo.Every != 0 {
		c.Every = repo.Every
	}
	if repo.Cooldown != 0 {
		c.Cooldown = repo.Cooldown
	}
	if repo.Expire != 0 {
		c.Expire = repo.Expire
	}
	if repo.Notify != "" {
		c.Notify = repo.Notify
	}
}

// Knowledge returns the knowledge settings of a repository, or the org's
// for "". They are read live, not pinned to a session's revisions. A
// repository has the org's flags and the org's curate keys with its own
// over them, and its own sources and git, never the org's. A key a scope may
// not hold (a repository's flags, the org's git) counts for nothing, even
// when a revision written past the API's check holds it.
func (m *Manager) Knowledge(repo string) KnowledgeSettings {
	var org KnowledgeSettings
	m.get(store.ScopeOrg, ObjKnowledge, &org)
	org.Git = ""
	if repo == "" {
		return org
	}
	var own KnowledgeSettings
	m.get(store.RepoScope(repo), ObjKnowledge, &own)
	v := KnowledgeSettings{Flags: org.Flags, Curate: org.Curate, Git: own.Git}
	v.Curate.overlay(own.Curate)
	v.Curate.Sources = own.Curate.Sources
	return v
}

// CurateScopes returns the scopes the curator runs for, sorted: org when
// its curate is on, and repo:<id> for each enabled repository whose own
// settings, over the org's, have it on.
func (m *Manager) CurateScopes() []string {
	var out []string
	if m.Knowledge("").Curate.On() {
		out = append(out, store.ScopeOrg)
	}
	var repos Repos
	m.get(store.ScopeOrg, ObjRepos, &repos)
	for id, e := range repos.Repos {
		if e.Enabled && m.Knowledge(id).Curate.On() {
			out = append(out, store.RepoScope(id))
		}
	}
	sort.Strings(out)
	return out
}
