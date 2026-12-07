// Session replay: the recorded steps of a session as a tree. This is the
// dashboard's main observability view, so it is built for long traces: one
// dense row per step, a waterfall, failures that stand out and can be jumped
// between, filters by kind and text, and a detail panel per step that shows
// commands as a terminal would and everything else as readable JSON.

import { h, externalLink, uid, set } from '../dom.js';
import { cssToken, tag } from './bits.js';
import { OPEN_ALL_LIMIT, collapseAll, expandAll } from './fold.js';
import { jsonView, compact } from './json.js';
import { markdown } from './markdown.js';
import { lineCounts, provenanceView } from './provenance.js';
import { duration, money, offset, time, tokenCounts, dateTime, words } from '../format.js';

const KIND_LABEL = {
  orchestrator: 'orch', subagent: 'agent', model: 'model', tool: 'tool', exec: 'exec',
  critic: 'critic', merge: 'merge', surface: 'surface', sandbox: 'sandbox', message: 'message', plan: 'plan', agent: 'cli',
};
const KIND_NAME = {
  orchestrator: 'Orchestrator turns', subagent: 'Subagents', model: 'Model turns', tool: 'Tool calls', exec: 'Sandbox commands',
  critic: 'Critic verdicts', merge: 'Merge decisions', surface: 'Surface actions', sandbox: 'Sandbox lifecycle',
  message: 'Messages people sent', plan: 'Plans written before code changed',
  agent: 'Runs on a coding-agent CLI',
};
// Above this many steps a fresh trace opens with passing subagents folded.
const FOLD_ABOVE = 250;

const obj = (v) => (v && typeof v === 'object' && !Array.isArray(v) ? v : {});

// A step failed when it errored, or when it is a verdict that says no.
function stepFailed(s) {
  if (s.status === 'failed') return true;
  const out = obj(s.output);
  if (s.kind === 'critic' || s.kind === 'subagent') return out.passed === false;
  if (s.kind === 'agent') return typeof out.outcome === 'string' && out.outcome !== 'ok';
  if (s.kind === 'exec' && typeof out.passed === 'boolean') return !out.passed && !out.skipped;
  return false;
}

function buildTree(steps) {
  const nodes = new Map();
  const roots = [];
  const sorted = steps.slice().sort((a, b) => a.seq - b.seq);
  for (const s of sorted) nodes.set(s.id, { step: s, children: [], parent: null, depth: 0, failed: stepFailed(s), failedInside: 0 });
  for (const s of sorted) {
    const n = nodes.get(s.id);
    const p = s.parent_id && s.parent_id !== s.id ? nodes.get(s.parent_id) : null;
    if (p) { n.parent = p; p.children.push(n); } else roots.push(n);
  }
  const order = [];
  const walk = (n, depth) => {
    n.depth = depth;
    order.push(n);
    for (const c of n.children) {
      walk(c, depth + 1);
      n.failedInside += c.failedInside + (c.failed ? 1 : 0);
    }
  };
  roots.forEach((r) => walk(r, 0));
  return { nodes, roots, order };
}

function haystack(n) {
  if (n.hay === undefined) {
    const s = n.step;
    n.hay = [s.name, s.kind, s.error, s.model, JSON.stringify(s.input ?? ''), JSON.stringify(s.output ?? '')].join(' ').toLowerCase();
  }
  return n.hay;
}

/**
 * Creates the replay. Call update(steps, session) whenever fresh data
 * arrives; expansion, open details, filters and focus survive updates.
 */
export function replay() {
  const state = {
    tree: buildTree([]),
    collapsed: new Set(),
    open: new Set(),
    kinds: new Set(), // empty means every kind
    failuresOnly: false,
    query: '',
    focus: null,
    t0: 0,
    t1: 1,
    seeded: false,
    prov: provenanceView(null), // which lines each step wrote, from the session's result
    provSig: '',
  };
  const details = new Map(); // step id → {sig, node}: keeps a panel's own state across refreshes
  const treeId = uid('trace');

  const list = h('div', { class: 'trace', role: 'tree', id: treeId, 'aria-label': 'Steps of the session' });
  const count = h('span', { class: 'replay__count', role: 'status' });
  const kindBox = h('div', { class: 'replay__group', role: 'group', 'aria-label': 'Show only these kinds' });
  const failBtn = h('button', {
    class: 'btn btn--small', type: 'button', 'aria-pressed': 'false',
    on: { click: () => { state.failuresOnly = !state.failuresOnly; draw(); } },
  });
  const prevBtn = h('button', { class: 'btn btn--small', type: 'button', on: { click: () => jump(-1) } }, 'Previous failure');
  const nextBtn = h('button', { class: 'btn btn--small', type: 'button', on: { click: () => jump(1) } }, 'Next failure');
  const search = h('input', {
    class: 'input replay__search', type: 'search', placeholder: 'Find in steps', 'aria-label': 'Find in steps',
    on: { input: (e) => { state.query = e.target.value.trim().toLowerCase(); draw(); } },
  });

  const bar = h('div', { class: 'replay__bar' },
    h('div', { class: 'replay__group' },
      h('button', {
        class: 'btn btn--small', type: 'button',
        title: `Unfold every step and show its input and output (above ${OPEN_ALL_LIMIT} steps, unfold only)`,
        on: {
          click: () => {
            // The steps on screen once nothing is folded: with a filter on,
            // the ones that match, not the dimmed steps they sit inside.
            state.collapsed.clear();
            expandAll(state, visibleRows().filter((r) => !r.dim).map((r) => r.n.step.id));
            draw();
          },
        },
      }, 'Expand all'),
      h('button', {
        class: 'btn btn--small', type: 'button',
        title: 'Fold every step and hide every input and output',
        on: {
          click: () => {
            collapseAll(state, state.tree.order.filter((n) => n.children.length).map((n) => n.step.id));
            draw();
          },
        },
      }, 'Collapse all')),
    h('span', { class: 'replay__sep', 'aria-hidden': 'true' }),
    kindBox,
    h('span', { class: 'replay__sep', 'aria-hidden': 'true' }),
    h('div', { class: 'replay__group' }, failBtn, prevBtn, nextBtn),
    search, count);

  const el = h('div', { class: 'replay' }, bar, list,
    h('p', { class: 'replay__hint' },
      'Click a step, or press ', h('kbd', null, 'Enter'), ', to see its input and output. ',
      h('kbd', null, '↑'), ' ', h('kbd', null, '↓'), ' move between steps, ',
      h('kbd', null, '←'), ' ', h('kbd', null, '→'), ' fold and unfold.'));

  function matches(n) {
    if (state.kinds.size && !state.kinds.has(n.step.kind)) return false;
    if (state.failuresOnly && !n.failed) return false;
    if (state.query && !haystack(n).includes(state.query)) return false;
    return true;
  }

  // The rows to show, top to bottom. With a filter on, a matching step
  // brings its ancestors along (dimmed) so its place in the tree stays clear.
  function visibleRows() {
    const filtering = state.kinds.size > 0 || state.failuresOnly || state.query !== '';
    const rows = [];
    if (!filtering) {
      const walk = (n) => {
        rows.push({ n, dim: false });
        if (!state.collapsed.has(n.step.id)) n.children.forEach(walk);
      };
      state.tree.roots.forEach(walk);
      return rows;
    }
    const keep = new Set();
    for (const n of state.tree.order) {
      if (!matches(n)) continue;
      for (let p = n; p && !keep.has(p); p = p.parent) keep.add(p);
    }
    for (const n of state.tree.order) if (keep.has(n)) rows.push({ n, dim: !matches(n) });
    return rows;
  }

  function draw() {
    const hadFocus = list.contains(document.activeElement) && document.activeElement.classList.contains('trace__row');
    const rows = visibleRows();
    const filtering = state.kinds.size > 0 || state.failuresOnly || state.query !== '';
    const total = state.tree.order.length;
    const failures = state.tree.order.filter((n) => n.failed);

    count.textContent = filtering ? `${rows.filter((r) => !r.dim).length} of ${total} steps match` : `${total} step${total === 1 ? '' : 's'}`;
    failBtn.textContent = `Failures only (${failures.length})`;
    failBtn.setAttribute('aria-pressed', String(state.failuresOnly));
    failBtn.disabled = failures.length === 0 && !state.failuresOnly;
    prevBtn.disabled = nextBtn.disabled = failures.length === 0;

    const kinds = new Map();
    for (const n of state.tree.order) kinds.set(n.step.kind, (kinds.get(n.step.kind) || 0) + 1);
    set(kindBox, ...[...kinds].map(([kind, n]) => h('button', {
      class: 'btn btn--small', type: 'button', 'aria-pressed': String(state.kinds.has(kind)),
      title: `Show only: ${KIND_NAME[kind] || kind}`,
      on: {
        click: () => {
          if (state.kinds.has(kind)) state.kinds.delete(kind); else state.kinds.add(kind);
          draw();
        },
      },
    }, `${KIND_LABEL[kind] || kind} ${n}`)));

    if (total === 0) {
      set(list, h('div', { class: 'state' },
        h('p', { class: 'state__title' }, 'No steps recorded yet'),
        h('p', { class: 'state__hint' }, 'Steps appear here as soon as a worker picks the session up.')));
      return;
    }
    if (rows.length === 0) {
      set(list, h('div', { class: 'state' },
        h('p', { class: 'state__title' }, 'No step matches'),
        h('p', { class: 'state__hint' }, 'Clear the search or the filters to see the whole trace.')));
      return;
    }

    if (!rows.some((r) => r.n.step.id === state.focus)) state.focus = rows[0].n.step.id;
    set(list, ...rows.map(({ n, dim }) => item(n, dim, filtering)));
    if (hadFocus) rowEl(state.focus)?.focus({ preventScroll: true });
  }

  function rowEl(id) {
    return list.querySelector(`[data-step="${CSS.escape(id)}"]`);
  }

  function item(n, dim, filtering) {
    const s = n.step;
    const id = s.id;
    const hasKids = n.children.length > 0;
    const folded = !filtering && state.collapsed.has(id);
    const isOpen = state.open.has(id);
    const start = time(s.started_at);
    const end = time(s.ended_at);
    const running = s.status === 'running';
    const p = preview(s);

    const twist = h('button', {
      class: 'trace__twist', type: 'button', tabIndex: -1, hidden: !hasKids || filtering,
      'aria-label': folded ? 'Unfold' : 'Fold',
      on: { click: (e) => { e.stopPropagation(); toggleFold(id); } },
    }, folded ? '▸' : '▾');

    const water = h('div', { class: 'trace__water', 'aria-hidden': 'true' });
    if (start) {
      const total = Math.max(1, state.t1 - state.t0);
      const bar2 = h('span', { class: `trace__span${running ? ' trace__span--running' : n.failed ? ' trace__span--failed' : ''}` });
      bar2.style.left = `${Math.min(99, Math.max(0, ((start - state.t0) / total) * 100))}%`;
      bar2.style.width = `${Math.max(0.5, (((end || new Date(state.t1)) - start) / total) * 100)}%`;
      water.append(bar2);
    }

    const row = h('div', {
      class: `trace__row${n.failed ? ' is-failed' : ''}${dim ? ' is-dim' : ''}${isOpen ? ' is-open' : ''}`,
      role: 'treeitem', tabIndex: state.focus === id ? 0 : -1,
      'aria-level': String(n.depth + 1), 'aria-expanded': hasKids ? String(!folded) : null,
      data: { step: id },
      on: {
        click: () => { state.focus = id; toggleOpen(id); },
        focus: () => { state.focus = id; },
        keydown: (e) => onKey(e, n),
      },
    },
    h('div', { class: 'trace__lead' },
      Array.from({ length: n.depth + 1 }, () => h('span', { class: 'trace__guide' })),
      twist,
      h('div', { class: 'trace__text' },
        h('span', { class: `kind kind--${cssToken(s.kind)}` }, KIND_LABEL[s.kind] || s.kind),
        h('span', { class: 'trace__name' }, s.name || s.kind),
        h('span', { class: `trace__preview${p.mono ? ' mono' : ''}` }, p.text),
        h('span', { class: 'trace__flags' },
          p.flags,
          wroteFlag(state.prov.forStep(id)),
          folded && n.failedInside > 0 && tag(`${n.failedInside} failed inside`, 'fail'),
          folded && n.failedInside === 0 && tag(`${countInside(n)} inside`, 'line')))),
    water,
    h('span', { class: 'trace__dur' }, running ? 'running' : start && end ? duration(end - start) : ''),
    h('span', { class: 'trace__cost' }, s.cost_usd ? money(s.cost_usd) : ''),
    h('span', { class: `blk blk--${running ? 'running' : n.failed ? 'failed' : 'ok'}`, title: running ? 'Running' : n.failed ? 'Failed' : 'OK' },
      h('span', { class: 'vh' }, running ? 'running' : n.failed ? 'failed' : 'ok')));

    return h('div', { class: 'trace__item' }, row, isOpen && detailFor(n));
  }

  function countInside(n) {
    let c = 0;
    const walk = (x) => { c += x.children.length; x.children.forEach(walk); };
    walk(n);
    return c;
  }

  function detailFor(n) {
    const s = n.step;
    const sig = `${s.status}|${s.ended_at}|${JSON.stringify(s.output ?? null).length}|${state.t0}|${state.provSig}`;
    const cached = details.get(s.id);
    if (cached && cached.sig === sig) return cached.node;
    const node = detail(n, state.t0, state.prov);
    details.set(s.id, { sig, node });
    return node;
  }

  function toggleOpen(id) {
    if (state.open.has(id)) state.open.delete(id); else state.open.add(id);
    draw();
    rowEl(id)?.focus({ preventScroll: true });
  }

  function toggleFold(id) {
    if (state.collapsed.has(id)) state.collapsed.delete(id); else state.collapsed.add(id);
    state.focus = id;
    draw();
    rowEl(id)?.focus({ preventScroll: true });
  }

  function focusRow(id) {
    state.focus = id;
    for (const r of list.querySelectorAll('.trace__row')) r.tabIndex = r.dataset.step === id ? 0 : -1;
    const r = rowEl(id);
    if (r) { r.focus({ preventScroll: true }); r.scrollIntoView({ block: 'nearest' }); }
  }

  function onKey(e, n) {
    const rows = [...list.querySelectorAll('.trace__row')];
    const i = rows.findIndex((r) => r.dataset.step === n.step.id);
    const id = n.step.id;
    const folded = state.collapsed.has(id);
    let handled = true;
    switch (e.key) {
      case 'ArrowDown': if (rows[i + 1]) focusRow(rows[i + 1].dataset.step); break;
      case 'ArrowUp': if (rows[i - 1]) focusRow(rows[i - 1].dataset.step); break;
      case 'Home': focusRow(rows[0].dataset.step); break;
      case 'End': focusRow(rows[rows.length - 1].dataset.step); break;
      case 'ArrowRight':
        if (n.children.length && folded) toggleFold(id);
        else if (n.children.length && rows[i + 1]) focusRow(rows[i + 1].dataset.step);
        break;
      case 'ArrowLeft':
        if (n.children.length && !folded) toggleFold(id);
        else if (n.parent) focusRow(n.parent.step.id);
        break;
      case 'Enter': case ' ': toggleOpen(id); break;
      default: handled = false;
    }
    if (handled) e.preventDefault();
  }

  // Moves to the next (or previous) failed step from the focused one,
  // unfolding whatever hides it and opening its detail.
  function jump(dir) {
    const failures = state.tree.order.filter((n) => n.failed);
    if (failures.length === 0) return;
    const order = state.tree.order;
    const cur = order.findIndex((n) => n.step.id === state.focus);
    const idx = failures.map((n) => order.indexOf(n));
    let target = dir > 0 ? idx.find((k) => k > cur) : idx.slice().reverse().find((k) => k < cur);
    if (target === undefined) target = dir > 0 ? idx[0] : idx[idx.length - 1];
    const n = order[target];
    for (let p = n.parent; p; p = p.parent) state.collapsed.delete(p.step.id);
    if (!matches(n)) { state.kinds.clear(); state.query = ''; search.value = ''; }
    state.open.add(n.step.id);
    state.focus = n.step.id;
    draw();
    const r = rowEl(n.step.id);
    if (r) { r.focus({ preventScroll: true }); r.scrollIntoView({ block: 'center' }); }
  }

  /**
   * Shows one step: unfolds what hides it, clears filters it does not
   * match, opens its detail and scrolls to it. False when there is no
   * such step.
   */
  el.reveal = (id) => {
    const n = state.tree.nodes.get(id);
    if (!n) return false;
    for (let p = n.parent; p; p = p.parent) state.collapsed.delete(p.step.id);
    if (!matches(n)) { state.kinds.clear(); state.failuresOnly = false; state.query = ''; search.value = ''; }
    state.open.add(id);
    state.focus = id;
    draw();
    const r = rowEl(id);
    if (r) { r.focus({ preventScroll: true }); r.scrollIntoView({ block: 'center' }); }
    return true;
  };

  el.update = (steps, session) => {
    state.tree = buildTree(steps);
    const prov = session?.result?.provenance || null;
    const provSig = prov ? JSON.stringify(prov).length.toString() : '';
    if (provSig !== state.provSig) {
      state.prov = provenanceView(prov);
      state.provSig = provSig;
    }
    const starts = steps.map((s) => time(s.started_at)).filter(Boolean).map(Number);
    const ends = steps.map((s) => time(s.ended_at)).filter(Boolean).map(Number);
    const sesStart = time(session?.started_at);
    const sesEnd = time(session?.ended_at);
    state.t0 = Math.min(...starts, ...(sesStart ? [Number(sesStart)] : []), Date.now());
    state.t1 = Math.max(...ends, ...starts, ...(sesEnd ? [Number(sesEnd)] : []), state.t0 + 1);
    if (steps.some((s) => s.status === 'running')) state.t1 = Math.max(state.t1, Date.now());
    if (!state.seeded && steps.length > 0) {
      state.seeded = true;
      if (steps.length > FOLD_ABOVE) {
        for (const n of state.tree.order) {
          if (n.depth > 0 || n.children.length === 0) continue;
          if (!n.failed && n.failedInside === 0 && n.step.status !== 'running') state.collapsed.add(n.step.id);
        }
      }
    }
    draw();
  };

  return el;
}

// ---------- one-line previews ----------

// The lines a step wrote that are in the session's change.
function wroteFlag(entries) {
  if (!entries.length) return null;
  const { added, removed } = lineCounts(entries);
  const files = `${entries.length} file${entries.length === 1 ? '' : 's'}`;
  const lines = [added && `+${added}`, removed && `−${removed}`].filter(Boolean).join(' ');
  const text = `${lines || files} in the change`;
  return tag(text, 'signal');
}

function firstLine(text) {
  const t = String(text ?? '').trim();
  const i = t.indexOf('\n');
  return i < 0 ? t : `${t.slice(0, i)} …`;
}

function preview(s) {
  const inp = obj(s.input);
  const out = obj(s.output);
  const flags = [];
  let text = '';
  let mono = false;
  switch (s.kind) {
    case 'orchestrator':
    case 'model': {
      const calls = Array.isArray(out.tool_calls) ? out.tool_calls : [];
      text = firstLine(out.text) || (calls.length ? `calls ${calls.map((c) => c?.name).filter(Boolean).join(', ')}` : '');
      if (out.text && calls.length) flags.push(tag(`${calls.length} tool call${calls.length === 1 ? '' : 's'}`, 'line'));
      break;
    }
    case 'subagent':
      text = firstLine(out.summary || inp.task);
      if (typeof out.attempts === 'number') flags.push(tag(`${out.attempts} attempt${out.attempts === 1 ? '' : 's'}`, 'line'));
      if (typeof out.passed === 'boolean') flags.push(tag(out.passed ? 'passed' : 'not accepted', out.passed ? 'ok' : 'fail'));
      if (out.engine) flags.push(tag(`on ${out.engine}`, 'line'));
      if (out.fallback) flags.push(tag('fell back to kojo', 'warn'));
      break;
    case 'exec':
      text = firstLine(inp.command ?? inp.cmd ?? compact(s.input));
      mono = true;
      if (out.skipped) flags.push(tag('skipped', 'line'));
      else if (typeof out.exit_code === 'number') {
        // A non-zero exit is only bad news when nothing expected it.
        const expected = inp.expect_failure === true || out.passed === true;
        flags.push(tag(`exit ${out.exit_code}`, out.exit_code === 0 ? 'ok' : expected ? 'line' : 'warn'));
      }
      if (inp.expect_failure) flags.push(tag('must fail', 'line'));
      if (inp.on_base) flags.push(tag('on the base', 'line'));
      break;
    case 'critic': {
      const checks = Array.isArray(out.checks) ? out.checks : [];
      const passed = checks.filter((c) => c?.passed).length;
      text = Array.isArray(out.failures) && out.failures.length ? firstLine(out.failures[0]) : (inp.skill ? `of ${inp.skill}` : '');
      if (checks.length) flags.push(tag(`${passed}/${checks.length} checks`, passed === checks.length ? 'ok' : 'fail'));
      const unverified = checks.filter((c) => c?.unverified).length;
      if (unverified) flags.push(tag(`${unverified} unverified`, 'warn'));
      if (typeof out.passed === 'boolean') flags.push(tag(out.passed ? 'accepted' : 'rejected', out.passed ? 'ok' : 'fail'));
      break;
    }
    case 'merge': {
      const d = obj(out.decision);
      text = d.reason || '';
      if (d.action) flags.push(tag(String(d.action).replace(/_/g, ' '), 'ink'));
      const r = obj(out.risk);
      if (r.level) flags.push(tag(`risk ${r.level}`, r.level === 'high' ? 'fail' : r.level === 'medium' ? 'warn' : 'ok'));
      break;
    }
    case 'surface':
      text = out.url || compact(s.input);
      break;
    case 'agent': {
      // A skill's subagent run on a coding-agent CLI (agentrun.go): its own
      // model turns and tool calls are the children.
      text = [inp.engine, inp.version, inp.model].filter(Boolean).join(' · ');
      mono = true;
      if (out.outcome) flags.push(tag(words(out.outcome), out.outcome === 'ok' ? 'ok' : 'fail'));
      if (typeof out.turns === 'number') flags.push(tag(`${out.turns} turn${out.turns === 1 ? '' : 's'}`, 'line'));
      if (typeof out.cost_usd === 'number') flags.push(tag(money(out.cost_usd), 'line'));
      if (out.reported_cost_usd > 0) flags.push(tag(`CLI reports ${money(out.reported_cost_usd)}`, 'line'));
      break;
    }
    case 'tool': {
      // A tool of an MCP server is named <server>__<tool>.
      text = compact(s.input);
      mono = true;
      // A CLI's own server comes as mcp__<server>__<tool>.
      const m = /^(?:mcp__)?([a-z0-9-]{1,20})__./.exec(String(s.name || ''));
      if (m) flags.push(tag(`mcp ${m[1]}`, 'line'));
      break;
    }
    case 'plan':
      // The plan written before a skill that changes code (plan.go).
      text = firstLine(out.approach || inp.why);
      if (inp.revision > 0) flags.push(tag(`revision ${inp.revision}`, 'line'));
      break;
    case 'message':
      // A person's message, read by the model call that follows.
      text = firstLine(inp.text);
      if (out.delivered_to) flags.push(tag(`read by ${String(out.delivered_to).replace(/^subagent:/, '')}`, 'line'));
      break;
    case 'sandbox':
      text = out.sandbox ? `${out.sandbox}${inp.image ? ` from ${inp.image}` : ''}` : compact(s.input);
      mono = true;
      break;
    default:
      text = compact(s.input);
      mono = true;
  }
  if (s.status === 'failed' && s.error) text = firstLine(s.error);
  return { text, mono, flags };
}

// ---------- detail panels ----------

function detail(n, t0, prov) {
  const s = n.step;
  const inp = obj(s.input);
  const out = obj(s.output);
  const start = time(s.started_at);
  const end = time(s.ended_at);
  const parts = [];

  parts.push(h('div', { class: 'trace__meta' },
    start && h('span', null, 'Started ', h('b', { title: dateTime(start) }, offset(start - t0))),
    start && end && h('span', null, 'Took ', h('b', null, duration(end - start))),
    s.model && h('span', null, 'Model ', h('b', null, s.model)),
    inp.tier && h('span', null, 'Tier ', h('b', null, String(inp.tier))),
    (s.tokens_in || s.tokens_out || inp.tokens_cached > 0) ? h('span', null, 'Tokens ', h('b', null, tokenCounts(s.tokens_in, s.tokens_out, inp.tokens_cached))) : null,
    s.cost_usd ? h('span', null, 'Cost ', h('b', null, money(s.cost_usd))) : null,
    h('span', null, 'Step ', h('b', null, `#${s.seq} ${s.id}`))));

  if (s.error) parts.push(h('div', { class: 'banner banner--error', role: 'note' }, h('div', { class: 'banner__body' },
    h('p', { class: 'banner__title' }, 'This step failed'), h('pre', { class: 'code code--plain' }, s.error))));

  let structured = true;
  switch (s.kind) {
    case 'exec': parts.push(terminal(inp, out, s.status)); break;
    case 'critic': parts.push(verdict(out)); break;
    case 'orchestrator':
    case 'model': parts.push(modelTurn(out)); break;
    case 'subagent': parts.push(subagent(inp, out)); break;
    case 'agent': parts.push(cliRun(inp, out)); break;
    case 'merge': parts.push(mergeDecision(inp, out)); break;
    default: structured = false;
  }
  if (s.kind === 'surface' && out.url) parts.push(h('p', null, 'Result: ', externalLink(out.url)));
  const wrote = prov?.stepDetail(s.id);
  if (wrote) parts.push(wrote);

  const io = h('div', { class: 'trace__io' },
    s.input != null && h('div', null, h('h4', null, 'Input'), jsonView(s.input)),
    s.output != null && h('div', null, h('h4', null, 'Output'), jsonView(s.output)));
  if (s.input == null && s.output == null) {
    if (!structured) parts.push(h('p', { class: 'faint' }, s.status === 'running' ? 'Still running: no output yet.' : 'This step recorded no input or output.'));
  } else if (structured) {
    parts.push(h('details', null, h('summary', null, 'Raw input and output'), io));
  } else {
    parts.push(io);
  }
  return h('div', { class: 'trace__detail' }, parts);
}

// A run on a coding-agent CLI: what ran, how it ended, and what it cost by
// kōjō's price and by the CLI's own report. Every value is text.
function cliRun(inp, out) {
  const fact = (label, value) => (value == null || value === '' ? null : h('span', null, `${label} `, h('b', null, String(value))));
  return h('div', { class: 'cli' },
    h('div', { class: 'trace__meta' },
      fact('Engine', inp.engine),
      fact('Version', inp.version),
      fact('Model', inp.model),
      out.outcome && h('span', null, 'Outcome ', tag(words(out.outcome), out.outcome === 'ok' ? 'ok' : 'fail')),
      typeof out.turns === 'number' && fact('Turns', out.turns),
      typeof out.exit === 'number' && fact('Exit code', out.exit),
      typeof out.cost_usd === 'number' && h('span', null, 'Cost by price ', h('b', { title: 'turns priced with the engine’s price in settings/agents' }, money(out.cost_usd))),
      typeof out.reported_cost_usd === 'number' && out.reported_cost_usd > 0 && h('span', null, 'Reported by the CLI ', h('b', { title: 'what the CLI says it cost; kōjō does not use it' }, money(out.reported_cost_usd))),
      (out.tokens_in || out.tokens_out || out.tokens_cached > 0) ? h('span', null, 'Tokens ', h('b', null, tokenCounts(out.tokens_in, out.tokens_out, out.tokens_cached))) : null),
    out.result && h('div', null, h('h4', null, 'What the CLI said last'), h('pre', { class: 'code code--plain' }, String(out.result))),
    Array.isArray(out.notes) && out.notes.length > 0 && h('div', null, h('h4', null, 'Notes'),
      h('ul', null, out.notes.map((n) => h('li', null, String(n))))),
    Array.isArray(out.unverified_tools) && out.unverified_tools.length > 0 && h('div', null, h('h4', null, 'Tools kōjō could not verify'),
      h('p', { class: 'mono' }, out.unverified_tools.map(String).join(', '))),
    out.stderr && h('div', null, h('h4', null, 'Its error output (tail)'), h('pre', { class: 'code code--plain' }, String(out.stderr))));
}

function terminal(inp, out, status) {
  const cmd = inp.command ?? inp.cmd;
  const hasStreams = 'stdout' in out || 'stderr' in out;
  const exit = typeof out.exit_code === 'number' ? out.exit_code : null;
  const expected = inp.expect_failure === true;
  const stream = (label, text, err) => h('div', { class: `term__out${err ? ' term__out--err' : ''}${text ? '' : ' term__out--empty'}` },
    h('span', { class: 'term__label' }, label), text || '(empty)');
  return h('div', { class: 'term' },
    cmd != null && h('div', { class: 'term__cmd' }, String(cmd)),
    hasStreams && stream('stdout', out.stdout, false),
    hasStreams && out.stderr ? stream('stderr', out.stderr, true) : null,
    !hasStreams && out.output ? stream('output (tail)', out.output, false) : null,
    h('div', { class: 'term__foot' },
      out.skipped ? h('span', null, 'skipped: a variable it uses has no value')
        : exit !== null ? h('span', { class: exit === 0 || (expected && exit !== 0) || out.passed === true ? 'term__exit--ok' : 'term__exit--bad' }, `exit ${exit}`)
          : h('span', null, status === 'running' ? 'still running' : 'no exit code: the command did not finish'),
      expected && h('span', null, 'expected to fail'),
      typeof out.passed === 'boolean' && !out.skipped && h('span', null, out.passed ? 'check passed' : 'check failed'),
      typeof out.seconds === 'number' && h('span', null, duration(out.seconds * 1000))));
}

function checkList(checks) {
  return h('ul', { class: 'checks' }, checks.map((c) => {
    const o = obj(c);
    // An unverified check could not run (no code from before the pull
    // request was found): neither passed nor failed.
    const state = o.unverified ? 'warn' : o.skipped ? 'skip' : o.passed ? 'ok' : 'fail';
    const marks = { ok: '✓', fail: '✕', skip: '–', warn: '?' };
    const words = { ok: 'Passed: ', fail: 'Failed: ', skip: 'Skipped: ', warn: 'Unverified: ' };
    return h('li', { class: 'checks__item' },
      h('span', { class: `checks__mark--${state}`, 'aria-hidden': 'true' }, marks[state]),
      h('span', null, h('span', { class: 'vh' }, words[state]), o.name || '(unnamed check)', o.on_base ? ' ' : null, o.on_base ? tag('on the base', 'line') : null),
      h('span', { class: 'mono faint' }, o.unverified ? 'unverified' : o.skipped ? 'skipped' : `exit ${o.exit_code ?? '?'}${typeof o.seconds === 'number' ? `, ${duration(o.seconds * 1000)}` : ''}`),
      o.unverified && o.output && h('p', { class: 'checks__out faint' }, String(o.output).replace(/^unverified:\s*/, '')),
      o.output && !o.passed && !o.unverified && h('pre', { class: 'code checks__out' }, o.output));
  }));
}

function failureList(failures) {
  return h('div', null, h('h4', null, 'Unmet criteria'),
    h('ul', { class: 'vlist' }, failures.map((f) => h('li', null, h('span', { class: 'checks__mark--fail', 'aria-hidden': 'true' }, '✕'), String(f)))));
}

function verdict(out) {
  const checks = Array.isArray(out.checks) ? out.checks : [];
  const failures = Array.isArray(out.failures) ? out.failures : [];
  return h('div', { class: 'formgrid' },
    typeof out.passed === 'boolean' && h('p', null, tag(out.passed ? 'accepted' : 'rejected', out.passed ? 'ok' : 'fail'),
      out.passed ? ' The result meets the skill’s goals.' : ' The result does not meet the skill’s goals yet.'),
    checks.length > 0 && h('div', null, h('h4', null, 'Checks'), checkList(checks)),
    failures.length > 0 && failureList(failures),
    out.judge && h('div', null, h('h4', null, 'Judge'), markdown(out.judge)));
}

function modelTurn(out) {
  const calls = Array.isArray(out.tool_calls) ? out.tool_calls : [];
  return h('div', { class: 'formgrid' },
    out.text ? markdown(out.text) : calls.length === 0 && h('p', { class: 'faint' }, 'The model returned no text.'),
    calls.length > 0 && h('div', null, h('h4', null, `Tool call${calls.length === 1 ? '' : 's'}`),
      h('div', { class: 'toolcalls' }, calls.map((c) => h('div', { class: 'toolcall' },
        h('div', { class: 'toolcall__name' }, obj(c).name || '(unnamed)'),
        jsonView(obj(c).input ?? null))))));
}

function subagent(inp, out) {
  const outputs = Object.entries(obj(out.outputs));
  const files = Array.isArray(out.changed_files) ? out.changed_files : [];
  const checks = Array.isArray(out.checks) ? out.checks : [];
  const failures = Array.isArray(out.failures) ? out.failures : [];
  return h('div', { class: 'formgrid' },
    out.engine && h('p', null, 'Ran on ', h('span', { class: 'mono' }, String(out.engine)), '.'),
    out.fallback && h('p', null, tag('fell back to kojo', 'warn'), ' ', String(out.fallback)),
    (inp.task || out.task) && h('div', null, h('h4', null, 'Task'), h('p', null, String(inp.task || out.task))),
    out.summary && h('div', null, h('h4', null, 'Its own report'), markdown(out.summary)),
    failures.length > 0 && failureList(failures),
    checks.length > 0 && h('div', null, h('h4', null, 'Checks on the last attempt'), checkList(checks)),
    outputs.length > 0 && h('div', null, h('h4', null, 'Outputs'),
      h('dl', { class: 'kv' }, outputs.map(([k, v]) => [h('dt', { class: 'mono' }, k), h('dd', { class: 'mono' }, String(v))]))),
    files.length > 0 && h('div', null,
      h('h4', null, `Changed files (+${out.added || 0} −${out.removed || 0})`),
      h('ul', { class: 'mono' }, files.map((f) => h('li', null, String(f))))));
}

function mergeDecision(inp, out) {
  const d = obj(out.decision);
  const r = obj(out.risk);
  const reasons = Array.isArray(r.reasons) ? r.reasons : [];
  return h('dl', { class: 'kv' },
    d.action && [h('dt', null, 'Decision'), h('dd', null, tag(String(d.action).replace(/_/g, ' '), 'ink'), ' ', d.reason || '')],
    inp.mode && [h('dt', null, 'Policy mode'), h('dd', { class: 'mono' }, String(inp.mode))],
    typeof inp.files === 'number' && [h('dt', null, 'Change'), h('dd', { class: 'mono' }, `${inp.files} file${inp.files === 1 ? '' : 's'}, +${inp.added ?? 0} −${inp.removed ?? 0}`)],
    r.level && [h('dt', null, 'Risk'), h('dd', null, `${r.level}${typeof r.score === 'number' ? ` (${r.score.toFixed(2)})` : ''}`,
      reasons.length > 0 && h('ul', { class: 'vlist' }, reasons.map((x) => h('li', null, h('span', { 'aria-hidden': 'true' }, '–'), String(x)))))]);
}
