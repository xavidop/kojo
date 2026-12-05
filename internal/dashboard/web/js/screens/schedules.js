// Schedules: recurring jobs. They live in the "schedules" config object of
// their scope, so every change is a revision with history and rollback.

import { h, set } from '../dom.js';
import { api } from '../api.js';
import { can, enabledRepoIds, orgSkills } from '../state.js';
import { block, page, panel, table, tag } from '../components/bits.js';
import { banner, emptyState, loader } from '../components/states.js';
import { checkbox, checklist, field, selectInput, textArea, textInput } from '../components/form.js';
import { confirmDialog, openDialog } from '../components/dialog.js';
import { toast, toastError } from '../components/toast.js';
import { history } from '../components/history.js';
import { gitBanner, proposalToast } from '../components/factory.js';
import { relative, shortDateTime, time } from '../format.js';

export default function schedules() {
  const editable = can('operator');
  const side = h('div');
  const drawHistory = () => set(side, history({
    scope: 'org', object: 'schedules', canRollback: editable, noun: 'list of schedules',
    onRolledBack: () => { list.refresh(); drawHistory(); },
  }));
  const refresh = () => { list.refresh(); drawHistory(); };

  const list = loader(() => api.get('/schedules').then((r) => r.schedules || []), (rows) => {
    if (rows.length === 0) {
      return emptyState('No schedules', editable
        ? 'Describe a recurring job in words above, or add one by hand.'
        : 'Someone with the operator role can add one.');
    }
    return table([
      { label: h('span', { class: 'vh' }, 'State'), class: 'shrink', cell: (s) => (s.enabled === false ? block('cancelled', 'Disabled') : block('ok', 'Enabled')) },
      {
        label: 'Schedule', class: 'table__main',
        cell: (s) => [
          h('span', { class: 'table__title mono' }, s.name),
          s.enabled === false && [' ', tag('disabled', 'line')],
          s.scope !== 'org' && h('span', { class: 'table__sub' }, s.scope),
          s.prompt && h('span', { class: 'muted' }, ' ', s.prompt),
        ],
      },
      {
        label: 'When',
        cell: (s) => [h('span', { class: 'mono nowrap' }, s.cron), h('span', { class: 'table__sub' }, [describeCron(s.cron), s.timezone || 'UTC'].filter(Boolean).join(', '))],
      },
      { label: 'Skill', cell: (s) => h('span', { class: 'mono' }, s.skill) },
      {
        label: 'Repositories',
        cell: (s) => ((s.repos || []).length ? h('span', { class: 'mono' }, s.repos.join(', ')) : h('span', { class: 'muted' }, s.scope === 'org' ? 'every enabled one' : 'its own')),
      },
      {
        label: 'Last run', class: 'nowrap',
        cell: (s) => (time(s.last_run)
          ? (s.last_session ? h('a', { href: `/sessions/${encodeURIComponent(s.last_session)}` }, relative(s.last_run)) : relative(s.last_run))
          : h('span', { class: 'faint' }, 'never')),
      },
      {
        label: 'Next run', class: 'nowrap',
        cell: (s) => (time(s.next_run) ? h('span', { title: relative(s.next_run) }, shortDateTime(s.next_run)) : h('span', { class: 'faint' }, s.enabled === false ? 'disabled' : '—')),
      },
      {
        label: h('span', { class: 'vh' }, 'Actions'), class: 'shrink',
        cell: (s) => editable && h('div', { class: 'rowactions' },
          h('button', { class: 'btn btn--small', type: 'button', on: { click: () => edit(s, refresh) } }, 'Edit'),
          h('button', {
            class: 'btn btn--quiet btn--small', type: 'button',
            on: { click: () => toggle(s, refresh) },
          }, s.enabled === false ? 'Enable' : 'Disable'),
          h('button', { class: 'btn btn--quiet btn--small', type: 'button', on: { click: () => remove(s, refresh) } }, 'Delete')),
      },
    ], rows, { caption: 'Schedules' });
  });
  drawHistory();

  return page({
    title: 'Schedules',
    sub: 'Skills that run on a clock: digests, dependency reviews, audits. Times are in each schedule’s own time zone.',
    actions: editable && h('button', { class: 'btn', type: 'button', on: { click: () => edit(null, refresh) } }, 'Add schedule'),
  },
  h('div', { class: 'formgrid' },
    editable && describeBox(refresh),
    list,
    h('div', { class: 'history-below' }, side)));
}

// "Describe it in words": a model proposes the schedule, a person confirms it.
function describeBox(refresh) {
  let text = '';
  const error = h('p', { class: 'field__error', role: 'alert', hidden: true });
  const input = textInput({
    placeholder: 'Review dependencies every Monday at 9 in acme/api', 'aria-label': 'Describe a schedule in words',
    onChange: (v) => { text = v; },
  });
  const btn = h('button', { class: 'btn btn--primary', type: 'submit' }, 'Propose a schedule');
  return panel('Describe it in words', { meta: 'a model turns it into a schedule; nothing is saved until you confirm' },
    h('form', {
      on: {
        submit: async (e) => {
          e.preventDefault();
          error.hidden = true;
          if (!text.trim()) { input.focus(); return; }
          btn.disabled = true;
          btn.textContent = 'Working…';
          try {
            const r = await api.post('/schedules/parse', { text: text.trim() });
            edit(null, refresh, { proposal: r.schedule || {}, problem: r.error, asked: text.trim() });
          } catch (err) {
            error.textContent = err.message;
            error.hidden = false;
          } finally {
            btn.disabled = false;
            btn.textContent = 'Propose a schedule';
          }
        },
      },
    }, h('div', { class: 'listedit__row' }, input, btn), error));
}

// A repository that keeps its schedules in .factory/ is edited through
// kōjō's open pull request on them, so a second edit builds on the first.
async function loadScope(scope) {
  try {
    const r = await api.get('/config/object', { scope, object: 'schedules' });
    return (r.pending?.content ?? r.revision?.content ?? r.file)?.schedules || [];
  } catch (err) {
    if (err.notFound) return [];
    throw err;
  }
}

/** Whether a scope keeps its schedules in .factory/, and the open pull request. */
async function scopeState(scope) {
  if (scope === 'org') return {};
  try {
    const r = await api.get('/config/object', { scope, object: 'schedules' });
    return { gitManaged: !!r.git_managed, pending: r.pending || null };
  } catch {
    return {};
  }
}

function saveScope(scope, list, message) {
  return api.put('/config/object', { content: { schedules: list }, message }, { query: { scope, object: 'schedules' } });
}

// Only what the config object stores: the API's listing adds run times and keys.
function stored(s) {
  const out = { name: s.name, cron: s.cron };
  if (s.timezone) out.timezone = s.timezone;
  out.skill = s.skill;
  if (s.prompt) out.prompt = s.prompt;
  if ((s.repos || []).length) out.repos = s.repos;
  if (s.notify) out.notify = s.notify;
  if (s.enabled === false) out.enabled = false;
  return out;
}

/** Add (row null) or edit a schedule; opts.proposal prefills a new one. */
async function edit(row, refresh, opts = {}) {
  const scope = row?.scope || 'org';
  const [skills, repoIds, state] = await Promise.all([orgSkills().catch(() => []), enabledRepoIds().catch(() => []), scopeState(scope)]);
  const s = stored({ name: '', cron: '', skill: '', ...(row || opts.proposal || {}) });
  const cronHelp = h('span', { class: 'field__hint', role: 'status' });
  const drawCron = () => { cronHelp.textContent = describeCron(s.cron) || 'Five fields: minute, hour, day of month, month, day of week. Or @hourly, @daily, @weekly.'; };
  drawCron();

  const body = h('div', null,
    state.gitManaged && gitBanner('schedules.yaml', state.pending),
    opts.proposal && banner(opts.problem ? 'warn' : '', opts.problem ? 'Check this proposal: it does not validate yet' : 'Proposed from your description',
      h('div', null,
        h('p', { class: 'muted' }, `“${opts.asked}”`),
        opts.problem ? h('p', null, opts.problem) : h('p', null, 'Review each field. Nothing is saved until you confirm.'))),
    h('div', { class: 'fields' },
      field('Name', textInput({ value: s.name, mono: true, required: true, placeholder: 'weekly-dependency-review', onChange: (v) => { s.name = v.trim(); } }),
        { hint: 'Short, unique in its scope.' }),
      field('Skill', selectInput([{ value: '', label: 'Choose a skill' }, ...skills.map((k) => k.name)], s.skill || '', { required: true, onChange: (v) => { s.skill = v; } }))),
    h('div', { class: 'fields' },
      h('div', { class: 'field' },
        [...field('Cron expression', textInput({ value: s.cron, mono: true, required: true, placeholder: '0 9 * * 1', onChange: (v) => { s.cron = v.trim(); drawCron(); } })).childNodes],
        cronHelp),
      field('Time zone', textInput({ value: s.timezone || '', mono: true, placeholder: 'UTC', onChange: (v) => { s.timezone = v.trim(); } }),
        { hint: 'An IANA name such as Europe/Madrid.' })),
    field('Extra instruction for each run', textArea({ value: s.prompt || '', rows: 2, onChange: (v) => { s.prompt = v.trim(); } }), { hint: 'Optional.' }),
    scope === 'org' && [checklist('Repositories', repoIds.map((r) => ({ value: r, label: r })), s.repos || [], {
      grid: 'hostgrid', onChange: (v) => { s.repos = v; },
    }), h('p', { class: 'field__hint' }, 'Nothing ticked means every enabled repository.')],
    field('Notify', textInput({ value: s.notify || '', mono: true, placeholder: 'C0123456789', onChange: (v) => { s.notify = v.trim(); } }),
      { hint: 'Optional. A chat channel ID that gets the result.' }),
    h('div', { class: 'field' }, checkbox('Enabled', s.enabled !== false, { onChange: (v) => { s.enabled = v; } })));

  openDialog({
    title: row ? `Edit ${row.name}` : opts.proposal ? 'Confirm the proposed schedule' : 'Add a schedule',
    body,
    wide: true,
    submitLabel: state.gitManaged ? 'Open pull request' : row ? 'Save schedule' : opts.proposal ? 'Confirm and save' : 'Add schedule',
    onSubmit: async () => {
      if (!s.name || !s.cron || !s.skill) throw new Error('Name, skill and cron expression are required.');
      const list = await loadScope(scope);
      const at = row ? list.findIndex((x) => x.name === row.name) : -1;
      if (list.some((x, i) => x.name === s.name && i !== at)) throw new Error(`A schedule named ${s.name} already exists in this scope.`);
      if (at >= 0) list[at] = stored(s); else list.push(stored(s));
      const r = await saveScope(scope, list, row ? `edit schedule ${s.name}` : `add schedule ${s.name}`);
      if (!proposalToast(r)) toast(row ? 'Schedule saved' : 'Schedule added');
      refresh();
    },
  });
}

async function toggle(row, refresh) {
  try {
    const list = await loadScope(row.scope);
    const item = list.find((x) => x.name === row.name);
    if (!item) throw new Error('That schedule is gone: reload the page.');
    const enable = item.enabled === false;
    if (enable) delete item.enabled; else item.enabled = false;
    const r = await saveScope(row.scope, list, `${enable ? 'enable' : 'disable'} schedule ${row.name}`);
    if (!proposalToast(r)) toast(enable ? 'Schedule enabled' : 'Schedule disabled');
    refresh();
  } catch (err) { toastError(err); }
}

async function remove(row, refresh) {
  const state = await scopeState(row.scope);
  const ok = await confirmDialog({
    title: `Delete the schedule ${row.name}?`,
    message: state.gitManaged
      ? 'This repository keeps its schedules in .factory/schedules.yaml: a pull request removes it, and it stops running once that is merged.'
      : 'It stops running. The change is a revision of the schedules list, so it can be rolled back from the history.',
    confirmLabel: state.gitManaged ? 'Open pull request' : 'Delete schedule', danger: true,
  });
  if (!ok) return;
  try {
    const list = await loadScope(row.scope);
    const r = await saveScope(row.scope, list.filter((x) => x.name !== row.name), `delete schedule ${row.name}`);
    if (!proposalToast(r)) toast('Schedule deleted');
    refresh();
  } catch (err) { toastError(err); }
}

const DAYS = ['Sunday', 'Monday', 'Tuesday', 'Wednesday', 'Thursday', 'Friday', 'Saturday', 'Sunday'];

/** A plain reading of the common cron shapes; '' for anything else. */
function describeCron(expr) {
  const e = String(expr || '').trim();
  const named = { '@hourly': 'Every hour', '@daily': 'Every day at 00:00', '@midnight': 'Every day at 00:00', '@weekly': 'Sundays at 00:00', '@monthly': 'On the 1st of every month at 00:00' };
  if (named[e]) return named[e];
  const f = e.split(/\s+/);
  if (f.length !== 5) return '';
  const [min, hour, dom, mon, dow] = f;
  const num = (s) => /^\d+$/.test(s);
  const every = /^\*\/(\d+)$/.exec(min);
  if (every && hour === '*' && dom === '*' && mon === '*' && dow === '*') return `Every ${every[1]} minutes`;
  if (num(min) && hour === '*' && dom === '*' && mon === '*' && dow === '*') return `Every hour at :${min.padStart(2, '0')}`;
  if (!num(min) || !num(hour) || mon !== '*') return '';
  const at = `${hour.padStart(2, '0')}:${min.padStart(2, '0')}`;
  if (dom === '*' && dow === '*') return `Every day at ${at}`;
  if (dom === '*') {
    if (dow === '1-5') return `Weekdays at ${at}`;
    if (dow === '0,6' || dow === '6,0' || dow === '6,7') return `Weekends at ${at}`;
    const range = /^(\d)-(\d)$/.exec(dow);
    if (range) return `${DAYS[range[1]]} to ${DAYS[range[2]]} at ${at}`;
    const days = dow.split(',');
    if (days.every((d) => /^[0-7]$/.test(d))) return `${days.map((d) => `${DAYS[d]}s`).join(', ')} at ${at}`;
    return '';
  }
  if (dow === '*' && num(dom)) return `On day ${dom} of every month at ${at}`;
  return '';
}
