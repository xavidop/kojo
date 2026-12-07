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

// The MCP servers a skill may use: the ones its own front matter names, and
// the ones settings/mcp lists it (or every skill) for, the repository's
// servers replacing the org's of the same name. Empty when unreadable.
export async function mcpOf(skill, own, repo) {
  const read = (scope) => api.get('/config/object', { scope, object: 'settings/mcp' })
    .then((r) => r.revision?.content?.servers || {}).catch(() => ({}));
  const [org, rep] = await Promise.all([read('org'), repo ? read(`repo:${repo}`) : {}]);
  const servers = { ...org, ...rep };
  const out = new Map();
  for (const name of own || []) out.set(name, 'named by the skill');
  for (const [name, s] of Object.entries(servers)) {
    if (Array.isArray(s?.skills) && (s.skills.includes('*') || s.skills.includes(skill)) && !out.has(name)) out.set(name, 'settings');
  }
  return [...out].map(([name, via]) => ({ name, via, offered: Array.isArray(servers[name]?.tools) ? servers[name].tools : null }));
}
