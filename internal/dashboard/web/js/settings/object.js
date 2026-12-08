// What a settings page opens with.

import { api } from '../api.js';

/**
 * Reads meta.object at scope. inherited says a repository has no value of
 * its own: current is then the organisation's.
 *
 * kōjō seeds most objects at its first start. One it does not seed
 * (meta.unseeded) exists only once someone saved it, and until then the
 * server answers 404 for the organisation too. That is an object with
 * nothing in it, not a page that is missing: current is then
 * { role, absent: true }, the form opens empty and the first save creates
 * the object. The server's answer would name the role a save needs; with no
 * answer it is meta.unseeded.
 */
export async function readObject(scope, meta) {
  const read = (s) => api.get('/config/object', { scope: s, object: meta.object });
  const absent = (err) => {
    if (!(err.notFound && meta.unseeded)) throw err;
    return { role: meta.unseeded, absent: true };
  };
  try {
    return { current: await read(scope), inherited: false };
  } catch (err) {
    if (!err.notFound) throw err;
    if (scope === 'org') return { current: absent(err), inherited: false };
  }
  // A repository without its own value uses the organisation's.
  return { current: await read('org').catch(absent), inherited: true };
}
