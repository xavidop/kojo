// A small Markdown renderer for session summaries and critic reports. The
// text is model output and issue content, so it is never parsed as HTML: the
// renderer only ever creates elements itself and sets text with text nodes.
// Raw HTML in the source shows up as literal text. Links are kept only when
// they are http(s).
//
// Supported: headings, paragraphs, bullet and numbered lists (nested), fenced
// code, block quotes, rules, pipe tables, and inline code, bold, italic,
// strikethrough and links. Line breaks inside a paragraph are kept, as forge
// comments render them.

import { h, safeUrl } from '../dom.js';

export function markdown(text) {
  const root = h('div', { class: 'md' });
  blocks(String(text ?? '').replace(/\r\n?/g, '\n').split('\n'), root, 0);
  return root;
}

const FENCE = /^\s{0,3}(```+|~~~+)\s*([\w+-]*)\s*$/;
const HEADING = /^\s{0,3}(#{1,6})\s+(.*?)\s*#*\s*$/;
const RULE = /^\s{0,3}([-*_])(\s*\1){2,}\s*$/;
const ITEM = /^(\s*)([-*+]|\d{1,9}[.)])\s+(.*)$/;
const QUOTE = /^\s{0,3}>\s?(.*)$/;
const TABLE_SEP = /^\s*\|?\s*:?-{1,}:?\s*(\|\s*:?-{1,}:?\s*)*\|?\s*$/;
// Nesting is bounded so hostile input cannot build a deep tree.
const MAX_DEPTH = 8;

function blocks(lines, parent, depth) {
  let i = 0;
  while (i < lines.length) {
    const line = lines[i];
    if (line.trim() === '') { i++; continue; }

    const fence = FENCE.exec(line);
    if (fence) {
      const body = [];
      i++;
      while (i < lines.length && !(lines[i].trim().startsWith(fence[1][0].repeat(3)) && /^\s*(```+|~~~+)\s*$/.test(lines[i]))) body.push(lines[i++]);
      i++;
      parent.append(h('pre', null, h('code', null, body.join('\n'))));
      continue;
    }

    const heading = HEADING.exec(line);
    if (heading) {
      // The page already owns h1 and h2; report headings start below them.
      const el = h(`h${Math.min(6, heading[1].length + 2)}`);
      inline(heading[2], el);
      parent.append(el);
      i++;
      continue;
    }

    if (RULE.test(line)) { parent.append(h('hr')); i++; continue; }

    if (QUOTE.test(line)) {
      const body = [];
      while (i < lines.length && QUOTE.test(lines[i])) body.push(QUOTE.exec(lines[i++])[1]);
      const el = h('blockquote');
      if (depth < MAX_DEPTH) blocks(body, el, depth + 1); else el.textContent = body.join('\n');
      parent.append(el);
      continue;
    }

    if (ITEM.test(line)) { i = list(lines, i, parent, depth); continue; }

    if (line.includes('|') && i + 1 < lines.length && TABLE_SEP.test(lines[i + 1]) && lines[i + 1].includes('-')) {
      i = table(lines, i, parent);
      continue;
    }

    const para = [];
    while (i < lines.length && lines[i].trim() !== '' && !startsBlock(lines[i])) para.push(lines[i++].trim());
    const p = h('p');
    para.forEach((l, k) => {
      if (k > 0) p.append(h('br'));
      inline(l, p);
    });
    parent.append(p);
  }
}

function startsBlock(line) {
  return FENCE.test(line) || HEADING.test(line) || RULE.test(line) || QUOTE.test(line) || ITEM.test(line);
}

// Reads one list starting at lines[i]; returns the index after it.
function list(lines, i, parent, depth) {
  const first = ITEM.exec(lines[i]);
  const base = first[1].length;
  const ordered = /\d/.test(first[2]);
  const el = h(ordered ? 'ol' : 'ul');
  if (ordered) {
    const start = parseInt(first[2], 10);
    if (start !== 1) el.setAttribute('start', String(start));
  }
  while (i < lines.length) {
    const m = ITEM.exec(lines[i]);
    if (!m || m[1].length !== base || /\d/.test(m[2]) !== ordered) break;
    const li = h('li');
    inline(m[3], li);
    i++;
    // Everything indented under the item belongs to it: continuation lines
    // and nested blocks.
    const body = [];
    while (i < lines.length) {
      const l = lines[i];
      if (l.trim() === '') {
        // A blank line ends the item unless more indented content follows.
        const next = lines.slice(i + 1).find((x) => x.trim() !== '');
        if (next === undefined || indentOf(next) <= base) break;
        body.push('');
        i++;
      } else if (indentOf(l) > base) {
        body.push(l);
        i++;
      } else break;
    }
    if (body.length) {
      const cut = Math.min(...body.filter((l) => l.trim() !== '').map(indentOf));
      const inner = body.map((l) => l.slice(cut));
      if (depth < MAX_DEPTH) blocks(inner, li, depth + 1); else li.append(inner.join('\n'));
    }
    el.append(li);
    // A blank line between items of the same list does not end it.
    let j = i;
    while (j < lines.length && lines[j].trim() === '') j++;
    const next = j < lines.length ? ITEM.exec(lines[j]) : null;
    if (j > i && next && next[1].length === base && /\d/.test(next[2]) === ordered) i = j;
  }
  parent.append(el);
  return i;
}

function indentOf(line) {
  return /^\s*/.exec(line)[0].length;
}

function cells(line) {
  return line.trim().replace(/^\|/, '').replace(/\|$/, '').split('|').map((c) => c.trim());
}

function table(lines, i, parent) {
  const head = cells(lines[i]);
  i += 2;
  const tbody = h('tbody');
  while (i < lines.length && lines[i].includes('|') && lines[i].trim() !== '') {
    const tr = h('tr');
    for (const c of cells(lines[i]).slice(0, head.length)) inline(c, tr.appendChild(h('td')));
    tbody.append(tr);
    i++;
  }
  const headRow = h('tr');
  for (const c of head) inline(c, headRow.appendChild(h('th', { scope: 'col' })));
  parent.append(h('table', null, h('thead', null, headRow), tbody));
  return i;
}

// One alternation per inline construct, tried left to right at each position.
const INLINE = new RegExp([
  '(`+)([^`]|[^`][\\s\\S]*?[^`])\\1(?!`)', //            1,2  code span
  '\\[([^\\]\\n]+)\\]\\(\\s*([^)\\s]+)(?:\\s+"[^"]*")?\\s*\\)', // 3,4 [text](url)
  '<(https?:\\/\\/[^>\\s]+)>', //                         5    <url>
  '(https?:\\/\\/[^\\s<>]*[^\\s<>.,;:!?\'")\\]])', //     6    bare url
  '\\*\\*([^\\s*](?:[\\s\\S]*?[^\\s])?)\\*\\*', //        7    **bold**
  '__([^\\s_](?:[\\s\\S]*?[^\\s])?)__', //                8    __bold__
  '~~([\\s\\S]+?)~~', //                                  9    ~~strike~~
  '\\*([^\\s*](?:[^*]*?[^\\s*])?)\\*', //                 10   *italic*
  '(?<![A-Za-z0-9])_([^\\s_](?:[^_]*?[^\\s_])?)_(?![A-Za-z0-9])', // 11 _italic_
  '\\\\([\\\\`*_{}\\[\\]()#+\\-.!~|>])', //               12   escaped punctuation
].join('|'), 'g');

function inline(text, parent, depth = 0) {
  let last = 0;
  // matchAll works on a copy of the regex, so the recursion below is safe.
  for (const m of text.matchAll(INLINE)) {
    if (m.index > last) parent.append(text.slice(last, m.index));
    last = m.index + m[0].length;
    const nest = (tag, content) => {
      const el = h(tag);
      if (depth < MAX_DEPTH) inline(content, el, depth + 1); else el.textContent = content;
      return el;
    };
    if (m[1] !== undefined) parent.append(h('code', null, m[2].replace(/^ (.*) $/, '$1')));
    else if (m[3] !== undefined) {
      const href = safeUrl(m[4]);
      if (href) {
        const a = h('a', { href, target: '_blank', rel: 'noopener noreferrer' });
        if (depth < MAX_DEPTH) inline(m[3], a, depth + 1); else a.textContent = m[3];
        parent.append(a);
      } else {
        // Not an http(s) link: keep what the author wrote, as text.
        parent.append(m[0]);
      }
    } else if (m[5] !== undefined || m[6] !== undefined) {
      const url = m[5] ?? m[6];
      const href = safeUrl(url);
      parent.append(href ? h('a', { href, target: '_blank', rel: 'noopener noreferrer' }, url) : url);
    } else if (m[7] !== undefined) parent.append(nest('strong', m[7]));
    else if (m[8] !== undefined) parent.append(nest('strong', m[8]));
    else if (m[9] !== undefined) parent.append(nest('del', m[9]));
    else if (m[10] !== undefined) parent.append(nest('em', m[10]));
    else if (m[11] !== undefined) parent.append(nest('em', m[11]));
    else if (m[12] !== undefined) parent.append(m[12]);
  }
  if (last < text.length) parent.append(text.slice(last));
}
