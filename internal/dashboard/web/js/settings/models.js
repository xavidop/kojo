// Models & budgets: which model each tier runs on, and the spend caps.

import { h, set } from '../dom.js';
import { panel } from '../components/bits.js';
import { field, numberInput, selectInput, textInput } from '../components/form.js';

export const meta = {
  object: 'settings/models',
  title: 'Models & budgets',
  intro: 'Skills name a tier, not a model. Map each tier to a provider and model here, and cap what sessions may spend.',
};

const PROVIDERS = ['anthropic', 'openai', 'googleai', 'vertexai', 'azure', 'bedrock', 'openrouter', 'ollama', 'mock'];
const REQUIRED = ['fast', 'strong'];

export function form(content, { readOnly, changed }) {
  content.tiers = content.tiers || {};
  content.budgets = content.budgets || {};
  const tiersBox = h('div', { class: 'panel__body panel__body--flush' });

  // The required tiers first, then the rest by name.
  const rank = (name) => (REQUIRED.includes(name) ? REQUIRED.indexOf(name) : REQUIRED.length);
  const names = () => Object.keys(content.tiers).sort((a, b) => rank(a) - rank(b) || a.localeCompare(b));

  function tierBlock(name) {
    const t = content.tiers[name];
    const price = t.price || {};
    const setPrice = (key) => (v) => {
      const next = { input_per_mtok: 0, output_per_mtok: 0, ...(t.price || {}), [key]: v ?? 0 };
      if (next.input_per_mtok || next.output_per_mtok) t.price = next; else delete t.price;
      changed();
    };
    const fallbacks = h('div', { class: 'listedit' });
    const drawFallbacks = (focusLast) => {
      const list = t.fallbacks || [];
      set(fallbacks, 
        ...list.map((f, i) => h('div', { class: 'listedit__row' },
          selectInput(PROVIDERS, f.provider || '', { disabled: readOnly, 'aria-label': `Fallback ${i + 1} provider`, class: 'select rolesel', onChange: (v) => { f.provider = v; changed(); } }),
          textInput({ value: f.model || '', mono: true, readOnly, placeholder: 'model id', 'aria-label': `Fallback ${i + 1} model`, onChange: (v) => { f.model = v.trim(); changed(); } }),
          !readOnly && h('button', {
            class: 'btn btn--quiet btn--small', type: 'button', 'aria-label': `Remove fallback ${i + 1}`,
            on: { click: () => { list.splice(i, 1); if (list.length === 0) delete t.fallbacks; drawFallbacks(); changed(); } },
          }, 'Remove'))),
        list.length === 0 && h('span', { class: 'faint' }, 'None: a failing model fails the step.'),
        !readOnly && h('button', {
          class: 'btn btn--small listedit__add', type: 'button',
          on: { click: () => { t.fallbacks = [...list, { provider: t.provider || PROVIDERS[0], model: '' }]; drawFallbacks(true); changed(); } },
        }, 'Add fallback'));
      if (focusLast) fallbacks.querySelectorAll('input')[t.fallbacks.length - 1]?.focus();
    };
    drawFallbacks();

    return h('div', { class: 'tier', role: 'group', 'aria-label': `Tier ${name}` },
      h('div', { class: 'tier__head' },
        h('span', { class: 'tier__name' }, name),
        REQUIRED.includes(name) ? h('span', { class: 'faint' }, name === 'fast' ? 'triage, digests, the risk classifier' : 'fixes, features, reviews, the judge')
          : !readOnly && h('button', {
            class: 'btn btn--quiet btn--small', type: 'button',
            on: { click: () => { delete content.tiers[name]; draw(); changed(); } },
          }, 'Remove tier')),
      h('div', { class: 'fields' },
        field('Provider', selectInput(PROVIDERS, t.provider || '', { disabled: readOnly, onChange: (v) => { t.provider = v; changed(); } })),
        field('Model', textInput({ value: t.model || '', mono: true, readOnly, required: true, onChange: (v) => { t.model = v.trim(); changed(); } }),
          { hint: 'The provider’s model id; with azure, the deployment name.' })),
      h('div', { class: 'fields fields--tight' },
        field('Input price', numberInput({ value: price.input_per_mtok || undefined, min: 0, step: 'any', readOnly, placeholder: '0', onChange: setPrice('input_per_mtok') }),
          { hint: 'USD per million tokens.' }),
        field('Output price', numberInput({ value: price.output_per_mtok || undefined, min: 0, step: 'any', readOnly, placeholder: '0', onChange: setPrice('output_per_mtok') }),
          { hint: 'USD per million tokens.' }),
        field('Requests per minute', numberInput({
          value: t.requests_per_minute || undefined, min: 0, step: 1, readOnly, placeholder: 'no limit',
          onChange: (v) => { if (v) t.requests_per_minute = Math.round(v); else delete t.requests_per_minute; changed(); },
        }))),
      !t.price && h('p', { class: 'field__hint' }, 'Without a price this tier’s calls cost $0, so the budgets below cannot bound them.'),
      h('div', { class: 'field' }, h('span', { class: 'field__label' }, 'Fallbacks, tried in order when the model fails'), fallbacks));
  }

  function draw() {
    set(tiersBox, ...names().map(tierBlock));
  }
  draw();

  let newTier = '';
  const newInput = textInput({ mono: true, placeholder: 'tier name, for example vision', 'aria-label': 'New tier name', onChange: (v) => { newTier = v.trim(); } });
  const addTier = () => {
    if (!/^[a-z0-9][a-z0-9_-]*$/.test(newTier) || content.tiers[newTier]) return;
    content.tiers[newTier] = { provider: PROVIDERS[0], model: '' };
    newInput.value = '';
    newTier = '';
    draw();
    changed();
  };

  const budget = (key) => (v) => { if (v) content.budgets[key] = v; else delete content.budgets[key]; changed(); };
  const node = h('div', { class: 'formgrid' },
    panel('Tiers', { meta: 'fast and strong are required; skills may name others', flush: true }, tiersBox),
    !readOnly && h('div', { class: 'listedit__row' }, newInput, h('button', { class: 'btn', type: 'button', on: { click: addTier } }, 'Add tier')),
    panel('Budgets', { meta: 'in USD, counted from the tier prices above' },
      h('div', { class: 'fields' },
        field('Per session', numberInput({ value: content.budgets.per_session_usd || undefined, min: 0, step: 'any', readOnly, placeholder: 'no cap', onChange: budget('per_session_usd') }),
          { hint: 'A session stops before the model call that would pass it.' }),
        field('Per day', numberInput({ value: content.budgets.per_day_usd || undefined, min: 0, step: 'any', readOnly, placeholder: 'no cap', onChange: budget('per_day_usd') }),
          { hint: 'Across all sessions, over the last 24 hours.' }),
        field('Per month', numberInput({ value: content.budgets.per_month_usd || undefined, min: 0, step: 'any', readOnly, placeholder: 'no cap', onChange: budget('per_month_usd') }),
          { hint: 'Across all sessions, since the first of the month (UTC).' }))));

  return { node, value: () => content };
}
