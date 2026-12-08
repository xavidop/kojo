package core

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/agents"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
)

const testRef = "6c1f0e5b9d4a6c1f0e5b9d4a6c1f0e5b9d4a1234"

// Each plugin goes into a directory of its own under the plugins
// directory, named after it, and the CLI gets the plugin's path inside it.
// A name or a path that would leave it fails, however settings/agents let
// it through.
func TestPlanPlugins(t *testing.T) {
	const home = "/home/agent/.kojo/agents/claude-code"
	fetches, dirs, err := planPlugins(home, []config.AgentPlugin{
		{Name: "review", Source: "github.com/acme/review", Ref: testRef, Path: "plugins/review"},
		{Name: "lint", Source: "github.com/acme/lint.git", Ref: testRef},
		{Name: "x", Source: "https://git.example.com:8443/tools/x.git", Ref: testRef, Credential: "tok"},
	})
	require.NoError(t, err)
	assert.Equal(t, []agents.PluginDir{
		{Name: "review", Dir: home + "/plugins/review/plugins/review"},
		{Name: "lint", Dir: home + "/plugins/lint"},
		{Name: "x", Dir: home + "/plugins/x"},
	}, dirs)
	require.Len(t, fetches, 3)
	assert.Equal(t, "https://github.com/acme/review.git", fetches[0].url)
	assert.Equal(t, "github.com", fetches[0].host)
	assert.Equal(t, home+"/plugins/review", fetches[0].dir)
	assert.Equal(t, "https://github.com/acme/lint.git", fetches[1].url, "a .git the source already has is not doubled")
	assert.Equal(t, "https://git.example.com:8443/tools/x.git", fetches[2].url)
	assert.Equal(t, "git.example.com:8443", fetches[2].host, "the fetch policy names the port")

	for name, p := range map[string]config.AgentPlugin{
		"a name that climbs":   {Name: "../x", Source: "github.com/a/b", Ref: testRef},
		"a name with a slash":  {Name: "a/b", Source: "github.com/a/b", Ref: testRef},
		"a name of two dots":   {Name: "..", Source: "github.com/a/b", Ref: testRef},
		"a name of one dot":    {Name: ".", Source: "github.com/a/b", Ref: testRef},
		"an empty name":        {Source: "github.com/a/b", Ref: testRef},
		"a path that climbs":   {Name: "p", Source: "github.com/a/b", Ref: testRef, Path: "a/../../x"},
		"an absolute path":     {Name: "p", Source: "github.com/a/b", Ref: testRef, Path: "/etc"},
		"a source with a user": {Name: "p", Source: "https://me:pw@example.com/p.git", Ref: testRef},
		"an http source":       {Name: "p", Source: "http://example.com/p.git", Ref: testRef},
		"a branch for a ref":   {Name: "p", Source: "github.com/a/b", Ref: "main"},
	} {
		_, _, err := planPlugins(home, []config.AgentPlugin{p})
		assert.Error(t, err, name)
	}
	_, _, err = planPlugins(home, []config.AgentPlugin{
		{Name: "p", Source: "github.com/a/b", Ref: testRef}, {Name: "P", Source: "github.com/a/c", Ref: testRef},
	})
	assert.ErrorContains(t, err, "two plugins are named", "names that differ in case only share a directory on some file systems")
}

// The marker names the list it was written for: another commit, another
// plugin or another path is fetched again.
func TestPluginsMarker(t *testing.T) {
	const home = "/h"
	list := []config.AgentPlugin{{Name: "p", Source: "github.com/a/b", Ref: testRef}}
	m := pluginsMarker(home, list)
	assert.Regexp(t, `^/h/plugins/\.fetched-[0-9a-f]{64}$`, m)
	assert.Equal(t, m, pluginsMarker(home, []config.AgentPlugin{{Name: "p", Source: "github.com/a/b", Ref: testRef}}))
	other := []config.AgentPlugin{{Name: "p", Source: "github.com/a/b", Ref: "1111111111111111111111111111111111111111"}}
	assert.NotEqual(t, m, pluginsMarker(home, other))
	withPath := []config.AgentPlugin{{Name: "p", Source: "github.com/a/b", Ref: testRef, Path: "x"}}
	assert.NotEqual(t, m, pluginsMarker(home, withPath))
}

// repository_plugins applies to a trusted request on the repository's own
// code, never to a fork's, a person's pull request or a narrowed skill.
// (That the org's object cannot turn it on is config.MergeAgents', checked
// end to end in TestRepositoryPluginsOnlyWhenAllowed.)
func TestRepositoryConfig(t *testing.T) {
	on := config.EngineConfig{RepositoryPlugins: true}
	trusted := store.Request{Actor: store.Actor{ID: "ana", Trusted: true}}
	foreign := trusted
	foreign.FollowUp = &store.FollowUp{Branch: "feature", Foreign: true}
	ownFollowUp := trusted
	ownFollowUp.FollowUp = &store.FollowUp{Branch: "kojo/fix"}
	for _, c := range []struct {
		name     string
		cfg      config.EngineConfig
		req      store.Request
		repo     string
		fork     bool
		narrowed bool
		want     bool
	}{
		{name: "on, trusted, own code", cfg: on, req: trusted, repo: "github/acme/a", want: true},
		{name: "a follow-up on kōjō's pull request", cfg: on, req: ownFollowUp, repo: "github/acme/a", want: true},
		{name: "off", req: trusted, repo: "github/acme/a"},
		{name: "untrusted", cfg: on, req: store.Request{Actor: store.Actor{ID: "eve"}}, repo: "github/acme/a"},
		{name: "fork", cfg: on, req: trusted, repo: "github/acme/a", fork: true},
		{name: "person's pull request", cfg: on, req: foreign, repo: "github/acme/a"},
		{name: "narrowed", cfg: on, req: trusted, repo: "github/acme/a", narrowed: true},
		{name: "no repository", cfg: on, req: trusted},
	} {
		assert.Equal(t, c.want, repositoryConfig(c.cfg, c.req, c.repo, c.fork, c.narrowed), c.name)
	}
}

// What runs before a CLI's run (its install, its plugins) takes its time
// from the sandbox's lifetime: a command gets at most what is left before
// the margin, and none runs once nothing is.
func TestBoundedBySandbox(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	now := t0
	r := &run{e: &Engine{SandboxTTL: time.Hour, clock: func() time.Time { return now }}, ses: &store.Session{StartedAt: t0}, st: &state{}}

	d, err := r.boundedBySandbox(5*time.Minute, "fetch")
	require.NoError(t, err)
	assert.Equal(t, 5*time.Minute, d, "no sandbox yet: the command's own bound")

	r.st.Current = "sb-1"
	r.st.Sandboxes = map[string]*sandboxRef{"a": {ID: "sb-1", Created: t0}}
	d, err = r.boundedBySandbox(5*time.Minute, "fetch")
	require.NoError(t, err)
	assert.Equal(t, 5*time.Minute, d, "30 minutes are left")

	now = t0.Add(28 * time.Minute)
	d, err = r.boundedBySandbox(5*time.Minute, "fetch")
	require.NoError(t, err)
	assert.Equal(t, 2*time.Minute, d, "cut to what is left before the margin")

	now = t0.Add(30 * time.Minute)
	_, err = r.boundedBySandbox(5*time.Minute, "fetch the plugins of codex")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no lifetime left")
	assert.Contains(t, err.Error(), "fetch the plugins of codex")
	assert.False(t, isTransient(err), "a retry would find even less time")
}

// A history eval fetches no plugin from the repository's forge: while the
// fetch policy held that host, anything left running in the sandbox could
// read the fix there. Other hosts, and other sessions, fetch as usual.
func TestHistoryEvalsFetchNoPluginFromTheForge(t *testing.T) {
	const home = "/h"
	plan := func(sources ...string) []pluginFetch {
		var list []config.AgentPlugin
		for i, s := range sources {
			list = append(list, config.AgentPlugin{Name: "p" + string(rune('a'+i)), Source: s, Ref: testRef})
		}
		fetches, _, err := planPlugins(home, list)
		require.NoError(t, err)
		return fetches
	}
	for _, c := range []struct {
		name, clone string
		sources     []string
		want        string
	}{
		{name: "github.com on GitHub", clone: "https://github.com/acme/api.git", sources: []string{"https://git.example.com/x.git", "github.com/acme/review"}, want: "pb"},
		{name: "GitHub's content host", clone: "https://github.com/acme/api.git", sources: []string{"https://raw.githubusercontent.com/x.git"}, want: "pa"},
		{name: "the forge on another port", clone: "https://forge.example.com:3000/acme/api.git", sources: []string{"https://forge.example.com:8443/x.git"}, want: "pa"},
		{name: "a subdomain of the forge", clone: "https://forge.example.com/acme/api.git", sources: []string{"https://git.forge.example.com/x.git"}, want: "pa"},
		{name: "another host", clone: "https://gitlab.example.com/acme/api.git", sources: []string{"github.com/acme/review", "https://git.example.com/x.git"}},
	} {
		f, ok := onTheForge(c.clone, plan(c.sources...))
		assert.Equal(t, c.want != "", ok, c.name)
		assert.Equal(t, c.want, f.plugin.Name, c.name)
	}

	ch := engineChoice{Name: "claude-code", Cfg: config.EngineConfig{Plugins: []config.AgentPlugin{{Name: "review", Source: "github.com/acme/review", Ref: testRef}}}}
	r := &run{ses: &store.Session{Request: store.Request{History: &store.HistoryRequest{}}}, st: &state{CloneURL: "https://github.com/acme/api.git"}}
	_, err := r.fetchPlugins(t.Context(), "", nil, ch, home)
	require.Error(t, err, "refused before the sandbox is touched")
	assert.Contains(t, err.Error(), "plugin review of claude-code is fetched from github.com")
	assert.False(t, isTransient(err))
}
