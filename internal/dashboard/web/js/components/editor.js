// A plain-text editor with line numbers: a textarea and a gutter that
// scrolls with it. Tab is left alone so keyboard users can leave the field.

import { h } from '../dom.js';

export function editor(value, { onChange, readOnly, label }) {
  const gutter = h('div', { class: 'editor__gutter', 'aria-hidden': 'true' });
  const area = h('textarea', {
    class: 'editor__text', spellcheck: 'false', autocapitalize: 'off', autocomplete: 'off', wrap: 'off',
    'aria-label': label, readOnly: !!readOnly, value,
  });
  let lines = 0;
  const number = () => {
    const n = area.value.split('\n').length;
    if (n === lines) return;
    lines = n;
    gutter.textContent = Array.from({ length: n }, (_, i) => i + 1).join('\n');
  };
  area.addEventListener('input', () => {
    number();
    if (onChange) onChange(area.value);
  });
  area.addEventListener('scroll', () => { gutter.scrollTop = area.scrollTop; });
  number();
  return h('div', { class: 'editor' }, gutter, area);
}
