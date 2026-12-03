// Memory: what kōjō learns on its own, and whose memory a request reads.

import { h } from '../dom.js';
import { panel } from '../components/bits.js';
import { checkbox, choice, field, linesInput } from '../components/form.js';

export const meta = {
  object: 'settings/memory',
  title: 'Memory',
  scoped: true,
  intro: 'Whether kōjō learns from maintainers’ reviews of its pull requests, whether people have a memory of their own, and which accounts belong to the same person.',
};

// One identity per line: an email, then the accounts that are that person.
const toLines = (identities) => (identities || []).map((i) => [i.email, ...(i.logins || [])].join(' '));
const fromLines = (lines) => lines.map((line) => {
  const [email, ...logins] = line.split(/[\s,]+/).filter(Boolean);
  return { email: email || '', logins };
});

export function form(content, { readOnly, changed, scope, inherited }) {
  // A repository only overrides the learning switch; unset there means "as
  // the organisation".
  if (scope !== 'org') {
    // What is shown for a repository without a value of its own is the
    // organisation's object: the repository itself says nothing yet.
    let learn = !inherited && typeof content.learn_from_reviews === 'boolean' ? String(content.learn_from_reviews) : '';
    const node = panel('Learning from reviews', { meta: 'for this repository' },
      choice('When a maintainer reviews a pull request kōjō opened here', [
        { value: '', label: 'As the organisation', hint: 'Follow the organisation’s setting.' },
        { value: 'true', label: 'Learn from it', hint: 'What the review teaches about this repository is saved as a lesson in its team memory.' },
        { value: 'false', label: 'Do not learn', hint: 'Reviews of this repository’s pull requests are never read for lessons.' },
      ], learn, { disabled: readOnly, onChange: (v) => { learn = v; changed(); } }),
      h('p', { class: 'field__hint' }, 'Per-person memory and identities are set for the whole organisation.'));
    return { node, value: () => (learn === '' ? {} : { learn_from_reviews: learn === 'true' }) };
  }

  let identities = toLines(content.identities);
  const node = h('div', { class: 'formgrid' },
    panel('Learning from reviews', null,
      h('div', { class: 'formgrid' },
        checkbox('Learn from maintainers’ reviews', content.learn_from_reviews !== false, {
          disabled: readOnly,
          hint: 'A review or comment by someone with the trigger permission, on a pull request kōjō opened, is distilled into lessons saved as team memory of that repository. A repository can override this.',
          onChange: (v) => { content.learn_from_reviews = v; changed(); },
        }))),
    panel('Per-person memory', null,
      h('div', { class: 'formgrid' },
        checkbox('People have a memory of their own', content.personal !== false, {
          disabled: readOnly,
          hint: 'Preferences a person asks kōjō to remember are read only in sessions that person starts. Turning this off stops reading and saving them; what is stored stays until its owner or an admin deletes it.',
          onChange: (v) => { content.personal = v; changed(); },
        }),
        field('Identities', linesInput({
          value: identities, rows: 5, readOnly, placeholder: 'ana@example.com github:ana slack:U02ABCDEF',
          'aria-label': 'Identities, one person per line',
          onChange: (lines) => { identities = lines; changed(); },
        }), { hint: 'One person per line: their email, then their accounts as surface:id (github:ana, gitlab:ana, forgejo:ana, bitbucket:<Atlassian account ID>, slack:U02ABCDEF, token:ana-laptop). A linked account reads and writes the same personal memory as the email. An account that is not linked is a person of its own.' }))));
  return {
    node,
    value: () => {
      const out = { learn_from_reviews: content.learn_from_reviews !== false, personal: content.personal !== false };
      const ids = fromLines(identities);
      if (ids.length) out.identities = ids;
      return out;
    },
  };
}
