// Evals: runs of a skill over its fixtures, and how many the critic accepted.

import { h, set } from '../dom.js';
import { api } from '../api.js';
import { navigate, onLeave } from '../router.js';
import { can, enabledRepoIds, orgSkills } from '../state.js';
import { meter, page } from '../components/bits.js';
import { emptyState, loader } from '../components/states.js';
import { choice, field, numberInput, selectInput, textInput } from '../components/form.js';
import { openDialog } from '../components/dialog.js';
import { toast } from '../components/toast.js';
import { evalInFlight, evalRunView, evalStatusTag, passKind, ranCases } from '../components/evalrun.js';
import { configuredEngines, latest } from '../engines.js';
import { money, percent, relative, shortId } from '../format.js';

export default function evals({ query }) {
  const skill = query.get('skill') || '';
  const open = new Set(query.get('run') ? [query.get('run')] : []);
  let timer = null;
  onLeave(() => clearInterval(timer));

  const list = loader(() => api.get('/evals', { skill, limit: 100 }).then((r) => r.runs || []), (runs) => {
    clearInterval(timer);
    if (runs.some(evalInFlight)) timer = setInterval(() => { if (!document.hidden) list.refresh(); }, 5000);
    if (runs.length === 0) {
      return emptyState(skill ? `No eval runs of ${skill}` : 'No eval runs yet',
        'An eval runs a skill over recorded fixtures, or over issues a repository already fixed. Start one here, from a draft in the Skills studio, or with kojo eval.');
    }
    const tbody = h('tbody');
    const view = (run) => evalRunView(run, { onChange: () => list.refresh() });
    for (const run of runs) {
      // A history eval's rate counts the cases that ran, not the invalid ones.
      const cases = run.history ? ranCases(run) : run.cases || [];
      const passed = run.history ? cases.filter((c) => c.history.state === 'pass').length : cases.filter((c) => c.passed).length;
      const detail = h('tr', { class: 'detail', hidden: !open.has(run.id) }, h('td', { colSpan: 8 }, open.has(run.id) ? view(run) : null));
      const toggle = h('button', {
        class: 'btn btn--quiet btn--small', type: 'button', 'aria-expanded': String(open.has(run.id)),
        on: {
          click: () => {
            const show = detail.hidden;
            if (show) { open.add(run.id); set(detail.firstChild, view(run)); } else open.delete(run.id);
            detail.hidden = !show;
            row.classList.toggle('is-open', show);
            toggle.setAttribute('aria-expanded', String(show));
            toggle.textContent = show ? 'Hide cases' : 'Cases';
          },
        },
      }, open.has(run.id) ? 'Hide cases' : 'Cases');
      const row = h('tr', { class: open.has(run.id) ? 'is-open' : null },
        h('td', { class: 'table__main' },
          h('span', { class: 'table__title mono' }, run.skill),
          h('span', { class: 'table__sub' }, shortId(run.id), run.history ? ` on the history of ${run.history.repo}`
            : run.draft_id ? ' of a draft' : run.revision ? ` of revision ${shortId(run.revision)}` : run.sha ? ` of commit ${String(run.sha).slice(0, 10)}` : '')),
        h('td', null, evalStatusTag(run)),
        h('td', null, cases.length ? meter(run.pass_rate, passKind(run.pass_rate), `${percent(run.pass_rate)} passed`) : null),
        h('td', { class: 'num' }, cases.length ? `${percent(run.pass_rate)} (${passed}/${cases.length})` : '—'),
        h('td', { class: 'num' }, money(run.cost_usd)),
        h('td', null, run.author || '—'),
        h('td', { class: 'nowrap' }, relative(run.started_at)),
        h('td', { class: 'shrink' }, toggle));
      tbody.append(row, detail);
    }
    return h('div', { class: 'tablewrap' }, h('table', { class: 'table' },
      h('caption', { class: 'vh' }, 'Eval runs'),
      h('thead', null, h('tr', null,
        h('th', { scope: 'col' }, 'Skill'), h('th', { scope: 'col' }, 'Status'), h('th', { scope: 'col' }, h('span', { class: 'vh' }, 'Pass rate bar')),
        h('th', { scope: 'col', class: 'num' }, 'Pass rate'), h('th', { scope: 'col', class: 'num' }, 'Cost'),
        h('th', { scope: 'col' }, 'Run by'), h('th', { scope: 'col' }, 'Started'), h('th', { scope: 'col' }, h('span', { class: 'vh' }, 'Details')))),
      tbody));
  });

  const filter = h('span');
  orgSkills().then((skills) => {
    filter.replaceWith(h('div', { class: 'filters' }, field('Skill', selectInput(
      [{ value: '', label: 'All skills' }, ...skills.map((s) => s.name)], skill,
      { onChange: (v) => navigate(v ? `/evals?skill=${encodeURIComponent(v)}` : '/evals') }))));
  }).catch(() => filter.remove());

  return page({
    title: 'Evals',
    sub: 'How a skill does on its fixtures, or on issues a repository already fixed: pass rate, cost, and how close its changes are to the human fix.',
    actions: can('skill:edit') && h('button', { class: 'btn btn--primary', type: 'button', on: { click: () => startDialog(skill, () => list.refresh()) } }, 'Run an eval'),
  }, filter, list);
}

async function startDialog(preset, refresh) {
  const skills = await orgSkills().catch(() => []);
  const repoIds = can('operator') ? await enabledRepoIds().catch(() => []) : [];
  // Naming an engine needs the operator role. A fixture run has the
  // organisation's engines; a history eval has its repository's too.
  const orgEngines = can('operator') ? await configuredEngines('') : [];
  const m = { skill: preset || skills[0]?.name || '', from: 'fixtures', repo: repoIds[0] || '', testCmd: '', limit: 10, since: '', engine: '' };
  const engineHost = h('div');
  const next = latest();
  const drawEngine = (list) => {
    if (m.engine !== 'kojo' && !list.includes(m.engine)) m.engine = '';
    set(engineHost, list.length > 0 && field('Engine', selectInput([{ value: '', label: 'What Settings, Agents says for the skill' }, 'kojo', ...list], m.engine, {
      'aria-label': 'Engine', onChange: (v) => { m.engine = v; },
    }), { hint: 'Run the cases on one engine, to compare a coding-agent CLI with kōjō’s own agent.' }));
  };
  const engineFor = async () => {
    const mine = next();
    const list = m.from === 'history' && m.repo ? await configuredEngines(m.repo) : orgEngines;
    if (mine()) drawEngine(list);
  };
  drawEngine(orgEngines);
  const historyFields = h('div', { class: 'formgrid', hidden: true },
    field('Repository', selectInput(repoIds, m.repo, { onChange: (v) => { m.repo = v; engineFor(); } }), { hint: 'An enabled repository. Merged pull requests that close one issue and change tests and code become cases.' }),
    field('Test command', textInput({ value: m.testCmd, mono: true, placeholder: 'go test ./...', onChange: (v) => { m.testCmd = v; } }),
      { hint: 'Runs in a sandbox at the commit before each fix. The fix\'s test files are in KOJO_HIDDEN_TESTS, one per line.' }),
    field('Cases', numberInput({ value: m.limit, min: 1, max: 50, step: 1, onChange: (v) => { m.limit = v; } }), { hint: 'The most cases to take, 1 to 50. Each runs live models once you confirm.' }),
    field('Merged since', textInput({ type: 'date', value: m.since, onChange: (v) => { m.since = v; } }), { hint: 'Default: 90 days ago.' }));
  const from = can('operator') && choice('Run it on', [
    { value: 'fixtures', label: 'Its fixtures', hint: 'Recorded cases shipped with the skill.' },
    { value: 'history', label: 'Issues a repository already fixed', hint: 'Each case is checked first without a model; nothing runs on live models until you confirm the cost bound.' },
  ], m.from, { onChange: (v) => { m.from = v; historyFields.hidden = v !== 'history'; engineFor(); } });
  openDialog({
    title: 'Run an eval',
    body: h('div', null,
      field('Skill', selectInput(skills.map((s) => s.name), m.skill, { onChange: (v) => { m.skill = v; } }),
        { hint: 'Evaluates the active version. To evaluate unpublished edits, run the eval from the draft in the Skills studio.' }),
      from, engineHost, historyFields),
    submitLabel: 'Run eval',
    onSubmit: async () => {
      if (m.from === 'history') {
        await api.post('/evals/history', { skill: m.skill, repo: m.repo, test_cmd: m.testCmd, limit: m.limit || 0, since: m.since, engine: m.engine || undefined });
        toast(`Checking the cases of ${m.skill} on ${m.repo}: no model runs until you confirm`);
      } else {
        await api.post('/evals', { skill: m.skill, engine: m.engine || undefined });
        toast(`Eval of ${m.skill} started`);
      }
      refresh();
    },
  });
}
