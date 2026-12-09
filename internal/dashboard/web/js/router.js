// Client-side routing on the History API. The server answers every unknown
// path with index.html, so each route survives a reload.

import { set } from './dom.js';

const routes = [];
let outlet = null;
let cleanups = [];
let onChange = () => {};
// Screens load asynchronously; a slow one must not paint over a newer one.
let generation = 0;

/** route('/sessions/:id', () => import('./screens/session.js')) */
export function route(pattern, load) {
  const names = [];
  const re = new RegExp('^' + pattern.replace(/:[a-z]+/gi, (m) => {
    names.push(m.slice(1));
    return '([^/]+)';
  }) + '/?$');
  routes.push({ re, names, load });
}

function match(path) {
  for (const r of routes) {
    const m = r.re.exec(path);
    if (m) {
      const params = {};
      r.names.forEach((n, i) => { params[n] = decodeURIComponent(m[i + 1]); });
      return { route: r, params };
    }
  }
  return null;
}

/** Registers work to undo when the current screen is left (timers, listeners). */
export function onLeave(fn) {
  cleanups.push(fn);
}

// A screen with unsaved work sets a guard; it returns false to stay put.
let guard = null;
// The address shown, put back when the person stays; render() sets it. The
// module reads no window when it loads, so Node can import it (the tests of
// appLink, and of the settings forms, which import the dialogs).
let currentUrl = '';

/** fn() is asked before the screen is left; return false to cancel. Cleared on leaving. */
export function setLeaveGuard(fn) {
  guard = fn;
}

function mayLeave() {
  return !guard || guard() !== false;
}

function leave() {
  guard = null;
  for (const fn of cleanups.splice(0)) {
    try { fn(); } catch (err) { console.error(err); }
  }
}

async function render() {
  const mine = ++generation;
  leave();
  const { pathname, search } = window.location;
  currentUrl = pathname + search;
  onChange(pathname);
  const found = match(pathname);
  const ctx = { params: found?.params || {}, query: new URLSearchParams(search), path: pathname };
  let node;
  try {
    const mod = await (found ? found.route.load() : import('./screens/notfound.js'));
    if (mine !== generation) return;
    node = mod.default(ctx);
  } catch (err) {
    if (mine !== generation) return;
    console.error(err);
    const { errorState } = await import('./components/states.js');
    node = errorState(err, () => render());
  }
  set(outlet, node);
  window.scrollTo(0, 0);
  landed();
}

/**
 * Names the tab after the page's heading and moves focus to it, so keyboard
 * and screen-reader users land on the content, not on the link they just
 * followed. Screens whose heading only appears after loading call it then.
 */
export function landed() {
  const h1 = outlet?.querySelector('h1');
  if (!h1) return;
  h1.tabIndex = -1;
  document.title = `${h1.textContent} | kōjō`;
  // Do not pull focus away from a control the user is already working in.
  if (!outlet.contains(document.activeElement) || document.activeElement === document.body) h1.focus({ preventScroll: true });
}

/** Goes to the page at to. Resolves true once it is shown, false when the person stayed (a leave guard). */
export function navigate(to, { replace = false } = {}) {
  if (!mayLeave()) return Promise.resolve(false);
  if (replace) window.history.replaceState(null, '', to);
  else window.history.pushState(null, '', to);
  return render().then(() => true);
}

/**
 * The address in the dashboard a click on a link goes to, which the router
 * follows in place, or null when the click is the browser's: one another
 * handler took (default prevented), not with the main button or with a
 * modifier key, not on a link, on a link with a target or a download, to
 * another origin, or to the server's own /api/ and /auth/ paths. here is
 * the page's address.
 */
export function appLink(e, here) {
  if (!e || e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return null;
  const a = e.target?.closest?.('a[href]');
  if (!a || a.target || a.hasAttribute('download')) return null;
  const base = new URL(here);
  const url = new URL(a.href, base);
  if (url.origin !== base.origin || url.pathname.startsWith('/api/') || url.pathname.startsWith('/auth/')) return null;
  return url.pathname + url.search;
}

export function start(el, { onNavigate } = {}) {
  outlet = el;
  if (onNavigate) onChange = onNavigate;
  window.addEventListener('popstate', () => {
    if (mayLeave()) render();
    else window.history.pushState(null, '', currentUrl); // stay: put the address back
  });
  // Plain same-origin links become client-side navigations.
  document.addEventListener('click', (e) => {
    const to = appLink(e, window.location.href);
    if (!to) return;
    e.preventDefault();
    navigate(to);
  });
  return render();
}
