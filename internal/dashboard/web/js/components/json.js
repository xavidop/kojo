// JSON shown as text with light colouring, built node by node.

import { h } from '../dom.js';

/** A <pre> with the value pretty-printed. */
export function jsonView(value) {
  const pre = h('pre', { class: 'code json' });
  write(pre, value, 0);
  return pre;
}

function span(cls, text) {
  return h('span', { class: cls }, text);
}

function write(out, v, depth) {
  const pad = '  '.repeat(depth);
  if (v === null || v === undefined) out.append(span('json__lit', 'null'));
  else if (typeof v === 'string') out.append(span('json__str', JSON.stringify(v)));
  else if (typeof v === 'number') out.append(span('json__num', String(v)));
  else if (typeof v === 'boolean') out.append(span('json__lit', String(v)));
  else if (Array.isArray(v)) {
    if (v.length === 0) { out.append('[]'); return; }
    out.append('[\n');
    v.forEach((item, i) => {
      out.append(`${pad}  `);
      write(out, item, depth + 1);
      out.append(i < v.length - 1 ? ',\n' : '\n');
    });
    out.append(`${pad}]`);
  } else {
    const keys = Object.keys(v);
    if (keys.length === 0) { out.append('{}'); return; }
    out.append('{\n');
    keys.forEach((k, i) => {
      out.append(`${pad}  `, span('json__key', JSON.stringify(k)), ': ');
      write(out, v[k], depth + 1);
      out.append(i < keys.length - 1 ? ',\n' : '\n');
    });
    out.append(`${pad}}`);
  }
}

/**
 * Pretty JSON with keys sorted at every level, so two revisions of a config
 * object diff by content and not by key order.
 */
export function stableJson(value) {
  return JSON.stringify(sortKeys(value), null, 2);
}

function sortKeys(v) {
  if (Array.isArray(v)) return v.map(sortKeys);
  if (v && typeof v === 'object') {
    const out = {};
    for (const k of Object.keys(v).sort()) out[k] = sortKeys(v[k]);
    return out;
  }
  return v;
}

/** A one-line rendering of a small value, for previews in dense rows. */
export function compact(value, max = 140) {
  let s;
  if (value == null) return '';
  if (typeof value === 'string') s = value;
  else if (typeof value === 'object' && !Array.isArray(value)) {
    s = Object.entries(value).map(([k, v]) => `${k}=${typeof v === 'string' ? v : JSON.stringify(v)}`).join(' ');
  } else s = JSON.stringify(value);
  s = s.replace(/\s+/g, ' ').trim();
  return s.length > max ? `${s.slice(0, max - 1)}…` : s;
}
