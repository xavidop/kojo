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

// GET /memory lists one repository's notes, or every scope's: it has no
// filter for the organisation's alone, so those are the rows with no
// repository among every scope's (the newest 500).
function notesOf(scope) {
  const hit = cache.get(scope);
  if (hit && Date.now() - hit.at < FRESH_MS) return hit.notes;
  const repo = scope === 'org' ? '' : scope.replace(/^repo:/, '');
  const notes = api.get('/memory', repo ? { kind: 'source', repo, limit: 200 } : { kind: 'source', limit: 500 })
    .then((r) => ({
      rows: new Map((r.memories || []).filter((m) => (repo ? m.repo === repo : !m.repo)).map((m) => [m.server, m])),
      files: r.files || {},
    }))
    .catch(() => null);
  cache.set(scope, { at: Date.now(), notes });
  return notes;
}

/**
 * The note on server in the scope the page shows, and where to change it.
 * A skill offered the server's tools in a repository is given the
 * organisation's note and then the repository's (or the repository's file
 * in its place), so a repository's block says which of them there are.
 */
export function noteLine(server) {
  const scope = new URLSearchParams(location.search).get('scope') || 'org';
  const repo = scope === 'org' ? '' : scope.replace(/^repo:/, '');
  const where = `/memory?tab=sources${repo ? `&repo=${encodeURIComponent(repo)}` : ''}`;
  const body = h('div', null, h('span', { class: 'faint' }, 'Reading the note…'));
  Promise.all([notesOf(scope), repo ? notesOf('org') : Promise.resolve(undefined)]).then(([r, org]) => {
    if (!r) {
      set(body, h('span', { class: 'faint' }, 'The note could not be read. '), h('a', { href: where }, 'Memory › Sources'));
      return;
    }
    // In a repository, the organisation's note: undefined for the
    // organisation's own page, null when it could not be read.
    const orgNote = org ? org.rows.get(server) || null : org;
    const before = repo && orgNote ? h('span', { class: 'field__hint' }, 'The organisation’s note on this server is given before it.') : null;
    const file = r.files[server];
    const note = r.rows.get(server);
    if (file) {
      set(body, h('pre', { class: 'code' }, file.content),
        h('span', { class: 'field__hint' }, 'The file ', h('span', { class: 'mono' }, file.path), ' of the repository’s default branch: change it with a pull request.'),
        before);
      return;
    }
    if (note) {
      set(body, h('p', { class: 'op__text' }, note.content),
        h('span', { class: 'field__hint' }, h('a', { href: where }, 'Edit it under Memory › Sources'), ': skills offered this server’s tools are given it.'),
        before);
      return;
    }
    if (repo && orgNote) {
      set(body, h('p', { class: 'op__text' }, orgNote.content),
        h('span', { class: 'field__hint' }, 'The organisation’s note: this repository has none of its own, so skills offered this server’s tools here are given this one. ',
          h('a', { href: where }, 'Write one for the repository under Memory › Sources'), '.'));
      return;
    }
    if (repo && org === null) {
      set(body, h('span', { class: 'faint' }, 'This repository has no note of its own, and the organisation’s could not be read. '),
        h('a', { href: where }, 'Write one under Memory › Sources'));
      return;
    }
    set(body, h('span', { class: 'faint' }, 'No note yet. '),
      h('span', { class: 'field__hint' }, h('a', { href: where }, 'Write one under Memory › Sources'), ': skills offered this server’s tools are given it.'));
  });
  return h('div', { class: 'field' }, h('span', { class: 'field__label' }, 'Note on this source'), body);
}
