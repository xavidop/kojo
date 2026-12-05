// The sessions table, shared by the overview, the sessions list and the
// studio's test runs.

import { h } from '../dom.js';
import { status, table, tag } from './bits.js';
import { duration, money, relative, span, time, tokens, triggerName, words, dateTime } from '../format.js';

export function sessionTitle(s) {
  return s.title || s.request?.text || '(no title)';
}

/** Tag colour for an outcome: green when the critic accepted the result. */
export function outcomeKind(s) {
  if (s.status === 'failed' || s.result?.outcome?.startsWith('failed')) return 'fail';
  // A follow-up that pushed nothing: the branch moved, or the rounds ran out.
  if (s.result?.outcome === 'branch_moved' || s.result?.outcome === 'round_limit') return 'warn';
  // A plan nobody approved: nothing was done.
  if (s.result?.outcome === 'plan_declined' || s.result?.outcome === 'plan_expired') return 'line';
  return s.result?.passed ? 'ok' : '';
}

export function sessionsTable(sessions, { caption = 'Sessions' } = {}) {
  return table([
    { label: 'Status', class: 'shrink', cell: (s) => status(s.status, { short: true }) },
    {
      label: 'Session', class: 'table__main',
      cell: (s) => [
        h('a', { class: 'table__title', href: `/sessions/${encodeURIComponent(s.id)}` }, sessionTitle(s)),
        h('span', { class: 'table__sub' }, s.id,
          s.request?.dry_run && [' ', tag('dry run', 'line')],
          s.result?.outcome && [' ', tag(words(s.result.outcome), outcomeKind(s))]),
        // A limit keeps it from starting (settings/limits).
        s.held && h('span', { class: 'table__held' }, tag('held', 'warn'), ' ', s.held.reason),
      ],
    },
    { label: 'Repository', cell: (s) => h('span', { class: 'mono' }, s.repo || '—') },
    {
      label: 'Trigger',
      cell: (s) => [triggerName(s.trigger), s.surface && s.surface !== s.trigger && h('span', { class: 'faint' }, ` via ${s.surface}`)],
    },
    { label: 'Cost', class: 'num', cell: (s) => money(s.cost_usd) },
    {
      label: 'Tokens in / out', class: 'num',
      cell: (s) => `${tokens(s.tokens_in)} / ${tokens(s.tokens_out)}`,
    },
    { label: 'Duration', class: 'num', cell: (s) => (time(s.started_at) ? duration(span(s.started_at, s.ended_at)) : '—') },
    {
      label: 'Started', class: 'nowrap',
      cell: (s) => h('time', { datetime: s.created_at, title: dateTime(s.started_at || s.created_at) }, relative(time(s.started_at) ? s.started_at : s.created_at)),
    },
  ], sessions, { caption });
}
