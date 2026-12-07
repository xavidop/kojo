// Sessions: the list, its filters, and the Run dialog.

import { h } from '../dom.js';
import { api } from '../api.js';
import { navigate, onLeave } from '../router.js';
import { can, enabledRepoIds, orgSkills, repos } from '../state.js';
import { isActive, page, SESSION_STATUSES, statusText } from '../components/bits.js';
import { emptyState, loader } from '../components/states.js';
import { checkbox, field, numberInput, selectInput, textArea } from '../components/form.js';
import { openDialog } from '../components/dialog.js';
import { sessionsTable } from '../components/sessiontable.js';

const PAGE = 50;
const SURFACES = ['github', 'gitlab', 'forgejo', 'bitbucket', 'slack', 'dashboard', 'cli', 'mcp', 'schedule'];

export default function sessions({ query }) {
  const filter = {
    status: query.get('status') || '', repo: query.get('repo') || '', surface: query.get('surface') || '',
    // An eval run starts several sessions per case; they are hidden unless asked for.
    evals: query.get('evals') || '',
  };
  const before = query.get('before') || '';

  // Changing a filter re-renders the screen; focus goes back to the control
  // that was changed, so filtering by keyboard does not lose its place.
  const go = async (next, changed) => {
    await navigate(hrefFor(next));
    document.querySelector(`.filters [name="${changed}"]`)?.focus();
  };

  const live = h('span', { class: 'live', hidden: true }, h('span', { class: 'blk blk--running', 'aria-hidden': 'true' }), 'Refreshing while sessions are active');
  let timer = null;
  onLeave(() => clearInterval(timer));

  const list = loader(
    () => api.get('/sessions', {
      status: filter.status, repo: filter.repo, surface: filter.surface, before, limit: PAGE,
      ...(filter.evals ? {} : { exclude_trigger: 'eval' }),
    }).then((r) => r.sessions || []),
    (rows) => {
      // Poll only while something on this page can still change.
      const active = rows.some((s) => isActive(s.status));
      live.hidden = !active;
      clearInterval(timer);
      if (active) timer = setInterval(() => { if (!document.hidden) list.refresh(); }, 4000);

      if (rows.length === 0) {
        const filtered = filter.status || filter.repo || filter.surface || before;
        return filtered
          ? emptyState('No sessions match', 'Change the filters, or go back to the latest sessions.',
            h('a', { class: 'btn', href: '/sessions' }, 'Clear filters'))
          : emptyState('No sessions yet', `A session starts when someone mentions kōjō on an issue or pull request, a schedule fires, or you run one here.${filter.evals ? '' : ' Sessions started by evals are hidden.'}`);
      }
      return h('div', null,
        sessionsTable(rows),
        h('div', { class: 'pager' },
          before && h('a', { class: 'btn btn--small', href: hrefFor(filter) }, 'Latest'),
          rows.length === PAGE && h('a', { class: 'btn btn--small', href: hrefFor({ ...filter, before: rows[rows.length - 1].id }) }, 'Older'),
          h('span', { class: 'pager__spacer' }),
          h('span', null, `${rows.length} session${rows.length === 1 ? '' : 's'} on this page`)));
    });

  const repoSelect = h('span');
  repos().then((r) => {
    const ids = (r.repos || []).map((x) => x.id);
    repoSelect.replaceWith(field('Repository', selectInput([{ value: '', label: 'All repositories' }, ...ids], filter.repo, {
      name: 'repo', onChange: (v) => go({ ...filter, repo: v }, 'repo'),
    })));
  }).catch(() => repoSelect.remove());

  const filters = h('form', { class: 'filters', 'aria-label': 'Filter sessions', on: { submit: (e) => e.preventDefault() } },
    field('Status', selectInput([{ value: '', label: 'Any status' }, ...SESSION_STATUSES.map((s) => ({ value: s, label: statusText(s) }))],
      filter.status, { name: 'status', onChange: (v) => go({ ...filter, status: v }, 'status') })),
    repoSelect,
    field('Surface', selectInput([{ value: '', label: 'Any surface' }, ...SURFACES], filter.surface, {
      name: 'surface', onChange: (v) => go({ ...filter, surface: v }, 'surface'),
    })),
    checkbox('Show eval sessions', !!filter.evals, {
      hint: 'Fixture and history evals start several sessions per case.',
      onChange: (v) => go({ ...filter, evals: v ? '1' : '' }, 'evals'),
    }),
    h('div', { class: 'filters__end' }, live));

  return page({
    title: 'Sessions',
    sub: 'Every request the factory handled or is handling. Open one to replay it step by step.',
    actions: can('operator') && h('button', { class: 'btn btn--primary', type: 'button', on: { click: runDialog } }, 'Run a session'),
  }, filters, list);
}

function hrefFor(params) {
  const qs = new URLSearchParams();
  for (const [k, v] of Object.entries(params)) if (v) qs.set(k, v);
  const s = qs.toString();
  return `/sessions${s ? `?${s}` : ''}`;
}

// The engines settings/agents configures for a scope: the org's, and the
// repository's on top of them (a repository's object adds to the org's).
async function configuredEngines(repo) {
  const read = (scope) => api.get('/config/object', { scope, object: 'settings/agents' })
    .then((r) => Object.keys(r.revision?.content?.engines || {})).catch(() => []);
  const scopes = repo ? ['org', `repo:${repo}`] : ['org'];
  return [...new Set((await Promise.all(scopes.map(read))).flat())].sort();
}

async function runDialog() {
  const [repoIds, skills] = await Promise.all([enabledRepoIds().catch(() => []), orgSkills().catch(() => [])]);
  const form = { repo: repoIds[0] || '', skill: '', text: '', number: undefined, is_pr: false, dry_run: false, engine: '' };
  const engines = await configuredEngines(form.repo);
  // Rebuilt when the repository changes, since a repository may configure more.
  const engineHost = h('div', null);
  const drawEngine = (list) => {
    if (form.engine && !list.includes(form.engine)) form.engine = '';
    engineHost.replaceChildren(field('Engine', selectInput([{ value: '', label: 'Default' }, ...list.map((e) => ({ value: e, label: e }))], form.engine, {
      'aria-label': 'Engine', onChange: (v) => { form.engine = v; },
    }), { hint: 'Run every skill of this session on one coding-agent CLI. Default is what Settings, Agents says for each skill.' }));
  };
  drawEngine(engines);

  const body = h('div', null,
    field('Repository', selectInput([...repoIds, { value: '', label: 'No repository' }], form.repo, {
      onChange: async (v) => { form.repo = v; drawEngine(await configuredEngines(v)); },
    }),
      { hint: repoIds.length === 0 ? 'No repository is enabled yet. Enable one under Settings, Repositories.' : 'Only enabled repositories are listed.' }),
    field('Skill', selectInput([{ value: '', label: 'Let the orchestrator choose' }, ...skills.map((s) => s.name)], form.skill, {
      onChange: (v) => { form.skill = v; },
    }), { hint: 'Choosing a skill runs it directly, without the orchestrator deciding.' }),
    field('What should it do?', textArea({
      value: '', rows: 4, placeholder: 'Fix the flaky retry test in internal/queue', onChange: (v) => { form.text = v; },
    }), { hint: 'Required unless a skill is chosen.' }),
    h('div', { class: 'fields' },
      field('Issue or pull request number', numberInput({ value: undefined, min: 1, step: 1, onChange: (v) => { form.number = v; } }),
        { hint: 'Optional.' }),
      h('div', { class: 'field' },
        h('span', { class: 'field__label' }, 'The number is'),
        selectInput([{ value: 'issue', label: 'an issue' }, { value: 'pr', label: 'a pull request' }], 'issue', {
          'aria-label': 'The number is', onChange: (v) => { form.is_pr = v === 'pr'; },
        }))),
    engineHost,
    h('div', { class: 'field' }, checkbox('Dry run', false, {
      hint: 'Nothing is pushed or posted. The diff stays in the session for you to read.',
      onChange: (v) => { form.dry_run = v; },
    })));

  openDialog({
    title: 'Run a session',
    body,
    submitLabel: 'Run session',
    onSubmit: async () => {
      if (!form.text.trim() && !form.skill) throw new Error('Describe the task, or choose a skill to run.');
      const ses = await api.post('/sessions', {
        repo: form.repo, skill: form.skill, text: form.text.trim(),
        number: form.number || 0, is_pr: !!form.number && form.is_pr, dry_run: form.dry_run, engine: form.engine,
      });
      navigate(`/sessions/${encodeURIComponent(ses.id)}`);
    },
  });
}
