// Campaigns: one task across many repositories. The list, its filter, and
// the New campaign dialog. Creating one runs nothing: the campaign's page
// shows the repositories and the cost bound to confirm.

import { h } from '../dom.js';
import { api } from '../api.js';
import { navigate, onLeave } from '../router.js';
import { can, enabledRepoIds, orgSkills } from '../state.js';
import { meter, page, table } from '../components/bits.js';
import { emptyState, loader } from '../components/states.js';
import { checklist, field, numberInput, selectInput, textArea, textInput } from '../components/form.js';
import { openDialog } from '../components/dialog.js';
import { bound, CAMPAIGN_STATUSES, campaignStatusTag, campaignStatusText, selectorText } from '../components/campaign.js';
import { dateTime, money, relative, shortId } from '../format.js';

export default function campaigns({ query }) {
  const filter = query.get('status') || '';
  let timer = null;
  onLeave(() => clearInterval(timer));

  const list = loader(() => api.get('/campaigns', { status: filter, limit: 100 }).then((r) => r.campaigns || []), (rows) => {
    clearInterval(timer);
    if (rows.some((c) => c.status === 'running')) timer = setInterval(() => { if (!document.hidden) list.refresh(); }, 5000);
    if (rows.length === 0) {
      return filter
        ? emptyState('No campaigns match', 'Change the filter, or show every campaign.', h('a', { class: 'btn', href: '/campaigns' }, 'Clear filter'))
        : emptyState('No campaigns yet',
          'A campaign runs one task in many repositories, one session each, a few at a time, within a cost bound you confirm. Start one here, with kojo campaigns create, or over MCP.');
    }
    return table([
      {
        label: 'Campaign', class: 'table__main',
        cell: (c) => [
          h('a', { class: 'table__title', href: `/campaigns/${encodeURIComponent(c.id)}` }, c.title),
          h('span', { class: 'table__sub' }, h('span', { class: 'mono' }, shortId(c.id)), ` · ${selectorText(c.selector)}${c.skill ? ` · ${c.skill}` : ''}`),
        ],
      },
      { label: 'Status', cell: (c) => campaignStatusTag(c) },
      {
        label: h('span', { class: 'vh' }, 'Progress bar'),
        cell: (c) => meter(c.totals.repos ? c.totals.over / c.totals.repos : 0, 'ok', `${c.totals.over} of ${c.totals.repos} repositories over`),
      },
      { label: 'Repositories over', class: 'num', cell: (c) => `${c.totals.over} of ${c.totals.repos}` },
      { label: 'Spent', class: 'num', cell: (c) => `${money(c.totals.spent_usd)} of ${money(bound(c))}` },
      { label: 'Created', class: 'nowrap', cell: (c) => h('time', { datetime: c.created_at, title: dateTime(c.created_at) }, relative(c.created_at)) },
      { label: 'By', cell: (c) => c.author_email || c.author || '—' },
    ], rows, { caption: 'Campaigns' });
  });

  const filters = h('form', { class: 'filters', 'aria-label': 'Filter campaigns', on: { submit: (e) => e.preventDefault() } },
    field('Status', selectInput([{ value: '', label: 'Any status' },
      ...CAMPAIGN_STATUSES.map((s) => ({ value: s, label: campaignStatusText({ status: s }) }))], filter, {
      name: 'status', onChange: (v) => navigate(v ? `/campaigns?status=${encodeURIComponent(v)}` : '/campaigns'),
    })));

  return page({
    title: 'Campaigns',
    sub: 'One task across many repositories: a session per repository, a few at a time, within a cost bound a person confirmed.',
    actions: can('operator') && h('button', { class: 'btn btn--primary', type: 'button', on: { click: newCampaign } }, 'New campaign'),
  }, filters, list);
}

async function newCampaign() {
  const [repoIds, skills] = await Promise.all([enabledRepoIds().catch(() => []), orgSkills().catch(() => [])]);
  const m = { title: '', task: '', skill: '', repos: [], team: '', match: '', pilot: 3, max_parallel: 5 };
  const body = h('div', null,
    field('Title', textInput({ value: '', placeholder: 'Move to logger v3', maxlength: 200, onChange: (v) => { m.title = v; } }),
      { hint: 'Optional. Default: the task\'s first line.' }),
    field('Task', textArea({ value: '', rows: 4, placeholder: 'Replace acme/log v2 with v3 and keep the log format.', onChange: (v) => { m.task = v; } }),
      { hint: 'What every session is asked to do, in each repository. Required unless a skill is chosen.' }),
    field('Skill', selectInput([{ value: '', label: 'Let the orchestrator choose' }, ...skills.map((s) => s.name)], '', {
      onChange: (v) => { m.skill = v; },
    }), { hint: 'Choosing a skill runs it directly in every repository.' }),
    h('p', { class: 'faint' }, 'Repositories: the ones ticked, a team\'s and the ones matching a pattern, together.'),
    checklist('Repositories', repoIds.map((id) => ({ value: id, label: id })), [], { onChange: (v) => { m.repos = v; } }),
    h('div', { class: 'fields' },
      field('Pattern', textInput({ value: '', mono: true, placeholder: 'github/acme/svc-*', onChange: (v) => { m.match = v; } }),
        { hint: 'Enabled repositories whose ID matches.' }),
      field('Team', textInput({ value: '', placeholder: 'platform', onChange: (v) => { m.team = v; } }),
        { hint: 'The repositories the team owns (Access).' })),
    h('div', { class: 'fields' },
      field('Pilot', numberInput({ value: m.pilot, min: 0, step: 1, onChange: (v) => { m.pilot = v; } }),
        { hint: 'Run this many first, then pause for you to look at their pull requests. 0 for none.' }),
      field('At most at once', numberInput({ value: m.max_parallel, min: 1, max: 50, step: 1, onChange: (v) => { m.max_parallel = v; } }),
        { hint: 'Open sessions at a time, 1 to 50.' })),
    h('p', { class: 'faint' }, 'Nothing runs yet. The next page lists the repositories, the ones left out and why, and the most the campaign can cost, for you to confirm.'));

  openDialog({
    title: 'New campaign',
    body,
    wide: true,
    submitLabel: 'Create campaign',
    onSubmit: async () => {
      if (!m.task.trim() && !m.skill) throw new Error('Describe the task every session gets, or choose a skill.');
      if (!m.repos.length && !m.team.trim() && !m.match.trim()) throw new Error('Choose repositories: tick some, name a team, or give a pattern.');
      const c = await api.post('/campaigns', {
        title: m.title.trim(), task: m.task.trim(), skill: m.skill, repos: m.repos, team: m.team.trim(), match: m.match.trim(),
        pilot: m.pilot ?? 0, max_parallel: m.max_parallel ?? 5,
      });
      navigate(`/campaigns/${encodeURIComponent(c.id)}`);
    },
  });
}
