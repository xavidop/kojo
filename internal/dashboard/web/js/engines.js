// What settings/agents and settings/mcp say about a skill, for the screens
// that show or choose an engine.

import { api } from './api.js';

// The engines settings/agents sets up for a scope: the org's, and the
// repository's on top of them (a repository's object adds to the org's).
export async function configuredEngines(repo) {
  const read = (scope) => api.get('/config/object', { scope, object: 'settings/agents' })
    .then((r) => Object.keys(r.revision?.content?.engines || {})).catch(() => []);
  const scopes = repo ? ['org', `repo:${repo}`] : ['org'];
  return [...new Set((await Promise.all(scopes.map(read))).flat())].sort();
}

// Keeps only the newest of overlapping asynchronous lookups: next() returns a
// function that says whether its lookup is still the latest one started.
export function latest() {
  let n = 0;
  return () => {
    n += 1;
    const mine = n;
    return () => mine === n;
  };
}

// The engine a skill runs on in a scope, with the doctor's verdict, from
// GET /agents. Null when the list cannot be read (it needs the operator role).
export async function engineOf(skill, repo) {
  try {
    const list = await api.get('/agents', repo ? { repo } : undefined);
    if (!Array.isArray(list)) return null;
    const named = list.find((e) => Array.isArray(e.skills) && e.skills.includes(skill));
    const hit = named || list.find((e) => e.default);
    return hit ? { engine: String(hit.engine), named: !!named, doctor: hit.doctor || null } : { engine: 'kojo', named: false, doctor: null };
  } catch {
    return null;
  }
}

// The MCP servers a skill has, by the core's rule (config.MCPSettings.ForSkill),
// the repository's servers replacing the org's of the same name. A server
// with a skills list goes to the skills it lists (or every skill, with '*')
// and to no other; one without a list goes to the skills whose own front
// matter names it. A server the front matter names without being listed is
// in the answer too, marked refused, and so is a name no scope declares:
// the skill gets neither. Empty when a scope's object cannot be read (a
// repository with no object of its own is read as having none).
export async function mcpOf(skill, own, repo) {
  const read = (scope) => api.get('/config/object', { scope, object: 'settings/mcp' })
    .then((r) => r.revision?.content?.servers || {}).catch((err) => (err?.notFound ? {} : null));
  const [org, rep] = await Promise.all([read('org'), repo ? read(`repo:${repo}`) : {}]);
  if (!org || !rep) return [];
  const servers = { ...org, ...rep };
  const listOf = (name) => (Array.isArray(servers[name]?.skills) ? servers[name].skills : []);
  const listed = (name) => listOf(name).includes('*') || listOf(name).includes(skill);
  const out = new Map();
  for (const name of own || []) {
    if (listed(name)) out.set(name, 'settings');
    else if (!servers[name]) out.set(name, 'not declared in settings');
    else out.set(name, listOf(name).length > 0 ? 'not listed for this skill' : 'named by the skill');
  }
  for (const name of Object.keys(servers)) {
    if (listed(name) && !out.has(name)) out.set(name, 'settings');
  }
  return [...out].map(([name, via]) => {
    const refused = via === 'not listed for this skill' || via === 'not declared in settings';
    return { name, via, refused, offered: !refused && Array.isArray(servers[name]?.tools) ? servers[name].tools : null };
  });
}
