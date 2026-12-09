// One session: what was asked, what came out, what it ran with, and the
// replay of every step.

import { h, externalLink, set } from '../dom.js';
import { api } from '../api.js';
import { landed, onLeave } from '../router.js';
import { can } from '../state.js';
import { fact, isActive, kv, page, panel, section, status, tag } from '../components/bits.js';
import { banner, errorState, loadingState } from '../components/states.js';
import { confirmDialog } from '../components/dialog.js';
import { toast, toastError } from '../components/toast.js';
import { markdown } from '../components/markdown.js';
import { unifiedDiff } from '../components/diff.js';
import { replay } from '../components/replay.js';
import { messages } from '../components/messages.js';
import { provenanceView } from '../components/provenance.js';
import { planPanel } from '../components/plan.js';
import { shareButton } from '../components/share.js';
import { outcomeKind, sessionTitle } from '../components/sessiontable.js';
import { dateTime, duration, money, relative, shortDateTime, shortId, span, time, tokens, triggerName, words } from '../format.js';

// The settings page that edits each config object a session records.
const OBJECT_PAGE = {
  'settings/models': 'models', 'settings/merge_policy': 'merge-policy', 'settings/egress': 'egress',
  'settings/activation': 'activation', 'settings/skills_source': 'skills-source', repos: 'repos', rbac: 'access',
  'settings/memory': 'memory', 'settings/improvement': 'self-improvement', 'settings/knowledge': 'knowledge', 'settings/plan': 'plan',
  'settings/agents': 'agents', 'settings/mcp': 'mcp',
};

// The production alert a session came from (request.alert): its issue in
// the error tracker, where, and how often it happened. A Sentry alert names
// a project, a Datadog one a service.
const ALERT_SOURCES = { sentry: ['Sentry', 'project'], datadog: ['Datadog', 'service'] };

function alertRef(a) {
  const [source, place] = ALERT_SOURCES[a.source] || [a.source, 'project'];
  const where = [a.project && `${place} ${a.project}`, a.environment].filter(Boolean).join(', ');
  // Datadog reports no event count, only when the issue was first seen.
  const often = a.count ? `${a.count} events${a.first_seen ? ` since ${shortDateTime(a.first_seen)}` : ''}`
    : a.first_seen ? `first seen ${shortDateTime(a.first_seen)}` : '';
  return h('span', null, externalLink(a.url, `${source} issue ${a.short_id || a.issue_id}`),
    where ? ` in ${where}` : '', often ? `: ${often}` : '');
}

// How the merge policy's question in chat ended (result.approval).
const APPROVAL = {
  approved: 'Approved',
  denied: 'Denied',
  expired: 'No answer by the deadline: a draft was opened, the pull request stayed open unmerged, or a follow-up was pushed only to a draft',
};

export default function session({ params, query }) {
  const id = params.id;
  // ?step=<id> opens that step of the replay: the links of a pull
  // request's description and of the diff below point there.
  let wanted = query?.get('step') || '';
  const stepHref = (step) => `/sessions/${encodeURIComponent(id)}?step=${encodeURIComponent(step)}`;
  const showStep = (step) => {
    window.history.replaceState(null, '', stepHref(step));
    trace.reveal(step);
  };
  const root = h('div', null, loadingState('Loading the session…'));
  const trace = replay();
  const talk = messages(id, () => load(false));
  const head = h('div');
  const diffBox = h('div');
  let shownDiff = null;
  let timer = null;
  let active = null; // active revision ids by "scope/object", to mark what has changed since
  let stopped = false;
  onLeave(() => { stopped = true; clearTimeout(timer); });

  async function load(first) {
    try {
      const [ses, steps, msgs] = await Promise.all([
        api.get(`/sessions/${encodeURIComponent(id)}`),
        api.get(`/sessions/${encodeURIComponent(id)}/steps`),
        api.get(`/sessions/${encodeURIComponent(id)}/messages`).catch(() => null),
        first && api.get('/config').then((r) => {
          active = new Map((r.objects || []).map((o) => [`${o.scope}/${o.object}`, o.id]));
        }).catch(() => {}),
      ]);
      if (stopped) return;
      if (first) {
        set(root, page({
          title: sessionTitle(ses),
          crumbs: [h('a', { href: '/sessions' }, 'Sessions'), ' / ', h('span', { class: 'mono' }, ses.id)],
        }, head, talk.el, section('Replay', { meta: 'every step the session took, in order' }, trace), diffBox));
        landed();
      }
      set(head, summary(ses, steps.steps || [], active, () => load(false)));
      trace.update(steps.steps || [], ses);
      talk.update(msgs);
      if (wanted && trace.reveal(wanted)) wanted = '';
      const diff = ses.result?.diff || '';
      if (diff !== shownDiff) {
        shownDiff = diff;
        const prov = provenanceView(ses.result?.provenance, { stepHref, onStep: showStep });
        set(diffBox, diff ? section('Diff', {
          meta: `${ses.request?.dry_run ? 'a dry run: this was not pushed anywhere' : 'what the session changed'}${ses.result?.provenance?.repos ? '; each block links the step that wrote it' : ''}`,
        }, prov.missing ? h('p', { class: 'faint' }, `Which step wrote each block is not available: ${prov.missing}`) : null,
        unifiedDiff(diff, { annotate: prov.annotate })) : '');
      }
      if (isActive(ses.status)) timer = setTimeout(() => load(false), 3000);
    } catch (err) {
      if (stopped || err?.status === 401) return;
      if (first) set(root, page({ title: 'Session', crumbs: h('a', { href: '/sessions' }, 'Sessions') }, errorState(err, () => load(true))));
      else timer = setTimeout(() => load(false), 6000); // a failed refresh keeps the screen and tries again
    }
  }
  load(true);
  return root;
}

function summary(ses, steps, active, refresh) {
  const res = ses.result || {};
  const req = ses.request || {};
  const live = isActive(ses.status);

  const cancel = live && can('operator') && h('button', {
    class: 'btn btn--danger', type: 'button', disabled: ses.cancel_requested,
    on: {
      click: async () => {
        const ok = await confirmDialog({
          title: 'Cancel this session?',
          message: 'The worker stops at its next step. Work already pushed or posted stays where it is.',
          confirmLabel: 'Cancel session', danger: true,
        });
        if (!ok) return;
        try {
          await api.post(`/sessions/${encodeURIComponent(ses.id)}/cancel`);
          toast('Cancel requested');
          refresh();
        } catch (err) { toastError(err); }
      },
    },
  }, ses.cancel_requested ? 'Cancel requested' : 'Cancel session');

  const facts = h('div', { class: 'facts' },
    fact('Status', status(ses.status), { text: true }),
    res.outcome && fact('Outcome', tag(words(res.outcome), outcomeKind(ses)), { text: true }),
    fact('Cost', money(ses.cost_usd)),
    fact('Tokens in / out', `${tokens(ses.tokens_in)} / ${tokens(ses.tokens_out)}`),
    fact('Duration', time(ses.started_at) ? duration(span(ses.started_at, ses.ended_at)) : '—'),
    fact('Steps', String(steps.length)),
    fact('Started', h('time', { datetime: ses.started_at, title: dateTime(ses.started_at || ses.created_at) },
      relative(time(ses.started_at) ? ses.started_at : ses.created_at)), { text: true }));

  // A read-only report anyone with its link can open (components/share.js).
  const share = shareButton(ses);
  const links = (res.pr_url || res.url || cancel || share) && h('div', { class: 'page__actions' },
    res.pr_url && externalLink(res.pr_url, `Pull request${res.pr_number ? ` #${res.pr_number}` : ''}`),
    res.url && !ses.request?.proposal_id && externalLink(res.url, 'Comment or thread'),
    share,
    cancel);
  // Make the outbound links look like buttons without touching their safety checks.
  links?.querySelectorAll('a').forEach((a) => a.classList.add('btn'));

  const main = h('div', null,
    ses.error && banner('error', 'The session failed', h('p', null, ses.error)),
    ses.status === 'waiting' && (res.plan?.status === 'pending'
      ? banner('warn', 'Waiting for the go-ahead on a plan', h('p', null, 'The session wrote a plan before changing any code. It continues once someone approves the plan below, or where it was posted.'))
      : banner('warn', 'Waiting for a person', h('p', null, 'The merge policy asked for approval in chat. The session continues once someone answers there.'))),
    ses.held ? banner('warn', 'Held back by a limit', h('p', null, `${ses.held.reason[0].toUpperCase()}${ses.held.reason.slice(1)}. `,
      ses.held.cap ? 'The session keeps its place in the queue and starts when one of those sessions ends.'
        : 'The session stays queued and is looked at again every 10 minutes, until the spend is back under the limit.'),
    h('a', { class: 'btn btn--small', href: '/settings/limits' }, 'Limits'))
      : ses.status === 'queued' && banner('', 'Queued', h('p', null, 'No worker has picked this session up yet.')),
    planPanel(ses, refresh),
    res.summary ? panel('Summary', null, markdown(res.summary))
      : !live && !ses.error && panel('Summary', null, h('p', { class: 'faint' }, 'The session left no summary.')),
    res.report && panel('Critic report', { meta: res.passed ? 'accepted' : 'not accepted' }, markdown(res.report)),
    pullRequests(res.pull_requests),
    followUps(ses),
    skillEngines(ses, steps),
    panel('Request', null, kv([
      // An alert's text is an error report with its stack trace, a red
      // branch's the output of its failed checks: folded.
      ['Asked', req.text && (req.alert || req.check
        ? h('details', null, h('summary', null, req.alert ? (req.title || 'The error report') : 'The output of the failed checks'),
          h('pre', { class: 'code code--plain' }, req.text))
        : h('span', null, req.text))],
      ['By', ses.actor || req.actor?.id],
      ['Trigger', `${triggerName(ses.trigger)}${ses.surface ? ` via ${ses.surface}` : ''}`],
      ['Alert', req.alert && alertRef(req.alert)],
      ['Failed check', req.check && h('span', null, req.check.url ? externalLink(req.check.url, req.check.name || 'check') : (req.check.name || 'check'),
        req.ref && [' on ', h('span', { class: 'mono' }, req.ref)],
        (req.check.sha || req.sha) && [' at ', h('span', { class: 'mono', title: req.check.sha || req.sha }, String(req.check.sha || req.sha).slice(0, 12))])],
      ['Repository', ses.repo && h('span', { class: 'mono' }, ses.repo)],
      ['Target', req.number ? `${req.is_pr ? 'Pull request' : 'Issue'} #${req.number}` : null],
      // A person's pull request was opened by no session.
      ['Follow-up of', req.follow_up && (req.follow_up.foreign
        ? h('span', null, `a person’s pull request, on its branch`, res.round ? `, round ${res.round}` : '')
        : h('span', null, 'the pull request of session ',
          h('a', { class: 'mono', href: `/sessions/${encodeURIComponent(req.follow_up.session)}` }, req.follow_up.session),
          res.round ? `, round ${res.round}` : ''))],
      ['Campaign', req.campaign && h('a', { class: 'mono', href: `/campaigns/${encodeURIComponent(req.campaign)}` }, req.campaign)],
      ['Skill asked for', req.skill && h('span', { class: 'mono' }, req.skill)],
      ['Engine asked for', req.engine && h('span', { class: 'mono' }, req.engine)],
      ['Mode', req.dry_run ? 'Dry run: nothing is pushed or posted' : null],
      ['Approval in chat', APPROVAL[res.approval] || res.approval || null],
      ['Draft', req.draft_id && h('a', { class: 'mono', href: `/skills/drafts/${encodeURIComponent(req.draft_id)}` }, req.draft_id)],
      ['Proposal', req.proposal_id && h('a', { class: 'mono', href: `/skills/proposals/${encodeURIComponent(req.proposal_id)}` }, req.proposal_id)],
      ['Branch', res.branch && h('span', { class: 'mono' }, res.branch)],
    ])));

  const outputs = Object.entries(res.outputs || {});
  const aside = h('div', null,
    res.risk && panel('Risk assessment', null, risk(res.risk)),
    outputs.length > 0 && panel('Outputs', { meta: 'values the skills declared' },
      h('dl', { class: 'kv' }, outputs.map(([k, v]) => [h('dt', { class: 'mono' }, k), h('dd', { class: 'mono' }, String(v))]))),
    panel('Ran with', { meta: 'config revisions in effect at start' }, ranWith(ses, active)));

  return h('div', null,
    h('div', { class: 'page__head' }, h('div', { class: 'page__titles' }, facts), links),
    h('div', { class: 'session-grid' }, main, aside));
}

// Which engine ran each skill of the session, from its subagent steps: a
// coding-agent CLI, or kōjō's own agent with the reason a CLI did not run it.
// Shown only when a skill was meant for a CLI (the step records an engine).
function skillEngines(ses, steps) {
  const runs = (steps || []).filter((s) => s.kind === 'subagent' && s.output && typeof s.output === 'object' && (s.output.engine || s.output.fallback));
  if (runs.length === 0) return null;
  return panel('Engine per skill', { meta: 'where each skill’s subagent ran' },
    h('ul', { class: 'vlist' }, runs.map((s) => h('li', null,
      h('span', { 'aria-hidden': 'true' }, '–'),
      h('span', null,
        h('a', { class: 'mono', href: `/sessions/${encodeURIComponent(ses.id)}?step=${encodeURIComponent(s.id)}` }, String(s.name || 'skill')), ' on ',
        h('span', { class: 'mono' }, String(s.output.engine || 'kojo')),
        s.output.fallback && [' ', tag('fell back to kojo', 'warn'), ' ', String(s.output.fallback)])))));
}

// The pull requests of a change across linked repositories, one per
// repository that changed. A session with one pull request has it in the
// page's actions already.
function pullRequests(list) {
  if (!Array.isArray(list) || list.length < 2) return null;
  return panel('Pull requests', { meta: `one per repository, ${list.length} in all` },
    // A .vlist item is a marker column and a content column.
    h('ul', { class: 'vlist' }, list.map((p) => h('li', null,
      h('span', { 'aria-hidden': 'true' }, '–'),
      h('span', null,
        h('span', { class: 'mono' }, String(p.repo || '')), ' ',
        externalLink(p.url, `#${p.number}`),
        p.draft && [' ', tag('draft', 'line')])))));
}

// What became of the session's pull requests afterwards: the follow-up
// rounds on each, by mention or failed check, and the commit each pushed.
// A follow-up session shows the rounds of the pull request it continued.
function followUps(ses) {
  const list = Array.isArray(ses.follow_ups) ? ses.follow_ups : [];
  if (list.length === 0) return null;
  return list.map((pr) => {
    const rounds = Array.isArray(pr.rounds) ? pr.rounds : [];
    // kōjō did not open a person's pull request: there is no opener to link.
    const title = pr.foreign ? `Follow-ups on a person’s pull request #${pr.number}` : `Follow-ups on #${pr.number}`;
    return panel(title, { meta: `${rounds.length} of ${pr.max_rounds} rounds` },
      h('p', { class: 'faint' },
        pr.url ? externalLink(pr.url, `Pull request #${pr.number}`) : `Pull request #${pr.number}`,
        pr.repo && [' in ', h('span', { class: 'mono' }, pr.repo)],
        pr.foreign
          ? [pr.branch && [', branch ', h('span', { class: 'mono' }, pr.branch)], '. kōjō commits to it and leaves its title, description and draft state to its author.']
          : [', opened by ',
            pr.opened_by === ses.id ? 'this session' : h('a', { class: 'mono', href: `/sessions/${encodeURIComponent(pr.opened_by)}` }, pr.opened_by), '.']),
      rounds.length === 0 ? h('p', { class: 'faint' }, 'No follow-up yet.')
        // A .vlist item is a marker column and a content column.
        : h('ol', { class: 'vlist' }, rounds.map((r) => h('li', null,
          h('span', { class: 'mono', 'aria-label': `Round ${r.round}` }, String(r.round)),
          h('span', null,
            r.session_id === ses.id ? h('strong', null, 'This session')
              : h('a', { href: `/sessions/${encodeURIComponent(r.session_id)}` }, `Round ${r.round}`),
            ' · ', r.trigger === 'check_failed' ? ['failed check ', h('span', { class: 'mono' }, r.check || '?')] : ['asked by ', r.actor || '?'],
            ' · ', r.outcome ? tag(words(r.outcome), roundKind(r)) : status(r.status, { short: true }),
            r.commit && [' ', h('span', { class: 'mono faint', title: r.commit }, String(r.commit).slice(0, 10))],
            ' ', h('time', { class: 'faint', datetime: r.created_at, title: dateTime(r.created_at) }, relative(r.created_at)))))));
  });
}

function roundKind(r) {
  if (r.outcome === 'pushed' || r.outcome === 'merged') return 'ok';
  if (r.status === 'failed' || String(r.outcome).startsWith('failed') || r.outcome === 'branch_moved') return 'warn';
  return 'line';
}

function risk(r) {
  const score = typeof r.score === 'number' ? Math.max(0, Math.min(1, r.score)) : null;
  const pin = h('span', { class: 'risk__pin' });
  if (score !== null) pin.style.left = `${score * 100}%`;
  const kind = r.level === 'high' ? 'fail' : r.level === 'medium' ? 'warn' : 'ok';
  return h('div', { class: 'risk' },
    h('div', null, tag(r.level || 'unknown', kind), score !== null && h('span', { class: 'mono' }, `  score ${score.toFixed(2)} of 1`)),
    score !== null && h('div', { class: 'risk__scale', role: 'img', 'aria-label': `Risk score ${score.toFixed(2)} on a scale from 0, safe, to 1, risky` }, pin),
    Array.isArray(r.reasons) && r.reasons.length > 0 && h('ul', { class: 'vlist' },
      r.reasons.map((x) => h('li', null, h('span', { 'aria-hidden': 'true' }, '–'), String(x)))));
}

// The revisions and skill versions the session started with. Each links to
// the history of its object; "changed since" marks ones no longer active.
function ranWith(ses, active) {
  const revs = Object.entries(ses.revisions || {}).sort(([a], [b]) => a.localeCompare(b));
  const shas = Object.entries(ses.skill_shas || {}).sort(([a], [b]) => a.localeCompare(b));
  if (revs.length === 0 && shas.length === 0) return h('p', { class: 'faint' }, 'Nothing recorded: the session has not started.');
  const row = (key, revId) => {
    // Keys are "scope/object", and a repository scope has slashes of its own.
    const m = /^(.*?)\/((?:settings|skill)\/[^/]+|[^/]+)$/.exec(key) || [null, '', key];
    const scope = m[1];
    const object = m[2];
    const slug = OBJECT_PAGE[object];
    const label = h('span', { class: 'mono' }, object, scope !== 'org' && h('span', { class: 'faint' }, ` (${scope})`));
    const changed = active && active.has(key) && active.get(key) !== revId;
    return h('li', { class: 'revlist__row' },
      slug ? h('a', { href: `/settings/${slug}?rev=${encodeURIComponent(revId)}${scope !== 'org' ? `&scope=${encodeURIComponent(scope)}` : ''}` }, label) : label,
      h('span', { class: 'nowrap' }, changed && [tag('changed since', 'warn'), ' '], h('span', { class: 'mono faint', title: revId }, shortId(revId))));
  };
  return h('div', null,
    revs.length > 0 && h('ul', { class: 'revlist' }, revs.map(([k, v]) => row(k, v))),
    shas.length > 0 && [
      h('p', { class: 'faint section__meta' }, 'Git-backed skills, by commit'),
      h('ul', { class: 'revlist' }, shas.map(([name, sha]) => h('li', { class: 'revlist__row' },
        h('span', { class: 'mono' }, name), h('span', { class: 'mono faint', title: sha }, String(sha).slice(0, 10))))),
    ]);
}
