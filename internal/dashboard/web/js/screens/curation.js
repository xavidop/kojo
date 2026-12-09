// A curator's proposal for one scope's team memory: why the pass ran, what
// it proposes in four sections (memory changes, files, flags dismissed, for
// people), the evidence each operation cites, and the decision, which a
// person signed in here makes operation by operation.

import { h, set, externalLink } from '../dom.js';
import { api } from '../api.js';
import { landed, onLeave } from '../router.js';
import { can } from '../state.js';
import { fact, page, panel, tag } from '../components/bits.js';
import { banner, errorState, loadingState } from '../components/states.js';
import { checkbox, field, textArea, textInput } from '../components/form.js';
import { openDialog } from '../components/dialog.js';
import { toast } from '../components/toast.js';
import { relative, shortDateTime } from '../format.js';
import {
  approvalProblems, curationStatus, editable, evidenceLabel, groupOperations, hasTopic, lineDiff, memoryFile, opLabel,
  origin, outcomeWords, proposalPath, pullRequestRow, replacedBy, scopeName, selection, sourceStep, whyWords,
} from '../components/knowledge.js';

const MAX_REASON = 600;

export default function curation({ params }) {
  const root = h('div', null, loadingState('Loading the proposal…'));
  let disposed = false;
  let timer = null;
  onLeave(() => { disposed = true; clearTimeout(timer); });
  // What the person ticked and wrote outlives a reload of the data (an
  // approval the server refused), so nothing has to be done twice.
  const choice = { ticks: new Set(), edits: {} };

  async function load(quiet) {
    clearTimeout(timer);
    try {
      const res = await api.get(`/knowledge/proposals/${encodeURIComponent(params.id)}`);
      if (disposed) return;
      // A quiet reload replaces what had focus: the heading takes it, not
      // the page's body.
      const had = root.contains(document.activeElement);
      set(root, view(res, choice, () => load(true)));
      if (!quiet || (had && !root.contains(document.activeElement))) landed();
      // While it is written, or an approval is at work on it, the page follows it.
      if (res.proposal.status === 'proposing' || res.proposal.approving) {
        timer = setTimeout(() => { if (!disposed) load(true); }, 5000);
      }
    } catch (err) {
      if (disposed || err?.status === 401) return;
      set(root, page({ title: 'Proposed change to team memory', crumbs: crumbs() }, errorState(err, () => load(false))));
    }
  }
  load(false);
  return root;
}

const crumbs = () => [h('a', { href: '/memory?tab=proposals' }, 'Memory'), ' / proposal'];

function view(res, choice, reload) {
  const p = res.proposal;
  const [words, kind] = curationStatus(p.status);
  const ctx = {
    p, res, choice, reload,
    decide: p.status === 'ready' && !p.approving && can('operator'),
    steps: null,
  };
  const groups = groupOperations(p).filter((g) => g.operations.length > 0 || (g.id === 'files' && p.git));
  return page({
    title: 'Proposed change to team memory',
    crumbs: crumbs(),
    sub: h('span', { class: 'tags' }, tag('proposed by kōjō', 'signal'), tag(words, kind),
      h('span', { class: 'muted' }, ` for ${scopeName(p.scope)}, ${relative(p.created_at)}. Why it ran: ${whyWords(p)}.`)),
    actions: p.session_id && h('a', { class: 'btn', href: `/sessions/${encodeURIComponent(p.session_id)}` }, 'Its session'),
  },
  outcome(p),
  h('div', { class: 'formgrid' },
    facts(p),
    p.summary && panel('What it proposes', null, h('p', { class: 'op__text' }, p.summary)),
    groups.map((g) => section(ctx, g)),
    (p.operations || []).length === 0 && p.status !== 'proposing'
      && h('p', { class: 'muted' }, 'It proposes no change.'),
    decision(ctx)));
}

// How it ended, or what a person should know before deciding, in the
// words outcomeWords chooses from the proposal's own fields.
function outcome(p) {
  const o = outcomeWords(p);
  if (!o) return null;
  const pr = p.pull_request;
  const parts = o.parts.map((part) => {
    if (typeof part === 'string') return part;
    if (part.time) return h('time', { datetime: part.time, title: shortDateTime(part.time) }, relative(part.time));
    if (part.pr) return pr?.number ? externalLink(pr.url, `pull request #${pr.number}`) : 'its pull request';
    if (part.quote) return h('q', null, part.quote);
    return null;
  });
  return banner(o.kind, o.title, parts.length > 0 ? h('p', null, parts) : null);
}

function facts(p) {
  // A record an earlier attempt left is said to be that attempt's.
  const prRow = pullRequestRow(p);
  return h('div', { class: 'facts' },
    fact('Status', tag(...curationStatus(p.status)), { text: true }),
    fact('Scope', scopeName(p.scope), { text: true }),
    fact('Why it ran', whyWords(p), { text: true }),
    fact('Operations', String((p.operations || []).length)),
    fact('Flags read', String((p.flags || []).length)),
    // A decided proposal without one never gets one: in git mode an
    // approval that chose no file is applied at once.
    p.git && fact('Pull request', prRow.number
      ? h('span', null, externalLink(prRow.url, `#${prRow.number}`), prRow.note ? `, ${prRow.note}` : '')
      : prRow.text, { text: true }),
    fact('Created', shortDateTime(p.created_at), { text: true }));
}

function section(ctx, g) {
  const n = g.operations.length;
  return panel(g.title, { meta: `${n} operation${n === 1 ? '' : 's'}` },
    h('div', { class: 'ops' },
      g.id === 'files' && h('p', { class: 'muted' }, 'A file is edited in its pull request.'),
      g.id === 'people' && h('p', { class: 'muted' }, 'kōjō does not write this file. Approving marks the flag as handed over.'),
      g.operations.map((op) => card(ctx, op))));
}

// One operation: its tick, what it replaces beside what it proposes, the
// evidence it cites, and once decided what became of it.
function card(ctx, op) {
  const { p, choice } = ctx;
  const declined = op.decision === 'declined';
  const tick = ctx.decide && checkbox(op.op === 'for_people' ? 'Handed over' : 'Approve', choice.ticks.has(op.id), {
    onChange: (on) => {
      if (on) choice.ticks.add(op.id); else choice.ticks.delete(op.id);
      ctx.update?.();
    },
  });
  return h('article', { class: `op${declined ? ' op--declined' : ''}`, id: `op-${op.id}` },
    h('div', { class: 'op__head' },
      tick,
      h('span', { class: 'op__id' }, op.id),
      tag(opLabel(op.op), 'ink'),
      op.kind && tag(op.kind, 'line'),
      op.skill && h('span', { class: 'mono faint' }, op.skill),
      decisionTag(op)),
    h('div', { class: 'op__body' }, body(ctx, op)),
    ctx.decide && editable(p, op) && problemSlot(ctx, op),
    op.edited_by && h('p', { class: 'op__note' }, `${op.edited_by} edited it before approving.`),
    (op.note || leftOut(p, op)) && h('p', { class: 'op__note' }, op.note || leftOut(p, op)),
    evidenceRow(ctx, op));
}

// Where the page says why an operation stops the approval (an emptied
// box); approve() fills it.
function problemSlot(ctx, op) {
  const el = h('p', { class: 'field__error', role: 'alert', id: `op-${op.id}-problem`, hidden: true });
  (ctx.problems ||= new Map()).set(op.id, el);
  return el;
}

// An operation declined with no note of kōjō's was not ticked when the
// proposal was approved (a rejected proposal's banner says why for all).
function leftOut(p, op) {
  if (op.decision !== 'declined' || p.status === 'rejected') return '';
  return op.op === 'for_people' ? 'Not marked as handed over when the proposal was approved.' : 'Not among the operations approved.';
}

function decisionTag(op) {
  switch (op.decision) {
    case 'applied': return tag(op.op === 'for_people' ? 'handed over' : 'applied', 'ok');
    case 'approved': return tag('waits for the pull request', 'ink');
    case 'declined': return tag('not applied', 'line');
    default: return null;
  }
}

function body(ctx, op) {
  switch (op.op) {
    case 'merge':
    case 'rewrite':
      return sides(h('div', { class: 'op__side' }, label(op.op === 'merge' ? 'Merges' : 'Rewrites'), memories(ctx, op.ids)),
        proposed(ctx, op));
    case 'add':
      return sides(h('div', { class: 'op__side' }, label('Adds'), h('p', { class: 'faint' }, 'A new memory: it replaces none.'),
        op.url && h('p', null, 'From ', externalLink(op.url))), proposed(ctx, op));
    case 'note':
      return sides(h('div', { class: 'op__side' }, label(`The note on ${op.server || 'the source'} now`), currentNote(ctx, op)),
        proposed(ctx, op));
    case 'retire':
      return sides(h('div', { class: 'op__side' }, label('Retires'), memories(ctx, op.ids)),
        h('div', { class: 'op__side' }, label('Why'), h('p', { class: 'op__text' }, op.reason || '—'),
          op.path && h('p', null, 'Folded into ', h('span', { class: 'mono' }, memoryFile(op.path)), '.')));
    case 'dismiss':
      return sides(h('div', { class: 'op__side' }, label('Dismisses'), flagBox(ctx, op.flag)),
        h('div', { class: 'op__side' }, label('Why'), h('p', { class: 'op__text' }, op.reason || '—')));
    case 'for_people':
      return sides(h('div', { class: 'op__side' }, label('The flag'), flagBox(ctx, op.flag)), forPeople(ctx, op));
    case 'file':
    case 'remove_file':
      return fileDiff(ctx, op);
    default:
      return op.content ? h('p', { class: 'op__text' }, op.content) : null;
  }
}

const sides = (...children) => h('div', { class: 'op__sides' }, children);
const label = (text) => h('span', { class: 'op__label' }, text);

function memories(ctx, ids) {
  if (!ids || ids.length === 0) return h('p', { class: 'faint' }, 'No memory.');
  return ids.map((id) => memoryBox(ctx.res.memories?.[id], id));
}

function memoryBox(m, id) {
  if (!m) return h('div', { class: 'op__mem' }, h('span', { class: 'mono faint' }, id), h('span', { class: 'faint' }, 'No longer exists.'));
  const gone = replacedBy(m);
  return h('div', { class: 'op__mem' },
    h('span', { class: 'tags' }, m.topic ? h('strong', null, m.topic) : h('span', { class: 'mono faint' }, m.id),
      m.kind && tag(m.kind, 'line'), m.skill && h('span', { class: 'mono faint' }, m.skill),
      m.retired_at && tag('retired', 'line')),
    h('span', { class: 'op__text' }, m.content || ''),
    h('span', { class: 'faint' }, cameFrom(m), ', ', relative(m.created_at),
      gone?.file ? ['; folded into ', h('span', { class: 'mono' }, gone.file)] : ''));
}

// Where a memory came from, with a link where there is a page for it: its
// session, the proposal that wrote it, the review it was learnt from (an
// address from a forge, a link only when http(s)), and the address an
// added memory names.
function cameFrom(m) {
  const o = origin(m);
  if (o.url !== undefined) return externalLink(o.url, o.text);
  const what = o.href ? h('a', { href: o.href }, o.text) : (o.text || 'written by hand');
  return m.url ? [what, ' ', externalLink(m.url, 'link')] : what;
}

// The live note on the server the pass read, which a note operation replaces.
function currentNote(ctx, op) {
  const read = (ctx.p.evidence || []).filter((e) => e.kind === 'note' && e.server === op.server && e.memory_id);
  if (read.length === 0) return h('p', { class: 'faint' }, 'None when the pass ran.');
  return read.map((e) => memoryBox(ctx.res.memories?.[e.memory_id], e.memory_id));
}

function flagBox(ctx, id) {
  const f = ctx.res.flags?.[id];
  if (!f) return h('div', { class: 'op__mem' }, h('span', { class: 'mono faint' }, id || '—'), h('span', { class: 'faint' }, 'No longer exists.'));
  return h('div', { class: 'op__mem' },
    h('span', { class: 'tags' }, tag(f.kind, f.kind === 'wrong' ? 'warn' : 'line'), tag(`about ${f.about}`, 'line'),
      f.subject && h('span', { class: 'mono' }, f.subject), f.status !== 'open' && tag(f.status, 'line')),
    h('span', { class: 'op__text' }, f.what || ''),
    f.correction && h('span', { class: 'op__text' }, h('span', { class: 'faint' }, 'Correction: '), f.correction));
}

// The text a merge, a rewrite, an add or a note writes: an operator edits it
// before approving, unless the repository keeps its knowledge in git.
function proposed(ctx, op) {
  const { p, choice } = ctx;
  const canEdit = ctx.decide && editable(p, op);
  const edit = choice.edits[op.id] || {};
  const write = (key) => (v) => { choice.edits[op.id] = { ...choice.edits[op.id], [key]: v }; };
  return h('div', { class: 'op__side' },
    label('Proposed'),
    canEdit
      ? [
        hasTopic(op) && field('Topic', textInput({ value: edit.topic ?? op.topic ?? '', data: { field: 'topic' }, onChange: write('topic') })),
        field('Text', textArea({ value: edit.content ?? op.content ?? '', rows: Math.min(10, 3 + Math.ceil((op.content || '').length / 90)), data: { field: 'content' }, onChange: write('content') }),
          { hint: 'What you write here is stored instead of kōjō’s text. Leave it as it is to keep kōjō’s.' }),
      ]
      : [
        op.topic && h('strong', null, op.topic),
        h('p', { class: 'op__text' }, op.content || ''),
      ],
    op.original_topic && h('p', { class: 'op__note' }, 'kōjō’s topic was ', h('q', null, op.original_topic), '.'),
    op.original && h('details', { class: 'op__note' }, h('summary', null, 'kōjō’s text, before it was edited'), h('p', { class: 'op__text' }, op.original)));
}

// A for_people item: kōjō suggests the text, a person writes it where it
// belongs. Its tick says it was handed over.
function forPeople(ctx, op) {
  const { choice } = ctx;
  const text = () => choice.edits[op.id]?.content ?? op.content ?? '';
  const block = h('pre', { class: 'code' }, text());
  const area = h('div');
  const copy = h('button', {
    class: 'btn btn--small', type: 'button',
    on: {
      click: async () => {
        try {
          await navigator.clipboard.writeText(text());
          toast('Text copied');
        } catch {
          const range = document.createRange();
          range.selectNodeContents(block);
          getSelection()?.removeAllRanges();
          getSelection()?.addRange(range);
        }
      },
    },
  }, 'Copy');
  const editBtn = ctx.decide && h('button', {
    class: 'btn btn--small btn--quiet', type: 'button',
    on: {
      click: () => {
        editBtn.hidden = true;
        set(area, field('Text', textArea({
          value: text(), rows: 6, data: { field: 'content' },
          onChange: (v) => { choice.edits[op.id] = { content: v }; block.textContent = v; },
        }), { hint: 'Kept with the decision, as what was handed over.' }));
      },
    },
  }, 'Edit the text');
  return h('div', { class: 'op__side' },
    label('Suggested text'),
    block,
    h('div', { class: 'btnrow' }, copy, editBtn),
    area,
    op.original && h('details', { class: 'op__note' }, h('summary', null, 'kōjō’s text, before it was edited'), h('p', { class: 'op__text' }, op.original)));
}

// A file of .factory/memory as the pull request writes it, against the
// default branch the proposal was written for. Read-only: it is edited in
// the pull request.
function fileDiff(ctx, op) {
  const before = ctx.p.base_files?.[op.path] ?? '';
  const after = op.op === 'remove_file' ? '' : op.content ?? '';
  const d = lineDiff(before, after);
  const name = memoryFile(op.path);
  const sign = { add: '+', del: '−', eq: ' ' };
  return h('div', { class: 'formgrid' },
    op.server && h('p', { class: 'muted' }, `The note on ${op.server}, kept in its file.`),
    op.op === 'file' && !Object.hasOwn(ctx.p.base_files || {}, op.path) && h('p', { class: 'muted' }, 'A new file.'),
    h('figure', { class: 'diff' },
      h('figcaption', { class: 'diff__file' }, h('span', null, name),
        h('span', { class: 'diff__stat' }, h('span', { class: 'diff__add-n' }, `+${d.added}`), ' ', h('span', { class: 'diff__del-n' }, `−${d.removed}`))),
      d.rows.length === 0
        ? h('p', { class: 'diff__same' }, 'No difference from the default branch.')
        : h('div', { class: 'diff__body', tabIndex: 0, role: 'group', 'aria-label': `Diff of ${name}` },
          h('table', { class: 'diff__table' }, h('tbody', null, d.rows.map((r) => (r.type === 'skip'
            ? h('tr', { class: 'diff__row--hunk' }, h('td', { class: 'diff__ln' }), h('td', { class: 'diff__ln' }), h('td', { colSpan: 2 }, r.text))
            : h('tr', { class: `diff__row--${r.type}` },
              h('td', { class: 'diff__ln' }, r.a ?? ''), h('td', { class: 'diff__ln' }, r.b ?? ''),
              h('td', { class: 'diff__sign' }, sign[r.type]), h('td', null, r.text)))))))));
}

// The evidence an operation cites, each a chip that opens what it names.
function evidenceRow(ctx, op) {
  const refs = op.evidence || [];
  if (refs.length === 0) return null;
  const byRef = new Map((ctx.p.evidence || []).map((e) => [e.ref, e]));
  return h('div', { class: 'op__foot' }, h('span', { class: 'faint' }, 'Evidence'),
    refs.map((ref) => {
      const e = byRef.get(ref);
      return h('button', {
        class: 'chip', type: 'button', title: e ? evidenceLabel(e.kind) : 'not among the evidence',
        on: { click: () => openEvidence(ctx, ref, e) },
      }, ref, e && ` ${evidenceLabel(e.kind)}`);
    }));
}

async function openEvidence(ctx, ref, e) {
  const title = `${ref}: ${e ? evidenceLabel(e.kind) : 'evidence'}`;
  if (!e) return openDialog({ title, body: h('p', null, 'The proposal holds no evidence by that name.') });
  if (e.kind === 'flag') return openDialog({ title, wide: true, body: flagDetails(ctx.res.flags?.[e.flag_id], e) });
  if (e.kind === 'source') return openSource(ctx, ref, e, title);
  return openDialog({ title, wide: true, body: memoryDetails(ctx.res.memories?.[e.memory_id], e) });
}

// A source result is the pass's call of a source's tool: the step that
// recorded it, in the replay of the curator's session.
async function openSource(ctx, ref, e, title) {
  const sid = ctx.p.session_id;
  // A reading that failed is not kept: the next opening asks again.
  let failed = null;
  try {
    if (sid && !ctx.steps) ctx.steps = (await api.get(`/sessions/${encodeURIComponent(sid)}/steps`)).steps || [];
  } catch (err) {
    ctx.steps = null;
    failed = err;
  }
  const step = sid && !failed && sourceStep(ctx.steps, ref);
  let where;
  if (step) {
    where = h('p', null, h('a', { href: `/sessions/${encodeURIComponent(sid)}?step=${encodeURIComponent(step.id)}` }, 'Open the call in the session’s replay'),
      h('span', { class: 'faint' }, ' (the step keeps the first 4,096 bytes of the answer).'));
  } else if (failed) {
    where = h('p', { class: 'field__error' }, 'The session’s steps could not be read, so the call cannot be found in its replay',
      failed.message ? [': ', failed.message] : '.');
  } else {
    where = h('p', { class: 'faint' }, sid ? 'The session’s replay has no step for it.' : 'The proposal names no session to look in.');
  }
  openDialog({
    title,
    body: h('div', { class: 'formgrid' },
      h('p', null, `What the pass read with ${e.server || 'a source'}’s tool `, h('span', { class: 'mono' }, e.text || '—'), '.'),
      where),
  });
}

function flagDetails(f, e) {
  if (!f) return h('p', { class: 'faint' }, 'The flag no longer exists.', e?.text ? [' It said: ', h('q', null, e.text)] : '');
  const used = f.used_by || f.read_by;
  return h('dl', { class: 'kv' },
    h('dt', null, 'Kind'), h('dd', null, `${f.kind}, about ${f.about === 'other' ? 'something else' : `a ${f.about}`}`),
    f.subject && [h('dt', null, 'Subject'), h('dd', { class: 'mono' }, f.subject)],
    h('dt', null, 'What'), h('dd', { class: 'op__text' }, f.what || ''),
    f.correction && [h('dt', null, 'Correction'), h('dd', { class: 'op__text' }, f.correction)],
    f.how_known && [h('dt', null, 'How it is known'), h('dd', { class: 'op__text' }, f.how_known)],
    h('dt', null, 'Status'), h('dd', null, f.status, f.reason ? [' (', h('q', null, f.reason), ')'] : ''),
    f.skill && [h('dt', null, 'Skill'), h('dd', { class: 'mono' }, f.skill)],
    f.repo && [h('dt', null, 'Repository'), h('dd', { class: 'mono' }, f.repo)],
    f.session_id && [h('dt', null, 'Raised in'), h('dd', null, h('a', {
      href: `/sessions/${encodeURIComponent(f.session_id)}${f.step_id ? `?step=${encodeURIComponent(f.step_id)}` : ''}`,
    }, 'its session'), `, ${relative(f.created_at)}`)],
    used && [h('dt', null, f.used_by ? 'Used by' : 'Read by'), h('dd', null, h('a', { href: proposalPath(used) }, 'a proposal'))]);
}

function memoryDetails(m, e) {
  if (!m) return h('p', { class: 'faint' }, 'The memory no longer exists.');
  const gone = replacedBy(m);
  return h('dl', { class: 'kv' },
    m.topic && [h('dt', null, 'Topic'), h('dd', null, m.topic)],
    h('dt', null, 'Text'), h('dd', { class: 'op__text' }, m.content || ''),
    h('dt', null, 'Kind'), h('dd', null, m.kind || 'fact', m.server ? [' on ', h('span', { class: 'mono' }, m.server)] : ''),
    m.skill && [h('dt', null, 'Skill'), h('dd', { class: 'mono' }, m.skill)],
    h('dt', null, 'Scope'), h('dd', { class: 'mono' }, m.repo || 'organisation'),
    h('dt', null, 'Came from'), h('dd', null, cameFrom(m)),
    h('dt', null, 'Saved'), h('dd', null, shortDateTime(m.created_at)),
    m.retired_at && [h('dt', null, 'Retired'), h('dd', null, shortDateTime(m.retired_at),
      gone?.file ? ['; folded into ', h('span', { class: 'mono' }, gone.file)] : gone?.memory ? ['; replaced by ', h('span', { class: 'mono' }, gone.memory)] : '')],
    e?.kind === 'lesson' && e.url && [h('dt', null, 'Review'), h('dd', null, externalLink(e.url))]);
}

// Approve selected, approve all, reject: for an operator, while the
// proposal is ready and no approval is at work on it.
function decision(ctx) {
  const { p, choice } = ctx;
  if (p.status === 'approved' && p.pull_request?.number) {
    return h('div', { class: 'savebar' }, h('span', null, 'It waits for '), externalLink(p.pull_request.url, `pull request #${p.pull_request.number}`));
  }
  if (p.status !== 'ready' || p.approving) return null;
  if (!can('operator')) return h('p', { class: 'muted' }, 'Approving or rejecting needs the operator role.');
  const ops = p.operations || [];
  const refusal = h('div');
  const count = h('span', { class: 'muted' });
  const selected = h('button', { class: 'btn btn--primary', type: 'button', on: { click: () => approve(false) } }, 'Approve selected');
  const all = h('button', { class: 'btn', type: 'button', on: { click: () => approve(true) } }, 'Approve all');
  const reject = h('button', { class: 'btn btn--danger', type: 'button', on: { click: () => rejectDialog(p, ctx.reload) } }, 'Reject');
  ctx.update = () => {
    const n = ops.filter((op) => choice.ticks.has(op.id)).length;
    selected.disabled = n === 0;
    count.textContent = `${n} of ${ops.length} selected`;
  };
  ctx.update();
  all.disabled = ops.length === 0;

  async function approve(every) {
    const ticks = every ? ops.map((op) => op.id) : choice.ticks;
    // A box a person emptied is refused at its operation: the server would
    // keep kōjō's text there, which the page no longer shows.
    const problems = approvalProblems(p, ticks, choice.edits);
    for (const [id, el] of ctx.problems || []) {
      el.textContent = problems[id]?.message || '';
      el.hidden = !problems[id];
    }
    const first = Object.keys(problems)[0];
    if (first) {
      set(refusal, banner('error', 'Not approved', h('p', null, 'An operation you approve has an empty box. Nothing was sent.')));
      const card = document.getElementById(`op-${first}`);
      card?.scrollIntoView({ block: 'center' });
      // The box approvalProblems names, not the first empty one: the
      // Topic box comes first and is empty on an operation with no topic.
      card?.querySelector(`[data-field="${problems[first].field}"]`)?.focus({ preventScroll: true });
      return;
    }
    const body = selection(p, ticks, choice.edits);
    if (!body) return;
    set(refusal);
    selected.disabled = true;
    all.disabled = true;
    try {
      const r = await api.post(`/knowledge/proposals/${encodeURIComponent(p.id)}/approve`, body);
      choice.ticks.clear();
      choice.edits = {};
      toast(r.status === 'approved' ? 'Approved: a pull request with the change is open'
        : r.status === 'partly_applied' ? 'Applied what was approved; the rest was declined' : 'Applied to team memory');
      ctx.reload();
    } catch (err) {
      all.disabled = false;
      ctx.update();
      set(refusal, banner('error', err.forbidden ? 'You cannot approve this' : 'The server refused the approval', h('p', null, err.message)));
    }
  }

  return h('div', null, refusal,
    h('div', { class: 'savebar' }, selected, all, reject, count,
      h('span', { class: 'faint' }, p.git ? 'In a repository that keeps its knowledge in git, approving a change to a file opens a pull request; without one, what is approved is applied at once.' : 'Only the operations approved are applied.')));
}

function rejectDialog(p, reload) {
  let reason = '';
  openDialog({
    title: 'Reject the proposal?',
    body: h('div', { class: 'formgrid' },
      h('p', null, 'Nothing it proposes is applied. Your reason is kept with the proposal; later passes over this scope see which operations were turned down, not why.'),
      field('Why', textArea({ rows: 3, autofocus: true, maxlength: MAX_REASON, placeholder: 'The two release memories say different things on purpose.', onChange: (v) => { reason = v; } }),
        { hint: `Required, at most ${MAX_REASON} characters.` })),
    submitLabel: 'Reject proposal',
    danger: true,
    onSubmit: async () => {
      const why = reason.trim();
      if (!why) throw new Error('Say why: the reason is kept with the proposal.');
      await api.post(`/knowledge/proposals/${encodeURIComponent(p.id)}/reject`, { reason: why });
      toast('Proposal rejected');
      reload();
    },
  });
}
