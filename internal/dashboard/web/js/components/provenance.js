// Where each changed line came from: a session's result.provenance, read
// for the diff (which step wrote this block) and for the replay (which
// lines this step wrote).

import { h } from '../dom.js';

const NO_STEP = 'Not written by a tool call: a kit’s setup or a check of the goal critic.';

const range = (b) => (b.end > b.start ? `${b.start}–${b.end}` : String(b.start));

/**
 * Reads a session's provenance. stepHref(id) is the address of a step in
 * the replay; onStep(id), when given, is called instead of following it.
 */
export function provenanceView(prov, { stepHref, onStep } = {}) {
  const files = new Map(); // workspace path → file, as the diff names it
  const byStep = new Map(); // step id → [{ path, status, added, removed }]
  const repos = Array.isArray(prov?.repos) ? prov.repos : [];
  for (const repo of repos) {
    for (const f of Array.isArray(repo.files) ? repo.files : []) {
      const path = repo.dir ? `${repo.dir}/${f.path}` : f.path;
      files.set(path, f);
      const touch = (id) => {
        if (!id) return null;
        if (!byStep.has(id)) byStep.set(id, []);
        const list = byStep.get(id);
        let entry = list.find((e) => e.path === path);
        if (!entry) {
          entry = { path, status: f.status, added: [], removed: [] };
          list.push(entry);
        }
        return entry;
      };
      for (const b of f.added || []) touch(b.step)?.added.push(b);
      for (const b of f.removed || []) touch(b.step)?.removed.push(b);
      if (!(f.added || []).length && !(f.removed || []).length) touch(f.last);
    }
  }
  const steps = prov?.steps || {};

  function describe(id) {
    const s = steps[id] || {};
    return `Step ${s.seq ?? '?'}: ${s.tool || 'tool call'}${s.skill ? ` in ${s.skill}` : ''}${s.intent ? ` — ${s.intent}` : ''}`;
  }

  function link(id) {
    if (!id) return h('span', { class: 'diff__src diff__src--none', title: NO_STEP, 'aria-label': NO_STEP }, '·');
    const label = describe(id);
    return h('a', {
      class: 'diff__src', href: stepHref ? stepHref(id) : '#', title: label, 'aria-label': `Written by ${label}`,
      on: onStep ? { click: (e) => { if (e.button === 0 && !e.metaKey && !e.ctrlKey && !e.shiftKey) { e.preventDefault(); onStep(id); } } } : undefined,
    }, `#${steps[id]?.seq ?? '?'}`);
  }

  return {
    missing: prov?.missing || repos.filter((r) => r.missing).map((r) => `${r.repo || 'repository'}: ${r.missing}`).join('; '),

    /**
     * For a file of the diff, a function that gives a changed row its
     * block's owner: { key, node }, or null for a row no block covers.
     * Null for a file provenance does not cover.
     */
    annotate(name) {
      const f = files.get(name);
      if (!f) return null;
      const find = (blocks, n) => (blocks || []).find((b) => n >= b.start && n <= b.end);
      return (row) => {
        const b = row.type === 'add' ? find(f.added, row.b) : row.type === 'del' ? find(f.removed, row.a) : null;
        if (!b) return null;
        return { key: b.step || '', node: () => link(b.step) };
      };
    },

    /** The files and lines a step wrote that are in the session's change. */
    forStep(id) {
      return byStep.get(id) || [];
    },

    /** What a replay step shows of the lines it wrote. */
    stepDetail(id) {
      const list = byStep.get(id) || [];
      if (list.length === 0) return null;
      return h('div', null,
        h('h4', null, 'In the session’s change'),
        h('ul', { class: 'provlist' }, list.map((e) => h('li', null,
          h('span', { class: 'mono' }, e.path, e.status === 'A' ? ' (new)' : e.status === 'D' ? ' (deleted)' : ''),
          h('span', { class: 'mono faint' }, [
            ...e.added.map((b) => `+${range(b)}`),
            ...e.removed.map((b) => `−${range(b)}`),
          ].join(', ') || 'the whole file')))));
    },
  };
}

/** Lines a step wrote (+) and removed (−) that are in the change. */
export function lineCounts(entries) {
  let added = 0;
  let removed = 0;
  for (const e of entries) {
    for (const b of e.added) added += b.end - b.start + 1;
    for (const b of e.removed) removed += b.end - b.start + 1;
  }
  return { added, removed };
}
