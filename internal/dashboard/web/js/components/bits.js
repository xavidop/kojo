// Small shared pieces: status blocks, tags, page headers, tabs, tables.

import { h, uid, vh, set } from '../dom.js';
import { words } from '../format.js';

const STATUS_TEXT = {
  queued: 'Queued', running: 'Running', waiting: 'Waiting for approval',
  succeeded: 'Succeeded', failed: 'Failed', cancelled: 'Cancelled',
  ok: 'OK', warn: 'Warning', fail: 'Failed', done: 'Done',
};

export const SESSION_STATUSES = ['queued', 'running', 'waiting', 'succeeded', 'failed', 'cancelled'];

export function isActive(status) {
  return status === 'queued' || status === 'running' || status === 'waiting';
}

export function statusText(status) {
  return STATUS_TEXT[status] || words(status) || 'Unknown';
}

/** The square alone, with its meaning (or the given label) for screen readers. */
export function block(status, label = statusText(status)) {
  return h('span', { class: `blk blk--${cssToken(status)}`, title: label }, vh(label));
}

/** Square plus label. short: one word, for table cells. */
export function status(status, { short } = {}) {
  const text = short && status === 'waiting' ? 'Waiting' : statusText(status);
  return h('span', { class: 'status', title: statusText(status) },
    h('span', { class: `blk blk--${cssToken(status)}`, 'aria-hidden': 'true' }), text);
}

// Status and kind values come from the API; only [a-z0-9_-] may reach a class name.
export function cssToken(s) {
  return String(s || 'unknown').toLowerCase().replace(/[^a-z0-9_-]/g, '');
}

export function tag(text, kind) {
  return h('span', { class: `tag${kind ? ` tag--${kind}` : ''}` }, text);
}

export function page({ title, sub, crumbs, actions, narrow }, ...body) {
  return h('div', { class: `page${narrow ? ' page--narrow' : ''}` },
    h('header', { class: 'page__head' },
      h('div', { class: 'page__titles' },
        crumbs && h('nav', { class: 'crumbs', 'aria-label': 'Breadcrumb' }, crumbs),
        h('h1', { class: 'page__title' }, title),
        sub && h('p', { class: 'page__sub' }, sub)),
      actions && h('div', { class: 'page__actions' }, actions)),
    body);
}

export function section(title, opts, ...body) {
  const { meta, actions } = opts || {};
  return h('section', { class: 'section' },
    h('div', { class: 'section__head' },
      h('h2', { class: 'section__title' }, title),
      meta && h('span', { class: 'section__meta' }, meta),
      actions && h('div', { class: 'section__actions' }, actions)),
    body);
}

export function panel(title, opts, ...body) {
  const { meta, actions, flush } = opts || {};
  return h('section', { class: 'panel' },
    title && h('div', { class: 'panel__head' },
      h('h3', { class: 'panel__title' }, title),
      meta && h('span', { class: 'panel__meta' }, meta),
      actions && h('div', { class: 'panel__actions' }, actions)),
    h('div', { class: `panel__body${flush ? ' panel__body--flush' : ''}` }, body));
}

/**
 * A table. columns: [{label, class, cell(row) → node|string}].
 * Wrapped so wide tables scroll inside their frame, not the page.
 */
export function table(columns, rows, { caption, rowAttrs } = {}) {
  return h('div', { class: 'tablewrap' },
    h('table', { class: 'table' },
      caption && h('caption', { class: 'vh' }, caption),
      h('thead', null, h('tr', null, columns.map((c) => h('th', { scope: 'col', class: c.class }, c.label)))),
      h('tbody', null, rows.map((row) => h('tr', rowAttrs ? rowAttrs(row) : null,
        columns.map((c) => h('td', { class: c.class }, c.cell(row))))))));
}

/**
 * Tabs with the ARIA tab pattern: arrow keys move between tabs.
 * items: [{id, label, count?, note?, render() → node}]; a panel renders when shown.
 * flow: true draws the tabs as the numbered steps of a process.
 */
export function tabs(items, { initial, sub, flow, onSelect, label } = {}) {
  const base = uid('tab');
  const list = h('div', { class: flow ? 'flow' : `tabs${sub ? ' tabs--sub' : ''}`, role: 'tablist', 'aria-label': label });
  const panelEl = h('div', { role: 'tabpanel', tabIndex: 0, id: `${base}-panel` });
  const buttons = new Map();
  const notes = new Map();
  let current = null;

  function select(id, focus) {
    const item = items.find((t) => t.id === id) || items[0];
    current = item.id;
    for (const [tid, btn] of buttons) {
      const on = tid === current;
      btn.setAttribute('aria-selected', String(on));
      btn.tabIndex = on ? 0 : -1;
      if (on && focus) btn.focus();
    }
    panelEl.setAttribute('aria-labelledby', `${base}-${current}`);
    set(panelEl, item.render());
    if (onSelect) onSelect(current);
  }

  items.forEach((t, i) => {
    const note = h('span', { class: 'flow__note' }, t.note || '');
    notes.set(t.id, note);
    const btn = h('button', {
      class: flow ? 'flow__step' : 'tab', type: 'button', role: 'tab', id: `${base}-${t.id}`, 'aria-controls': `${base}-panel`,
      on: {
        click: () => select(t.id),
        keydown: (e) => {
          const d = e.key === 'ArrowRight' ? 1 : e.key === 'ArrowLeft' ? -1 : 0;
          if (!d) return;
          e.preventDefault();
          select(items[(i + d + items.length) % items.length].id, true);
        },
      },
    }, flow
      ? [h('span', { class: 'flow__n', 'aria-hidden': 'true' }, String(i + 1)), h('span', null, h('span', { class: 'flow__label' }, t.label), note)]
      : [t.label, t.count != null && h('span', { class: 'tab__n' }, String(t.count))]);
    buttons.set(t.id, btn);
    list.append(btn);
  });

  const el = h('div', null, list, panelEl);
  el.current = () => current;
  /** Re-renders the visible panel (its inputs changed underneath it). */
  el.rerender = () => select(current);
  /** Updates the short status under a flow step. */
  el.setNote = (id, text) => { const n = notes.get(id); if (n) n.textContent = text; };
  select(initial);
  return el;
}

/** A definition list from [label, value] pairs; empty values are left out. */
export function kv(pairs) {
  return h('dl', { class: 'kv' }, pairs.filter(([, v]) => v != null && v !== '' && v !== false)
    .map(([k, v]) => [h('dt', null, k), h('dd', null, v)]));
}

export function fact(label, value, { text } = {}) {
  return h('div', { class: 'fact' },
    h('div', { class: 'fact__label' }, label),
    h('div', { class: `fact__value${text ? ' fact__value--text' : ''}` }, value));
}

/** A horizontal meter. fraction is clamped to 0..1. */
export function meter(fraction, kind, label) {
  const f = Math.max(0, Math.min(1, Number.isFinite(fraction) ? fraction : 0));
  const el = h('div', {
    class: 'meter', role: 'meter', 'aria-valuemin': '0', 'aria-valuemax': '100',
    'aria-valuenow': String(Math.round(f * 100)), 'aria-label': label,
  });
  const fill = h('div', { class: `meter__fill${kind ? ` meter__fill--${kind}` : ''}` });
  // CSP allows style attributes ('unsafe-inline' for styles), and a width is
  // data, not a rule a class could carry.
  fill.style.width = `${f * 100}%`;
  if (f > 0) el.append(fill);
  return el;
}
