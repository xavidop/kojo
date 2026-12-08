// Formatting of money, tokens, durations and times.

/** Go's zero time.Time serialises as year 1; treat it as "never". */
export function time(value) {
  if (!value) return null;
  const d = new Date(value);
  if (Number.isNaN(d.getTime()) || d.getUTCFullYear() < 1971) return null;
  return d;
}

export function money(n) {
  if (typeof n !== 'number' || Number.isNaN(n)) return '—';
  if (n === 0) return '$0';
  if (n < 0.01) return '<$0.01';
  return `$${n.toFixed(2)}`;
}

export function tokens(n) {
  if (typeof n !== 'number' || Number.isNaN(n)) return '—';
  if (n < 1000) return String(n);
  if (n < 1e6) return `${(n / 1000).toFixed(n < 10000 ? 1 : 0)}k`;
  return `${(n / 1e6).toFixed(2)}M`;
}

/**
 * A step's or a run's token counts as text. The input a provider read from
 * its cache is named on its own: it is not part of "in", and a coding-agent
 * CLI's cost includes it at the engine's cached rate.
 */
export function tokenCounts(tin, tout, cached) {
  const text = `${tokens(tin || 0)} in, ${tokens(tout || 0)} out`;
  return typeof cached === 'number' && cached > 0 ? `${text}, ${tokens(cached)} cached` : text;
}

export function percent(fraction, digits = 0) {
  if (typeof fraction !== 'number' || Number.isNaN(fraction)) return '—';
  return `${(fraction * 100).toFixed(digits)}%`;
}

export function duration(ms) {
  if (ms == null || Number.isNaN(ms) || ms < 0) return '—';
  if (ms < 1000) return `${Math.round(ms)}ms`;
  const s = ms / 1000;
  if (s < 60) return `${s < 10 ? s.toFixed(1) : Math.round(s)}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m ${String(Math.round(s % 60)).padStart(2, '0')}s`;
  const hrs = Math.floor(m / 60);
  return `${hrs}h ${String(m % 60).padStart(2, '0')}m`;
}

/** Time between two API timestamps; an unfinished span runs until now. */
export function span(start, end) {
  const a = time(start);
  if (!a) return null;
  const b = time(end) || new Date();
  return b - a;
}

const RTF = new Intl.RelativeTimeFormat('en', { numeric: 'auto' });
const UNITS = [['year', 31536e6], ['month', 2592e6], ['day', 864e5], ['hour', 36e5], ['minute', 6e4]];

export function relative(value) {
  const d = time(value);
  if (!d) return 'never';
  const diff = d - Date.now();
  for (const [unit, ms] of UNITS) {
    if (Math.abs(diff) >= ms) return RTF.format(Math.round(diff / ms), unit);
  }
  return diff > 0 ? 'in under a minute' : 'just now';
}

const DTF = new Intl.DateTimeFormat('en', { dateStyle: 'medium', timeStyle: 'medium' });
const DTF_SHORT = new Intl.DateTimeFormat('en', { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit', hour12: false });

export function dateTime(value) {
  const d = time(value);
  return d ? DTF.format(d) : '—';
}

export function shortDateTime(value) {
  const d = time(value);
  return d ? DTF_SHORT.format(d) : '—';
}

/** "+1:20" offset into a session, for the replay. */
export function offset(ms) {
  if (ms == null || Number.isNaN(ms)) return '';
  const s = Math.max(0, Math.round(ms / 1000));
  const m = Math.floor(s / 60);
  return `+${m}:${String(s % 60).padStart(2, '0')}`;
}

/** The tail of an id, enough to tell two apart in a dense table. */
export function shortId(id) {
  if (!id) return '';
  const i = id.indexOf('_');
  return i > 0 && id.length > i + 9 ? `${id.slice(0, i + 1)}…${id.slice(-6)}` : id;
}

/** issue_opened → "issue opened". */
export function words(s) {
  return String(s || '').replace(/[_:]/g, ' ');
}

// Trigger kinds whose plain words would not say what started the session.
const TRIGGER_NAMES = { branch_red: 'red default branch' };

/** A session's trigger kind in words: branch_red → "red default branch". */
export function triggerName(kind) {
  return TRIGGER_NAMES[kind] || words(kind);
}

/** A value for <input type="datetime-local"> as RFC 3339, or ''. */
export function localToRFC3339(v) {
  if (!v) return '';
  const d = new Date(v);
  return Number.isNaN(d.getTime()) ? '' : d.toISOString();
}
