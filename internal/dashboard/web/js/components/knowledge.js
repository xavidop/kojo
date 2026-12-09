// The parts of the knowledge pages (the Memory page's flags, sources and
// proposals, a curator's proposal, the skill proposal's evidence) that are
// worked out from the API's answers alone, with no DOM, so they are tested
// under Node (internal/dashboard/knowledge_ui_test.go).

import { diffLines } from '../lib/linediff.js';

/** Words for each kind of evidence a proposal cites, a skill proposal's and a curator's. */
export const EVIDENCE_LABELS = {
  critic: 'goal critic',
  lesson: 'lesson',
  pull_request: 'pull request',
  flag: 'flag',
  message: 'message to a session',
  plan_revision: 'plan revision',
  follow_up: 'follow-up',
  trace: 'where runs struggled',
  memory: 'memory',
  note: 'note on a source',
  source: 'source result',
};

/** The words for an evidence kind; a kind the page does not know is shown by its name. */
export function evidenceLabel(kind) {
  const k = String(kind ?? '');
  return Object.hasOwn(EVIDENCE_LABELS, k) ? EVIDENCE_LABELS[k] : k.replace(/_/g, ' ') || 'evidence';
}

/** The sections of a curator's proposal, in the order the page shows them, and the operations each holds. */
const SECTIONS = [
  { id: 'memory', title: 'Memory changes', kinds: ['merge', 'rewrite', 'add', 'retire', 'note'] },
  { id: 'files', title: 'Files', kinds: ['file', 'remove_file'] },
  { id: 'dismissed', title: 'Flags dismissed', kinds: ['dismiss'] },
  { id: 'people', title: 'For people', kinds: ['for_people'] },
];

const operationsOf = (proposal) => (Array.isArray(proposal?.operations) ? proposal.operations.filter((op) => op && typeof op === 'object') : []);

/**
 * The four sections of a proposal in order, each with its operations in the
 * proposal's order. An operation of a kind the page does not know is shown
 * with the memory changes rather than left out.
 */
export function groupOperations(proposal) {
  const home = (op) => (SECTIONS.find((s) => s.kinds.includes(op.op)) || SECTIONS[0]).id;
  const ops = operationsOf(proposal);
  return SECTIONS.map((s) => ({ id: s.id, title: s.title, operations: ops.filter((op) => home(op) === s.id) }));
}

const TEXT_OPS = ['merge', 'rewrite', 'add', 'note'];

/** Whether an operation writes a memory with a topic: merge, rewrite, add, note. */
export function hasTopic(op) {
  return TEXT_OPS.includes(op?.op);
}

/**
 * Whether a person may change an operation's text before approving it: a
 * for_people item's always; a memory's (merge, rewrite, add, note) unless
 * the repository keeps its knowledge in git, where a file is edited in its
 * pull request. A retire, a dismiss, a file and a removal have no text here.
 */
export function editable(proposal, op) {
  if (op?.op === 'for_people') return true;
  return !proposal?.git && hasTopic(op);
}

const trimmed = (v) => (typeof v === 'string' ? v.trim() : '');

const editOf = (edits, op) => (edits && Object.hasOwn(edits, op.id) ? edits[op.id] : null);

/**
 * What stops the approval of the operations ticked, by operation ID: a box
 * a person emptied, as { field, message } where field is the box
 * ('content' or 'topic', the edit's own key). The server keeps the
 * curator's text or topic for a field an edit leaves empty, and cannot
 * remove a topic, so approving then would store what the page no longer
 * shows. Empty when nothing stops it.
 */
export function approvalProblems(proposal, ticks, edits) {
  const ticked = new Set(ticks || []);
  const out = {};
  for (const op of operationsOf(proposal)) {
    const e = editOf(edits, op);
    if (!ticked.has(op.id) || !e || !editable(proposal, op)) continue;
    const untick = op.op === 'for_people' ? 'untick “Handed over”' : 'untick the operation';
    if (typeof e.content === 'string' && !e.content.trim() && trimmed(op.content)) {
      out[op.id] = { field: 'content', message: `The text is empty: write it, or ${untick}. An empty box would store kōjō’s text, which this page no longer shows.` };
    } else if (hasTopic(op) && typeof e.topic === 'string' && !e.topic.trim() && trimmed(op.topic)) {
      out[op.id] = { field: 'topic', message: `The topic is empty, and a topic cannot be removed here: write one, or ${untick}.` };
    }
  }
  return out;
}

/**
 * The body of POST /knowledge/proposals/{id}/approve for the operations
 * ticked (a Set or an array of IDs) and the person's text (edits: by ID,
 * { content, topic }). It is { all: true } when every operation is ticked
 * and none edited; otherwise the ticked IDs in the proposal's order, with
 * the edits that change a ticked operation's text. Null when nothing is
 * ticked, and when a ticked operation has a box a person emptied
 * (approvalProblems): nothing is sent then.
 */
export function selection(proposal, ticks, edits) {
  const ops = operationsOf(proposal);
  const ticked = new Set(ticks || []);
  const chosen = ops.filter((op) => ticked.has(op.id));
  if (chosen.length === 0) return null;
  if (Object.keys(approvalProblems(proposal, ticks, edits)).length > 0) return null;
  const changes = {};
  for (const op of chosen) {
    const e = editOf(edits, op);
    if (!e || !editable(proposal, op)) continue;
    const change = {};
    const content = trimmed(e.content);
    if (content && content !== trimmed(op.content)) change.content = content;
    const topic = trimmed(e.topic);
    if (hasTopic(op) && topic && topic !== trimmed(op.topic)) change.topic = topic;
    if (Object.keys(change).length > 0) changes[op.id] = change;
  }
  const edited = Object.keys(changes).length > 0;
  if (chosen.length === ops.length && !edited) return { all: true };
  const body = { operations: chosen.map((op) => op.id) };
  if (edited) body.edits = changes;
  return body;
}

/**
 * A line diff of two texts, with `context` unchanged lines kept around each
 * change and the rest folded into one row that counts them.
 * rows: [{ type: 'eq'|'add'|'del'|'skip', text, a, b }], a and b the line
 * numbers on each side. A missing text is an empty one: a new file, or a
 * removed one.
 */
export function lineDiff(before, after, context = 3) {
  const ops = diffLines(before ?? '', after ?? '');
  const keep = new Array(ops.length).fill(false);
  let added = 0;
  let removed = 0;
  ops.forEach((o, i) => {
    if (o.type === 'eq') return;
    if (o.type === 'add') added++;
    else removed++;
    for (let k = Math.max(0, i - context); k <= Math.min(ops.length - 1, i + context); k++) keep[k] = true;
  });
  const rows = [];
  let skipped = 0;
  const flush = () => {
    if (skipped > 0) rows.push({ type: 'skip', text: `${skipped} unchanged line${skipped === 1 ? '' : 's'}` });
    skipped = 0;
  };
  ops.forEach((o, i) => {
    if (!keep[i]) {
      skipped++;
      return;
    }
    flush();
    rows.push({ type: o.type, text: o.text, a: o.a, b: o.b });
  });
  flush();
  return { rows, added, removed };
}

/** A flag's statuses. */
export const FLAG_STATUSES = ['open', 'used', 'dismissed', 'expired'];

/**
 * The query of GET /knowledge/flags for the Flags tab's filters: repo (the
 * repository of the session that raised the flag), skill, about and status.
 * Empty filters are left out; a status that is none of the four (the tab's
 * "any status") is no filter.
 */
export function flagQuery(filters) {
  const q = {};
  for (const key of ['repo', 'skill', 'about']) {
    const v = trimmed(filters?.[key]);
    if (v) q[key] = v;
  }
  const status = trimmed(filters?.status);
  if (FLAG_STATUSES.includes(status)) q.status = status;
  q.limit = 200;
  return q;
}

/** The Memory page's tabs, its Memories tab's views, and the kinds the team view's select offers. */
export const MEMORY_TABS = ['memories', 'sources', 'flags', 'proposals'];
const MEMORY_VIEWS = ['team', 'lessons', 'mine'];
const MEMORY_KINDS = ['fact', 'procedure', 'lesson'];

/** Whether s can be a skill's name (config.SkillNameRE). */
export function isSkillName(s) {
  return typeof s === 'string' && /^[a-z0-9][a-z0-9-]{0,62}$/.test(s);
}

/**
 * The Memory page's filters from its address (a URLSearchParams), each
 * kept only when it is a value the page itself offers: a tab and a view of
 * its own, a kind of the team view's select, a repository among repos (the
 * enabled ones; none when they could not be read), a skill's name, a flag
 * status of the Flags tab's select or "all", retired as the checkbox writes
 * it. A value left out is never sent to the API: the page shows its
 * default for it. Nothing else of the address (limit, about, scope, …) is
 * read.
 */
export function memoryFilters(query, repos) {
  const get = (key) => trimmed(query?.get?.(key) ?? '');
  const view = MEMORY_VIEWS.includes(get('view')) ? get('view') : 'team';
  // Retired memories are listed, not searched (the API refuses q with
  // them), and a person's own memories have none to show.
  const retired = view !== 'mine' && get('retired') === '1';
  const status = get('status');
  return {
    tab: MEMORY_TABS.includes(get('tab')) ? get('tab') : 'memories',
    view,
    repo: Array.isArray(repos) && repos.includes(get('repo')) ? get('repo') : '',
    skill: isSkillName(get('skill')) ? get('skill') : '',
    kind: view === 'team' && MEMORY_KINDS.includes(get('kind')) ? get('kind') : '',
    retired,
    q: retired ? '' : get('q'),
    status: status === 'all' || FLAG_STATUSES.includes(status) ? status : 'open',
  };
}

/** A scope (org or repo:<id>) in words. */
export function scopeName(scope) {
  const s = String(scope || 'org');
  return s === 'org' ? 'the organisation' : s.replace(/^repo:/, '');
}

/** A curator's proposal's statuses: [words, tag kind]. */
const CURATION_STATUS = {
  proposing: ['being written', 'signal'],
  ready: ['ready for review', 'warn'],
  approved: ['waits for its pull request', 'ink'],
  applied: ['applied', 'ok'],
  partly_applied: ['partly applied', 'ok'],
  rejected: ['rejected', 'line'],
  nothing_to_propose: ['nothing to propose', 'line'],
  failed: ['failed', 'fail'],
  expired: ['expired', 'line'],
};

/** The words and tag kind of a curator's proposal's status. */
export function curationStatus(status) {
  const s = String(status || '');
  return Object.hasOwn(CURATION_STATUS, s) ? CURATION_STATUS[s] : [s.replace(/_/g, ' ') || 'unknown', 'line'];
}

/**
 * The reason kōjō gives a proposal whose pull request closed unmerged:
 * core's knowledgeClosed, which TestTheDashboardKnowsTheClosedReason in
 * internal/core compares with this.
 */
const CLOSED_UNMERGED = 'its pull request was closed without merging';

/**
 * Whether a rejected proposal ended because its pull request was closed
 * without merging, or because kōjō ended it (then its reason is not
 * CLOSED_UNMERGED and says why), not by a person's rejection. Only an
 * approved git-mode proposal has a pull request that can close, and an
 * approval gives every operation a decision (approved, or declined when
 * it was not chosen), which closing keeps; a person rejects only a
 * proposal that is ready, whose operations have none.
 */
export function closedUnmerged(p) {
  return p?.status === 'rejected' && !!p.git && operationsOf(p).some((op) => op.decision);
}

const FILE_OPS = new Set(['file', 'remove_file']);

/**
 * Whether an applied proposal was applied by its pull request's merge.
 * Only a merge applies a change to a file: an approval that chooses one
 * opens a pull request and waits for it, and an approval that chooses none
 * is applied at once and declines every file. A pull request record alone
 * says nothing: an earlier attempt that failed leaves one.
 */
export function mergedPullRequest(p) {
  return (p?.status === 'applied' || p?.status === 'partly_applied')
    && operationsOf(p).some((op) => FILE_OPS.has(op.op) && op.decision === 'applied');
}

/**
 * Whether a git-mode proposal's pull request merged into another branch
 * than the default one: then every operation that waited for it is
 * declined with a note that says so (core's planMerge). An approval never
 * declines a file operation with a note in git mode (one it did not choose
 * has none), so such a note on one is the merge's.
 */
function mergedElsewhere(p) {
  return p?.status === 'partly_applied'
    && operationsOf(p).some((op) => FILE_OPS.has(op.op) && op.decision === 'declined' && op.note);
}

/**
 * What the Pull request row of a git-mode proposal says: { number, url,
 * note } for a pull request, else { text }. A record is the proposal's own
 * unless the proposal was applied at once (an approval that chose no
 * file): then it is what an earlier attempt left, which did not merge.
 */
export function pullRequestRow(p) {
  const pr = p?.pull_request;
  if (pr?.number) {
    let note = '';
    if (mergedElsewhere(p)) note = 'merged into another branch than the default one: nothing that waited for it was applied';
    else if ((p.status === 'applied' || p.status === 'partly_applied') && !mergedPullRequest(p)) {
      note = "an earlier attempt's, not merged: this approval was applied at once";
    }
    return { number: pr.number, url: pr.url || '', note };
  }
  return { text: p?.status === 'ready' || p?.status === 'proposing' ? 'none yet' : 'none' };
}

// What a git-mode approval applied at once, while the rest waited for its
// pull request: the operations it marks applied or handed over.
function tookEffect(p) {
  const applied = operationsOf(p).filter((op) => op.decision === 'applied');
  if (applied.length === 0) return '';
  const handed = applied.some((op) => op.op === 'for_people');
  const other = applied.some((op) => op.op !== 'for_people');
  const marks = handed && other ? 'applied or handed over' : handed ? 'handed over' : 'applied';
  return ` The operations marked ${marks} below took effect at the approval.`;
}

/**
 * The banner of a curator's proposal, worded from the answer's fields:
 * { kind, title, parts } where parts are strings and the page's own
 * tokens: { time } a moment, shown relative; { pr: true } the proposal's
 * pull request; { quote } a person's words. Null when there is nothing to
 * say. Who approved is decided_by, kept when its pull request later
 * merges or closes; when is the decision's own time: closed_at for an
 * approval applied at once (in a scope that keeps its knowledge in git
 * too, when it chose no file), updated_at while an approval waits for its
 * pull request (nothing writes the proposal in between), and no time once
 * that pull request merged or closed, which is then closed_at.
 */
export function outcomeWords(p) {
  if (!p) return null;
  // A person's name or email is shown as it is written.
  const Who = p.decided_by || 'A person';
  const at = (t) => (t ? [' ', { time: t }] : []);
  const pr = { pr: true };
  const notApplied = ' The operations that were not applied are struck through below, each with the reason.';
  switch (p.status) {
    case 'proposing':
      return { kind: '', title: 'kōjō is writing the proposal', parts: ['This page follows it. Nothing in team memory changes until a person approves an operation here.'] };
    case 'ready':
      if (p.approving) {
        return {
          kind: '', title: 'An approval is at work',
          parts: [`${p.approving.by || 'Someone'} approved it`, ...at(p.approving.at), '; kōjō is opening its pull request. This page follows it.'],
        };
      }
      return p.note ? { kind: '', title: null, parts: [p.note] } : null;
    case 'approved': {
      // A retire waits for the pull request with the files; everything
      // else the approval chose was applied then.
      const retires = operationsOf(p).some((op) => op.op === 'retire' && op.decision === 'approved');
      return {
        kind: '', title: 'Approved: it waits for its pull request',
        parts: [`${Who} approved it`, ...at(p.updated_at), `. Its changes to files${retires ? ', and the memories it retires,' : ''} wait for `, pr,
          `: they take effect when it merges into the default branch, and closing it unmerged leaves them undone.${tookEffect(p)}`],
      };
    }
    case 'applied':
      if (mergedPullRequest(p)) return { kind: 'ok', title: 'Applied', parts: ['Applied', ...at(p.closed_at), ', when ', pr, ` merged. ${Who} approved it.`] };
      return { kind: 'ok', title: 'Applied', parts: [`${Who} approved it`, ...at(p.closed_at), ', and it was applied then.', ...(p.note ? [` ${p.note}`] : [])] };
    case 'partly_applied':
      if (mergedElsewhere(p)) {
        return { kind: '', title: 'Merged into another branch',
          parts: [`${Who} approved it; `, pr, ' then merged into another branch than the default one', ...at(p.closed_at),
            `, so the changes to files and any memories it was to retire were not applied.${tookEffect(p)}`] };
      }
      if (mergedPullRequest(p)) return { kind: 'ok', title: 'Partly applied', parts: ['Applied in part', ...at(p.closed_at), ', when ', pr, ` merged. ${Who} approved it.${notApplied}`] };
      return { kind: 'ok', title: 'Partly applied', parts: [`${Who} approved it`, ...at(p.closed_at), `, and it was applied in part then.${notApplied}`] };
    case 'rejected':
      if (closedUnmerged(p) && p.reason && p.reason !== CLOSED_UNMERGED) {
        // kōjō ended it, and its reason says why (its repository's forge
        // left the configuration, so nothing could read or close its pull
        // request): a person cannot reject an approved proposal.
        return {
          kind: '', title: 'Ended by kōjō',
          parts: [`${Who} approved it; kōjō ended it`, ...at(p.closed_at), `: ${p.reason.trim().replace(/[.!?…]$/, '')}. `,
            `The changes to files and any memories it was to retire were not applied.${tookEffect(p)}`],
        };
      }
      if (closedUnmerged(p)) {
        // Closing declines what waited for the merge; what the approval
        // applied at once stays applied.
        return {
          kind: '', title: 'Its pull request was closed without merging',
          parts: [`${Who} approved it; `, pr, ' was then closed without merging', ...at(p.closed_at),
            `, so the changes to files and any memories it was to retire were not applied.${tookEffect(p)}`],
        };
      }
      return {
        kind: '', title: 'Rejected',
        // A reason that ends its own sentence gets no second full stop.
        parts: [`${Who} turned it down`, ...at(p.closed_at),
          ...(p.reason ? [': ', { quote: p.reason }, `${/[.!?…]$/.test(p.reason.trim()) ? '' : '.'} Later passes see which operations were turned down, not the reason.`] : ['.'])],
      };
    case 'nothing_to_propose':
      return { kind: '', title: 'Nothing to propose', parts: p.note ? [p.note] : [] };
    case 'failed':
      return { kind: 'error', title: 'The pass failed', parts: p.note ? [p.note] : [] };
    case 'expired':
      return { kind: '', title: 'Expired', parts: ['Expired', ...at(p.closed_at), '.', p.note ? ` ${p.note}` : ' Nobody decided it in time, and nothing was applied.'] };
    default:
      return p.note ? { kind: '', title: null, parts: [p.note] } : null;
  }
}

/** Why a curator's pass ran, in words. */
export function whyWords(c) {
  switch (c?.why) {
    case 'flag': return 'flags no pass had read';
    case 'unreviewed': return 'memories no pass had reviewed';
    case 'time': return 'time since the last pass, with memories added since';
    case 'manual': return c.requested_by ? `asked for by ${c.requested_by}` : 'asked for by hand';
    default: return c?.why ? String(c.why) : 'the periodic check';
  }
}

/** Where a memory's curated text lives in a repository: .factory/memory/<path>. */
export function memoryFile(path) {
  return `.factory/memory/${String(path || '')}`;
}

/**
 * What replaced a retired memory: { file } for a memory folded into a
 * .factory/memory file by a merged pull request (superseded_by git:<path>),
 * { memory } for one another memory replaced, null for one retired with
 * nothing in its place.
 */
export function replacedBy(m) {
  const s = String(m?.superseded_by || '');
  if (!s) return null;
  if (s.startsWith('git:')) return { file: memoryFile(s.slice(4)) };
  return { memory: s };
}

/**
 * The step of a curator's session that a source result's reference names:
 * S<n> is the pass's n-th call of a source's tool, and kōjō records each as
 * a tool step named <server>__<tool>, in the order they ran. A call kōjō
 * refused made no step and has no reference. Null when the session holds
 * no such step.
 */
export function sourceStep(steps, ref) {
  const m = /^S([1-9][0-9]*)$/.exec(String(ref ?? ''));
  if (!m) return null;
  const calls = (Array.isArray(steps) ? steps : [])
    .filter((s) => s && s.kind === 'tool' && String(s.name ?? '').includes('__'))
    .sort((a, b) => (a.seq ?? 0) - (b.seq ?? 0));
  return calls[Number(m[1]) - 1] || null;
}

/** The page of a proposal a flag was used by: a curator's (cur_…) or a skill's. */
export function proposalPath(id) {
  const s = String(id ?? '');
  return s.startsWith('cur_') ? `/memory/proposals/${encodeURIComponent(s)}` : `/skills/proposals/${encodeURIComponent(s)}`;
}

/** Words for each operation of a curator's proposal. */
const OP_LABELS = {
  merge: 'merge',
  rewrite: 'rewrite',
  add: 'add',
  retire: 'retire',
  note: 'note on a source',
  dismiss: 'dismiss a flag',
  for_people: 'for people',
  file: 'write a file',
  remove_file: 'remove a file',
};

/** The words for an operation's kind; one the page does not know is shown by its name. */
export function opLabel(kind) {
  const k = String(kind ?? '');
  return Object.hasOwn(OP_LABELS, k) ? OP_LABELS[k] : k.replace(/_/g, ' ') || 'operation';
}

/**
 * Where a memory came from, in words: { text } with { href } for a page of
 * the dashboard (a session, a curator's proposal) or { url } for a review's
 * address, which came from a forge and becomes a link only when it is
 * http(s). A session wrote session:<id>, a person user:<who>, a review
 * review:<number>:<reviewer>, an approved proposal curator:<id>. Text ''
 * when the memory names no source.
 */
export function origin(m) {
  const s = String(m?.source ?? '');
  if (s.startsWith('session:')) return { text: 'a session', href: `/sessions/${encodeURIComponent(s.slice(8))}` };
  if (s.startsWith('user:')) return { text: `added by ${s.slice(5)}` };
  if (s.startsWith('curator:')) return { text: 'a curator’s proposal', href: proposalPath(s.slice(8)) };
  if (s.startsWith('review:')) {
    const [number, ...who] = s.slice(7).split(':');
    const reviewer = who.join(':');
    return { text: `a review of #${number}${reviewer ? ` by ${reviewer}` : ''}`, url: String(m?.url ?? '') };
  }
  return { text: s };
}

/** The bytes a text takes, as the server counts a note's 2,000. */
export function byteLength(text) {
  return new TextEncoder().encode(String(text ?? '')).length;
}
