// Limits: what each team, repository, skill and person may spend, and how
// many of their sessions (or of one trigger's) run at once.

import { h, set } from '../dom.js';
import { api } from '../api.js';
import { enabledRepoIds, orgSkills } from '../state.js';
import { panel } from '../components/bits.js';
import { field, numberInput, selectInput, textInput } from '../components/form.js';

export const meta = {
  object: 'settings/limits',
  title: 'Limits',
  intro: 'Bound what each team, repository, skill and person may spend and how many of their sessions run at once, next to the install-wide budgets. A session counts against its repository, the repository’s team, the person who asked for it and the install; a skill’s model calls count against the skill.',
};

// The key of settings/limits people that applies to everyone without an
// entry of their own (config.PeopleDefault).
const DEFAULT = 'default';

// The request kinds a cap can name (config.TriggerKinds).
const TRIGGERS = ['mention', 'issue_opened', 'pr_opened', 'pr_updated', 'check_failed', 'schedule', 'manual', 'chat',
  'skill_test', 'eval', 'feedback', 'improve', 'alert', 'campaign',
  'branch_red', 'curate'];

export async function load() {
  const [rbac, repos, skills] = await Promise.all([
    api.get('/config/object', { object: 'rbac' }).then((r) => r.revision.content || {}).catch(() => ({})),
    enabledRepoIds().catch(() => []),
    orgSkills().then((list) => list.map((s) => s.name)).catch(() => []),
  ]);
  return { teams: rbac.teams || {}, repos, skills };
}

export function form(content, { readOnly, changed, extra }) {
  content.teams = content.teams || {};
  content.repos = content.repos || {};
  content.triggers = content.triggers || {};
  content.skills = content.skills || {};
  content.people = content.people || {};
  const teamsBox = h('div', { class: 'panel__body panel__body--flush' });
  const reposBox = h('div', { class: 'panel__body panel__body--flush' });
  const skillsBox = h('div', { class: 'panel__body panel__body--flush' });
  const peopleBox = h('div', { class: 'panel__body panel__body--flush' });
  const triggersBox = h('div', { class: 'panel__body panel__body--flush' });

  // One number of a limit; empty or 0 removes it.
  const num = (obj, key, { money, label }) => numberInput({
    value: obj[key] || undefined, min: 0, step: money ? 'any' : 1, readOnly, placeholder: money ? 'no limit' : 'no cap',
    'aria-label': label,
    onChange: (v) => {
      if (v) obj[key] = money ? v : Math.round(v); else delete obj[key];
      changed();
    },
  });

  const remove = (map, name, redraw) => !readOnly && h('button', {
    class: 'btn btn--quiet btn--small', type: 'button',
    on: { click: () => { delete map[name]; redraw(); changed(); } },
  }, 'Remove');

  // The fields of one limit. A skill has no cap on running sessions: a
  // session's skill is often not known until the orchestrator delegates.
  function limitFields(kind, name, l, { running = true } = {}) {
    return h('div', { class: 'fields fields--tight' },
      field('Per day', num(l, 'per_day_usd', { money: true, label: `${kind} ${name}: per day` }), { hint: 'USD, last 24 hours.' }),
      field('Per month', num(l, 'per_month_usd', { money: true, label: `${kind} ${name}: per month` }), { hint: 'USD, calendar month (UTC).' }),
      running && field('Running at once', num(l, 'max_running', { label: `${kind} ${name}: running at once` }), { hint: 'Sessions.' }));
  }

  function limitBlock(kind, name, map, redraw, note, opts) {
    const l = map[name];
    return h('div', { class: 'tier', role: 'group', 'aria-label': `${kind} ${name}` },
      h('div', { class: 'tier__head' }, h('span', { class: `tier__name${kind === 'Team' ? '' : ' mono'}` }, name),
        note && h('span', { class: 'faint' }, note), remove(map, name, redraw)),
      limitFields(kind, name, l, opts));
  }

  function drawTeams() {
    const names = Object.keys(content.teams).sort();
    set(teamsBox, ...names.map((name) => {
      const owned = extra.teams[name]?.repos || [];
      const note = !extra.teams[name] ? 'not a team in Access: applies to nothing'
        : owned.length ? `owns ${owned.join(', ')}` : 'owns no repository yet: applies to nothing';
      return limitBlock('Team', name, content.teams, drawTeams, note);
    }), names.length === 0 && h('p', { class: 'panel__body faint' }, 'No team has limits.'));
  }
  function drawRepos() {
    const ids = Object.keys(content.repos).sort();
    set(reposBox, ...ids.map((id) => {
      const team = Object.entries(extra.teams).find(([, t]) => (t.repos || []).includes(id))?.[0];
      return limitBlock('Repository', id, content.repos, drawRepos, team ? `team ${team}` : 'no team');
    }), ids.length === 0 && h('p', { class: 'panel__body faint' }, 'No repository has limits of its own.'));
  }
  function drawSkills() {
    const names = Object.keys(content.skills).sort();
    set(skillsBox, ...names.map((name) => limitBlock('Skill', name, content.skills, drawSkills,
      extra.skills.includes(name) ? '' : 'not a skill of the org: it may be a repository’s own', { running: false })),
    names.length === 0 && h('p', { class: 'panel__body faint' }, 'No skill has limits.'));
  }
  function drawPeople() {
    // Everyone else: people.default, kept only while one of its fields is
    // set, so that emptying them removes it.
    const def = { ...(content.people[DEFAULT] || {}) };
    const keepDefault = () => {
      if (Object.keys(def).length) content.people[DEFAULT] = def; else delete content.people[DEFAULT];
    };
    const defNum = (key, { money, label }) => numberInput({
      value: def[key] || undefined, min: 0, step: money ? 'any' : 1, readOnly, placeholder: money ? 'no limit' : 'no cap',
      'aria-label': label,
      onChange: (v) => {
        if (v) def[key] = money ? v : Math.round(v); else delete def[key];
        keepDefault();
        changed();
      },
    });
    const everyone = h('div', { class: 'tier', role: 'group', 'aria-label': 'Everyone else' },
      h('div', { class: 'tier__head' }, h('span', { class: 'tier__name' }, 'Everyone else'),
        h('span', { class: 'faint' }, 'people.default: each person without an entry below')),
      h('div', { class: 'fields fields--tight' },
        field('Per day', defNum('per_day_usd', { money: true, label: 'Everyone else: per day' }), { hint: 'USD, last 24 hours, per person.' }),
        field('Per month', defNum('per_month_usd', { money: true, label: 'Everyone else: per month' }), { hint: 'USD, calendar month (UTC), per person.' }),
        field('Running at once', defNum('max_running', { label: 'Everyone else: running at once' }), { hint: 'Sessions, per person.' })));
    const keys = Object.keys(content.people).filter((k) => k !== DEFAULT).sort();
    set(peopleBox, everyone, ...keys.map((key) => limitBlock('Person', key, content.people, drawPeople,
      Object.values(content.people[key]).some((v) => v > 0) ? '' : 'no limit: exempt from Everyone else')));
  }
  function drawTriggers() {
    const kinds = Object.keys(content.triggers).sort();
    set(triggersBox, ...kinds.map((kind) => {
      const t = content.triggers[kind];
      return h('div', { class: 'tier', role: 'group', 'aria-label': `Trigger ${kind}` },
        h('div', { class: 'tier__head' }, h('span', { class: 'tier__name mono' }, kind), remove(content.triggers, kind, drawTriggers)),
        h('div', { class: 'fields fields--tight' },
          field('Running at once', numberInput({
            value: t.max_running || undefined, min: 1, step: 1, readOnly, 'aria-label': `Trigger ${kind}: running at once`,
            onChange: (v) => { t.max_running = v ? Math.max(1, Math.round(v)) : 1; changed(); },
          }), { hint: 'Sessions of this trigger.' })));
    }), kinds.length === 0 && h('p', { class: 'panel__body faint' }, 'No trigger is capped.'));
  }
  drawTeams();
  drawRepos();
  drawSkills();
  drawPeople();
  drawTriggers();

  // An "add" row: a select of what has no entry yet, and a button.
  function adder(options, label, onAdd) {
    let pick = '';
    const sel = selectInput([{ value: '', label }, ...options], '', { 'aria-label': label, onChange: (v) => { pick = v; } });
    return h('div', { class: 'panel__body' }, h('div', { class: 'listedit__row' }, sel,
      h('button', { class: 'btn', type: 'button', on: { click: () => { if (pick) { onAdd(pick); pick = ''; sel.value = ''; } } } }, 'Add')));
  }
  const freeTeams = () => Object.keys(extra.teams).filter((n) => !content.teams[n]).sort();
  const freeRepos = () => extra.repos.filter((id) => !content.repos[id]);
  const freeTriggers = () => TRIGGERS.filter((k) => !content.triggers[k]);
  const freeSkills = () => extra.skills.filter((n) => !content.skills[n]).sort();

  // People are added by key: an email or <surface>:<id>, written as kōjō
  // records them (lower case). The server checks the form.
  function personAdder() {
    let key = '';
    const note = h('p', { class: 'field__hint', role: 'status' });
    const input = textInput({ mono: true, placeholder: 'alice@example.com or github:alice', 'aria-label': 'Person', onChange: (v) => { key = v; } });
    const add = () => {
      const k = key.trim().toLowerCase();
      if (!k) return;
      if (k === DEFAULT) { note.textContent = 'Everyone else is set above.'; return; }
      if (content.people[k]) { note.textContent = `${k} has an entry already.`; return; }
      content.people[k] = {};
      key = '';
      input.value = '';
      note.textContent = '';
      drawPeople();
      changed();
    };
    input.addEventListener('keydown', (e) => { if (e.key === 'Enter') { e.preventDefault(); add(); } });
    return h('div', { class: 'panel__body' }, h('div', { class: 'listedit__row' }, input,
      h('button', { class: 'btn', type: 'button', on: { click: add } }, 'Add')), note);
  }

  const teamsPanel = h('div');
  const reposPanel = h('div');
  const skillsPanel = h('div');
  const peoplePanel = h('div');
  const triggersPanel = h('div');
  // Redraw the panels with their add rows, so a select never offers an
  // entry that already exists.
  function draw() {
    set(teamsPanel, panel('Teams', { meta: 'a team’s spend and sessions are those of the repositories it owns', flush: true }, teamsBox,
      !readOnly && adder(freeTeams(), 'Choose a team', (n) => { content.teams[n] = {}; drawTeams(); draw(); changed(); }),
      Object.keys(extra.teams).length === 0 && h('p', { class: 'panel__body field__hint' },
        'Teams are defined under ', h('a', { href: '/settings/access' }, 'Access'), ', where each team lists the repositories it owns.')));
    set(reposPanel, panel('Repositories', { meta: 'limits of one repository, within its team’s', flush: true }, reposBox,
      !readOnly && adder(freeRepos(), 'Choose a repository', (id) => { content.repos[id] = {}; drawRepos(); draw(); changed(); })));
    set(skillsPanel, panel('Skills', { meta: 'spend of a skill’s subagent, judge and plan calls; dry runs and self-improvement do not count', flush: true }, skillsBox,
      !readOnly && adder(freeSkills(), 'Choose a skill', (n) => { content.skills[n] = {}; drawSkills(); draw(); changed(); })));
    set(peoplePanel, panel('People', { meta: 'the person who asked for a session: a mention, a chat message, a run, a campaign', flush: true }, peopleBox,
      !readOnly && personAdder(),
      h('p', { class: 'panel__body field__hint' },
        'An entry replaces Everyone else for that person. A field left empty is no limit, so an entry with no fields exempts them.')));
    set(triggersPanel, panel('Triggers', { meta: 'so that, for example, evals cannot take every worker', flush: true }, triggersBox,
      !readOnly && adder(freeTriggers(), 'Choose a trigger', (k) => { content.triggers[k] = { max_running: 1 }; drawTriggers(); draw(); changed(); })));
  }
  draw();

  const node = h('div', { class: 'formgrid' }, teamsPanel, reposPanel, skillsPanel, peoplePanel, triggersPanel,
    h('p', { class: 'field__hint' },
      'A spent limit keeps sessions that have not started in the queue and stops running ones at their next model call; a skill over its limit stops only its own subagent, and the session goes on without it. A session over a cap on running sessions stays queued, in its place, until one of them ends. Limits apply as soon as they are saved, to running sessions too. The install-wide budgets are under ',
      h('a', { href: '/settings/models' }, 'Models & budgets'), '.'));

  // Empty maps are left out, as the API writes them; an entry with no limit
  // stays (a person's exempts them from people.default).
  const value = () => {
    const out = {};
    for (const key of ['teams', 'repos', 'skills', 'people', 'triggers']) {
      if (Object.keys(content[key]).length) out[key] = content[key];
    }
    return out;
  };
  return { node, value };
}
