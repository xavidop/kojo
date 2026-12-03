// The kojo skills CI action (action.yml at the repository root) runs this
// file through actions/github-script, which passes in its github client, the
// event's context, @actions/core and @actions/exec. It finds the skills to
// check, validates each with `kojo skills validate`, runs the evals of each
// that has cases with `kojo eval --local --factory --json`, and reports: the
// job summary, one pull request comment it updates on later pushes, the
// step's outputs, and a failed step when a skill does not pass.
//
// Everything it reads from the workflow comes from environment variables
// (SKILLS_CI_*), which action.yml sets from its inputs, so no input is ever
// pasted into a script. They are not named KOJO_*: kojo reads some of those.
"use strict";

const fs = require("node:fs");
const path = require("node:path");

// The comment the action owns starts with this marker and the working
// directory, so two uses of the action in one pull request keep one comment
// each.
const MARKER = "<!-- kojo-skills-ci";

// GitHub refuses a comment over 65,536 characters.
const MAX_COMMENT = 60000;

// Providers the action can configure with an API key alone. The others
// (vertexai, bedrock, azure, ollama) need settings of their own: pass a
// config.
const KEY_PROVIDERS = ["anthropic", "openai", "googleai", "openrouter"];

// Default models of the config the action writes, for the default provider.
const DEFAULT_MODELS = { anthropic: { fast: "claude-haiku-5-5", strong: "claude-opus-5-5" } };

// readOptions turns the SKILLS_CI_* variables action.yml sets into options, and
// fails on a value that cannot work.
function readOptions(env) {
  const o = {
    bin: env.SKILLS_CI_BIN || "kojo",
    workdir: env.SKILLS_CI_WORKING_DIRECTORY || ".",
    skills: (env.SKILLS_CI_SKILLS || "changed").trim(),
    config: (env.SKILLS_CI_CONFIG || "").trim(),
    recordings: (env.SKILLS_CI_RECORDINGS || "").trim(),
    provider: (env.SKILLS_CI_PROVIDER || "anthropic").trim(),
    apiKey: env.SKILLS_CI_API_KEY || "",
    fastModel: (env.SKILLS_CI_FAST_MODEL || "").trim(),
    strongModel: (env.SKILLS_CI_STRONG_MODEL || "").trim(),
    image: (env.SKILLS_CI_SANDBOX_IMAGE || "").trim(),
    minPassRate: (env.SKILLS_CI_MIN_PASS_RATE || "").trim(),
    comment: (env.SKILLS_CI_COMMENT || "true").trim().toLowerCase() !== "false",
  };
  if (o.minPassRate !== "") {
    const r = Number(o.minPassRate);
    if (!Number.isFinite(r) || r < 0 || r > 1) {
      throw new Error(`min-pass-rate must be a number from 0 to 1, not ${o.minPassRate}`);
    }
  }
  if (o.config && o.recordings) {
    throw new Error("recordings goes with the config the action writes: with your own config, set models.recordings in it");
  }
  if (!o.config && !o.recordings) {
    if (!KEY_PROVIDERS.includes(o.provider)) {
      throw new Error(`the action configures ${KEY_PROVIDERS.join(", ")} with an API key; for ${o.provider}, pass a config`);
    }
    const d = DEFAULT_MODELS[o.provider] || {};
    o.fastModel = o.fastModel || d.fast || "";
    o.strongModel = o.strongModel || d.strong || "";
    if (!o.fastModel || !o.strongModel) {
      throw new Error(`set fast-model and strong-model for ${o.provider}`);
    }
  }
  return o;
}

// yamlString quotes a value for YAML. A JSON string is a YAML double-quoted
// scalar.
const yamlString = (s) => JSON.stringify(String(s));

// defaultConfig is the kojo.yaml the action writes when it is given none:
// the docker driver and an in-memory store, as `make eval` runs, with the
// mock provider replaying recordings or a live provider.
function defaultConfig(o, recordingsDir) {
  const lines = [
    "# Written by the kojo skills CI action for `kojo eval --local`.",
    "dev: true",
    "server:",
    "  public_url: http://localhost:8080",
    "database:",
    "  url: postgres://unused@localhost/unused",
    "models:",
    "  gateway: embedded",
  ];
  if (recordingsDir) {
    lines.push(
      `  recordings: ${yamlString(recordingsDir)}`,
      "  tiers:",
      "    fast: { provider: mock, model: replay }",
      "    strong: { provider: mock, model: replay }",
    );
  } else {
    lines.push(
      "  tiers:",
      `    fast: { provider: ${yamlString(o.provider)}, model: ${yamlString(o.fastModel)} }`,
      `    strong: { provider: ${yamlString(o.provider)}, model: ${yamlString(o.strongModel)} }`,
    );
    if (o.apiKey) {
      // The key stays in the environment: kojo reads ${SKILLS_CI_API_KEY}.
      lines.push("  providers:", `    ${o.provider}:`, '      api_key: "${SKILLS_CI_API_KEY}"');
    }
  }
  lines.push("sandbox:", "  driver: docker");
  if (o.image) {
    lines.push(`  image: ${yamlString(o.image)}`);
  }
  // Replayed answers do not vary, so every case must pass; a live model
  // gets the bar the docs suggest for the activation gate.
  lines.push("seed:", "  activation:", `    min_eval_pass_rate: ${recordingsDir ? 1 : 0.7}`, "");
  return lines.join("\n");
}

// dirs lists the directories of dir, or none when it does not exist.
function dirs(dir) {
  try {
    return fs
      .readdirSync(dir, { withFileTypes: true })
      .filter((e) => e.isDirectory())
      .map((e) => e.name)
      .sort();
  } catch {
    return [];
  }
}

// knownSkills lists the skills of a .factory directory: those of skills/,
// and those evals/ has cases for (a built-in skill can be evaluated on a
// repository's cases without a copy of the skill).
function knownSkills(factory) {
  return [...new Set([...dirs(path.join(factory, "skills")), ...dirs(path.join(factory, "evals"))])].sort();
}

// hasCases reports whether <factory>/evals/<skill> holds a case directory.
function hasCases(factory, skill) {
  return dirs(path.join(factory, "evals", skill)).length > 0;
}

// toPosix makes a relative path use forward slashes, as GitHub names files.
const toPosix = (p) => p.split(path.sep).join("/");

// changedSkills maps the files a pull request changes to skill names: a
// file under .factory/skills/<name>/ or .factory/evals/<name>/, or a
// recordings file named <name>.yaml or <name>.yml. prefix is the working
// directory relative to the repository root ("" for the root), recordings
// the recordings directory relative to the repository root, if any.
function changedSkills(files, prefix, recordings) {
  const base = prefix ? `${prefix}/` : "";
  const names = new Set();
  for (const f of files) {
    for (const name of [f.filename, f.previous_filename]) {
      if (!name) continue;
      for (const dir of [".factory/skills/", ".factory/evals/"]) {
        if (name.startsWith(base + dir)) {
          const skill = name.slice((base + dir).length).split("/")[0];
          if (skill && name.slice((base + dir).length).includes("/")) names.add(skill);
        }
      }
      if (recordings && name.startsWith(`${recordings}/`)) {
        const m = /^([^/]+)\.ya?ml$/.exec(name.slice(recordings.length + 1));
        if (m) names.add(m[1]);
      }
    }
  }
  return [...names].sort();
}

// chooseSkills decides which skills to check: the input `skills`, and on a
// pull request the files it changes.
async function chooseSkills({ github, context, core }, o, ctx) {
  const all = knownSkills(ctx.factory);
  if (o.skills === "all") return { names: all, why: "all" };
  if (o.skills !== "changed") {
    const names = [...new Set(o.skills.split(/[\s,]+/).filter(Boolean))];
    const missing = names.filter((n) => !all.includes(n));
    if (missing.length) {
      throw new Error(`no skill ${missing.join(", ")} under ${ctx.factoryRel}/skills or ${ctx.factoryRel}/evals`);
    }
    return { names, why: "named" };
  }
  const pr = context.payload.pull_request;
  if (!pr) return { names: all, why: "all" };
  const files = await github.paginate(github.rest.pulls.listFiles, {
    ...context.repo,
    pull_number: pr.number,
    per_page: 100,
  });
  const names = changedSkills(files, ctx.prefix, ctx.recordingsRel);
  core.info(`The pull request changes ${files.length} file(s); skills among them: ${names.join(", ") || "none"}`);
  return { names, why: "changed" };
}

// runKojo runs kojo in the working directory, its output folded in the log.
async function runKojo(exec, core, o, ctx, title, args) {
  core.startGroup(title);
  try {
    return await exec.getExecOutput(o.bin, args, { cwd: ctx.workdir, ignoreReturnCode: true });
  } finally {
    core.endGroup();
  }
}

// checkSkill validates one skill and, when it is valid and has cases, runs
// its evals. The result is what render needs.
async function checkSkill({ exec, core }, o, ctx, name) {
  const dir = path.join(ctx.factory, "skills", name);
  const res = { name, removed: false, elsewhere: false, valid: false, validation: "", evaluated: false, run: null, error: "", passed: true };
  const cases = hasCases(ctx.factory, name);
  if (fs.existsSync(dir)) {
    const v = await runKojo(exec, core, o, ctx, `Validate ${name}`, ["skills", "validate", path.relative(ctx.workdir, dir)]);
    res.valid = v.exitCode === 0;
    res.validation = (v.stdout + v.stderr).trim();
    if (!res.valid) {
      res.passed = false;
      return res;
    }
  } else if (cases) {
    // Cases for a skill this repository does not define: kojo evaluates
    // the built-in skill of that name on them.
    res.valid = res.elsewhere = true;
  } else {
    res.removed = true;
    return res;
  }
  if (!cases) return res;

  const args = ["eval", name, "--local", "-f", ctx.config, "--factory", path.relative(ctx.workdir, ctx.factory) || ".", "--json"];
  if (o.minPassRate !== "") args.push("--min-pass-rate", o.minPassRate);
  const e = await runKojo(exec, core, o, ctx, `Evaluate ${name}`, args);
  res.evaluated = true;
  let doc = null;
  try {
    doc = JSON.parse(e.stdout);
  } catch {
    doc = null;
  }
  if (doc && Array.isArray(doc.runs)) {
    res.run = doc.runs.find((r) => r.skill === name) || null;
    res.minPassRate = doc.min_pass_rate;
    res.error = doc.error || "";
    res.passed = Boolean(doc.passed) && e.exitCode === 0;
  } else {
    // kojo stopped before it could evaluate: the config, Docker, the models.
    res.error = lastLines(e.stderr || e.stdout, 20) || `kojo eval exited ${e.exitCode}`;
    res.passed = false;
  }
  return res;
}

function lastLines(s, n) {
  return String(s || "").trim().split("\n").slice(-n).join("\n");
}

// fence wraps text in a fenced code block that the text cannot close. Text
// from a model or a repository is shown this way only: inside a code block
// a mention notifies nobody and Markdown does nothing.
function fence(text, lang = "text") {
  const longest = Math.max(2, ...(String(text).match(/`+/g) || []).map((m) => m.length));
  const f = "`".repeat(longest + 1);
  return `${f}${lang}\n${text}\n${f}`;
}

// code is an inline code span for a name.
function code(s) {
  s = String(s).replace(/[\r\n|]/g, " ");
  const longest = Math.max(0, ...(s.match(/`+/g) || []).map((m) => m.length));
  const t = "`".repeat(longest + 1);
  return longest ? `${t} ${s} ${t}` : `${t}${s}${t}`;
}

// htmlCode is a name inside HTML, such as a <summary>, where Markdown is
// not rendered.
function htmlCode(s) {
  const esc = String(s).replace(/[&<>"]/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;" })[c]);
  return `<code>${esc}</code>`;
}

const pct = (r) => `${Math.round(r * 100)}%`;
const usd = (n) => `$${Number(n || 0).toFixed(2)}`;

function clip(s, n) {
  s = String(s || "");
  return s.length > n ? `${s.slice(0, n - 1)}…` : s;
}

// render writes the report in Markdown: a table of the skills, then the
// cases of each skill and the problems, folded.
function render(results, meta, { details = true } = {}) {
  const failed = results.filter((r) => !r.passed);
  const out = [`${MARKER}:${meta.workdirLabel} -->`, "### kōjō skills CI", ""];
  if (results.length === 0) {
    out.push(meta.why === "changed" ? "This pull request changes no skill." : "There is no skill to check.");
  } else if (failed.length) {
    out.push(`**Failed:** ${failed.length} of ${results.length} skill(s) did not pass.`);
  } else {
    out.push(`**Passed:** ${results.length} skill(s) checked.`);
  }
  if (meta.workdirLabel !== ".") out.push("", `Skills of ${code(meta.workdirLabel + "/.factory/skills")}.`);
  if (results.length) {
    out.push("", "| Skill | Valid | Pass rate | Cases | Cost |", "|---|---|---|---|---|");
    for (const r of results) {
      let valid = r.elsewhere ? "built-in" : r.valid ? "yes" : "**no**";
      let rate = "-";
      let cases = "-";
      let cost = "-";
      if (r.removed) {
        valid = "removed";
      } else if (r.valid && !r.evaluated) {
        cases = "none";
      } else if (r.run) {
        const n = r.run.cases.length;
        const ok = r.run.cases.filter((c) => c.passed).length;
        rate = `${pct(r.run.pass_rate)} (${ok} of ${n})`;
        if (!r.passed) rate = `**${rate}**`;
        cases = String(n);
        cost = usd(r.run.cost_usd);
      } else if (r.evaluated) {
        rate = "**error**";
      }
      out.push(`| ${code(r.name)} | ${valid} | ${rate} | ${cases} | ${cost} |`);
    }
    const bars = [...new Set(results.filter((r) => r.run && r.minPassRate !== undefined).map((r) => r.minPassRate))];
    const models = [...new Set(results.filter((r) => r.run && r.run.models).map((r) => r.run.models))];
    const notes = [];
    if (bars.length) notes.push(`A skill passes with a pass rate of at least ${bars.map(pct).join(", ")}.`);
    if (models.length) notes.push(`Models: ${models.map(code).join(", ")}.`);
    if (results.some((r) => r.valid && !r.evaluated && !r.removed)) {
      notes.push(`A skill with no cases under ${code(".factory/evals/<skill>/")} is validated only.`);
    }
    if (notes.length) out.push("", notes.join(" "));
  }
  if (details) {
    for (const r of results) {
      if (!r.valid && !r.removed) {
        out.push("", `<details><summary>${htmlCode(r.name)} does not validate</summary>`, "", fence(clip(r.validation, 2000)), "", "</details>");
        continue;
      }
      if (r.run) {
        const ok = r.run.cases.filter((c) => c.passed).length;
        out.push("", `<details><summary>${htmlCode(r.name)}: ${ok} of ${r.run.cases.length} case(s) passed</summary>`, "");
        out.push("| Case | Result | Attempts | Cost | Similarity |", "|---|---|---|---|---|");
        for (const c of r.run.cases) {
          const sim = c.similarity >= 0 ? pct(c.similarity) : "-";
          out.push(`| ${code(c.name)} | ${c.passed ? "pass" : "**fail**"} | ${c.attempts} | ${usd(c.cost_usd)} | ${sim} |`);
        }
        for (const c of r.run.cases.filter((c) => !c.passed && c.detail)) {
          out.push("", `${code(c.name)}:`, "", fence(clip(c.detail, 1500)));
        }
        if (r.error) out.push("", fence(clip(r.error, 1500)));
        out.push("", "</details>");
      } else if (r.evaluated && r.error) {
        out.push("", `<details><summary>${htmlCode(r.name)}: the eval did not run</summary>`, "", fence(clip(r.error, 3000)), "", "</details>");
      }
    }
  }
  const foot = [];
  if (meta.runURL) foot.push(`[Workflow run](${meta.runURL})`);
  if (meta.sha) foot.push(`commit ${code(meta.sha.slice(0, 7))}`);
  if (foot.length) out.push("", foot.join(" · "));
  return out.join("\n") + "\n";
}

// fitComment keeps a comment under GitHub's limit: without the folded
// details when they do not fit (the job summary keeps them).
function fitComment(results, meta) {
  const full = render(results, meta);
  if (full.length <= MAX_COMMENT) return full;
  const short = render(results, meta, { details: false });
  return short + "\nThe cases and problems did not fit in a comment: they are in the job summary of the workflow run.\n";
}

// upsertComment updates the action's comment on the pull request, or
// writes one. Without an existing comment and with nothing to say
// (createIfMissing false), it writes nothing.
async function upsertComment({ github, context, core }, body, marker, createIfMissing) {
  const issue_number = context.payload.pull_request.number;
  const comments = await github.paginate(github.rest.issues.listComments, { ...context.repo, issue_number, per_page: 100 });
  const mine = comments.find((c) => typeof c.body === "string" && c.body.startsWith(marker));
  if (mine) {
    try {
      await github.rest.issues.updateComment({ ...context.repo, comment_id: mine.id, body });
      return mine.html_url;
    } catch (err) {
      core.info(`Could not update comment ${mine.id} (${err.message}): writing a new one`);
    }
  } else if (!createIfMissing) {
    return "";
  }
  const { data } = await github.rest.issues.createComment({ ...context.repo, issue_number, body });
  return data.html_url;
}

// main is what action.yml runs.
async function main({ github, context, core, exec }) {
  const env = process.env;
  let o;
  try {
    o = readOptions(env);
  } catch (err) {
    core.setFailed(err.message);
    return;
  }
  const root = path.resolve(env.GITHUB_WORKSPACE || process.cwd());
  const workdir = path.resolve(root, o.workdir);
  const prefix = toPosix(path.relative(root, workdir));
  const ctx = {
    workdir,
    prefix,
    factory: path.join(workdir, ".factory"),
    factoryRel: toPosix(path.join(o.workdir, ".factory")),
    recordingsRel: o.recordings ? toPosix(path.relative(root, path.resolve(workdir, o.recordings))) : "",
  };
  const out = path.join(env.RUNNER_TEMP || require("node:os").tmpdir(), "kojo-skills-ci");
  fs.mkdirSync(out, { recursive: true });

  let chosen;
  try {
    chosen = await chooseSkills({ github, context, core }, o, ctx);
  } catch (err) {
    core.setFailed(err.message);
    return;
  }

  if (chosen.names.length) {
    if (o.config) {
      ctx.config = path.resolve(workdir, o.config);
    } else {
      ctx.config = path.join(out, "kojo.yaml");
      fs.writeFileSync(ctx.config, defaultConfig(o, o.recordings ? path.resolve(workdir, o.recordings) : ""));
    }
    if (o.apiKey) core.setSecret(o.apiKey);
  }

  const results = [];
  for (const name of chosen.names) {
    results.push(await checkSkill({ exec, core }, o, ctx, name));
  }

  const server = env.GITHUB_SERVER_URL || "https://github.com";
  const meta = {
    why: chosen.why,
    workdirLabel: prefix || ".",
    runURL: env.GITHUB_REPOSITORY && env.GITHUB_RUN_ID ? `${server}/${env.GITHUB_REPOSITORY}/actions/runs/${env.GITHUB_RUN_ID}` : "",
    sha: (context.payload.pull_request && context.payload.pull_request.head && context.payload.pull_request.head.sha) || env.GITHUB_SHA || "",
  };
  const report = render(results, meta);
  const reportFile = path.join(out, "report.md");
  const resultsFile = path.join(out, "results.json");
  fs.writeFileSync(reportFile, report);
  fs.writeFileSync(resultsFile, JSON.stringify({ skills: results }, null, 2) + "\n");
  await core.summary.addRaw(report).write();

  if (o.comment && context.payload.pull_request) {
    const marker = `${MARKER}:${meta.workdirLabel} -->`;
    try {
      const url = await upsertComment({ github, context, core }, fitComment(results, meta), marker, results.length > 0);
      if (url) core.info(`Report: ${url}`);
    } catch (err) {
      // A pull request from a fork gets a read-only token.
      core.warning(`Could not comment on the pull request (${err.message}). The report is in the job summary.`);
    }
  }

  const passed = results.every((r) => r.passed);
  core.setOutput("passed", String(passed));
  core.setOutput("skills", results.map((r) => r.name).join(" "));
  core.setOutput("report", reportFile);
  core.setOutput("results", resultsFile);
  if (!passed) {
    const bad = results.filter((r) => !r.passed).map((r) => r.name);
    core.setFailed(`skills that did not pass: ${bad.join(", ")}`);
  }
}

module.exports = { main, readOptions, defaultConfig, changedSkills, render, fitComment, upsertComment, fence, code, MARKER };
