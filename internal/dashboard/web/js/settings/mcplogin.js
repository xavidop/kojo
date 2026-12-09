// The logins of the MCP servers form: how kōjō signs in to a url server
// (none, a credential, an OAuth sign-in or OAuth client credentials, with a
// client certificate beside any of them), the state of the saved entry's
// login with Connect and Disconnect, the logins no server signs in with any
// more, and what the page says when a sign-in comes back. The functions
// before the DOM part are pure: a Go test runs them under node.

import { h, safeUrl, set } from '../dom.js';
import { api } from '../api.js';
import { panel, table } from '../components/bits.js';
import { confirmDialog, openDialog } from '../components/dialog.js';
import { field, listEditor, selectInput, textInput } from '../components/form.js';
import { toast } from '../components/toast.js';
import { time } from '../format.js';

export const CHOICES = [
  { value: 'none', label: 'None' },
  { value: 'credential', label: 'A credential' },
  { value: 'oauth', label: 'OAuth sign-in' },
  { value: 'client_credentials', label: 'OAuth client credentials' },
];

const NAME = /^[a-z0-9-]{1,20}$/;
const NO_KEY = 'No secrets key: set secrets.key in kojo.yaml';
const MONTHS = ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec'];

const isObject = (v) => v != null && typeof v === 'object' && !Array.isArray(v);

/**
 * Text a provider or the server chose, as one line: control and format
 * characters (line breaks, bidirectional overrides, zero-width ones) become
 * spaces, runs of white space one, and it is cut at n characters.
 */
export function oneLine(v, n = 200) {
  const s = String(v ?? '').replace(/[\p{Cc}\p{Cf}\p{Zl}\p{Zp}]/gu, ' ').replace(/\s+/g, ' ').trim();
  const chars = Array.from(s);
  return chars.length > n ? `${chars.slice(0, n).join('')}…` : s;
}

/** How a server's entry signs in, as config.MCPServer.LoginKind says it: none, credential, oauth or client_credentials. */
export function loginChoice(server) {
  const s = server || {};
  if (isObject(s.oauth)) return s.oauth.grant === 'client_credentials' ? 'client_credentials' : 'oauth';
  return s.credential ? 'credential' : 'none';
}

/**
 * A copy of server signing in the way choice says: the other logins'
 * fields are removed, and the client certificate, which stands beside any
 * login, is kept. An OAuth sign-in with no field set is an empty oauth
 * block, which is how settings/mcp says "an admin's sign-in, kōjō
 * registering itself"; client credentials have no client ID and no
 * registration.
 */
export function applyChoice(server, choice) {
  const { credential, oauth, ...out } = server || {};
  const o = isObject(oauth) ? { ...oauth } : {};
  if (Array.isArray(o.scopes)) o.scopes = [...o.scopes];
  switch (choice) {
    case 'credential':
      out.credential = credential || '';
      break;
    case 'oauth':
      delete o.grant;
      out.oauth = o;
      break;
    case 'client_credentials':
      delete o.client_id;
      delete o.registration;
      out.oauth = { ...o, grant: 'client_credentials' };
      break;
    default:
  }
  return out;
}

// The credential types each select offers: a server's credential takes
// every type but a certificate and an OAuth client.
const FIELD_TYPES = {
  credential: (t) => t !== 'client_cert' && t !== 'oauth_client',
  client_cert: (t) => t === 'client_cert',
  client: (t) => t === 'oauth_client',
};

/**
 * The options of a credential select (field: credential, client_cert or
 * client), from GET /credentials's list: the credentials of the types the
 * field takes, each as "<name> · <type> · <hosts>". The entry's current
 * name stays when the list lacks it, or has it of another type, so a save
 * does not drop it without a word.
 */
export function credentialOptions(list, fieldName, current) {
  const fits = FIELD_TYPES[fieldName] || (() => false);
  const all = Array.isArray(list) ? list.filter((c) => isObject(c) && typeof c.name === 'string') : [];
  const out = all.filter((c) => fits(String(c.type || 'header')))
    .map((c) => ({ value: c.name, label: `${c.name} · ${c.type || 'header'} · ${Array.isArray(c.hosts) && c.hosts.length ? c.hosts.join(', ') : 'any host'}` }));
  if (current && !out.some((o) => o.value === current)) {
    const known = all.find((c) => c.name === current);
    out.push({ value: current, label: known ? `${current} · ${known.type || 'header'} · not a type this field takes` : `${current} · not in kojo.yaml` });
  }
  return out;
}

const pad = (n) => String(n).padStart(2, '0');
// A date in the browser's own time zone, with the year when it is not now's.
const day = (d, now) => `${d.getDate()} ${MONTHS[d.getMonth()]}${d.getFullYear() === now.getFullYear() ? '' : ` ${d.getFullYear()}`}`;
const dayTime = (d, now) => `${day(d, now)} ${pad(d.getHours())}:${pad(d.getMinutes())}`;

/**
 * The state of a server's login in words (mcplogin.State from GET
 * /mcp/logins): a first line that starts with ● (it works), ○ (not
 * connected) or ▲ (it needs an admin), and the last failure, when there is
 * one, as a second line. org words it for an inherited server on a
 * repository's page. The account and who connected it are made one line:
 * the provider chose the account.
 */
export function stateLine(state, now = new Date(), { org } = {}) {
  if (!isObject(state)) return [];
  if (state.kind === 'client_credentials') return ['● Client credentials: kōjō asks for a token when it needs one'];
  const failure = state.last_failure ? `Last failure: ${oneLine(state.last_failure, 512)}` : '';
  const expiry = time(state.expiry);
  // The day is the token's expiry, named only once it has come: a provider
  // that ends the grant earlier leaves the expiry as it was.
  const expired = () => [`▲ Sign-in expired${expiry && expiry <= now ? ` ${day(expiry, now)}` : ''}`, failure].filter(Boolean);
  switch (state.status) {
    case 'connected': {
      if (!state.refreshable && expiry && expiry <= now) return expired();
      let line = org ? '● Connected for the organisation' : '● Connected';
      const account = oneLine(state.account, 80);
      if (account) line += ` as ${account}`;
      const by = oneLine(state.connected_by, 80);
      const at = time(state.connected_at);
      const who = [by && `by ${by}`, at && day(at, now)].filter(Boolean).join(', ');
      if (who) line += ` · ${who}`;
      if (!state.refreshable && expiry) line += ` · until ${dayTime(expiry, now)}, then sign in again`;
      return [line, failure].filter(Boolean);
    }
    case 'needs_login':
      return expired();
    case 'no_key':
      // A login kōjō stored and cannot open: secrets.key is not set (no row
      // was read), or it is sealed under a key kojo.yaml no longer lists.
      return [time(state.connected_at) ? '▲ Sealed under a key kojo.yaml no longer lists: connect again' : `▲ ${NO_KEY}`];
    default:
      return [org ? '○ Not connected for the organisation' : '○ Not connected'];
  }
}

/**
 * The buttons of a server's login: [{action, label, disabled, title}].
 * Connect for one that is not connected; Connect again and Disconnect for a
 * stored one; none for client credentials, which keep no login. Connect
 * signs in to the saved entry, so it waits while the form has changes
 * (dirty), and it needs secrets.key.
 */
export function buttonsFor(state, dirty) {
  const st = isObject(state) ? state : {};
  if (st.kind === 'client_credentials') return [];
  const status = st.status || 'not_connected';
  const stored = status === 'connected' || status === 'needs_login' || (status === 'no_key' && !!time(st.connected_at));
  const connect = { action: 'connect', label: stored ? 'Connect again' : 'Connect', disabled: false, title: '' };
  if (status === 'no_key' && !stored) Object.assign(connect, { disabled: true, title: NO_KEY });
  else if (dirty) Object.assign(connect, { disabled: true, title: 'Save your changes first' });
  return stored ? [connect, { action: 'disconnect', label: 'Disconnect', disabled: false, title: '' }] : [connect];
}

/**
 * Where Continue sends the browser, from Connect's answer: {href, host} of
 * its authorize_url when that is a plain http or https address (no user
 * name or password before the host), else null and nothing is opened. The
 * host is read here, once, from the address the browser goes to, so the
 * dialog names that host and no other.
 */
export function continueTo(started) {
  const href = safeUrl(started?.authorize_url);
  if (!href) return null;
  const u = new URL(href);
  if (u.username || u.password) return null;
  return { href, host: u.host };
}

/**
 * The words of the dialog Connect shows before the browser leaves, from
 * Connect's answer and the server's name ({server, authorize_url, issuer}):
 * the host the browser goes to (continueTo's), the authorization server
 * when its host is another, and that sessions act as the account signed
 * in with.
 */
export function dialogText(started) {
  const host = continueTo(started)?.host || '';
  let issuerHost = '';
  try {
    issuerHost = new URL(started?.issuer).host;
  } catch {
    issuerHost = '';
  }
  const lines = [`Your browser will go to ${host} to sign in.`];
  if (started?.issuer && issuerHost !== host) lines.push(`Authorization server: ${oneLine(started.issuer, 512)}`);
  lines.push('Every session that may use this server will act as the account you sign in with; use a service account.');
  return { title: `Connect ${oneLine(started?.server, 40)}`, lines, continueLabel: `Continue to ${host}`, cancelLabel: 'Cancel' };
}

const RESULTS = {
  connected: (server) => `Connected ${server}`,
  denied: () => 'The sign-in was refused or cancelled at the provider',
  expired: () => 'The sign-in took longer than 10 minutes: connect again',
  state: () => 'This sign-in was not started in this browser, or was used already',
  issuer: () => 'The answer came from another authorization server than the one asked: nothing was stored',
  other_admin: () => 'Sign in to kōjō as the admin who pressed Connect',
  replaced: () => "The server's entry changed while you signed in: connect again",
  exchange: () => 'The provider gave no token: see the server log',
  no_key: () => NO_KEY,
};

// What a sign-in that says it connected gets when the listing that would
// confirm it could not be read.
const UNREAD = 'The logins could not be read, so whether the sign-in finished is not known: reload the page';

/**
 * What the page says when the browser comes back from a sign-in, by the
 * callback's result code. server comes from the address, so only a server
 * name is repeated.
 */
export function resultMessage(code, server) {
  const say = Object.hasOwn(RESULTS, code) ? RESULTS[code] : null;
  return say ? say(NAME.test(server || '') ? server : 'the server') : 'The sign-in did not finish';
}

/**
 * What the page says when the browser comes back from a sign-in, from the
 * address's parameters (result and login), the listing of GET /mcp/logins
 * the page has just read, and the page's scope: {message, error}, or null
 * with no result. The address can be typed by anyone, so "Connected" is
 * said only when the listing shows that server's login connected in the
 * page's scope; otherwise the sign-in did not finish, unless the listing
 * could not be read (null), when nothing is known. The other results are
 * failures and are said as they come.
 */
export function signInResult(params, listing, scope) {
  const code = params?.get('result');
  if (code == null) return null;
  const server = params.get('login') || '';
  if (code === 'connected') {
    if (!Array.isArray(listing?.logins)) return { message: UNREAD, error: true };
    const where = scope || 'org';
    const l = listing.logins.find((x) => isObject(x) && x.server === server && x.scope === where);
    if (l?.status !== 'connected') return { message: resultMessage('', server), error: true };
  }
  return { message: resultMessage(code, server), error: code !== 'connected' };
}

/**
 * What stops a save of a url server's login, in words, or '': a credential
 * login with no credential chosen (it would be saved as no login), client
 * credentials without their client, and a client beside a client ID.
 */
export function loginProblem(name, s) {
  if (!isObject(s) || s.url === undefined) return '';
  const choice = s.choice || loginChoice(s);
  const o = isObject(s.oauth) ? s.oauth : {};
  if (choice === 'credential' && !s.credential) return `Server ${name} signs in with a credential: choose one, or choose another login.`;
  if (choice === 'client_credentials' && !o.client) return `Server ${name} signs in with client credentials: choose its client, a credential of type oauth_client.`;
  if (o.client && o.client_id) return `Server ${name} names a client and a client ID: keep one. A client has its secret in kojo.yaml; a client ID is a public client.`;
  return '';
}

// ----- the page

/**
 * What the form needs to show logins: GET /mcp/logins (the scope's
 * servers' logins; on the organisation's page every scope's logins without
 * a server, since a repository that left repos has no page) and GET
 * /credentials. Both are an admin's: for anyone else, and when they fail,
 * logins and credentials are null, with loginsError the reason (none for a
 * refusal by role).
 */
export async function loadLogins(scope) {
  const inRepo = !!scope && scope !== 'org';
  const [logins, credentials] = await Promise.all([
    api.get('/mcp/logins', inRepo ? { scope } : undefined)
      .then((r) => (isObject(r) && Array.isArray(r.logins) ? { logins: r, loginsError: '' } : { logins: null, loginsError: 'The logins could not be read.' }))
      .catch((err) => ({ logins: null, loginsError: err?.forbidden ? '' : err?.message || 'The logins could not be read.' })),
    api.get('/credentials').then((l) => (Array.isArray(l) ? l : null)).catch(() => null),
  ]);
  return { ...logins, credentials };
}

const MARKS = { '●': 'ok', '○': 'off', '▲': 'warn' };

// The state lines: the first with its mark coloured (and hidden from
// screen readers, which read the words), the rest as hints.
function stateNodes(lines) {
  return h('div', { class: 'login__lines' }, lines.map((l, i) => {
    if (i > 0) return h('span', { class: 'login__failure' }, l);
    const mark = l.charAt(0);
    return MARKS[mark]
      ? h('span', null, h('span', { class: `login__mark login__mark--${MARKS[mark]}`, 'aria-hidden': 'true' }, mark), l.slice(1))
      : h('span', null, l);
  }));
}

/**
 * Shows what became of a sign-in when the browser comes back from it
 * (/settings/mcp?login=<server>&result=<code>), in signInResult's words
 * against listing (GET /mcp/logins as the page read it) and the page's
 * scope, and takes the two parameters out of the address.
 */
export function announceResult(listing, scope) {
  const url = new URL(window.location.href);
  const said = signInResult(url.searchParams, listing, scope);
  if (!said) return;
  url.searchParams.delete('result');
  url.searchParams.delete('login');
  window.history.replaceState(null, '', url.pathname + url.search + url.hash);
  toast(said.message, said.error ? 'error' : undefined);
}

/**
 * The Login fields of a url server: the choice, the chosen login's fields
 * and the client certificate. s is the form's server (s.choice is the
 * choice), changed the form's change callback, credentials GET
 * /credentials's list, or null when it could not be read (a name is then
 * typed, as before there was a list).
 */
export function loginEditor(s, { readOnly, changed, credentials }) {
  const wrap = h('div', { class: 'formgrid' });
  const pick = (fieldName, value, none, onChange) => (Array.isArray(credentials)
    ? selectInput([{ value: '', label: none }, ...credentialOptions(credentials, fieldName, value)], value || '', { disabled: readOnly, onChange })
    : textInput({ value: value || '', mono: true, readOnly, placeholder: 'none', onChange: (v) => onChange(v.trim()) }));
  const setOAuth = (k, v) => {
    const o = { ...(isObject(s.oauth) ? s.oauth : {}) };
    if (v == null || v === '' || (Array.isArray(v) && v.length === 0)) delete o[k];
    else o[k] = v;
    s.oauth = o;
    changed();
  };
  const draw = (focus) => {
    const choice = s.choice;
    const o = isObject(s.oauth) ? s.oauth : {};
    const scopes = listEditor('Scopes', o.scopes || [], {
      placeholder: 'issues:read', disabled: readOnly, addLabel: 'Add scope',
      hint: 'Exactly the scopes to ask for. With none, what the server and its authorization server name.',
      onChange: (v) => setOAuth('scopes', v),
    });
    const issuer = field('Issuer', textInput({ value: o.issuer || '', mono: true, readOnly, placeholder: 'https://auth.example.com', onChange: (v) => setOAuth('issuer', v.trim()) }),
      { hint: 'The authorization server, for a server that does not name one.' });
    const more = (...fields) => h('details', { class: 'login__more', open: !!(o.issuer || o.registration || (o.scopes || []).length) },
      h('summary', null, 'More'), h('div', { class: 'formgrid' }, fields));
    set(wrap,
      h('div', { class: 'fields' },
        field('Login', selectInput(CHOICES, choice, {
          disabled: readOnly,
          onChange: (v) => {
            const next = applyChoice(s, v);
            for (const k of Object.keys(s)) if (!(k in next)) delete s[k];
            Object.assign(s, next, { choice: v });
            draw(true);
            changed();
          },
        }), { hint: 'How kōjō signs in to the server. An OAuth sign-in is made with Connect once the server is saved.' }),
        choice === 'credential' && field('Credential', pick('credential', s.credential, 'Choose a credential', (v) => { s.credential = v; changed(); }),
          { hint: 'A credential of kojo.yaml, set on kōjō’s requests to the server. Its value is never entered here.' }),
        (choice === 'oauth' || choice === 'client_credentials') && field('Client', pick('client', o.client, choice === 'oauth' ? 'None' : 'Choose a client', (v) => setOAuth('client', v)),
          { hint: choice === 'oauth' ? 'A client registered by hand, its secret in kojo.yaml (type oauth_client).' : 'The client kōjō signs in as, its secret in kojo.yaml (type oauth_client).' }),
        choice === 'oauth' && field('Client ID', textInput({ value: o.client_id || '', mono: true, readOnly, placeholder: 'none', onChange: (v) => setOAuth('client_id', v.trim()) }),
          { hint: 'A public client registered by hand. With neither, kōjō registers itself.' })),
      choice === 'oauth' && more(scopes, issuer, field('Registration', selectInput([
        { value: '', label: 'Automatic' }, { value: 'document', label: 'Client ID metadata document' }, { value: 'dynamic', label: 'Dynamic registration' },
      ], o.registration || '', { disabled: readOnly, onChange: (v) => setOAuth('registration', v) }), { hint: 'How kōjō registers itself when no client is named.' })),
      choice === 'client_credentials' && more(scopes, issuer),
      h('div', { class: 'fields' },
        field('Client certificate', pick('client_cert', s.client_cert, 'None', (v) => { if (v) s.client_cert = v; else delete s.client_cert; changed(); }),
          { hint: 'A certificate of kojo.yaml (type client_cert), presented to the server’s own address and to nothing else.' })));
    if (focus) wrap.querySelector('select')?.focus();
  };
  draw();
  return wrap;
}

/**
 * The logins part of the MCP servers form on the page of scope. extra is
 * what loadLogins read; dirty() says whether the form has unsaved changes.
 * row(name, s) is a server's state line with its buttons, about its saved
 * entry; refresh() draws the rows again (the form calls it after every
 * edit); reset() forgets them before the form draws its servers again;
 * orgLine(name) is an inherited server's state, read only; leftovers() is
 * the panel of logins without a server.
 */
export function loginsView({ scope, extra, readOnly, dirty }) {
  const pageScope = scope || 'org';
  const inRepo = pageScope !== 'org';
  let data = extra?.logins || null;
  let error = extra?.loginsError || '';
  const rows = new Map();
  // The servers whose Connect or Disconnect is in flight, and the leftovers
  // ("<scope> <server>") whose Remove is: their buttons wait.
  const busy = new Set();
  const removing = new Set();
  const leftHost = h('div');

  const stateOf = (name, where) => (data?.logins || []).find((l) => isObject(l) && l.server === name && l.scope === where) || null;

  function drawRow(el, name, s) {
    if (s.choice !== 'oauth' && s.choice !== 'client_credentials') return set(el);
    if (!data) return set(el, error && h('p', { class: 'field__hint' }, `The sign-in state could not be read: ${oneLine(error, 512)}`));
    const saved = stateOf(name, pageScope);
    // The line is about the saved entry: an entry not saved yet with this
    // login has none, and Connect waits for the save.
    const st = saved && saved.kind === s.choice ? saved
      : { kind: s.choice, status: s.choice === 'client_credentials' ? 'connected' : data.secrets_key ? 'not_connected' : 'no_key' };
    const buttons = readOnly ? [] : buttonsFor(st, dirty()).map((b) => h('button', {
      class: `btn btn--small${b.action === 'disconnect' ? ' btn--quiet' : ''}`, type: 'button',
      disabled: b.disabled || busy.has(name), title: b.title || null,
      on: { click: () => (b.action === 'connect' ? connect(name) : disconnect(name, st)) },
    }, b.label));
    return set(el, h('div', { class: 'login__state' }, stateNodes(stateLine(st)), buttons));
  }

  function refresh() {
    for (const [name, r] of rows) drawRow(r.el, name, r.s);
  }

  async function reload() {
    try {
      const r = await api.get('/mcp/logins', inRepo ? { scope: pageScope } : undefined);
      if (isObject(r) && Array.isArray(r.logins)) {
        data = r;
        error = '';
      }
    } catch (err) {
      error = err?.message || 'The logins could not be read.';
    }
    refresh();
    set(leftHost, leftovers());
  }

  async function connect(name) {
    busy.add(name);
    refresh();
    try {
      const started = await api.post('/mcp/logins/connect', { scope: pageScope, server: name });
      // The dialog names the host of the very address Continue opens.
      const to = continueTo(started);
      if (!to) {
        toast(`${name} could not be connected: the address to sign in at is not a plain http or https address, so nothing was opened.`, 'error');
        return;
      }
      const t = dialogText({ ...started, server: name });
      openDialog({
        title: t.title,
        body: t.lines.map((l) => h('p', null, l)),
        submitLabel: t.continueLabel,
        cancelLabel: t.cancelLabel,
        onSubmit: () => { window.location.assign(to.href); },
      });
    } catch (err) {
      toast(err?.status === 500 ? `${name} could not be connected: kōjō failed (see its log).` : err?.message || `${name} could not be connected.`, 'error');
    } finally {
      busy.delete(name);
      refresh();
    }
  }

  async function disconnect(name, st) {
    const ok = await confirmDialog({
      title: `Disconnect ${name}?`,
      message: 'Sessions get none of its tools until an admin connects it again. kōjō deletes the login and revokes its tokens where the provider allows it.',
      confirmLabel: 'Disconnect',
      danger: true,
    });
    if (!ok) return;
    busy.add(name);
    refresh();
    try {
      const r = await api.del('/mcp/logins', { query: { scope: st.scope || pageScope, server: name } });
      toast(r?.revoked ? `Disconnected ${name}: its tokens were revoked` : `Disconnected ${name}`);
    } catch (err) {
      toast(err?.message || `${name} could not be disconnected.`, 'error');
    }
    await reload();
    busy.delete(name);
    refresh();
  }

  async function remove(l) {
    const server = oneLine(l.server, 40);
    const ok = await confirmDialog({
      title: `Remove the login of ${server}?`,
      message: 'No server signs in with it. Once removed, a rollback of settings/mcp that brings the server back needs a new sign-in. kōjō revokes its tokens where the provider allows it.',
      confirmLabel: 'Remove',
      danger: true,
    });
    if (!ok) return;
    const key = `${l.scope} ${l.server}`;
    removing.add(key);
    set(leftHost, leftovers());
    try {
      await api.del('/mcp/logins', { query: { scope: l.scope, server: l.server } });
      toast(`Removed the login of ${server}`);
    } catch (err) {
      toast(err?.message || `The login of ${server} could not be removed.`, 'error');
    }
    removing.delete(key);
    await reload();
  }

  function leftovers() {
    const list = (data?.leftovers || []).filter(isObject);
    if (list.length === 0) return null;
    return panel('Logins without a server', { meta: 'kept, unused, until removed', flush: true },
      h('p', { class: 'field__hint login__note' }, 'No entry of settings/mcp signs in with these any more. Each is kept so that a rollback needs no new sign-in.'),
      table([
        { label: 'Server', cell: (l) => h('span', { class: 'mono' }, oneLine(l.server, 40)) },
        !inRepo && { label: 'Scope', cell: (l) => h('span', { class: 'mono' }, oneLine(l.scope, 200)) },
        { label: 'Why', cell: (l) => oneLine(l.reason, 200) },
        { label: 'Connected', cell: (l) => {
          const at = time(l.connected_at);
          return [l.connected_by && `by ${oneLine(l.connected_by, 80)}`, at && day(at, new Date())].filter(Boolean).join(', ') || '—';
        } },
        !readOnly && { label: '', cell: (l) => h('button', {
          class: 'btn btn--small btn--quiet', type: 'button', disabled: removing.has(`${l.scope} ${l.server}`), on: { click: () => remove(l) },
        }, 'Remove') },
      ].filter(Boolean), list, { caption: 'Logins without a server' }));
  }

  return {
    row(name, s) {
      const el = h('div');
      rows.set(name, { el, s });
      drawRow(el, name, s);
      return el;
    },
    refresh,
    reset() { rows.clear(); },
    orgLine(name) {
      const st = inRepo ? stateOf(name, 'org') : null;
      return st && (st.kind === 'oauth' || st.kind === 'client_credentials')
        ? h('div', { class: 'login__state' }, stateNodes(stateLine(st, new Date(), { org: true })))
        : null;
    },
    leftovers() {
      set(leftHost, leftovers());
      return leftHost;
    },
  };
}
