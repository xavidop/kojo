// Export & apply: the whole runtime config as one YAML file, for backups,
// GitOps, and seeding a new install from an existing one.

import { h, set } from '../dom.js';
import { api, apiUrl } from '../api.js';
import { can } from '../state.js';
import { page, panel, table, tag } from '../components/bits.js';
import { banner, emptyState } from '../components/states.js';
import { field, textArea } from '../components/form.js';
import { confirmDialog } from '../components/dialog.js';
import { toast } from '../components/toast.js';

export default function configAsCode() {
  if (!can('admin')) {
    return page({ title: 'Export & apply', crumbs: 'Settings', narrow: true },
      emptyState('Admins only', 'Exporting and applying the whole configuration needs the admin role.'));
  }

  // ----- export -----
  const preview = h('div');
  const show = h('button', {
    class: 'btn', type: 'button',
    on: {
      click: async () => {
        show.disabled = true;
        try {
          const text = await api.get('/config/export');
          set(preview, h('pre', { class: 'code', tabIndex: 0, 'aria-label': 'Exported configuration' }, text));
        } catch (err) {
          set(preview, banner('error', 'The export failed', h('p', null, err.message)));
        } finally { show.disabled = false; }
      },
    },
  }, 'Show it here');

  // ----- apply -----
  let yaml = '';
  let checked = null; // the text the last preview was made from
  const result = h('div');
  const area = textArea({
    rows: 12, mono: true, spellcheck: 'false', placeholder: 'version: 1\nobjects:\n  - scope: org\n    object: settings/models\n    content: …',
    onChange: (v) => { yaml = v; sync(); },
  });
  const file = h('input', {
    type: 'file', accept: '.yaml,.yml,.json,application/yaml,application/json', class: 'input',
    on: {
      change: async () => {
        const f = file.files?.[0];
        if (!f) return;
        yaml = await f.text();
        area.value = yaml;
        sync();
      },
    },
  });
  const previewBtn = h('button', { class: 'btn', type: 'button', disabled: true, on: { click: () => run(true) } }, 'Preview changes');
  const applyBtn = h('button', { class: 'btn btn--primary', type: 'button', disabled: true, on: { click: () => run(false) } }, 'Apply');

  // Applying is only offered for exactly the text that was previewed.
  function sync() {
    previewBtn.disabled = yaml.trim() === '';
    applyBtn.disabled = checked === null || checked !== yaml;
    if (checked !== null && checked !== yaml) set(result, h('p', { class: 'faint' }, 'The text changed: preview it again before applying.'));
  }

  async function run(dry) {
    if (!dry) {
      const ok = await confirmDialog({
        title: 'Apply this configuration?',
        message: 'Every object that differs gets a new active revision, at once. Each can be rolled back from its history.',
        confirmLabel: 'Apply',
      });
      if (!ok) return;
    }
    previewBtn.disabled = true;
    applyBtn.disabled = true;
    try {
      const r = await api.postText('/config/apply', yaml, { query: dry ? { dry_run: 1 } : {}, contentType: 'application/yaml' });
      const rows = r.results || [];
      const n = rows.filter((x) => x.changed).length;
      checked = dry && n > 0 ? yaml : null;
      if (!dry) toast(`Applied: ${n} object${n === 1 ? '' : 's'} changed`);
      set(result, 
        banner(dry ? '' : 'ok', dry
          ? (n === 0 ? 'Nothing would change' : `${n} of ${rows.length} objects would change`)
          : `${n} of ${rows.length} objects changed`,
        dry && n > 0 ? h('p', null, 'Nothing has been written yet.') : null),
        rows.length > 0 && table([
          { label: 'Scope', cell: (x) => h('span', { class: 'mono' }, x.scope) },
          { label: 'Object', cell: (x) => h('span', { class: 'mono' }, x.object) },
          { label: dry ? 'Would change' : 'Changed', cell: (x) => (x.changed ? tag(dry ? 'would change' : 'changed', 'warn') : tag('same', 'line')) },
          { label: 'Revision', cell: (x) => h('span', { class: 'mono faint' }, x.revision || '') },
        ], rows, { caption: 'Result per object' }));
    } catch (err) {
      checked = null;
      set(result, banner('error', dry ? 'This cannot be applied' : 'Not applied', h('p', null, err.message)));
    }
    sync();
  }

  return page({
    title: 'Export & apply',
    crumbs: 'Settings',
    narrow: true,
    sub: 'The same as kojo config export and kojo config apply: every setting, schedule, role and dashboard-managed skill in one file.',
  },
  panel('Export', { meta: 'no secrets are in it: credentials are only named' },
    h('div', { class: 'formgrid' },
      h('div', { class: 'page__actions' },
        h('a', { class: 'btn', href: apiUrl('/config/export'), download: 'kojo-config.yaml' }, 'Download YAML'), show),
      preview)),
  panel('Apply', { meta: 'load an export, here or from another install' },
    h('div', { class: 'formgrid' },
      field('From a file', file),
      field('Or paste it', area, { hint: 'YAML or JSON. Everything is validated first; if any object is invalid, nothing is applied.' }),
      h('div', { class: 'page__actions' }, previewBtn, applyBtn),
      h('div', { role: 'status' }, result))));
}
