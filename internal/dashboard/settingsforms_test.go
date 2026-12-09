package dashboard

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
)

// runJS runs an ES module script in web/js with node and decodes the one
// JSON line it prints. env is added to node's environment (TZ=UTC for a
// script whose dates are in the browser's own time zone).
func runJS(t *testing.T, what, script string, into any, env ...string) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed: " + what + " is not run")
	}
	cmd := exec.Command(node, "--input-type=module", "-e", script)
	cmd.Dir = "web/js"
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(string(out))), into), string(out))
}

// The Agents form says what it will not save before it asks the server:
// the form's own validation is off, so an engine with a price left out,
// or a skill written on two rows, used to go to the server (which refuses
// the first and keeps the later row of the second without a word).
func TestTheAgentsFormSaysWhatItWillNotSave(t *testing.T) {
	var got []string
	runJS(t, "settings/agents.js's problems", `const { problems } = await import('./settings/agents.js');
const full = { credential: 'anthropic', model: 'm', price: { input_per_mtok: 3, output_per_mtok: 15, cached_input_per_mtok: 0 } };
const without = (k) => ({ ...full, price: Object.fromEntries(Object.entries(full.price).filter(([n]) => n !== k)) });
console.log(JSON.stringify([
  problems({ 'claude-code': full }, [{ skill: 'fix-bug', engine: 'claude-code' }, { skill: '', engine: 'kojo' }, { skill: '', engine: 'kojo' }]),
  problems({ codex: without('cached_input_per_mtok') }, []),
  problems({ codex: without('input_per_mtok') }, []),
  problems({ codex: { credential: 'openai', model: 'm' } }, []),
  problems({ codex: { ...full, price: { ...full.price, output_per_mtok: -1 } } }, []),
  problems({ codex: { ...full, credential: '' } }, []),
  problems({ codex: { ...full, model: '' } }, []),
  problems({}, [{ skill: 'fix-bug', engine: 'kojo' }, { skill: 'triage', engine: 'kojo' }, { skill: 'fix-bug', engine: 'codex' }]),
]));`, &got)
	require.Len(t, got, 8)
	assert.Empty(t, got[0], "every field written, a price of 0 included, and rows without a skill, which are not saved")
	assert.Equal(t, "Engine codex has no cached input price. All three prices are required; 0 is allowed.", got[1])
	assert.Equal(t, "Engine codex has no input price. All three prices are required; 0 is allowed.", got[2])
	assert.Equal(t, "Engine codex has no input price. All three prices are required; 0 is allowed.", got[3], "no price at all")
	assert.Equal(t, "Engine codex: the output price cannot be negative.", got[4])
	assert.Equal(t, "Engine codex has no credential name.", got[5])
	assert.Equal(t, "Engine codex has no model.", got[6])
	assert.Equal(t, "The skill fix-bug is listed twice: keep one row for it.", got[7])
}

// What the Agents form sends for an engine: a rate of 0 is sent as 0, so
// the server reads it as written, and a rate left out is not made 0.
func TestTheAgentsFormSendsThePricesAsWritten(t *testing.T) {
	var got []map[string]any
	runJS(t, "settings/agents.js's cleanEngine", `const { cleanEngine } = await import('./settings/agents.js');
console.log(JSON.stringify([
  cleanEngine({ credential: 'openai', model: 'm', version: '', price: { input_per_mtok: 2, output_per_mtok: 8, cached_input_per_mtok: 0 }, web: false, egress: [], plugins: [] }),
  cleanEngine({ credential: 'openai', model: 'm', price: { input_per_mtok: 2, output_per_mtok: undefined } }),
]));`, &got)
	require.Len(t, got, 2)
	assert.Equal(t, map[string]any{
		"credential": "openai", "model": "m",
		"price": map[string]any{"input_per_mtok": 2.0, "output_per_mtok": 8.0, "cached_input_per_mtok": 0.0},
	}, got[0], "empty fields are left out, the 0 rate is not")
	assert.Equal(t, map[string]any{"input_per_mtok": 2.0}, got[1]["price"], "a rate left out stays out")
}

// The MCP servers form refuses a variable with no name, which it used to
// leave out of what it saved without a word; and "Offer every tool" keeps
// the tools listed until then, which it used to discard.
func TestTheMCPFormKeepsWhatWasEntered(t *testing.T) {
	var got struct {
		Problems []string       `json:"problems"`
		Every    []string       `json:"every"`
		Back     []string       `json:"back"`
		Saved    map[string]any `json:"saved"`
		Fresh    []string       `json:"fresh"`
		Env      map[string]any `json:"env"`
	}
	runJS(t, "settings/mcp.js's problems and offerEvery", `const { problems, offerEvery, cleanServer } = await import('./settings/mcp.js');
const named = { command: ['npx', 'srv'], tools: ['a'], envRows: [{ name: 'TOKEN', mode: 'credential', credential: 'linear', hosts: ['api.linear.app'] }, { name: 'MODE', mode: 'value', value: 'ro' }] };
const nameless = { command: ['npx'], tools: [], envRows: [{ name: 'A', mode: 'value', value: '1' }, { name: '', mode: 'credential', credential: 'linear', hosts: [] }] };
const s = { url: 'https://mcp.example.com', tools: ['get_issue', 'list_issues'] };
offerEvery(s, true);
const every = [...s.tools];
const saved = cleanServer(s);
offerEvery(s, false);
const back = [...s.tools];
const fresh = { url: 'https://mcp.example.com', tools: ['*'] };
offerEvery(fresh, false);
console.log(JSON.stringify({
  problems: [problems({ linear: named, wiki: { url: 'https://w.example.com', tools: ['*'] } }), problems({ linear: named, local: nameless })],
  every, back, saved, fresh: fresh.tools, env: cleanServer(named).env,
}));`, &got)
	assert.Equal(t, []string{"", "Server local has a variable with no name: name it or remove it."}, got.Problems)
	assert.Equal(t, []string{"*"}, got.Every)
	assert.Equal(t, []string{"get_issue", "list_issues"}, got.Back, "unticking brings the list back")
	assert.Equal(t, map[string]any{"url": "https://mcp.example.com", "tools": []any{"*"}}, got.Saved, "the kept list is not part of what is saved")
	assert.Empty(t, got.Fresh, "a server saved with every tool has no list to bring back")
	assert.Equal(t, map[string]any{
		"TOKEN": map[string]any{"credential": "linear", "hosts": []any{"api.linear.app"}},
		"MODE":  "ro",
	}, got.Env)
}

// What the MCP servers form saves of a url server's login: the oauth block
// (an empty one is an admin's sign-in, and a key the form does not know is
// kept) and the client certificate, which it used to drop as keys it did
// not know, so a save undid them.
func TestTheMCPFormSavesALoginAndACertificate(t *testing.T) {
	var got []map[string]any
	runJS(t, "settings/mcp.js's cleanServer", `const { cleanServer } = await import('./settings/mcp.js');
const u = 'https://crm.example.com/mcp';
console.log(JSON.stringify([
  cleanServer({ url: u, tools: ['*'], oauth: {}, choice: 'oauth' }),
  cleanServer({ url: u, tools: [], oauth: { client: 'crm-client', scopes: [], issuer: '', registration: '' }, client_cert: 'acme-client', choice: 'oauth' }),
  cleanServer({ url: u, tools: [], oauth: { grant: 'client_credentials', client: 'crm-client', scopes: ['read'], later: 'kept' }, choice: 'client_credentials' }),
  cleanServer({ url: u, tools: [], credential: 'linear', client_cert: 'acme-client', choice: 'credential' }),
  cleanServer({ url: u, tools: [], credential: '', client_cert: '', choice: 'none' }),
]));`, &got)
	require.Len(t, got, 5)
	const u = "https://crm.example.com/mcp"
	assert.Equal(t, map[string]any{"url": u, "tools": []any{"*"}, "oauth": map[string]any{}}, got[0], "an OAuth sign-in with no field set is written oauth: {}")
	assert.Equal(t, map[string]any{"url": u, "tools": []any{}, "oauth": map[string]any{"client": "crm-client"}, "client_cert": "acme-client"}, got[1],
		"empty fields are left out of the block")
	assert.Equal(t, map[string]any{"url": u, "tools": []any{}, "oauth": map[string]any{"grant": "client_credentials", "client": "crm-client", "scopes": []any{"read"}, "later": "kept"}}, got[2])
	assert.Equal(t, map[string]any{"url": u, "tools": []any{}, "credential": "linear", "client_cert": "acme-client"}, got[3])
	assert.Equal(t, map[string]any{"url": u, "tools": []any{}}, got[4], "the form's choice is not saved")
}

// The Run dialog and the evals dialog look an engine list up again each
// time the skill or the repository changes; of lookups that overlap, only
// the one started last may draw, whatever order they answer in.
func TestOnlyTheNewestOfOverlappingLookupsIsTheLatest(t *testing.T) {
	var got struct {
		Drawn    []string `json:"drawn"`
		Alone    bool     `json:"alone"`
		Separate bool     `json:"separate"`
	}
	runJS(t, "engines.js's latest", `const { latest } = await import('./engines.js');
const next = latest();
const drawn = [];
const lookup = async (name, ms) => {
  const mine = next();
  await new Promise((r) => setTimeout(r, ms));
  if (mine()) drawn.push(name);
};
// The first lookup answers last, the second in the middle, the third first.
await Promise.all([lookup('first', 60), lookup('second', 30), lookup('third', 1)]);
const only = next();
const other = latest()();
console.log(JSON.stringify({ drawn, alone: only(), separate: other() && only() }));`, &got)
	assert.Equal(t, []string{"third"}, got.Drawn)
	assert.True(t, got.Alone, "a lookup with none started after it is the latest")
	assert.True(t, got.Separate, "two trackers do not count each other's lookups")
}

// A scope's settings/mcp that cannot be read is not shown as a scope
// with no servers: the Skills screen then lists none, instead of marking
// every server the skill names as not declared. A repository with no
// object of its own (404) has none, and the organisation's apply.
func TestTheSkillsScreenListsNoServerWhenSettingsCannotBeRead(t *testing.T) {
	type server struct {
		Name    string `json:"name"`
		Via     string `json:"via"`
		Refused bool   `json:"refused"`
	}
	var got [][]server
	runJS(t, "engines.js's mcpOf", `let orgStatus = 500;
globalThis.fetch = async (url) => {
  const scope = new URL(url, 'http://kojo.test').searchParams.get('scope');
  if (scope !== 'org') return new Response(JSON.stringify({ error: 'no such object' }), { status: 404, headers: { 'Content-Type': 'application/json' } });
  if (orgStatus !== 200) return new Response(JSON.stringify({ error: 'boom' }), { status: orgStatus, headers: { 'Content-Type': 'application/json' } });
  return new Response(JSON.stringify({ revision: { content: { servers: { wiki: { url: 'https://w.example.com', tools: ['*'] } } } } }),
    { status: 200, headers: { 'Content-Type': 'application/json' } });
};
const { mcpOf } = await import('./engines.js');
const unread = await mcpOf('fix-bug', ['wiki'], 'forgejo/acme/api');
orgStatus = 200;
console.log(JSON.stringify([unread, await mcpOf('fix-bug', ['wiki', 'gone'], 'forgejo/acme/api')]));`, &got)
	require.Len(t, got, 2)
	assert.Empty(t, got[0], "the organisation's object could not be read")
	assert.Equal(t, []server{
		{Name: "wiki", Via: "named by the skill"},
		{Name: "gone", Via: "not declared in settings", Refused: true},
	}, got[1], "the repository has no object of its own")
}

// settings/agents and settings/mcp are not seeded, so the organisation has
// no object (404) until someone saves one. A repository's form reads the
// organisation's object to list its entries beside the repository's own:
// none is an organisation with no entries, and only an object that could
// not be read (any other failure) is shown as unread.
func TestARepositorysFormReadsAnOrganisationWithNoObjectAsEmpty(t *testing.T) {
	var got []any
	runJS(t, "the settings forms' load", `let orgStatus = 404;
globalThis.fetch = async (url) => {
  const u = new URL(url, 'http://kojo.test');
  const json = (status, body) => new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });
  if (!u.pathname.endsWith('/config/object')) return json(200, []);
  if (u.searchParams.get('scope') !== 'org') return json(500, { error: 'the form reads the organisation only' });
  if (orgStatus === 200) return json(200, { revision: { content: { default: 'codex', servers: { wiki: { url: 'https://w.example.com', tools: ['*'] } } } } });
  return json(orgStatus, { error: orgStatus === 404 ? 'not found' : 'boom' });
};
const agents = await import('./settings/agents.js');
const mcp = await import('./settings/mcp.js');
const repo = 'repo:forgejo/acme/api';
const out = [];
for (const status of [404, 500, 200]) {
  orgStatus = status;
  out.push((await agents.load(repo)).org, (await mcp.load(repo)).org);
}
out.push((await agents.load('org')).org === undefined, (await mcp.load('org')).org);
console.log(JSON.stringify(out));`, &got)
	require.Len(t, got, 8)
	assert.Equal(t, map[string]any{}, got[0], "agents: an organisation with no object has no entries")
	assert.Equal(t, map[string]any{}, got[1], "mcp: an organisation with no object has no servers")
	assert.Nil(t, got[2], "agents: an object that could not be read is not an empty one")
	assert.Nil(t, got[3], "mcp: an object that could not be read is not an empty one")
	assert.Equal(t, map[string]any{"default": "codex", "servers": map[string]any{"wiki": map[string]any{"url": "https://w.example.com", "tools": []any{"*"}}}}, got[4])
	assert.Equal(t, map[string]any{"wiki": map[string]any{"url": "https://w.example.com", "tools": []any{"*"}}}, got[5])
	assert.Equal(t, true, got[6], "the organisation's own form reads no other scope")
	assert.Equal(t, map[string]any{}, got[7])
}

// settings/agents and settings/mcp are not seeded, so on a new install the
// server has neither (404). Their pages used to show "Not found" then, at
// the organisation's scope and at a repository's, whose fallback is the
// organisation's object. An object nobody saved is an empty one: the page
// opens with the role a save needs and nothing in it. A seeded object that
// is missing, and any other failure, is still an error.
func TestAnObjectNobodySavedOpensAsAnEmptyForm(t *testing.T) {
	var got []any
	runJS(t, "the settings pages' read", `let status = {};
const asked = [];
globalThis.fetch = async (url) => {
  const u = new URL(url, 'http://kojo.test');
  const json = (st, body) => new Response(JSON.stringify(body), { status: st, headers: { 'Content-Type': 'application/json' } });
  const scope = u.searchParams.get('scope');
  asked.push(scope);
  const st = status[scope] || 404;
  if (st === 200) return json(200, { role: 'admin', revision: { id: 'rev-' + scope, content: { from: scope } } });
  return json(st, { error: st === 404 ? 'not found' : 'boom' });
};
const { readObject } = await import('./settings/object.js');
const agents = (await import('./settings/agents.js')).meta;
const mcp = (await import('./settings/mcp.js')).meta;
const egress = (await import('./settings/egress.js')).meta;
const repo = 'repo:forgejo/acme/api';
const out = [];
const read = async (scope, meta, st) => {
  status = st; asked.length = 0;
  try { return { ...(await readObject(scope, meta)), asked: [...asked] }; } catch (err) { return { error: err.status, asked: [...asked] }; }
};
for (const meta of [agents, mcp]) {
  out.push(await read('org', meta, {}));
  out.push(await read(repo, meta, {}));
  out.push(await read(repo, meta, { org: 200 }));
  out.push(await read('org', meta, { org: 500 }));
  out.push(await read(repo, meta, { [repo]: 500, org: 200 }));
  out.push(await read(repo, meta, { org: 500 }));
}
out.push(await read('org', egress, {}));
out.push(await read(repo, egress, {}));
console.log(JSON.stringify(out));`, &got)
	require.Len(t, got, 14)
	repo := "repo:forgejo/acme/api"
	absent := map[string]any{"role": "admin", "absent": true}
	for i, object := range []string{config.ObjAgents, config.ObjMCP} {
		rows := got[i*6 : i*6+6]
		assert.Equal(t, map[string]any{"current": absent, "inherited": false, "asked": []any{"org"}}, rows[0], "%s: nobody saved the organisation's", object)
		assert.Equal(t, map[string]any{"current": absent, "inherited": true, "asked": []any{repo, "org"}}, rows[1], "%s: neither the repository's nor the organisation's", object)
		assert.Equal(t, map[string]any{"current": map[string]any{"role": "admin", "revision": map[string]any{"id": "rev-org", "content": map[string]any{"from": "org"}}},
			"inherited": true, "asked": []any{repo, "org"}}, rows[2], "%s: a repository without its own shows the organisation's", object)
		assert.Equal(t, map[string]any{"error": float64(500), "asked": []any{"org"}}, rows[3], "%s: an object that could not be read is not an empty one", object)
		assert.Equal(t, map[string]any{"error": float64(500), "asked": []any{repo}}, rows[4], "%s: nor is a repository's", object)
		assert.Equal(t, map[string]any{"error": float64(500), "asked": []any{repo, "org"}}, rows[5], "%s: nor the organisation's behind a repository", object)
	}
	assert.Equal(t, map[string]any{"error": float64(404), "asked": []any{"org"}}, got[12], "a seeded object that is missing is an error")
	assert.Equal(t, map[string]any{"error": float64(404), "asked": []any{repo, "org"}}, got[13])
}

// Every settings page opens on a new install: its object is one kōjō seeds,
// or its form says it is not (meta.unseeded) and names the role the server
// asks for a save, which the answer to a read would otherwise carry.
func TestEverySettingsPageOpensOnANewInstall(t *testing.T) {
	var metas []struct {
		File     string `json:"file"`
		Object   string `json:"object"`
		Unseeded string `json:"unseeded"`
	}
	runJS(t, "the settings pages' objects", `import { readdirSync } from 'node:fs';
const out = [];
for (const file of readdirSync('./settings').filter((n) => n.endsWith('.js')).sort()) {
  const { meta } = await import('./settings/' + file);
  if (meta) out.push({ file, object: meta.object, unseeded: meta.unseeded || '' });
}
console.log(JSON.stringify(out));`, &metas)
	require.GreaterOrEqual(t, len(metas), 14)

	ctx := context.Background()
	cfg := config.NewManager(memory.New(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, cfg.Load(ctx))
	tier := config.Tier{Provider: "mock", Model: "replay"}
	boot := &config.Boot{Models: config.Models{Tiers: map[string]config.Tier{"fast": tier, "strong": tier}}}
	boot.ApplyDefaults()
	require.NoError(t, cfg.Seed(ctx, boot, nil))

	var unseeded []string
	for _, m := range metas {
		_, seeded := cfg.Active(store.ScopeOrg, m.Object)
		if m.Unseeded == "" {
			assert.True(t, seeded, "%s: %s is not seeded and its form does not say so, so its page shows Not found on a new install", m.File, m.Object)
			continue
		}
		assert.False(t, seeded, "%s says %s is not seeded, and it is", m.File, m.Object)
		assert.Equal(t, objectRole(m.Object), m.Unseeded, "%s: the role a save of %s needs", m.File, m.Object)
		unseeded = append(unseeded, m.Object)
	}
	assert.Equal(t, []string{config.ObjAgents, config.ObjMCP}, unseeded)
}
