// One eval run: its headline numbers and its cases. Shared by the Evals
// screen and the studio.

import { h, safeUrl } from '../dom.js';
import { api } from '../api.js';
import { can } from '../state.js';
import { fact, meter, table, tag } from './bits.js';
import { banner } from './states.js';
import { confirmDialog } from './dialog.js';
import { toast } from './toast.js';
import { duration, money, percent, relative, span, time } from '../format.js';

export function evalStatusTag(run) {
  if (run.status === 'running') return tag('running', 'signal');
  if (run.status === 'validating') return tag('checking cases', 'signal');
  if (run.status === 'validated') return tag('awaiting confirmation', 'warn');
  if (run.status === 'failed') return tag('failed', 'fail');
  return tag(run.status || 'unknown', 'line');
}

/** An eval run that has not finished, so the screen keeps polling it. */
export function evalInFlight(run) {
  return run.status === 'running' || run.status === 'validating';
}

/** The cases of a history eval that ran the skill: invalid and skipped ones do not count. */
export function ranCases(run) {
  return (run.cases || []).filter((c) => ['pass', 'fail', 'error'].includes(c.history?.state));
}

export function passKind(rate) {
  return rate < 0.5 ? 'fail' : rate < 0.8 ? 'warn' : 'ok';
}

export function evalRunView(run, opts = {}) {
  if (run.history) return historyRunView(run, opts);
  const cases = run.cases || [];
  const passed = cases.filter((c) => c.passed).length;
  const done = run.status === 'done';
  return h('div', { class: 'formgrid' },
    h('div', { class: 'facts' },
      fact('Status', evalStatusTag(run), { text: true }),
      fact('Pass rate', done || cases.length ? `${percent(run.pass_rate)} (${passed}/${cases.length})` : '—'),
      fact('Cost', money(run.cost_usd)),
      fact('Started', relative(run.started_at), { text: true }),
      time(run.ended_at) && fact('Took', duration(span(run.started_at, run.ended_at))),
      run.models && fact('Models', run.models),
      run.author && fact('Run by', run.author, { text: true })),
    cases.length > 0 && meter(run.pass_rate, passKind(run.pass_rate), `${percent(run.pass_rate)} of cases passed`),
    cases.length === 0
      ? h('p', { class: 'faint' }, run.status === 'running' ? 'No case has finished yet.' : 'The run recorded no cases.')
      : table([
        { label: h('span', { class: 'vh' }, 'Result'), class: 'shrink', cell: (c) => h('span', { class: `blk blk--${c.passed ? 'ok' : 'fail'}` }, h('span', { class: 'vh' }, c.passed ? 'Passed' : 'Failed')) },
        {
          label: 'Case', class: 'table__main',
          cell: (c) => [h('span', { class: 'mono' }, c.name), c.detail && h('span', { class: 'table__sub' }, c.detail)],
        },
        { label: 'Attempts', class: 'num', cell: (c) => String(c.attempts ?? '—') },
        { label: 'Cost', class: 'num', cell: (c) => money(c.cost_usd) },
        {
          // Negative means the fixture has no human fix to compare with.
          label: 'Similarity to the human fix', class: 'num',
          cell: (c) => (typeof c.similarity === 'number' && c.similarity >= 0 ? percent(c.similarity) : 'no reference'),
        },
        {
          label: 'Session',
          cell: (c) => (c.session_id ? h('a', { href: `/sessions/${encodeURIComponent(c.session_id)}` }, 'Replay') : h('span', { class: 'faint' }, '—')),
        },
      ], cases, { caption: 'Eval cases' }));
}

const CASE_STATES = {
  pending: ['queued', 'checking'],
  valid: ['queued', 'valid'],
  invalid: ['warn', 'invalid'],
  pass: ['ok', 'pass'],
  fail: ['fail', 'fail'],
  error: ['fail', 'error'],
  skipped: ['cancelled', 'skipped'],
};

function caseState(c) {
  const [kind, label] = CASE_STATES[c.history?.state] || ['queued', c.history?.state || 'unknown'];
  return h('span', { class: 'nowrap' }, h('span', { class: `blk blk--${kind}`, 'aria-hidden': 'true' }), ' ', label);
}

function link(url, text) {
  const href = safeUrl(url);
  return href ? h('a', { href, rel: 'noopener noreferrer', target: '_blank' }, text) : h('span', null, text);
}

function replayLinks(c) {
  const hc = c.history || {};
  const links = [];
  if (c.session_id) links.push(h('a', { href: `/sessions/${encodeURIComponent(c.session_id)}` }, 'Replay'));
  if (hc.score_session_id) links.push(h('a', { href: `/sessions/${encodeURIComponent(hc.score_session_id)}` }, 'Tests'));
  if (hc.check_session_id) links.push(h('a', { href: `/sessions/${encodeURIComponent(hc.check_session_id)}` }, 'Check'));
  if (links.length === 0) return h('span', { class: 'faint' }, '—');
  return h('span', { class: 'nowrap' }, links.flatMap((a, i) => (i ? [' · ', a] : [a])));
}

/**
 * An eval from a repository's history: what was mined and checked, the cost
 * bound and its confirmation, then each case with its issue, its fix, how it
 * ended and the sessions to replay.
 */
function historyRunView(run, { onChange } = {}) {
  const hist = run.history;
  const cases = run.cases || [];
  const ran = ranCases(run);
  const passed = ran.filter((c) => c.history.state === 'pass').length;
  const valid = cases.filter((c) => ['valid', 'pass', 'fail', 'error', 'skipped'].includes(c.history?.state)).length;
  const invalid = cases.filter((c) => c.history?.state === 'invalid').length;
  const est = hist.estimate;

  let confirm = null;
  if (run.status === 'validated' && est) {
    if (est.problem) {
      confirm = banner('warn', 'This run cannot start', est.problem);
    } else if (est.cases === 0) {
      confirm = banner('', 'No valid case', 'No mined case held up: there is nothing to run.');
    } else {
      const budget = est.daily_cap_usd
        ? ` The daily budget is ${money(est.daily_cap_usd)}, of which ${money(est.spent_today_usd || 0)} was spent in the last 24 hours.` : '';
      const text = `${est.cases} case(s) run the skill on live models, each stopping at the per-session budget of ${money(est.per_session_usd)}: at most ${money(est.max_cost_usd)} in all, though a session's last model call can take it a little over its budget.${budget}`;
      const button = can('operator') && h('button', {
        class: 'btn btn--primary', type: 'button',
        on: {
          click: async () => {
            const ok = await confirmDialog({ title: `Run ${est.cases} case(s)?`, message: text, confirmLabel: `Run, at most ${money(est.max_cost_usd)}` });
            if (!ok) return;
            try {
              await api.post(`/evals/${encodeURIComponent(run.id)}/confirm`, { max_cost_usd: est.max_cost_usd });
              toast(`Running ${est.cases} case(s) of ${run.skill}`);
              onChange?.();
            } catch (err) {
              toast(err?.message || String(err), 'error');
            }
          },
        },
      }, `Run ${est.cases} case(s)`);
      confirm = banner('warn', 'Validated: no model has run yet', text, button);
    }
  }

  const skipped = hist.skipped || [];
  return h('div', { class: 'formgrid' },
    h('div', { class: 'facts' },
      fact('Status', evalStatusTag(run), { text: true }),
      fact('Repository', hist.repo, { text: true }),
      fact('Pull requests', `${hist.scanned || 0} merged since ${String(hist.since || '').slice(0, 10) || '—'}`, { text: true }),
      fact('Cases', `${valid} valid, ${invalid} invalid${skipped.length ? `, ${skipped.length} left out` : ''}`, { text: true }),
      ran.length > 0 && fact('Passed the fix\'s tests', `${percent(run.pass_rate)} (${passed}/${ran.length})`),
      fact('Cost', money(run.cost_usd)),
      est && !est.problem && fact('Bound', money(est.max_cost_usd)),
      hist.confirmed_by && fact('Confirmed by', hist.confirmed_by, { text: true }),
      time(run.ended_at) && fact('Took', duration(span(run.started_at, run.ended_at)))),
    h('p', { class: 'faint' }, 'Test command: ', h('code', { class: 'code' }, hist.test_cmd)),
    hist.error && banner('error', 'The run stopped', hist.error),
    confirm,
    ran.length > 0 && meter(run.pass_rate, passKind(run.pass_rate), `${percent(run.pass_rate)} of the cases that ran passed the fix's tests`),
    cases.length === 0
      ? h('p', { class: 'faint' }, run.status === 'validating' ? 'Mining merged pull requests…' : 'No merged pull request could be a case.')
      : table([
        { label: 'Result', class: 'shrink', cell: caseState },
        {
          label: 'Issue', class: 'table__main',
          cell: (c) => [link(c.history.issue_url, `#${c.history.issue} ${c.history.issue_title || ''}`.trim()),
            c.detail && h('span', { class: 'table__sub' }, c.detail)],
        },
        { label: 'Fix', class: 'nowrap', cell: (c) => link(c.history.pr_url, `#${c.history.pr}`) },
        {
          label: 'Goal critic', class: 'nowrap',
          cell: (c) => (c.history.critic_passed == null ? h('span', { class: 'faint' }, '—') : c.history.critic_passed ? 'accepted' : 'rejected'),
        },
        { label: 'Similarity', class: 'num', cell: (c) => (typeof c.similarity === 'number' && c.similarity >= 0 ? percent(c.similarity) : '—') },
        { label: 'Cost', class: 'num', cell: (c) => (c.session_id ? money(c.cost_usd) : '—') },
        { label: 'Took', class: 'num', cell: (c) => (c.history.seconds ? duration(c.history.seconds * 1000) : '—') },
        { label: 'Sessions', cell: replayLinks },
      ], cases, { caption: 'Cases from the repository\'s history' }),
    skipped.length > 0 && h('details', null, h('summary', null, `${skipped.length} merged pull request(s) left out`),
      table([
        { label: 'Pull request', class: 'nowrap', cell: (s) => link(s.url, `#${s.pr}`) },
        { label: 'Title', class: 'table__main', cell: (s) => s.title || '' },
        { label: 'Why', cell: (s) => s.reason },
      ], skipped, { caption: 'Pull requests left out' })));
}
