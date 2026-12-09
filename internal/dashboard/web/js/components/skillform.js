// The Skills studio's form view: the common fields of SKILL.md's front
// matter, goals.yaml and kit.yaml as form controls.
//
// The raw files stay the source of truth. The form parses each file with the
// YAML subset in lib/yaml.js, edits the parsed value, and writes the file
// back in canonical form. Keys the form does not know are kept as they are;
// comments are not (the form says so before touching a file that has any).
// A file the subset cannot read is left to the raw editor.

import { h, set } from '../dom.js';
import { banner } from './states.js';
import { checkbox, checklist, field, linesInput, listEditor, numberInput, selectInput, textArea, textInput } from './form.js';
import { countComments, joinFrontMatter, parseYaml, splitFrontMatter, stringifyYaml, Verbatim, YamlError } from '../lib/yaml.js';

const isMap = (v) => v !== null && typeof v === 'object' && !Array.isArray(v) && !(v instanceof Verbatim);
const list = (v) => (Array.isArray(v) ? v : []);
const text = (v) => (v == null ? '' : String(v));

// Sets doc[path…] = value. An empty value (undefined, '', false, 0, [], {})
// removes the key instead, and empty parents with it: these files omit what
// is unset.
function setPath(doc, path, value) {
  const empty = value === undefined || value === null || value === '' || value === false || value === 0
    || (Array.isArray(value) && value.length === 0) || (isMap(value) && Object.keys(value).length === 0);
  const [key, ...rest] = path;
  if (rest.length === 0) {
    if (empty) delete doc[key]; else doc[key] = value;
    return;
  }
  if (!isMap(doc[key])) {
    if (empty) return;
    doc[key] = {};
  }
  setPath(doc[key], rest, value);
  if (Object.keys(doc[key]).length === 0) delete doc[key];
}

function readYaml(source) {
  try {
    const v = parseYaml(source);
    if (v !== null && !isMap(v)) throw new YamlError('the file is not a mapping of keys to values');
    return { doc: v || {}, error: null, comments: countComments(source) };
  } catch (err) {
    return { doc: null, error: err instanceof YamlError ? err.message : String(err), comments: 0 };
  }
}

function group(title, file, state, ...body) {
  return h('section', { class: 'formgroup' },
    h('div', { class: 'formgroup__head' }, h('h3', { class: 'formgroup__title' }, title), h('span', { class: 'formgroup__file' }, file)),
    h('div', { class: 'formgroup__body' },
      state.error
        ? banner('warn', `The form cannot read ${file}`, h('p', null, `${state.error}. Edit it in the ${file} tab; the rest of the form still works.`))
        : [
          state.comments > 0 && h('p', { class: 'field__hint' },
            `${file} has ${state.comments} comment line${state.comments === 1 ? '' : 's'}. Changing a field here rewrites the file without them.`),
          body,
        ]));
}

/**
 * files: the working copy {name: text}. catalog: the answer of GET /tools.
 * setFile(name, text) is called with each rewritten file.
 */
export function skillForm({ files, catalog, readOnly, setFile }) {
  const split = splitFrontMatter(files['SKILL.md'] || '');
  const front = split ? readYaml(split.front) : { doc: null, error: 'it must start with a front matter block between two --- lines', comments: 0 };
  let body = split ? split.body : '';
  const kitName = (front.doc && typeof front.doc.kit === 'string' ? front.doc.kit : 'kit.yaml').replace(/^\.\//, '');
  const goals = readYaml(files['goals.yaml'] || '');
  const kit = readYaml(files[kitName] || '');

  const writeFront = () => setFile('SKILL.md', joinFrontMatter(front.doc, body));
  const writeGoals = () => setFile('goals.yaml', stringifyYaml(goals.doc));
  const writeKit = () => setFile(kitName, stringifyYaml(kit.doc));
  const on = (doc, write, path, map = (v) => v) => (v) => { setPath(doc, path, map(v)); write(); };

  const tiers = [{ value: '', label: 'Default (fast)' }, ...(catalog.tiers || [])];

  // ----- SKILL.md -----
  const f = front.doc || {};
  const role = group('Role', 'SKILL.md', front,
    field('Description', textArea({ value: text(f.description), rows: 2, readOnly, onChange: on(f, writeFront, ['description']) }),
      { hint: 'The orchestrator chooses a skill by this sentence, so say when to use it.' }),
    h('div', { class: 'fields' },
      field('Model tier', selectInput(tiers, text(f.model_tier), { disabled: readOnly, onChange: on(f, writeFront, ['model_tier']) }),
        { hint: 'Which model runs is set per tier under Models & budgets.' }),
      field('Model turns per attempt', numberInput({ value: f.max_steps == null ? undefined : Number(f.max_steps), min: 1, max: 200, step: 1, placeholder: '40', readOnly, onChange: on(f, writeFront, ['max_steps']) }),
        { hint: 'From 1 to 200. Empty means 40.' })),
    // flag_knowledge is not a skill's to choose: kōjō offers it to working
    // sessions as Settings › Knowledge says, whether or not a skill lists it.
    checklist('Tools', (catalog.tools || []).filter((t) => t.name !== 'flag_knowledge').map((t) => ({
      value: t.name,
      label: t.name,
      hint: `${t.description}${t.writes ? ' Changes the workspace.' : ''}${t.sandbox ? ' Runs in the sandbox.' : ''}`,
    })), list(f.tools).map(text), { disabled: readOnly, onChange: on(f, writeFront, ['tools']) }),
    listEditor('Outputs', list(f.outputs).map(text), {
      placeholder: 'TEST_CMD', disabled: readOnly, addLabel: 'Add output', onChange: on(f, writeFront, ['outputs']),
      hint: 'UPPER_SNAKE_CASE names the skill must record with set_output. Later skills and goal checks read them as ${NAME}.',
    }),
    checkbox('Confidential report', f.confidential === true, {
      disabled: readOnly, onChange: on(f, writeFront, ['confidential']),
      hint: 'On a repository that is not private, the report stays in the dashboard and the issue only gets a pointer to it.',
    }),
    field('Instructions', textArea({
      value: body, rows: 14, mono: true, readOnly, spellcheck: 'false',
      onChange: (v) => { body = v; writeFront(); },
    }), { hint: 'The Markdown body of SKILL.md: the subagent’s system prompt.' }));

  // ----- goals.yaml -----
  const g = goals.doc || {};
  const judgeTiers = [{ value: '', label: 'Default (strong)' }, ...(catalog.tiers || [])];
  const goalsGroup = group('Goals', 'goals.yaml', goals,
    field('Attempts', numberInput({ value: g.max_attempts == null ? undefined : Number(g.max_attempts), min: 1, max: 10, step: 1, placeholder: '3', readOnly, onChange: on(g, writeGoals, ['max_attempts']) }),
      { hint: 'How many times the subagent may try before the critic gives up. From 1 to 10; empty means 3.' }),
    checksEditor(g, writeGoals, readOnly),
    h('fieldset', null,
      h('legend', null, 'Constraints on the diff'),
      h('div', { class: 'formgroup__body formgroup__body--bare' },
        checkbox('Must leave the workspace untouched', isMap(g.constraints) && g.constraints.no_changes === true, {
          disabled: readOnly, hint: 'For reviews and audits: any change fails the run.', onChange: on(g, writeGoals, ['constraints', 'no_changes']),
        }),
        field('Most changed lines', numberInput({
          value: isMap(g.constraints) && g.constraints.max_changed_lines != null ? Number(g.constraints.max_changed_lines) : undefined,
          min: 0, step: 1, placeholder: 'no cap', readOnly, onChange: on(g, writeGoals, ['constraints', 'max_changed_lines']),
        }), { hint: 'Added plus removed.' }),
        h('div', { class: 'fields' },
          field('Allowed paths', linesInput({
            value: list(isMap(g.constraints) ? g.constraints.allowed_paths : []).map(text), rows: 5, readOnly, placeholder: '@tests',
            onChange: on(g, writeGoals, ['constraints', 'allowed_paths']),
          }), { hint: 'One glob per line, or @tests. Every changed file must match one.' }),
          field('Forbidden paths', linesInput({
            value: list(isMap(g.constraints) ? g.constraints.forbidden_paths : []).map(text), rows: 5, readOnly, placeholder: '.github/**',
            onChange: on(g, writeGoals, ['constraints', 'forbidden_paths']),
          }), { hint: 'One glob per line. The skill must not change these.' }),
          field('Required paths', linesInput({
            value: list(isMap(g.constraints) ? g.constraints.required_paths : []).map(text), rows: 5, readOnly, placeholder: '**/*_test.go',
            onChange: on(g, writeGoals, ['constraints', 'required_paths']),
          }), { hint: 'One glob per line. At least one matching file must change.' })))),
    field('Judge rubric', textArea({
      value: isMap(g.judge) ? text(g.judge.rubric) : '', rows: 6, readOnly,
      // The key is dropped with an empty rubric, and the judge's tier with it.
      onChange: (v) => { if (v.trim() === '') delete g.judge; else setPath(g, ['judge', 'rubric'], v.endsWith('\n') ? v : `${v}\n`); writeGoals(); },
    }), { hint: 'What a model grades the result against, after every check passed. One criterion per line works well.' }),
    field('Judge model tier', selectInput(judgeTiers, isMap(g.judge) ? text(g.judge.model_tier) : '', {
      disabled: readOnly, onChange: (v) => { if (isMap(g.judge)) { setPath(g, ['judge', 'model_tier'], v); writeGoals(); } },
    }), { hint: 'Used only when there is a rubric.' }));

  // ----- kit.yaml -----
  const k = kit.doc || {};
  const res = isMap(k.resources) ? k.resources : {};
  const creds = list(k.credentials).filter(isMap);
  const kitGroup = group('Sandbox kit', kitName, kit,
    field('Container image', textInput({ value: text(k.image), mono: true, readOnly, placeholder: 'the deployment’s default toolchain image', onChange: on(k, writeKit, ['image']) })),
    h('div', { class: 'fields fields--tight' },
      field('CPU', textInput({ value: text(res.cpu), mono: true, readOnly, placeholder: '2', onChange: on(k, writeKit, ['resources', 'cpu']) })),
      field('Memory', textInput({ value: text(res.memory), mono: true, readOnly, placeholder: '4Gi', onChange: on(k, writeKit, ['resources', 'memory']) })),
      field('Disk', textInput({ value: text(res.disk), mono: true, readOnly, placeholder: '20Gi', onChange: on(k, writeKit, ['resources', 'disk']) }))),
    checkbox('Needs Docker inside the sandbox', k.needs_docker === true, {
      disabled: readOnly, hint: 'For repositories whose tests start containers.', onChange: on(k, writeKit, ['needs_docker']),
    }),
    checklist('Egress hosts', (catalog.egress_hosts || []).map((x) => ({ value: x, label: x })),
      list(isMap(k.egress) ? k.egress.allow : []).map(text),
      { disabled: readOnly, grid: 'hostgrid', onChange: on(k, writeKit, ['egress', 'allow']) }),
    h('p', { class: 'field__hint' }, 'Everything not ticked is unreachable from the sandbox. Only hosts an admin approved for this scope are offered; add more under Settings, Egress & credentials.'),
    checklist('Credentials', (catalog.credentials || []).map((x) => ({ value: x, label: x })), creds.map((c) => text(c.name)), {
      disabled: readOnly, grid: 'hostgrid',
      // Entries that stay keep their hosts and scope; a new one starts with just its name.
      onChange: (names) => {
        setPath(k, ['credentials'], names.map((n) => creds.find((c) => text(c.name) === n) || { name: n }));
        writeKit();
      },
    }),
    h('p', { class: 'field__hint' }, 'Names only: the proxy injects the secret, and it never enters the sandbox or this page. Limit a credential to hosts or a scope in the raw kit file.'),
    field('Setup commands', linesInput({
      value: list(k.setup).map(text), rows: 3, readOnly, placeholder: 'make deps', onChange: on(k, writeKit, ['setup']),
    }), { hint: 'One command per line, run once after the repository is cloned.' }));

  return h('div', { class: 'formgrid' },
    h('p', { class: 'field__hint' }, 'The form edits the common fields and rewrites the file it touches in a canonical layout. Anything else in the files is kept; use the raw tabs for full control.'),
    role, goalsGroup, kitGroup);
}

// The list of deterministic checks: commands that must exit 0.
function checksEditor(g, write, readOnly) {
  const box = h('div', { class: 'listedit' });
  const checks = () => list(g.checks).filter(isMap);
  const commit = (next) => { setPath(g, ['checks'], next); write(); };

  function draw(focusLast) {
    const cur = checks();
    set(box, 
      ...cur.map((c, i) => {
        const put = (key) => (v) => { setPath(c, [key], v); write(); };
        return h('div', { class: 'checkrow', role: 'group', 'aria-label': `Check ${i + 1}` },
          h('div', { class: 'checkrow__top' },
            field('Name', textInput({ value: text(c.name), readOnly, onChange: put('name') })),
            field('Command', textInput({ value: text(c.run), mono: true, readOnly, placeholder: '${TEST_CMD}', onChange: put('run') })),
            field('Timeout', textInput({ value: text(c.timeout), mono: true, readOnly, placeholder: '10m', onChange: put('timeout') })),
            !readOnly && h('button', {
              class: 'btn btn--quiet btn--small', type: 'button', 'aria-label': `Remove check ${text(c.name) || i + 1}`,
              on: { click: () => { commit(cur.filter((x) => x !== c)); draw(); } },
            }, 'Remove')),
          h('div', { class: 'checkrow__opts' },
            checkbox('Must fail', c.expect_failure === true, { disabled: readOnly, hint: 'Passes when the command exits non-zero.', onChange: put('expect_failure') }),
            checkbox('Skip while a variable is unset', c.skip_if_unset === true, { disabled: readOnly, hint: 'Instead of failing when a ${NAME} it uses has no value.', onChange: put('skip_if_unset') }),
            checkbox('On the code from before the pull request', c.on_base === true, { disabled: readOnly, hint: 'Runs on the code from before the pull request, with the session’s changes on top. Skipped without a pull request.', onChange: put('on_base') })));
      }),
      cur.length === 0 && h('p', { class: 'faint' }, 'No checks: the result is judged by the constraints and the rubric only.'),
      !readOnly && h('button', {
        class: 'btn btn--small listedit__add', type: 'button',
        on: { click: () => { commit([...cur, { name: '', run: '' }]); draw(true); } },
      }, 'Add check'));
    if (focusLast) box.querySelectorAll('.checkrow')[cur.length - 1]?.querySelector('input')?.focus();
  }
  draw();
  return h('fieldset', null,
    h('legend', null, 'Checks'),
    h('p', { class: 'field__hint' }, 'Shell commands run in order in the sandbox; each must exit 0. ${NAME} expands to a skill input or output.'),
    box);
}
