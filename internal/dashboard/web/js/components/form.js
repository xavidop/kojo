// Form controls. Each takes the current value and an onChange callback; the
// caller owns the model.

import { h, uid, set } from '../dom.js';

/** A labelled control with an optional hint. */
export function field(label, control, { hint, id } = {}) {
  const cid = id || control.id || uid('f');
  control.id = cid;
  const hintId = hint ? `${cid}-hint` : null;
  if (hintId) control.setAttribute('aria-describedby', hintId);
  return h('div', { class: 'field' },
    h('label', { class: 'field__label', htmlFor: cid }, label),
    control,
    hint && h('span', { class: 'field__hint', id: hintId }, hint));
}

export function textInput({ value = '', onChange, mono, type = 'text', cls = '', ...attrs } = {}) {
  return h('input', {
    class: `input${mono ? ' input--mono' : ''} ${cls}`.trim(), type, value: value ?? '',
    ...attrs,
    on: onChange && { input: (e) => onChange(e.target.value) },
  });
}

/** A number box. onChange gets a number, or undefined when the box is empty. */
export function numberInput({ value, onChange, cls = 'input--short', ...attrs } = {}) {
  return h('input', {
    class: `input input--mono ${cls}`.trim(), type: 'number', inputmode: 'decimal',
    value: value == null ? '' : String(value),
    ...attrs,
    on: onChange && {
      input: (e) => {
        const n = e.target.value === '' ? undefined : Number(e.target.value);
        onChange(Number.isNaN(n) ? undefined : n);
      },
    },
  });
}

export function textArea({ value = '', onChange, mono, rows = 4, ...attrs } = {}) {
  return h('textarea', {
    class: `textarea${mono ? ' textarea--mono' : ''}`, rows, value: value ?? '',
    ...attrs,
    on: onChange && { input: (e) => onChange(e.target.value) },
  });
}

/**
 * options: strings or {value, label}. A current value that is not among the
 * options is kept as an extra option rather than silently replaced.
 */
export function selectInput(options, value, { onChange, ...attrs } = {}) {
  const opts = options.map((o) => (typeof o === 'string' ? { value: o, label: o } : o));
  if (value != null && value !== '' && !opts.some((o) => o.value === value)) opts.push({ value, label: `${value} (not listed)` });
  return h('select', { class: 'select', ...attrs, on: onChange && { change: (e) => onChange(e.target.value) } },
    opts.map((o) => h('option', { value: o.value, selected: o.value === (value ?? '') }, o.label)));
}

export function checkbox(label, checked, { hint, disabled, onChange } = {}) {
  return h('label', { class: `check${disabled ? ' check--disabled' : ''}` },
    h('input', { type: 'checkbox', checked: !!checked, disabled, on: onChange && { change: (e) => onChange(e.target.checked) } }),
    h('span', { class: 'check__text' }, label, hint && h('span', { class: 'check__hint' }, hint)));
}

/** Radio buttons laid out as explained choices. options: [{value, label, hint}]. */
export function choice(legend, options, value, { disabled, onChange } = {}) {
  const name = uid('choice');
  return h('fieldset', null,
    h('legend', null, legend),
    h('div', { class: 'choice' }, options.map((o) => h('label', { class: 'choice__item' },
      h('input', {
        type: 'radio', name, value: o.value, checked: o.value === value, disabled,
        on: onChange && { change: () => onChange(o.value) },
      }),
      h('span', null, h('span', { class: 'choice__name' }, o.label), o.hint && h('span', { class: 'choice__hint' }, o.hint))))));
}

/** A group of checkboxes over a fixed set of options. onChange gets the selected values in option order. */
export function checklist(legend, options, selected, { disabled, onChange, grid = 'toolgrid' } = {}) {
  const chosen = new Set(selected || []);
  // Values that are selected but not offered stay visible, so unticking them is possible.
  const all = options.concat([...chosen].filter((v) => !options.some((o) => o.value === v))
    .map((v) => ({ value: v, label: v, hint: 'not on the offered list', extra: true })));
  return h('fieldset', null,
    h('legend', null, legend),
    all.length === 0 ? h('p', { class: 'faint' }, 'Nothing to choose from.') : h('div', { class: grid }, all.map((o) => checkbox(
      h('span', { class: 'mono' }, o.label), chosen.has(o.value), {
        hint: o.hint, disabled,
        onChange: (on) => {
          if (on) chosen.add(o.value); else chosen.delete(o.value);
          if (onChange) onChange(all.map((x) => x.value).filter((v) => chosen.has(v)));
        },
      }))));
}

/** An editable list of short strings, one input per entry. */
export function listEditor(label, values, { placeholder, disabled, onChange, addLabel = 'Add', mono = true, hint } = {}) {
  const items = [...(values || [])];
  const rows = h('div', { class: 'listedit', role: 'group', 'aria-label': label });
  const emit = () => onChange && onChange(items.map((s) => s.trim()).filter(Boolean));

  function draw(focusIndex) {
    set(rows, 
      ...items.map((v, i) => h('div', { class: 'listedit__row' },
        textInput({
          value: v, mono, placeholder, disabled, 'aria-label': `${label} ${i + 1}`,
          onChange: (nv) => { items[i] = nv; emit(); },
        }),
        !disabled && h('button', {
          class: 'btn btn--quiet btn--small', type: 'button', 'aria-label': `Remove ${v || 'entry'}`,
          on: { click: () => { items.splice(i, 1); emit(); draw(); } },
        }, 'Remove'))),
      !disabled && h('button', {
        class: 'btn btn--small listedit__add', type: 'button',
        on: { click: () => { items.push(''); draw(items.length - 1); } },
      }, addLabel));
    if (focusIndex != null) rows.querySelectorAll('input')[focusIndex]?.focus();
    if (items.length === 0 && disabled) rows.append(h('span', { class: 'faint' }, 'None'));
  }
  draw();
  return h('div', { class: 'field' },
    h('span', { class: 'field__label' }, label), rows, hint && h('span', { class: 'field__hint' }, hint));
}

/** One entry per line: for long lists that are pasted more often than typed. */
export function linesInput({ value, onChange, ...attrs }) {
  return textArea({
    value: (value || []).join('\n'), mono: true, spellcheck: 'false', ...attrs,
    onChange: (t) => onChange(t.split('\n').map((s) => s.trim()).filter(Boolean)),
  });
}
