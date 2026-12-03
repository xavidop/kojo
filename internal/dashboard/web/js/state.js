// Who is looking, and small shared lookups several screens need.

import { api } from './api.js';

export const ROLES = ['viewer', 'skill:edit', 'operator', 'admin'];

export const ROLE_HELP = {
  viewer: 'Browse sessions, skills, settings and history',
  'skill:edit': 'Create and edit skill drafts, run tests and evals',
  operator: 'Run sessions, activate and roll back skills, repositories, schedules, models and budgets',
  admin: 'Merge policy, egress and credential allowlists, access, limits per team and repository, source of truth',
};

export const app = {
  /** The answer of GET /me: identity, version, dev, forges, sandbox_driver, models_mode. */
  me: null,
};

export async function loadMe() {
  app.me = await api.get('/me');
  return app.me;
}

/** The highest role the viewer holds. */
export function topRole() {
  const roles = app.me?.identity?.roles || [];
  let best = -1;
  for (const r of roles) best = Math.max(best, ROLES.indexOf(r));
  return best >= 0 ? ROLES[best] : 'viewer';
}

/** Roles are a ladder: holding one grants everything below it. */
export function can(role) {
  return ROLES.indexOf(topRole()) >= ROLES.indexOf(role);
}

// Lookups that rarely change are fetched once per page load and shared.
const cache = new Map();
function once(key, load) {
  if (!cache.has(key)) {
    cache.set(key, load().catch((err) => {
      cache.delete(key);
      throw err;
    }));
  }
  return cache.get(key);
}

export function forget(key) {
  cache.delete(key);
}

/** Repositories: configured ones and the ones the forges can reach. */
export const repos = () => once('repos', () => api.get('/repos'));

/** Skill names and descriptions resolved for the org. */
export const orgSkills = () => once('skills', () => api.get('/skills').then((r) => r.skills || []));

/** Ids of the repositories the factory works on. */
export async function enabledRepoIds() {
  const r = await repos();
  return (r.repos || []).filter((x) => x.enabled).map((x) => x.id);
}
