// The frame around every screen: the rail with the navigation, and the main
// region screens render into.

import { h } from '../dom.js';
import { app, topRole } from '../state.js';

const SETTINGS_PAGES = [
  ['repos', 'Repositories'],
  ['models', 'Models & budgets'],
  ['limits', 'Limits'],
  ['merge-policy', 'Merge policy'],
  ['egress', 'Egress & credentials'],
  ['activation', 'Activation'],
  ['skills-source', 'Skills source'],
  ['access', 'Access'],
  ['memory', 'Memory'],
  ['self-improvement', 'Self-improvement'],
  ['knowledge', 'Knowledge'],
  ['plan', 'Plan first'],
  ['reports', 'Reports'],
  ['agents', 'Agents'],
  ['mcp', 'MCP servers'],
  ['config', 'Export & apply'],
];

const NAV = [
  ['Work', [['/', 'Overview'], ['/sessions', 'Sessions'], ['/campaigns', 'Campaigns'], ['/schedules', 'Schedules']]],
  ['Skills', [['/skills', 'Skills'], ['/evals', 'Evals'], ['/memory', 'Memory']]],
  ['Settings', SETTINGS_PAGES.map(([slug, label]) => [`/settings/${slug}`, label])],
  ['Records', [['/audit', 'Audit log'], ['/doctor', 'Doctor']]],
];

export function shell() {
  const me = app.me;
  const links = [];
  const nav = h('nav', { class: 'rail__nav', id: 'rail-nav', 'aria-label': 'Main' },
    NAV.map(([label, items]) => h('div', { class: 'rail__group' },
      h('div', { class: 'rail__label' }, label),
      h('ul', null, items.map(([href, text]) => {
        const a = h('a', { class: 'rail__link', href }, text);
        links.push(a);
        return h('li', null, a);
      })))));

  const who = me.identity?.name || me.identity?.email || me.identity?.subject || 'Signed in';
  const foot = h('div', { class: 'rail__foot' },
    h('div', { class: 'rail__who', title: me.identity?.email || '' }, who),
    h('div', null, topRole(), me.dev && ' (dev mode)'),
    h('div', { class: 'rail__env' },
      h('div', null, `sandbox ${me.sandbox_driver || '—'}`),
      h('div', null, `models ${me.models_mode || '—'}`),
      h('div', null, `kōjō ${me.version || ''}`)),
    !me.dev && h('div', null, h('a', { href: '/auth/logout' }, 'Sign out')));

  const rail = h('header', { class: 'rail' });
  const menu = h('button', {
    class: 'menu-btn', type: 'button', 'aria-expanded': 'false', 'aria-controls': 'rail-nav',
    on: {
      click: () => {
        const open = rail.classList.toggle('is-open');
        menu.setAttribute('aria-expanded', String(open));
      },
    },
  }, 'Menu');
  rail.append(
    h('a', { class: 'rail__brand', href: '/', 'aria-label': 'kōjō overview' },
      h('img', { src: '/assets/logo-mark-white.svg', alt: '', width: 26, height: 26 }), 'kōjō'),
    menu, nav, foot);

  const outlet = h('main', { class: 'main', id: 'main' });
  const node = h('div', { class: 'shell' },
    h('a', { class: 'skip', href: '#main', on: { click: (e) => { e.preventDefault(); outlet.querySelector('h1')?.focus(); } } }, 'Skip to content'),
    rail, outlet);

  function setCurrent(path) {
    // The longest matching href wins, so /sessions/abc marks "Sessions".
    let best = null;
    for (const a of links) {
      const href = a.getAttribute('href');
      const hit = href === '/' ? path === '/' : path === href || path.startsWith(`${href}/`);
      if (hit && (!best || href.length > best.getAttribute('href').length)) best = a;
    }
    if (path === '/settings') best = links.find((a) => a.getAttribute('href') === '/settings/repos');
    for (const a of links) {
      if (a === best) a.setAttribute('aria-current', 'page'); else a.removeAttribute('aria-current');
    }
    // On a phone the menu closes after choosing a destination.
    rail.classList.remove('is-open');
    menu.setAttribute('aria-expanded', 'false');
  }

  return { node, outlet, setCurrent };
}
