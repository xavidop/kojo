---
layout: ../../layouts/DocsLayout.astro
title: Coding-agent CLIs
description: "Run a skill's subagent on Claude Code, Codex, Grok Build or agy inside its sandbox: how an engine is chosen and set up, how kōjō runs the CLI, how its calls become steps, cost and limits, what makes a skill fall back to kōjō's own agent, and how plugins work."
---

# Coding-agent CLIs

A skill's subagent normally runs on kōjō's own loop: a model through the [model gateway](/docs/models/), with kōjō's tools. It can run on a coding-agent CLI instead: [Claude Code](/docs/agents/claude-code/), [Codex](/docs/agents/codex/), [Grok Build](/docs/agents/grok/) or [`agy`](/docs/agents/agy/). The CLI runs inside the skill's sandbox, in the workspace, with its own tools and its own model calls. kōjō still prepares the sandbox, reads what the CLI does, enforces the skill's limits, runs the goal critic on the result and publishes it.

<figure class="art">
  <img class="only-light" src="/illustrations/agents-light.webp" alt="A rack on the wall holds four different tool heads. A sealed glass booth holds a bench with a robot arm; the one tool head mounted on the arm is orange, and one cable leaves the booth through a hatch." width="1584" height="672" />
  <img class="only-dark" src="/illustrations/agents-dark.webp" alt="A rack on the wall holds four different tool heads. A sealed glass booth holds a bench with a robot arm; the one tool head mounted on the arm is orange, and one cable leaves the booth through a hatch." width="1584" height="672" />
  <figcaption>The engine is the tool head on the arm. The booth, the cable and the checks around it are kōjō's.</figcaption>
</figure>

An engine is one of `kojo` (kōjō's own agent, the default), `claude-code`, `codex`, `grok` and `agy`. The choice is per skill run, so `fix-bug` can run on Claude Code while `triage` stays on kōjō's agent. Nothing else about a skill changes: its instructions, `goals.yaml`, `kit.yaml`, `max_steps`, tools, limits and critic apply on every engine.

Use a CLI when you want its tools and its own prompting for a skill, or want to compare it with kōjō's agent on your repository's [evals](/docs/evals/). The cost is that a CLI's work is seen by kōjō after the fact, from the CLI's event stream, and that while it runs its API key is usable by any process in the sandbox (see [Security](/docs/security/#coding-agent-clis-and-mcp-servers)).

## Set one up

Two things are needed: a named credential in `kojo.yaml`, and an engine entry in the `settings/agents` object.

```yaml
# kojo.yaml
credentials:
  anthropic:
    value: ${ANTHROPIC_API_KEY}
    hosts: [api.anthropic.com]
```

```yaml
# settings/agents, as a kojo config apply document
version: 1
objects:
  - scope: org
    object: settings/agents
    content:
      skills:
        fix-bug: claude-code
      engines:
        claude-code:
          credential: anthropic
          model: claude-opus-5-5
          version: 2.1.332
          price: {input_per_mtok: 4, output_per_mtok: 20, cached_input_per_mtok: 0.2}
```

- **`credentials`** (in [`kojo.yaml`](/docs/config-reference/#credentials)) holds the key by name, from the environment or a secret. It is never stored in Postgres or shown in the dashboard, and changing it needs a restart. kōjō gives the sandbox a placeholder; [kojo-proxy](/docs/sandboxes/proxy/) puts the key on requests to the engine's API host on the way out. The credential's own `header` and `format` do not apply to an engine: each CLI sends its key in one header, and kōjō sets the key in that one (`x-api-key` for Claude Code, `x-goog-api-key` for `agy`, `Authorization: Bearer` for Codex and Grok). `hosts` lists the only hosts the key may be sent to: the provider's API host, or the host of the engine's `base_url` (with its port when that is not 443). Without it the key goes wherever `settings/agents` points the engine, and `kojo doctor` warns; see [Named credentials](/docs/security/#named-credentials).
- **`settings/agents`** says which engine runs each skill, and how each CLI is set up: model, price, version, timeout, extra hosts, plugins. It is an [admin](/docs/manage/objects/#settingsagents) object. A repository's object overrides the org's. Without it every skill runs on `kojo`.

Each engine needs `credential`, `model` and `price`. The price is required because every turn of a CLI is priced as it arrives, so spend limits are checked during the run (against the tokens kōjō counts: see Cost and limits).

## Choosing the engine

For one skill run the engine is the first of:

1. The request's `engine`: `kojo run --engine`, the `engine` field of the API and MCP run tools, or an [eval](/docs/evals/) run with `--engine`. It needs the operator role.
2. The repository's `skills.<skill>`, then the org's.
3. The repository's `default`, then the org's.
4. `kojo`.

A request that names an engine fails the skill, with the reason, when that engine cannot run it. Without a named engine the skill runs on kōjō's agent instead, so a comparison of engines never runs the wrong one silently. The one exception is a skill with no sandbox: it runs on kōjō's agent whatever the request names.

An untrusted request cannot name an engine: it is refused at intake (`request.reject`, reason `engine_untrusted`).

An [eval](/docs/evals/) on fixtures has no repository, so steps 2 and 3 read the org's object alone. The eval of a draft of a repository's scope reads the repository's object too, engine entries included, so the [activation gate](/docs/evals/#which-engine-runs-a-case) measures a draft on the engine that will run it.

## What a run does

For each attempt of a skill on a CLI, kōjō:

1. **Looks for repository agent configuration** the CLI would load (see below).
2. **Checks the limits** (the skill's, the budgets) as it does before a model call.
3. **Finds the CLI** in the sandbox. If it is missing, or the engine pins another `version`, kōjō installs the pinned one as a step called `agent install`, under a policy that adds only the installer's hosts for that step. If the image lacks the CLI and the engine has no `version`, the skill fails: kōjō has nothing to install. The [toolchain image](/docs/sandboxes/#sandbox-images) ships no CLI, so either pin a version or build a kit image that holds it.
4. **Fetches plugins**, once per sandbox and engine (see below).
5. **Writes the agent's home**, `$HOME/.kojo/agents/<engine>/`, outside the workspace so nothing there reaches the diff. It holds the CLI's configuration, the prompt files and the bridge's pipes. The CLI's configuration directory is removed and made again before every run, so a run starts with kōjō's configuration only, whatever an earlier run in the same sandbox left there. The configuration turns off telemetry, updates and feedback, and names one MCP server, `kojo`.
6. **Applies the run's network policy**: the kit's, plus the engine's API host with the key, the engine's `egress`, and the hosts of the MCP servers the skill uses that run in the sandbox. The key is in the policy only while the run lasts.
7. **Runs the CLI** with one `Exec`, with no prompts and its own sandbox off, because kōjō's sandbox is the boundary. It is bounded by the engine's `timeout` (default 30 minutes, at least 1 minute, and at most what is left of the sandbox's lifetime minus 30 minutes; the timeout counts from after the install, the plugin fetch and the loading of the plugins, which take their time from the sandbox's lifetime). A run that reaches it ends as kōjō's own agent does at its step limit: the CLI is stopped, what it changed so far goes to the goal critic with its last words as the report, the skill does not pass and is not tried again, and the change goes out as a draft at most, whose report names the timeout. A CLI that exits without a result and without having said anything has reported nothing, and the skill fails with that.
8. **Reads the event stream** line by line and turns it into steps.
9. **Stops the CLI, restores the policy** and goes on to the goal critic as for any subagent. When the critic rejects an attempt, the next attempt is a new CLI run whose task carries the critic's feedback. CLI sessions are not resumed.

The prompt is the same text kōjō's agent gets: the skill's instructions, goals and constraints, the rules about outside text, and the task fenced as [untrusted](/docs/security/#how-external-text-reaches-a-model), with the team memory found for the task inlined and, on a retry, the critic's feedback and the last report. Messages people sent to the session reach a CLI when one of its runs starts; ones that arrive during a run reach the next model call kōjō makes.

## The bridge

kōjō is the only MCP client in a run. The CLI's MCP configuration names one server, `kojo`, which is a small script in the agent's home (`relay.sh`). Through it the CLI gets kōjō's tools the skill lists that are not workspace tools (`set_output`, `memory_search`, `memory_save`, the forge tools, and the follow-up tools on a follow-up), `flag_knowledge` where the core offers [flags](/docs/knowledge/#flags), and the listed tools of every [MCP server](/docs/mcp-servers/) the skill may use, as `<server>__<tool>`. The CLI's own tools replace `read_file`, `list_files`, `search`, `write_file`, `edit_file`, `exec` and `git_diff`.

```mermaid
flowchart LR
  subgraph sandbox["The skill's sandbox"]
    cli["Coding-agent CLI"]
    relay["relay.sh<br/>(the CLI's 'kojo' server)"]
    fin["FIFO in"]
    fout["FIFO out"]
    cs["Command MCP servers"]
  end
  subgraph kojo["kōjō"]
    bridge["Bridge: kōjō's tools<br/>and MCP tools"]
    calls["Steps, audit,<br/>gating, dry runs"]
  end
  us["URL MCP servers<br/>(outside the sandbox)"]
  proxy["kojo-proxy"]
  api["Provider API"]
  cli -->|"stdio"| relay
  relay --> fout
  fout -->|"long Exec: cat out"| bridge
  bridge --> calls
  calls -->|"short Execs: cat >> in"| fin
  fin --> relay
  calls --> us
  calls <-->|"FIFOs"| cs
  cli -->|"placeholder key"| proxy
  proxy -->|"real key"| api
```

The drivers differ in what an `Exec` can do (some read stdin fully before starting), so the bridge uses only what every driver has: one long `Exec` whose stdout streams, and short ones. The sandbox's home has two FIFOs, `in` and `out`, and `relay.sh`. kōjō reads `out` with a long `Exec` started before the CLI, and writes each answer to `in` with a short `Exec`. When the run ends kōjō cancels the reader and removes the pipes.

A call through the bridge goes through the same code as a call from kōjō's own model, so it has the same steps, audit entries, metrics, gating and dry-run rules. The calls' limits:

- A run may make 10 bridge calls per step of the skill's `max_steps`, kōjō's tools and MCP tools together. Past that each call is refused with "too many calls" and makes no step.
- A call's arguments to one of kōjō's tools over 256 KiB are refused (an MCP tool's arguments are bounded by the relay's line and the server). The relay's line limit is 4 MiB, and what a request carries besides a call's arguments is bounded at 64 KiB.
- A CLI call's step records its input and output clipped to 4096 bytes.
- A name that is not offered (the workspace tools, tools the skill does not list, MCP tools left out) is answered "tool not found".
- A call to the `kojo` server gets one step, the bridge's.

Plugins' own MCP servers are the CLI's: it starts them inside the sandbox under the run's egress. Their calls show as the CLI's own tool steps, not as `mcp.call` entries.

## What is recorded

<figure>
  <img src="/screenshots/dashboard-replay-agent.webp" alt="A session's replay. The reproduce-bug skill ran on kōjō's agent because Claude Code refuses to run as root; the fix-bug skill ran on claude-code. Its run step is open: version, model, six turns, a cost by kōjō's price and the cost the CLI reported, a note that the CLI asked for a tool that is not offered, and under it the bridged linear get_issue call and the CLI's own call of a plugin's docs search." width="2000" height="1265" loading="lazy" />
  <figcaption>A session's replay with a run on Claude Code open. The call of <code>linear__get_issue</code> came through the bridge; <code>mcp__docs-plugin__search</code> is the CLI's own.</figcaption>
</figure>

- **Steps.** A skill's run on a CLI is an `agent` step named `<engine> run`, with the engine, version and model, the turns, the exit code and the CLI's last words. Each turn is a `model` step named `subagent:<skill>` with its tokens and cost (the replay shows them as input, output and, when the provider read some input from its cache, cached), so the replay, the spend by skill and [limits](/docs/models/#limits-per-skill-and-person) count it as for kōjō's agent; the step keeps the first 4096 bytes of the turn's text. Each tool call of the CLI is a `tool` step named after its tool, or an `exec` step for its shell tool, with input and output clipped to 4096 bytes. A run's report is kept up to 64 KiB.
- **Provenance** within a run is best effort: a tool result of a tool that changes files (the adapter says which) triggers a snapshot while the CLI goes on, so a change made between the result and the snapshot is credited to that step.
- **Audit.** `agent.run` for each run (engine, version, model, skill, turns, cost, outcome) and `agent.fallback` when a skill ran on kōjō's agent instead. See the [audit log](/docs/observability/audit-log/).
- **Metrics.** `kojo_agent_runs_total{engine,outcome}` and `kojo_agent_run_seconds{engine}`. See [metrics](/docs/observability/metrics/).
- **The session page** shows which engine ran each skill, with the reason when a skill fell back.

## Cost and limits

Every turn is priced with the engine's `price` as it arrives, and added to the session's cost and to the skill's, repository's, team's, person's and install's totals. After each turn kōjō checks the per-session budget and the limits, and when one is over, or the turns reach the skill's `max_steps`, it cancels the `Exec` and the driver kills the CLI's process group. A run can go over a limit by the turn that crossed it, as a kōjō subagent's last call can. Claude Code also gets `--max-budget-usd` and `--max-turns`, and Grok `--max-turns`, as backstops.

The CLI's event stream is its standard output, which other processes in the sandbox can write to, so kōjō takes no number or size from it as given. A token count below zero counts as zero. A run's stream may carry 50 turns, tool calls and tool results for each step of the skill's `max_steps`; a run that goes past that is stopped like one that used all its steps.

The CLIs report usage differently, which decides how tight a limit is:

| | Claude Code | Codex | Grok Build | `agy` |
|---|---|---|---|---|
| Usage arrives | each turn | once, when the run ends | each model response | each step |
| A cost the CLI reports | `total_cost_usd`, at the end | none | `total_cost_usd` | none |

kōjō prices each turn at the engine's `price`: input tokens at `input_per_mtok`, output tokens at `output_per_mtok`, and the input tokens the provider read from its cache at `cached_input_per_mtok`. All three rates are required: an object that leaves one out is refused with the rate's name. A CLI sends most of a long run's input again with every turn and the provider reads it from its cache, so the cached rate decides most of a long run's cost. A rate may be 0; the tokens it prices then cost nothing, no budget or limit counts them, and `kojo doctor` warns about the engine. Claude Code also reports the tokens it writes to the cache; kōjō counts them as input, at the input rate, where Anthropic charges 1.25 times that, so its figure for a Claude Code run is somewhat below the bill. A cost the CLI reports is recorded as `reported_cost_usd` on the run's step, shown beside kōjō's for comparison, and decides nothing. The model metrics `kojo_model_tokens_total` and `kojo_model_cost_usd_total` carry the engine's name in their `tier` label for a CLI's turns, and the engine's configured `model` in their `model` label.

Codex reports usage only when a run ends, so a spend limit stops a Codex run only after it. During the run, the engine's `timeout` is the bound: set one.

## When a skill runs on kōjō's agent instead

A CLI does not run in these cases. The skill runs on kōjō's agent, `agent.fallback` is audited, and the reason is on the subagent step and the session page. With a named engine the skill fails with the reason.

| Reason | When |
|---|---|
| `untrusted request` | The request is not trusted. |
| `no sandbox` | The skill's kit needs no sandbox. |
| `engine not configured` | `settings/agents` has no entry for the engine. |
| `credential <name> does not resolve` | `kojo.yaml` has no such credential, or the credential's `hosts` there do not cover the engine's API host. |
| `base_url is not https` | The engine's `base_url` is plain `http://` and kōjō is not in dev mode: the key would travel in clear. |
| `skill tools cannot be narrowed on <engine>` | The skill's `tools` lack `exec`, or lack both `write_file` and `edit_file`, and the CLI cannot turn its own matching tools off. Codex and `agy` cannot. |
| `web tools cannot be turned off on <engine>` | The CLI cannot turn its provider-side web tools off and the engine's `web` is not on for this run. Only `agy` cannot. |
| `the engine's API host <host> is on the forge, which a history eval does not reach` | An [eval from history](/docs/evals/#evals-from-your-own-history) runs with nothing in the sandbox reaching the forge, and the engine's `base_url` is on the forge's host or a subdomain of it. |
| `fork's code in the workspace` | The workspace holds a fork's code (a pull request from a fork): while a run lasts, the engine's key works for any process in the sandbox. |
| `Claude Code refuses to run as root` | The sandbox's user is root. |
| `repository agent configuration: <path>` | The workspace holds configuration the CLI would load and cannot be told to skip, and `repository_plugins` is off. |
| `unverified_tools` | A narrowed Claude Code run's first event listed a built-in tool that kōjō did not name for it, or the run reached a turn or a tool call without having listed its tools. The run is cancelled when that event arrives and the attempt runs on kōjō's agent. A run whose only event is an error result fails with that error instead. The CLI has its prompt from the start, so its first request may already have gone to the provider: kōjō neither prices nor records what a stopped run asked before the stop. |

A skill with `tools` that lack `exec` or the editing tools runs on a CLI that can turn its own matching tools off. Claude Code is given the list of built-in tools it may use (`--tools`) and a deny list (`--disallowedTools`), and Grok `--deny` and `--disallowed-tools`. Codex has no such switch, and `agy`'s deny rules do not cover every tool it has, so on those two the skill runs on kōjō's agent. A shell can still write files on a CLI, as `exec` can on kōjō's agent, and the critic's `no_changes` and `allowed_paths` judge the result. A narrowed skill never runs with repository configuration.

`web: true` on an engine lets the CLI use the web search and fetch tools that run on the provider's servers, outside the egress allowlist. It is off by default and never applies to a history eval or a confidential skill, where a search could leak code or find the fix. An engine that cannot turn web tools off runs a skill only when web is on for that run.

## Repository configuration and plugins

Each CLI can load hooks, plugins, MCP servers and settings from the repository. Whoever can change those can run code with the engine's key usable, so kōjō does not let a CLI load them unless an admin says so.

- **Flags.** Each adapter passes the flags that keep its CLI from loading user and repository settings (see the per-CLI pages).
- **The probe.** Before every run, kōjō looks in the workspace for the paths the CLI would load regardless of those flags (`.claude`, `.mcp.json`, `.codex`, `.grok`, `.cursor/mcp.json`, `.agents` and `.agent`, depending on the CLI). A hit means the skill runs on kōjō's agent. A directory kōjō cannot read counts as a hit.
- **Instruction files** (`CLAUDE.md`, `CLAUDE.local.md`, `Claude.md`, `AGENTS.md`, `Agents.md`, `AGENT.md`, `GEMINI.md`) are not configuration. A CLI reads them as instructions, as it would on a developer's machine, outside kōjō's fence around outside text. Whoever can change them can change the code the CLI already runs.
- **`repository_plugins: true`** in a repository's own `settings/agents` lets the CLI load the repository's configuration: Claude Code `--setting-sources user,project` with `.mcp.json`, Grok `--trust`, `agy` as it does anyway. It is ignored in the org's object, and never applies to an untrusted request, to a workspace cloned from a fork, to a follow-up on a person's pull request, or to a skill whose tools are narrowed. Codex has no repository configuration kōjō turns on, so there `repository_plugins` only lifts the fallback.
- **Plugins** in an engine's entry are `{name, source, ref, path, credential}`: `source` is `github.com/<owner>/<repo>` or an `https://` address, `ref` is a full 40-character commit SHA, `path` is the plugin's directory in it (for Codex, its marketplace's root), and `credential` is optional, for a private repository: the name of a credential in `kojo.yaml`, which kōjō sets on git's fetch to that host as that credential is written, in its own `header` and `format` (by default `Authorization: Bearer <value>`). A host that wants another scheme needs the credential's `header` and `format` set to produce it. kōjō fetches each once per sandbox and engine, with `git fetch --depth 1 <sha>`, into `$HOME/.kojo/agents/<engine>/plugins/<name>`, under a policy that holds that host alone and sets the credential on git's fetch only. Each fetch and the loading commands are bounded at 5 minutes. The CLI then loads them: Claude Code and Grok `--plugin-dir`, Codex `codex plugin marketplace add` and `codex plugin add`, `agy` by a copy into `.gemini/config/plugins/<name>/`. Their hooks and servers run in the sandbox under the run's egress, which includes the engine's `egress`. A credential that kōjō would not set there (one whose `hosts` in `kojo.yaml` leave out the plugin's host, or of a type other than `header` or `basic`) fails the session before any fetch. A plugin that names a credential needs a driver that can add one after the sandbox exists; on `sbx` it cannot (see [sbx](/docs/sandboxes/sbx/)).

## Restarts and cancels

The checkpoint records the running CLI's ID, its sandbox and its skill, and the CLI's environment carries the ID as `KOJO_AGENT_RUN`. After a restart, before any skill of the session runs again, kōjō kills what carries the ID in that sandbox; a session whose skills use several images has several sandboxes, and the skill that runs first after the restart may be in another one. Right after the kill, that sandbox's policy is set back to its skill's, so the engine's host and key do not stay in it until a skill of its image runs again. It keeps the steps recorded so far and runs the attempt again on the workspace as it is; the task of the skill that was interrupted says an interrupted run left changes there. A session cancelled mid-run gets its CLI's process group killed and the run recorded `cancelled`.

If kōjō cannot kill the CLI, restore the sandbox policy or stop an MCP server after a run, the session ends as a transient failure and is retried with the kill first. Nothing is published while a run is still recorded.

## The dashboard

<figure>
  <img src="/screenshots/dashboard-settings-agents.webp" alt="Settings, Agents: a table of the engines in this scope with their model, version, the skills that run on them, the default and doctor's check of each, then the skills assigned to an engine and a form for each coding-agent CLI." width="2000" height="1265" loading="lazy" />
  <figcaption>Settings, Agents.</figcaption>
</figure>

Settings, Agents lists the engines that apply in the org or a repository with the model, version, skills and doctor's check of each, and edits `settings/agents` with a form: the default engine, which skills run elsewhere, each CLI's credential name, model, version, timeout, `base_url`, web, extra hosts, flags and plugins, and `repository_plugins` in a repository. The Run dialog has an Engine field that lists the CLI engines `settings/agents` sets up for the chosen repository ("Default" is what the settings say for each skill), and the evals dialog has one, for fixture runs and for runs on a repository's history, for the operator role, once a CLI is set up. The Skills screen shows the engine and MCP servers of a skill. See [the dashboard](/docs/manage/dashboard/#coding-agent-engines-and-mcp-servers).

`kojo agents` and `GET /api/v1/agents` list the same engines; `kojo doctor` checks each one (see [Security](/docs/security/#what-kojo-doctor-checks)).

## Install the CLI in the image

The published toolchain image ships no CLI, Codex included. Claude Code, Grok Build and `agy` are proprietary and their terms are not kōjō's to accept for others. Pin a `version` and kōjō installs it for each sandbox that lacks it, which costs an install step and needs the installer's hosts for that step. To skip that step, build a kit image from the toolchain image with the CLI in it. The image's user can install global npm packages without root:

```dockerfile
FROM ghcr.io/xavidop/kojo-toolchain:latest
RUN npm install -g @anthropic-ai/claude-code@2.1.332
```

Then name the image in the skill's `kit.yaml`. If the engine's `version` is set and differs from the installed one, kōjō installs the pinned one.

## Per CLI

| | [Claude Code](/docs/agents/claude-code/) | [Codex](/docs/agents/codex/) | [Grok Build](/docs/agents/grok/) | [`agy`](/docs/agents/agy/) |
|---|---|---|---|---|
| Key | `ANTHROPIC_API_KEY`, `x-api-key`, `api.anthropic.com` | `CODEX_API_KEY`, `Authorization: Bearer`, `api.openai.com` | `XAI_API_KEY`, `Authorization: Bearer`, `api.x.ai` | `GEMINI_API_KEY`, `x-goog-api-key`, `generativelanguage.googleapis.com` |
| Install | `npm i -g @anthropic-ai/claude-code@<v>` | `npm i -g @openai/codex@<v>` | `curl -fsSL https://x.ai/cli/install.sh \| bash -s <v>` | the tarball from its update manifest, sha512 checked |
| Narrowed skills | yes | no | yes | no |
| Web tools off | yes | yes | yes | no: `web: true` is required |
| Plugins | `--plugin-dir` | marketplace commands | `--plugin-dir` | copied into its config |
| Usage arrives | per turn | at the end | per response | per step |
