// DOM construction. Everything the API returns is untrusted, so nothing in
// the dashboard ever assigns innerHTML: strings passed to h() become text
// nodes, and attributes are set one by one.

// Properties that must be set on the element rather than as attributes.
const PROPS = new Set(['value', 'checked', 'disabled', 'selected', 'readOnly', 'hidden', 'open',
  'required', 'multiple', 'indeterminate', 'tabIndex', 'htmlFor', 'colSpan']);

/**
 * h('a', {class: 'x', href: '/y', on: {click: fn}}, 'text', child, [more])
 * Null, undefined and false props and children are skipped.
 */
export function h(tag, props, ...children) {
  const el = document.createElement(tag);
  if (props) {
    for (const [k, v] of Object.entries(props)) {
      if (v == null || v === false) continue;
      if (k === 'class') el.className = v;
      else if (k === 'on') for (const [ev, fn] of Object.entries(v)) el.addEventListener(ev, fn);
      else if (k === 'data') Object.assign(el.dataset, v);
      else if (PROPS.has(k)) el[k] = v;
      else el.setAttribute(k, v === true ? '' : String(v));
    }
  }
  add(el, children);
  return el;
}

export function add(el, children) {
  for (const c of children) {
    if (c == null || c === false) continue;
    if (Array.isArray(c)) add(el, c);
    else el.append(c instanceof Node ? c : document.createTextNode(String(c)));
  }
  return el;
}

/**
 * Replaces el's children. Unlike Element.replaceChildren it takes what h()
 * takes: nested arrays, and null or false for "nothing here".
 */
export function set(el, ...children) {
  el.replaceChildren();
  return add(el, children);
}

let seq = 0;
/** A document-unique id, for label/for and aria-* wiring. */
export function uid(prefix = 'k') {
  seq += 1;
  return `${prefix}-${seq}`;
}

/** Text only screen readers get. */
export function vh(text) {
  return h('span', { class: 'vh' }, text);
}

/**
 * Only http(s) URLs from the API become links; anything else (javascript:,
 * data:, relative tricks) is shown as plain text.
 */
export function safeUrl(url) {
  if (typeof url !== 'string') return null;
  try {
    const u = new URL(url);
    return u.protocol === 'http:' || u.protocol === 'https:' ? u.href : null;
  } catch {
    return null;
  }
}

export function externalLink(url, label) {
  const href = safeUrl(url);
  if (!href) return h('span', { class: 'mono' }, label ?? String(url ?? ''));
  return h('a', { href, target: '_blank', rel: 'noopener noreferrer' }, label ?? href);
}

/** Debounce with a cancel handle. */
export function debounce(fn, ms) {
  let t;
  const wrapped = (...args) => {
    clearTimeout(t);
    t = setTimeout(() => fn(...args), ms);
  };
  wrapped.cancel = () => clearTimeout(t);
  return wrapped;
}
