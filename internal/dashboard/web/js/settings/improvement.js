// Self-improvement: whether kōjō proposes changes to the skills of a scope,
// for which skills, on how much evidence, how often, and whom it tells.

import { h } from '../dom.js';
import { panel } from '../components/bits.js';
import { checkbox, field, listEditor, numberInput, textInput } from '../components/form.js';

export const meta = {
  object: 'settings/improvement',
  title: 'Self-improvement',
  scoped: true,
  // Unlike other scoped objects, a repository does not inherit this one.
  ownPerScope: true,
  intro: 'kōjō can propose changes to its own skills from what it sees: results the goal critic rejected, lessons from reviews, pull requests closed or edited by a person. A proposal is measured by evals and only a person approves it. Off unless turned on here.',
};

export function form(content, { readOnly, changed, inherited }) {
  // A repository without a value of its own has self-improvement off: the
  // organisation's value covers the organisation's skills only.
  const c = inherited ? {} : content;
  let skills = c.skills || [];
  const numbers = h('div', { class: 'fields' },
    field('Evidence needed', numberInput({
      value: c.min_evidence || 3, min: 2, max: 1000, step: 1, readOnly,
      onChange: (v) => { c.min_evidence = v; changed(); },
    }), { hint: 'Pieces of evidence before a proposal is written. At least 2: one data point is not a pattern.' }),
    field('Look back', numberInput({
      value: c.window_days || 30, min: 1, max: 365, step: 1, readOnly,
      onChange: (v) => { c.window_days = v; changed(); },
    }), { hint: 'Days of evidence read.' }),
    field('Cooldown', numberInput({
      value: c.cooldown_days || 7, min: 1, max: 365, step: 1, readOnly,
      onChange: (v) => { c.cooldown_days = v; changed(); },
    }), { hint: 'Least days between two proposals the periodic check makes for one skill.' }));

  const node = h('div', { class: 'formgrid' },
    panel('Proposals', null,
      h('div', { class: 'formgrid' },
        checkbox('Propose changes to this scope’s skills', !!c.enabled, {
          disabled: readOnly,
          hint: 'kōjō checks every 15 minutes, and can be asked by hand from Skills. Each proposal costs one call on the strong tier plus two eval runs.',
          onChange: (v) => { c.enabled = v; changed(); },
        }),
        listEditor('Skills', skills, {
          placeholder: 'fix-bug', disabled: readOnly, addLabel: 'Add skill',
          hint: 'Empty: every skill the scope resolves.',
          onChange: (v) => { skills = v; changed(); },
        }),
        numbers)),
    panel('Telling the maintainers', null,
      field('Chat channel', textInput({
        value: c.notify || '', mono: true, readOnly, placeholder: 'C0123ABC or slack:C0123ABC',
        onChange: (v) => { c.notify = v.trim(); changed(); },
      }), { hint: 'Told when a proposal is ready for review. Empty: the proposal is only listed under Skills.' })));
  return {
    node,
    value: () => {
      const out = { enabled: !!c.enabled };
      if (skills.length) out.skills = skills;
      for (const k of ['min_evidence', 'window_days', 'cooldown_days']) if (c[k]) out[k] = c[k];
      if (c.notify) out.notify = c.notify;
      return out;
    },
  };
}
