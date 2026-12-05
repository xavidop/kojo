// Repositories: which ones the factory works on, and how far it goes in each.

import { h, set } from '../dom.js';
import { api } from '../api.js';
import { app, repos as loadRepos, orgSkills, can, forget } from '../state.js';
import { tag } from '../components/bits.js';
import { banner, emptyState } from '../components/states.js';
import { confirmDialog } from '../components/dialog.js';
import { toastError } from '../components/toast.js';
import { proposalToast } from '../components/factory.js';
import { checkbox, checklist, field, numberInput, textInput } from '../components/form.js';

export const meta = {
  object: 'repos',
  title: 'Repositories',
  intro: 'Which repositories the factory works on, which skills each may use, and what it does on its own when something happens there.',
};

// An event's skills: a name, or a list of names.
const skillsOf = (v) => (Array.isArray(v) ? v : v ? [v] : []);

const EVENTS = [
  ['issue_opened', 'An issue is opened'],
  ['pr_opened', 'A pull request is opened'],
  ['pr_updated', 'A pull request is updated'],
  ['check_failed', 'A check fails'],
];

export async function load() {
  forget('repos'); // the forge's list may have changed since the last look
  // An admin also sees which repositories keep their settings in .factory/.
  const [forge, skills] = await Promise.all([can('admin') ? api.get('/repos', { factory: 1 }) : loadRepos(), orgSkills().catch(() => [])]);
  return { forge, skills: skills.map((s) => s.name) };
}

export function form(content, { readOnly, changed, extra }) {
  const entries = content.repos || {};
  const known = new Map((extra.forge.repos || []).map((r) => [r.id, r]));
  const isAdmin = can('admin');
  const list = h('div', { class: 'panel__body panel__body--flush' });
  const ids = () => [...new Set([...known.keys(), ...Object.keys(entries)])].sort();
  const open = new Set(); // repositories whose settings are unfolded
  const moved = new Map(); // repository → the pull request a move opened here
  // The repositories another one can be linked to: the other enabled ones.
  // A link to one that is not enabled stays listed, marked, so it can be removed.
  const linkable = (self) => Object.keys(entries).filter((other) => other !== self && entries[other]?.enabled).sort()
    .map((other) => ({ value: other, label: other, hint: known.get(other)?.private ? 'private' : undefined }));
  // "Not listed" only means something for a forge that is configured and answered.
  const forgeAnswered = (id) => (app.me?.forges || []).includes(id.split('/')[0]) && !(extra.forge.problems || {})[id.split('/')[0]];

  function block(id) {
    const info = known.get(id) || {};
    const entry = entries[id];
    const el = h('div', { class: 'repo' });
    const redraw = (focus, edited = true) => {
      const next = block(id);
      el.replaceWith(next);
      if (focus) next.querySelector(focus)?.focus();
      if (edited) changed();
    };
    // The head summarises the settings, so a folded repository still says what it does.
    const tags = h('span', { class: 'tags' });
    const drawTags = () => {
      const events = Object.keys(entry?.auto || {}).length;
      const limited = (entry?.skills || []).length;
      const linked = (entry?.linked || []).length;
      set(tags,
        entry?.enabled ? tag('enabled', 'ok') : tag(entry ? 'disabled' : 'not set up', 'line'),
        info.private && tag('private', 'line'),
        entry && !info.reachable && forgeAnswered(id) && tag('the forge does not list it', 'warn'),
        entry?.allow_auto_merge && tag('auto-merge allowed', 'warn'),
        entry?.enabled && events > 0 && tag(`acts on ${events} event${events === 1 ? '' : 's'}`, 'line'),
        entry?.enabled && limited > 0 && tag(`limited to ${limited} skill${limited === 1 ? '' : 's'}`, 'line'),
        entry?.enabled && linked > 0 && tag(`linked to ${linked} other${linked === 1 ? '' : 's'}`, 'line'),
        entry?.enabled && entry?.follow_up?.checks && tag('follows up failed checks', 'line'),
        entry?.enabled && entry?.follow_up?.default_branch && tag('fixes a red default branch', 'line'),
        info.factory?.merge_policy_key && tag('merge policy in .factory/', 'line'),
        moved.has(id) && tag(`move to .factory/: pull request #${moved.get(id).number}`, 'line'));
    };
    drawTags();
    const auto = entry?.auto || {};

    el.append(h('div', { class: 'repo__head' },
      h('label', { class: 'check' },
        h('input', {
          type: 'checkbox', checked: !!entry?.enabled, disabled: readOnly, 'aria-label': `Enable ${id}`,
          on: {
            change: (e) => {
              if (entry) entry.enabled = e.target.checked; else entries[id] = { enabled: e.target.checked };
              if (e.target.checked) open.add(id); // a newly enabled repository shows what can be set
              redraw('input[type="checkbox"]');
            },
          },
        })),
      info.url ? h('a', { class: 'repo__name', href: safe(info.url), target: '_blank', rel: 'noopener noreferrer' }, id) : h('span', { class: 'repo__name' }, id),
      tags,
      entry?.enabled && h('button', {
        class: 'btn btn--quiet btn--small repo__toggle', type: 'button', 'aria-expanded': String(open.has(id)),
        on: { click: () => { if (open.has(id)) open.delete(id); else open.add(id); redraw('.repo__toggle', false); } },
      }, open.has(id) ? 'Hide settings' : readOnly ? 'Show settings' : 'Configure'),
      entry && !entry.enabled && !readOnly && h('button', {
        class: 'btn btn--quiet btn--small', type: 'button',
        on: { click: () => { delete entries[id]; if (known.has(id)) redraw(); else { el.remove(); changed(); } } },
      }, 'Forget settings'),
      isAdmin && entry && info.factory?.movable && !moved.has(id) && h('button', {
        class: 'btn btn--quiet btn--small', type: 'button',
        on: { click: () => moveToRepository(id, () => redraw(null, false)) },
      }, 'Move to the repository')));

    if (entry?.enabled && open.has(id)) {
      el.append(h('div', { class: 'repo__body' },
        h('fieldset', null,
          h('legend', null, 'Act without being mentioned'),
          // One line per event, naming its skills; the checklist opens
          // under it, so four lists of every skill do not fill the page.
          h('div', { class: 'repo__events' }, EVENTS.map(([ev, label]) => {
            const chosen = h('span', { class: 'repo__chosen' });
            const show = (list) => set(chosen, list.length ? h('span', { class: 'mono' }, list.join(', ')) : h('span', { class: 'faint' }, 'Do nothing'));
            show(skillsOf(auto[ev]));
            return h('details', { class: 'repo__event' },
              h('summary', null, h('span', { class: 'repo__evlabel' }, label), chosen),
              checklist(label, extra.skills.map((s) => ({ value: s, label: s })), skillsOf(auto[ev]), {
                disabled: readOnly, grid: 'hostgrid',
                onChange: (ticked) => {
                  // The list keeps its order (a follow-up runs the first skill
                  // of check_failed); a newly ticked skill goes last. One
                  // skill is saved as a name, as before lists existed.
                  const next = { ...(entry.auto || {}) };
                  const prev = skillsOf(next[ev]).filter((s) => ticked.includes(s));
                  const list = prev.concat(ticked.filter((s) => !prev.includes(s)));
                  if (list.length === 1) next[ev] = list[0];
                  else if (list.length) next[ev] = list;
                  else delete next[ev];
                  if (Object.keys(next).length) entry.auto = next; else delete entry.auto;
                  show(list);
                  drawTags();
                  changed();
                },
              }));
          })),
          h('p', { class: 'field__hint' }, 'Each ticked skill starts its own session. With nothing ticked anywhere, kōjō only acts in this repository when someone mentions it.')),
        checklist('Limit to these skills', extra.skills.map((s) => ({ value: s, label: s })), entry.skills || [], {
          disabled: readOnly, grid: 'hostgrid',
          onChange: (v) => { if (v.length) entry.skills = v; else delete entry.skills; drawTags(); changed(); },
        }),
        h('p', { class: 'field__hint' }, 'Nothing ticked means every skill is available.'),
        checklist('Linked repositories', linkable(id), entry.linked || [], {
          disabled: readOnly, grid: 'hostgrid',
          onChange: (v) => { if (v.length) entry.linked = v; else delete entry.linked; drawTags(); changed(); },
        }),
        h('p', { class: 'field__hint' },
          'Other repositories of the same product. Every session here clones them next to this one at .kojo/linked/<name>, may change the ones the requester may change, and opens one pull request per repository that changed. Only enabled repositories can be linked; one that is disabled later is left out.'),
        checkbox('Allow auto-merge', !!entry.allow_auto_merge, {
          disabled: readOnly || !isAdmin,
          hint: isAdmin
            ? 'Lets the auto_merge policy merge low-risk changes here once required checks are green. Without it, that policy asks first.'
            : 'Only an admin can change this.',
          onChange: (v) => { if (v) entry.allow_auto_merge = true; else delete entry.allow_auto_merge; drawTags(); changed(); },
        }),
        followUp(entry, drawTags)));
    }
    return el;
  }

  // moveToRepository opens the pull request that creates the repository's
  // .factory/ files from its merge policy and schedules.
  async function moveToRepository(id, done) {
    const ok = await confirmDialog({
      title: `Move the settings of ${id} to the repository?`,
      message: 'Open a pull request that creates .factory/ files from this repository’s merge policy and schedules? Later edits here then open pull requests.',
      confirmLabel: 'Open pull request',
    });
    if (!ok) return;
    try {
      const r = await api.post(`/repos/${id.split('/').map(encodeURIComponent).join('/')}/factory`);
      proposalToast(r);
      if (r?.pull_request) moved.set(id, r.pull_request);
      done();
    } catch (err) { toastError(err); }
  }

  // follow_up: how kōjō continues pull requests and fixes failed checks
  // here. An empty setting is left out of the object.
  function followUp(entry, drawTags) {
    const fu = { ...(entry.follow_up || {}) };
    const save = () => {
      if (!fu.checks) delete fu.checks;
      if (!fu.max_rounds) delete fu.max_rounds;
      if (!fu.default_branch) delete fu.default_branch;
      if (!fu.label) delete fu.label;
      if (Object.keys(fu).length) entry.follow_up = { ...fu }; else delete entry.follow_up;
      drawTags();
      changed();
    };
    return h('fieldset', null,
      h('legend', null, 'Follow-ups and failed checks'),
      h('p', { class: 'field__hint' }, 'A mention on a pull request kōjō opened adds commits to it instead of opening another one.'),
      checkbox('Follow up on a failed check', !!fu.checks, {
        disabled: readOnly,
        hint: 'A failed check on one of kōjō’s open pull requests, or on a person’s pull request that has the label below, starts a follow-up. On kōjō’s it has the trust of whoever asked for the pull request; on a person’s, that of whoever added the label, while they still have it.',
        onChange: (v) => { fu.checks = v; save(); },
      }),
      field('Rounds per pull request', numberInput({
        value: fu.max_rounds, min: 1, max: 20, step: 1, placeholder: '3', disabled: readOnly,
        onChange: (v) => { fu.max_rounds = v; save(); },
      }), { hint: 'Follow-ups one pull request gets, counted across sessions. Empty means 3; at most 20.' }),
      field('Label that lets kōjō commit to a person’s pull request', textInput({
        value: fu.label || '', mono: true, placeholder: 'kojo:commit', disabled: readOnly,
        onChange: (v) => { fu.label = v.trim(); save(); },
      }), { hint: 'A mention by the pull request’s author always commits to its branch. With this label, added by someone with the trigger permission, anyone’s mention does too. Empty means kojo:commit.' }),
      checkbox('Fix a red default branch', !!fu.default_branch, {
        disabled: readOnly,
        hint: 'A failed check on the head of the default branch queues one session that opens a draft pull request with a fix. Nobody asked for it, so kōjō never marks it ready or merges it.',
        onChange: (v) => { fu.default_branch = v; save(); },
      }));
  }

  const draw = () => {
    const all = ids();
    set(list, ...(all.length ? all.map(block)
      : [emptyState('No repositories yet', 'Install the kōjō forge app on a repository, or add one by name below.')]));
  };
  draw();

  let adding = '';
  const addError = h('p', { class: 'field__error', role: 'alert', hidden: true });
  const addInput = textInput({ mono: true, placeholder: 'github/acme/api', 'aria-label': 'Repository to add, as forge/owner/name', onChange: (v) => { adding = v.trim(); } });
  const add = () => {
    addError.hidden = true;
    if (adding.split('/').filter(Boolean).length < 3) {
      addError.textContent = 'Write it as forge/owner/name, for example github/acme/api.';
      addError.hidden = false;
      return;
    }
    if (!entries[adding]) entries[adding] = { enabled: true };
    addInput.value = '';
    adding = '';
    draw();
    changed();
  };
  addInput.addEventListener('keydown', (e) => { if (e.key === 'Enter') { e.preventDefault(); add(); } });

  const problems = Object.entries(extra.forge.problems || {});
  const node = h('div', { class: 'formgrid' },
    problems.length > 0 && banner('warn', 'A forge did not answer', h('ul', null,
      problems.map(([forgeName, why]) => h('li', null, h('span', { class: 'mono' }, forgeName), ': ', String(why))))),
    h('section', { class: 'panel' },
      h('div', { class: 'panel__head' }, h('h2', { class: 'panel__title' }, 'Repositories'),
        h('span', { class: 'panel__meta' }, 'configured here, plus the ones the forge app can reach')),
      list),
    !readOnly && h('div', { class: 'panel' }, h('div', { class: 'panel__body' },
      h('div', { class: 'field' },
        h('span', { class: 'field__label' }, 'Add a repository by name'),
        h('div', { class: 'listedit__row' }, addInput, h('button', { class: 'btn', type: 'button', on: { click: add } }, 'Add')),
        addError,
        h('span', { class: 'field__hint' }, 'For a repository the forge has not listed yet. Doctor flags enabled repositories without branch protection.')))));

  return { node, value: () => ({ repos: entries }) };
}

function safe(url) {
  try {
    const u = new URL(url);
    return u.protocol === 'https:' || u.protocol === 'http:' ? u.href : '#';
  } catch { return '#'; }
}
