---
layout: ../../../layouts/DocsLayout.astro
title: Codex
description: "Run a skill on OpenAI's Codex CLI: the credential, the engine entry, the commands and flags kōjō uses, why spend limits stop a run only after it, which skills it cannot run, plugins, and how its cost is counted."
---

# Codex

[Codex](https://developers.openai.com/codex/) is OpenAI's coding agent. Set it up as the engine `codex` of the [`settings/agents`](/docs/manage/objects/#settingsagents) object. [Coding-agent CLIs](/docs/agents/) explains what a run does for every CLI; this page is what is specific to Codex.

<figure class="art">
  <img class="only-light" src="/illustrations/agents-light.webp" alt="A rack on the wall holds four different tool heads. A sealed glass booth holds a bench with a robot arm; the one tool head mounted on the arm is orange, and one cable leaves the booth through a hatch." width="1584" height="672" />
  <img class="only-dark" src="/illustrations/agents-dark.webp" alt="A rack on the wall holds four different tool heads. A sealed glass booth holds a bench with a robot arm; the one tool head mounted on the arm is orange, and one cable leaves the booth through a hatch." width="1584" height="672" />
  <figcaption>One of four engines on the arm: the booth, the cable and the checks around it are kōjō's.</figcaption>
</figure>

## Set it up

The key is a named credential. kōjō sets it in `Authorization: Bearer` on `api.openai.com` (or on `base_url`'s host), where Codex sends it as `CODEX_API_KEY`.

```yaml
# kojo.yaml
credentials:
  openai:
    value: ${OPENAI_API_KEY}
    hosts: [api.openai.com]
```

```yaml
# settings/agents
skills:
  write-tests: codex
engines:
  codex:
    credential: openai
    model: gpt-6.2-sol
    version: 0.174.0
    price: {input_per_mtok: 2, output_per_mtok: 10, cached_input_per_mtok: 0.1}
    timeout: 30m
```

Set a `timeout` on a Codex engine: see Cost. `base_url` is passed as `openai_base_url`.

## Install

`npm i -g @openai/codex@<version>`, as a step called `agent install` with `registry.npmjs.org` allowed for that step. Without a `version` and without the CLI in the image, the skill fails. See [Install the CLI in the image](/docs/agents/#install-the-cli-in-the-image).

## How kōjō runs it

```sh
codex exec --json --dangerously-bypass-approvals-and-sandbox --skip-git-repo-check \
  -m <model> -c developer_instructions="<system text>" \
  -c analytics.enabled=false -c check_for_update_on_startup=false \
  -c web_search="disabled" <args> -
```

The prompt is on stdin (`-`). The skill's instructions travel in `developer_instructions` in the command line, written as a TOML string, so the system text is limited to 120 KiB as that string (a quote or a backslash takes two bytes there, a control character six); a larger one fails the run with that reason. `CODEX_HOME` points at `config` in the agent's home, whose `config.toml` names one MCP server, `kojo` ([the bridge](/docs/agents/#the-bridge)). Codex's web search stays on under the bypass flag, so kōjō turns it off with `web_search="disabled"` unless the engine's `web` is on.

kōjō passes no trust setting (no `--trust`). The repository's `.codex` directory still counts as configuration: with `repository_plugins` off and `.codex` present, the skill runs on kōjō's agent. kōjō sets no repository configuration for Codex, so `repository_plugins` on Codex only lifts that fallback.

## Skills Codex cannot run

Codex has no switch that turns off its shell or its editing tools in a container, so a skill whose `tools` lack `exec`, or lack both `write_file` and `edit_file`, does not run on it (reason `skill tools cannot be narrowed on codex`): it runs on kōjō's agent, or fails when the request named `codex`.

## Cost

Codex reports token usage once, when a run ends, as the sum for the run. kōjō prices it then, with the engine's `price`, and Codex reports no cost. Codex's `input_tokens` include the tokens OpenAI read from its cache (`cached_input_tokens`): kōjō takes those out of the input and prices them at `cached_input_per_mtok`. Most of a run's input is read from the cache, so that rate decides most of a run's cost; with a rate of 0 those tokens cost nothing in kōjō's count.

Two consequences of usage arriving at the end:

- A spend limit (the session's budget, the daily budget, a skill's or a repository's limit) stops a Codex run only after it has ended. The engine's `timeout` is the bound during the run.
- `kojo doctor` warns about a Codex engine with no `timeout`.

## Plugins

Plugins are fetched at their pinned commit; `path` is the marketplace's root. Before every run kōjō runs, for each plugin, `codex plugin marketplace add --json <dir>` and then `codex plugin add <name> --marketplace <marketplace>`, with the marketplace's name taken from the first command's answer (it is the name in the marketplace's own manifest). Both commands can be repeated on a sandbox that already has the plugin.

## See also

[Coding-agent CLIs](/docs/agents/), [External MCP servers](/docs/mcp-servers/), [Security](/docs/security/#coding-agent-clis-and-mcp-servers).
