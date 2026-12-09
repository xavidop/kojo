// The team's note on each MCP server, shown read-only under the server on
// Settings › MCP servers. A note is team memory, written under Memory ›
// Sources by an operator or by the curator; this page is the admin's
// settings/mcp form, so it only reads the notes and links there.

import { h, set } from '../dom.js';
import { api } from '../api.js';

// The notes of a scope, read once for the many redraws of one form; a
// reading older than this is done again, so a note written meanwhile shows.
const FRESH_MS = 30_000;
const cache = new Map();

function notesOf(scope) {
  const hit = cache.get(scope);
  if (hit && Date.now() - hit.at < FRESH_MS) return hit.notes;
  const repo = scope === 'org' ? '' : scope.replace(/^repo:/, '');
  const notes = api.get('/memory', repo ? { kind: 'source', repo, limit: 200 } : { kind: 'source', limit: 500 })
    .then((r) => ({
      // Without a repository the API lists every scope's notes: the organisation's have none.
      rows: new Map((r.memories || []).filter((m) => (repo ? m.repo === repo : !m.repo)).map((m) => [m.server, m])),
      files: r.files || {},
    }))
    .catch(() => null);
  cache.set(scope, { at: Date.now(), notes });
  return notes;
}

/** The note on server in the scope the page shows, and where to change it. */
export function noteLine(server) {
  const scope = new URLSearchParams(location.search).get('scope') || 'org';
  const repo = scope === 'org' ? '' : scope.replace(/^repo:/, '');
  const where = `/memory?tab=sources${repo ? `&repo=${encodeURIComponent(repo)}` : ''}`;
  const body = h('div', null, h('span', { class: 'faint' }, 'Reading the note…'));
  notesOf(scope).then((r) => {
    if (!r) {
      set(body, h('span', { class: 'faint' }, 'The note could not be read. '), h('a', { href: where }, 'Memory › Sources'));
      return;
    }
    const file = r.files[server];
    const note = r.rows.get(server);
    if (file) {
      set(body, h('pre', { class: 'code' }, file.content),
        h('span', { class: 'field__hint' }, 'The file ', h('span', { class: 'mono' }, file.path), ' of the repository’s default branch: change it with a pull request.'));
      return;
    }
    set(body, note ? h('p', { class: 'op__text' }, note.content) : h('span', { class: 'faint' }, 'No note yet. '),
      h('span', { class: 'field__hint' }, h('a', { href: where }, note ? 'Edit it under Memory › Sources' : 'Write one under Memory › Sources'),
        ': skills offered this server’s tools are given it.'));
  });
  return h('div', { class: 'field' }, h('span', { class: 'field__label' }, 'Note on this source'), body);
}
