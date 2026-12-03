// Activation: the gate between a skill draft and real sessions.

import { h } from '../dom.js';
import { panel } from '../components/bits.js';
import { checkbox, field, numberInput } from '../components/form.js';

export const meta = {
  object: 'settings/activation',
  title: 'Activation',
  intro: 'Skill text is code the agents run. These rules decide what a draft must show before it can go live.',
};

export function form(content, { readOnly, changed }) {
  const rate = field('Lowest pass rate that may activate', numberInput({
    value: Math.round((content.min_eval_pass_rate || 0) * 100), min: 0, max: 100, step: 1, readOnly,
    onChange: (v) => { content.min_eval_pass_rate = Math.max(0, Math.min(100, v || 0)) / 100; changed(); },
  }), { hint: 'In percent of eval cases the goal critic accepted.' });
  const sync = () => { rate.hidden = !content.require_eval; };
  sync();

  const node = panel('Before a draft goes live', null,
    h('div', { class: 'formgrid' },
      checkbox('Require an eval of the draft', !!content.require_eval, {
        disabled: readOnly, hint: 'The draft must have a finished eval of its current content. Saving new content clears the eval.',
        onChange: (v) => { content.require_eval = v; sync(); changed(); },
      }),
      rate,
      checkbox('Require a second reviewer', !!content.require_second_reviewer, {
        disabled: readOnly, hint: 'The person who activates a draft cannot be the one who wrote it.',
        onChange: (v) => { content.require_second_reviewer = v; changed(); },
      }),
      h('p', { class: 'field__hint' }, 'Doctor flags an install where drafts can go live with neither.')));
  return {
    node,
    value: () => ({
      require_eval: !!content.require_eval,
      min_eval_pass_rate: content.min_eval_pass_rate || 0,
      require_second_reviewer: !!content.require_second_reviewer,
    }),
  };
}
