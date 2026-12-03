// Loading, empty and error states, and the wrapper that moves a region
// through them.

import { h, set } from '../dom.js';

export function loadingState(text = 'Loading…') {
  return h('div', { class: 'state', role: 'status' }, h('span', { class: 'spinner', 'aria-hidden': 'true' }), text);
}

export function emptyState(title, hint, ...actions) {
  return h('div', { class: 'state' },
    h('p', { class: 'state__title' }, title),
    hint && h('p', { class: 'state__hint' }, hint),
    actions.length > 0 && h('div', { class: 'state__actions' }, actions));
}

/** What went wrong, in the server's words, and a way to try again. */
export function errorState(err, retry) {
  const forbidden = err?.status === 403;
  const title = forbidden ? 'Your role does not allow this' : err?.status === 404 ? 'Not found' : 'This did not load';
  const hint = err?.status === 404 ? 'It may have been deleted, or the link is wrong.' : (err?.message || String(err));
  return h('div', { class: 'state state--error', role: 'alert' },
    h('p', { class: 'state__title' }, title),
    h('p', { class: 'state__hint' }, hint),
    retry && !forbidden && h('div', { class: 'state__actions' },
      h('button', { class: 'btn', type: 'button', on: { click: retry } }, 'Try again')));
}

/**
 * A region that loads data and renders it. Returns the element; call
 * el.refresh() to load again (quietly: the old content stays until the new
 * data is in, so polling does not flash).
 */
export function loader(fetcher, render, { loadingText } = {}) {
  const el = h('div', { class: 'loader' });
  let loaded = false;
  let run = 0;
  el.refresh = async () => {
    const mine = ++run;
    if (!loaded) set(el, loadingState(loadingText));
    try {
      const data = await fetcher();
      if (mine !== run) return;
      set(el, render(data));
      loaded = true;
    } catch (err) {
      if (mine !== run || err?.name === 'AbortError' || err?.status === 401) return;
      // A failed background refresh keeps what is on screen.
      if (!loaded) set(el, errorState(err, el.refresh));
    }
  };
  el.refresh();
  return el;
}

/** An inline message box. kind: error, warn, ok or '' (neutral). */
export function banner(kind, title, body, ...actions) {
  return h('div', { class: `banner${kind ? ` banner--${kind}` : ''}`, role: kind === 'error' ? 'alert' : 'status' },
    h('div', { class: 'banner__body' },
      title && h('p', { class: 'banner__title' }, title),
      body),
    actions.length > 0 && h('div', { class: 'banner__actions' }, actions));
}
