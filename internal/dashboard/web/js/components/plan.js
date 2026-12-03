// The plan a session wrote before changing code (result.plan), and the
// buttons an operator answers it with. The approach is a model's Markdown,
// shown like a summary; the lists are plain text.

import { h } from '../dom.js';
import { api } from '../api.js';
import { can } from '../state.js';
import { panel, tag } from './bits.js';
import { confirmDialog } from './dialog.js';
import { toast, toastError } from './toast.js';
import { markdown } from './markdown.js';
import { dateTime, money, relative } from '../format.js';

const STATUS = {
  pending: ['waiting for the go-ahead', 'warn'],
  revising: ['a revised plan is being written', 'warn'],
  approved: ['approved', 'ok'],
  declined: ['declined', 'fail'],
  expired: ['no answer by the deadline', 'line'],
};

function list(title, items, mono) {
  if (!Array.isArray(items) || items.length === 0) return null;
  return [
    h('h4', { class: 'plan__head' }, title),
    // A .vlist item is a marker column and a content column.
    h('ul', { class: 'vlist' }, items.map((x) => h('li', null,
      h('span', { 'aria-hidden': 'true' }, '–'),
      h('span', { class: mono ? 'mono' : null }, String(x))))),
  ];
}

function estimate(p) {
  const e = p.estimate;
  if (!e) return null;
  const parts = [];
  if (e.samples > 0) parts.push(`recent ${p.skill} sessions cost ${money(e.typical_usd)} (the median of ${e.samples})`);
  if (e.cap_usd > 0) parts.push(`this session stops at ${money(e.cap_usd)}`);
  if (parts.length === 0) return null;
  const text = parts.join('; ');
  return [h('h4', { class: 'plan__head' }, 'Rough cost'), h('p', null, `${text[0].toUpperCase()}${text.slice(1)}.`)];
}

/**
 * planPanel(ses, refresh) is the session's plan, or null when it wrote
 * none. While the plan waits, an operator can approve or decline it here.
 */
export function planPanel(ses, refresh) {
  const p = ses.result?.plan;
  if (!p) return null;
  const over = ['succeeded', 'failed', 'cancelled'].includes(ses.status);
  let [label, kind] = STATUS[p.status] || [p.status, 'line'];
  if (over && (p.status === 'pending' || p.status === 'revising')) [label, kind] = ['not decided: the session ended', 'line'];
  // Decided a moment ago: the session's next step reads the answer.
  else if (p.status === 'pending' && ses.status !== 'waiting') [label, kind] = ['answered: the session takes it up', 'line'];
  const waiting = p.status === 'pending' && ses.status === 'waiting';

  const decide = async (approve) => {
    const ok = await confirmDialog(approve
      ? { title: 'Approve this plan?', message: 'The work starts now and follows the plan.', confirmLabel: 'Approve plan' }
      : { title: 'Decline this plan?', message: 'The session ends here and nothing is changed.', confirmLabel: 'Decline plan', danger: true });
    if (!ok) return;
    try {
      await api.post(`/sessions/${encodeURIComponent(ses.id)}/plan/${approve ? 'approve' : 'decline'}`);
      toast(approve ? 'Plan approved: the work starts' : 'Plan declined');
      refresh();
    } catch (err) { toastError(err); }
  };
  const actions = waiting && can('operator') && h('div', { class: 'plan__actions' },
    h('button', { class: 'btn btn--primary', type: 'button', on: { click: () => decide(true) } }, 'Approve plan'),
    h('button', { class: 'btn btn--danger', type: 'button', on: { click: () => decide(false) } }, 'Decline'));

  const decided = p.decided_by && (p.status === 'approved' || p.status === 'declined')
    ? h('p', { class: 'faint' }, `${p.status === 'approved' ? 'Approved' : 'Declined'} by ${p.decided_by}`,
      p.decided_at && [' ', h('time', { datetime: p.decided_at, title: dateTime(p.decided_at) }, relative(p.decided_at))],
      p.reason ? `: ${p.reason}.` : '.')
    : p.reason && h('p', { class: 'faint' }, `${p.reason[0].toUpperCase()}${p.reason.slice(1)}.`);

  return panel('Plan', {
    meta: [p.skill, p.revision > 0 ? `revision ${p.revision} of at most ${p.max_revisions}` : null, p.cost_usd ? `${money(p.cost_usd)} to write` : null]
      .filter(Boolean).join(' · '),
  },
  h('p', null, tag(label, kind), ' ', h('span', { class: 'faint' }, `Asked for because ${p.why}.`)),
  waiting && h('p', { class: 'faint' }, 'Nothing has changed the code yet. ',
    p.deadline && ['Without an answer by ', h('time', { datetime: p.deadline, title: dateTime(p.deadline) }, dateTime(p.deadline)),
      ', nothing is changed and the session ends. '],
    'A message to the session asks for a revised plan.'),
  decided,
  h('h4', { class: 'plan__head' }, 'Approach'),
  markdown(p.approach || ''),
  list('Files likely to change', p.files, true),
  list('Risks', p.risks),
  list('Tests', p.tests),
  list('Not part of this work', p.not_doing),
  estimate(p),
  actions);
}
