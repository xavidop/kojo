// Shown when the API answers 401. GET /api/v1/auth needs no session and says
// whether an identity provider is configured.

import { h } from '../dom.js';

export async function signIn() {
  let info = null;
  try {
    const res = await fetch('/api/v1/auth', { headers: { Accept: 'application/json' } });
    if (res.ok) info = await res.json();
  } catch {
    // Without the answer the screen still explains what to do.
  }
  // The login URL comes from our own server, but only a same-origin path is followed.
  const login = typeof info?.login_url === 'string' && info.login_url.startsWith('/') && !info.login_url.startsWith('//')
    ? info.login_url : '/auth/login';

  return h('main', { class: 'signin' },
    h('div', { class: 'signin__card' },
      h('div', { class: 'signin__brand' },
        h('img', { class: 'signin__mark--light', src: '/assets/logo-mark.svg', alt: '', width: 40, height: 40 }),
        h('img', { class: 'signin__mark--dark', src: '/assets/logo-mark-white.svg', alt: '', width: 40, height: 40 }),
        h('h1', { class: 'page__title' }, 'Sign in to kōjō')),
      info?.oidc
        ? [
          h('p', { class: 'muted' }, 'Your session ended or has not started. Sign in with your organisation’s identity provider to continue.'),
          h('div', null, h('a', { class: 'btn btn--primary', href: login }, 'Sign in')),
        ]
        : [
          h('p', { class: 'muted' }, info
            ? 'This kōjō has no identity provider configured, so the dashboard cannot sign you in. An administrator sets server.auth.oidc in kojo.yaml; API tokens keep working for the CLI.'
            : 'The server did not answer. Check that kōjō is running, then reload.'),
          h('div', null, h('button', { class: 'btn', type: 'button', on: { click: () => window.location.reload() } }, 'Reload')),
        ],
      info?.version && h('p', { class: 'faint mono' }, `kōjō ${info.version}`)));
}
