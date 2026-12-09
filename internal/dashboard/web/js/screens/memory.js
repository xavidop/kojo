// Memory: what the factory knows about how the team works, what it learned
// from reviews, what each person asked it to remember for themselves, the
// notes on its sources, the flags working sessions raised about what it
// knows, and the curator's proposals to keep it current.

import { h, externalLink, safeUrl, set } from '../dom.js';
import { api } from '../api.js';
import { landed, navigate, onLeave } from '../router.js';
import { can, enabledRepoIds } from '../state.js';
import { page, table, tag } from '../components/bits.js';
import { banner, emptyState, loader, loadingState } from '../components/states.js';
import { checkbox, choice, field, selectInput, textArea, textInput } from '../components/form.js';
import { confirmDialog, openDialog } from '../components/dialog.js';
import { toast, toastError } from '../components/toast.js';
import { relative, shortDateTime } from '../format.js';
import {
  FLAG_STATUSES, byteLength, curationStatus, flagQuery, isSkillName, memoryFilters, origin, proposalPath, replacedBy, scopeName, whyWords,
} from '../components/knowledge.js';
import { serversOf } from '../settings/knowledge.js';

const MAX = 4000;
const MAX_NOTE = 2000;
const MAX_REASON = 600;

const TABS = [
  { id: 'memories', label: 'Memories' },
  { id: 'sources', label: 'Sources' },
  { id: 'flags', label: 'Flags' },
  { id: 'proposals', label: 'Proposals' },
];

// The address of a tab with its filters; empty ones are left out.
function href(tab, params = {}) {
  const qs = new URLSearchParams();
  if (tab !== 'memories') qs.set('tab', tab);
  for (const [k, v] of Object.entries(params)) if (v) qs.set(k, v);
  const s = qs.toString();
  return `/memory${s ? `?${s}` : ''}`;
}

// The page reads its filters from the address and keeps only what it
// offers itself (memoryFilters): a hand-written address cannot make it ask
// the API for what it would never ask, such as a search among notes. A
// repository in the address is kept only when it is an enabled one, so
// then, and only then, the page waits for that list (which asks each
// forge); otherwise it draws at once and its select fills itself.
export default function memory({ query }) {
  const named = (query.get('repo') || '').trim();
  if (!named) return memoryPage(query, undefined, '');
  const root = h('div', null, loadingState('Loading memory…'));
  let disposed = false;
  onLeave(() => { disposed = true; });
  enabledRepoIds().catch(() => null).then((ids) => {
    if (disposed) return;
    set(root, memoryPage(query, ids, named));
    landed();
  });
  return root;
}

// The page for the filters of query, given the enabled repositories (null
// when they could not be read, undefined when not read yet). named is the
// repository the address names, said to be left out when the list could
// not be read.
function memoryPage(query, ids, named) {
  const f = { ...memoryFilters(query, ids), repos: ids };
  const tab = TABS.find((t) => t.id === f.tab) || TABS[0];
  const shown = { memories: memoriesTab, sources: sourcesTab, flags: flagsTab, proposals: proposalsTab }[tab.id](f);
  return page({ title: 'Memory', sub: shown.sub, actions: shown.actions },
    named && ids === null && banner('warn', null,
      h('p', null, `The repository in the address, ${named}, was not applied: the repositories could not be read.`)),
    h('nav', { class: 'tabs', 'aria-label': 'Memory' }, TABS.map((t) => h('a', {
      class: 'tab', href: href(t.id), 'aria-current': t.id === tab.id ? 'page' : null,
    }, t.label))),
    shown.node);
}

// Set when a repository select chose a page, so the select of the page
// drawn next takes focus back from its heading.
let refocus = false;

// A select of the enabled repositories. known is the list when the page
// read it already (the address named a repository), null when that read
// failed, undefined when the select reads it: then it replaces its
// placeholder once they are known. There is no select when they cannot
// be read, and a failed read is not asked again.
function repoSelect(label, value, all, onChange, known) {
  const draw = (ids) => {
    const select = selectInput([{ value: '', label: all }, ...ids], value, {
      name: 'repo',
      onChange: (v) => {
        refocus = true;
        Promise.resolve(onChange(v)).then((shown) => { if (shown === false) refocus = false; });
      },
    });
    // After the page is in place and its heading has taken focus.
    if (refocus) { refocus = false; queueMicrotask(() => select.focus()); }
    return field(label, select);
  };
  if (known === null) { refocus = false; return null; }
  if (known) return draw(known);
  const slot = h('span');
  enabledRepoIds().then((ids) => slot.replaceWith(draw(ids))).catch(() => { refocus = false; slot.remove(); });
  return slot;
}

/* ---------- Memories ---------- */

// The views of the tab: whose memory, and where it came from.
const VIEWS = [
  { value: 'team', label: 'Team', params: {} },
  { value: 'lessons', label: 'Learned from reviews', params: { kind: 'lesson' } },
  { value: 'mine', label: 'Mine', params: { scope: 'mine' } },
];

const KINDS = [
  { value: '', label: 'Any kind' },
  { value: 'fact', label: 'Facts' },
  { value: 'procedure', label: 'Procedures' },
  { value: 'lesson', label: 'Lessons' },
];

function memoriesTab(f) {
  const view = VIEWS.find((v) => v.value === f.view) || VIEWS[0];
  const mine = view.value === 'mine';
  // Retired memories are listed, not searched: the API refuses a search
  // with them, so memoryFilters leaves q out then.
  const { repo, skill, kind, retired, q } = f;
  const params = (over) => ({ view: view.value === 'team' ? '' : view.value, q, repo, skill, kind, retired: retired ? '1' : '', ...over });
  const go = (over) => navigate(href('memories', params(over)));
  // Team memory is the operators' to change; your own is yours.
  const editable = (m) => (m.person ? true : can('operator'));
  const filtered = q || repo || skill || kind;

  const fetchRows = async () => {
    const asked = { ...view.params, ...(kind ? { kind } : {}), repo, skill, limit: 200 };
    if (!retired) return { rows: (await api.get('/memory', { ...asked, q })).memories || [] };
    // What replaced a retired memory is found among the live ones.
    const [gone, live] = await Promise.all([api.get('/memory', { ...asked, retired: 'true' }), api.get('/memory', { limit: 500 })]);
    return { rows: gone.memories || [], live: new Map((live.memories || []).map((m) => [m.id, m])) };
  };

  const list = loader(fetchRows, ({ rows, live }) => {
    if (rows.length === 0) {
      if (retired) return emptyState('No retired memories', 'A memory the curator merged, rewrote or retired, once a person approved it, is listed here with what replaced it.');
      if (filtered) {
        return emptyState('Nothing matches', 'Try other words, or clear the search.',
          h('a', { class: 'btn', href: href('memories', { view: params().view }) }, 'Clear the search'));
      }
      if (mine) {
        return emptyState('Nothing saved for you yet',
          'Tell kōjō how you like to work ("keep my pull requests under 200 lines") in chat or in a mention, or add it here. Only your own requests see it.');
      }
      if (view.value === 'lessons') {
        return emptyState('No lessons yet',
          'When a maintainer reviews a pull request kōjō opened, what the review teaches about the repository is saved here and given to the skill the next time it runs.');
      }
      return emptyState('No memories yet', 'Agents save durable facts as they work, and you can add conventions by hand so every session starts with them.');
    }
    return table([
      {
        label: 'Memory', class: 'table__main',
        cell: (m) => [h('span', null, m.content), h('span', { class: 'table__sub' }, m.id)],
      },
      { label: 'Topic', cell: (m) => (m.topic ? tag(m.topic, 'line') : h('span', { class: 'faint' }, '—')) },
      !mine && { label: 'Kind', cell: (m) => (m.kind ? h('span', null, m.kind) : h('span', { class: 'faint' }, '—')) },
      !mine && { label: 'Skill', cell: (m) => (m.skill ? h('span', { class: 'mono' }, m.skill) : h('span', { class: 'faint' }, '—')) },
      {
        label: 'Applies to',
        cell: (m) => {
          if (m.repo) return h('span', { class: 'mono' }, m.repo);
          return h('span', { class: 'muted' }, m.person ? 'all your requests' : 'every repository');
        },
      },
      { label: 'Came from', cell: (m) => source(m) },
      q && { label: 'Match', class: 'num', cell: (m) => (typeof m.score === 'number' ? m.score.toFixed(2) : '') },
      retired
        ? { label: 'Retired', cell: (m) => [h('span', { class: 'nowrap' }, relative(m.retired_at)), h('span', { class: 'table__sub' }, became(m, live))] }
        : { label: 'Saved', class: 'nowrap', cell: (m) => relative(m.created_at) },
      {
        label: h('span', { class: 'vh' }, 'Actions'), class: 'shrink',
        cell: (m) => (retired ? can('operator') && restoreButton(m, list) : editable(m) && deleteButton(m, list)),
      },
    ].filter(Boolean), rows, { caption: `${retired ? 'Retired' : view.label} memories` });
  });

  let text = q;
  const viewTabs = h('nav', { class: 'filters', 'aria-label': 'Whose memory' },
    VIEWS.map((v) => h('a', {
      class: `btn btn--small${v.value === view.value ? ' btn--primary' : ' btn--quiet'}`,
      href: href('memories', { view: v.value === 'team' ? '' : v.value }),
      'aria-current': v.value === view.value ? 'page' : null,
    }, v.label)));

  const filters = h('form', {
    class: 'filters', role: 'search',
    on: { submit: (e) => { e.preventDefault(); go({ q: text.trim() }); } },
  },
  !retired && field('Search', textInput({ type: 'search', value: q, placeholder: 'how do we run integration tests', onChange: (v) => { text = v; } })),
  repoSelect('Repository', repo, 'All', (v) => go({ repo: v }), f.repos),
  view.value === 'team' && field('Kind', selectInput(KINDS, kind, { name: 'kind', onChange: (v) => go({ kind: v }) })),
  !retired && h('button', { class: 'btn', type: 'submit' }, 'Search'),
  !mine && checkbox('Show retired', retired, { onChange: (on) => go({ retired: on ? '1' : '', q: '' }) }),
  filtered && h('a', { class: 'btn btn--quiet', href: href('memories', { view: params().view, retired: params().retired }) }, 'Clear'));

  const subs = {
    team: 'Conventions and past decisions the agents can look up. Search matches by meaning when an embedding model is configured, and by words otherwise.',
    lessons: 'What maintainers taught kōjō in reviews of its pull requests. Each lesson is given to the skill it concerns the next time it runs in that repository. Delete one that is wrong.',
    mine: 'What you asked kōjō to remember about how you work. Only sessions you start read it, and only you see it here.',
  };
  return {
    sub: retired ? 'Memories the curator replaced or retired with a person’s approval, and what became of each. Sessions do not see them; restoring one makes it live again.' : subs[view.value],
    actions: h('button', { class: 'btn btn--primary', type: 'button', on: { click: () => addDialog(() => list.refresh(), mine) } }, 'Add a memory'),
    node: [viewTabs, filters, list],
  };
}

// What became of a retired memory: folded into a file of the repository,
// replaced by another memory, or nothing.
function became(m, live) {
  const r = replacedBy(m);
  if (!r) return 'retired with nothing in its place';
  if (r.file) return ['folded into ', h('span', { class: 'mono' }, r.file)];
  // The page looked for it among the newest live memories only: one it
  // did not find is named, with nothing said of its state.
  const next = live?.get(r.memory);
  if (!next) return ['replaced by ', h('span', { class: 'mono' }, r.memory)];
  return ['replaced by ', h('button', {
    class: 'linklike', type: 'button',
    on: { click: () => openDialog({ title: 'What replaced it', body: memoryCard(next) }) },
  }, next.topic || next.id)];
}

function memoryCard(m) {
  return h('dl', { class: 'kv' },
    m.topic && [h('dt', null, 'Topic'), h('dd', null, m.topic)],
    h('dt', null, 'Text'), h('dd', { class: 'op__text' }, m.content || ''),
    h('dt', null, 'Applies to'), h('dd', { class: 'mono' }, m.repo || 'every repository'),
    h('dt', null, 'Came from'), h('dd', null, source(m)),
    h('dt', null, 'Saved'), h('dd', null, shortDateTime(m.created_at)));
}

function restoreButton(m, list) {
  return h('button', {
    class: 'btn btn--small', type: 'button',
    on: {
      click: async () => {
        const ok = await confirmDialog({
          title: 'Restore this memory?',
          message: h('div', null, h('p', null, `“${m.content}”`),
            h('p', { class: 'muted' }, 'Sessions see it again at once. What replaced it stays: retire or delete that yourself if it should go.')),
          confirmLabel: 'Restore memory',
        });
        if (!ok) return;
        try {
          await api.post(`/memory/${encodeURIComponent(m.id)}/restore`);
          toast('Memory restored');
          list.refresh();
        } catch (err) { toastError(err); }
      },
    },
  }, 'Restore');
}

function deleteButton(m, list) {
  return h('button', {
    class: 'btn btn--quiet btn--small', type: 'button',
    on: {
      click: async () => {
        const ok = await confirmDialog({
          title: 'Delete this memory?',
          message: h('div', null, h('p', null, `“${m.content}”`),
            h('p', { class: 'muted' }, m.person
              ? 'Your sessions stop seeing it at once. This cannot be undone.'
              : 'Sessions stop seeing it at once. This cannot be undone.')),
          confirmLabel: 'Delete memory', danger: true,
        });
        if (!ok) return;
        try {
          await api.del(`/memory/${encodeURIComponent(m.id)}`);
          toast('Memory deleted');
          list.refresh();
        } catch (err) { toastError(err); }
      },
    },
  }, 'Delete');
}

// Where a memory came from: a session, a person who added it by hand, a
// review of one of kōjō's pull requests, or a curator's proposal a person
// approved.
function source(m) {
  const o = origin(m);
  // A review's URL came from a forge payload: only http(s) becomes a link.
  if (o.url !== undefined) return safeUrl(o.url) ? externalLink(o.url, o.text) : h('span', null, o.text);
  return o.href ? h('a', { href: o.href }, o.text) : (o.text || '—');
}

async function addDialog(refresh, mineFirst) {
  const ids = await enabledRepoIds().catch(() => []);
  const team = can('operator');
  const m = { repo: '', topic: '', content: '', scope: mineFirst || !team ? 'personal' : 'team' };
  const count = h('span', { class: 'field__hint', role: 'status' }, `0 of ${MAX} characters`);
  openDialog({
    title: 'Add a memory',
    body: h('div', null,
      team
        ? choice('Who is it for?', [
          { value: 'team', label: 'The team', hint: 'Every session on the repository starts with it.' },
          { value: 'personal', label: 'Only me', hint: 'Only sessions you start read it, and only you see it.' },
        ], m.scope, { onChange: (v) => { m.scope = v; } })
        : h('p', { class: 'muted' }, 'This is saved for you: only sessions you start read it. Adding to team memory needs the operator role.'),
      h('div', { class: 'field' },
        [...field('What should the agents know?', textArea({
          rows: 4, required: true, maxlength: MAX, placeholder: 'Integration tests need Docker and are tagged integration; run them with make test-integration.',
          onChange: (v) => { m.content = v; count.textContent = `${v.length} of ${MAX} characters`; },
        })).childNodes],
        count),
      h('div', { class: 'fields' },
        field('Applies to', selectInput([{ value: '', label: 'Every repository' }, ...ids], '', { onChange: (v) => { m.repo = v; } })),
        field('Topic', textInput({ placeholder: 'testing', onChange: (v) => { m.topic = v.trim(); } }), { hint: 'Optional. One word helps when scanning the list.' }))),
    submitLabel: 'Add memory',
    onSubmit: async () => {
      if (!m.content.trim()) throw new Error('Write what the agents should know.');
      await api.post('/memory', { repo: m.repo, topic: m.topic, content: m.content.trim(), scope: m.scope });
      toast('Memory added');
      refresh();
    },
  });
}

/* ---------- Sources ---------- */

// One row per MCP server of the scope, with the team's note on it: what
// lives there and how to query it, given to every skill offered the
// server's tools.
function sourcesTab(f) {
  const { repo } = f;
  const scope = repo ? `repo:${repo}` : 'org';
  const list = loader(async () => {
    const [servers, notes] = await Promise.all([
      serversOf(scope),
      api.get('/memory', repo ? { kind: 'source', repo, limit: 200 } : { kind: 'source', limit: 500 }),
    ]);
    // Without a repository the API lists every scope's notes, and has no
    // filter for the organisation's alone: the organisation's have none.
    const rows = (notes.memories || []).filter((m) => (repo ? m.repo === repo : !m.repo));
    return { servers, notes: new Map(rows.map((m) => [m.server, m])), files: notes.files || {}, filesError: notes.files_error };
  }, ({ servers, notes, files, filesError }) => {
    const names = [...new Set([...Object.keys(servers || {}), ...notes.keys(), ...Object.keys(files)])].sort();
    return h('div', { class: 'formgrid' },
      servers === null && banner('error', 'The MCP servers of this scope could not be read', h('p', null, 'The notes are listed without them.')),
      filesError && banner('warn', 'The repository’s files could not be read', h('p', null, 'A note kept in a file of its .factory/memory is not shown. Try again later.')),
      names.length === 0
        ? emptyState('No MCP servers', 'An admin adds MCP servers in Settings › MCP servers; each can then have a note here.')
        : h('div', { class: 'panel' }, h('div', { class: 'panel__body panel__body--flush' },
          names.map((name) => sourceRow(name, servers?.[name], notes.get(name), files[name], repo, () => list.refresh())))));
  });
  return {
    sub: 'What each MCP server holds and how to query it: which of two sources to trust, what a field means, which project to look in. A skill offered a server’s tools is given the organisation’s note and then the repository’s.',
    node: [h('div', { class: 'filters' }, repoSelect('Scope', repo, 'The organisation', (v) => navigate(href('sources', { repo: v })), f.repos)), list],
  };
}

function sourceRow(name, server, note, file, repo, refresh) {
  const kind = server ? (server.url ? 'url' : 'command') : null;
  const canEdit = can('operator') && server && !file;
  return h('div', { class: 'tier' },
    h('div', { class: 'tier__head' },
      h('span', { class: 'tier__name' }, name),
      kind ? tag(kind, 'line') : tag('not in settings/mcp', 'warn'),
      h('span', { class: 'filters__end' },
        canEdit && h('button', { class: 'btn btn--small', type: 'button', on: { click: () => noteDialog(name, note, repo, refresh) } },
          note ? 'Edit the note' : 'Write a note'))),
    file
      ? [h('pre', { class: 'code' }, file.content),
        h('p', { class: 'faint' }, 'The note is the file ', h('span', { class: 'mono' }, file.path),
          ' of the repository’s default branch: change it with a pull request.')]
      : note
        ? [h('p', { class: 'op__text' }, note.content),
          h('p', { class: 'faint' }, source(note), ', ', relative(note.created_at))]
        : h('p', { class: 'faint' }, 'No note.'));
}

function noteDialog(server, note, repo, refresh) {
  let content = note?.content || '';
  const count = h('span', { class: 'field__hint', role: 'status' }, `${byteLength(content)} of ${MAX_NOTE} bytes`);
  openDialog({
    title: `${note ? 'Edit the' : 'Write a'} note on ${server}`,
    wide: true,
    body: h('div', { class: 'formgrid' },
      h('p', { class: 'muted' }, note
        ? 'Saving replaces the note. The one there now is retired: it is kept in the store, and not shown here.'
        : `Every skill offered ${server}’s tools${repo ? ` in ${repo}` : ''} is given it.`),
      h('div', { class: 'field' },
        [...field('Note', textArea({
          value: content, rows: 8, autofocus: true,
          placeholder: 'Issues are in project API. The Priority field is the one triage sets; ignore Severity, which nobody keeps current.',
          onChange: (v) => { content = v; count.textContent = `${byteLength(v)} of ${MAX_NOTE} bytes`; },
        })).childNodes],
        count)),
    submitLabel: 'Save note',
    onSubmit: async () => {
      const text = content.trim();
      if (!text) throw new Error('Write the note.');
      if (byteLength(text) > MAX_NOTE) throw new Error(`A note holds at most ${MAX_NOTE} bytes.`);
      await api.post('/memory', { kind: 'source', server, repo, topic: note?.topic || '', content: text });
      toast('Note saved');
      refresh();
    },
  });
}

/* ---------- Flags ---------- */

const FLAG_STATUS_TAG = { open: 'warn', used: 'ok', dismissed: 'line', expired: 'line' };

// The flags working sessions raised: knowledge they found missing, wrong
// or outdated, which the curator reads.
function flagsTab(f) {
  // Open flags unless another status, or any, is asked for.
  const { repo, skill, status } = f;
  const go = (over) => navigate(href('flags', { repo, skill, status: status === 'open' ? '' : status, ...over }));
  const list = loader(() => api.get('/knowledge/flags', flagQuery({ repo, skill, status })).then((r) => r.flags || []), (rows) => {
    if (rows.length === 0) {
      return emptyState(status === 'open' && !repo && !skill ? 'No open flags' : 'No flags match',
        'A working session flags knowledge it found missing, wrong or outdated: a memory, a note on a source, a skill’s instructions, the repository’s own docs. The curator reads open flags on its next pass.');
    }
    return table([
      {
        label: 'Flag', class: 'table__main',
        cell: (f) => [h('span', { class: 'op__text' }, f.what),
          f.correction && h('span', { class: 'table__sub' }, 'Correction: ', f.correction),
          h('span', { class: 'table__sub' }, f.id)],
      },
      { label: 'Kind', cell: (f) => tag(f.kind, f.kind === 'wrong' ? 'warn' : 'line') },
      { label: 'About', cell: (f) => [h('span', null, f.about), f.subject && h('span', { class: 'table__sub mono' }, f.subject)] },
      { label: 'Skill', cell: (f) => (f.skill ? h('span', { class: 'mono' }, f.skill) : h('span', { class: 'faint' }, '—')) },
      { label: 'Repository', cell: (f) => (f.repo ? h('span', { class: 'mono' }, f.repo) : h('span', { class: 'faint' }, '—')) },
      { label: 'Status', cell: (f) => [tag(f.status, FLAG_STATUS_TAG[f.status]), flagOutcome(f)] },
      {
        label: 'Raised', class: 'nowrap',
        cell: (f) => (f.session_id
          ? h('a', { href: `/sessions/${encodeURIComponent(f.session_id)}${f.step_id ? `?step=${encodeURIComponent(f.step_id)}` : ''}` }, relative(f.created_at))
          : relative(f.created_at)),
      },
      {
        label: h('span', { class: 'vh' }, 'Actions'), class: 'shrink',
        cell: (f) => f.status === 'open' && can('operator') && h('button', {
          class: 'btn btn--quiet btn--small', type: 'button', on: { click: () => dismissDialog(f, () => list.refresh()) },
        }, 'Dismiss'),
      },
    ], rows, { caption: 'Flags' });
  });
  let skillText = skill;
  // A skill's name is what the page filters by: anything else is said
  // here, not dropped without a word on the way to the address.
  const skillProblem = h('p', { class: 'field__error', role: 'alert', hidden: true });
  const skillField = field('Skill', textInput({ value: skill, mono: true, placeholder: 'fix-bug', onChange: (v) => { skillText = v; } }));
  skillField.append(skillProblem);
  const filters = h('form', {
    class: 'filters', role: 'search',
    on: {
      submit: (e) => {
        e.preventDefault();
        const name = skillText.trim();
        skillProblem.hidden = !name || isSkillName(name);
        if (!skillProblem.hidden) {
          skillProblem.textContent = 'A skill’s name is lowercase letters, digits and hyphens, such as fix-bug.';
          return;
        }
        go({ skill: name });
      },
    },
  },
  repoSelect('Repository', repo, 'All', (v) => go({ repo: v }), f.repos),
  skillField,
  field('Status', selectInput([...FLAG_STATUSES.map((s) => ({ value: s, label: s })), { value: 'all', label: 'any status' }], status, {
    name: 'status', onChange: (v) => go({ status: v === 'open' ? '' : v }),
  })),
  h('button', { class: 'btn', type: 'submit' }, 'Filter'),
  (repo || skill || status !== 'open') && h('a', { class: 'btn btn--quiet', href: href('flags') }, 'Clear'));
  return {
    sub: 'Knowledge working sessions found missing, wrong or outdated. The curator reads open flags and proposes what to change; dismiss one that is not so.',
    actions: curateButton(),
    node: [filters, list],
  };
}

// How a flag that is no longer open ended.
function flagOutcome(f) {
  if (f.status === 'used' && f.used_by) return h('span', { class: 'table__sub' }, h('a', { href: proposalPath(f.used_by) }, 'by a proposal'));
  if (f.status === 'dismissed') return h('span', { class: 'table__sub' }, f.dismissed_by ? `${f.dismissed_by}: ` : '', f.reason || '');
  return null;
}

function dismissDialog(f, refresh) {
  let reason = '';
  openDialog({
    title: 'Dismiss this flag?',
    body: h('div', { class: 'formgrid' },
      h('p', { class: 'op__text' }, f.what),
      field('Why', textArea({ rows: 3, autofocus: true, maxlength: MAX_REASON, placeholder: 'The README is right: the flag read an old branch.', onChange: (v) => { reason = v; } }),
        { hint: `Required, at most ${MAX_REASON} characters. It is kept with the flag and shown in its row, for people; the curator is given open flags only.` })),
    submitLabel: 'Dismiss flag',
    onSubmit: async () => {
      const why = reason.trim();
      if (!why) throw new Error('Say why: the reason is kept with the flag.');
      await api.post(`/knowledge/flags/${encodeURIComponent(f.id)}/dismiss`, { reason: why });
      toast('Flag dismissed');
      refresh();
    },
  });
}

// Starts a curator's pass over a scope now, for an operator.
function curateButton() {
  if (!can('operator')) return null;
  return h('button', {
    class: 'btn btn--primary', type: 'button',
    on: {
      click: async () => {
        const ids = await enabledRepoIds().catch(() => []);
        let scope = 'org';
        openDialog({
          title: 'Curate now',
          body: h('div', { class: 'formgrid' },
            h('p', null, 'The curator reads the scope’s open flags and team memory now and writes a proposal. Nothing changes until a person approves it.'),
            field('Scope', selectInput([{ value: 'org', label: 'The organisation' }, ...ids.map((id) => ({ value: `repo:${id}`, label: id }))], scope,
              { onChange: (v) => { scope = v; } }))),
          submitLabel: 'Start the pass',
          onSubmit: async () => {
            const r = await api.post('/knowledge/curate', { scope });
            toast('The curator’s pass started');
            navigate(proposalPath(r.proposal.id));
          },
        });
      },
    },
  }, 'Curate now');
}

/* ---------- Proposals ---------- */

function proposalsTab() {
  const list = loader(() => api.get('/knowledge/proposals', { limit: 100 }).then((r) => r.proposals || []), (rows) => {
    if (rows.length === 0) {
      return emptyState('No proposals yet',
        'Once the curator is on for a scope (Settings › Knowledge), it reads the flags and the team memory and proposes merges, rewrites, retirements and notes. Each proposal waits here for a person.');
    }
    return table([
      {
        label: 'Proposal', class: 'table__main',
        cell: (c) => [h('a', { href: proposalPath(c.id) }, c.summary || (c.status === 'proposing' ? 'Being written…' : 'No summary')),
          h('span', { class: 'table__sub' }, c.id)],
      },
      { label: 'Scope', cell: (c) => h('span', { class: c.scope === 'org' ? null : 'mono' }, scopeName(c.scope)) },
      { label: 'Status', cell: (c) => tag(...curationStatus(c.status)) },
      { label: 'Why', cell: (c) => whyWords(c) },
      { label: 'Operations', class: 'num', cell: (c) => String((c.operations || []).length) },
      { label: 'Started', class: 'nowrap', cell: (c) => relative(c.created_at) },
    ], rows, { caption: 'Curator proposals' });
  });
  return {
    sub: 'The curator’s proposals for team memory, newest first. A person approves each operation, or rejects the proposal with a reason that is kept with it. Later passes see which operations were turned down, not why.',
    actions: curateButton(),
    node: list,
  };
}
