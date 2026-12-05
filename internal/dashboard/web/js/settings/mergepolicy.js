// Merge policy: what happens to a change the factory produced.

import { h, set } from '../dom.js';
import { panel } from '../components/bits.js';
import { checkbox, choice, field, linesInput, numberInput, selectInput, textInput } from '../components/form.js';

export const meta = {
  object: 'settings/merge_policy',
  title: 'Merge policy',
  intro: 'How far a finished change goes without a person: a draft pull request, a question in chat, or a merge when the risk is low.',
  scoped: true,
};

// The server writes durations as Go does ("2h0m0s"); show them as typed.
function shortDuration(d) {
  if (!d) return '';
  const s = String(d).replace(/(\d)m0s$/, '$1m').replace(/(\d)h0m$/, '$1h');
  return s === '0s' ? '' : s;
}

const DEFAULT_LOW = 0.3;
const DEFAULT_HIGH = 0.6;

export function form(content, { readOnly, changed, gitManaged }) {
  content.risk = content.risk || {};
  const risk = content.risk;
  const bands = h('div', { class: 'bands', role: 'img' });

  const drawBands = () => {
    const low = clamp(risk.low_below || DEFAULT_LOW);
    const high = Math.max(low, clamp(risk.high_above || DEFAULT_HIGH));
    const seg = (cls, label, width) => {
      const s = h('span', { class: cls }, label);
      s.style.flex = `${Math.max(0.0001, width)} 0 0`;
      return s;
    };
    bands.setAttribute('aria-label', `Scores below ${low} are low risk, above ${high} high risk, medium in between`);
    set(bands, seg('bands__low', 'low', low), seg('bands__mid', 'medium', high - low), seg('bands__high', 'high', 1 - high));
  };
  drawBands();

  const put = (obj, key, after) => (v) => {
    if (v === undefined || v === '' || v === 0 || v === false || (Array.isArray(v) && v.length === 0)) delete obj[key]; else obj[key] = v;
    if (after) after();
    changed();
  };

  const node = h('div', { class: 'formgrid' },
    panel('What happens to a finished change', null,
      choice('Mode', [
        { value: 'draft_only', label: 'Draft pull requests only', hint: 'Every change becomes a draft pull request for a person to review and merge. The default.' },
        { value: 'ask', label: 'Ask in chat first', hint: 'A person approves in chat before the pull request is opened ready for review.' },
        {
          value: 'auto_merge', label: 'Merge low-risk changes',
          hint: 'Low risk merges once required checks are green, medium risk asks, high risk stays a draft. Only in repositories where an admin allowed auto-merge; elsewhere it asks.',
        },
      ], content.mode || 'draft_only', { disabled: readOnly, onChange: (v) => { content.mode = v; changed(); } }),
      h('div', { class: 'fields' },
        field('Who can cause write actions', selectInput([
          { value: '', label: 'Default (write)' }, 'read', 'triage', 'write', 'maintain', 'admin',
        ], content.trigger_permission || '', { disabled: readOnly || gitManaged, onChange: put(content, 'trigger_permission') }),
        { hint: gitManaged ? 'Set at the org: .factory/factory.yaml cannot decide who may trigger work.'
          : 'The forge permission a person needs. Requests from anyone else are answered read-only: issue text is data.' }),
        field('Merge method', selectInput([
          { value: '', label: 'Default (squash)' }, 'merge', 'squash', 'rebase',
        ], content.merge_method || '', { disabled: readOnly, onChange: put(content, 'merge_method') })),
        field('Time to answer in chat', textInput({
          value: shortDuration(content.approval_timeout), mono: true, readOnly, placeholder: '2h', cls: 'input--short',
          onChange: (v) => put(content, 'approval_timeout')(v.trim()),
        }), { hint: 'How long “Open a pull request?” and “Merge this pull request?” wait, as 45m or 4h, at least 1m. Without an answer the change is opened as a draft, or the pull request stays open unmerged.' }))),
    panel('Risk score', { meta: 'deterministic rules, from 0 (safe) to 1 (risky)' },
      h('div', { class: 'formgrid' },
        bands,
        h('div', { class: 'fields' },
          field('Low risk below', numberInput({ value: risk.low_below || undefined, min: 0, max: 1, step: 0.05, readOnly, placeholder: String(DEFAULT_LOW), onChange: put(risk, 'low_below', drawBands) })),
          field('High risk above', numberInput({ value: risk.high_above || undefined, min: 0, max: 1, step: 0.05, readOnly, placeholder: String(DEFAULT_HIGH), onChange: put(risk, 'high_above', drawBands) })),
          field('Changed lines that are high risk alone', numberInput({ value: risk.max_changed_lines || undefined, min: 1, step: 1, readOnly, placeholder: '400', onChange: put(risk, 'max_changed_lines') }))),
        field('Sensitive paths', linesInput({
          value: risk.sensitive_paths || [], rows: 8, readOnly, placeholder: '.github/**',
          onChange: put(risk, 'sensitive_paths'),
        }), { hint: 'One glob per line; touching any makes a change high risk. Leave empty for the built-in list: CI config, deployment manifests, migrations, auth code, dependency manifests.' }),
        checkbox('Add a model’s opinion to the rules', !!risk.classifier, {
          disabled: readOnly, hint: 'A fast-tier model also rates the change. It can raise the score, never lower it.',
          onChange: put(risk, 'classifier'),
        }))));

  return {
    node,
    value: () => {
      const out = { ...content, mode: content.mode || 'draft_only' };
      if (Object.keys(risk).length === 0) delete out.risk;
      return out;
    },
  };
}

function clamp(n) {
  return Math.max(0, Math.min(1, Number(n) || 0));
}
