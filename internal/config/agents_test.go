package config_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
)

const sha40 = "6c1f0e5b9d4a6c1f0e5b9d4a6c1f0e5b9d4a1234"

func engineJSON(extra string) string {
	body := `"credential":"anthropic","model":"claude-opus-5-5","price":{"input_per_mtok":5,"output_per_mtok":25,"cached_input_per_mtok":0.5}`
	if extra != "" {
		body += "," + extra
	}
	return `{"engines":{"claude-code":{` + body + `}}}`
}

func TestAgentSettingsValidate(t *testing.T) {
	bad := map[string]string{
		"an unknown engine key":     `{"engines":{"copilot":{"credential":"c","model":"m","price":{}}}}`,
		"kojo as an entry":          `{"engines":{"kojo":{"credential":"c","model":"m","price":{}}}}`,
		"an unknown default":        `{"default":"copilot"}`,
		"an unknown skill engine":   `{"skills":{"fix-bug":"copilot"}}`,
		"no credential":             `{"engines":{"codex":{"model":"m","price":{}}}}`,
		"no model":                  `{"engines":{"codex":{"credential":"c","price":{}}}}`,
		"no price":                  `{"engines":{"codex":{"credential":"c","model":"m"}}}`,
		"a negative price":          `{"engines":{"codex":{"credential":"c","model":"m","price":{"input_per_mtok":-1,"output_per_mtok":2,"cached_input_per_mtok":0}}}}`,
		"an unknown rate":           `{"engines":{"codex":{"credential":"c","model":"m","price":{"input_per_mtok":1,"output_per_mtok":2,"cached_input_per_mtok":0,"cache_write_per_mtok":3}}}}`,
		"a negative cached price":   `{"engines":{"codex":{"credential":"c","model":"m","price":{"input_per_mtok":1,"output_per_mtok":2,"cached_input_per_mtok":-0.1}}}}`,
		"a timeout under a minute":  engineJSON(`"timeout":"30s"`),
		"a bad egress host":         engineJSON(`"egress":["*"]`),
		"a short ref":               engineJSON(`"plugins":[{"name":"p","source":"github.com/a/b","ref":"abc123"}]`),
		"an uppercase ref":          engineJSON(`"plugins":[{"name":"p","source":"github.com/a/b","ref":"` + strings.ToUpper(sha40) + `"}]`),
		"a source with one segment": engineJSON(`"plugins":[{"name":"p","source":"github.com/a","ref":"` + sha40 + `"}]`),
		"a source with three":       engineJSON(`"plugins":[{"name":"p","source":"github.com/a/b/c","ref":"` + sha40 + `"}]`),
		"an http source":            engineJSON(`"plugins":[{"name":"p","source":"http://example.com/p","ref":"` + sha40 + `"}]`),
		"an https source no host":   engineJSON(`"plugins":[{"name":"p","source":"https://","ref":"` + sha40 + `"}]`),
		"an absolute path":          engineJSON(`"plugins":[{"name":"p","source":"github.com/a/b","ref":"` + sha40 + `","path":"/etc"}]`),
		"a path with ..":            engineJSON(`"plugins":[{"name":"p","source":"github.com/a/b","ref":"` + sha40 + `","path":"a/../../b"}]`),
		"a name that climbs":        engineJSON(`"plugins":[{"name":"../x","source":"github.com/a/b","ref":"` + sha40 + `"}]`),
		"a name with a slash":       engineJSON(`"plugins":[{"name":"a/b","source":"github.com/a/b","ref":"` + sha40 + `"}]`),
		"a name of dots":            engineJSON(`"plugins":[{"name":"..","source":"github.com/a/b","ref":"` + sha40 + `"}]`),
		"two plugins of one name": engineJSON(`"plugins":[{"name":"p","source":"github.com/a/b","ref":"` + sha40 + `"},` +
			`{"name":"P","source":"github.com/a/c","ref":"` + sha40 + `"}]`),
		"a source with a user":     engineJSON(`"plugins":[{"name":"p","source":"https://me:secret@example.com/p.git","ref":"` + sha40 + `"}]`),
		"a source with a wildcard": engineJSON(`"plugins":[{"name":"p","source":"https://*.example.com/p.git","ref":"` + sha40 + `"}]`),
		"a source with a bad port": engineJSON(`"plugins":[{"name":"p","source":"https://example.com:99999/p.git","ref":"` + sha40 + `"}]`),
		"an empty arg":             engineJSON(`"args":["--ok",""]`),
	}
	for name, body := range bad {
		_, err := config.DecodeObject(config.ObjAgents, []byte(body))
		assert.Error(t, err, name)
	}
	_, err := config.DecodeObject(config.ObjAgents, []byte(`{"nope":1}`))
	assert.Error(t, err, "an unknown key")

	v, err := config.DecodeObject(config.ObjAgents, []byte(`{"default":"kojo","skills":{"fix-bug":"claude-code","write-tests":"codex"},
		"engines":{"claude-code":{"credential":"anthropic","model":"claude-opus-5-5","base_url":"https://gw.example.com/v1","version":"2.1.332",
		"price":{"input_per_mtok":5,"output_per_mtok":25,"cached_input_per_mtok":0.5},"timeout":"30m","web":true,"egress":["registry.npmjs.org","*.example.com:8443"],
		"plugins":[{"name":"code-review","source":"github.com/anthropics/claude-plugins-official","ref":"`+sha40+`","path":"plugins/code-review"},
		{"name":"x","source":"https://example.com/x.git","ref":"`+sha40+`","credential":"x"}],
		"repository_plugins":true,"args":["--verbose"]},
		"codex":{"credential":"openai","model":"gpt-6.2-sol","price":{"input_per_mtok":0,"output_per_mtok":0,"cached_input_per_mtok":0}}}}`))
	require.NoError(t, err)
	assert.Equal(t, "codex", v.(config.AgentSettings).Skills["write-tests"])
}

// Validation walks maps, so it sorts their keys: the same object gives the
// same errors in the same order every time.
func TestAgentValidateErrorsAreDeterministic(t *testing.T) {
	body := `{"skills":{"zz":"copilot","aa":"copilot","mm":"copilot","bb":"copilot"},
		"engines":{"grok":{"model":"m"},"agy":{"model":"m"},"codex":{"model":"m"},"claude-code":{"model":"m"}}}`
	_, first := config.DecodeObject(config.ObjAgents, []byte(body))
	require.Error(t, first)
	for range 20 {
		_, err := config.DecodeObject(config.ObjAgents, []byte(body))
		require.Equal(t, first.Error(), err.Error())
	}
	text := first.Error()
	for _, pair := range [][2]string{{"skills.aa", "skills.bb"}, {"skills.mm", "skills.zz"}, {"engines.agy", "engines.claude-code"}, {"engines.codex", "engines.grok"}} {
		assert.Less(t, strings.Index(text, pair[0]), strings.Index(text, pair[1]), "%s before %s", pair[0], pair[1])
	}
}

// A skill is named as everywhere else (config.SkillNameRE): a key that no
// skill can have would map nothing, without a word.
func TestAgentSkillNamesAreSkillNames(t *testing.T) {
	for _, name := range []string{"Fix-Bug", "fix_bug", "fix.bug", "-fix", "fix bug", "a/b", "", strings.Repeat("a", 64)} {
		body, err := json.Marshal(map[string]any{"skills": map[string]string{name: "kojo"}})
		require.NoError(t, err)
		_, err = config.DecodeObject(config.ObjAgents, body)
		require.Error(t, err, "%q", name)
		assert.Contains(t, err.Error(), "is not a skill name", "%q", name)
	}
	for _, name := range []string{"fix-bug", "a", "7zip", strings.Repeat("a", 63)} {
		body, err := json.Marshal(map[string]any{"skills": map[string]string{name: "kojo"}})
		require.NoError(t, err)
		_, err = config.DecodeObject(config.ObjAgents, body)
		assert.NoError(t, err, "%q", name)
	}
}

// A session keeps the revisions it started with, and there is none to keep
// for an object that did not exist yet: one written later is read when the
// session comes back, as with every day-2 object that is not seeded. A
// scope that had its object keeps it.
func TestASessionStartedBeforeAnAgentsObjectExistedReadsTheLaterOne(t *testing.T) {
	ctx := context.Background()
	m := config.NewManager(memory.New(), nil)
	require.NoError(t, m.Load(ctx))
	const repo = "github/acme/api"
	price := &config.EnginePrice{InputPerMTok: 1, OutputPerMTok: 2}
	put := func(scope string, a config.AgentSettings) {
		_, err := m.Put(ctx, scope, config.ObjAgents, a, "admin", "")
		require.NoError(t, err)
	}
	engines := map[string]config.EngineConfig{"codex": {Credential: "openai", Model: "a", Price: price}}

	// No object anywhere when the session starts.
	none := m.Snapshot(repo)
	assert.Equal(t, "kojo", none.Agents.EngineFor("fix-bug"))
	put(store.ScopeOrg, config.AgentSettings{Default: "codex", Engines: engines})
	assert.Equal(t, "codex", m.SnapshotAt(ctx, repo, none.Revisions).Agents.EngineFor("fix-bug"),
		"nothing was pinned, so the session reads the object written since")

	// The org's object exists when the session starts, the repository's does not.
	org := m.Snapshot(repo)
	put(store.ScopeOrg, config.AgentSettings{Default: "kojo", Engines: engines})
	put(store.RepoScope(repo), config.AgentSettings{Skills: map[string]string{"fix-bug": "codex"}})
	back := m.SnapshotAt(ctx, repo, org.Revisions).Agents
	assert.Equal(t, "codex", back.EngineFor("other"), "the org's object is the one the session started with")
	assert.Equal(t, "codex", back.EngineFor("fix-bug"), "the repository's, written since, is read too")
	assert.Equal(t, "kojo", m.Snapshot(repo).Agents.EngineFor("other"))
}

func TestMergeAgents(t *testing.T) {
	price := &config.EnginePrice{InputPerMTok: 5, OutputPerMTok: 25}
	org := config.AgentSettings{
		Default: "codex",
		Skills:  map[string]string{"fix-bug": "codex"},
		Engines: map[string]config.EngineConfig{
			"codex":       {Credential: "openai", Model: "gpt-6.2-sol", Price: price},
			"claude-code": {Credential: "anthropic", Model: "org-model", Price: price, Version: "1.0.0"},
		},
	}
	repo := config.AgentSettings{
		Skills:  map[string]string{"fix-bug": "claude-code"},
		Engines: map[string]config.EngineConfig{"claude-code": {Credential: "repo-key", Model: "repo-model", Price: price}},
	}
	got := config.MergeAgents(org, repo)
	assert.Equal(t, "codex", got.Default)
	assert.Equal(t, "claude-code", got.Skills["fix-bug"])
	assert.Equal(t, repo.Engines["claude-code"], got.Engines["claude-code"], "an entry is replaced whole")
	assert.Equal(t, "openai", got.Engines["codex"].Credential)
	assert.Equal(t, "codex", org.Skills["fix-bug"], "the org's object is not changed")

	repo.Default = "grok"
	assert.Equal(t, "grok", config.MergeAgents(org, repo).Default)

	// repository_plugins counts in a repository's own object only.
	codex := org.Engines["codex"]
	codex.RepositoryPlugins = true
	org.Engines["codex"] = codex
	assert.False(t, config.MergeAgents(org, repo).Engines["codex"].RepositoryPlugins, "the org's repository_plugins is dropped")
	assert.False(t, config.MergeAgents(org, config.AgentSettings{}).Engines["codex"].RepositoryPlugins)
	assert.True(t, org.Engines["codex"].RepositoryPlugins, "the org's object is not changed")
	own := repo.Engines["claude-code"]
	own.RepositoryPlugins = true
	repo.Engines["claude-code"] = own
	assert.True(t, config.MergeAgents(org, repo).Engines["claude-code"].RepositoryPlugins, "the repository's own entry keeps it")
	assert.Equal(t, config.AgentSettings{}, config.MergeAgents(config.AgentSettings{}, config.AgentSettings{}))
}

func TestEngineFor(t *testing.T) {
	a := config.AgentSettings{Default: "codex", Skills: map[string]string{"fix-bug": "claude-code"}}
	assert.Equal(t, "claude-code", a.EngineFor("fix-bug"))
	assert.Equal(t, "codex", a.EngineFor("review-pr"))
	assert.Equal(t, config.EngineKojo, config.AgentSettings{}.EngineFor("fix-bug"))
	_, ok := a.Engine("codex")
	assert.False(t, ok)
}

func TestEngineRunTimeout(t *testing.T) {
	assert.Equal(t, config.DefaultEngineTimeout, config.EngineConfig{}.RunTimeout(), "an engine that sets none")
	assert.Equal(t, 30*time.Minute, config.DefaultEngineTimeout)
	assert.Equal(t, 5*time.Minute, config.EngineConfig{Timeout: config.Duration(5 * time.Minute)}.RunTimeout())
}

func TestSnapshotPinsAgents(t *testing.T) {
	ctx := context.Background()
	m := config.NewManager(memory.New(), nil)
	require.NoError(t, m.Load(ctx))
	const repo = "github/acme/api"
	price := &config.EnginePrice{InputPerMTok: 1, OutputPerMTok: 2}
	put := func(scope string, a config.AgentSettings) {
		_, err := m.Put(ctx, scope, config.ObjAgents, a, "admin", "")
		require.NoError(t, err)
	}
	put(store.ScopeOrg, config.AgentSettings{Default: "codex", Engines: map[string]config.EngineConfig{"codex": {Credential: "openai", Model: "a", Price: price}}})
	put(store.RepoScope(repo), config.AgentSettings{Skills: map[string]string{"fix-bug": "codex"}})

	started := m.Snapshot(repo)
	assert.Equal(t, "codex", started.Agents.EngineFor("fix-bug"))
	assert.Equal(t, "a", started.Agents.Engines["codex"].Model)

	put(store.ScopeOrg, config.AgentSettings{Default: "grok", Engines: map[string]config.EngineConfig{"codex": {Credential: "openai", Model: "b", Price: price}}})
	put(store.RepoScope(repo), config.AgentSettings{Skills: map[string]string{"fix-bug": "grok"}})

	assert.Equal(t, "grok", m.Snapshot(repo).Agents.EngineFor("fix-bug"))
	pinned := m.SnapshotAt(ctx, repo, started.Revisions).Agents
	assert.Equal(t, "codex", pinned.EngineFor("fix-bug"), "a session in flight keeps its revisions")
	assert.Equal(t, "codex", pinned.EngineFor("other"))
	assert.Equal(t, "a", pinned.Engines["codex"].Model)

	put(store.ScopeOrg, config.AgentSettings{Engines: map[string]config.EngineConfig{"codex": {Credential: "openai", Model: "b", Price: price, RepositoryPlugins: true}}})
	assert.False(t, m.Snapshot(repo).Agents.Engines["codex"].RepositoryPlugins, "the org's repository_plugins does not reach a repository")
	assert.False(t, m.Snapshot("").Agents.Engines["codex"].RepositoryPlugins, "nor a session without one")
}

// A session that has no repository can still read settings/agents as one
// repository's sessions do (the eval of a draft of that repository's
// scope), and keeps the revisions it started with.
func TestAgentsForReadsARepositorysAgentsIntoAnotherSnapshot(t *testing.T) {
	ctx := context.Background()
	m := config.NewManager(memory.New(), nil)
	require.NoError(t, m.Load(ctx))
	const repo = "github/acme/api"
	price := &config.EnginePrice{InputPerMTok: 1, OutputPerMTok: 2}
	put := func(scope string, a config.AgentSettings) {
		_, err := m.Put(ctx, scope, config.ObjAgents, a, "admin", "")
		require.NoError(t, err)
	}
	put(store.ScopeOrg, config.AgentSettings{Default: "codex", Engines: map[string]config.EngineConfig{
		"codex": {Credential: "openai", Model: "a", Price: price, RepositoryPlugins: true}}})
	put(store.RepoScope(repo), config.AgentSettings{Skills: map[string]string{"fix-bug": "grok"},
		Engines: map[string]config.EngineConfig{"grok": {Credential: "xai", Model: "g", Price: price}}})

	started := m.Snapshot("")
	assert.Equal(t, "codex", started.Agents.EngineFor("fix-bug"), "a session without a repository reads the org's")
	orgOnly := maps.Clone(started.Revisions)
	m.AgentsFor(ctx, started, repo, nil)
	assert.Equal(t, m.Snapshot(repo).Agents, started.Agents, "exactly what a session of the repository reads")
	assert.Equal(t, "grok", started.Agents.EngineFor("fix-bug"))
	assert.Equal(t, "codex", started.Agents.EngineFor("other"))
	assert.False(t, started.Agents.Engines["codex"].RepositoryPlugins)
	assert.Empty(t, started.Repo, "it is still a snapshot of no repository")
	repoKey := config.RevisionKey(store.RepoScope(repo), config.ObjAgents)
	assert.NotEmpty(t, started.Revisions[repoKey], "the repository's revision is recorded with the session's")
	for k, id := range orgOnly {
		assert.Equal(t, id, started.Revisions[k], k)
	}
	assert.Len(t, started.Revisions, len(orgOnly)+1, "no other object of the repository is read")

	put(store.ScopeOrg, config.AgentSettings{Default: "kojo"})
	put(store.RepoScope(repo), config.AgentSettings{Skills: map[string]string{"fix-bug": "codex"}})

	// The session comes back after a restart: SnapshotAt, then AgentsFor
	// with the revisions it recorded.
	again := m.SnapshotAt(ctx, "", started.Revisions)
	m.AgentsFor(ctx, again, repo, started.Revisions)
	assert.Equal(t, started.Agents, again.Agents, "a session in flight keeps its revisions")
	assert.Equal(t, started.Revisions[repoKey], again.Revisions[repoKey])

	fresh := m.Snapshot("")
	m.AgentsFor(ctx, fresh, repo, nil)
	assert.Equal(t, "codex", fresh.Agents.EngineFor("fix-bug"), "a new session reads the active ones")
	assert.Equal(t, "kojo", fresh.Agents.EngineFor("other"))

	// A pinned revision that is gone gives way to the active one.
	gone := m.Snapshot("")
	m.AgentsFor(ctx, gone, repo, map[string]string{repoKey: "rev_gone"})
	assert.Equal(t, fresh.Agents, gone.Agents)
}

// An engine's price has a third rate, for tokens the provider read from its
// cache. A model tier's price has none: nothing reads cached tokens there.
func TestEnginePrice(t *testing.T) {
	v, err := config.DecodeObject(config.ObjAgents, []byte(`{"engines":{"claude-code":{"credential":"anthropic","model":"claude-haiku-5-5",
		"price":{"input_per_mtok":0.10,"output_per_mtok":0.50,"cached_input_per_mtok":0.01}}}}`))
	require.NoError(t, err)
	p := v.(config.AgentSettings).Engines["claude-code"].Price
	require.NotNil(t, p)
	assert.Equal(t, config.EnginePrice{InputPerMTok: 0.10, OutputPerMTok: 0.50, CachedInputPerMTok: 0.01}, *p)
	// 1,000 in, 200 out, 30,000 read from the cache.
	assert.InDelta(t, (1000*0.10+200*0.50+30000*0.01)/1e6, p.Cost(1000, 200, 30000), 1e-15)

	// A rate of 0 is written out, so it is still there after a save and a
	// reload: cached tokens then cost nothing.
	zero := &config.EnginePrice{InputPerMTok: 3, OutputPerMTok: 15}
	assert.InDelta(t, (1000*3.0+200*15.0)/1e6, zero.Cost(1000, 200, 30000), 1e-15)
	raw, err := json.Marshal(config.AgentSettings{Engines: map[string]config.EngineConfig{
		"codex": {Credential: "openai", Model: "gpt-6-luna", Price: zero}}})
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"cached_input_per_mtok":0`)
	again, err := config.DecodeObject(config.ObjAgents, raw)
	require.NoError(t, err, "what kōjō wrote is valid when read back")
	assert.Equal(t, *zero, *again.(config.AgentSettings).Engines["codex"].Price)
	var none *config.EnginePrice
	assert.Zero(t, none.Cost(1, 1, 1))

	_, err = config.DecodeObject(config.ObjModels, []byte(`{"tiers":{"fast":{"provider":"mock","model":"replay",
		"price":{"input_per_mtok":1,"output_per_mtok":2,"cached_input_per_mtok":0.1}}}}`))
	assert.Error(t, err, "a tier's price has no cached rate")
}

// An engine's key goes to its base_url, so that is https outside dev mode.
func TestEngineBaseURLNeedsHTTPSOutsideDev(t *testing.T) {
	for url, want := range map[string]bool{
		"":                           true,
		"https://gateway.example/v1": true,
		"http://gateway.example/v1":  false,
		"HTTP://gateway.example":     false,
	} {
		err := config.EngineConfig{BaseURL: url}.CheckBaseURL(false)
		if want {
			assert.NoError(t, err, url)
		} else {
			assert.ErrorContains(t, err, "https", url)
		}
		assert.NoError(t, config.EngineConfig{BaseURL: url}.CheckBaseURL(true), "dev mode takes %q", url)
	}
}

// Every rate of an engine's price is written: one left out is refused by
// name, and 0 is a rate like any other.
func TestEnginePriceNeedsEveryRate(t *testing.T) {
	engine := func(price string) []byte {
		return []byte(`{"engines":{"codex":{"credential":"openai","model":"gpt-6.2-sol","price":` + price + `}}}`)
	}
	for price, missing := range map[string][]string{
		`{"input_per_mtok":2,"output_per_mtok":10}`:                              {"cached_input_per_mtok"},
		`{"input_per_mtok":2,"cached_input_per_mtok":0.2}`:                       {"output_per_mtok"},
		`{"output_per_mtok":10,"cached_input_per_mtok":0.2}`:                     {"input_per_mtok"},
		`{"input_per_mtok":2,"output_per_mtok":10,"cached_input_per_mtok":null}`: {"cached_input_per_mtok"},
		`{}`: {"input_per_mtok", "output_per_mtok", "cached_input_per_mtok"},
	} {
		_, err := config.DecodeObject(config.ObjAgents, engine(price))
		require.Error(t, err, price)
		for _, key := range []string{"input_per_mtok", "output_per_mtok", "cached_input_per_mtok"} {
			want := "price." + key + " is required"
			if slices.Contains(missing, key) {
				assert.ErrorContains(t, err, want, price)
			} else {
				assert.NotContains(t, err.Error(), want, price)
			}
		}
		assert.ErrorContains(t, err, "0 is allowed", price)
	}

	// An explicit 0 is a rate: it is accepted, and it is still written
	// after a save and a reload.
	ctx := context.Background()
	m := config.NewManager(memory.New(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, m.Load(ctx))
	_, err := m.PutRaw(ctx, store.ScopeOrg, config.ObjAgents, engine(`{"input_per_mtok":2,"output_per_mtok":10,"cached_input_per_mtok":0}`), "test", "")
	require.NoError(t, err)
	rev, ok := m.Active(store.ScopeOrg, config.ObjAgents)
	require.True(t, ok)
	assert.Contains(t, string(rev.Content), `"cached_input_per_mtok":0`)
	_, err = config.DecodeObject(config.ObjAgents, rev.Content)
	require.NoError(t, err, "the stored object is valid when read back")
	raw, err := json.Marshal(m.Snapshot("").Agents)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"cached_input_per_mtok":0`)
	_, err = config.DecodeObject(config.ObjAgents, raw)
	require.NoError(t, err)
}
