// Diff rendering: unified diffs as the sessions produce them, and diffs the
// dashboard computes itself between two versions of a text.

import { h } from '../dom.js';
import { diffLines } from '../lib/linediff.js';

// A session's diff can be huge; past this many rows per file the rest is summarised.
const MAX_ROWS = 4000;

/**
 * Renders a unified diff (git format, possibly several files). annotate,
 * when given, takes a file's name and returns null or a function that
 * gives a changed row { key, node }: the first row of each run of changed
 * rows with one key shows node() in a column of its own (the step that
 * wrote the block).
 */
export function unifiedDiff(text, { annotate } = {}) {
  const files = parseUnified(String(text ?? ''));
  if (files.length === 0) return h('p', { class: 'faint' }, 'The diff is empty.');
  return h('div', null, files.map((f) => fileView(f, annotate?.(f.name))));
}

function parseUnified(text) {
  const files = [];
  let file = null;
  let a = 0;
  let b = 0;
  const open = (name) => {
    file = { name, rows: [], added: 0, removed: 0 };
    files.push(file);
  };
  for (const line of text.replace(/\r\n?/g, '\n').split('\n')) {
    if (line.startsWith('diff --git ')) {
      const m = / b\/(.+)$/.exec(line);
      open(m ? m[1] : line.slice(11));
      continue;
    }
    if (line.startsWith('--- ') && (!file || file.rows.some((r) => r.type !== 'meta'))) {
      open(stripPrefix(line.slice(4)));
      continue;
    }
    if (!file) {
      if (line.trim() === '') continue;
      open('');
    }
    if (line.startsWith('--- ')) continue;
    if (line.startsWith('+++ ')) {
      const name = stripPrefix(line.slice(4));
      if (name !== '/dev/null') file.name = name;
      continue;
    }
    const hunk = /^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@/.exec(line);
    if (hunk) {
      a = Number(hunk[1]);
      b = Number(hunk[2]);
      file.rows.push({ type: 'hunk', text: line });
    } else if (line.startsWith('+')) {
      file.rows.push({ type: 'add', text: line.slice(1), b: b++ });
      file.added++;
    } else if (line.startsWith('-')) {
      file.rows.push({ type: 'del', text: line.slice(1), a: a++ });
      file.removed++;
    } else if (line.startsWith(' ')) {
      file.rows.push({ type: 'eq', text: line.slice(1), a: a++, b: b++ });
    } else if (line !== '') {
      // index lines, mode changes, "\ No newline at end of file"
      file.rows.push({ type: 'meta', text: line });
    }
  }
  return files.filter((f) => f.rows.length > 0 || f.name);
}

function stripPrefix(name) {
  return name.replace(/^[ab]\//, '').replace(/\t.*$/, '');
}

const SIGN = { add: '+', del: '−', eq: ' ', hunk: '', meta: '' };

function fileView(file, src) {
  const shown = file.rows.slice(0, MAX_ROWS);
  let prev = null; // the key of the run of changed rows the last row was in
  const tbody = h('tbody', null, shown.map((r) => {
    let mark = null;
    if (src) {
      const o = r.type === 'add' || r.type === 'del' ? src(r) : null;
      if (o && o.key !== prev) mark = o.node();
      prev = o ? o.key : null;
    }
    const lead = src && h('td', { class: 'diff__srccell' }, mark);
    if (r.type === 'hunk' || r.type === 'meta') {
      return h('tr', { class: `diff__row--${r.type}` }, lead, h('td', { class: 'diff__ln' }), h('td', { class: 'diff__ln' }),
        h('td', { colSpan: 2 }, r.text));
    }
    return h('tr', { class: `diff__row--${r.type}` }, lead,
      h('td', { class: 'diff__ln' }, r.a ?? ''),
      h('td', { class: 'diff__ln' }, r.b ?? ''),
      h('td', { class: 'diff__sign' }, SIGN[r.type]),
      h('td', null, r.text));
  }));
  return h('figure', { class: 'diff' },
    h('figcaption', { class: 'diff__file' },
      h('span', null, file.name || 'changes'),
      h('span', { class: 'diff__stat' },
        h('span', { class: 'diff__add-n' }, `+${file.added}`), ' ', h('span', { class: 'diff__del-n' }, `−${file.removed}`))),
    h('div', { class: 'diff__body', tabIndex: 0, role: 'group', 'aria-label': `Diff of ${file.name || 'changes'}` },
      h('table', { class: 'diff__table' }, tbody)),
    file.rows.length > MAX_ROWS && h('p', { class: 'diff__same' }, `${file.rows.length - MAX_ROWS} more lines are not shown.`));
}

/**
 * Diffs two texts and renders the result with `context` unchanged lines
 * around each change. Returns a note instead when they are identical.
 */
export function textDiff(before, after, { name = '', context = 3, same = 'No differences.' } = {}) {
  const ops = diffLines(before, after);
  if (ops.every((o) => o.type === 'eq')) return h('p', { class: 'diff__same' }, same);
  const keep = new Uint8Array(ops.length);
  ops.forEach((o, i) => {
    if (o.type === 'eq') return;
    for (let k = Math.max(0, i - context); k <= Math.min(ops.length - 1, i + context); k++) keep[k] = 1;
  });
  const file = { name, rows: [], added: 0, removed: 0 };
  let skipped = 0;
  ops.forEach((o, i) => {
    if (!keep[i]) { skipped++; return; }
    flush();
    file.rows.push(o);
    if (o.type === 'add') file.added++;
    if (o.type === 'del') file.removed++;
  });
  flush();
  return fileView(file);

  function flush() {
    if (skipped > 0) file.rows.push({ type: 'hunk', text: `${skipped} unchanged line${skipped === 1 ? '' : 's'}` });
    skipped = 0;
  }
}
