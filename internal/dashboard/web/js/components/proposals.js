// Pieces shared by the screens that show changes kōjō proposed to its own
// skills: the proposal page, Skills and the studio.

import { h } from '../dom.js';
import { api } from '../api.js';
import { tag } from './bits.js';
import { banner } from './states.js';
import { field, textArea } from './form.js';
import { openDialog } from './dialog.js';
import { toast } from './toast.js';

const STATUS = {
  proposing: ['being written', 'signal'],
  evaluating: ['being measured', 'signal'],
  ready: ['ready for review', 'warn'],
  approved: ['approved', 'ok'],
  rejected: ['rejected', 'line'],
  did_not_hold_up: ['did not hold up', 'fail'],
  refused: ['refused', 'fail'],
  nothing_to_propose: ['nothing to propose', 'line'],
  failed: ['failed', 'fail'],
};

/** A proposal is open while it is written, measured or waiting for a person. */
export function isOpenProposal(status) {
  return status === 'proposing' || status === 'evaluating' || status === 'ready';
}

export function proposalStatusTag(status) {
  const [text, kind] = STATUS[status] || [String(status || 'unknown').replace(/_/g, ' '), 'line'];
  return tag(text, kind);
}

/** Marks a draft or a proposal as written by kōjō, not by a person. */
export function proposedByKojo() {
  return tag('proposed by kōjō', 'signal');
}

export function proposalHref(id) {
  return `/skills/proposals/${encodeURIComponent(id)}`;
}

/**
 * The goal changes that make a proposal easier to pass than the version in
 * use, found by comparing the two. They are allowed, and must be read before
 * approving, so they are never folded away.
 */
export function loosensBanner(list) {
  if (!list || list.length === 0) return null;
  return banner('warn', `It loosens the bar in ${list.length} way${list.length === 1 ? '' : 's'}`,
    h('div', null,
      h('ul', null, list.map((item) => h('li', null, item))),
      h('p', null, 'kōjō found these by comparing the proposed goals with the ones in use, not by asking the model. Approve only if the evidence shows the goal itself was wrong.')));
}

/** Asks for an optional reason and rejects the proposal. */
export function rejectProposal(p, onDone) {
  let reason = '';
  openDialog({
    title: `Reject the proposed change to ${p.skill}?`,
    body: h('div', { class: 'formgrid' },
      h('p', null, 'Its draft is deleted. The proposal stays in the record, and the same change is not proposed again.'),
      field('Why (optional)', textArea({ rows: 3, autofocus: true, placeholder: 'Too vague: say which labels to use.', onChange: (v) => { reason = v; } }),
        { hint: 'The next proposal for this skill is shown it.' })),
    submitLabel: 'Reject proposal',
    danger: true,
    onSubmit: async () => {
      await api.post(`/proposals/${encodeURIComponent(p.id)}/reject`, { reason: reason.trim() });
      toast('Proposal rejected');
      if (onDone) onDone();
    },
  });
}
