// A change kōjō proposed to one of its own skills: why (the rationale and the
// evidence it cites), what (the diff against the version in use, and what it
// loosens), how it measured (its eval next to the version in use's, case by
// case), and the decision, which only a person signed in here makes.

import { h, externalLink, set } from '../dom.js';
import { api } from '../api.js';
import { landed, onLeave } from '../router.js';
import { can, forget } from '../state.js';
import { fact, page, panel, table, tag } from '../components/bits.js';
import { banner, emptyState, errorState, loadingState } from '../components/states.js';
import { field, textInput } from '../components/form.js';
import { toast } from '../components/toast.js';
import { textDiff } from '../components/diff.js';
import { evalStatusTag } from '../components/evalrun.js';
import { isOpenProposal, loosensBanner, proposalStatusTag, proposedByKojo, rejectProposal } from '../components/proposals.js';
import { percent, relative, shortDateTime } from '../format.js';
import { evidenceLabel } from '../components/knowledge.js';

export default function proposal({ params }) {
  const root = h('div', null, loadingState('Loading the proposal…'));
  let disposed = false;
  let timer = null;
  onLeave(() => { disposed = true; clearTimeout(timer); });

  async function load(quiet) {
    try {
      const res = await api.get(`/proposals/${encodeURIComponent(params.id)}`);
      if (disposed) return;
      set(root, view(res, () => load(true)));
      if (!quiet) landed();
      // While it is written or measured the page follows it.
      if (res.proposal.status === 'proposing' || res.proposal.status === 'evaluating') {
        timer = setTimeout(() => { if (!disposed) load(true); }, 5000);
      }
    } catch (err) {
      if (disposed || err?.status === 401) return;
      set(root, page({ title: 'Skill proposal', crumbs: h('a', { href: '/skills' }, 'Skills') },
        errorState(err, () => load(false))));
    }
  }
  load(false);
  return root;
}

function view(res, reload) {
  const p = res.proposal;
  const open = isOpenProposal(p.status);
  // For an open proposal what it changes is computed again against the
  // skill in use now; a closed one keeps what it was measured with.
  const loosens = open && res.change ? res.change.loosens || [] : p.loosens || [];
  const widens = open && res.change ? res.change.widens || [] : [];
  const where = p.scope === 'org' ? 'the organisation' : p.scope.replace(/^repo:/, '');

  return page({
    title: `Proposed change to ${p.skill}`,
    crumbs: [h('a', { href: '/skills' }, 'Skills'), ' / proposal'],
    sub: h('span', { class: 'tags' }, proposedByKojo(), proposalStatusTag(p.status),
      h('span', { class: 'muted' }, ` for ${where}, `,
        p.trigger === 'manual' ? `asked for by ${p.requested_by || 'someone'}` : 'started by the periodic check', `, ${relative(p.created_at)}.`)),
    actions: p.session_id && h('a', { class: 'btn', href: `/sessions/${encodeURIComponent(p.session_id)}` }, 'Its session'),
  },
  outcome(p),
  widens.length > 0 && banner('error', 'It would widen the skill as it is in use now',
    h('div', null, h('ul', null, widens.map((w) => h('li', null, w))),
      h('p', null, 'Approval is refused: a proposal may change the instructions and the goals, never what the skill can reach or spend.'))),
  loosensBanner(loosens),
  open && loosens.length === 0 && widens.length === 0 && res.change && h('p', { class: 'muted' }, 'It does not loosen any goal of the version in use.'),
  h('div', { class: 'formgrid' },
    facts(p, res),
    why(p),
    evidence(p),
    changes(p, res, open),
    measured(p, res),
    decision(p, res, reload)));
}

// How it ended, or what a person should know before deciding.
function outcome(p) {
  if (p.status === 'refused') {
    return banner('error', 'Refused: it tried to change what a proposal may not',
      h('div', null, h('ul', null, (p.refused || []).map((r) => h('li', null, r))), p.note && h('p', null, p.note)));
  }
  if (p.status === 'approved') {
    return banner('ok', 'Approved', h('p', null, `${p.decided_by || 'A person'} made it the skill in use ${relative(p.closed_at)}.`));
  }
  if (p.status === 'rejected') {
    return banner('', 'Rejected', h('p', null, `${p.decided_by || 'A person'} turned it down ${relative(p.closed_at)}`,
      p.reason ? `: “${p.reason}”` : '.', ' The same change is not proposed again.'));
  }
  if (p.status === 'did_not_hold_up' || p.status === 'failed' || p.status === 'nothing_to_propose') {
    return banner(p.status === 'nothing_to_propose' ? '' : 'error', p.status === 'did_not_hold_up' ? 'It did not hold up' : null, h('p', null, p.note || ''));
  }
  if (p.status === 'proposing' || p.status === 'evaluating') {
    return banner('', p.status === 'proposing' ? 'kōjō is writing the proposal' : 'kōjō is measuring the proposal',
      h('p', null, 'This page follows it. Nothing changes in the skill in use until a person approves it here.'));
  }
  return p.note ? banner('', null, h('p', null, p.note)) : null;
}

function facts(p, res) {
  const measuredRun = res.eval;
  const base = res.baseline;
  return h('div', { class: 'facts' },
    fact('Status', proposalStatusTag(p.status), { text: true }),
    fact('Proposal', measuredRun && measuredRun.status === 'done' ? percent(measuredRun.pass_rate) : p.measured ? '—' : 'not measured'),
    fact('Version in use', base && base.status === 'done' ? percent(base.pass_rate) : '—'),
    fact('Loosens', String((p.loosens || []).length)),
    fact('Evidence', String((p.evidence || []).length)),
    p.edited_by && fact('Edited by', p.edited_by, { text: true }),
    fact('Created', shortDateTime(p.created_at), { text: true }));
}

const refLink = (ref) => h('a', { href: `#evidence-${ref}`, class: 'mono' }, ref);

function why(p) {
  if (!p.summary && (p.rationale || []).length === 0) return null;
  return panel('Why', { meta: 'what the proposal says it changes, and the evidence each change answers' },
    h('div', { class: 'formgrid' },
      p.summary && h('p', null, p.summary),
      (p.rationale || []).length > 0 && h('ol', { class: 'rationale' }, p.rationale.map((c) => h('li', null,
        h('span', null, c.change),
        h('span', { class: 'rationale__refs' }, (c.evidence || []).length
          ? ['answers ', (c.evidence || []).flatMap((ref, i) => (i ? [', ', refLink(ref)] : [refLink(ref)]))]
          : h('span', { class: 'faint' }, 'cites no evidence')))))));
}

function evidence(p) {
  const items = p.evidence || [];
  if (items.length === 0) return null;
  return panel('Evidence', { meta: `${items.length} item${items.length === 1 ? '' : 's'}, shown to the model as data`, flush: true },
    h('ol', { class: 'evidence' }, items.map((e) => h('li', { id: `evidence-${e.ref}`, class: 'evidence__item' },
      h('span', { class: 'evidence__ref mono' }, e.ref),
      h('div', { class: 'evidence__body' },
        h('div', { class: 'tags' }, tag(evidenceLabel(e.kind), 'line'), e.repo && h('span', { class: 'mono faint' }, e.repo),
          h('span', { class: 'faint' }, shortDateTime(e.at))),
        h('p', null, e.text || ''),
        h('div', { class: 'evidence__links' },
          e.session_id && h('a', { href: `/sessions/${encodeURIComponent(e.session_id)}` }, 'Session'),
          e.url && externalLink(e.url, e.kind === 'lesson' ? 'The review' : e.number ? `Pull request #${e.number}` : 'Link'),
          e.kind === 'lesson' && h('a', { href: '/memory?view=lessons' }, 'Lessons in memory'),
          e.kind === 'flag' && h('a', { href: `/memory?tab=flags&status=all${e.repo ? `&repo=${encodeURIComponent(e.repo)}` : ''}` }, 'Flags in memory')))))));
}

function changes(p, res, open) {
  const after = res.draft?.files || p.files || {};
  // An open proposal is compared with the skill in use now; a closed one
  // with the version it was written against.
  const before = open && res.active ? res.active.files || {} : p.base_files || {};
  const names = [...new Set([...Object.keys(before), ...Object.keys(after)])].sort();
  if (names.length === 0) return null;
  const moved = open && res.active && p.base_revision && res.active.revision && res.active.revision !== p.base_revision;
  return panel('Changes', {
    meta: open ? `against the ${res.active?.layer || ''} version in use now` : 'against the version it was written for',
  },
  h('div', { class: 'formgrid' },
    moved && banner('warn', 'The skill in use changed after the proposal was written',
      h('p', null, 'The diff is against the version in use now, so it may show more than the proposal changed.')),
    names.map((n) => textDiff(before[n] ?? '', after[n] ?? '', { name: n, same: `${n}: unchanged` }))));
}

// The proposal's eval next to the eval of the version in use, case by case.
function measured(p, res) {
  if (!p.measured) {
    return panel('Eval', { meta: 'not measured' },
      h('p', null, 'This skill has no eval fixtures, so there was nothing to measure the proposal against. ',
        'With the activation policy requiring an eval, approval needs a test run of the draft that the goal critic accepted: run one in the studio.'),
      res.accepted_test && h('p', { class: 'muted' }, 'The draft has an accepted test run.'));
  }
  const mine = res.eval;
  const base = res.baseline;
  if (!mine && !base) return panel('Eval', null, emptyState('No eval yet', 'The proposal has not been measured yet.'));
  const byName = new Map();
  for (const [key, run] of [['mine', mine], ['base', base]]) {
    for (const c of run?.cases || []) {
      const row = byName.get(c.name) || { name: c.name };
      row[key] = c;
      byName.set(c.name, row);
    }
  }
  const cell = (c) => {
    if (!c) return h('span', { class: 'faint' }, '—');
    return h('span', { class: 'status' }, h('span', { class: `blk blk--${c.passed ? 'ok' : 'fail'}`, 'aria-hidden': 'true' }),
      c.passed ? 'passed' : 'failed', c.session_id && [' ', h('a', { href: `/sessions/${encodeURIComponent(c.session_id)}` }, 'replay')]);
  };
  const rows = [...byName.values()];
  const head = (run, label) => (run ? [label, ' ', run.status === 'done' ? `(${percent(run.pass_rate)})` : evalStatusTag(run)] : label);
  return panel('Eval', { meta: 'the proposal and the version in use, on the same fixtures' },
    h('div', { class: 'formgrid' },
      !mine && banner('', 'The draft has no eval of its current content',
        h('p', null, 'It was edited after it was measured. Run an eval of the draft in the studio to compare it again.')),
      rows.length === 0 ? h('p', { class: 'faint' }, 'No case has finished yet.') : table([
        { label: 'Case', class: 'table__main', cell: (r) => [h('span', { class: 'mono' }, r.name), (r.mine?.detail || r.base?.detail) && h('span', { class: 'table__sub' }, r.mine?.detail || r.base?.detail)] },
        { label: head(base, 'Version in use'), cell: (r) => cell(r.base) },
        { label: head(mine, 'Proposal'), cell: (r) => cell(r.mine) },
        {
          label: 'Difference',
          cell: (r) => (r.mine && r.base && r.mine.passed !== r.base.passed
            ? tag(r.mine.passed ? 'now passes' : 'now fails', r.mine.passed ? 'ok' : 'fail') : h('span', { class: 'faint' }, 'same')),
        },
      ], rows, { caption: 'Eval cases compared' })));
}

function decision(p, res, reload) {
  if (p.status !== 'ready') {
    if (!isOpenProposal(p.status) || !can('operator')) return null;
    return panel('Decision', null, h('div', { class: 'formgrid' },
      h('p', { class: 'muted' }, 'It can be approved once it is measured. You can stop it now.'),
      h('div', { class: 'btnrow' }, h('button', { class: 'btn', type: 'button', on: { click: () => rejectProposal(p, reload) } }, 'Reject'))));
  }
  const studio = p.draft_id && h('a', { class: 'btn', href: `/skills/drafts/${encodeURIComponent(p.draft_id)}` }, 'Open in the studio');
  if (!can('operator')) {
    return panel('Decision', null, h('div', { class: 'formgrid' },
      h('p', { class: 'muted' }, 'Approving or rejecting needs the operator role.'), h('div', null, studio)));
  }
  let message = '';
  const refusal = h('div');
  const approve = h('button', { class: 'btn btn--primary', type: 'submit' }, 'Approve and activate');
  const form = h('form', {
    class: 'formgrid',
    on: {
      submit: async (e) => {
        e.preventDefault();
        approve.disabled = true;
        set(refusal);
        try {
          const r = await api.post(`/proposals/${encodeURIComponent(p.id)}/approve`, { message: message.trim() });
          forget('skills');
          toast(r.via === 'git' ? 'Approved: a pull request with the change is open' : `Approved: ${p.skill} is live`);
          reload();
        } catch (err) {
          approve.disabled = false;
          set(refusal, banner('error', err.forbidden ? 'You cannot approve this' : 'The server refused the approval', h('p', null, err.message)));
        }
      },
    },
  },
  h('p', { class: 'muted' }, 'Approving activates the draft through the same gate as any draft: validation, the egress limits, the eval the activation policy asks for and a second reviewer when it asks for one. kōjō wrote the proposal, so you are its second reviewer unless you edited it. Only a person signed in here can approve; no API token can.'),
  (res.change?.loosens || []).length > 0 && h('p', { class: 'field__error' }, 'Read what it loosens, above, before you approve.'),
  field('What changed and why', textInput({ placeholder: p.summary || '', onChange: (v) => { message = v; } }),
    { hint: 'Recorded with the revision, or the description of the pull request where git is the source of truth.' }),
  refusal,
  h('div', { class: 'btnrow' }, approve,
    h('button', { class: 'btn', type: 'button', on: { click: () => rejectProposal(p, reload) } }, 'Reject'),
    studio));
  return panel('Decision', { meta: 'to edit, test or eval it first, open it in the studio' }, form);
}
