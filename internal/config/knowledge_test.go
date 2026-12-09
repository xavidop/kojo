package config_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
)

// specKnowledge is the example object of the design (§17.11, 7), which holds
// the organization's key and a repository's in one object.
const specKnowledge = `{"flags": true, "curate": {"enabled": false, "every": "168h", "cooldown": "24h", "expire": "336h",
	"notify": "slack:C0123", "sources": [{"server": "notion", "about": "Engineering handbook, the pages under Engineering",
	"tools": ["search", "fetch"]}]}, "git": "off"}`

func decodeKnowledge(body string) (config.KnowledgeSettings, error) {
	v, err := config.DecodeObject(config.ObjKnowledge, []byte(body))
	if err != nil {
		return config.KnowledgeSettings{}, err
	}
	return v.(config.KnowledgeSettings), nil
}

func TestKnowledgeValidate(t *testing.T) {
	sources := func(n int) string {
		list := make([]string, n)
		for i := range list {
			list[i] = fmt.Sprintf(`{"server": "s%d"}`, i)
		}
		return `{"curate": {"sources": [` + strings.Join(list, ",") + `]}}`
	}
	for body, key := range map[string]string{
		`{"curate": {"every": "23h"}}`:                                   "curate.every",
		`{"curate": {"every": "721h"}}`:                                  "curate.every",
		`{"curate": {"cooldown": "59m"}}`:                                "curate.cooldown",
		`{"curate": {"cooldown": "169h"}}`:                               "curate.cooldown",
		`{"curate": {"expire": "23h"}}`:                                  "curate.expire",
		`{"curate": {"expire": "2161h"}}`:                                "curate.expire",
		`{"git": "auto"}`:                                                "git",
		`{"curate": {"sources": [{"about": "the handbook"}]}}`:           "curate.sources[0].server",
		`{"curate": {"sources": [{"server": "Notion"}]}}`:                "curate.sources[0].server",
		`{"curate": {"sources": [{"server": "notion", "tools": [""]}]}}`: "curate.sources[0].tools[0]",
		`{"curate": {"sources": [{"server": "notion", "about": "` + strings.Repeat("a", 501) + `"}]}}`: "curate.sources[0].about",
		`{"curate": {"sources": [{"server": "notion"}, {"server": "notion"}]}}`:                        "curate.sources[1]",
		sources(9):                         "curate.sources",
		`{"curate": {"notify": "slack:"}}`: "curate.notify",
		`{"curate": {"notify": "a b"}}`:    "curate.notify",
	} {
		_, err := decodeKnowledge(body)
		if assert.Error(t, err, body) {
			assert.Contains(t, err.Error(), key, body)
		}
	}
	for _, body := range []string{
		`{"curate": {"enable": true}}`, // a key of no object
		`{"curate": {"sources": [{"server": "notion", "tool": ["search"]}]}}`,
		`{"flags": "no"}`,
	} {
		_, err := decodeKnowledge(body)
		assert.Error(t, err, body)
	}
	_, err := decodeKnowledge(`{"curate": {"sources": [{"server": "notion", "about": "` + strings.Repeat("é", 500) + `"}]}}`)
	assert.NoError(t, err, "about counts characters, not bytes")
	_, err = decodeKnowledge(sources(8))
	assert.NoError(t, err, "eight sources")

	spec, err := decodeKnowledge(specKnowledge)
	require.NoError(t, err, "the spec's example")
	assert.False(t, spec.Curate.On())
	assert.True(t, spec.FlagsOn())
	assert.False(t, spec.GitPR())
	_, err = decodeKnowledge(`{}`)
	assert.NoError(t, err)
	assert.NoError(t, config.KnowledgeSettings{}.Validate(), "the zero value")
}

func TestKnowledgeValidateFor(t *testing.T) {
	off := false
	err := config.KnowledgeSettings{Flags: &off}.ValidateFor("repo:x")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "flags is the organization's key")
	err = config.KnowledgeSettings{Git: config.KnowledgeGitPR}.ValidateFor(store.ScopeOrg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "git is a repository's key")

	assert.NoError(t, config.KnowledgeSettings{Flags: &off}.ValidateFor(store.ScopeOrg))
	assert.NoError(t, config.KnowledgeSettings{Git: config.KnowledgeGitPR}.ValidateFor(store.RepoScope("github/acme/api")))
	assert.NoError(t, config.KnowledgeSettings{}.ValidateFor(store.ScopeOrg))
	assert.NoError(t, config.KnowledgeSettings{}.ValidateFor(store.RepoScope("github/acme/api")))

	spec, err := decodeKnowledge(specKnowledge)
	require.NoError(t, err)
	assert.Error(t, spec.ValidateFor(store.ScopeOrg), "the spec's example has a repository's git")
	assert.Error(t, spec.ValidateFor(store.RepoScope("github/acme/api")), "and the organization's flags")
}

func TestKnowledgeCheckSources(t *testing.T) {
	mcp := config.MCPSettings{Servers: map[string]config.MCPServer{
		"notion":       {URL: "https://mcp.notion.example/mcp", Tools: []string{"search", "fetch", "create_page"}},
		"linear":       {URL: "https://mcp.linear.example/mcp", Tools: []string{"*"}, Skills: []string{"triage"}},
		"github-tools": {Command: []string{"npx", "-y", "@acme/github-mcp@1.4.2"}, Tools: []string{"*"}},
	}}
	bad := config.KnowledgeSettings{Curate: config.CurateSettings{Sources: []config.CurateSource{
		{Server: "confluence"},
		{Server: "notion", Tools: []string{"search"}},
		{Server: "github-tools"},
		{Server: "notion", Tools: []string{"search", "delete_page", "archive"}},
	}}}
	errs := bad.CheckSources(mcp)
	require.Len(t, errs, 3, "one error per failing source")
	assert.Contains(t, errs[0].Error(), "confluence")
	assert.Contains(t, errs[0].Error(), "not a server of settings/mcp")
	assert.Contains(t, errs[1].Error(), "github-tools is a command server: the curator has no sandbox to run it in")
	assert.Contains(t, errs[2].Error(), "notion")
	assert.Contains(t, errs[2].Error(), "delete_page, archive")
	assert.NotContains(t, errs[2].Error(), "search")

	good := config.KnowledgeSettings{Curate: config.CurateSettings{Sources: []config.CurateSource{
		{Server: "notion", Tools: []string{"search", "fetch"}},
		{Server: "linear", Tools: []string{"list_issues"}}, // its skills list is about skills, not the curator
	}}}
	assert.Nil(t, good.CheckSources(mcp))
	assert.Nil(t, config.KnowledgeSettings{}.CheckSources(config.MCPSettings{}))
}

func knowledgeManager(t *testing.T) *config.Manager {
	t.Helper()
	m := config.NewManager(memory.New(), nil)
	require.NoError(t, m.Load(context.Background()))
	return m
}

func putKnowledge(t *testing.T, m *config.Manager, scope, body string) {
	t.Helper()
	k, err := decodeKnowledge(body)
	require.NoError(t, err, body)
	_, err = m.Put(context.Background(), scope, config.ObjKnowledge, k, "test", "")
	require.NoError(t, err)
}

func TestKnowledgeInheritsCurateKeyByKey(t *testing.T) {
	m := knowledgeManager(t)
	const api, web = "github/acme/api", "github/acme/web"
	putKnowledge(t, m, store.ScopeOrg, `{"curate": {"enabled": true, "every": "48h", "notify": "slack:C1", "sources": [{"server": "notion"}]}}`)
	putKnowledge(t, m, store.RepoScope(api), `{"curate": {"cooldown": "2h"}, "git": "pull_request"}`)
	putKnowledge(t, m, store.RepoScope(web), `{"curate": {"enabled": false}}`)

	got := m.Knowledge(api)
	assert.True(t, got.Curate.On(), "the org's enabled")
	assert.Equal(t, 48*time.Hour, got.Curate.EveryOrDefault(), "the org's every")
	assert.Equal(t, 2*time.Hour, got.Curate.CooldownOrDefault(), "the repository's own cooldown")
	assert.Equal(t, 336*time.Hour, got.Curate.ExpireOrDefault(), "the default, which neither sets")
	assert.Equal(t, "slack:C1", got.Curate.Notify)
	assert.Empty(t, got.Curate.Sources, "sources are a grant per scope")
	assert.True(t, got.GitPR())
	assert.True(t, got.FlagsOn())

	org := m.Knowledge("")
	assert.False(t, org.GitPR(), "the org has no git")
	assert.Len(t, org.Curate.Sources, 1)
	assert.Equal(t, 24*time.Hour, org.Curate.CooldownOrDefault())
	assert.False(t, m.Knowledge(web).Curate.On(), "a repository's enabled: false turns it off")
	assert.True(t, m.Knowledge("github/acme/other").Curate.On(), "a repository without an object takes the org's")

	// A repository's flags and the org's git count for nothing, even when
	// written past the API's scope check.
	putKnowledge(t, m, store.ScopeOrg, `{"flags": false, "git": "pull_request"}`)
	putKnowledge(t, m, store.RepoScope(web), `{"flags": true}`)
	assert.False(t, m.Knowledge(api).FlagsOn(), "a repository follows the org's flags: false")
	assert.False(t, m.Knowledge(web).FlagsOn(), "whatever its own object says")
	assert.False(t, m.Knowledge("").GitPR())
	assert.False(t, m.Knowledge("github/acme/other").GitPR())
}

func TestCurateScopes(t *testing.T) {
	m := knowledgeManager(t)
	const a, b, c = "github/acme/a", "github/acme/b", "github/acme/c"
	assert.Empty(t, m.CurateScopes(), "nothing is curated until an admin turns it on")
	_, err := m.Put(context.Background(), store.ScopeOrg, config.ObjRepos, config.Repos{Repos: map[string]config.RepoEntry{
		a: {Enabled: true}, b: {Enabled: true}, c: {Enabled: false},
	}}, "test", "")
	require.NoError(t, err)
	putKnowledge(t, m, store.ScopeOrg, `{"curate": {"enabled": true}}`)
	putKnowledge(t, m, store.RepoScope(b), `{"curate": {"enabled": false}}`)
	assert.Equal(t, []string{store.ScopeOrg, store.RepoScope(a)}, m.CurateScopes())

	putKnowledge(t, m, store.ScopeOrg, `{}`)
	putKnowledge(t, m, store.RepoScope(b), `{"curate": {"enabled": true}}`)
	assert.Equal(t, []string{store.RepoScope(b)}, m.CurateScopes(), "a repository turns it on for itself alone")
}

func TestSeedHasKnowledge(t *testing.T) {
	m := knowledgeManager(t)
	tier := config.Tier{Provider: "mock", Model: "replay"}
	boot := &config.Boot{Models: config.Models{Tiers: map[string]config.Tier{"fast": tier, "strong": tier}}}
	boot.ApplyDefaults()
	require.NoError(t, m.Seed(context.Background(), boot, nil))
	rev, ok := m.Active(store.ScopeOrg, config.ObjKnowledge)
	require.True(t, ok, "seeded")
	assert.JSONEq(t, `{}`, string(rev.Content))
	got := m.Knowledge("")
	assert.True(t, got.FlagsOn(), "flags are on by default")
	assert.False(t, got.Curate.On(), "the curator is off until an admin turns it on")
	assert.Empty(t, m.CurateScopes())
}
