// Agents: which engine runs each skill's subagent (kōjō's own, or a coding-agent
// CLI in the sandbox), and how each CLI is set up.

import { h, set } from '../dom.js';
import { api } from '../api.js';
import { panel, table, tag } from '../components/bits.js';
import { banner } from '../components/states.js';
import { checkbox, field, listEditor, numberInput, selectInput, textInput } from '../components/form.js';

export const meta = {
  object: 'settings/agents',
  title: 'Agents',
  scoped: true,
  // A repository's object adds to the organisation's, so a repository
  // with none of its own has nothing to save until something is entered.
  merged: true,
  // kōjō does not seed this object: until someone saves it there is none,
  // and the page opens empty. The value is the role a save needs.
  unseeded: 'admin',
  intro: 'A skill’s subagent runs on kōjō’s own loop or on a coding-agent CLI inside its sandbox. Choose the engine per skill here, and set up each CLI: its credential by name, model, price and the hosts it may reach. A repository’s entries are added to the organisation’s, each skill and each engine replaced whole.',
};

const CLI_ENGINES = ['claude-code', 'codex', 'grok', 'agy'];
const ENGINES = ['kojo', ...CLI_ENGINES];

// What the server knows about the engines of this scope: the model, the
// pinned version, the skills and doctor's verdict. The page works without
// it, so a failure is kept as text.
export async function load(scope) {
  const repo = scope && scope.startsWith('repo:') ? scope.slice(5) : '';
  // A repository's object is merged with the organisation's: the page lists
  // the organisation's entries beside the repository's own. The object is
  // not seeded, so an organisation that never saved one has none (404):
  // that is empty. Null when the object could not be read, which is not
  // the same as empty.
  const org = repo
    ? await api.get('/config/object', { scope: 'org', object: meta.object }).then((r) => r.revision?.content || {})
      .catch((err) => (err?.notFound ? {} : null))
    : undefined;
  try {
    const list = await api.get('/agents', repo ? { repo } : undefined);
    return { list: Array.isArray(list) ? list : [], error: '', org };
  } catch (err) {
    return { list: [], error: err?.message || 'The engine list could not be read.', org };
  }
}

const STATUS_KIND = { ok: 'ok', warn: 'warn', fail: 'fail' };

function statusTable(extra) {
  if (!extra) return null;
  if (extra.error) {
    return banner('', 'Engine status is not available', h('p', null, extra.error));
  }
  if (extra.list.length === 0) return null;
  return panel('Engines in this scope', { meta: 'as kōjō reads them now', flush: true },
    table([
      { label: 'Engine', cell: (r) => h('span', { class: 'mono' }, String(r.engine ?? '')) },
      { label: 'Model', cell: (r) => h('span', { class: 'mono' }, String(r.model || '—')) },
      { label: 'Version', cell: (r) => h('span', { class: 'mono' }, String(r.version || '—')) },
      { label: 'Runs', cell: (r) => (Array.isArray(r.skills) && r.skills.length ? r.skills.map(String).join(', ') : r.default ? 'every other skill' : '—') },
      { label: 'Default', cell: (r) => (r.default ? tag('default', 'ink') : '') },
      { label: 'Check', cell: (r) => (r.doctor
        ? h('span', null, tag(String(r.doctor.status || '?'), STATUS_KIND[r.doctor.status]), r.doctor.detail ? ` ${r.doctor.detail}` : '')
        : h('span', { class: 'faint' }, '—')) },
    ], extra.list, { caption: 'Engines' }));
}

const blank = (v) => v == null || v === '' || v === false || (Array.isArray(v) && v.length === 0);

const PRICES = [['input_per_mtok', 'input price'], ['output_per_mtok', 'output price'], ['cached_input_per_mtok', 'cached input price']];

// What stops a save, in words, or '' for nothing: the fields the server
// refuses when missing, and a skill written twice, which an object cannot
// hold (the later row would silently win). engines is the form's engines
// by name, rows its skill rows.
export function problems(engines, rows) {
  for (const [name, e] of Object.entries(engines || {})) {
    if (!e.credential) return `Engine ${name} has no credential name.`;
    if (!e.model) return `Engine ${name} has no model.`;
    for (const [key, label] of PRICES) {
      const v = e.price?.[key];
      if (typeof v !== 'number') return `Engine ${name} has no ${label}. All three prices are required; 0 is allowed.`;
      if (v < 0) return `Engine ${name}: the ${label} cannot be negative.`;
    }
  }
  const seen = new Set();
  for (const r of rows || []) {
    if (!r.skill) continue;
    if (seen.has(r.skill)) return `The skill ${r.skill} is listed twice: keep one row for it.`;
    seen.add(r.skill);
  }
  return '';
}

export function cleanEngine(e) {
  const out = {};
  for (const k of ['credential', 'model', 'base_url', 'version', 'timeout']) if (!blank(e[k])) out[k] = e[k];
  // The three rates are sent as they were written, 0 included: the server
  // refuses a price with one left out and names it.
  const price = {};
  for (const k of ['input_per_mtok', 'output_per_mtok', 'cached_input_per_mtok']) {
    if (typeof e.price?.[k] === 'number') price[k] = e.price[k];
  }
  if (Object.keys(price).length) out.price = price;
  if (e.web) out.web = true;
  if (e.repository_plugins) out.repository_plugins = true;
  if (!blank(e.egress)) out.egress = e.egress;
  if (!blank(e.args)) out.args = e.args;
  const plugins = (e.plugins || []).map((p) => {
    const q = { name: p.name || '', source: p.source || '', ref: p.ref || '' };
    if (p.path) q.path = p.path;
    if (p.credential) q.credential = p.credential;
    return q;
  });
  if (plugins.length) out.plugins = plugins;
  return out;
}

export function form(content, { readOnly, changed, extra, scope, inherited }) {
  const inRepo = !!scope && scope !== 'org';
  // A repository with no object of its own starts with no entries of its own:
  // what it shows as content is the organisation's, which is listed below.
  const c = (inRepo && inherited ? {} : content) || {};
  const orgUnread = inRepo && extra?.org === null;
  const org = (inRepo && extra?.org) || {};
  const orgEngines = org.engines || {};
  const orgSkills = org.skills || {};
  // The organisation's list marks what this value replaces, so it is drawn again after an edit.
  const orgHost = h('div');
  const drawOrg = () => { if (inRepo) set(orgHost, orgPanel()); };
  const engines = structuredClone(c.engines || {});
  let def = c.default || '';
  const rows = Object.entries(c.skills || {}).map(([skill, engine]) => ({ skill, engine }));

  // ----- which engine runs which skill
  const skillBox = h('div', { class: 'listedit' });
  // focus: the new row's name box. select: the row whose engine select had
  // the focus when its change redrew the rows.
  const drawSkills = (focus, select) => {
    set(skillBox,
      ...rows.map((r, i) => h('div', { class: 'listedit__row' },
        textInput({ value: r.skill, mono: true, readOnly, placeholder: 'fix-bug', 'aria-label': `Skill ${i + 1}`, onChange: (v) => { r.skill = v.trim(); drawOrg(); changed(); } }),
        selectInput(ENGINES, r.engine, { disabled: readOnly, 'aria-label': `Engine of skill ${i + 1}`, class: 'select rolesel', onChange: (v) => { r.engine = v; drawSkills(false, i); changed(); } }),
        CLI_ENGINES.includes(r.engine) && !engines[r.engine] && !orgEngines[r.engine] && !orgUnread && h('span', { class: 'field__hint' }, 'Not set up'),
        !readOnly && h('button', {
          class: 'btn btn--quiet btn--small', type: 'button', 'aria-label': `Remove skill ${r.skill || i + 1}`,
          on: { click: () => { rows.splice(i, 1); drawSkills(); changed(); } },
        }, 'Remove'))),
      rows.length === 0 && h('span', { class: 'faint' }, inRepo
        ? 'None of its own: the organisation’s entries and the default below decide.'
        : 'None: every skill runs on the default engine.'),
      !readOnly && h('button', {
        class: 'btn btn--small listedit__add', type: 'button',
        on: { click: () => { rows.push({ skill: '', engine: CLI_ENGINES.find((e) => engines[e] || orgEngines[e]) || 'claude-code' }); drawSkills(true); changed(); } },
      }, 'Add skill'));
    drawOrg();
    if (focus) skillBox.querySelectorAll('input')[rows.length - 1]?.focus();
    if (select != null) skillBox.querySelectorAll('select')[select]?.focus();
  };
  drawSkills();

  // ----- one block per configured CLI
  const enginesBox = h('div', { class: 'formgrid' });

  function pluginRows(e) {
    const box = h('div', { class: 'formgrid' });
    const draw = (focus) => {
      const list = e.plugins || [];
      set(box,
        ...list.map((p, i) => h('div', { class: 'tier', role: 'group', 'aria-label': `Plugin ${i + 1}` },
          h('div', { class: 'fields' },
            field('Name', textInput({ value: p.name || '', mono: true, readOnly, placeholder: 'superpowers', onChange: (v) => { p.name = v.trim(); changed(); } })),
            field('Source', textInput({ value: p.source || '', mono: true, readOnly, placeholder: 'github.com/owner/repo', onChange: (v) => { p.source = v.trim(); changed(); } }),
              { hint: 'github.com/<owner>/<repo>, or an https:// URL.' })),
          h('div', { class: 'fields' },
            field('Commit', textInput({ value: p.ref || '', mono: true, readOnly, placeholder: '40-character commit SHA', onChange: (v) => { p.ref = v.trim(); changed(); } }),
              { hint: 'A full commit SHA: a branch or tag could move.' }),
            field('Path in the source', textInput({ value: p.path || '', mono: true, readOnly, placeholder: 'whole repository', onChange: (v) => { p.path = v.trim(); changed(); } })),
            field('Credential', textInput({ value: p.credential || '', mono: true, readOnly, placeholder: 'public source', onChange: (v) => { p.credential = v.trim(); changed(); } }),
              { hint: 'A credential name, for a private source.' })),
          !readOnly && h('div', null, h('button', {
            class: 'btn btn--quiet btn--small', type: 'button',
            on: { click: () => { list.splice(i, 1); draw(); changed(); } },
          }, 'Remove plugin')))),
        list.length === 0 && h('span', { class: 'faint' }, 'No plugins.'),
        !readOnly && h('div', null, h('button', {
          class: 'btn btn--small', type: 'button',
          on: { click: () => { e.plugins = [...list, { name: '', source: '', ref: '' }]; draw(true); changed(); } },
        }, 'Add plugin')));
      if (focus) box.querySelector('.tier:last-of-type input')?.focus();
    };
    draw();
    return box;
  }

  function engineBlock(name) {
    const e = engines[name];
    const setPrice = (key) => (v) => { e.price = { ...(e.price || {}), [key]: v }; changed(); };
    return h('div', { class: 'tier', role: 'group', 'aria-label': `Engine ${name}` },
      h('div', { class: 'tier__head' },
        h('span', { class: 'tier__name' }, name),
        !readOnly && h('button', {
          class: 'btn btn--quiet btn--small', type: 'button',
          on: { click: () => { delete engines[name]; drawEngines(); drawSkills(); changed(); } },
        }, 'Remove engine')),
      h('div', { class: 'fields' },
        field('Credential', textInput({ value: e.credential || '', mono: true, readOnly, required: true, placeholder: 'anthropic', onChange: (v) => { e.credential = v.trim(); changed(); } }),
          { hint: 'The name of a credential in kojo.yaml. Never the key itself: kojo-proxy sets it on the way out and the sandbox only sees a placeholder.' }),
        field('Model', textInput({ value: e.model || '', mono: true, readOnly, required: true, onChange: (v) => { e.model = v.trim(); changed(); } }),
          { hint: 'The model id the CLI is asked for.' })),
      h('div', { class: 'fields fields--tight' },
        field('Input price', numberInput({ value: e.price?.input_per_mtok, min: 0, step: 'any', readOnly, required: true, onChange: setPrice('input_per_mtok') }), { hint: 'USD per million tokens. Every turn is priced with it.' }),
        field('Output price', numberInput({ value: e.price?.output_per_mtok, min: 0, step: 'any', readOnly, required: true, onChange: setPrice('output_per_mtok') }), { hint: 'USD per million tokens.' }),
        field('Cached input price', numberInput({ value: e.price?.cached_input_per_mtok, min: 0, step: 'any', readOnly, required: true, onChange: setPrice('cached_input_per_mtok') }),
          { hint: 'USD per million input tokens the provider reads from its cache. All three prices are required. 0 is allowed: those tokens then cost nothing and no limit counts them.' }),
        field('Version', textInput({ value: e.version || '', mono: true, readOnly, placeholder: 'as installed', onChange: (v) => { e.version = v.trim(); changed(); } }),
          { hint: 'Pins the CLI; kōjō installs it when the image lacks it.' }),
        field('Timeout', textInput({ value: e.timeout || '', mono: true, readOnly, placeholder: '30m', onChange: (v) => { e.timeout = v.trim(); changed(); } }),
          { hint: 'One run, at least 1m. Empty: 30m.' })),
      field('API address', textInput({ value: e.base_url || '', mono: true, readOnly, placeholder: 'the provider’s own', onChange: (v) => { e.base_url = v.trim(); changed(); } }),
        { hint: 'Replaces the provider’s host, for a gateway.' }),
      h('div', { class: 'field' },
        checkbox('Let it search and fetch from the web', e.web, { disabled: readOnly, hint: 'The provider’s own web search and fetch tools.', onChange: (v) => { e.web = v; changed(); } })),
      listEditor('Extra hosts it may reach', e.egress || [], {
        placeholder: 'registry.example.com', disabled: readOnly, addLabel: 'Add host',
        hint: 'Beyond the skill’s kit. A host or *.domain, with :port for a port other than 443 and 80.',
        onChange: (v) => { e.egress = v; changed(); },
      }),
      listEditor('Extra command-line flags', e.args || [], {
        placeholder: '--max-turns', disabled: readOnly, addLabel: 'Add flag',
        onChange: (v) => { e.args = v; changed(); },
      }),
      h('div', { class: 'field' }, h('span', { class: 'field__label' }, 'Plugins, pinned to a commit'), pluginRows(e)),
      inRepo && h('div', { class: 'field' },
        checkbox('Load the repository’s own plugin configuration', e.repository_plugins, {
          disabled: readOnly, hint: 'The repository’s files decide what the CLI loads. Counts in a repository’s own value only.',
          onChange: (v) => { e.repository_plugins = v; changed(); },
        })));
  }

  const addSelect = h('select', { class: 'select', 'aria-label': 'Engine to set up' });
  const addButton = h('button', { class: 'btn', type: 'button', on: { click: () => {
    const name = addSelect.value;
    if (!name || engines[name]) return;
    engines[name] = { credential: '', model: '', price: undefined };
    drawEngines();
    drawSkills();
    changed();
  } } }, 'Set up engine');
  const adder = h('div', { class: 'listedit__row' }, addSelect, addButton);

  function drawEngines() {
    const names = CLI_ENGINES.filter((n) => engines[n]);
    // A name the server does not know is kept visible so it can be removed.
    for (const n of Object.keys(engines)) if (!names.includes(n)) names.push(n);
    const orgNames = Object.keys(orgEngines);
    set(enginesBox, ...names.map(engineBlock),
      names.length === 0 && h('p', { class: 'faint' }, !inRepo ? 'No coding-agent CLI is set up: every skill runs on kōjō’s own agent.'
        : orgUnread ? 'This repository sets up none of its own.'
        : orgNames.length ? 'This repository sets up none of its own: the organisation’s CLIs apply.'
          : 'No coding-agent CLI is set up here or in the organisation: every skill runs on kōjō’s own agent.'));
    const free = CLI_ENGINES.filter((n) => !engines[n]);
    set(addSelect, ...free.map((n) => h('option', { value: n }, n)));
    adder.hidden = readOnly || free.length === 0;
    drawOrg();
  }
  drawEngines();

  // The organisation's entries, which apply here too, as the merge makes them.
  function orgPanel() {
    const engineRows = Object.keys(orgEngines).sort().map((n) => h('li', null,
      h('span', { class: 'mono' }, n), ' ', tag('the organisation’s', 'line'), ' ',
      h('span', { class: 'mono faint' }, orgEngines[n].model || ''),
      engines[n] ? [' ', tag('replaced here', 'warn')] : null,
      !engines[n] && orgEngines[n].repository_plugins ? h('span', { class: 'faint' }, ' (its repository plugins are off here: that setting counts in a repository’s own value only)') : null));
    const skillRows = Object.keys(orgSkills).sort().map((n) => h('li', null,
      h('span', { class: 'mono' }, n), ' on ', h('span', { class: 'mono' }, String(orgSkills[n])), ' ', tag('the organisation’s', 'line'),
      rows.some((r) => r.skill === n) ? [' ', tag('replaced here', 'warn')] : null));
    if (orgUnread) {
      return panel('From the organisation', { meta: 'read only here; edit it under the organisation' },
        h('p', { class: 'faint' }, 'The organisation’s engines and skill entries could not be read. They apply here all the same.'));
    }
    return panel('From the organisation', { meta: 'read only here; edit it under the organisation' },
      h('p', { class: 'faint' }, `Default: ${org.default || 'kojo'}. An entry of the same name in this repository replaces the organisation’s whole.`),
      engineRows.length + skillRows.length === 0 ? h('p', { class: 'faint' }, 'The organisation sets up no CLI and no skill entry.')
        : h('ul', null, engineRows, skillRows));
  }

  const node = h('div', { class: 'formgrid' },
    statusTable(extra),
    panel('Which engine runs a skill', null,
      h('div', { class: 'formgrid' },
        field('Default engine', inRepo
          ? selectInput([{ value: '', label: orgUnread ? 'The organisation’s' : `The organisation’s (${org.default || 'kojo'})` }, ...ENGINES], def, {
            disabled: readOnly, 'aria-label': 'Default engine', onChange: (v) => { def = v; changed(); },
          })
          : selectInput(ENGINES, def || 'kojo', {
            disabled: readOnly, onChange: (v) => { def = v === 'kojo' ? '' : v; changed(); },
          }), { hint: `For every skill not listed below. kojo is kōjō’s own agent loop.${inRepo ? ' “The organisation’s” sends nothing, so a later change there reaches this repository.' : ''} A run can name another engine for one session, from the Run dialog, the CLI or the API.` }),
        h('div', { class: 'field' }, h('span', { class: 'field__label' }, 'Skills on another engine'), skillBox,
          h('span', { class: 'field__hint' }, 'When a CLI cannot run a skill, the skill runs on kōjō’s agent instead, and the session says why.')))),
    orgHost,
    panel('Coding-agent CLIs', { meta: inRepo ? 'this repository’s own, credential by name, never a key' : 'credential by name, never a key' }, enginesBox, adder));

  return {
    node,
    check: () => problems(engines, rows),
    value: () => {
      const out = {};
      if (def) out.default = def;
      const skills = {};
      for (const r of rows) if (r.skill) skills[r.skill] = r.engine;
      if (Object.keys(skills).length) out.skills = skills;
      const cleaned = {};
      for (const [n, e] of Object.entries(engines)) cleaned[n] = cleanEngine(e);
      if (Object.keys(cleaned).length) out.engines = cleaned;
      return out;
    },
  };
}
