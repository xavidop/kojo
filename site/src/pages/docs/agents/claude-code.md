---
layout: ../../../layouts/DocsLayout.astro
title: Claude Code
description: "Run a skill on Claude Code: the credential, the engine entry, the commands and flags kōjō uses, what it turns off, how its cost is counted, plugins, and when a skill falls back to kōjō's own agent."
---

# Claude Code

[Claude Code](https://code.claude.com/) is Anthropic's coding agent. Set it up as the engine `claude-code` of the [`settings/agents`](/docs/manage/objects/#settingsagents) object. This page is about what is specific to it; [Coding-agent CLIs](/docs/agents/) explains what a run does for every CLI.

<figure class="art">
  <img class="only-light" src="/illustrations/agents-light.webp" alt="A rack on the wall holds four different tool heads. A sealed glass booth holds a bench with a robot arm; the one tool head mounted on the arm is orange, and one cable leaves the booth through a hatch." width="1584" height="672" />
  <img class="only-dark" src="/illustrations/agents-dark.webp" alt="A rack on the wall holds four different tool heads. A sealed glass booth holds a bench with a robot arm; the one tool head mounted on the arm is orange, and one cable leaves the booth through a hatch." width="1584" height="672" />
  <figcaption>One of four engines on the arm: the booth, the cable and the checks around it are kōjō's.</figcaption>
</figure>

## Set it up

The key is a named credential in `kojo.yaml`. Its `header` and `format` are not used for an engine: kōjō sets the key in the header Claude Code sends, `x-api-key`, on `api.anthropic.com` (or on `base_url`'s host).

```yaml
# kojo.yaml
credentials:
  anthropic:
    value: ${ANTHROPIC_API_KEY}
```

```yaml
# settings/agents
default: kojo
skills:
  fix-bug: claude-code
engines:
  claude-code:
    credential: anthropic
    model: claude-opus-5-5
    version: 2.1.332
    price: {input_per_mtok: 4, output_per_mtok: 20}
    timeout: 30m
```

`base_url` replaces the API host, for a gateway such as hikyaku; the credential then goes to that host and Claude Code gets it as `ANTHROPIC_BASE_URL`.

## Install

When the sandbox has no `claude`, or the engine's `version` differs from the one found, kōjō runs `npm i -g @anthropic-ai/claude-code@<version>` as a step called `agent install`. During that step the sandbox's policy also allows `registry.npmjs.org`, and only then. The image's user must be able to install global npm packages, which the toolchain image's `agent` user can. Without a `version` and without the CLI in the image, the skill fails. To skip the install, put the CLI in a kit image (see [Install the CLI in the image](/docs/agents/#install-the-cli-in-the-image)).

## How kōjō runs it

```sh
claude -p --output-format stream-json --verbose --permission-mode bypassPermissions \
  --model <model> --append-system-prompt-file <system file> \
  --mcp-config <home>/mcp.json --strict-mcp-config --setting-sources user \
  --disable-slash-commands [--max-turns N] [--max-budget-usd X] \
  [--disallowedTools …] [--plugin-dir <dir> …] <args>
```

The prompt is on stdin. The skill's instructions go in the appended system prompt. The environment points `CLAUDE_CONFIG_DIR` at `config` in the agent's home, turns off telemetry, error reporting, updates, non-essential traffic and auto memory, and carries the key as `ANTHROPIC_API_KEY` set to a placeholder, which kojo-proxy replaces on the way out. kōjō also writes the CLI's onboarding state, so it does not ask for sign-in.

`--strict-mcp-config` and `--setting-sources user` keep Claude Code from reading the repository's `.mcp.json` and project settings; the user settings are kōjō's own, in the agent's home. Its MCP configuration names one server, `kojo`: see [the bridge](/docs/agents/#the-bridge).

## Narrowed skills, web and the model

- A skill without `exec` runs with `Bash` disallowed; a skill without both `write_file` and `edit_file` runs with `Edit`, `Write`, `MultiEdit` and `NotebookEdit` disallowed.
- `WebSearch` and `WebFetch` are disallowed unless the engine's `web` is on.
- Claude Code refuses `bypassPermissions` as root. In a sandbox whose user is root the skill runs on kōjō's agent (reason `Claude Code refuses to run as root`).

## In the replay

<figure>
  <img src="/screenshots/dashboard-replay-agent.webp" alt="A session's replay with a Claude Code run open: its engine, version, model, turns, the cost by kōjō's price and the cost the CLI reported, and under it a call that came through the bridge and a call of the CLI's own." width="2000" height="1265" loading="lazy" />
  <figcaption>A run on Claude Code in a session's replay (demo data). The call of <code>linear__get_issue</code> came through the bridge; <code>mcp__docs-plugin__search</code> is the CLI's own.</figcaption>
</figure>

## Cost

Each assistant message is a turn, priced with the engine's `price` from its `input_tokens` and `output_tokens`. Cache reads and cache creation are not priced: Claude Code reports them apart from `input_tokens`, and kōjō's figure leaves them out, so it is below what the provider bills for a run that uses the cache. Claude Code reports `total_cost_usd` only in its last event; kōjō records it beside its own figure (`reported_cost_usd` on the run's step, "Reported by the CLI" in the replay), shown and not charged: it decides nothing. Compare the two to see how much the cache accounts for. `--max-budget-usd`, set to what is left of the session's budget, and `--max-turns` are backstops: kōjō's own check after each turn is the rule.

## Plugins and repository configuration

Plugins are fetched at their pinned commit and passed as `--plugin-dir`. Claude Code loads the repository's `.claude` directory and `.mcp.json` regardless of kōjō's flags only when `repository_plugins` is on in the repository's own object: then kōjō drops `--strict-mcp-config` and uses `--setting-sources user,project`. With it off and one of those paths present, the skill runs on kōjō's agent (reason `repository agent configuration: <path>`). `CLAUDE.md` files are instructions and do not count. The [overview](/docs/agents/#repository-configuration-and-plugins) has the rules.

## See also

[Coding-agent CLIs](/docs/agents/), [External MCP servers](/docs/mcp-servers/), [`settings/agents`](/docs/manage/objects/#settingsagents), [Security](/docs/security/#coding-agent-clis-and-mcp-servers).
