// Pieces the campaign screens share: a campaign's status and what chose its
// repositories.

import { h } from '../dom.js';
import { status, tag } from './bits.js';

export const CAMPAIGN_STATUSES = ['pending', 'running', 'paused', 'done', 'cancelled'];

/** The status, with why a paused campaign is paused. */
export function campaignStatusText(c) {
  if (c.status === 'pending') return 'Awaiting confirmation';
  if (c.status === 'paused') {
    return { cost: 'Paused at its bound', bound: 'Paused: cost not bounded' }[c.paused] || 'Paused after its pilot';
  }
  return { running: 'Running', done: 'Done', cancelled: 'Cancelled' }[c.status] || c.status;
}

export function campaignStatusTag(c) {
  if (c.status === 'running') return status('running');
  const kind = { pending: 'warn', paused: 'warn', done: 'ok' }[c.status] || 'line';
  return tag(campaignStatusText(c), kind);
}

/** "github/acme/svc-*, team platform, 2 listed": what the person asked for. */
export function selectorText(sel = {}) {
  const parts = [];
  if (sel.match) parts.push(sel.match);
  if (sel.team) parts.push(`team ${sel.team}`);
  if (sel.repos?.length) parts.push(sel.repos.length === 1 ? sel.repos[0] : `${sel.repos.length} listed`);
  return parts.join(', ');
}

/** A pull request's state, as the forge's events last said. */
export function prStateTag(state) {
  if (!state) return null;
  return tag(state, { merged: 'ok', open: 'ink', closed: 'line' }[state] || 'line');
}

/** True while a campaign can still change on its own. */
export function campaignLive(c) {
  return c.status === 'running' || (c.rows || []).some((r) => ['queued', 'running', 'waiting'].includes(r.status));
}

export function bound(c) {
  return c.max_cost_usd ? c.max_cost_usd : c.estimate?.max_cost_usd;
}

export const repoCell = (repo) => h('span', { class: 'mono' }, repo);
