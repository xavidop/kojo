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

/**
 * The body of POST /knowledge/proposals/{id}/approve for the operations
 * ticked (a Set or an array of IDs) and the person's text (edits: by ID,
 * { content, topic }). It is { all: true } when every operation is ticked
 * and none edited; otherwise the ticked IDs in the proposal's order, with
 * the edits that change a ticked operation's text. A field left empty keeps
 * the curator's, so it is not sent. Null when nothing is ticked.
 */
export function selection(proposal, ticks, edits) {
  const ops = operationsOf(proposal);
  const ticked = new Set(ticks || []);
  const chosen = ops.filter((op) => ticked.has(op.id));
  if (chosen.length === 0) return null;
  const changes = {};
  for (const op of chosen) {
    const e = edits && Object.hasOwn(edits, op.id) ? edits[op.id] : null;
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
