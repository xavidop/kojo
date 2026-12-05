// Short confirmations, announced politely to screen readers.

import { h } from '../dom.js';

let region = null;

export function toast(message, kind) {
  if (!region) {
    region = h('div', { class: 'toasts', role: 'status', 'aria-live': 'polite' });
    document.body.append(region);
  }
  // A modal <dialog> sits in the top layer; the region must be inside it to show.
  const host = document.querySelector('dialog[open]') || document.body;
  if (region.parentNode !== host) {
    host.append(region);
    // A toast raised as a dialog closes (a form that saved) outlives it.
    if (host !== document.body) {
      host.addEventListener('close', () => { if (region.parentNode !== document.body) document.body.append(region); }, { once: true });
    }
  }
  const el = h('div', { class: `toast${kind === 'error' ? ' toast--error' : ''}` }, message);
  region.append(el);
  setTimeout(() => el.remove(), kind === 'error' ? 8000 : 4000);
}

/** Shows an API error as a toast: the server's message says what to do. */
export function toastError(err) {
  if (err?.status === 401 || err?.name === 'AbortError') return;
  toast(err?.message || String(err), 'error');
}
