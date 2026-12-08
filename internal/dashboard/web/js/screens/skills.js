// Skills: what a scope resolves to, layer by layer, and the drafts in flight.

import { h, set } from '../dom.js';
import { api } from '../api.js';
import { navigate } from '../router.js';
import { can, enabledRepoIds, forget } from '../state.js';
import { page, section, table, tag } from '../components/bits.js';
import { banner, emptyState, errorState, loader, loadingState } from '../components/states.js';
import { field, selectInput, textInput } from '../components/form.js';
import { confirmDialog, openDialog } from '../components/dialog.js';
import { toast, toastError } from '../components/toast.js';
import { markdown } from '../components/markdown.js';
import { isOpenProposal, proposalHref, proposalStatusTag, proposedByKojo } from '../components/proposals.js';
import { engineOf, mcpOf } from '../engines.js';
import { percent, relative, shortId } from '../format.js';

const LAYER_HELP = {
  repo: 'Defined in this repository’s .factory/ directory',
  org: 'Defined for the whole organisation',
  builtin: 'Ships with kōjō; read-only',
};

export default function skills({ query }) {
  const repo = query.get('repo') || '';
  const scope = repo ? `repo:${repo}` : 'org';

  const scopeSelect = h('span');
  enabledRepoIds().then((ids) => {
    scopeSelect.replaceWith(field('Resolved for', selectInput(
      [{ value: '', label: 'The organisation' }, ...ids], repo,
      { onChange: (v) => navigate(v ? `/skills?repo=${encodeURIComponent(v)}` : '/skills') })));
  }).catch(() => scopeSelect.remove());

  const body = loader(
    async () => {
      const [resolved, drafts, proposals, improvement] = await Promise.all([api.get('/skills', { repo }), api.get('/drafts'),
        api.get('/proposals', { limit: 30 }).then((r) => r.proposals || []).catch(() => []),
        // Each scope has its own: no object means self-improvement is off there.
        api.get('/config/object', { scope, object: 'settings/improvement' }).then((r) => r.revision.content).catch(() => null)]);
      return { resolved, drafts: drafts.drafts || [], proposals, improvement };
    },
    ({ resolved, drafts, proposals, improvement }) => {
      const problems = Object.entries(resolved.problems || {});
      const source = resolved.source || {};
      const sourceOfScope = repo ? source.repo : source.org;
      return h('div', null,
        problems.length > 0 && banner('warn', `${problems.length} skill${problems.length === 1 ? '' : 's'} failed to load`,
          h('div', null,
            h('p', null, 'A broken skill is skipped, so the next layer’s version is used instead.'),
            h('ul', null, problems.map(([where, why]) => h('li', null, h('span', { class: 'mono' }, where), ': ', String(why)))))),
        section('Active skills', {
          meta: [`${(resolved.skills || []).length} resolved`, sourceOfScope && `, edited in ${sourceOfScope === 'git' ? 'git (activating opens a pull request)' : 'the dashboard'}`],
        }, skillTable(resolved.skills || [], { repo, scope, drafts, proposals, improvement, refresh: body.refresh })),
        section('Proposed by kōjō', {
          meta: improvement?.enabled ? 'changes kōjō proposed to its own skills from what it saw; only a person approves one'
            : 'self-improvement is off for this scope',
        }, proposalTable(proposals, improvement)),
        section('Drafts', { meta: 'unpublished edits; drafts never run in real sessions' },
          draftTable(drafts, body.refresh)));
    });

  return page({
    title: 'Skills',
    sub: 'A skill is a role for a subagent: its instructions and tools, what “done” means, and the sandbox it runs in. A repository’s own skills win over the organisation’s, which win over the built-in ones.',
    actions: can('skill:edit') && h('button', { class: 'btn btn--primary', type: 'button', on: { click: () => newSkill(scope) } }, 'New skill'),
  }, h('div', { class: 'filters' }, scopeSelect), body);
}

// Opens the scope's draft of a skill, creating it from the active version
// when there is none: "Customise" for a built-in, "Edit" otherwise.
async function editSkill(name, scope, drafts) {
  const existing = drafts.find((d) => d.name === name && d.scope === scope);
  if (existing) return navigate(`/skills/drafts/${encodeURIComponent(existing.id)}`);
  try {
    const d = await api.post('/drafts', { scope, name });
    toast(`Draft of ${name} created`);
    return navigate(`/skills/drafts/${encodeURIComponent(d.id)}`);
  } catch (err) {
    return toastError(err);
  }
}

function newSkill(scope) {
  let name = '';
  openDialog({
    title: 'New skill',
    body: h('div', null,
      field('Name', textInput({
        mono: true, required: true, pattern: '[a-z0-9][a-z0-9\\-]{0,62}', placeholder: 'triage-flaky-tests', autofocus: true,
        onChange: (v) => { name = v.trim(); },
      }), { hint: 'Lowercase letters, digits and dashes. The orchestrator refers to the skill by this name.' }),
      h('p', { class: 'field__hint' }, scope === 'org' ? 'The draft is created for the whole organisation.' : `The draft is created for ${scope.slice(5)}.`)),
    submitLabel: 'Create draft',
    onSubmit: async () => {
      const d = await api.post('/drafts', { scope, name });
      navigate(`/skills/drafts/${encodeURIComponent(d.id)}`);
    },
  });
}

// Asks kōjō to propose a change to a skill now, instead of at the next
// periodic check.
async function proposeChange(name, scope) {
  try {
    const r = await api.post('/proposals', { scope, skill: name });
    toast(`kōjō is writing a proposal for ${name}`);
    navigate(proposalHref(r.proposal.id));
  } catch (err) { toastError(err); }
}

const covers = (improvement, name) => !!improvement?.enabled && (!(improvement.skills || []).length || improvement.skills.includes(name));

function skillTable(list, { repo, scope, drafts, proposals, improvement, refresh }) {
  if (list.length === 0) return emptyState('No skills resolved', 'Built-in skills should always be present; check the load problems above.');
  const tbody = h('tbody');
  for (const sk of list) {
    const detailRow = h('tr', { class: 'detail', hidden: true }, h('td', { colSpan: 6 }));
    const toggle = h('button', {
      class: 'btn btn--quiet btn--small', type: 'button', 'aria-expanded': 'false',
      on: {
        click: () => {
          const open = detailRow.hidden;
          detailRow.hidden = !open;
          row.classList.toggle('is-open', open);
          toggle.setAttribute('aria-expanded', String(open));
          toggle.textContent = open ? 'Hide' : 'Details';
          if (open && !detailRow.dataset.loaded) loadDetail(sk.name, repo, detailRow);
        },
      },
    }, 'Details');
    const hasDraft = drafts.some((d) => d.name === sk.name && d.scope === scope && !d.proposal_id);
    const proposal = proposals.find((p) => p.skill === sk.name && p.scope === scope && isOpenProposal(p.status));
    // A skill is editable in place only when it lives in the scope being viewed.
    const ownLayer = sk.layer === (repo ? 'repo' : 'org');
    const row = h('tr', null,
      h('td', { class: 'table__main' },
        h('span', { class: 'table__title mono' }, sk.name),
        h('span', { class: 'muted' }, ' ', sk.description)),
      h('td', { class: 'nowrap' },
        h('span', { title: LAYER_HELP[sk.layer] || '' }, tag(sk.layer, sk.layer === 'builtin' ? 'line' : 'ink')),
        (sk.overrides || []).length > 0 && h('span', { class: 'faint' }, ` overrides ${sk.overrides.join(', ')}`)),
      h('td', { class: 'mono' }, sk.tier),
      h('td', { class: 'num', title: (sk.tools || []).join(', ') }, String((sk.tools || []).length)),
      h('td', null, h('div', { class: 'tags' },
        sk.needs_sandbox ? tag('sandbox') : tag('no sandbox', 'line'),
        sk.writes ? tag('writes', 'warn') : tag('read-only', 'line'),
        sk.confidential && tag('confidential', 'line'),
        proposal && h('a', { href: proposalHref(proposal.id), title: 'A change kōjō proposed to this skill' }, proposalStatusTag(proposal.status)))),
      h('td', { class: 'shrink' }, h('div', { class: 'rowactions' },
        toggle,
        can('skill:edit') && h('button', {
          class: 'btn btn--small', type: 'button', on: { click: () => editSkill(sk.name, scope, drafts) },
        }, hasDraft ? 'Open draft' : ownLayer ? 'Edit' : 'Customise'),
        can('operator') && !proposal && covers(improvement, sk.name) && h('button', {
          class: 'btn btn--quiet btn--small', type: 'button', title: 'Ask kōjō to propose a change from the evidence it has gathered',
          on: { click: () => proposeChange(sk.name, scope) },
        }, 'Propose a change'),
        can('operator') && ownLayer && !sk.sha && h('button', {
          class: 'btn btn--quiet btn--small', type: 'button', on: { click: () => removeSkill(sk, scope, refresh) },
        }, 'Remove'))));
    tbody.append(row, detailRow);
  }
  return h('div', { class: 'tablewrap' }, h('table', { class: 'table' },
    h('caption', { class: 'vh' }, 'Active skills'),
    h('thead', null, h('tr', null,
      h('th', { scope: 'col' }, 'Skill'), h('th', { scope: 'col' }, 'Layer'), h('th', { scope: 'col' }, 'Model tier'),
      h('th', { scope: 'col', class: 'num' }, 'Tools'), h('th', { scope: 'col' }, 'Reach'), h('th', { scope: 'col' }, h('span', { class: 'vh' }, 'Actions')))),
    tbody));
}

async function removeSkill(sk, scope, refresh) {
  const ok = await confirmDialog({
    title: `Remove ${sk.name} from this scope?`,
    message: `Sessions will use this scope’s git-backed ${sk.name} if it has one, otherwise the next layer’s (${(sk.overrides || []).join(', ') || 'none: the skill disappears'}). The removal is a revision, so it can be rolled back.`,
    confirmLabel: 'Remove skill', danger: true,
  });
  if (!ok) return;
  try {
    await api.del(`/skills/${encodeURIComponent(sk.name)}`, { query: { scope } });
    forget('skills');
    toast(`${sk.name} removed from ${scope}`);
    refresh();
  } catch (err) { toastError(err); }
}

async function loadDetail(name, repo, row) {
  const cell = row.firstChild;
  set(cell, loadingState());
  try {
    const sk = await api.get(`/skills/${encodeURIComponent(name)}`, { repo });
    // Neither lookup may keep the detail from showing.
    const [engine, mcp] = await Promise.all([engineOf(name, repo), mcpOf(name, sk.mcp, repo, sk.layer === 'repo' && !sk.revision).catch(() => [])]);
    row.dataset.loaded = '1';
    set(cell, skillDetail(sk, { engine, mcp }));
  } catch (err) {
    set(cell, errorState(err, () => loadDetail(name, repo, row)));
  }
}

function skillDetail(sk, { engine, mcp } = {}) {
  const goals = sk.goals || {};
  const kit = sk.kit || {};
  const con = goals.constraints || {};
  const res = kit.resources || {};
  const list = (items, empty) => ((items || []).length ? h('div', { class: 'tags' }, items.map((x) => tag(String(x), 'line'))) : h('span', { class: 'faint' }, empty));
  return h('div', { class: 'formgrid' },
    h('div', { class: 'skill-facts' },
      h('div', null, h('h4', null, 'Tools'), list(sk.tools, 'none')),
      h('div', null, h('h4', null, 'Goals'),
        h('ul', null,
          h('li', null, `Up to ${goals.max_attempts || 3} attempts`),
          (goals.checks || []).map((c) => h('li', null, 'Check ', h('span', { class: 'mono' }, c.name), c.expect_failure && ' (must fail)')),
          con.no_changes && h('li', null, 'Must leave the workspace untouched'),
          con.max_changed_lines > 0 && h('li', null, `At most ${con.max_changed_lines} changed lines`),
          (con.forbidden_paths || []).length > 0 && h('li', null, `${con.forbidden_paths.length} forbidden path patterns`),
          goals.judge && h('li', null, 'Graded against a rubric'))),
      h('div', null, h('h4', null, 'Sandbox kit'),
        h('ul', null,
          h('li', null, 'Image ', h('span', { class: 'mono' }, kit.image || 'deployment default')),
          (res.cpu || res.memory || res.disk) && h('li', { class: 'mono' }, [res.cpu && `${res.cpu} cpu`, res.memory, res.disk && `${res.disk} disk`].filter(Boolean).join(', ')),
          kit.needs_docker && h('li', null, 'Needs Docker'),
          h('li', null, `${(kit.egress?.allow || []).length} egress hosts allowed`),
          h('li', null, 'Credentials: ', (kit.credentials || []).length ? (kit.credentials || []).map((c) => c.name).join(', ') : 'none'))),
      (sk.outputs || []).length > 0 && h('div', null, h('h4', null, 'Outputs'), list(sk.outputs)),
      engine && h('div', null, h('h4', null, 'Engine'),
        h('p', null, h('span', { class: 'mono' }, engine.engine), ' ', tag(engine.named ? 'set for this skill' : 'the default', 'line'),
          engine.doctor && [' ', tag(String(engine.doctor.status || '?'), { ok: 'ok', warn: 'warn', fail: 'fail' }[engine.doctor.status])]),
        engine.doctor?.detail && h('p', { class: 'faint' }, String(engine.doctor.detail)),
        h('a', { href: '/settings/agents' }, 'Settings, Agents')),
      mcp && mcp.length > 0 && h('div', null, h('h4', null, 'MCP servers'),
        h('ul', null, mcp.map((m) => h('li', null, h('span', { class: 'mono' }, m.name), ' ', tag(m.via, m.refused ? 'warn' : 'line'),
          m.offered && h('span', { class: 'faint' }, ` ${m.offered.includes('*') ? 'every tool' : `${m.offered.length} tool${m.offered.length === 1 ? '' : 's'}`}`)))),
        h('a', { href: '/settings/mcp' }, 'Settings, MCP servers'))),
    h('details', null, h('summary', null, 'Instructions'), markdown(sk.instructions || '')));
}

function proposalTable(proposals, improvement) {
  if (proposals.length === 0) {
    return emptyState('No proposals', improvement?.enabled
      ? 'kōjō proposes a change when a skill’s evidence reaches the threshold: rejected results, lessons from reviews, pull requests closed or edited by a person.'
      : ['Self-improvement is off for this scope. An admin turns it on under ', h('a', { href: '/settings/self-improvement' }, 'Settings → Self-improvement'), '.']);
  }
  // Open ones first, newest first within each group.
  const list = [...proposals].sort((a, b) => Number(isOpenProposal(b.status)) - Number(isOpenProposal(a.status)));
  return table([
    {
      label: 'Proposal', class: 'table__main',
      cell: (p) => [
        h('a', { class: 'table__title mono', href: proposalHref(p.id) }, p.skill),
        h('span', { class: 'table__sub' }, p.summary || p.note || shortId(p.id)),
      ],
    },
    { label: 'Scope', cell: (p) => h('span', { class: 'mono' }, p.scope) },
    { label: 'Status', cell: (p) => proposalStatusTag(p.status) },
    {
      label: 'Eval', class: 'nowrap',
      cell: (p) => (!p.measured ? h('span', { class: 'faint' }, 'not measured')
        : p.eval_run_id ? `${percent(p.pass_rate)} vs ${percent(p.baseline_pass_rate)} in use` : h('span', { class: 'faint' }, '—')),
    },
    {
      label: 'Loosens',
      cell: (p) => ((p.loosens || []).length ? tag(`${p.loosens.length} goal${p.loosens.length === 1 ? '' : 's'}`, 'warn') : h('span', { class: 'faint' }, 'nothing')),
    },
    { label: 'Started', class: 'nowrap', cell: (p) => relative(p.created_at) },
  ], list, { caption: 'Proposals' });
}

function draftTable(drafts, refresh) {
  if (drafts.length === 0) {
    return emptyState('No drafts', can('skill:edit')
      ? 'Customise a skill above, or create a new one, to start a draft.'
      : 'Someone with the skill:edit role can start one.');
  }
  return table([
    {
      label: 'Draft', class: 'table__main',
      cell: (d) => [
        h('a', { class: 'table__title mono', href: `/skills/drafts/${encodeURIComponent(d.id)}` }, d.name),
        h('span', { class: 'table__sub' }, shortId(d.id)),
      ],
    },
    { label: 'Scope', cell: (d) => h('span', { class: 'mono' }, d.scope) },
    { label: 'Author', cell: (d) => (d.proposal_id ? h('a', { href: proposalHref(d.proposal_id) }, proposedByKojo()) : d.author) },
    { label: 'Saves', class: 'num', cell: (d) => String(d.version) },
    {
      label: 'Evidence',
      cell: (d) => h('div', { class: 'tags' },
        (d.tests || []).length > 0 && tag(`${d.tests.length} test run${d.tests.length === 1 ? '' : 's'}`),
        d.eval_run_id ? tag('eval attached') : tag('no eval', 'line')),
    },
    { label: 'Updated', class: 'nowrap', cell: (d) => relative(d.updated_at) },
    {
      label: h('span', { class: 'vh' }, 'Actions'), class: 'shrink',
      // A proposal's draft is rejected, not deleted, so the reason is kept.
      cell: (d) => can('skill:edit') && !d.proposal_id && h('button', {
        class: 'btn btn--quiet btn--small', type: 'button',
        on: {
          click: async () => {
            const ok = await confirmDialog({
              title: `Delete the draft of ${d.name}?`,
              message: 'Its edits, test runs and eval are discarded. The active skill is not affected.',
              confirmLabel: 'Delete draft', danger: true,
            });
            if (!ok) return;
            try {
              await api.del(`/drafts/${encodeURIComponent(d.id)}`);
              toast('Draft deleted');
              refresh();
            } catch (err) { toastError(err); }
          },
        },
      }, 'Delete'),
    },
  ], drafts, { caption: 'Drafts' });
}
