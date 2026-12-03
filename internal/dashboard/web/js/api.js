// The JSON API client. One place adds the CSRF header, turns error bodies
// into ApiError, and announces a 401 so the app can show the sign-in screen.

const BASE = '/api/v1';

export class ApiError extends Error {
  constructor(status, message) {
    super(message);
    this.name = 'ApiError';
    this.status = status;
  }
  get forbidden() { return this.status === 403; }
  get notFound() { return this.status === 404; }
  get conflict() { return this.status === 409; }
}

/** Builds /api/v1 + path + ?query, leaving out empty values. */
export function apiUrl(path, query) {
  const qs = new URLSearchParams();
  for (const [k, v] of Object.entries(query || {})) {
    if (v !== undefined && v !== null && v !== '') qs.set(k, v);
  }
  const s = qs.toString();
  return BASE + path + (s ? `?${s}` : '');
}

async function request(method, path, { query, body, text, contentType, signal } = {}) {
  const headers = { Accept: 'application/json' };
  const init = { method, headers, signal, credentials: 'same-origin' };
  if (method !== 'GET') headers['X-Kojo-Csrf'] = '1';
  if (text !== undefined) {
    headers['Content-Type'] = contentType || 'text/plain';
    init.body = text;
  } else if (body !== undefined) {
    headers['Content-Type'] = 'application/json';
    init.body = JSON.stringify(body);
  }
  let res;
  try {
    res = await fetch(apiUrl(path, query), init);
  } catch (err) {
    if (err.name === 'AbortError') throw err;
    throw new ApiError(0, 'The server did not answer. Check that kōjō is running and try again.');
  }
  if (res.status === 401) {
    window.dispatchEvent(new CustomEvent('kojo:unauthorized'));
    throw new ApiError(401, 'Sign in to continue.');
  }
  if (res.status === 204) return null;
  const type = res.headers.get('Content-Type') || '';
  if (!res.ok) {
    let message = `The server answered ${res.status}.`;
    if (type.includes('json')) {
      const data = await res.json().catch(() => null);
      if (data && typeof data.error === 'string') message = data.error;
    }
    throw new ApiError(res.status, message);
  }
  return type.includes('json') ? res.json() : res.text();
}

export const api = {
  get: (path, query, opts) => request('GET', path, { ...opts, query }),
  post: (path, body, opts) => request('POST', path, { ...opts, body }),
  put: (path, body, opts) => request('PUT', path, { ...opts, body }),
  del: (path, opts) => request('DELETE', path, opts),
  /** POST a raw text body (config apply takes YAML). */
  postText: (path, text, opts) => request('POST', path, { ...opts, text }),
};
