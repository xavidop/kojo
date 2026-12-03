// Reports: which sessions may have a shareable report, a read-only page
// anyone with its link can open without signing in, and how long a link
// works.

import { h } from '../dom.js';
import { panel } from '../components/bits.js';
import { choice, field, numberInput } from '../components/form.js';

export const meta = {
  object: 'settings/reports',
  title: 'Reports',
  scoped: true,
  intro: 'A shareable report is a read-only, redacted page of one session that anyone with its link can open without signing in, so reviewers without a dashboard account can follow which step wrote each changed line. Pull request descriptions link it, and operators share it from a session’s page. A confidential session never has one.',
};

// The server writes durations as Go does ("720h0m0s"): whole days here.
function days(ttl) {
  const m = /^(\d+)h/.exec(String(ttl || ''));
  return m ? Math.max(1, Math.round(Number(m[1]) / 24)) : 30;
}

export function form(content, { readOnly, changed }) {
  const c = content;
  const node = h('div', { class: 'formgrid' },
    panel('Where reports are made', null,
      choice('Reports', [
        { value: 'public_repos', label: 'Public repositories', hint: 'Sessions on a repository that was public when they ran, and read nothing private beside it. The default: the work is public in the pull request already.' },
        { value: 'all', label: 'All repositories', hint: 'Private repositories too. Such a report is as private as its link: anyone who gets the link can read it.' },
        { value: 'off', label: 'Off', hint: 'No report. Links made earlier stop working, and pull request descriptions link the dashboard only.' },
      ], c.mode || 'public_repos', { disabled: readOnly, onChange: (v) => { c.mode = v; changed(); } })),
    panel('Links', null,
      field('Lifetime in days', numberInput({
        value: days(c.ttl), min: 1, max: 365, step: 1, readOnly,
        onChange: (v) => { c.ttl = v ? `${Math.round(v) * 24}h` : undefined; changed(); },
      }), { hint: 'How long a new link works, 1 to 365 days. A link keeps the expiry it was made with; an admin can revoke a session’s links.' })));
  return {
    node,
    value: () => {
      const out = {};
      if (c.mode) out.mode = c.mode;
      if (c.ttl) out.ttl = c.ttl;
      return out;
    },
  };
}
