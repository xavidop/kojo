// Memory: what the factory knows about how the team works, what it learned
// from reviews, and what each person asked it to remember for themselves.

import { h, externalLink, safeUrl } from '../dom.js';
import { api } from '../api.js';
import { navigate } from '../router.js';
import { can, enabledRepoIds } from '../state.js';
import { page, table, tag } from '../components/bits.js';
import { emptyState, loader } from '../components/states.js';
import { choice, field, selectInput, textArea, textInput } from '../components/form.js';
import { confirmDialog, openDialog } from '../components/dialog.js';
import { toast, toastError } from '../components/toast.js';
import { relative } from '../format.js';

const MAX = 4000;

// The views of the screen: whose memory, and where it came from.
const VIEWS = [
  { value: 'team', label: 'Team', params: {} },
  { value: 'lessons', label: 'Learned from reviews', params: { source: 'review:' } },
  { value: 'mine', label: 'Mine', params: { scope: 'mine' } },
];

export default function memory({ query }) {
  const q = query.get('q') || '';
  const repo = query.get('repo') || '';
  const skill = query.get('skill') || '';
  const view = VIEWS.find((v) => v.value === query.get('view')) || VIEWS[0];
  const mine = view.value === 'mine';
  const go = (next) => {
    const qs = new URLSearchParams();
    for (const [k, v] of Object.entries(next)) if (v && !(k === 'view' && v === 'team')) qs.set(k, v);
    const s = qs.toString();
    return navigate(`/memory${s ? `?${s}` : ''}`);
  };
  // Team memory is the operators' to change; your own is yours.
  const editable = (m) => (m.person ? true : can('operator'));

  const list = loader(() => api.get('/memory', { q, repo, skill, limit: 200, ...view.params }).then((r) => r.memories || []), (rows) => {
    if (rows.length === 0) {
      if (q || repo || skill) {
        return emptyState('Nothing matches', 'Try other words, or clear the search.',
          h('a', { class: 'btn', href: view.value === 'team' ? '/memory' : `/memory?view=${view.value}` }, 'Clear the search'));
      }
      if (mine) {
        return emptyState('Nothing saved for you yet',
          'Tell kōjō how you like to work ("keep my pull requests under 200 lines") in chat or in a mention, or add it here. Only your own requests see it.');
      }
      if (view.value === 'lessons') {
        return emptyState('No lessons yet',
          'When a maintainer reviews a pull request kōjō opened, what the review teaches about the repository is saved here and given to the skill the next time it runs.');
      }
      return emptyState('No memories yet', 'Agents save durable facts as they work, and you can add conventions by hand so every session starts with them.');
    }
    return table([
      {
        label: 'Memory', class: 'table__main',
        cell: (m) => [h('span', null, m.content), h('span', { class: 'table__sub' }, m.id)],
      },
      { label: 'Topic', cell: (m) => (m.topic ? tag(m.topic, 'line') : h('span', { class: 'faint' }, '—')) },
      !mine && { label: 'Skill', cell: (m) => (m.skill ? h('span', { class: 'mono' }, m.skill) : h('span', { class: 'faint' }, '—')) },
      {
        label: 'Applies to',
        cell: (m) => {
          if (m.repo) return h('span', { class: 'mono' }, m.repo);
          return h('span', { class: 'muted' }, m.person ? 'all your requests' : 'every repository');
        },
      },
      { label: 'Came from', cell: (m) => source(m) },
      q && { label: 'Match', class: 'num', cell: (m) => (typeof m.score === 'number' ? m.score.toFixed(2) : '') },
      { label: 'Saved', class: 'nowrap', cell: (m) => relative(m.created_at) },
      {
        label: h('span', { class: 'vh' }, 'Actions'), class: 'shrink',
        cell: (m) => editable(m) && h('button', {
          class: 'btn btn--quiet btn--small', type: 'button',
          on: {
            click: async () => {
              const ok = await confirmDialog({
                title: 'Delete this memory?',
                message: h('div', null, h('p', null, `“${m.content}”`),
                  h('p', { class: 'muted' }, m.person
                    ? 'Your sessions stop seeing it at once. This cannot be undone.'
                    : 'Sessions stop seeing it at once. This cannot be undone.')),
                confirmLabel: 'Delete memory', danger: true,
              });
              if (!ok) return;
              try {
                await api.del(`/memory/${encodeURIComponent(m.id)}`);
                toast('Memory deleted');
                list.refresh();
              } catch (err) { toastError(err); }
            },
          },
        }, 'Delete'),
      },
    ].filter(Boolean), rows, { caption: `${view.label} memories` });
  });

  let text = q;
  const repoSlot = h('span');
  enabledRepoIds().then((ids) => {
    repoSlot.replaceWith(field('Repository', selectInput([{ value: '', label: 'All' }, ...ids], repo, {
      name: 'repo', onChange: (v) => go({ view: view.value, q, repo: v, skill }).then(() => document.querySelector('.filters [name="repo"]')?.focus()),
    })));
  }).catch(() => repoSlot.remove());

  const viewTabs = h('nav', { class: 'filters', 'aria-label': 'Whose memory' },
    VIEWS.map((v) => h('a', {
      class: `btn btn--small${v.value === view.value ? ' btn--primary' : ' btn--quiet'}`,
      href: v.value === 'team' ? '/memory' : `/memory?view=${v.value}`,
      'aria-current': v.value === view.value ? 'page' : null,
    }, v.label)));

  const filters = h('form', {
    class: 'filters', role: 'search',
    on: { submit: (e) => { e.preventDefault(); go({ view: view.value, q: text.trim(), repo, skill }); } },
  },
  field('Search', textInput({ type: 'search', value: q, placeholder: 'how do we run integration tests', onChange: (v) => { text = v; } })),
  repoSlot,
  h('button', { class: 'btn', type: 'submit' }, 'Search'),
  (q || repo || skill) && h('a', { class: 'btn btn--quiet', href: view.value === 'team' ? '/memory' : `/memory?view=${view.value}` }, 'Clear'));

  const subs = {
    team: 'Conventions and past decisions the agents can look up. Search matches by meaning when an embedding model is configured, and by words otherwise.',
    lessons: 'What maintainers taught kōjō in reviews of its pull requests. Each lesson is given to the skill it concerns the next time it runs in that repository. Delete one that is wrong.',
    mine: 'What you asked kōjō to remember about how you work. Only sessions you start read it, and only you see it here.',
  };
  return page({
    title: 'Memory',
    sub: subs[view.value],
    actions: h('button', { class: 'btn btn--primary', type: 'button', on: { click: () => addDialog(() => list.refresh(), mine) } }, 'Add a memory'),
  }, viewTabs, filters, list);
}

// Where a memory came from: a session, a person who added it by hand, or a
// review of one of kōjō's pull requests (review:<number>:<reviewer>).
function source(m) {
  const text = String(m.source || '');
  if (text.startsWith('session:')) {
    const id = text.slice(8);
    return h('a', { href: `/sessions/${encodeURIComponent(id)}` }, 'a session');
  }
  if (text.startsWith('user:')) return h('span', null, 'added by ', text.slice(5));
  if (text.startsWith('review:')) {
    const [number, ...who] = text.slice(7).split(':');
    const reviewer = who.join(':');
    const label = `a review of #${number}${reviewer ? ` by ${reviewer}` : ''}`;
    // The URL came from a forge payload: only http(s) becomes a link.
    return safeUrl(m.url) ? externalLink(m.url, label) : h('span', null, label);
  }
  return text || '—';
}

async function addDialog(refresh, mineFirst) {
  const ids = await enabledRepoIds().catch(() => []);
  const team = can('operator');
  const m = { repo: '', topic: '', content: '', scope: mineFirst || !team ? 'personal' : 'team' };
  const count = h('span', { class: 'field__hint', role: 'status' }, `0 of ${MAX} characters`);
  openDialog({
    title: 'Add a memory',
    body: h('div', null,
      team
        ? choice('Who is it for?', [
          { value: 'team', label: 'The team', hint: 'Every session on the repository starts with it.' },
          { value: 'personal', label: 'Only me', hint: 'Only sessions you start read it, and only you see it.' },
        ], m.scope, { onChange: (v) => { m.scope = v; } })
        : h('p', { class: 'muted' }, 'This is saved for you: only sessions you start read it. Adding to team memory needs the operator role.'),
      h('div', { class: 'field' },
        [...field('What should the agents know?', textArea({
          rows: 4, required: true, maxlength: MAX, placeholder: 'Integration tests need Docker and are tagged integration; run them with make test-integration.',
          onChange: (v) => { m.content = v; count.textContent = `${v.length} of ${MAX} characters`; },
        })).childNodes],
        count),
      h('div', { class: 'fields' },
        field('Applies to', selectInput([{ value: '', label: 'Every repository' }, ...ids], '', { onChange: (v) => { m.repo = v; } })),
        field('Topic', textInput({ placeholder: 'testing', onChange: (v) => { m.topic = v.trim(); } }), { hint: 'Optional. One word helps when scanning the list.' }))),
    submitLabel: 'Add memory',
    onSubmit: async () => {
      if (!m.content.trim()) throw new Error('Write what the agents should know.');
      await api.post('/memory', { repo: m.repo, topic: m.topic, content: m.content.trim(), scope: m.scope });
      toast('Memory added');
      refresh();
    },
  });
}
