// Boot: find out who is looking, draw the shell, start the router. A 401 at
// any point replaces everything with the sign-in screen.

import { set } from './dom.js';
import { ApiError } from './api.js';
import { loadMe } from './state.js';
import { route, start } from './router.js';
import { shell } from './components/shell.js';
import { errorState } from './components/states.js';
import { signIn } from './screens/signin.js';

const root = document.getElementById('app');
let signedOut = false;

window.addEventListener('kojo:unauthorized', () => {
  if (signedOut) return;
  signedOut = true;
  signIn().then((node) => set(root, node));
});

route('/', () => import('./screens/overview.js'));
route('/sessions', () => import('./screens/sessions.js'));
route('/sessions/:id', () => import('./screens/session.js'));
route('/skills', () => import('./screens/skills.js'));
route('/skills/drafts/:id', () => import('./screens/studio.js'));
route('/skills/proposals/:id', () => import('./screens/proposal.js'));
route('/campaigns', () => import('./screens/campaigns.js'));
route('/campaigns/:id', () => import('./screens/campaign.js'));
route('/schedules', () => import('./screens/schedules.js'));
route('/evals', () => import('./screens/evals.js'));
route('/memory', () => import('./screens/memory.js'));
route('/memory/proposals/:id', () => import('./screens/curation.js'));
route('/audit', () => import('./screens/audit.js'));
route('/doctor', () => import('./screens/doctor.js'));
route('/settings', () => import('./screens/settings.js'));
route('/settings/config', () => import('./screens/configascode.js'));
route('/settings/:page', () => import('./screens/settings.js'));

async function boot() {
  try {
    await loadMe();
  } catch (err) {
    // A 401 already switched to the sign-in screen.
    if (!(err instanceof ApiError && err.status === 401)) set(root, errorState(err, boot));
    return;
  }
  const { node, outlet, setCurrent } = shell();
  set(root, node);
  start(outlet, { onNavigate: setCurrent });
}

boot();
