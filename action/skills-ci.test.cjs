// Tests of action/skills-ci.cjs: node --test action/skills-ci.test.cjs
// With SKILLS_CI_TEST_KOJO naming a kojo binary, the configs the action
// writes are also loaded by `kojo config validate`.
"use strict";

const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const os = require("node:os");
const path = require("node:path");
const { execFileSync } = require("node:child_process");

const ci = require("./skills-ci.cjs");

test("readOptions: defaults and refusals", () => {
  const o = ci.readOptions({});
  assert.equal(o.provider, "anthropic");
  assert.equal(o.fastModel, "claude-haiku-5-5");
  assert.equal(o.strongModel, "claude-opus-5-5");
  assert.equal(o.skills, "changed");
  assert.equal(o.comment, true);
  assert.equal(ci.readOptions({ SKILLS_CI_COMMENT: "false" }).comment, false);
  assert.equal(ci.readOptions({ SKILLS_CI_RECORDINGS: ".factory/recordings", SKILLS_CI_PROVIDER: "bedrock" }).recordings, ".factory/recordings");

  assert.throws(() => ci.readOptions({ SKILLS_CI_MIN_PASS_RATE: "1.5" }), /from 0 to 1/);
  assert.throws(() => ci.readOptions({ SKILLS_CI_MIN_PASS_RATE: "most" }), /from 0 to 1/);
  assert.throws(() => ci.readOptions({ SKILLS_CI_CONFIG: "kojo.yaml", SKILLS_CI_RECORDINGS: "r" }), /models.recordings/);
  assert.throws(() => ci.readOptions({ SKILLS_CI_PROVIDER: "bedrock" }), /pass a config/);
  assert.throws(() => ci.readOptions({ SKILLS_CI_PROVIDER: "openai" }), /fast-model and strong-model/);
  const openai = ci.readOptions({ SKILLS_CI_PROVIDER: "openai", SKILLS_CI_FAST_MODEL: "f", SKILLS_CI_STRONG_MODEL: "s" });
  assert.equal(openai.strongModel, "s");
  assert.equal(ci.readOptions({ SKILLS_CI_CONFIG: "kojo.yaml", SKILLS_CI_PROVIDER: "bedrock" }).config, "kojo.yaml");
});

test("defaultConfig: replay or a live provider, never the key itself", () => {
  const replay = ci.defaultConfig(ci.readOptions({ SKILLS_CI_SANDBOX_IMAGE: "alpine/git:x" }), "/w/.factory/recordings");
  assert.match(replay, /recordings: "\/w\/.factory\/recordings"/);
  assert.match(replay, /fast: \{ provider: mock, model: replay \}/);
  assert.match(replay, /driver: docker/);
  assert.match(replay, /image: "alpine\/git:x"/);
  assert.match(replay, /min_eval_pass_rate: 1\n/);

  const live = ci.defaultConfig(ci.readOptions({ SKILLS_CI_API_KEY: "sk-secret" }), "");
  assert.match(live, /strong: \{ provider: "anthropic", model: "claude-opus-5-5" \}/);
  assert.match(live, /api_key: "\$\{SKILLS_CI_API_KEY\}"/);
  assert.doesNotMatch(live, /sk-secret/);
  assert.match(live, /min_eval_pass_rate: 0.7\n/);
  assert.doesNotMatch(ci.defaultConfig(ci.readOptions({}), ""), /providers:/, "without a key kojo reads the provider's own variable");

  const kojo = process.env.SKILLS_CI_TEST_KOJO;
  if (!kojo) return;
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "skills-ci-"));
  fs.mkdirSync(path.join(dir, "recordings"));
  for (const [name, body] of [["replay.yaml", ci.defaultConfig(ci.readOptions({}), path.join(dir, "recordings"))], ["live.yaml", live]]) {
    fs.writeFileSync(path.join(dir, name), body);
    execFileSync(kojo, ["config", "validate", "-f", path.join(dir, name)], { env: { ...process.env, SKILLS_CI_API_KEY: "placeholder" } });
  }
});

test("changedSkills: skills, cases and recordings, under the working directory", () => {
  const files = [
    { filename: "tools/.factory/skills/lint/SKILL.md" },
    { filename: "tools/.factory/evals/fmt/case-1/repo/a.sh" },
    { filename: "tools/.factory/skills/new-name/SKILL.md", previous_filename: "tools/.factory/skills/old-name/SKILL.md" },
    { filename: "tools/.factory/evals/README.md" },
    { filename: ".factory/skills/elsewhere/SKILL.md" },
    { filename: "tools/rec/triage.yaml" },
    { filename: "tools/rec/nested/x.yaml" },
    { filename: "tools/src/main.go" },
  ];
  assert.deepEqual(ci.changedSkills(files, "tools", "tools/rec"), ["fmt", "lint", "new-name", "old-name", "triage"]);
  assert.deepEqual(ci.changedSkills(files, "", ""), ["elsewhere"]);
});

const passing = {
  name: "changelog-entry", valid: true, evaluated: true, passed: true, minPassRate: 1, validation: "ok", error: "",
  run: { skill: "changelog-entry", models: "fast=mock/replay strong=mock/replay", pass_rate: 1, cost_usd: 0.1234,
    cases: [{ name: "fixed-timeout", passed: true, attempts: 1, cost_usd: 0.1, similarity: 1 },
      { name: "new-feature", passed: true, attempts: 2, cost_usd: 0.0234, similarity: -1 }] },
};
const meta = { why: "changed", workdirLabel: ".", runURL: "https://github.com/o/r/actions/runs/9", sha: "0123456789abcdef" };

test("render: the table, the cases, the problems and the run", () => {
  const md = ci.render([passing], meta);
  assert.ok(md.startsWith(`${ci.MARKER}:. -->\n`));
  assert.match(md, /\*\*Passed:\*\* 1 skill\(s\) checked\./);
  assert.match(md, /\| `changelog-entry` \| yes \| 100% \(2 of 2\) \| 2 \| \$0\.12 \|/);
  assert.match(md, /\| `new-feature` \| pass \| 2 \| \$0\.02 \| - \|/);
  assert.match(md, /\| `fixed-timeout` \| pass \| 1 \| \$0\.10 \| 100% \|/);
  assert.match(md, /at least 100%/);
  assert.match(md, /Models: `fast=mock\/replay strong=mock\/replay`/);
  assert.match(md, /\[Workflow run\]\(https:\/\/github\.com\/o\/r\/actions\/runs\/9\) · commit `0123456`/);

  const failing = {
    ...passing, passed: false, error: "1 skill(s) below the required pass rate of 100%",
    run: { ...passing.run, pass_rate: 0.5, cases: [passing.run.cases[0], { name: "new-feature", passed: false, attempts: 2, cost_usd: 0,
      similarity: -1, detail: "the goal critic did not accept the result\n@someone ```inject``` | pipe" }] },
  };
  const invalid = { name: "broken|name", valid: false, evaluated: false, passed: false, validation: "FAIL  broken: description is required" };
  const noCases = { name: "docs", valid: true, evaluated: false, passed: true };
  const removed = { name: "gone", removed: true, valid: false, evaluated: false, passed: true };
  const builtin = { ...passing, name: "fix-bug", elsewhere: true };
  const crashed = { name: "lint", valid: true, evaluated: true, passed: false, run: null, error: "kojo: config: sandbox.driver docker needs dev: true" };
  const md2 = ci.render([failing, invalid, noCases, removed, builtin, crashed], { ...meta, workdirLabel: "tools" });
  assert.match(md2, /\*\*Failed:\*\* 3 of 6 skill\(s\) did not pass\./);
  assert.match(md2, /\| `changelog-entry` \| yes \| \*\*50% \(1 of 2\)\*\* \|/);
  assert.match(md2, /\| `broken name` \| \*\*no\*\* \| - \| - \| - \|/, "a pipe cannot break the table");
  assert.match(md2, /\| `docs` \| yes \| - \| none \| - \|/);
  assert.match(md2, /\| `gone` \| removed \|/);
  assert.match(md2, /\| `fix-bug` \| built-in \| 100% \(2 of 2\) \|/);
  assert.match(md2, /\| `lint` \| yes \| \*\*error\*\* \|/);
  assert.match(md2, /needs dev: true/);
  assert.match(md2, /description is required/);
  assert.match(md2, /Skills of `tools\/.factory\/skills`/);
  assert.match(md2, /<summary><code>broken\|name<\/code> does not validate<\/summary>/);
  assert.match(ci.render([{ ...invalid, name: "<b>x</b>" }], meta), /<code>&lt;b&gt;x&lt;\/b&gt;<\/code>/);
  assert.match(md2, /is validated only/);
  // Model text stays in a code block its backticks cannot close.
  assert.match(md2, /````text\nthe goal critic did not accept the result\n@someone ```inject``` \| pipe\n````/);

  assert.match(ci.render([], meta), /This pull request changes no skill\./);
});

test("fitComment: details that do not fit stay in the job summary", () => {
  const big = { ...passing, passed: false, run: { ...passing.run, cases: Array.from({ length: 80 }, (_, i) => ({
    name: `case-${i}`, passed: false, attempts: 1, cost_usd: 0, similarity: -1, detail: "x".repeat(1400) })) } };
  const body = ci.fitComment([big], meta);
  assert.ok(body.length < 65536);
  assert.match(body, /did not fit in a comment/);
  assert.doesNotMatch(body, /<details>/);
  assert.equal(ci.fitComment([passing], meta), ci.render([passing], meta));
});

// fakes returns a github client, a context, core and exec that record what
// the action does, with kojo's answers given per command.
function fakes({ files = [], comments = [], kojo, pr = 7, createFails = false } = {}) {
  const calls = { created: [], updated: [], failed: [], warnings: [], outputs: {}, summary: "", exec: [] };
  const github = {
    paginate: async (fn, args) => fn(args),
    rest: {
      pulls: { listFiles: async () => files },
      issues: {
        listComments: async () => comments,
        createComment: async ({ body }) => {
          if (createFails) throw new Error("Resource not accessible by integration");
          calls.created.push(body);
          comments.push({ id: comments.length + 1, body, html_url: `https://github.com/o/r/pull/${pr}#c` });
          return { data: { html_url: `https://github.com/o/r/pull/${pr}#c` } };
        },
        updateComment: async ({ comment_id, body }) => {
          calls.updated.push({ comment_id, body });
          comments.find((c) => c.id === comment_id).body = body;
          return { data: {} };
        },
      },
    },
  };
  const context = { repo: { owner: "o", repo: "r" }, payload: pr ? { pull_request: { number: pr, head: { sha: "feedface00" } } } : {} };
  const core = {
    info() {}, startGroup() {}, endGroup() {}, setSecret() {},
    warning: (m) => calls.warnings.push(m),
    setFailed: (m) => calls.failed.push(m),
    setOutput: (k, v) => { calls.outputs[k] = v; },
    summary: { addRaw(s) { calls.summary += s; return this; }, async write() {} },
  };
  const exec = {
    getExecOutput: async (bin, args, opts) => {
      calls.exec.push({ args, cwd: opts.cwd });
      return kojo(args);
    },
  };
  return { github, context, core, exec, calls };
}

// repo writes a working directory with a .factory of the given skills.
function repo(skills, dir = fs.mkdtempSync(path.join(os.tmpdir(), "skills-ci-repo-"))) {
  for (const [name, { cases = 0 } = {}] of Object.entries(skills)) {
    fs.mkdirSync(path.join(dir, ".factory", "skills", name), { recursive: true });
    fs.writeFileSync(path.join(dir, ".factory", "skills", name, "SKILL.md"), "---\n");
    for (let i = 0; i < cases; i++) fs.mkdirSync(path.join(dir, ".factory", "evals", name, `case-${i}`, "repo"), { recursive: true });
  }
  return dir;
}

async function runMain(f, env) {
  const saved = { ...process.env };
  Object.assign(process.env, { GITHUB_STEP_SUMMARY: "", GITHUB_SERVER_URL: "https://github.com", GITHUB_REPOSITORY: "o/r", GITHUB_RUN_ID: "42" }, env);
  try {
    await ci.main(f);
  } finally {
    for (const k of Object.keys(process.env)) if (!(k in saved)) delete process.env[k];
    Object.assign(process.env, saved);
  }
}

const evalJSON = (skill, passed, rate) => JSON.stringify({ min_pass_rate: 1, passed, runs: [{ skill, models: "m", pass_rate: rate, cost_usd: 0,
  cases: [{ name: "c", passed, attempts: 1, cost_usd: 0, similarity: -1, detail: passed ? "" : "critic said no" }] }],
  error: passed ? "" : "1 skill(s) below the required pass rate of 100%" });

test("main: the changed skills are checked, and one comment is written, then updated", async () => {
  const ws = fs.mkdtempSync(path.join(os.tmpdir(), "skills-ci-ws-"));
  repo({ good: { cases: 1 }, bad: {}, untouched: { cases: 1 } }, path.join(ws, "app"));
  const kojo = (args) => {
    if (args[0] === "skills") {
      return args[2].endsWith("bad") ? { exitCode: 1, stdout: "FAIL  bad: description is required\n", stderr: "" } : { exitCode: 0, stdout: "ok    good\n", stderr: "" };
    }
    return { exitCode: 0, stdout: evalJSON(args[1], true, 1), stderr: "logs" };
  };
  const files = [{ filename: "app/.factory/skills/good/SKILL.md" }, { filename: "app/.factory/skills/bad/SKILL.md" }];
  const comments = [{ id: 1, body: "a person's comment" }];
  const f = fakes({ files, comments, kojo });
  const env = { GITHUB_WORKSPACE: ws, SKILLS_CI_WORKING_DIRECTORY: "app", SKILLS_CI_RECORDINGS: ".factory/recordings", SKILLS_CI_BIN: "/bin/kojo",
    RUNNER_TEMP: fs.mkdtempSync(path.join(os.tmpdir(), "skills-ci-tmp-")) };
  await runMain(f, env);

  assert.deepEqual(f.calls.failed, ["skills that did not pass: bad"]);
  assert.equal(f.calls.outputs.passed, "false");
  assert.equal(f.calls.outputs.skills, "bad good");
  const evals = f.calls.exec.filter((c) => c.args[0] === "eval");
  assert.equal(evals.length, 1, "an invalid skill is not evaluated, and an untouched one is not checked");
  assert.deepEqual(evals[0].args.slice(0, 3), ["eval", "good", "--local"]);
  assert.ok(evals[0].args.includes("--json"));
  assert.equal(evals[0].args[evals[0].args.indexOf("--factory") + 1], ".factory");
  assert.equal(evals[0].cwd, path.join(ws, "app"));
  const config = fs.readFileSync(evals[0].args[evals[0].args.indexOf("-f") + 1], "utf8");
  assert.match(config, new RegExp(`recordings: "${path.join(ws, "app", ".factory", "recordings").replace(/[/\\.]/g, "\\$&")}"`));
  assert.equal(f.calls.created.length, 1);
  assert.ok(f.calls.created[0].startsWith(`${ci.MARKER}:app -->`));
  assert.match(f.calls.created[0], /\[Workflow run\]\(https:\/\/github\.com\/o\/r\/actions\/runs\/42\)/);
  assert.equal(f.calls.summary, f.calls.created[0]);
  assert.match(fs.readFileSync(f.calls.outputs.report, "utf8"), /does not validate/);
  assert.equal(JSON.parse(fs.readFileSync(f.calls.outputs.results, "utf8")).skills.length, 2);

  // A later push: the same comment is updated, the person's is left alone.
  await runMain(f, env);
  assert.equal(f.calls.created.length, 1);
  assert.equal(f.calls.updated.length, 1);
  assert.equal(f.calls.updated[0].comment_id, 2);
  assert.equal(comments[0].body, "a person's comment");

  // A push that reverts the skills: the comment says so.
  f.github.rest.pulls.listFiles = async () => [{ filename: "app/README.md" }];
  f.calls.failed.length = 0;
  await runMain(f, env);
  assert.deepEqual(f.calls.failed, []);
  assert.equal(f.calls.outputs.passed, "true");
  assert.match(comments[1].body, /changes no skill/);
});

test("main: below the bar fails; no comment when nothing changed; a read-only token warns", async () => {
  const dir = repo({ good: { cases: 1 } });
  const kojo = (args) => (args[0] === "skills" ? { exitCode: 0, stdout: "ok\n", stderr: "" } : { exitCode: 1, stdout: evalJSON("good", false, 0), stderr: "" });
  const env = { GITHUB_WORKSPACE: dir, SKILLS_CI_SKILLS: "all", SKILLS_CI_RECORDINGS: "r", SKILLS_CI_MIN_PASS_RATE: "0.9",
    RUNNER_TEMP: fs.mkdtempSync(path.join(os.tmpdir(), "skills-ci-tmp-")) };

  const f = fakes({ kojo, createFails: true });
  await runMain(f, env);
  assert.deepEqual(f.calls.failed, ["skills that did not pass: good"]);
  const ev = f.calls.exec.find((c) => c.args[0] === "eval");
  assert.equal(ev.args[ev.args.indexOf("--min-pass-rate") + 1], "0.9");
  assert.equal(f.calls.warnings.length, 1);
  assert.match(f.calls.warnings[0], /job summary/);
  assert.match(f.calls.summary, /\*\*0% \(0 of 1\)\*\*/);

  const quiet = fakes({ kojo, files: [{ filename: "src/x.go" }] });
  await runMain(quiet, { ...env, SKILLS_CI_SKILLS: "changed" });
  assert.equal(quiet.calls.created.length, 0, "a pull request that touches no skill gets no new comment");
  assert.deepEqual(quiet.calls.failed, []);

  const named = fakes({ kojo });
  await runMain(named, { ...env, SKILLS_CI_SKILLS: "good, missing" });
  assert.match(named.calls.failed[0], /no skill missing/);

  const crash = (args) => (args[0] === "skills" ? { exitCode: 0, stdout: "ok\n", stderr: "" } : { exitCode: 3, stdout: "", stderr: "line\nkojo: cannot reach the Docker daemon" });
  const push = fakes({ kojo: crash, pr: 0 });
  await runMain(push, { ...env, SKILLS_CI_SKILLS: "changed" });
  assert.equal(push.calls.outputs.skills, "good", "outside a pull request, changed means all");
  assert.match(push.calls.summary, /\| `good` \| yes \| \*\*error\*\* \|/);
  assert.match(push.calls.summary, /the eval did not run[\s\S]*cannot reach the Docker daemon/);
  assert.deepEqual(push.calls.failed, ["skills that did not pass: good"]);
  assert.equal(push.calls.created.length, 0);
});
