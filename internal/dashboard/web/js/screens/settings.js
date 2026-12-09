// Settings: one page per runtime config object. This module is the frame they
// share (load, role, scope, save, history and rollback); the form of each
// object lives in js/settings/.

import { h, set } from '../dom.js';
import { api } from '../api.js';
import { navigate, setLeaveGuard } from '../router.js';
import { can, enabledRepoIds, forget, ROLE_HELP } from '../state.js';
import { page, tag } from '../components/bits.js';
import { banner, loader } from '../components/states.js';
import { field, selectInput, textInput } from '../components/form.js';
import { toast } from '../components/toast.js';
import { history } from '../components/history.js';
import { gitBanner, proposalToast } from '../components/factory.js';
import { stableJson } from '../components/json.js';
import { readObject } from '../settings/object.js';
import notFound from './notfound.js';

const PAGES = {
  repos: () => import('../settings/repos.js'),
  models: () => import('../settings/models.js'),
  limits: () => import('../settings/limits.js'),
  'merge-policy': () => import('../settings/mergepolicy.js'),
  egress: () => import('../settings/egress.js'),
  activation: () => import('../settings/activation.js'),
  'skills-source': () => import('../settings/skillssource.js'),
  access: () => import('../settings/access.js'),
  memory: () => import('../settings/memory.js'),
  'self-improvement': () => import('../settings/improvement.js'),
  knowledge: () => import('../settings/knowledge.js'),
  plan: () => import('../settings/plan.js'),
  reports: () => import('../settings/reports.js'),
  agents: () => import('../settings/agents.js'),
  mcp: () => import('../settings/mcp.js'),
};

export default function settings({ params, query }) {
  const slug = params.page || 'repos';
  if (!PAGES[slug]) return notFound();

  const scope = query.get('scope') || 'org';
  const selectedRev = query.get('rev');
  const heading = h('h1', { class: 'page__title' }, 'Settings');
  const intro = h('p', { class: 'page__sub' });

  const body = loader(async () => {
    const mod = await PAGES[slug]();
    const meta = mod.meta;
    const { current, inherited } = await readObject(scope, meta);
    const extra = mod.load ? await mod.load(scope) : null;
    return { mod, meta, current, inherited, extra };
  }, ({ mod, meta, current, inherited, extra }) => {
    heading.textContent = meta.title;
    document.title = `${meta.title} | kōjō`;
    intro.textContent = meta.intro;
    return frame({ mod, meta, current, inherited, extra, scope, slug, selectedRev, refresh: () => body.refresh() });
  });

  return h('div', { class: 'page' },
    h('header', { class: 'page__head' }, h('div', { class: 'page__titles' },
      h('div', { class: 'crumbs' }, 'Settings'), heading, intro)),
    body);
}

function frame({ mod, meta, current, inherited, extra, scope, slug, selectedRev, refresh }) {
  const role = current.role;
  const editable = can(role);
  // A repository's setting kept in .factory/ is saved as a pull request; a
  // form starts from kōjō's open pull request on it, so edits build up.
  const gitManaged = !inherited && !!current.git_managed;
  const pending = gitManaged ? current.pending || null : null;
  // A repository that keeps the setting in .factory/ but has no revision
  // yet starts from what its file holds, and an object nobody saved yet
  // from nothing: there is no change to save until something is entered.
  const original = pending?.content ?? current.revision?.content ?? current.file ?? (current.absent ? {} : undefined);
  let message = '';

  const status = h('span', { class: 'faint', role: 'status' });
  const save = h('button', { class: 'btn btn--primary', type: 'submit', disabled: true },
    gitManaged ? 'Open pull request' : inherited ? 'Save as an override' : 'Save changes');
  const problem = h('div');

  let form = null;
  let touched = false;
  // An inherited value can always be saved: that is how an override starts.
  // Not so for an object the repository's value is added to the
  // organisation's of (meta.merged): its form starts empty, and saving it
  // empty would write an override that says nothing.
  const isDirty = () => (inherited && meta.merged ? stableJson(form.value()) !== stableJson({})
    : inherited || stableJson(form.value()) !== stableJson(original));
  const update = () => {
    const dirty = isDirty();
    save.disabled = !editable || !dirty;
    status.textContent = !editable ? '' : dirty ? (inherited ? 'Not saved for this repository yet' : 'Unsaved changes') : 'No changes';
  };
  // Forms call this after every edit.
  const changed = () => {
    if (!form) return;
    touched = true;
    update();
  };
  form = mod.form(structuredClone(original), { readOnly: !editable, changed, extra, scope, inherited, gitManaged });
  update();
  setLeaveGuard(() => !editable || !touched || !isDirty() || window.confirm('This page has unsaved changes. Leave and discard them?'));

  const scopeSelect = meta.scoped && h('span');
  if (meta.scoped) {
    enabledRepoIds().then((ids) => {
      const current2 = scope === 'org' ? '' : scope.replace(/^repo:/, '');
      scopeSelect.replaceWith(h('div', { class: 'filters filters--wide' }, field('Applies to', selectInput(
        [{ value: '', label: meta.ownPerScope ? 'The organisation' : 'The organisation (default for every repository)' }, ...ids], current2,
        { onChange: (v) => navigate(`/settings/${slug}${v ? `?scope=${encodeURIComponent(`repo:${v}`)}` : ''}`) }),
      { hint: meta.ownPerScope ? 'Each scope has its own value: the organisation’s covers the organisation’s skills only.'
        : 'A repository can override the organisation’s value.' })));
    }).catch(() => scopeSelect.remove());
  }

  const el = h('form', {
    class: 'settings__form', novalidate: true,
    on: {
      submit: async (e) => {
        e.preventDefault();
        set(problem);
        // The browser's own validation is off (novalidate), so a form
        // says what it will not save.
        const bad = form.check?.();
        if (bad) {
          set(problem, banner('error', 'Not saved', h('p', null, bad)));
          return;
        }
        save.disabled = true;
        try {
          const r = await api.put('/config/object', { content: form.value(), message: message.trim() }, { query: { scope, object: meta.object } });
          forget('repos');
          forget('skills');
          if (!proposalToast(r)) {
            toast(r.changed ? 'Saved. New sessions use it from now on.'
              : gitManaged ? 'Nothing changed: the file already holds this.' : 'Nothing changed: the content is the same as the active revision.');
          }
          setLeaveGuard(null);
          refresh();
        } catch (err) {
          set(problem, banner('error', err.forbidden ? 'Your role cannot change this' : 'Not saved', h('p', null, err.message)));
          update();
        }
      },
    },
  },
  h('p', { class: 'muted' },
    tag(`${role} role`, editable ? 'line' : 'warn'), ' ',
    editable ? `Changing this needs the ${role} role, which you have.`
      : `Read-only for you: changing this needs the ${role} role (${ROLE_HELP[role].toLowerCase()}).`),
  // meta.inheritedNote: [title, text] for an object a repository inherits
  // in a way of its own (settings/knowledge: key by key, some keys not at all).
  inherited && (meta.inheritedNote ? banner('', meta.inheritedNote[0], h('p', null, meta.inheritedNote[1]))
    : meta.ownPerScope
    ? banner('', 'This repository has no value of its own',
      h('p', null, 'It does not inherit the organisation’s: what you see is the default. Saving here creates this repository’s value.'))
    : meta.merged ? banner('', 'This repository has no entries of its own',
      h('p', null, 'The organisation’s entries apply here. What you add here is added to them, and an entry of the same name replaces the organisation’s.'))
    : banner('', 'This repository uses the organisation’s value',
      h('p', null, 'What you see is the organisation’s setting. Saving here creates an override for this repository only.'))),
  gitManaged && gitBanner(meta.object === 'schedules' ? 'schedules.yaml' : 'factory.yaml', pending),
  form.node,
  problem,
  editable && h('div', { class: 'savebar' },
    textInput({ placeholder: 'What changed and why (shown in the history)', 'aria-label': 'What changed and why', onChange: (v) => { message = v; } }),
    status, save));

  return h('div', null,
    scopeSelect,
    h('div', { class: 'settings' }, el,
      inherited ? h('aside', { class: 'panel history' }, h('div', { class: 'panel__body faint' }, 'No history yet: this repository has no value of its own.'))
        : history({ scope, object: meta.object, canRollback: editable, selected: selectedRev, onRolledBack: refresh })));
}
