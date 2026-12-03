// A reader and writer for the subset of YAML that skill files use: block
// mappings and sequences, single-line (or bracket-balanced) flow collections,
// plain and quoted scalars, and | / > block scalars.
//
// It exists so the Skills studio's form view can edit goals.yaml, kit.yaml
// and the front matter of SKILL.md without a dependency. It is deliberately
// strict: anything outside the subset (anchors, aliases, tags, multiple
// documents, complex keys, tabs) throws YamlError, and the form then leaves
// that file to the raw editor instead of guessing. Comments are read past
// and not kept; countComments() lets the UI say so before rewriting a file.

export class YamlError extends Error {
  constructor(message, line) {
    super(line ? `line ${line}: ${message}` : message);
    this.name = 'YamlError';
    this.line = line;
  }
}

/**
 * A number the writer must emit exactly as it was read (1.10, 0x1F, 1_000):
 * JavaScript's own formatting would change it.
 */
export class Verbatim {
  constructor(text, number) { this.text = text; this.number = number; }
  valueOf() { return this.number; }
  toString() { return this.text; }
  toJSON() { return this.number; }
}

// ---------- reading ----------

export function parseYaml(text) {
  return new Reader(text).document();
}

/** Lines that are comments, or carry one after content. */
export function countComments(text) {
  let n = 0;
  for (const raw of String(text || '').split('\n')) {
    if (stripComment(raw) !== raw.trimEnd()) n++;
  }
  return n;
}

// Removes a trailing comment: a # at the start or after whitespace, outside quotes.
function stripComment(s) {
  let quote = null;
  for (let i = 0; i < s.length; i++) {
    const c = s[i];
    if (quote) {
      if (quote === '"' && c === '\\') i++;
      else if (c === quote) quote = null;
    } else if (c === '"' || c === "'") {
      // A quote only opens a quoted scalar where a scalar can start.
      if (i === 0 || /[\s[{,:-]/.test(s[i - 1])) quote = c;
    } else if (c === '#' && (i === 0 || /\s/.test(s[i - 1]))) {
      return s.slice(0, i).trimEnd();
    }
  }
  return s.trimEnd();
}

// Splits "key: rest" at the first ": " (or trailing ":") outside quotes and
// flow brackets. Returns null when the line is not a mapping entry.
function splitKey(s) {
  let quote = null;
  let depth = 0;
  for (let i = 0; i < s.length; i++) {
    const c = s[i];
    if (quote) {
      if (quote === '"' && c === '\\') i++;
      else if (c === quote) quote = null;
    } else if ((c === '"' || c === "'") && i === 0) quote = c;
    else if (c === '[' || c === '{') depth++;
    else if (c === ']' || c === '}') depth--;
    else if (c === ':' && depth === 0 && (i + 1 === s.length || s[i + 1] === ' ')) {
      if (i === 0) return null;
      return { key: s.slice(0, i), rest: s.slice(i + 1).trim() };
    }
  }
  return null;
}

class Reader {
  constructor(text) {
    const src = String(text ?? '').replace(/^﻿/, '').replace(/\r\n?/g, '\n').split('\n');
    this.lines = src.map((raw, i) => {
      const indentText = /^[ \t]*/.exec(raw)[0];
      const content = stripComment(raw.slice(indentText.length));
      if (content !== '' && indentText.includes('\t')) throw new YamlError('tabs cannot indent YAML', i + 1);
      return { n: i + 1, raw, indent: indentText.length, content };
    });
    this.pos = 0;
  }

  // The next line with content, skipping blanks and comments.
  peek() {
    while (this.pos < this.lines.length && this.lines[this.pos].content === '') this.pos++;
    return this.lines[this.pos] || null;
  }

  document() {
    let first = this.peek();
    if (first && first.content === '---') { this.pos++; first = this.peek(); }
    if (!first) return null;
    const value = this.node(first.indent);
    const rest = this.peek();
    if (rest) {
      if (rest.content === '---' || rest.content === '...') throw new YamlError('more than one YAML document', rest.n);
      throw new YamlError('unexpected content', rest.n);
    }
    return value;
  }

  node(indent) {
    const l = this.peek();
    if (!l || l.indent < indent) return null;
    if (isSeqItem(l.content)) return this.seq(l.indent);
    if (splitKey(l.content)) return this.map(l.indent);
    this.pos++;
    return this.inline(l.content, l);
  }

  map(indent) {
    const out = {};
    for (;;) {
      const l = this.peek();
      if (!l || l.indent < indent) break;
      if (l.indent > indent) throw new YamlError('unexpected indentation', l.n);
      const kv = splitKey(l.content);
      if (!kv) throw new YamlError('expected "key: value"', l.n);
      const key = this.key(kv.key, l);
      if (Object.prototype.hasOwnProperty.call(out, key)) throw new YamlError(`key "${key}" is defined twice`, l.n);
      this.pos++;
      if (kv.rest === '') {
        const next = this.peek();
        if (next && next.indent > indent) out[key] = this.node(next.indent);
        // A sequence may sit at the same indentation as its key.
        else if (next && next.indent === indent && isSeqItem(next.content)) out[key] = this.seq(indent);
        else out[key] = null;
      } else if (kv.rest[0] === '|' || kv.rest[0] === '>') {
        out[key] = this.block(kv.rest, indent, l);
      } else {
        out[key] = this.inline(kv.rest, l);
      }
    }
    return out;
  }

  key(text, l) {
    const t = text.trim();
    if (t[0] === '"' || t[0] === "'") {
      const v = this.inline(t, l);
      if (typeof v !== 'string') throw new YamlError('unsupported key', l.n);
      return v;
    }
    if (/^[?&*!|>%@`[{]/.test(t)) throw new YamlError('unsupported key syntax', l.n);
    return t;
  }

  seq(indent) {
    const out = [];
    for (;;) {
      const l = this.peek();
      if (!l || l.indent !== indent || !isSeqItem(l.content)) {
        if (l && l.indent > indent) throw new YamlError('unexpected indentation', l.n);
        break;
      }
      const rest = l.content.slice(1).trimStart();
      const itemIndent = indent + (l.content.length - rest.length);
      if (rest === '') {
        this.pos++;
        const next = this.peek();
        out.push(next && next.indent > indent ? this.node(next.indent) : null);
      } else if (rest[0] === '|' || rest[0] === '>') {
        this.pos++;
        out.push(this.block(rest, indent, l));
      } else if (isSeqItem(rest)) {
        throw new YamlError('a sequence directly inside a sequence item is not supported', l.n);
      } else if (splitKey(rest)) {
        // "- key: value": read the item as a mapping that starts on this line.
        l.indent = itemIndent;
        l.content = rest;
        out.push(this.map(itemIndent));
      } else {
        this.pos++;
        out.push(this.inline(rest, l));
      }
    }
    return out;
  }

  // A | or > block scalar whose header was on line l, owned by a key or
  // sequence item at parentIndent.
  block(header, parentIndent, l) {
    const m = /^([|>])([+-]?)$/.exec(header);
    if (!m) throw new YamlError(`unsupported block scalar header "${header}"`, l.n);
    const [, style, chomp] = m;
    const body = [];
    let blockIndent = -1;
    while (this.pos < this.lines.length) {
      const cur = this.lines[this.pos];
      const blank = cur.raw.trim() === '';
      if (!blank) {
        const ind = /^ */.exec(cur.raw)[0].length;
        if (ind <= parentIndent) break;
        if (blockIndent < 0) blockIndent = ind;
        if (ind < blockIndent) throw new YamlError('block scalar line is indented less than its first line', cur.n);
        body.push(cur.raw.slice(blockIndent));
      } else {
        body.push('');
      }
      this.pos++;
    }
    let trailing = 0;
    while (body.length && body[body.length - 1] === '') { body.pop(); trailing++; }
    let text = style === '|' ? body.join('\n') : fold(body);
    if (body.length === 0) return chomp === '+' ? '\n'.repeat(trailing) : '';
    if (chomp === '') text += '\n';
    else if (chomp === '+') text += '\n'.repeat(trailing + 1);
    return text;
  }

  // A value written on the key's own line: flow collection or scalar.
  inline(text, l) {
    let s = text;
    if (s[0] === '[' || s[0] === '{') {
      // A flow collection may run over several lines until its brackets balance.
      while (!balanced(s)) {
        const next = this.lines[this.pos];
        if (!next) throw new YamlError('unclosed [ or {', l.n);
        this.pos++;
        s += ' ' + next.content.trim();
      }
      const f = new Flow(s, l.n);
      const v = f.value();
      f.end();
      return v;
    }
    if (s[0] === '"' || s[0] === "'") {
      const f = new Flow(s, l.n);
      const v = f.quoted();
      f.end();
      return v;
    }
    if (/^[&*!%@`]/.test(s)) throw new YamlError('anchors, aliases and tags are not supported', l.n);
    if (s[0] === '|' || s[0] === '>') throw new YamlError('block scalar in an unsupported position', l.n);
    if (s === '?' || s.startsWith('? ')) throw new YamlError('complex keys are not supported', l.n);
    return scalar(s);
  }
}

function isSeqItem(content) {
  return content === '-' || content.startsWith('- ');
}

function fold(lines) {
  let out = '';
  for (let i = 0; i < lines.length; i++) {
    if (lines[i] === '') out += '\n';
    else out += (out && !out.endsWith('\n') ? ' ' : '') + lines[i];
  }
  return out;
}

function balanced(s) {
  let depth = 0;
  let quote = null;
  for (let i = 0; i < s.length; i++) {
    const c = s[i];
    if (quote) {
      if (quote === '"' && c === '\\') i++;
      else if (c === quote) quote = null;
    } else if (c === '"' || c === "'") quote = c;
    else if (c === '[' || c === '{') depth++;
    else if (c === ']' || c === '}') depth--;
  }
  return depth <= 0 && !quote;
}

const INT = /^[-+]?(0|[1-9][0-9_]*)$/;
const FLOAT = /^[-+]?(\.[0-9]+|[0-9][0-9_]*(\.[0-9_]*)?)([eE][-+]?[0-9]+)?$/;
const HEX = /^0x[0-9a-fA-F_]+$/;
const OCT = /^0o[0-7_]+$/;
const NULLS = new Set(['', '~', 'null', 'Null', 'NULL']);
const TRUE = new Set(['true', 'True', 'TRUE']);
const FALSE = new Set(['false', 'False', 'FALSE']);
// Words YAML 1.1 readers treat as booleans; the writer quotes them to be safe.
const BOOLISH = /^(y|n|yes|no|on|off)$/i;

function scalar(s) {
  if (NULLS.has(s)) return null;
  if (TRUE.has(s)) return true;
  if (FALSE.has(s)) return false;
  if (INT.test(s) || FLOAT.test(s) || HEX.test(s) || OCT.test(s)) {
    const n = Number(s.replace(/_/g, '').replace(/^\+/, ''));
    if (!Number.isNaN(n)) return String(n) === s ? n : new Verbatim(s, n);
  }
  return s;
}

// Flow syntax: [a, b], {k: v}, and quoted scalars.
class Flow {
  constructor(s, line) { this.s = s; this.i = 0; this.line = line; }

  fail(msg) { throw new YamlError(msg, this.line); }
  ws() { while (this.s[this.i] === ' ') this.i++; }
  end() { this.ws(); if (this.i < this.s.length) this.fail(`unexpected "${this.s.slice(this.i)}"`); }

  value() {
    this.ws();
    const c = this.s[this.i];
    if (c === '[') return this.seq();
    if (c === '{') return this.map();
    if (c === '"' || c === "'") return this.quoted();
    return this.plain(/[,\]}]/);
  }

  seq() {
    this.i++;
    const out = [];
    for (;;) {
      this.ws();
      if (this.i >= this.s.length) this.fail('unclosed [');
      if (this.s[this.i] === ']') { this.i++; return out; }
      out.push(this.value());
      this.ws();
      if (this.s[this.i] === ',') this.i++;
      else if (this.s[this.i] !== ']') this.fail('expected , or ]');
    }
  }

  map() {
    this.i++;
    const out = {};
    for (;;) {
      this.ws();
      if (this.i >= this.s.length) this.fail('unclosed {');
      if (this.s[this.i] === '}') { this.i++; return out; }
      let key;
      if (this.s[this.i] === '"' || this.s[this.i] === "'") key = this.quoted();
      else {
        const start = this.i;
        while (this.i < this.s.length && !/[,}]/.test(this.s[this.i])
          && !(this.s[this.i] === ':' && (this.i + 1 >= this.s.length || /[ ,}]/.test(this.s[this.i + 1])))) this.i++;
        key = this.s.slice(start, this.i).trim();
        if (key === '') this.fail('empty key');
      }
      this.ws();
      let v = null;
      if (this.s[this.i] === ':') { this.i++; v = this.value(); }
      if (Object.prototype.hasOwnProperty.call(out, key)) this.fail(`key "${key}" is defined twice`);
      out[key] = v;
      this.ws();
      if (this.s[this.i] === ',') this.i++;
      else if (this.s[this.i] !== '}') this.fail('expected , or }');
    }
  }

  plain(stop) {
    const start = this.i;
    while (this.i < this.s.length && !stop.test(this.s[this.i])) this.i++;
    const t = this.s.slice(start, this.i).trim();
    if (/^[&*!%@`|>]/.test(t)) this.fail('anchors, aliases and tags are not supported');
    return scalar(t);
  }

  quoted() {
    const q = this.s[this.i++];
    let out = '';
    for (;;) {
      if (this.i >= this.s.length) this.fail('unclosed quote');
      const c = this.s[this.i++];
      if (q === "'") {
        if (c === "'") {
          if (this.s[this.i] === "'") { out += "'"; this.i++; } else return out;
        } else out += c;
      } else if (c === '"') {
        return out;
      } else if (c === '\\') {
        out += this.escape();
      } else out += c;
    }
  }

  escape() {
    const c = this.s[this.i++];
    const simple = { n: '\n', t: '\t', r: '\r', '0': '\0', '"': '"', '\\': '\\', '/': '/', ' ': ' ', e: '\x1b', a: '\x07', b: '\b', f: '\f', v: '\v' };
    if (c in simple) return simple[c];
    const len = { x: 2, u: 4, U: 8 }[c];
    if (len) {
      const hex = this.s.slice(this.i, this.i + len);
      if (!new RegExp(`^[0-9a-fA-F]{${len}}$`).test(hex)) this.fail('bad escape');
      this.i += len;
      return String.fromCodePoint(parseInt(hex, 16));
    }
    return this.fail(`unsupported escape \\${c}`);
  }
}

// ---------- writing ----------

/** Serialises a value in canonical block style. An empty mapping is an empty file. */
export function stringifyYaml(value) {
  if (value == null) return '';
  if (isMap(value) && Object.keys(value).length === 0) return '';
  if (isMap(value)) return mapLines(value, 0).join('\n') + '\n';
  if (Array.isArray(value)) return seqLines(value, 0).join('\n') + '\n';
  return scalarText(value, false) + '\n';
}

function isMap(v) {
  return v !== null && typeof v === 'object' && !Array.isArray(v) && !(v instanceof Verbatim);
}

function pad(n) {
  return ' '.repeat(n);
}

function mapLines(obj, indent) {
  const out = [];
  for (const [k, v] of Object.entries(obj)) {
    if (v === undefined) continue;
    out.push(...entryLines(`${pad(indent)}${keyText(k)}:`, v, indent));
  }
  return out;
}

// One "prefix value" entry; prefix is "key:" or "-".
function entryLines(prefix, v, indent) {
  if (Array.isArray(v)) {
    if (v.length === 0) return [`${prefix} []`];
    const flow = flowSeq(v);
    if (flow) return [`${prefix} ${flow}`];
    return [prefix, ...seqLines(v, indent + 2)];
  }
  if (isMap(v)) {
    if (Object.keys(v).length === 0) return [`${prefix} {}`];
    return [prefix, ...mapLines(v, indent + 2)];
  }
  if (typeof v === 'string' && blockable(v)) return [`${prefix} ${blockHeader(v)}`, ...blockLines(v, indent + 2)];
  return [`${prefix} ${scalarText(v, false)}`];
}

function seqLines(arr, indent) {
  const out = [];
  for (const v of arr) {
    if (isMap(v) && Object.keys(v).length > 0) {
      // "- key: value" with the item's other keys aligned under the first.
      const lines = mapLines(v, indent + 2);
      lines[0] = `${pad(indent)}- ${lines[0].slice(indent + 2)}`;
      out.push(...lines);
    } else {
      out.push(...entryLines(`${pad(indent)}-`, v, indent));
    }
  }
  return out;
}

// Short lists of simple scalars read better on one line: tools: [a, b, c].
function flowSeq(arr) {
  if (!arr.every((v) => v === null || typeof v !== 'object' || v instanceof Verbatim)) return null;
  if (arr.some((v) => typeof v === 'string' && /[\n\r]/.test(v))) return null;
  const text = `[${arr.map((v) => scalarText(v, true)).join(', ')}]`;
  return text.length <= 100 ? text : null;
}

// A multi-line string can be a | block when its lines survive the trip:
// no leading spaces on the first line, no trailing whitespace, no control characters.
function blockable(s) {
  if (!s.includes('\n')) return false;
  if (/^[ \t\n]/.test(s) || /[ \t]\n/.test(s) || /[ \t]$/.test(s)) return false;
  // eslint-disable-next-line no-control-regex
  return !/[\x00-\x08\x0b-\x1f\x7f\r]/.test(s);
}

function blockHeader(s) {
  const trailing = /\n*$/.exec(s)[0].length;
  return trailing === 0 ? '|-' : trailing === 1 ? '|' : '|+';
}

function blockLines(s, indent) {
  const trailing = /\n*$/.exec(s)[0].length;
  const lines = s.slice(0, s.length - trailing).split('\n').map((l) => (l === '' ? '' : pad(indent) + l));
  for (let i = 1; i < trailing; i++) lines.push('');
  return lines;
}

function keyText(k) {
  return /^[A-Za-z_][A-Za-z0-9_./-]*$/.test(k) && !NULLS.has(k) && !TRUE.has(k) && !FALSE.has(k) && !BOOLISH.test(k)
    ? k : JSON.stringify(k);
}

function scalarText(v, inFlow) {
  if (v === null || v === undefined) return 'null';
  if (v instanceof Verbatim) return v.text;
  if (typeof v === 'boolean') return v ? 'true' : 'false';
  if (typeof v === 'number') return Number.isFinite(v) ? String(v) : JSON.stringify(String(v));
  const s = String(v);
  return plainSafe(s, inFlow) ? s : JSON.stringify(s);
}

// Whether a string reads back as the same string when written without quotes.
function plainSafe(s, inFlow) {
  if (s === '' || s !== s.trim()) return false;
  if (typeof scalar(s) !== 'string' || BOOLISH.test(s)) return false;
  if (/^[-?:,[\]{}#&*!|>'"%@`]/.test(s)) return false;
  if (s.includes(': ') || s.includes(' #') || s.endsWith(':')) return false;
  // eslint-disable-next-line no-control-regex
  if (/[\x00-\x1f\x7f]/.test(s)) return false;
  if (inFlow && /[,[\]{}]/.test(s)) return false;
  return true;
}

// ---------- SKILL.md ----------

/**
 * Splits SKILL.md into its YAML front matter and Markdown body, the way the
 * server does. Returns null when there is no closed front matter block.
 */
export function splitFrontMatter(raw) {
  const text = String(raw ?? '').replace(/^﻿/, '').replace(/\r\n/g, '\n');
  if (!text.startsWith('---\n')) return null;
  const rest = text.slice(4);
  const end = rest.indexOf('\n---');
  if (end < 0) return null;
  const after = rest.slice(end + 4);
  const nl = after.indexOf('\n');
  return { front: rest.slice(0, end), body: nl >= 0 ? after.slice(nl + 1) : '' };
}

export function joinFrontMatter(frontObject, body) {
  return `---\n${stringifyYaml(frontObject)}---\n${body}`;
}
