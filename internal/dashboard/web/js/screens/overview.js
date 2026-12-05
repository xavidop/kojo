// Overview: the last seven days at a glance.

import { h } from '../dom.js';
import { api } from '../api.js';
import { onLeave } from '../router.js';
import { cssToken, meter, page, panel, section, SESSION_STATUSES, statusText, table, tag } from '../components/bits.js';
import { emptyState, loader } from '../components/states.js';
import { sessionsTable, sessionTitle } from '../components/sessiontable.js';
import { money, percent, time } from '../format.js';

const DAY = 864e5;
// Up to this many sessions in a day, each one is drawn as its own block.
const UNIT_LIMIT = 24;

export default function overview() {
  const since = new Date(Date.now() - 7 * DAY).toISOString();
  const body = loader(
    async () => {
      const [stats, week, latest, limits] = await Promise.all([
        api.get('/stats'),
        api.get('/sessions', { since, limit: 200 }),
        api.get('/sessions', { limit: 8 }),
        api.get('/limits').catch(() => null),
      ]);
      return { stats, week: week.sessions || [], latest: latest.sessions || [], limits };
    },
    ({ stats, week, latest, limits }) => h('div', null,
      h('div', { class: 'overview' },
        panel('Sessions, last 7 days', { meta: `${stats.sessions} in total` }, lineChart(stats, week)),
        h('div', null,
          panel('Spend', null, spend(stats)),
          panel('Pull requests opened', { meta: 'last 7 days' },
            h('p', { class: 'spend__amount' }, String(stats.pull_requests ?? 0))))),
      limits && limitsSection(limits),
      section('Critic pass rate by skill', { meta: 'share of runs the goal critic accepted, last 7 days' },
        rates((stats.skills || []).filter((s) => s.runs > 0))),
      section('Pull requests by skill', {
        meta: `what became of the pull requests opened in the last ${stats.pull_request_window_days || 30} days`,
      }, outcomes((stats.skills || []).filter((s) => s.pull_requests))),
      section('Latest sessions', { actions: h('a', { class: 'btn btn--small', href: '/sessions' }, 'All sessions') },
        latest.length ? sessionsTable(latest, { caption: 'Latest sessions' })
          : emptyState('No sessions yet', 'Mention kōjō on an issue, or start one from the Sessions page.',
            h('a', { class: 'btn', href: '/sessions' }, 'Go to sessions')))));

  // Keep the picture current while work is in flight.
  const timer = setInterval(() => { if (!document.hidden) body.refresh(); }, 10000);
  onLeave(() => clearInterval(timer));

  return page({ title: 'Overview', sub: 'What the factory did over the last seven days, and what it is doing now.' }, body);
}

// Seven columns, one per day, oldest on the left. Each session is one block
// in its day's stack, in the order it started; busy days fall back to bars.
function lineChart(stats, sessions) {
  const today = new Date();
  today.setHours(0, 0, 0, 0);
  const days = Array.from({ length: 7 }, (_, i) => ({ start: new Date(today.getTime() - (6 - i) * DAY), sessions: [] }));
  for (const s of sessions) {
    const t = time(s.started_at) || time(s.created_at);
    if (!t) continue;
    const idx = 6 - Math.floor((today.getTime() + DAY - 1 - t.getTime()) / DAY);
    if (idx >= 0 && idx < 7) days[idx].sessions.push(s);
  }
  const max = Math.max(1, ...days.map((d) => d.sessions.length));
  const units = max <= UNIT_LIMIT;
  const fmt = new Intl.DateTimeFormat('en', { weekday: 'short' });

  const cols = days.map((d) => {
    const ordered = d.sessions.slice().sort((a, b) => (a.id < b.id ? -1 : 1));
    if (units) {
      return h('div', { class: 'line__day' }, h('div', { class: 'line__stack' },
        ordered.map((s) => h('a', {
          class: `line__unit fill--${cssToken(s.status)}`,
          href: `/sessions/${encodeURIComponent(s.id)}`,
          title: `${statusText(s.status)}: ${sessionTitle(s)}`,
          'aria-label': `${statusText(s.status)}: ${sessionTitle(s)}`,
        }))));
    }
    const col = h('div', { class: 'line__day' });
    const bars = h('div', { class: 'line__bars' });
    bars.style.height = `${(d.sessions.length / max) * 100}%`;
    for (const st of SESSION_STATUSES) {
      const n = d.sessions.filter((s) => s.status === st).length;
      if (!n) continue;
      const seg = h('div', { class: `line__seg fill--${st}`, title: `${n} ${statusText(st).toLowerCase()}` });
      seg.style.flex = `${n} 0 0`;
      bars.append(seg);
    }
    col.append(bars);
    return col;
  });

  const by = stats.by_status || {};
  return h('div', null,
    h('div', { class: 'line', role: 'img', 'aria-label': `Sessions per day: ${days.map((d) => `${fmt.format(d.start)} ${d.sessions.length}`).join(', ')}` }, cols),
    h('div', { class: 'line__axis', 'aria-hidden': 'true' },
      days.map((d) => h('div', null, fmt.format(d.start), ' ', h('b', null, String(d.sessions.length))))),
    h('div', { class: 'legend' }, SESSION_STATUSES.filter((st) => by[st]).map((st) => h('a', {
      class: 'legend__item', href: `/sessions?status=${st}`,
    }, h('span', { class: `blk blk--${st}`, 'aria-hidden': 'true' }), statusText(st), h('span', { class: 'legend__n' }, String(by[st]))))),
    stats.sessions === 0 && h('p', { class: 'faint' }, 'Nothing ran in this window.'));
}

function spend(stats) {
  const budgets = stats.budgets || {};
  const day = stats.cost_usd_24h || 0;
  const cap = budgets.per_day_usd || 0;
  const used = cap > 0 ? day / cap : 0;
  return h('div', { class: 'spend' },
    h('div', { class: 'spend__row' },
      h('div', { class: 'spend__top' },
        h('span', { class: 'spend__amount' }, money(day)),
        h('span', { class: 'spend__of' }, cap > 0 ? `of ${money(cap)} daily cap` : 'no daily cap set'),
        h('span', { class: 'spend__label' }, 'Last 24 hours')),
      cap > 0 && meter(used, used >= 1 ? 'fail' : used >= 0.8 ? 'warn' : '', `${percent(used)} of the daily cap spent`)),
    h('div', { class: 'spend__row' },
      h('div', { class: 'spend__top' },
        h('span', { class: 'spend__amount' }, money(stats.cost_usd_7d || 0)),
        h('span', { class: 'spend__label' }, 'Last 7 days'))),
    h('p', { class: 'faint' },
      budgets.per_session_usd > 0 ? `Each session stops at ${money(budgets.per_session_usd)}. ` : 'Sessions have no spend cap. ',
      h('a', { href: '/settings/models' }, 'Change budgets')));
}

// The install, each team, repository, skill and person with limits, against
// them: spend over the last 24 hours and this month, running sessions, and
// the queued ones a limit holds back (GET /limits). People are in the report
// for operators only.
function limitsSection(rep) {
  const install = rep.install || {};
  const teams = rep.teams || [];
  const repos = (rep.repos || []).filter((r) => r.per_day_usd || r.per_month_usd || r.max_running);
  const skills = rep.skills || [];
  const people = rep.people || [];
  const triggers = rep.triggers || [];
  const meta = 'spend and running sessions against each limit';
  const edit = h('a', { class: 'btn btn--small', href: '/settings/limits' }, 'Limits');
  const hidden = rep.people_hidden && h('p', { class: 'faint' }, 'People’s spend is shown to operators.');
  const installed = install.per_day_usd > 0 || install.per_month_usd > 0;
  if (!installed && !teams.length && !repos.length && !skills.length && !people.length && !triggers.length) {
    return section('Limits', { meta, actions: edit }, emptyState('No limits are set',
      'An admin sets limits per team, repository, skill and person under Settings, Limits, and the install’s daily and monthly budgets under Models & budgets.'),
    hidden);
  }
  const plural = (n, one, many) => `${n} ${n === 1 ? one : many}`;
  const rows = [
    ...(installed ? [{ ...install, name: 'Install', kind: 'install' }] : []),
    ...teams.map((t) => ({ ...t, kind: 'team' })),
    ...repos.map((r) => ({ ...r, kind: 'repo' })),
    ...skills.map((k) => ({ ...k, kind: 'skill' })),
    ...people.map((p) => ({ ...p, kind: 'person' })),
  ];
  const sub = (r) => {
    switch (r.kind) {
      case 'install': return 'every session';
      case 'team': return `team, ${r.repos?.length ? plural(r.repos.length, 'repository', 'repositories') : 'owns no repository'}`;
      case 'repo': return `repository, ${r.team ? `team ${r.team}` : 'no team'}`;
      case 'skill': return 'skill';
      default: return r.default ? 'person, default limits' : 'person';
    }
  };
  return section('Limits', { meta, actions: edit },
    rows.length > 0 && table([
      {
        label: 'Applies to', class: 'table__main',
        cell: (r) => [
          h('span', { class: r.kind === 'repo' || r.kind === 'skill' || r.kind === 'person' ? 'table__title mono' : 'table__title' }, r.name),
          h('span', { class: 'table__sub' }, sub(r)),
        ],
      },
      { label: 'Last 24 hours', cell: (r) => use(r.spent_day_usd, r.per_day_usd, money, 'daily limit') },
      { label: 'This month', cell: (r) => use(r.spent_month_usd, r.per_month_usd, money, 'monthly limit') },
      // A full cap is the cap at work, not a fault: amber, not red. A skill
      // has no cap on running sessions (its sessions are not known to be
      // its own until the orchestrator delegates).
      {
        label: 'Running',
        cell: (r) => (r.kind === 'skill' ? h('span', { class: 'faint' }, '—') : use(r.running, r.max_running, String, 'cap on running sessions', 'warn')),
      },
      {
        label: 'Queued', class: 'num',
        cell: (r) => [r.kind === 'skill' ? h('span', { class: 'faint' }, '—') : String(r.queued || 0), r.held > 0 && [' ', tag(`${r.held} held`, 'warn')]],
      },
    ], rows, { caption: 'Limits of the install, teams, repositories, skills and people' }),
    hidden,
    triggers.length > 0 && h('p', { class: 'faint' }, 'Caps per trigger: ', triggers.map((t, i) => [i ? '; ' : '',
      h('span', { class: 'mono' }, t.name), ` ${t.running} of ${t.max_running} running${t.held ? `, ${t.held} held` : ''}`]), '.'));
}

// One figure against its limit: a meter once there is a limit.
function use(value, limit, fmt, what, full = 'fail') {
  if (!limit) return h('span', { class: 'limit__n' }, fmt(value || 0), h('span', { class: 'faint' }, ', no limit'));
  const f = (value || 0) / limit;
  return h('div', { class: 'limit' },
    h('span', { class: 'limit__n' }, `${fmt(value || 0)} of ${fmt(limit)}`),
    meter(f, f >= 1 ? full : f >= 0.8 ? 'warn' : '', `${percent(Math.min(f, 1))} of the ${what}`));
}

function rates(skills) {
  if (skills.length === 0) return emptyState('No skill runs in this window', 'Pass rates appear once the goal critic has judged a run.');
  return h('div', { class: 'panel' }, h('div', { class: 'panel__body rates' },
    skills.map((s) => h('div', { class: 'rate' },
      h('span', { class: 'rate__name', title: s.skill }, s.skill),
      meter(s.pass_rate, s.pass_rate < 0.5 ? 'fail' : s.pass_rate < 0.8 ? 'warn' : 'ok', `${s.skill}: ${percent(s.pass_rate)} passed`),
      h('span', { class: 'rate__n' }, `${percent(s.pass_rate)} (${s.passed}/${s.runs})`)))));
}

// What maintainers did with each skill's pull requests. The merge rate is
// merged over decided (merged or closed); the human-edit rate is the share
// of the merged ones a person pushed commits to first.
function outcomes(skills) {
  if (skills.length === 0) {
    return emptyState('No pull requests in this window', 'Merge and human-edit rates appear once kōjō has opened pull requests and maintainers have merged or closed them.');
  }
  const rate = (value, label) => (typeof value === 'number'
    ? h('span', { title: label }, percent(value))
    : h('span', { class: 'faint', title: 'Not enough pull requests yet' }, '—'));
  return table([
    { label: 'Skill', class: 'table__main', cell: (s) => h('span', { class: 'mono' }, s.skill) },
    { label: 'Opened', class: 'num', cell: (s) => String(s.pull_requests.opened) },
    { label: 'Merged', class: 'num', cell: (s) => String(s.pull_requests.merged) },
    { label: 'Closed unmerged', class: 'num', cell: (s) => String(s.pull_requests.closed) },
    { label: 'Still open', class: 'num', cell: (s) => String(s.pull_requests.open) },
    {
      label: 'Merge rate', class: 'num',
      cell: (s) => rate(s.pull_requests.merge_rate, `${s.pull_requests.merged} of ${s.pull_requests.merged + s.pull_requests.closed} decided pull requests were merged`),
    },
    {
      label: 'Human-edit rate', class: 'num',
      cell: (s) => rate(s.pull_requests.human_edit_rate, `${s.pull_requests.human_edited} of ${s.pull_requests.merged} merged pull requests had commits pushed by a person first`),
    },
  ], skills, { caption: 'Pull request outcomes by skill' });
}
