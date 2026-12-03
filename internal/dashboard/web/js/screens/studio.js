// Skills studio: draft → test → eval → activate (design §6.4). The working
// copy of the files lives here; the form and the raw editors both write to
// it, the server validates it as it changes, and nothing reaches real
// sessions until it is activated.

import { h, debounce, externalLink, set } from '../dom.js';
import { api } from '../api.js';
import { landed, navigate, onLeave, setLeaveGuard } from '../router.js';
import { app, can, enabledRepoIds, forget } from '../state.js';
import { isActive, page, panel, tabs, tag } from '../components/bits.js';
import { banner, emptyState, errorState, loadingState } from '../components/states.js';
import { field, numberInput, selectInput, textArea, textInput } from '../components/form.js';
import { confirmDialog } from '../components/dialog.js';
import { toast, toastError } from '../components/toast.js';
import { textDiff } from '../components/diff.js';
import { editor } from '../components/editor.js';
import { skillForm } from '../components/skillform.js';
import { sessionsTable } from '../components/sessiontable.js';
import { evalRunView } from '../components/evalrun.js';
import { loosensBanner, proposalHref, proposedByKojo, rejectProposal } from '../components/proposals.js';
import { percent, relative } from '../format.js';

const STANDARD_FILES = ['SKILL.md', 'goals.yaml', 'kit.yaml'];

export default function studio({ params }) {
  const root = h('div', null, loadingState('Loading the draft…'));
  let disposed = false;
  const timers = new Set();
  onLeave(() => { disposed = true; timers.forEach(clearTimeout); });
  const later = (fn, ms) => { const t = setTimeout(() => { timers.delete(t); if (!disposed) fn(); }, ms); timers.add(t); };

  (async function load() {
    try {
      const [res, catalog, activation, source] = await Promise.all([
        api.get(`/drafts/${encodeURIComponent(params.id)}`),
        api.get('/tools'),
        api.get('/config/object', { object: 'settings/activation' }).then((r) => r.revision.content).catch(() => null),
        api.get('/config/object', { object: 'settings/skills_source' }).then((r) => r.revision.content).catch(() => null),
      ]);
      // A draft kōjō proposed comes with its proposal.
      const prop = res.draft.proposal_id
        ? await api.get(`/proposals/${encodeURIComponent(res.draft.proposal_id)}`).catch(() => null) : null;
      if (disposed) return;
      set(root, build({ res, prop, catalog, activation, source, later, isDisposed: () => disposed }));
      landed();
    } catch (err) {
      if (disposed || err?.status === 401) return;
      set(root, page({ title: 'Skill draft', crumbs: h('a', { href: '/skills' }, 'Skills') },
        err?.status === 404
          ? emptyState('This draft no longer exists', 'It was activated or deleted. Open the skill from the Skills page to start a new draft.',
            h('a', { class: 'btn', href: '/skills' }, 'Go to skills'))
          : errorState(err, load)));
    }
  }());
  return root;
}

function build({ res, prop, catalog, activation, source, later, isDisposed }) {
  const canEdit = can('skill:edit');
  const proposal = prop?.proposal || null;
  const st = {
    draft: res.draft,
    files: { ...res.draft.files },
    active: res.active || null,
    evalRun: res.eval || null,
    // Without eval fixtures the activation gate takes an accepted test run.
    hasFixtures: res.has_fixtures !== false,
    acceptedTest: !!res.accepted_test,
    validation: { pending: false, errors: res.errors || [], limit: res.limit_errors || [], skill: res.skill || null },
    conflict: false,
    saving: false,
  };
  const me = app.me.identity?.email || app.me.identity?.subject;
  const root = h('div');

  const fileNames = () => [...new Set([...STANDARD_FILES, ...Object.keys(st.files)])];
  // What would be saved: empty optional files are left out.
  const payload = () => Object.fromEntries(Object.entries(st.files).filter(([name, text]) => name === 'SKILL.md' || text.trim() !== ''));
  const dirty = () => JSON.stringify(sorted(payload())) !== JSON.stringify(sorted(st.draft.files || {}));

  // ----- header -----
  const saveBtn = h('button', { class: 'btn', type: 'button', on: { click: () => save(false) } }, 'Save draft');
  const dirtyNote = h('span', { class: 'faint', role: 'status' });
  const sub = h('p', { class: 'page__sub' });
  const conflictBox = h('div');

  function header() {
    const d = st.draft;
    const isDirty = dirty();
    saveBtn.disabled = !canEdit || !isDirty || st.saving;
    saveBtn.className = `btn${isDirty ? ' btn--primary' : ''}`;
    dirtyNote.textContent = !canEdit ? 'Read-only: editing needs the skill:edit role' : isDirty ? 'Unsaved changes' : 'All changes saved';
    set(sub, 
      d.scope === 'org' ? 'Draft for the organisation' : ['Draft for ', h('span', { class: 'mono' }, d.scope.replace(/^repo:/, ''))],
      st.active ? [', started from the ', tag(st.active.layer, st.active.layer === 'builtin' ? 'line' : 'ink'), ' version'] : ', a new skill',
      `. Saved ${d.version} time${d.version === 1 ? '' : 's'}, last ${relative(d.updated_at)}`,
      proposal ? ['. ', proposedByKojo(), proposal.edited_by ? ` Edited by ${proposal.edited_by}.` : ''] : ` (author ${d.author}).`);
    set(conflictBox, st.conflict ? banner('warn', 'Someone else saved this draft while you were editing',
      h('p', null, 'Your edits are still here. Load the newer version to discard yours, or save yours over it.'),
      h('button', { class: 'btn btn--small', type: 'button', on: { click: reloadTheirs } }, 'Load the newer version'),
      h('button', { class: 'btn btn--small', type: 'button', on: { click: () => save(true) } }, 'Save mine over it')) : '');
    flow.setNote('edit', isDirty ? 'unsaved changes' : validationNote());
    flow.setNote('test', `${(st.draft.tests || []).length} run${(st.draft.tests || []).length === 1 ? '' : 's'}`);
    flow.setNote('eval', st.evalRun ? (st.evalRun.status === 'done' ? `${percent(st.evalRun.pass_rate)} passed` : st.evalRun.status) : 'not run');
    flow.setNote('activate', gates().every((g) => g.ok !== false) ? 'ready' : 'blocked');
  }

  const validationNote = () => {
    const v = st.validation;
    if (v.pending) return 'checking…';
    const n = v.errors.length + v.limit.length;
    return n === 0 ? 'valid' : `${n} problem${n === 1 ? '' : 's'}`;
  };

  setLeaveGuard(() => !dirty() || window.confirm('This draft has unsaved changes. Leave and discard them?'));
  const beforeUnload = (e) => { if (dirty()) e.preventDefault(); };
  window.addEventListener('beforeunload', beforeUnload);
  onLeave(() => window.removeEventListener('beforeunload', beforeUnload));

  // ----- validation -----
  const validationBox = h('div');
  let validationRun = 0;

  const validate = debounce(async () => {
    const mine = ++validationRun;
    try {
      const r = await api.post('/skills/validate', { scope: st.draft.scope, files: payload() });
      if (mine !== validationRun || isDisposed()) return;
      st.validation = { pending: false, errors: r.errors || [], limit: r.limit_errors || [], skill: r.skill || null };
    } catch (err) {
      if (mine !== validationRun || isDisposed() || err?.status === 401) return;
      st.validation = { pending: false, errors: [`Validation did not run: ${err.message}`], limit: [], skill: null };
    }
    drawValidation();
    header();
  }, 450);

  function drawValidation() {
    const v = st.validation;
    const problems = (items) => h('ul', { class: 'vlist' }, items.map((e) => h('li', null,
      h('span', { class: 'checks__mark--fail', 'aria-hidden': 'true' }, '✕'), e)));
    const sk = v.skill;
    set(validationBox, panel('Validation', {
      meta: v.pending ? 'checking…' : null,
      actions: !v.pending && tag(v.errors.length + v.limit.length === 0 ? 'valid' : validationNote(), v.errors.length + v.limit.length === 0 ? 'ok' : 'fail'),
    },
    h('div', { class: 'formgrid', role: 'status', 'aria-live': 'polite' },
      v.errors.length > 0 && h('div', null, h('h4', null, 'The files do not validate'), problems(v.errors)),
      v.limit.length > 0 && h('div', null,
        h('h4', null, 'More than an admin allowed for this scope'), problems(v.limit),
        h('p', { class: 'field__hint' }, 'A skill cannot widen egress or add credentials by itself. An admin changes the limits under ',
          h('a', { href: '/settings/egress' }, 'Egress & credentials'), '.')),
      v.errors.length + v.limit.length === 0 && h('p', { class: 'muted' }, 'The files parse and the kit stays inside this scope’s limits.'),
      sk && h('div', { class: 'tags' },
        tag(`tier ${sk.tier}`, 'line'),
        sk.needs_sandbox ? tag('needs a sandbox') : tag('no sandbox', 'line'),
        sk.writes ? tag('can change the workspace', 'warn') : tag('read-only', 'line')),
      sk && sk.name !== st.draft.name && h('p', { class: 'field__error' },
        `SKILL.md names the skill “${sk.name}” but this draft is for “${st.draft.name}”. Activation will be refused.`))));
  }

  function changed() {
    st.validation.pending = true;
    drawValidation();
    header();
    validate();
  }

  // ----- save -----
  async function save(overwrite) {
    st.saving = true;
    header();
    try {
      let version = st.draft.version;
      if (overwrite) version = (await api.get(`/drafts/${encodeURIComponent(st.draft.id)}`)).draft.version;
      const had = (st.draft.tests || []).length > 0 || !!st.draft.eval_run_id;
      st.draft = await api.put(`/drafts/${encodeURIComponent(st.draft.id)}`, { files: payload(), version });
      st.files = { ...st.draft.files, ...Object.fromEntries(Object.entries(st.files).filter(([, t]) => t.trim() === '')) };
      st.evalRun = null;
      st.conflict = false;
      toast(had ? 'Draft saved. Its test runs and eval were for the previous content and are cleared.' : 'Draft saved');
    } catch (err) {
      if (err?.conflict) st.conflict = true; else toastError(err);
    } finally {
      st.saving = false;
      header();
      if (flow.current() !== 'edit') flow.rerender();
    }
  }

  async function reloadTheirs() {
    try {
      const r = await api.get(`/drafts/${encodeURIComponent(st.draft.id)}`);
      st.draft = r.draft;
      st.files = { ...r.draft.files };
      st.evalRun = r.eval || null;
      st.hasFixtures = r.has_fixtures !== false;
      st.acceptedTest = !!r.accepted_test;
      st.active = r.active || st.active;
      st.conflict = false;
      st.validation = { pending: false, errors: r.errors || [], limit: r.limit_errors || [], skill: r.skill || null };
      drawValidation();
      header();
      flow.rerender();
    } catch (err) { toastError(err); }
  }

  // ----- step 1: edit -----
  let editTab = 'form';
  function editPanel() {
    const setFile = (name, text) => { st.files[name] = text; changed(); };
    const raw = (name) => ({
      id: name, label: name,
      render: () => h('div', null,
        editor(st.files[name] ?? '', { label: name, readOnly: !canEdit, onChange: (text) => setFile(name, text) }),
        !(name in st.files) && h('p', { class: 'field__hint' }, `The draft has no ${name} yet; it is created when you type here.`)),
    });
    const inner = tabs([
      { id: 'form', label: 'Form', render: () => skillForm({ files: st.files, catalog: catalog || {}, readOnly: !canEdit, setFile }) },
      ...fileNames().map(raw),
      { id: 'diff', label: 'Changes', render: diffPanel },
    ], { sub: true, initial: editTab, label: 'Views of the draft', onSelect: (id) => { editTab = id; } });
    return h('div', { class: 'studio' }, inner, h('aside', { class: 'studio__side', 'aria-label': 'Validation' }, validationBox));
  }

  function diffPanel() {
    if (!st.active) return emptyState('Nothing to compare with', 'This is a new skill: no version of it is active in this scope.');
    const names = [...new Set([...Object.keys(st.active.files || {}), ...Object.keys(payload())])].sort();
    const same = names.every((n) => (st.active.files?.[n] ?? '') === (payload()[n] ?? ''));
    return h('div', null,
      h('p', { class: 'field__hint' }, 'Your working copy, including unsaved edits, against the active ', st.active.layer, ' version',
        st.active.revision && [' (revision ', h('span', { class: 'mono' }, st.active.revision), ')'],
        st.active.sha && [' (commit ', h('span', { class: 'mono' }, String(st.active.sha).slice(0, 10)), ')'], '.'),
      same ? emptyState('No changes yet', 'The draft is identical to the active version.')
        : names.map((n) => textDiff(st.active.files?.[n] ?? '', payload()[n] ?? '', { name: n, same: `${n}: unchanged` })));
  }

  // ----- step 2: test -----
  const testForm = { repo: st.draft.scope.startsWith('repo:') ? st.draft.scope.slice(5) : '', kind: 'issue', number: undefined, text: '' };
  function testPanel() {
    const runs = h('div', null, loadingState());
    // A repository draft is tested on its own repository; an org draft on any enabled one.
    const fixedRepo = st.draft.scope.startsWith('repo:');
    const repoField = h('div', { class: 'field' });
    const drawRepo = (control, hint) => set(repoField, ...field('Repository', control, { hint }).childNodes);
    if (fixedRepo) drawRepo(textInput({ value: testForm.repo, mono: true, readOnly: true }));
    else {
      drawRepo(selectInput([{ value: testForm.repo, label: testForm.repo || 'Loading…' }], testForm.repo, { disabled: true }));
      enabledRepoIds().then((ids) => {
        if (!testForm.repo) testForm.repo = ids[0] || '';
        drawRepo(selectInput(ids.length ? ids : [{ value: '', label: 'No repository is enabled' }], testForm.repo, {
          onChange: (v) => { testForm.repo = v; },
        }), 'The test clones this repository into a throwaway sandbox.');
      }).catch(() => {});
    }

    const numberField = field('Number', numberInput({ value: testForm.number, min: 1, step: 1, onChange: (v) => { testForm.number = v; } }));
    const syncKind = () => { numberField.hidden = testForm.kind === 'text'; };
    syncKind();
    const error = h('p', { class: 'field__error', role: 'alert', hidden: true });
    const run = h('button', {
      class: 'btn btn--primary', type: 'submit', disabled: !canEdit || dirty(),
    }, 'Run test');

    const form = h('form', {
      class: 'formgrid',
      on: {
        submit: async (e) => {
          e.preventDefault();
          error.hidden = true;
          if (testForm.kind !== 'text' && !testForm.number) {
            error.textContent = 'Give the number of the issue or pull request, or test with text only.';
            error.hidden = false;
            return;
          }
          run.disabled = true;
          try {
            const r = await api.post(`/drafts/${encodeURIComponent(st.draft.id)}/test`, {
              repo: testForm.repo, text: testForm.text.trim(),
              number: testForm.kind === 'text' ? 0 : testForm.number, is_pr: testForm.kind === 'pr',
            });
            st.draft = r.draft;
            toast('Test run started');
            header();
            flow.rerender();
          } catch (err) {
            error.textContent = err.message;
            error.hidden = false;
            run.disabled = false;
          }
        },
      },
    },
    h('div', { class: 'fields' },
      repoField,
      field('Run it against', selectInput([
        { value: 'issue', label: 'An issue' }, { value: 'pr', label: 'A pull request' }, { value: 'text', label: 'Only the text below' },
      ], testForm.kind, { onChange: (v) => { testForm.kind = v; syncKind(); } })),
      numberField),
    field('Task text', textArea({ value: testForm.text, rows: 3, placeholder: `Test run of the draft of ${st.draft.name}.`, onChange: (v) => { testForm.text = v; } }),
      { hint: 'Optional. What the subagent is asked to do, in addition to the issue or pull request.' }),
    error,
    h('div', null, run));

    loadTests(runs);
    return h('div', { class: 'formgrid' },
      dirty() && banner('warn', 'Save the draft first', h('p', null, 'A test runs the saved draft, not the edits in your browser.')),
      panel('Run the draft', { meta: 'a dry run in a throwaway sandbox: nothing is pushed or posted' }, form),
      panel('Test runs of this content', { flush: true }, runs));
  }

  async function loadTests(box) {
    const ids = (st.draft.tests || []).slice().reverse();
    if (ids.length === 0) {
      set(box, emptyState('No test runs yet', 'Run the draft against a real issue or pull request to see what it does. Saving new content clears this list.'));
      return;
    }
    const results = await Promise.all(ids.map((id) => api.get(`/sessions/${encodeURIComponent(id)}`).catch(() => null)));
    if (isDisposed() || !box.isConnected) return;
    const sessions = results.filter(Boolean);
    set(box, sessions.length ? sessionsTable(sessions, { caption: 'Test runs' })
      : emptyState('The test sessions could not be loaded', 'They may have been removed.'));
    if (sessions.some((s) => isActive(s.status))) later(() => loadTests(box), 4000);
  }

  // ----- step 3: eval -----
  function evalPanel() {
    const box = h('div');
    const error = h('p', { class: 'field__error', role: 'alert', hidden: true });
    const start = h('button', {
      class: 'btn btn--primary', type: 'button', disabled: !canEdit || dirty() || st.evalRun?.status === 'running',
      on: {
        click: async () => {
          start.disabled = true;
          error.hidden = true;
          try {
            const r = await api.post(`/drafts/${encodeURIComponent(st.draft.id)}/eval`);
            st.draft = r.draft;
            st.evalRun = await api.get(`/evals/${encodeURIComponent(r.eval_run_id)}`);
            toast('Eval started');
            header();
            flow.rerender();
          } catch (err) {
            error.textContent = err.message;
            error.hidden = false;
            start.disabled = false;
          }
        },
      },
    }, st.evalRun ? 'Run the eval again' : 'Run eval');

    const draw = () => set(box, st.evalRun ? evalRunView(st.evalRun)
      : emptyState('No eval of this content yet', 'An eval runs the draft over the skill’s fixtures and reports how many the goal critic accepted.'));
    draw();
    const poll = async () => {
      if (!st.evalRun || st.evalRun.status !== 'running' || !box.isConnected) return;
      try {
        st.evalRun = await api.get(`/evals/${encodeURIComponent(st.evalRun.id)}`);
        draw();
        header();
      } catch { /* keep the last picture and try again */ }
      later(poll, 4000);
    };
    if (st.evalRun?.status === 'running') later(poll, 4000);

    return h('div', { class: 'formgrid' },
      dirty() && banner('warn', 'Save the draft first', h('p', null, 'An eval measures the saved draft, not the edits in your browser.')),
      panel('Eval', {
        meta: activation?.require_eval ? `activation needs at least ${percent(activation.min_eval_pass_rate)} here` : 'not required by the activation policy',
        actions: start,
      }, error, box));
  }

  // ----- step 4: activate -----
  // Each gate the server enforces, checked here first so the reason is on
  // screen before the button is pressed. ok: true, false, or null (not required).
  function gates() {
    const v = st.validation;
    const run = st.evalRun;
    const out = [
      { label: 'The draft is saved', ok: !dirty(), why: dirty() ? 'Unsaved edits would not be part of what goes live.' : null },
      { label: 'The files validate', ok: v.errors.length === 0, why: v.errors[0] },
      { label: 'The kit stays inside the limits an admin set', ok: v.limit.length === 0, why: v.limit[0] },
    ];
    if (activation?.require_eval && !st.hasFixtures) {
      out.push({
        label: 'A test run the goal critic accepted',
        ok: st.acceptedTest,
        why: st.acceptedTest
          ? 'This skill has no eval fixtures, so an accepted test run of this content stands in for the eval.'
          : 'This skill has no eval fixtures. Run a test of this content that the goal critic accepts.',
      });
    } else if (activation?.require_eval) {
      const min = activation.min_eval_pass_rate || 0;
      let why = null;
      let ok = true;
      if (!run) { ok = false; why = 'No eval of this content has been run.'; }
      else if (run.status !== 'done') { ok = false; why = `The eval is ${run.status}.`; }
      else if (run.pass_rate < min) { ok = false; why = `The eval passed ${percent(run.pass_rate)}; the policy needs ${percent(min)}.`; }
      else why = `The eval passed ${percent(run.pass_rate)} (needs ${percent(min)}).`;
      out.push({ label: 'An eval at the required pass rate', ok, why });
    } else {
      out.push({ label: 'An eval', ok: null, why: 'Not required by the activation policy.' });
    }
    if (proposal) {
      out.push({ label: 'The proposal is ready for review', ok: proposal.status === 'ready',
        why: proposal.status === 'ready' ? null : `It is ${proposal.status.replace(/_/g, ' ')}.` });
    }
    if (activation?.require_second_reviewer && proposal) {
      // kōjō wrote it: whoever approves is the second reviewer, unless they edited it.
      const own = proposal.edited_by === me;
      out.push({ label: 'A second reviewer', ok: !own,
        why: own ? 'You edited this proposal: someone else must approve it.' : `Written by kōjō${proposal.edited_by ? `, edited by ${proposal.edited_by}` : ''}.` });
    } else if (activation?.require_second_reviewer) {
      const own = st.draft.author === me;
      out.push({ label: 'A second reviewer', ok: !own, why: own ? 'You wrote this draft: someone else must activate it.' : `Written by ${st.draft.author}.` });
    } else {
      out.push({ label: 'A second reviewer', ok: null, why: 'Not required by the activation policy.' });
    }
    out.push({ label: 'Your role may activate', ok: can('operator'), why: can('operator') ? null : 'Activating needs the operator role.' });
    return out;
  }

  function activatePanel() {
    const list = gates();
    const blocked = list.some((g) => g.ok === false);
    const viaGit = (st.draft.scope === 'org' ? source?.org : source?.repo) === 'git';
    const target = st.draft.scope === 'org' ? source?.skills_repo : st.draft.scope.slice(5);
    let message = '';
    const refusal = h('div');
    const btn = h('button', { class: 'btn btn--primary', type: 'submit', disabled: !can('operator') },
      proposal ? (viaGit ? 'Approve and open pull request' : 'Approve and activate') : viaGit ? 'Open pull request' : 'Activate');

    const form = h('form', {
      class: 'formgrid',
      on: {
        submit: async (e) => {
          e.preventDefault();
          btn.disabled = true;
          set(refusal);
          try {
            const r = await api.post(`/drafts/${encodeURIComponent(st.draft.id)}/activate`, { message: message.trim() });
            forget('skills');
            setLeaveGuard(null);
            activated(r);
          } catch (err) {
            btn.disabled = false;
            set(refusal, banner('error',
              err.forbidden ? 'Your role cannot activate this' : 'The server refused to activate this draft',
              h('p', null, err.message)));
          }
        },
      },
    },
    field('What changed and why', textInput({ placeholder: 'Require a changelog entry in every fix', onChange: (v) => { message = v; } }),
      { hint: viaGit ? 'Becomes the description of the pull request.' : 'Recorded with the revision, and shown in the skill’s history.' }),
    refusal,
    h('div', null, btn, blocked && h('span', { class: 'faint' }, '  The server will refuse while a gate above is unmet.')));

    return h('div', { class: 'formgrid' },
      panel('Before it goes live', { actions: tag(blocked ? 'blocked' : 'ready', blocked ? 'fail' : 'ok') },
        h('div', null, list.map((g) => h('div', { class: 'gate' },
          h('span', { class: `gate__mark--${g.ok === null ? 'na' : g.ok ? 'ok' : 'fail'}`, 'aria-hidden': 'true' }, g.ok === null ? '–' : g.ok ? '✓' : '✕'),
          h('div', null,
            h('span', { class: 'vh' }, g.ok === null ? 'Not required: ' : g.ok ? 'Met: ' : 'Not met: '),
            g.label, g.why && h('div', { class: 'gate__why' }, g.why)))))),
      panel(viaGit ? 'Propose the change' : 'Activate', {
        meta: viaGit ? 'git is the source of truth for this scope' : 'the dashboard is the source of truth for this scope',
      },
      h('div', { class: 'formgrid' },
        h('p', { class: 'muted' }, viaGit
          ? ['Activating opens a pull request', target && [' in ', h('span', { class: 'mono' }, target)], ' with the draft’s files under .factory/skills/. The skill changes when it is merged.']
          : 'Activating makes this the live revision at once, for sessions that start from now on. Sessions in flight keep the version they started with, and any earlier revision can be restored.'),
        form)));
  }

  function activated(r) {
    const viaGit = r.via === 'git';
    const pr = r.pull_request || {};
    set(root, page({
      title: viaGit ? `Pull request opened for ${st.draft.name}` : `${st.draft.name} is live`,
      crumbs: h('a', { href: '/skills' }, 'Skills'),
    }, banner('ok', viaGit ? 'The change is proposed, not active yet' : 'Activated',
      viaGit
        ? h('p', null, 'The skill changes when the pull request is merged: ', externalLink(pr.html_url, pr.number ? `#${pr.number} ${pr.title || ''}` : pr.html_url), '.')
        : h('p', null, 'New sessions use it from now on. Revision ', h('span', { class: 'mono' }, r.revision?.id || ''), '.')),
    h('p', null, 'The draft is closed. ', h('a', { href: '/skills' }, 'Back to skills'))));
    landed();
  }

  // ----- assemble -----
  const flow = tabs([
    { id: 'edit', label: 'Edit', render: editPanel },
    { id: 'test', label: 'Test', render: testPanel },
    { id: 'eval', label: 'Eval', render: evalPanel },
    { id: 'activate', label: 'Activate', render: activatePanel },
  ], { flow: true, label: 'Draft, test, eval, activate' });

  drawValidation();
  header();

  // A proposal is rejected, not deleted, so the reason is kept.
  const reject = proposal && can('operator') && h('button', {
    class: 'btn btn--quiet', type: 'button',
    on: { click: () => rejectProposal(proposal, () => { setLeaveGuard(null); navigate(proposalHref(proposal.id)); }) },
  }, 'Reject proposal');
  const del = canEdit && !proposal && h('button', {
    class: 'btn btn--quiet', type: 'button',
    on: {
      click: async () => {
        const ok = await confirmDialog({
          title: `Delete the draft of ${st.draft.name}?`,
          message: 'Its edits, test runs and eval are discarded. The active skill is not affected.',
          confirmLabel: 'Delete draft', danger: true,
        });
        if (!ok) return;
        try {
          await api.del(`/drafts/${encodeURIComponent(st.draft.id)}`);
          setLeaveGuard(null);
          toast('Draft deleted');
          navigate('/skills');
        } catch (err) { toastError(err); }
      },
    },
  }, 'Delete draft');

  root.append(h('div', { class: 'page' },
    h('header', { class: 'page__head' },
      h('div', { class: 'page__titles' },
        h('nav', { class: 'crumbs', 'aria-label': 'Breadcrumb' }, h('a', { href: '/skills' }, 'Skills'), ' / draft'),
        h('h1', { class: 'page__title mono' }, st.draft.name),
        sub),
      h('div', { class: 'page__actions' }, dirtyNote, saveBtn, reject, del)),
    conflictBox,
    proposal && banner('', 'kōjō proposed this change',
      h('p', null, proposal.summary || '', proposal.summary ? ' ' : '',
        h('a', { href: proposalHref(proposal.id) }, 'Read the rationale, the evidence and the eval comparison'), '. ',
        'Edits stay within what a proposal may change: the server refuses new tools, another kit or a higher tier.')),
    proposal && loosensBanner(prop.change?.loosens || proposal.loosens),
    flow));
  return root;
}

function sorted(obj) {
  return Object.fromEntries(Object.keys(obj).sort().map((k) => [k, obj[k]]));
}
