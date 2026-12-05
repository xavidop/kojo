// One campaign: what it asks, what it can cost, and where each repository
// stands, with its session and pull request. Confirming, continuing,
// retrying and cancelling happen here.

import { h, externalLink, set } from '../dom.js';
import { api } from '../api.js';
import { landed, onLeave } from '../router.js';
import { can } from '../state.js';
import { fact, kv, page, panel, section, status, table, tag } from '../components/bits.js';
import { banner, errorState, loadingState } from '../components/states.js';
import { confirmDialog, openDialog } from '../components/dialog.js';
import { field, numberInput } from '../components/form.js';
import { toast, toastError } from '../components/toast.js';
import { bound, campaignLive, campaignStatusTag, prStateTag, repoCell, selectorText } from '../components/campaign.js';
import { dateTime, money, relative, shortId, words } from '../format.js';

export default function campaign({ params }) {
  const id = params.id;
  const path = `/campaigns/${encodeURIComponent(id)}`;
  const root = h('div', null, loadingState('Loading the campaign…'));
  const body = h('div');
  // The header's buttons change with the campaign's state.
  const actions = h('span', { class: 'page__actions' });
  let timer = null;
  let stopped = false;
  onLeave(() => { stopped = true; clearTimeout(timer); });

  async function load(first) {
    clearTimeout(timer);
    try {
      const c = await api.get(path);
      if (stopped) return;
      if (first) {
        set(root, page({
          title: c.title,
          crumbs: [h('a', { href: '/campaigns' }, 'Campaigns'), ' / ', h('span', { class: 'mono' }, c.id)],
          actions,
        }, body));
        landed();
      }
      const call = caller(c, () => load(false));
      set(actions, ...buttons(c, call));
      set(body, view(c, call));
      if (campaignLive(c)) timer = setTimeout(() => load(false), 4000);
    } catch (err) {
      if (stopped || err?.status === 401) return;
      if (first) set(root, page({ title: 'Campaign', crumbs: h('a', { href: '/campaigns' }, 'Campaigns') }, errorState(err, () => load(true))));
      else timer = setTimeout(() => load(false), 8000);
    }
  }
  load(true);
  return root;
}

// caller returns the function that calls an operation on the campaign; in a
// dialog (rethrow) the dialog shows the server's refusal, elsewhere a toast
// does.
function caller(c, refresh) {
  return async (op, payload, done, { rethrow } = {}) => {
    try {
      await api.post(`/campaigns/${encodeURIComponent(c.id)}/${op}`, payload);
      toast(done);
      refresh();
    } catch (err) {
      if (rethrow) throw err;
      toastError(err);
    }
  };
}

// buttons are Retry and Cancel, as the campaign's state and the role allow.
function buttons(c, call) {
  if (!can('operator')) return [];
  const failed = (c.rows || []).filter((r) => r.status === 'failed').length;
  const open = ['pending', 'running', 'paused'].includes(c.status);
  return [
    failed > 0 && c.status !== 'pending' && c.status !== 'cancelled' && h('button', {
      class: 'btn', type: 'button',
      on: {
        click: async () => {
          const ok = await confirmDialog({
            title: `Retry ${failed} repositor${failed === 1 ? 'y' : 'ies'}?`,
            message: 'Each failed repository gets a new session, within the campaign\'s bound and pace.',
            confirmLabel: 'Retry',
          });
          if (ok) call('retry', null, 'Retrying the failed repositories');
        },
      },
    }, 'Retry failed'),
    open && h('button', {
      class: 'btn btn--danger', type: 'button',
      on: {
        click: async () => {
          const ok = await confirmDialog({
            title: 'Cancel this campaign?',
            message: 'No session starts after this, and the open ones are asked to stop. Pull requests already opened stay open.',
            confirmLabel: 'Cancel campaign', danger: true,
          });
          if (ok) call('cancel', null, 'Campaign cancelled');
        },
      },
    }, 'Cancel campaign'),
  ].filter(Boolean);
}

function view(c, call) {
  const rows = c.rows || [];
  const t = c.totals || {};

  const facts = h('div', { class: 'facts' },
    fact('Status', campaignStatusTag(c), { text: true }),
    fact('Repositories', `${t.repos || 0}${c.skipped?.length ? ` (${c.skipped.length} skipped)` : ''}`),
    fact('Over', `${t.over || 0} of ${t.repos || 0}`),
    fact('Pull requests', `${t.open || 0} open, ${t.merged || 0} merged`, { text: true }),
    fact('Spent', `${money(t.spent_usd)} of ${money(bound(c))}`),
    fact('Pace', `${c.max_parallel} at once${c.pilot ? `, pilot of ${c.pilot}` : ', no pilot'}`, { text: true }),
    fact('Created', h('time', { datetime: c.created_at, title: dateTime(c.created_at) }, relative(c.created_at)), { text: true }));

  const request = panel('Request', null, kv([
    ['Task', h('span', null, c.task)],
    ['Repositories from', selectorText(c.selector) || null],
    ['Skill', c.skill ? h('span', { class: 'mono' }, c.skill) : 'The orchestrator chooses'],
    ['Inputs', Object.keys(c.inputs || {}).length ? h('span', { class: 'mono' }, Object.entries(c.inputs).map(([k, v]) => `${k}=${v}`).join(', ')) : null],
    ['Created by', c.author_email || c.author],
    ['Confirmed by', c.confirmed_by ? `${c.confirmed_by}, ${relative(c.confirmed_at)}` : null],
    ['Ended', c.ended_at ? h('time', { datetime: c.ended_at, title: dateTime(c.ended_at) }, relative(c.ended_at)) : null],
  ]));

  // Before it starts, what it will do comes first; after, where it stands.
  return h('div', null,
    facts,
    gate(c, rows, call),
    c.status === 'pending' && request,
    section('Repositories', { meta: 'one session each; the newest attempt is shown' }, table([
      { label: 'Repository', class: 'table__main', cell: (r) => repoCell(r.repo) },
      {
        label: 'Status',
        cell: (r) => [r.status === 'pending' ? tag('not started', 'line') : status(r.status, { short: true }),
          r.error && h('span', { class: 'table__sub' }, r.error)],
      },
      { label: 'Session', cell: (r) => r.session_id && h('a', { class: 'mono', href: `/sessions/${encodeURIComponent(r.session_id)}` }, shortId(r.session_id)) },
      { label: 'Outcome', cell: (r) => r.outcome && words(r.outcome) },
      { label: 'Pull request', cell: (r) => r.pull_request?.url && externalLink(r.pull_request.url, `#${r.pull_request.number}`) },
      { label: 'PR state', cell: (r) => prStateTag(r.pr_state) },
      { label: 'Cost', class: 'num', cell: (r) => money(r.cost_usd) },
      { label: 'Attempts', class: 'num', cell: (r) => String(r.attempts || 0) },
    ], rows, { caption: 'Repositories of the campaign' })),
    c.skipped?.length > 0 && section('Skipped', { meta: 'matched, but left out' }, table([
      { label: 'Repository', class: 'table__main', cell: (s) => repoCell(s.repo) },
      { label: 'Why', cell: (s) => s.reason },
    ], c.skipped, { caption: 'Repositories left out' })),
    c.status !== 'pending' && request);
}

// gate is what waits on a person: the cost bound of a pending campaign, the
// pilot's pull requests, or a higher bound.
function gate(c, rows, post) {
  const est = c.estimate || {};
  const n = (c.repos || []).length;
  if (c.status === 'pending') {
    if (est.problem) return banner('warn', 'This campaign cannot start', h('p', null, est.problem));
    const text = `${n} session${n === 1 ? '' : 's'}, one per repository, each stopping at the per-session budget of ${money(est.per_session_usd)}: at most ${money(est.max_cost_usd)} in all, though a session's last model call can take it a little over its budget.`;
    const pilot = c.pilot > 0 && c.pilot < n ? ` The first ${c.pilot} run first; the campaign then pauses until someone continues it.` : '';
    const button = can('operator') && h('button', {
      class: 'btn btn--primary', type: 'button',
      on: {
        click: async () => {
          const ok = await confirmDialog({ title: `Start ${n} session${n === 1 ? '' : 's'}?`, message: text + pilot, confirmLabel: `Start, at most ${money(est.max_cost_usd)}` });
          if (ok) post('confirm', { max_cost_usd: est.max_cost_usd }, 'Campaign started');
        },
      },
    }, `Start, at most ${money(est.max_cost_usd)}`);
    return banner('warn', 'Not started: nothing has run yet', h('p', null, text + pilot), button);
  }
  if (c.status !== 'paused') return null;
  if (c.paused === 'cost') {
    const button = can('operator') && h('button', {
      class: 'btn btn--primary', type: 'button',
      on: { click: () => raiseBound(c, post) },
    }, 'Raise the bound and continue');
    return banner('warn', 'Paused at its bound', h('p', null,
      `Another session could take the campaign past the ${money(c.max_cost_usd)} that was confirmed, so no more start. Raise the bound to go on.`), button);
  }
  if (c.paused === 'bound') {
    const button = can('operator') && h('button', {
      class: 'btn btn--primary', type: 'button',
      on: { click: () => post('continue', null, 'Campaign continued') },
    }, 'Continue');
    return banner('warn', 'Paused: the cost is not bounded', h('p', null,
      `${c.problem || 'settings/models no longer bounds what a session costs'}. No more sessions start: the running ones carry on, and the queued ones were cancelled and run again when the campaign continues. Fix settings/models, then continue.`), button);
  }
  const pilots = rows.filter((r) => r.session_id);
  const prs = pilots.filter((r) => r.pull_request).length;
  const rest = rows.filter((r) => r.status === 'pending').length;
  const button = can('operator') && h('button', {
    class: 'btn btn--primary', type: 'button',
    on: {
      click: async () => {
        const ok = await confirmDialog({
          title: 'Continue the campaign?',
          message: `The other ${rest} repositor${rest === 1 ? 'y' : 'ies'} start, ${c.max_parallel} at a time, within the bound of ${money(c.max_cost_usd)}.`,
          confirmLabel: 'Continue',
        });
        if (ok) post('continue', null, 'Campaign continued');
      },
    },
  }, `Continue with ${rest} more`);
  return banner('warn', 'Paused after its pilot', h('p', null,
    `The pilot ran in ${pilots.length} repositor${pilots.length === 1 ? 'y' : 'ies'} and opened ${prs} pull request${prs === 1 ? '' : 's'}. Look at them below; the rest start when someone continues.`), button);
}

function raiseBound(c, post) {
  const per = c.estimate?.per_session_usd || 0;
  let next = Math.ceil(Math.max((c.max_cost_usd || 0) * 1.5, (c.totals?.spent_usd || 0) + per));
  openDialog({
    title: 'Raise the bound',
    body: h('div', null,
      h('p', null, `The campaign spent ${money(c.totals?.spent_usd)} of ${money(c.max_cost_usd)}. Each session can cost up to ${money(per)}.`),
      field('New bound in USD', numberInput({ value: next, min: 0, step: 1, onChange: (v) => { next = v; } }),
        { hint: 'Enough for at least one more session on top of what was spent and what the open sessions may still spend.' })),
    submitLabel: 'Continue',
    onSubmit: async () => {
      if (!(next > 0)) throw new Error('Give the new bound in USD.');
      await post('continue', { max_cost_usd: next }, 'Campaign continued', { rethrow: true });
    },
  });
}
