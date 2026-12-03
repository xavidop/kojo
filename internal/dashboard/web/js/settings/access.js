// Access: who holds which role, directly or through a team.

import { h, set } from '../dom.js';
import { api } from '../api.js';
import { can, ROLES, ROLE_HELP } from '../state.js';
import { panel, tag } from '../components/bits.js';
import { field, linesInput, selectInput, textInput } from '../components/form.js';
import { relative } from '../format.js';

export const meta = {
  object: 'rbac',
  title: 'Access',
  intro: 'Roles are a ladder: each one includes everything below it. People get a role by email, directly or through a team.',
};

export async function load() {
  // Only admins may list who has signed in; everyone else sees the roles alone.
  if (!can('admin')) return { seen: [] };
  const r = await api.get('/users').catch(() => ({ users: [] }));
  return { seen: r.users || [] };
}

const top = (roles) => ROLES[Math.max(-1, ...(roles || []).map((r) => ROLES.indexOf(r)))] || '';
const ROLE_OPTIONS = [{ value: '', label: 'Not listed (viewer)' }, ...ROLES];

export function form(content, { readOnly, changed, extra }) {
  content.users = content.users || {};
  const seen = new Map(extra.seen.map((u) => [u.email.toLowerCase(), u]));
  const usersBody = h('tbody');
  const teamsBox = h('div', { class: 'panel__body panel__body--flush' });

  // A role is one rung of the ladder, so the form offers one choice. The
  // stored list is rewritten only for a person whose rung changes.
  const setRole = (email, role) => {
    if (role) content.users[email] = [role]; else delete content.users[email];
    changed();
  };

  function drawUsers() {
    const emails = [...new Set([...Object.keys(content.users), ...extra.seen.map((u) => u.email)])]
      .sort((a, b) => a.localeCompare(b));
    set(usersBody, ...emails.map((email) => {
      const info = seen.get(email.toLowerCase());
      const viaTeams = Object.entries(content.teams || {}).filter(([, t]) => (t.members || []).some((m) => m.toLowerCase() === email.toLowerCase()));
      return h('tr', null,
        h('td', { class: 'table__main' }, h('span', { class: 'mono' }, email), info?.name && h('span', { class: 'muted' }, ` ${info.name}`)),
        h('td', null, selectInput(ROLE_OPTIONS, top(content.users[email]), {
          disabled: readOnly, class: 'select rolesel', 'aria-label': `Role of ${email}`, onChange: (v) => setRole(email, v),
        })),
        h('td', null, viaTeams.length ? h('span', { class: 'tags' }, viaTeams.map(([name, t]) => tag(`${name}: ${top(t.roles) || 'viewer'}`, 'line'))) : h('span', { class: 'faint' }, '—')),
        h('td', { class: 'nowrap' }, info ? relative(info.last_seen) : h('span', { class: 'faint' }, 'has not signed in')));
    }));
    if (emails.length === 0) usersBody.append(h('tr', null, h('td', { colSpan: 4, class: 'faint' }, 'Nobody is listed yet.')));
  }

  function drawTeams() {
    const names = Object.keys(content.teams || {}).sort();
    set(teamsBox, ...names.map((name) => {
      const t = content.teams[name];
      return h('div', { class: 'tier', role: 'group', 'aria-label': `Team ${name}` },
        h('div', { class: 'tier__head' }, h('span', { class: 'tier__name' }, name),
          !readOnly && h('button', {
            class: 'btn btn--quiet btn--small', type: 'button',
            on: {
              click: () => {
                delete content.teams[name];
                if (Object.keys(content.teams).length === 0) delete content.teams;
                drawTeams(); drawUsers(); changed();
              },
            },
          }, 'Remove team')),
        h('div', { class: 'fields' },
          field('Role', selectInput(ROLE_OPTIONS, top(t.roles), {
            disabled: readOnly, onChange: (v) => { t.roles = v ? [v] : []; drawUsers(); changed(); },
          })),
          field('Members', linesInput({
            value: t.members || [], rows: 3, readOnly, placeholder: 'ana@acme.test',
            onChange: (v) => { t.members = v; changed(); },
          }), { hint: 'One email per line.' }),
          field('Repositories', linesInput({
            value: t.repos || [], rows: 3, readOnly, placeholder: 'github/acme/api',
            onChange: (v) => { if (v.length) t.repos = v; else delete t.repos; changed(); },
          }), { hint: 'One forge/owner/name per line. Their sessions count against the team’s limits; the role holds everywhere.' })));
    }), names.length === 0 && h('p', { class: 'panel__body faint' }, 'No teams. A team gives the same role to several people at once.'));
  }
  drawUsers();
  drawTeams();

  let email = '';
  let role = 'viewer';
  const emailInput = textInput({ type: 'email', placeholder: 'person@example.com', 'aria-label': 'Email of the person to add', onChange: (v) => { email = v.trim(); } });
  const addUser = () => {
    if (!/^[^@\s]+@[^@\s]+$/.test(email)) { emailInput.focus(); return; }
    content.users[email] = [role];
    emailInput.value = '';
    email = '';
    drawUsers();
    changed();
  };
  let team = '';
  const teamInput = textInput({ placeholder: 'team name', 'aria-label': 'Name of the team to add', onChange: (v) => { team = v.trim(); } });
  const addTeam = () => {
    if (!team || content.teams?.[team]) { teamInput.focus(); return; }
    content.teams = { ...(content.teams || {}), [team]: { members: [], roles: ['viewer'] } };
    teamInput.value = '';
    team = '';
    drawTeams();
    changed();
  };

  const node = h('div', { class: 'formgrid' },
    panel('What each role can do', null, h('dl', { class: 'kv' }, ROLES.map((r) => [h('dt', { class: 'mono' }, r), h('dd', null, ROLE_HELP[r])]))),
    panel('People', { meta: can('admin') ? 'everyone with a role, and everyone who has signed in' : 'everyone with a role', flush: true },
      h('div', { class: 'tablewrap' }, h('table', { class: 'table' },
        h('caption', { class: 'vh' }, 'People and their roles'),
        h('thead', null, h('tr', null,
          h('th', { scope: 'col' }, 'Email'), h('th', { scope: 'col' }, 'Role'), h('th', { scope: 'col' }, 'Through teams'), h('th', { scope: 'col' }, 'Last seen'))),
        usersBody)),
      !readOnly && h('div', { class: 'panel__body' }, h('div', { class: 'listedit__row' },
        emailInput,
        selectInput(ROLES, role, { class: 'select rolesel', 'aria-label': 'Role of the person to add', onChange: (v) => { role = v; } }),
        h('button', { class: 'btn', type: 'button', on: { click: addUser } }, 'Add person')))),
    panel('Teams', { flush: true }, teamsBox,
      !readOnly && h('div', { class: 'panel__body' }, h('div', { class: 'listedit__row' },
        teamInput, h('button', { class: 'btn', type: 'button', on: { click: addTeam } }, 'Add team')))),
    h('p', { class: 'field__hint' }, 'Everyone who signs in can browse as a viewer; a role here adds to that. The server refuses a change that would leave no admin.'));

  return { node, value: () => content };
}
