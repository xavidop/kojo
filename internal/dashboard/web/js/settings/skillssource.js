// Skills source: where each scope's skills are edited.

import { h } from '../dom.js';
import { panel } from '../components/bits.js';
import { choice, field, textInput } from '../components/form.js';

export const meta = {
  object: 'settings/skills_source',
  title: 'Skills source',
  intro: 'Each scope has one source of truth for its skills: this dashboard, or a git repository where changes arrive as pull requests.',
};

const OPTIONS = (where) => [
  { value: 'dashboard', label: 'The dashboard', hint: `Activating a draft makes it live at once. ${where}` },
  { value: 'git', label: 'Git', hint: 'Activating a draft opens a pull request; the skill changes when it is merged. Hand edits in git are picked up on push.' },
];

export function form(content, { readOnly, changed }) {
  const repo = field('Repository of the organisation’s skills', textInput({
    value: content.skills_repo || '', mono: true, readOnly, placeholder: 'github/acme/factory-skills',
    onChange: (v) => { content.skills_repo = v.trim(); changed(); },
  }), { hint: 'As forge/owner/name. Required when the organisation’s source is git: pull requests are opened there, under .factory/skills/.' });
  const sync = () => { repo.hidden = content.org !== 'git'; };
  sync();

  const node = h('div', { class: 'formgrid' },
    panel('Organisation skills', null,
      h('div', { class: 'formgrid' },
        choice('Edited in', OPTIONS('The default for organisation skills.'), content.org || 'dashboard', {
          disabled: readOnly, onChange: (v) => { content.org = v; sync(); changed(); },
        }),
        repo)),
    panel('Repository skills', { meta: 'each repository’s .factory/ directory' },
      choice('Edited in', OPTIONS('Skills are then kept here instead of in the repository.'), content.repo || 'git', {
        disabled: readOnly, onChange: (v) => { content.repo = v; changed(); },
      })));
  return {
    node,
    value: () => {
      const out = { org: content.org || 'dashboard', repo: content.repo || 'git' };
      if (content.skills_repo) out.skills_repo = content.skills_repo;
      return out;
    },
  };
}
