// The history of one config object: its revisions, a diff for the selected
// one, and rollback. Nothing is ever deleted, so a rollback can itself be
// rolled back.

import { h, set } from '../dom.js';
import { api } from '../api.js';
import { tag } from './bits.js';
import { emptyState, errorState, loadingState } from './states.js';
import { confirmDialog } from './dialog.js';
import { toast, toastError } from './toast.js';
import { proposalToast } from './factory.js';
import { textDiff } from './diff.js';
import { stableJson } from './json.js';
import { dateTime, relative, shortId } from '../format.js';

/**
 * scope, object: what to list. canRollback: whether the viewer's role allows it.
 * selected: a revision id to open first. onRolledBack: called after a rollback.
 */
export function history({ scope, object, canRollback, selected, onRolledBack, noun = 'setting' }) {
  const body = h('div', null, loadingState('Loading history…'));
  const el = h('aside', { class: 'panel history', 'aria-label': 'History' },
    h('div', { class: 'panel__head' }, h('h2', { class: 'panel__title' }, 'History'),
      h('span', { class: 'panel__meta' }, 'every saved revision, newest first')),
    body);
  let current = selected || null;

  async function load() {
    let revisions;
    try {
      revisions = (await api.get('/revisions', { scope, object, limit: 50 })).revisions || [];
    } catch (err) {
      if (err?.status !== 401) set(body, errorState(err, load));
      return;
    }
    if (revisions.length === 0) {
      set(body, emptyState('No revisions yet', `Saving this ${noun} creates the first one.`));
      return;
    }
    const active = revisions.find((r) => r.active);
    const diffBox = h('div');
    const buttons = new Map();

    const show = (rev) => {
      current = rev.id;
      for (const [id, b] of buttons) b.setAttribute('aria-pressed', String(id === rev.id));
      if (rev.active) {
        const parent = revisions.find((r) => r.id === rev.parent_id);
        set(diffBox, h('div', { class: 'history__diff' },
          h('p', null, tag('active', 'ok'), ' This revision is in effect.'),
          parent ? [h('p', { class: 'faint' }, 'What it changed from the revision before it:'),
            textDiff(stableJson(parent.content), stableJson(rev.content), { name: object, same: 'Same content as the revision before it.' })]
            : h('p', { class: 'faint' }, 'It is the first revision.')));
        return;
      }
      set(diffBox, h('div', { class: 'history__diff' },
        h('p', { class: 'faint' }, 'What rolling back to this revision would change:'),
        active ? textDiff(stableJson(active.content), stableJson(rev.content), { name: object, same: 'Same content as the active revision.' }) : null,
        canRollback
          ? h('div', null, h('button', { class: 'btn', type: 'button', on: { click: () => rollback(rev) } }, 'Roll back to this revision'))
          : h('p', { class: 'faint' }, 'Rolling back needs a role that may change this.')));
    };

    const list = h('div', { class: 'history__list' }, revisions.map((rev) => {
      const b = h('button', {
        class: 'history__item', type: 'button', 'aria-pressed': 'false',
        on: { click: () => show(rev) },
      },
      h('span', { class: 'history__top' },
        h('span', { class: 'history__msg' }, rev.message || '(no message)'),
        rev.active && tag('active', 'ok')),
      h('span', { class: 'history__meta' }, `${rev.author || 'unknown'}, `,
        h('time', { datetime: rev.created_at, title: dateTime(rev.created_at) }, relative(rev.created_at)),
        ' ', h('span', { class: 'mono', title: rev.id }, shortId(rev.id))));
      buttons.set(rev.id, b);
      return b;
    }));
    set(body, list, diffBox);
    const first = revisions.find((r) => r.id === current);
    if (first) {
      show(first);
      buttons.get(first.id).scrollIntoView({ block: 'nearest' });
    }
  }

  async function rollback(rev) {
    const ok = await confirmDialog({
      title: 'Roll back to this revision?',
      message: h('div', null,
        h('p', null, `“${rev.message || '(no message)'}” by ${rev.author || 'unknown'}, ${relative(rev.created_at)}, becomes the active revision.`),
        h('p', { class: 'muted' }, 'It applies at once to sessions that start from now on. The current revision stays in the history, so this can be undone the same way.')),
      confirmLabel: 'Roll back',
    });
    if (!ok) return;
    try {
      // A setting a repository keeps in .factory/ is rolled back by a pull request.
      const r = await api.post(`/revisions/${encodeURIComponent(rev.id)}/activate`);
      if (!proposalToast(r)) toast(r?.git_managed ? 'Nothing changed: the file already holds this.' : 'Rolled back');
      if (onRolledBack) onRolledBack();
    } catch (err) { toastError(err); }
  }

  load();
  return el;
}
