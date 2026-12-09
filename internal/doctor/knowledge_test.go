package doctor_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/doctor"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
	"github.com/xavidop/kojo/internal/surfaces/chat"
	"github.com/xavidop/kojo/internal/surfaces/forge"
	"github.com/xavidop/kojo/internal/surfaces/forge/forgetest"
)

const (
	kApi = "forgejo/acme/api"
	kWeb = "forgejo/acme/web"
)

// knowledgeRig is a store and a configuration seeded the way the other
// doctor tests do.
type knowledgeRig struct {
	st  *memory.Store
	cfg *config.Manager
}

func newKnowledgeRig(t *testing.T) *knowledgeRig {
	t.Helper()
	st := memory.New()
	cfg := config.NewManager(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, cfg.Load(context.Background()))
	return &knowledgeRig{st: st, cfg: cfg}
}

func (g *knowledgeRig) put(t *testing.T, scope, obj string, v any) {
	t.Helper()
	_, err := g.cfg.Put(context.Background(), scope, obj, v, "test", "")
	require.NoError(t, err)
}

func (g *knowledgeRig) repos(t *testing.T, ids ...string) {
	m := map[string]config.RepoEntry{}
	for _, id := range ids {
		m[id] = config.RepoEntry{Enabled: true}
	}
	g.put(t, store.ScopeOrg, config.ObjRepos, config.Repos{Repos: m})
}

func ptr[T any](v T) *T { return &v }

func (g *knowledgeRig) run(d doctor.Deps) *doctor.Report {
	d.Config, d.Store = g.cfg, g.st
	if d.Boot == nil {
		d.Boot = &config.Boot{}
	}
	return doctor.Run(context.Background(), d)
}

// knowledgeLines are the report's lines of the check, as "name|status|detail".
func knowledgeLines(r *doctor.Report) []string {
	var out []string
	for _, c := range r.Checks {
		if c.Name == "knowledge" || strings.HasPrefix(c.Name, "knowledge ") {
			out = append(out, c.Name+"|"+c.Status+"|"+c.Detail)
		}
	}
	return out
}

func hasLine(lines []string, name, status, contains string) bool {
	for _, l := range lines {
		p := strings.SplitN(l, "|", 3)
		if p[0] == name && p[1] == status && strings.Contains(p[2], contains) {
			return true
		}
	}
	return false
}

type tokenChat struct {
	chat.Adapter
	name string
}

func (c tokenChat) Name() string                { return c.name }
func (c tokenChat) Check(context.Context) error { return nil }

var embedder = &config.ModelRef{Provider: "mock", Model: "replay"}

func urlServer(tools ...string) config.MCPServer {
	return config.MCPServer{URL: "https://127.0.0.1:1/mcp", Tools: tools}
}

func TestKnowledgeCheckSkippedWithoutConfiguration(t *testing.T) {
	r := doctor.Run(context.Background(), doctor.Deps{Boot: &config.Boot{}})
	assert.True(t, hasLine(knowledgeLines(r), "knowledge", doctor.Skip, "no configuration loaded"), "%v", knowledgeLines(r))
}

func TestKnowledgeCheckOKWhenCurationIsOff(t *testing.T) {
	g := newKnowledgeRig(t)
	lines := knowledgeLines(g.run(doctor.Deps{}))
	assert.Equal(t, []string{"knowledge|ok|curation is off; flags are recorded"}, lines)
}

func TestKnowledgeCheckFlagsOff(t *testing.T) {
	g := newKnowledgeRig(t)
	g.put(t, store.ScopeOrg, config.ObjKnowledge, config.KnowledgeSettings{Flags: ptr(false)})
	lines := knowledgeLines(g.run(doctor.Deps{}))
	assert.True(t, hasLine(lines, "knowledge", doctor.OK, "flags are off"), "%v", lines)
	assert.False(t, hasLine(lines, "knowledge", doctor.OK, "flags are recorded"), "%v", lines)
}

func TestKnowledgeCheckCountsCuratedScopes(t *testing.T) {
	g := newKnowledgeRig(t)
	g.repos(t, kApi, kWeb)
	g.put(t, store.ScopeOrg, config.ObjKnowledge, config.KnowledgeSettings{Curate: config.CurateSettings{
		Enabled: ptr(true), Notify: "slack:C1"}})
	g.put(t, store.RepoScope(kWeb), config.ObjKnowledge, config.KnowledgeSettings{Curate: config.CurateSettings{Enabled: ptr(false)}})
	r := g.run(doctor.Deps{Boot: &config.Boot{Models: config.Models{Embedder: embedder}},
		Chats: map[string]chat.Adapter{"slack": tokenChat{name: "slack"}}})
	lines := knowledgeLines(r)
	assert.True(t, hasLine(lines, "knowledge", doctor.OK, "2 scope(s) curated"), "%v", lines)
	for _, l := range lines {
		assert.NotContains(t, l, "|warn|", "nothing is wrong here: %v", lines)
	}
}

func TestKnowledgeCheckFailsForASourceThatIsNotAURLServer(t *testing.T) {
	g := newKnowledgeRig(t)
	g.repos(t, kApi)
	g.put(t, store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
		"wiki":  urlServer("search"),
		"local": {Command: []string{"srv"}, Tools: []string{"*"}},
	}})
	g.put(t, store.ScopeOrg, config.ObjKnowledge, config.KnowledgeSettings{Curate: config.CurateSettings{
		Sources: []config.CurateSource{{Server: "wiki", Tools: []string{"search"}}, {Server: "local"}, {Server: "ghost"}}}})
	// The repository's sources are checked against its own servers.
	g.put(t, store.RepoScope(kApi), config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{"notes": urlServer("*")}})
	g.put(t, store.RepoScope(kApi), config.ObjKnowledge, config.KnowledgeSettings{Curate: config.CurateSettings{
		Sources: []config.CurateSource{{Server: "notes"}, {Server: "wiki", Tools: []string{"delete"}}}}})
	r := g.run(doctor.Deps{})
	lines := knowledgeLines(r)
	assert.False(t, r.OK)
	var org, repo int
	for _, l := range lines {
		switch {
		case strings.HasPrefix(l, "knowledge|fail|"):
			org++
		case strings.HasPrefix(l, "knowledge "+kApi+"|fail|"):
			repo++
		}
	}
	assert.Equal(t, 2, org, "one line per failing org source: %v", lines)
	assert.Equal(t, 1, repo, "wiki is the org's, not the repository's server: %v", lines)
	assert.True(t, hasLine(lines, "knowledge", doctor.Fail, "local"), "%v", lines)
	assert.True(t, hasLine(lines, "knowledge", doctor.Fail, "ghost"), "%v", lines)
	assert.True(t, hasLine(lines, "knowledge "+kApi, doctor.Fail, "wiki"), "%v", lines)
}

// A source with no tools list gives the curator every tool its server's
// entry offers, write tools included: one warning per such source, the
// org's on the install's line and a repository's on its own. A source
// that names no url server fails instead, without the warning.
func TestKnowledgeCheckWarnsForASourceWithoutTools(t *testing.T) {
	g := newKnowledgeRig(t)
	g.repos(t, kApi, kWeb)
	g.put(t, store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
		"wiki":    urlServer("*"),
		"tracker": urlServer("*"),
	}})
	g.put(t, store.ScopeOrg, config.ObjKnowledge, config.KnowledgeSettings{Curate: config.CurateSettings{
		Sources: []config.CurateSource{{Server: "wiki"}, {Server: "tracker", Tools: []string{"search"}}, {Server: "ghost"}}}})
	g.put(t, store.RepoScope(kApi), config.ObjKnowledge, config.KnowledgeSettings{Curate: config.CurateSettings{
		Sources: []config.CurateSource{{Server: "tracker"}}}})
	lines := knowledgeLines(g.run(doctor.Deps{}))
	const said = "lists no tools: the curator is given every tool the server's entry in settings/mcp offers, write tools included"
	assert.True(t, hasLine(lines, "knowledge", doctor.Warn, "the source wiki "+said), "%v", lines)
	assert.True(t, hasLine(lines, "knowledge "+kApi, doctor.Warn, "the source tracker "+said), "%v", lines)
	var warned []string
	for _, l := range lines {
		if strings.Contains(l, said) {
			warned = append(warned, strings.SplitN(l, "|", 2)[0])
		}
	}
	assert.Equal(t, []string{"knowledge", "knowledge " + kApi}, warned,
		"a source with tools, a source that is no server and a repository without sources are not warned about")
	for _, l := range lines {
		if strings.Contains(l, said) {
			assert.Contains(t, l, "a tools list of read tools keeps it to reading")
		}
	}
}

func TestKnowledgeCheckWarnsForCurationWithNoNotify(t *testing.T) {
	g := newKnowledgeRig(t)
	g.put(t, store.ScopeOrg, config.ObjKnowledge, config.KnowledgeSettings{Curate: config.CurateSettings{Enabled: ptr(true)}})
	lines := knowledgeLines(g.run(doctor.Deps{Boot: &config.Boot{Models: config.Models{Embedder: embedder}}}))
	assert.True(t, hasLine(lines, "knowledge", doctor.Warn, "nobody is told when a proposal waits"), "%v", lines)
}

func TestKnowledgeCheckWarnsForANoNotifyRepositoryOnlyWhereItDiffers(t *testing.T) {
	g := newKnowledgeRig(t)
	g.repos(t, kApi, kWeb)
	// The org curates with no notify (said once); api inherits it; web
	// turns curation off.
	g.put(t, store.ScopeOrg, config.ObjKnowledge, config.KnowledgeSettings{Curate: config.CurateSettings{Enabled: ptr(true)}})
	g.put(t, store.RepoScope(kWeb), config.ObjKnowledge, config.KnowledgeSettings{Curate: config.CurateSettings{Enabled: ptr(false)}})
	lines := knowledgeLines(g.run(doctor.Deps{Boot: &config.Boot{Models: config.Models{Embedder: embedder}}}))
	n := 0
	for _, l := range lines {
		if strings.Contains(l, "nobody is told") {
			n++
		}
	}
	assert.Equal(t, 1, n, "%v", lines)

	// Org off, a repository on with no notify: the repository's own line.
	g2 := newKnowledgeRig(t)
	g2.repos(t, kApi)
	g2.put(t, store.RepoScope(kApi), config.ObjKnowledge, config.KnowledgeSettings{Curate: config.CurateSettings{Enabled: ptr(true)}})
	lines = knowledgeLines(g2.run(doctor.Deps{Boot: &config.Boot{Models: config.Models{Embedder: embedder}}}))
	assert.True(t, hasLine(lines, "knowledge "+kApi, doctor.Warn, "nobody is told when a proposal waits"), "%v", lines)
}

func TestKnowledgeCheckWarnsWithNoEmbedder(t *testing.T) {
	g := newKnowledgeRig(t)
	g.put(t, store.ScopeOrg, config.ObjKnowledge, config.KnowledgeSettings{Curate: config.CurateSettings{
		Enabled: ptr(true), Notify: "slack:C1"}})
	d := doctor.Deps{Chats: map[string]chat.Adapter{"slack": tokenChat{name: "slack"}}}
	lines := knowledgeLines(g.run(d))
	assert.True(t, hasLine(lines, "knowledge", doctor.Warn, "near duplicates are found by text only"), "%v", lines)

	d.Boot = &config.Boot{Models: config.Models{Embedder: embedder}}
	lines = knowledgeLines(g.run(d))
	assert.False(t, hasLine(lines, "knowledge", doctor.Warn, "near duplicates"), "%v", lines)

	// Curation off: no embedder is needed, nothing is said.
	off := newKnowledgeRig(t)
	assert.False(t, hasLine(knowledgeLines(off.run(doctor.Deps{})), "knowledge", doctor.Warn, "near duplicates"))

	// Only a repository curates: the warning is said all the same.
	repo := newKnowledgeRig(t)
	repo.repos(t, kApi)
	repo.put(t, store.RepoScope(kApi), config.ObjKnowledge, config.KnowledgeSettings{Curate: config.CurateSettings{
		Enabled: ptr(true), Notify: "slack:C1"}})
	lines = knowledgeLines(repo.run(doctor.Deps{Chats: map[string]chat.Adapter{"slack": tokenChat{name: "slack"}}}))
	assert.True(t, hasLine(lines, "knowledge", doctor.Warn, "near duplicates are found by text only"), "%v", lines)
}

func TestKnowledgeCheckWarnsForAChatSurfaceThatIsNotConfigured(t *testing.T) {
	g := newKnowledgeRig(t)
	g.put(t, store.ScopeOrg, config.ObjKnowledge, config.KnowledgeSettings{Curate: config.CurateSettings{
		Enabled: ptr(true), Notify: "teams:C1"}})
	boot := &config.Boot{Models: config.Models{Embedder: embedder}}
	// Two surfaces, none of them teams: "teams" is read as a surface name
	// only when it is one; with several chats a bare channel goes to slack.
	lines := knowledgeLines(g.run(doctor.Deps{Boot: boot, Chats: map[string]chat.Adapter{
		"slack": tokenChat{name: "slack"}, "discord": tokenChat{name: "discord"}}}))
	assert.True(t, hasLine(lines, "knowledge", doctor.OK, "scope(s) curated"), "%v", lines)
	assert.False(t, hasLine(lines, "knowledge", doctor.Warn, "is not configured"), "teams:C1 is a channel on slack: %v", lines)

	// A surface that is named and absent.
	g.put(t, store.ScopeOrg, config.ObjKnowledge, config.KnowledgeSettings{Curate: config.CurateSettings{
		Enabled: ptr(true), Notify: "C1"}})
	lines = knowledgeLines(g.run(doctor.Deps{Boot: boot}))
	assert.True(t, hasLine(lines, "knowledge", doctor.Warn, "slack, which is not configured"), "no chat at all reads as slack: %v", lines)

	lines = knowledgeLines(g.run(doctor.Deps{Boot: boot, Chats: map[string]chat.Adapter{"mattermost": tokenChat{name: "mattermost"}}}))
	assert.False(t, hasLine(lines, "knowledge", doctor.Warn, "is not configured"), "the only surface takes a bare channel: %v", lines)
}

func TestKnowledgeCheckWarnsForGitOnAForgeThatIsNotConfigured(t *testing.T) {
	g := newKnowledgeRig(t)
	g.repos(t, kApi, "github/acme/web")
	g.put(t, store.RepoScope(kApi), config.ObjKnowledge, config.KnowledgeSettings{Git: config.KnowledgeGitPR})
	g.put(t, store.RepoScope("github/acme/web"), config.ObjKnowledge, config.KnowledgeSettings{Git: config.KnowledgeGitPR})
	lines := knowledgeLines(g.run(doctor.Deps{Forges: map[string]forge.Forge{"github": forgetest.New("github")}}))
	assert.True(t, hasLine(lines, "knowledge "+kApi, doctor.Warn, "forgejo is not configured"), "%v", lines)
	assert.False(t, hasLine(lines, "knowledge github/acme/web", doctor.Warn, "not configured"), "%v", lines)
}

func TestKnowledgeCheckWarnsForAnApprovedProposalPastExpire(t *testing.T) {
	g := newKnowledgeRig(t)
	g.repos(t, kApi)
	g.put(t, store.ScopeOrg, config.ObjKnowledge, config.KnowledgeSettings{Curate: config.CurateSettings{
		Enabled: ptr(true), Notify: "slack:C1", Expire: config.Duration(48 * time.Hour)}})
	boot := &config.Boot{Models: config.Models{Embedder: embedder}}
	chats := map[string]chat.Adapter{"slack": tokenChat{name: "slack"}}

	put := func(scope, status string, age time.Duration) string {
		g.st.SetClock(func() time.Time { return time.Now().Add(-age) })
		c := &store.Curation{Scope: scope, Status: status, Git: true}
		require.NoError(t, g.st.PutCuration(context.Background(), c))
		return c.ID
	}
	old := put(store.ScopeOrg, store.CurationApproved, 72*time.Hour)
	g.st.SetClock(time.Now)
	// A repository's proposal of the same age; the repository's own expire
	// is the org's 48h, so it is also late. One proposal is open per scope.
	oldRepo := put(store.RepoScope(kApi), store.CurationApproved, 100*time.Hour)
	g.st.SetClock(time.Now)

	lines := knowledgeLines(g.run(doctor.Deps{Boot: boot, Chats: chats}))
	assert.True(t, hasLine(lines, "knowledge", doctor.Warn, old), "%v", lines)
	assert.True(t, hasLine(lines, "knowledge", doctor.Warn, "its pull request is still open"), "%v", lines)
	assert.True(t, hasLine(lines, "knowledge "+kApi, doctor.Warn, oldRepo), "%v", lines)

	// Within its expire, nothing is said.
	g2 := newKnowledgeRig(t)
	g2.put(t, store.ScopeOrg, config.ObjKnowledge, config.KnowledgeSettings{Curate: config.CurateSettings{
		Enabled: ptr(true), Notify: "slack:C1", Expire: config.Duration(48 * time.Hour)}})
	c := &store.Curation{Scope: store.ScopeOrg, Status: store.CurationApproved, Git: true}
	require.NoError(t, g2.st.PutCuration(context.Background(), c))
	lines = knowledgeLines(g2.run(doctor.Deps{Boot: boot, Chats: chats}))
	assert.False(t, hasLine(lines, "knowledge", doctor.Warn, c.ID), "%v", lines)
}

// failingList is a store whose proposals cannot be listed.
type failingList struct {
	store.Store
}

func (failingList) ListCurations(context.Context, store.CurationFilter) ([]store.Curation, error) {
	return nil, errors.New("connection to 10.0.0.9 refused")
}

func TestKnowledgeCheckSaysWhenProposalsCannotBeRead(t *testing.T) {
	g := newKnowledgeRig(t)
	g.put(t, store.ScopeOrg, config.ObjKnowledge, config.KnowledgeSettings{Curate: config.CurateSettings{
		Enabled: ptr(true), Notify: "slack:C1"}})
	d := doctor.Deps{Config: g.cfg, Store: failingList{g.st}, Boot: &config.Boot{Models: config.Models{Embedder: embedder}},
		Chats: map[string]chat.Adapter{"slack": tokenChat{name: "slack"}}}
	r := doctor.Run(context.Background(), d)
	lines := knowledgeLines(r)
	assert.True(t, hasLine(lines, "knowledge", doctor.Warn, "the proposals could not be read"), "%v", lines)
	assert.True(t, hasLine(lines, "knowledge", doctor.OK, "1 scope(s) curated"), "what could be checked is still reported: %v", lines)
	for _, l := range lines {
		assert.NotContains(t, l, "10.0.0.9", "the store's error goes to the log")
	}
	for _, l := range lines {
		assert.NotContains(t, l, "|fail|", "an unreadable list does not fail the install")
	}
}

func TestKnowledgeCheckLinesAreInAStableOrder(t *testing.T) {
	g := newKnowledgeRig(t)
	g.repos(t, kWeb, kApi, "forgejo/acme/db")
	for _, id := range []string{kWeb, kApi, "forgejo/acme/db"} {
		g.put(t, store.RepoScope(id), config.ObjKnowledge, config.KnowledgeSettings{Git: config.KnowledgeGitPR})
	}
	first := knowledgeLines(g.run(doctor.Deps{}))
	for range 5 {
		assert.Equal(t, first, knowledgeLines(g.run(doctor.Deps{})))
	}
	var names []string
	for _, l := range first {
		names = append(names, strings.SplitN(l, "|", 2)[0])
	}
	assert.Equal(t, "knowledge", names[0])
	assert.Equal(t, []string{"knowledge forgejo/acme/api", "knowledge forgejo/acme/db", "knowledge forgejo/acme/web"}, names[1:])
}
