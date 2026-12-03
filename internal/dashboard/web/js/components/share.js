// Sharing a session's report: a read-only, redacted page of the session
// that anyone with the link can open without signing in. settings/reports
// decides which sessions may have one; the server says why when it refuses.

import { h } from '../dom.js';
import { api } from '../api.js';
import { can } from '../state.js';
import { confirmDialog, openDialog } from './dialog.js';
import { toast, toastError } from './toast.js';
import { dateTime } from '../format.js';

/** The Share button of a session's page, for operators. */
export function shareButton(ses) {
  if (!can('operator') || !ses.repo) return null;
  return h('button', { class: 'btn', type: 'button', on: { click: () => share(ses.id) } }, 'Share');
}

async function share(id) {
  const path = `/sessions/${encodeURIComponent(id)}/report`;
  let link;
  try {
    link = await api.post(path);
  } catch (err) {
    if (err.forbidden || err.status === 503) {
      openDialog({ title: 'This session cannot be shared', body: h('p', null, err.message) });
      return;
    }
    toastError(err);
    return;
  }
  const input = h('input', {
    class: 'input input--mono share__link', type: 'text', readOnly: true, value: link.url, 'aria-label': 'Link to the report',
    on: { focus: (e) => e.target.select() },
  });
  const copy = h('button', {
    class: 'btn btn--primary', type: 'button',
    on: {
      click: async () => {
        try {
          await navigator.clipboard.writeText(link.url);
          toast('Link copied');
        } catch {
          input.focus();
          input.select();
        }
      },
    },
  }, 'Copy link');
  let dlg = null;
  const revoke = can('admin') && h('button', {
    class: 'btn btn--danger', type: 'button',
    on: {
      click: async () => {
        const ok = await confirmDialog({
          title: 'Revoke every link to this report?',
          message: 'Every link made so far stops working, the ones in pull request descriptions included. A link made afterwards works.',
          confirmLabel: 'Revoke links', danger: true,
        });
        if (!ok) return;
        try {
          await api.del(path);
          toast('Links revoked');
          dlg?.close();
        } catch (err) { toastError(err); }
      },
    },
  }, 'Revoke all links');
  dlg = openDialog({
    title: 'Share a read-only report',
    body: h('div', { class: 'share' },
      h('p', null, 'Anyone with this link can read a report of this session without signing in, until ',
        h('strong', null, dateTime(link.expires_at)), '. It shows the tool calls and commands, the goal critic’s verdict, the risk assessment and the change with the step that wrote each block. Prompts, model text, memory, messages and sandbox details are left out.'),
      h('div', { class: 'share__row' }, input, copy),
      h('p', { class: 'faint' }, 'Each Share makes a new link and is audited. ',
        revoke ? 'Revoking ends every link made so far.' : 'An admin can revoke every link made so far.'),
      revoke && h('div', null, revoke)),
  });
}
