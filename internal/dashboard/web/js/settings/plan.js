// Plan first: when a session writes a plan and waits for a person's
// go-ahead before it changes code.

import { h } from '../dom.js';
import { panel } from '../components/bits.js';
import { choice, field, listEditor, numberInput, textInput } from '../components/form.js';

export const meta = {
  object: 'settings/plan',
  title: 'Plan first',
  scoped: true,
  intro: 'Before a session runs a skill that changes code, it can write a plan and wait for a person to approve it where the request came from. Whatever is set here, a request that asks for a plan, or an issue with the label, gets one. A repository’s value replaces the organisation’s.',
};

export function form(content, { readOnly, changed }) {
  const c = { ...content };
  let skills = c.skills || [];
  const node = h('div', { class: 'formgrid' },
    panel('When a session plans', null,
      h('div', { class: 'formgrid' },
        choice('Besides requests that ask for a plan', [
          { value: 'off', label: 'Only when asked', hint: 'kojo run --plan, plan in the API and MCP, or the label on the issue or pull request.' },
          { value: 'skills', label: 'Before the skills listed below', hint: 'For example build-feature, the skill that makes the largest changes.' },
          { value: 'always', label: 'Before every skill that changes code', hint: 'Read-only skills never wait for a plan.' },
        ], c.mode || 'off', { disabled: readOnly, onChange: (v) => { c.mode = v; changed(); } }),
        listEditor('Skills', skills, {
          placeholder: 'build-feature', disabled: readOnly, addLabel: 'Add skill',
          hint: 'Read only when sessions plan before the listed skills.',
          onChange: (v) => { skills = v; changed(); },
        }))),
    panel('Asking and answering', null,
      h('div', { class: 'fields' },
        field('Label', textInput({
          value: c.label || '', mono: true, readOnly, placeholder: 'kojo:plan',
          onChange: (v) => { c.label = v.trim(); changed(); },
        }), { hint: 'An issue or pull request with this label gets a plan. Empty: kojo:plan.' }),
        field('Revisions', numberInput({
          value: c.max_revisions || 3, min: 1, max: 10, step: 1, readOnly,
          onChange: (v) => { c.max_revisions = v; changed(); },
        }), { hint: 'Revised plans one session writes when asked. One more request declines the plan.' }))));
  return {
    node,
    value: () => {
      const out = { mode: c.mode || 'off' };
      if (out.mode === 'skills' && skills.length) out.skills = skills;
      if (c.label) out.label = c.label;
      if (c.max_revisions && c.max_revisions !== 3) out.max_revisions = c.max_revisions;
      return out;
    },
  };
}
