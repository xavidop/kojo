// Audit log: the append-only record of every action, by people and by kōjō.

import { h } from '../dom.js';
import { api, apiUrl } from '../api.js';
import { navigate } from '../router.js';
import { can } from '../state.js';
import { page, table } from '../components/bits.js';
import { emptyState, loader } from '../components/states.js';
import { field, textInput } from '../components/form.js';
import { compact, jsonView } from '../components/json.js';
import { dateTime, localToRFC3339, relative, shortId } from '../format.js';

const PAGE = 100;
const KEYS = ['actor', 'action', 'session', 'since', 'until'];

export default function audit({ query }) {
  const f = Object.fromEntries(KEYS.map((k) => [k, query.get(k) || '']));
  const before = query.get('before') || '';
  const href = (params) => {
    const qs = new URLSearchParams();
    for (const [k, v] of Object.entries(params)) if (v) qs.set(k, v);
    const s = qs.toString();
    return `/audit${s ? `?${s}` : ''}`;
  };
  const range = { since: localToRFC3339(f.since), until: localToRFC3339(f.until) };

  const list = loader(
    () => api.get('/audit', { actor: f.actor, action: f.action, session: f.session, ...range, before, limit: PAGE }).then((r) => r.entries || []),
    (rows) => {
      if (rows.length === 0) {
        return KEYS.some((k) => f[k]) || before
          ? emptyState('No entries match', 'Widen the filters, or go back to the latest entries.', h('a', { class: 'btn', href: '/audit' }, 'Clear filters'))
          : emptyState('The audit log is empty', 'Entries appear as soon as anything happens: a session starts, a setting changes, a sandbox runs a command.');
      }
      return h('div', null,
        table([
          {
            label: 'When', class: 'nowrap',
            cell: (e) => h('time', { datetime: e.at, title: relative(e.at) }, dateTime(e.at)),
          },
          { label: 'Actor', cell: (e) => h('a', { href: href({ ...f, actor: e.actor }), title: 'Show only this actor' }, e.actor || '—') },
          { label: 'Action', cell: (e) => h('a', { class: 'mono', href: href({ ...f, action: e.action }), title: 'Show only this action' }, e.action) },
          { label: 'Target', cell: (e) => h('span', { class: 'mono' }, e.target || '') },
          {
            label: 'Session',
            cell: (e) => (e.session_id ? h('a', { class: 'mono', href: `/sessions/${encodeURIComponent(e.session_id)}`, title: e.session_id }, shortId(e.session_id)) : ''),
          },
          { label: 'Detail', class: 'table__main', cell: (e) => detail(e.detail) },
        ], rows, { caption: 'Audit entries' }),
        h('div', { class: 'pager' },
          before && h('a', { class: 'btn btn--small', href: href(f) }, 'Latest'),
          rows.length === PAGE && h('a', { class: 'btn btn--small', href: href({ ...f, before: rows[rows.length - 1].id }) }, 'Older'),
          h('span', { class: 'pager__spacer' }),
          h('span', null, `${rows.length} entr${rows.length === 1 ? 'y' : 'ies'} on this page`)));
    });

  const draft = { ...f };
  const input = (key, label, attrs, hint) => field(label, textInput({ value: f[key], onChange: (v) => { draft[key] = v.trim(); }, ...attrs }), hint && { hint });
  const filters = h('form', {
    class: 'filters', 'aria-label': 'Filter the audit log',
    on: { submit: (e) => { e.preventDefault(); navigate(href(draft)); } },
  },
  input('actor', 'Actor', { placeholder: 'ana@acme.test or kojo' }),
  input('action', 'Action', { mono: true, placeholder: 'skill. or config.activate' }),
  input('session', 'Session', { mono: true, placeholder: 'ses_…' }),
  input('since', 'From', { type: 'datetime-local' }),
  input('until', 'Until', { type: 'datetime-local' }),
  h('button', { class: 'btn', type: 'submit' }, 'Filter'),
  KEYS.some((k) => f[k]) && h('a', { class: 'btn btn--quiet', href: '/audit' }, 'Clear'));

  return page({
    title: 'Audit log',
    sub: 'Every action, append-only. An action ending in a dot, such as “skill.”, matches everything under it.',
    actions: can('operator') && h('a', {
      class: 'btn', href: apiUrl('/audit/export', range), download: 'kojo-audit.ndjson',
      title: 'Newline-delimited JSON, limited to the From and Until dates when set',
    }, 'Export as NDJSON'),
  }, filters, list);
}

// Details are small JSON objects: shown on one line, expandable when long.
function detail(d) {
  if (d == null) return '';
  const line = compact(d, 96);
  if (typeof d !== 'object' || JSON.stringify(d).length <= 96) return h('span', { class: 'mono' }, line);
  return h('details', null, h('summary', { class: 'mono' }, line), jsonView(d));
}
