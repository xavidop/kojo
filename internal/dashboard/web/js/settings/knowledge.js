// Knowledge: whether working sessions may flag knowledge that is missing or
// wrong, when the curator reviews a scope's team memory, which MCP servers
// it may read, and whether a repository's curated knowledge goes to git.

import { h, set } from '../dom.js';
import { api } from '../api.js';
import { panel } from '../components/bits.js';
import { checkbox, checklist, choice, field, listEditor, numberInput, selectInput, textArea, textInput } from '../components/form.js';

export const meta = {
  object: 'settings/knowledge',
  title: 'Knowledge',
  scoped: true,
  // A repository takes the organisation's curate keys one by one, and has
  // its own sources and git: its form starts with none of its own, and
  // there is nothing to save until one is set.
  merged: true,
  inheritedNote: ['This repository has no knowledge settings of its own',
    'It takes the organisation’s curator settings, shown as placeholders. Its sources and its git choice are its own: it has none yet. Saving here sets only what you change.'],
  intro: 'Working sessions flag knowledge they found missing, wrong or outdated. The curator reads those flags and the team memory of one scope, and proposes changes that a person approves under Memory. Nothing is curated until the curator is turned on here.',
};

// Hours a duration holds, as the server writes it ("168h0m0s") or as this
// form does ("12h", "90m").
export function hours(d) {
  const m = /^(?:(\d+)h)?(?:(\d+)m)?(?:(\d+(?:\.\d+)?)s)?$/.exec(String(d || ''));
  if (!m || !String(d || '')) return undefined;
  const n = Number(m[1] || 0) + Number(m[2] || 0) / 60 + Number(m[3] || 0) / 3600;
  return n > 0 ? Math.round(n * 100) / 100 : undefined;
}

const MAX_ABOUT = 500;
const DURATIONS = [
  { key: 'every', label: 'Every', def: 168, min: 24, max: 720, hint: 'A pass starts this long after the last one when a memory was added since. 24 to 720.' },
  { key: 'cooldown', label: 'Cooldown', def: 24, min: 1, max: 168, hint: 'The least time between two passes, whatever starts them. 1 to 168.' },
  { key: 'expire', label: 'Expire', def: 336, min: 24, max: 2160, hint: 'A proposal nobody decides expires after this long, and the next pass can start. 24 to 2160.' },
];

const trimmed = (v) => (typeof v === 'string' ? v.trim() : '');

/**
 * The object the form saves from its state: only the keys that are set.
 * An unset key is the default, or for a repository the organisation's.
 * flags is the organisation's key and git a repository's.
 */
export function cleanKnowledge(state, { inRepo } = {}) {
  const out = {};
  if (!inRepo && typeof state.flags === 'boolean') out.flags = state.flags;
  const curate = {};
  if (typeof state.enabled === 'boolean') curate.enabled = state.enabled;
  for (const { key } of DURATIONS) if (trimmed(state[key])) curate[key] = trimmed(state[key]);
  if (trimmed(state.notify)) curate.notify = trimmed(state.notify);
  const sources = (state.sources || []).map((s) => {
    const src = { server: trimmed(s.server) };
    if (trimmed(s.about)) src.about = trimmed(s.about);
    const tools = (s.tools || []).map(trimmed).filter(Boolean);
    if (tools.length) src.tools = tools;
    return src;
  });
  if (sources.length) curate.sources = sources;
  if (Object.keys(curate).length) out.curate = curate;
  if (inRepo && state.git) out.git = state.git;
  return out;
}

/** What stops a save, in words, or '' for nothing. */
export function problems(state) {
  const seen = new Set();
  for (const [i, s] of (state.sources || []).entries()) {
    const server = trimmed(s.server);
    if (!server) return `Source ${i + 1} names no server: choose one, or remove the row.`;
    const n = [...trimmed(s.about)].length;
    if (n > MAX_ABOUT) return `The source ${server} says what to look for in ${n} characters: at most ${MAX_ABOUT}.`;
    if (seen.has(server)) return `${server} is a source twice: keep one row for it.`;
    seen.add(server);
  }
  return '';
}

// An object of the scope's: its content, {} when nobody saved one (404), and
// null when it could not be read.
const readContent = (scope, object) => api.get('/config/object', { scope, object })
  .then((r) => r.revision?.content || {})
  .catch((err) => (err?.notFound ? {} : null));

// The MCP servers the scope's sessions see: the organisation's, and for a
// repository its own over them, a server of the same name replacing the
// organisation's whole. Null when they could not be read. The Memory
// page's Sources tab lists them too.
export async function serversOf(scope) {
  const org = await readContent('org', 'settings/mcp');
  if (scope === 'org' || org === null) return org && (org.servers || {});
  const own = await readContent(scope, 'settings/mcp');
  if (own === null) return null;
  return { ...(org.servers || {}), ...(own.servers || {}) };
}

/** The scope's MCP servers, and for a repository the organisation's knowledge settings, its placeholders. */
export async function load(scope) {
  const s = scope || 'org';
  const [servers, org] = await Promise.all([serversOf(s), s === 'org' ? Promise.resolve(undefined) : readContent('org', meta.object)]);
  return { servers, org };
}

export function form(content, { readOnly, changed, extra, scope, inherited }) {
  const inRepo = !!scope && scope !== 'org';
  // A repository with no object of its own shows the organisation's as
  // content: its own values are none, and the organisation's are the
  // placeholders.
  const own = (inRepo && inherited ? {} : content) || {};
  const org = inRepo ? (inherited ? content : extra?.org) || null : null;
  const orgCurate = org?.curate || {};
  const c = own.curate || {};
  const state = {
    flags: own.flags, enabled: c.enabled, every: c.every || '', cooldown: c.cooldown || '', expire: c.expire || '',
    notify: c.notify || '', git: own.git,
    sources: (c.sources || []).map((s) => ({ server: s.server || '', about: s.about || '', tools: [...(s.tools || [])] })),
  };
  const servers = extra?.servers || null;
  const urlServers = servers ? Object.keys(servers).filter((n) => typeof servers[n]?.url === 'string').sort() : [];

  // ----- curate
  const orgOn = orgCurate.enabled === true;
  const enabled = inRepo
    ? field('Curator', selectInput([
      { value: '', label: `As the organisation (${orgOn ? 'on' : 'off'})` },
      { value: 'on', label: 'On for this repository' },
      { value: 'off', label: 'Off for this repository' },
    ], state.enabled === true ? 'on' : state.enabled === false ? 'off' : '', {
      disabled: readOnly,
      onChange: (v) => { state.enabled = v === 'on' ? true : v === 'off' ? false : undefined; changed(); },
    }), { hint: 'Its own pass, working set and proposal, over this repository’s team memory only.' })
    : checkbox('Curate the organisation’s team memory', state.enabled === true, {
      disabled: readOnly,
      hint: 'Every enabled repository takes this too, with a pass of its own, unless its own settings turn it off. Each pass costs calls on the strong tier.',
      onChange: (v) => { state.enabled = v; changed(); },
    });
  const durations = h('div', { class: 'fields' }, DURATIONS.map((d) => {
    const orgHours = hours(orgCurate[d.key]);
    return field(`${d.label} (hours)`, numberInput({
      value: hours(state[d.key]), min: d.min, max: d.max, step: 1, readOnly,
      placeholder: String(inRepo && orgHours ? orgHours : d.def),
      onChange: (v) => { state[d.key] = v ? `${Math.round(v)}h` : ''; changed(); },
    }), { hint: `${d.hint}${inRepo ? ' Empty: the organisation’s.' : ` Empty: ${d.def}.`}` });
  }));
  const notify = field('Chat channel', textInput({
    value: state.notify, mono: true, readOnly,
    placeholder: inRepo && orgCurate.notify ? orgCurate.notify : 'C0123ABC or slack:C0123ABC',
    onChange: (v) => { state.notify = v; changed(); },
  }), { hint: `Told when a proposal is ready for review.${inRepo ? ' Empty: the organisation’s channel.' : ' Empty: proposals are only listed under Memory.'}` });

  // ----- sources
  const sourcesBox = h('div', { class: 'formgrid' });
  function sourceRow(s, i) {
    const srv = servers?.[s.server];
    const offered = Array.isArray(srv?.tools) ? srv.tools.filter((t) => typeof t === 'string') : null;
    const count = h('span', { class: 'field__hint', role: 'status' }, `${[...s.about].length} of ${MAX_ABOUT} characters`);
    const options = [{ value: '', label: 'Choose a server' }, ...urlServers.map((n) => ({ value: n, label: n }))];
    return h('div', { class: 'tier', role: 'group', 'aria-label': `Source ${s.server || i + 1}` },
      h('div', { class: 'fields' },
        field('Server', selectInput(options, s.server, {
          disabled: readOnly,
          onChange: (v) => { s.server = v; s.tools = []; drawSources(i); changed(); },
        }), { hint: 'A URL server of the scope’s MCP servers. A command server runs only in a sandbox, which the curator has none of.' })),
      h('div', { class: 'field' },
        [...field('What to look for there', textArea({
          value: s.about, rows: 2, readOnly, placeholder: 'Engineering handbook: the pages under Engineering.',
          onChange: (v) => { s.about = v; count.textContent = `${[...v].length} of ${MAX_ABOUT} characters`; changed(); },
        })).childNodes], count),
      offered && !offered.includes('*')
        ? checklist('Tools it may call', offered.map((t) => ({ value: t, label: t })), s.tools, {
          disabled: readOnly, onChange: (v) => { s.tools = v; changed(); },
        })
        : listEditor('Tools it may call', s.tools, {
          placeholder: 'search', disabled: readOnly, addLabel: 'Add tool',
          onChange: (v) => { s.tools = v; changed(); },
        }),
      h('p', { class: 'field__hint' }, 'None: every tool the server offers in its MCP settings.'),
      !readOnly && h('div', null, h('button', {
        class: 'btn btn--quiet btn--small', type: 'button',
        on: { click: () => { state.sources.splice(i, 1); drawSources(); changed(); } },
      }, 'Remove source')));
  }
  function drawSources(focus) {
    set(sourcesBox,
      servers === null && h('p', { class: 'field__error' }, 'The MCP servers of this scope could not be read: a server is chosen by name once they can.'),
      state.sources.map(sourceRow),
      state.sources.length === 0 && h('p', { class: 'faint' }, inRepo
        ? 'This repository names no source: the curator reads only its memory and flags. The organisation’s sources are the organisation’s pass’s alone.'
        : 'No source: the curator reads only the scope’s memory and flags.'),
      !readOnly && h('div', null, h('button', {
        class: 'btn btn--small', type: 'button',
        on: { click: () => { state.sources.push({ server: '', about: '', tools: [] }); drawSources(state.sources.length - 1); changed(); } },
      }, 'Add source')));
    if (focus != null) sourcesBox.querySelectorAll('.tier')[focus]?.querySelector('select')?.focus();
  }
  drawSources();

  const node = h('div', { class: 'formgrid' },
    !inRepo && panel('Flags', null, checkbox('Offer flag_knowledge to working sessions', state.flags !== false, {
      disabled: readOnly,
      hint: 'A trusted request’s orchestrator, planner and subagents may record that knowledge was missing, wrong or outdated. It changes nothing a skill is judged on; flags are listed under Memory › Flags. Every repository follows this.',
      onChange: (v) => { state.flags = v; changed(); },
    })),
    panel('Curator', null, h('div', { class: 'formgrid' }, enabled, durations, notify)),
    panel('Sources', { meta: inRepo ? 'this repository’s own: not taken from the organisation' : 'MCP servers the curator may read' },
      h('div', { class: 'formgrid' },
        h('p', { class: 'muted' }, 'Naming a server here lets the curator alone read it, to check a flag or a memory against it. A skill’s access to the server is decided under MCP servers.'),
        sourcesBox)),
    inRepo && panel('Git', null, choice('Where approved knowledge goes', [
      { value: 'off', label: 'Team memory in kōjō', hint: 'An approved proposal changes the repository’s memories at once. The default.' },
      { value: 'pull_request', label: 'A pull request on .factory/memory', hint: 'The curator proposes whole files; approving opens a pull request, and the change applies when it merges.' },
    ], state.git || 'off', { disabled: readOnly, onChange: (v) => { state.git = v; changed(); } })));

  return {
    node,
    check: () => problems(state),
    value: () => cleanKnowledge(state, { inRepo }),
  };
}
