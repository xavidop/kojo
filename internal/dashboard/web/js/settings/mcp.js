// MCP servers: external servers whose tools a skill's subagent, or a
// coding-agent CLI, may call.

import { h, set } from '../dom.js';
import { api } from '../api.js';
import { panel, tag } from '../components/bits.js';
import { banner } from '../components/states.js';
import { checkbox, checklist, field, listEditor, numberInput, selectInput, textInput } from '../components/form.js';
import { stableJson } from '../components/json.js';
import { announceResult, loadLogins, loginChoice, loginEditor, loginProblem, loginsView, oneLine } from './mcplogin.js';
import { noteLine } from './mcpnotes.js';

export const meta = {
  object: 'settings/mcp',
  title: 'MCP servers',
  scoped: true,
  // A repository's servers are added to the organisation's, so a repository
  // with none of its own has nothing to save until one is declared.
  merged: true,
  // kōjō does not seed this object: until someone saves it there is none,
  // and the page opens empty. The value is the role a save needs.
  unseeded: 'admin',
  intro: 'A skill may call the tools of the servers listed here, as <server>__<tool>. A server is a URL kōjō connects to, or a command run in the skill’s sandbox. List the tools you offer, and the skills that may use the server. A URL server can be signed in to with a credential of kojo.yaml or with OAuth. A repository’s servers are added to the organisation’s, a server of the same name replacing it whole.',
};

const NAME = /^[a-z0-9-]{1,20}$/;

// The saved servers with the tools each offers right now, their logins and
// kojo.yaml's credential names. Reading them connects to every server,
// which needs the admin role; without it the page still works, the tool
// list is typed by hand and a credential's name too.
export async function load(scope) {
  const logins = loadLogins(scope);
  // A repository's servers are added to the organisation's: list those too.
  // The object is not seeded, so an organisation that never saved one has
  // none (404): that is empty. Null when the object could not be read,
  // which is not the same as empty.
  const org = scope && scope !== 'org'
    ? await api.get('/config/object', { scope: 'org', object: meta.object }).then((r) => r.revision?.content?.servers || {})
      .catch((err) => (err?.notFound ? {} : null))
    : {};
  try {
    const list = await api.get('/mcp/servers', { scope: scope || 'org' });
    const byName = new Map();
    for (const s of Array.isArray(list) ? list : []) if (s && typeof s.name === 'string') byName.set(s.name, s);
    return { byName, error: '', org, ...(await logins) };
  } catch (err) {
    return { byName: new Map(), error: err?.message || 'The servers could not be read.', org, ...(await logins) };
  }
}

const clip = (s, n = 240) => {
  const t = String(s ?? '');
  return t.length > n ? `${t.slice(0, n)} …` : t;
};

const blank = (v) => v == null || v === '' || (Array.isArray(v) && v.length === 0);

// What stops a save, in words, or '' for nothing: a variable with no name
// would be left out of what is saved without a word. state is the form's
// servers by name.
export function problems(state) {
  for (const [name, s] of Object.entries(state || {})) {
    if ((s.envRows || []).some((r) => !r.name)) return `Server ${name} has a variable with no name: name it or remove it.`;
    const login = loginProblem(name, s);
    if (login) return login;
  }
  return '';
}

// Ticking "every tool" keeps the tools listed until then, so unticking it
// brings them back.
export function offerEvery(s, every) {
  if (every) {
    s.listed = (s.tools || []).filter((t) => t !== '*');
    s.tools = ['*'];
  } else {
    s.tools = s.listed || [];
    delete s.listed;
  }
}

export function cleanServer(s) {
  const out = {};
  if (s.url !== undefined) {
    out.url = s.url || '';
    if (s.credential) out.credential = s.credential;
    // An oauth block with no field set is an admin's sign-in, so it is
    // written {}; a key the form does not know is kept.
    if (s.oauth && typeof s.oauth === 'object') out.oauth = Object.fromEntries(Object.entries(s.oauth).filter(([, v]) => !blank(v)));
    if (s.client_cert) out.client_cert = s.client_cert;
  } else {
    out.command = s.command || [];
    const env = {};
    for (const r of s.envRows || []) {
      if (!r.name) continue;
      env[r.name] = r.mode === 'credential' ? { credential: r.credential || '', hosts: r.hosts || [] } : (r.value || '');
    }
    if (Object.keys(env).length) out.env = env;
    if (!blank(s.egress)) out.egress = s.egress;
  }
  out.tools = s.tools || [];
  if (!blank(s.skills)) out.skills = s.skills;
  if (!blank(s.timeout)) out.timeout = s.timeout;
  if (s.max_result_bytes) out.max_result_bytes = s.max_result_bytes;
  return out;
}

/**
 * Why a server's live tool list failed, as one plain line. The text is
 * doctor's, which bounds it at 512 characters on purpose (the remedy is
 * often at its end), so it is cut there and not before.
 */
export function failureLine(error) {
  return oneLine(error, 512);
}

// What the server lists as a tool, in text: name, flags and a clipped
// description. All of it comes from the MCP server, so it is text only.
function toolHint(t) {
  return h('span', null,
    t.read_only && tag('read only', 'ok'), t.read_only && ' ',
    t.destructive && tag('destructive', 'warn'), t.destructive && ' ',
    clip(t.description));
}

export function form(content, { readOnly, changed: frameChanged, extra, scope, inherited }) {
  const inRepo = !!scope && scope !== 'org';
  // A repository with no object of its own starts with no servers of its own:
  // what it shows as content is the organisation's, listed below.
  const own = (inRepo && inherited ? {} : content) || {};
  const orgUnread = inRepo && extra?.org === null;
  const orgServers = (inRepo && extra?.org) || {};
  const state = {};
  for (const [name, srv] of Object.entries(own.servers || {})) {
    const s = { ...srv, tools: [...(srv.tools || [])] };
    if (s.url === undefined && !s.command) s.url = '';
    if (s.url !== undefined) s.choice = loginChoice(srv);
    if (s.url === undefined) {
      s.envRows = Object.entries(srv.env || {}).map(([n, v]) => (typeof v === 'string'
        ? { name: n, mode: 'value', value: v }
        : { name: n, mode: 'credential', credential: v?.credential || '', hosts: [...(v?.hosts || [])] }));
    }
    state[name] = s;
  }
  const live = (name) => extra?.byName?.get(name);
  const valueOf = () => {
    const servers = {};
    for (const [n, s] of Object.entries(state)) servers[n] = cleanServer(s);
    return Object.keys(servers).length ? { servers } : {};
  };
  // The logins' lines and buttons are about the saved entries: Connect
  // waits while the form differs from what it opened with.
  const saved = stableJson(valueOf());
  const logins = loginsView({ scope, extra, readOnly, dirty: () => stableJson(valueOf()) !== saved });
  const changed = () => {
    frameChanged();
    logins.refresh();
  };
  announceResult(extra?.logins, scope);

  const box = h('div', { class: 'formgrid' });

  function envEditor(s) {
    const wrap = h('div', { class: 'formgrid' });
    // focus: the new row's name box. select: the row whose select had the
    // focus when its change redrew the rows.
    const draw = (focus, select) => {
      set(wrap,
        ...s.envRows.map((r, i) => h('div', { class: 'tier', role: 'group', 'aria-label': `Variable ${r.name || i + 1}` },
          h('div', { class: 'fields' },
            field('Variable', textInput({ value: r.name, mono: true, readOnly, placeholder: 'LINEAR_API_KEY', onChange: (v) => { r.name = v.trim(); changed(); } }),
              { hint: 'Capitals, digits and _. KOJO_ names are kōjō’s.' }),
            field('Holds', selectInput([{ value: 'credential', label: 'A credential' }, { value: 'value', label: 'A plain value' }], r.mode, {
              disabled: readOnly, onChange: (v) => { r.mode = v; draw(false, i); changed(); },
            }))),
          r.mode === 'credential'
            ? h('div', { class: 'formgrid' },
              field('Credential', textInput({ value: r.credential || '', mono: true, readOnly, placeholder: 'linear', onChange: (v) => { r.credential = v.trim(); changed(); } }),
                { hint: 'A credential name. The server sees a placeholder; kojo-proxy sets the real value on the hosts below.' }),
              listEditor('Hosts it is set on', r.hosts || [], {
                placeholder: 'api.linear.app', disabled: readOnly, addLabel: 'Add host',
                hint: 'Each must be one of the server’s hosts below.',
                onChange: (v) => { r.hosts = v; changed(); },
              }))
            : field('Value', textInput({ value: r.value || '', mono: true, readOnly, onChange: (v) => { r.value = v; changed(); } }),
              { hint: 'Kept in the revision and visible to anyone who can read settings: not for a key.' }),
          !readOnly && h('div', null, h('button', {
            class: 'btn btn--quiet btn--small', type: 'button',
            on: { click: () => { s.envRows.splice(i, 1); draw(); changed(); } },
          }, 'Remove variable')))),
        s.envRows.length === 0 && h('span', { class: 'faint' }, 'No environment variables.'),
        !readOnly && h('div', null, h('button', {
          class: 'btn btn--small', type: 'button',
          on: { click: () => { s.envRows.push({ name: '', mode: 'credential', credential: '', hosts: [] }); draw(true); changed(); } },
        }, 'Add variable')));
      if (focus) wrap.querySelector('.tier:last-of-type input')?.focus();
      if (select != null) wrap.querySelectorAll('.tier')[select]?.querySelector('select')?.focus();
    };
    draw();
    return wrap;
  }

  // The tools offered: ticked from what the server lists now, or typed.
  function toolsEditor(name, s) {
    const wrap = h('div', { class: 'formgrid' });
    const info = live(name);
    const draw = () => {
      const all = s.tools.includes('*');
      const options = Array.isArray(info?.live)
        ? info.live.filter((t) => t && typeof t.name === 'string').map((t) => ({ value: t.name, label: t.name, hint: toolHint(t) }))
        : null;
      let typed = '';
      const addTyped = () => {
        const t = typed.trim();
        if (!t || s.tools.includes(t)) return;
        s.tools = [...s.tools, t];
        draw();
        changed();
      };
      const typedInput = textInput({ value: '', mono: true, placeholder: 'tool name', 'aria-label': 'Add a tool by name', onChange: (v) => { typed = v; } });
      set(wrap,
        h('div', { class: 'field' }, checkbox('Offer every tool the server lists', all, {
          disabled: readOnly, hint: 'Includes tools added later, and destructive ones.',
          onChange: (v) => { offerEvery(s, v); draw(); changed(); },
        })),
        !all && (options
          ? checklist('Tools offered', options, s.tools, { disabled: readOnly, onChange: (v) => { s.tools = v; changed(); } })
          : [
            info?.error && h('p', { class: 'field__hint' }, `Live tools could not be listed: ${failureLine(info.error)}`),
            s.url !== undefined && !info && name && h('p', { class: 'field__hint' }, 'Live tools are listed once the server is saved.'),
            s.url === undefined && h('p', { class: 'field__hint' }, 'A command server runs only in a sandbox, so kōjō cannot list its tools here: type their names.'),
            listEditor('Tools offered', s.tools, {
              placeholder: 'get_issue', disabled: readOnly, addLabel: 'Add tool',
              onChange: (v) => { s.tools = v; changed(); },
            })]),
        !all && options && !readOnly && h('div', { class: 'listedit__row' }, typedInput,
          h('button', { class: 'btn btn--small', type: 'button', on: { click: addTyped } }, 'Add by name')));
    };
    draw();
    return wrap;
  }

  function serverBlock(name) {
    const s = state[name];
    const remote = s.url !== undefined;
    const info = live(name);
    return h('div', { class: 'tier', role: 'group', 'aria-label': `Server ${name}` },
      h('div', { class: 'tier__head' },
        h('span', { class: 'tier__name' }, name),
        h('span', { class: 'faint' }, remote ? 'a URL kōjō connects to' : 'a command run in the sandbox'),
        info?.error && tag('not reachable', 'warn'),
        !readOnly && h('button', {
          class: 'btn btn--quiet btn--small', type: 'button',
          on: { click: () => { delete state[name]; draw(); changed(); } },
        }, 'Remove server')),
      info?.error && h('p', { class: 'field__hint' }, `kōjō could not read its tools: ${failureLine(info.error)}`),
      noteLine(name),
      remote
        ? h('div', { class: 'formgrid' },
          h('div', { class: 'fields' },
            field('URL', textInput({ value: s.url || '', mono: true, readOnly, required: true, placeholder: 'https://mcp.linear.app/mcp', onChange: (v) => { s.url = v.trim(); changed(); } }))),
          loginEditor(s, { readOnly, changed, credentials: extra?.credentials ?? null }),
          logins.row(name, s))
        : h('div', { class: 'formgrid' },
          listEditor('Command', s.command || [], {
            placeholder: 'npx', disabled: readOnly, addLabel: 'Add argument',
            hint: 'The program and its arguments, one per entry. Run in the skill’s sandbox, so its image needs the program.',
            onChange: (v) => { s.command = v; changed(); },
          }),
          h('div', { class: 'field' }, h('span', { class: 'field__label' }, 'Environment'), envEditor(s)),
          listEditor('Hosts it may reach', s.egress || [], {
            placeholder: 'api.linear.app', disabled: readOnly, addLabel: 'Add host',
            onChange: (v) => { s.egress = v; changed(); },
          })),
      toolsEditor(name, s),
      listEditor('Skills that may use it', s.skills || [], {
        placeholder: '* for every skill', disabled: readOnly, addLabel: 'Add skill',
        hint: 'Only these skills get the server. With none listed, it goes to the skills whose own front matter names it.',
        onChange: (v) => { s.skills = v; changed(); },
      }),
      h('div', { class: 'fields fields--tight' },
        field('Timeout', textInput({ value: s.timeout || '', mono: true, readOnly, placeholder: '1m', onChange: (v) => { s.timeout = v.trim(); changed(); } }),
          { hint: 'One call, up to 10m. Empty: 1m.' }),
        field('Largest result', numberInput({
          value: s.max_result_bytes || undefined, min: 0, max: 1048576, step: 1, readOnly, placeholder: '65536',
          onChange: (v) => { if (v) s.max_result_bytes = Math.round(v); else delete s.max_result_bytes; changed(); },
        }), { hint: 'Bytes of one result, up to 1 MiB.' })));
  }

  let drawOrg = () => {};
  function draw() {
    const names = Object.keys(state).sort();
    logins.reset();
    set(box, ...names.map(serverBlock), names.length === 0 && h('p', { class: 'faint' }, !inRepo ? 'No server is declared: skills have only kōjō’s own tools.'
      : orgUnread ? 'This repository declares none of its own.'
      : Object.keys(orgServers).length ? 'This repository declares none of its own: the organisation’s servers apply.'
        : 'No server is declared here or in the organisation: skills have only kōjō’s own tools.'));
    drawOrg();
  }
  draw();

  // ----- adding a server
  let newName = '';
  let newKind = 'url';
  const problem = h('p', { class: 'field__error', role: 'alert', hidden: true });
  const nameInput = textInput({ mono: true, placeholder: 'linear', 'aria-label': 'New server name', onChange: (v) => { newName = v.trim(); } });
  const add = () => {
    const bad = !NAME.test(newName) ? 'A server name is lowercase letters, digits and dashes, 1 to 20.'
      : newName === 'kojo' ? 'kojo is kōjō’s own server in a CLI’s configuration: choose another name.'
        : state[newName] ? `${newName} is already declared.` : '';
    problem.hidden = !bad;
    problem.textContent = bad;
    if (bad) return;
    state[newName] = newKind === 'url' ? { url: '', tools: [], choice: 'none' } : { command: [], envRows: [], tools: [] };
    nameInput.value = '';
    newName = '';
    draw();
    changed();
  };

  const liveNote = extra?.error && banner('', 'Live tools are not available',
    h('p', null, extra.error), h('p', null, 'Tool names can be typed instead.'));

  const orgHost = h('div');
  const orgPanel = () => {
    const names = Object.keys(orgServers).sort();
    if (orgUnread) {
      return panel('From the organisation', { meta: 'read only here; edit it under the organisation' },
        h('p', { class: 'faint' }, 'The organisation’s servers could not be read. They apply here all the same.'));
    }
    return panel('From the organisation', { meta: 'read only here; edit it under the organisation' },
      names.length === 0 ? h('p', { class: 'faint' }, 'The organisation declares no server.')
        : h('ul', null, names.map((n) => {
          const o = orgServers[n] || {};
          const t = Array.isArray(o.tools) ? o.tools : [];
          return h('li', null, h('span', { class: 'mono' }, n), ' ', tag('the organisation’s', 'line'), ' ',
            h('span', { class: 'faint' }, `${o.url ? 'a URL' : 'a command'}, ${t.includes('*') ? 'every tool' : `${t.length} tool${t.length === 1 ? '' : 's'}`}`),
            state[n] ? [' ', tag('replaced here', 'warn')] : logins.orgLine(n));
        })));
  };

  drawOrg = () => { if (inRepo) set(orgHost, orgPanel()); };
  drawOrg();

  const node = h('div', { class: 'formgrid' },
    liveNote,
    orgHost,
    panel('Servers', { meta: 'tool names are <server>__<tool>' }, box),
    !readOnly && h('div', { class: 'formgrid' },
      h('div', { class: 'listedit__row' }, nameInput,
        selectInput([{ value: 'url', label: 'A URL' }, { value: 'command', label: 'A command in the sandbox' }], 'url', {
          'aria-label': 'Kind of server', onChange: (v) => { newKind = v; },
        }),
        h('button', { class: 'btn', type: 'button', on: { click: add } }, 'Add server')),
      problem),
    logins.leftovers());

  return {
    node,
    check: () => problems(state),
    value: valueOf,
  };
}
