// Modal dialogs on the native <dialog>: it traps focus, closes on Escape and
// restores focus to the opener.

import { h, uid } from '../dom.js';
import { appLink, landed, navigate } from '../router.js';

/**
 * Opens a modal form. onSubmit may return a promise; while it runs the
 * buttons are disabled, and if it throws the message is shown in the dialog
 * and the dialog stays open. Returning false keeps it open too.
 */
export function openDialog({ title, body, submitLabel = 'Save', cancelLabel = 'Cancel', danger, wide, onSubmit }) {
  const titleId = uid('dlg');
  const error = h('p', { class: 'field__error', role: 'alert', hidden: true });
  const submit = onSubmit && h('button', { class: `btn ${danger ? 'btn--danger' : 'btn--primary'}`, type: 'submit' }, submitLabel);
  const cancel = h('button', { class: 'btn', type: 'button', on: { click: () => dlg.close() } }, onSubmit ? cancelLabel : 'Close');
  const form = h('form', { class: 'dialog__form', method: 'dialog' },
    h('div', { class: 'dialog__head' }, h('h2', { class: 'dialog__title', id: titleId }, title)),
    h('div', { class: 'dialog__body' }, body, error),
    h('div', { class: 'dialog__foot' }, cancel, submit));
  const dlg = h('dialog', { class: `dialog${wide ? ' dialog--wide' : ''}`, 'aria-labelledby': titleId }, form);

  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    if (!onSubmit) return dlg.close();
    error.hidden = true;
    submit.disabled = true;
    cancel.disabled = true;
    try {
      if (await onSubmit() !== false) dlg.close();
    } catch (err) {
      error.textContent = err?.message || String(err);
      error.hidden = false;
    } finally {
      submit.disabled = false;
      cancel.disabled = false;
    }
  });
  dlg.addEventListener('close', () => dlg.remove());
  // A link to another page of the dashboard, which the router follows in
  // place (the router's own rule, appLink), takes the dialog away with the
  // page it was opened on, once the page has changed: a page with unsaved
  // changes whose person stays keeps its dialog. The new page drew while
  // the dialog made it inert, so it could not take focus, and closing
  // gives focus back to an opener that is gone: landed() then puts it on
  // the new page's heading, as a navigation without a dialog does.
  dlg.addEventListener('click', (e) => {
    const to = appLink(e, window.location.href);
    if (!to) return;
    e.preventDefault();
    navigate(to).then((went) => {
      if (!went) return;
      dlg.close();
      landed();
    });
  });
  document.body.append(dlg);
  dlg.showModal();
  return dlg;
}

/** Asks before something that is hard to undo. Resolves true when confirmed. */
export function confirmDialog({ title, message, confirmLabel, danger = false }) {
  return new Promise((resolve) => {
    let ok = false;
    const dlg = openDialog({
      title,
      body: typeof message === 'string' ? h('p', null, message) : message,
      submitLabel: confirmLabel,
      danger,
      onSubmit: () => { ok = true; },
    });
    dlg.addEventListener('close', () => resolve(ok));
  });
}
