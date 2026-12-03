// Doctor: the install's self-checks, run on demand.

import { h, set } from '../dom.js';
import { api } from '../api.js';
import { can } from '../state.js';
import { block, page, table, tag } from '../components/bits.js';
import { banner, emptyState, errorState, loadingState } from '../components/states.js';
import { dateTime } from '../format.js';

const KIND = { ok: 'ok', warn: 'warn', fail: 'fail' };

export default function doctor() {
  if (!can('operator')) {
    return page({ title: 'Doctor', narrow: true }, emptyState('Operators only', 'Running the checks needs the operator role.'));
  }
  const out = h('div', null, emptyState('Not run yet',
    'Doctor checks the database, the sandbox driver and its isolation, egress enforcement, forge permissions, branch protection, the model gateway and the budgets. Some checks start a test sandbox, so it runs only when you ask.'));
  const run = h('button', {
    class: 'btn btn--primary', type: 'button',
    on: {
      click: async () => {
        run.disabled = true;
        set(out, loadingState('Running the checks…'));
        try {
          set(out, report(await api.get('/doctor')));
        } catch (err) {
          set(out, errorState(err, () => run.click()));
        } finally {
          run.disabled = false;
          run.textContent = 'Run the checks again';
        }
      },
    },
  }, 'Run the checks');

  return page({ title: 'Doctor', sub: 'Is this install safe and able to work? The same checks as kojo doctor.', actions: run, narrow: true }, out);
}

function report(r) {
  const checks = Array.isArray(r?.checks) ? r.checks : [];
  const count = (s) => checks.filter((c) => c.status === s).length;
  const failed = count('fail');
  const warned = count('warn');
  return h('div', null,
    banner(failed ? 'error' : warned ? 'warn' : 'ok',
      failed ? `${failed} check${failed === 1 ? '' : 's'} failed` : warned ? `No failures, ${warned} warning${warned === 1 ? '' : 's'}` : 'Every check passed',
      h('p', null, `${checks.length} checks, run ${dateTime(new Date())}.`)),
    checks.length === 0 ? emptyState('The report has no checks', 'This process may not be able to run them.')
      : table([
        { label: h('span', { class: 'vh' }, 'Result'), class: 'shrink', cell: (c) => block(KIND[c.status] || 'queued') },
        { label: 'Check', cell: (c) => h('span', { class: 'table__title' }, c.name) },
        { label: 'Result', class: 'shrink', cell: (c) => tag(c.status || 'unknown', KIND[c.status] || 'line') },
        { label: 'Detail', class: 'table__main', cell: (c) => c.detail || '' },
      ], checks, { caption: 'Doctor checks' }));
}
