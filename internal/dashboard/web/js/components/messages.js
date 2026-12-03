// What people told a session while it worked, and the form an operator
// sends one with. The text is shown as it was written, never as Markdown:
// it came from outside. The element is built once and updated in place, so
// the page's refresh never takes away what someone is typing.

import { h, set, externalLink, uid } from '../dom.js';
import { api } from '../api.js';
import { can } from '../state.js';
import { section, tag } from './bits.js';
import { toast, toastError } from './toast.js';
import { dateTime, relative } from '../format.js';

const MAX = 4000;

// Where a message was written.
function origin(m) {
  if (m.number) return `${m.is_pr ? 'pull request' : 'issue'} #${m.number} on ${m.surface}`;
  if (m.thread) return `${m.surface} thread`;
  if (m.surface === 'cli') return 'kojo CLI';
  if (m.surface === 'mcp') return 'MCP';
  return m.surface || 'dashboard';
}

// Who read it: the orchestrator, or the skill whose subagent did.
function reader(to) {
  if (!to) return '';
  return to.startsWith('subagent:') ? `the ${to.slice(9)} subagent` : `the ${to}`;
}

function state(m) {
  switch (m.status) {
    case 'delivered':
      return h('span', { title: m.delivered_at ? `Read ${dateTime(m.delivered_at)}` : null },
        tag(`read by ${reader(m.delivered_to)}`.trim(), 'ok'));
    case 'unread':
      return tag('not read: the work ended first', 'line');
    default:
      return tag('waiting for the next step', 'warn');
  }
}

function item(m) {
  return h('li', { class: 'msg' },
    h('div', { class: 'msg__head' },
      h('b', null, m.author?.name || m.author?.id || 'someone'),
      h('span', null, `via ${origin(m)}`),
      h('time', { datetime: m.created_at, title: dateTime(m.created_at) }, relative(m.created_at)),
      m.url && externalLink(m.url, 'comment'),
      h('span', { class: 'msg__state' }, state(m))),
    h('p', { class: 'msg__text' }, m.text || ''));
}

/**
 * messages(sessionId, refresh) returns { el, update(data) }. data is the
 * answer of GET /sessions/{id}/messages; null hides the section.
 */
export function messages(sessionId, refresh) {
  const el = h('div');
  const list = h('ol', { class: 'msgs' });
  const note = h('p', { class: 'faint' });
  const areaId = uid('msg');
  const count = h('span', { class: 'field__hint', role: 'status' }, `0 of ${MAX} characters`);
  const area = h('textarea', {
    class: 'textarea', id: areaId, rows: 3, maxlength: MAX,
    placeholder: 'A correction or a detail, for example: keep the old endpoint working until the next release.',
    on: { input: () => { count.textContent = `${area.value.length} of ${MAX} characters`; } },
  });
  const send = h('button', { class: 'btn btn--primary', type: 'submit' }, 'Send');
  const form = h('form', {
    class: 'msg-form',
    on: {
      submit: async (e) => {
        e.preventDefault();
        const text = area.value.trim();
        if (!text) { area.focus(); return; }
        send.disabled = true;
        try {
          await api.post(`/sessions/${encodeURIComponent(sessionId)}/messages`, { text });
          area.value = '';
          count.textContent = `0 of ${MAX} characters`;
          toast('Passed to the session: its next step reads it');
          refresh();
        } catch (err) {
          toastError(err);
        } finally {
          send.disabled = false;
        }
      },
    },
  },
  h('label', { class: 'field__label', htmlFor: areaId }, 'Tell the session'),
  area,
  h('div', { class: 'msg-form__foot' },
    h('span', { class: 'field__hint' },
      'Its next step reads this as guidance from a maintainer. It cannot change a skill\'s goals, constraints or limits, and it does not stop the session: Cancel session does.'),
    h('span', { class: 'msg-form__send' }, count, send)));
  let built = false;

  return {
    el,
    update(data) {
      const msgs = Array.isArray(data?.messages) ? data.messages : [];
      const open = !!data?.takes_messages && can('operator');
      if (msgs.length === 0 && !open) {
        if (built) { set(el, ''); built = false; }
        return;
      }
      if (!built) {
        set(el, section('Messages', { meta: 'what people told the session while it worked' }, list, note, form));
        built = true;
      }
      set(list, msgs.map(item));
      list.hidden = msgs.length === 0;
      form.hidden = !open;
      note.hidden = open;
      note.textContent = open ? '' : `It takes no more messages: ${data?.closed_because || 'it is over'}.`;
    },
  };
}
