---
layout: ../../../layouts/DocsLayout.astro
title: Grok Build
description: "Run a skill on xAI's Grok Build CLI: the credential, the engine entry, the commands and flags kōjō uses, what it turns off, plugins, and how its cost is counted."
---

# Grok Build

[Grok Build](https://docs.x.ai/) is xAI's coding agent. Set it up as the engine `grok` of the [`settings/agents`](/docs/manage/objects/#settingsagents) object. [Coding-agent CLIs](/docs/agents/) explains what a run does for every CLI; this page is what is specific to Grok.

<figure class="art">
  <img class="only-light" src="/illustrations/agents-light.webp" alt="A rack on the wall holds four different tool heads. A sealed glass booth holds a bench with a robot arm; the one tool head mounted on the arm is orange, and one cable leaves the booth through a hatch." width="1584" height="672" />
  <img class="only-dark" src="/illustrations/agents-dark.webp" alt="A rack on the wall holds four different tool heads. A sealed glass booth holds a bench with a robot arm; the one tool head mounted on the arm is orange, and one cable leaves the booth through a hatch." width="1584" height="672" />
  <figcaption>One of four engines on the arm: the booth, the cable and the checks around it are kōjō's.</figcaption>
</figure>

## Set it up

The key is a named credential. kōjō sets it in `Authorization: Bearer` on `api.x.ai` (or on `base_url`'s host), where Grok reads it as `XAI_API_KEY`.

```yaml
# kojo.yaml
credentials:
  xai:
    value: ${XAI_API_KEY}
    hosts: [api.x.ai]
```

```yaml
# settings/agents
skills:
  fix-bug: grok
engines:
  grok:
    credential: xai
    model: grok-4.7
    version: <replace with the release to install>
    price: {input_per_mtok: 2, output_per_mtok: 6, cached_input_per_mtok: 0.5}
```

Replace the `version` value with the Grok Build release you want installed (xAI's release list); the placeholder in the example is refused by validation. `version` may be left out when the image already holds the CLI. `base_url` is passed as `GROK_XAI_API_BASE_URL`.

## Install

`curl -fsSL https://x.ai/cli/install.sh | bash -s <version>`, as a step called `agent install` with `x.ai` and `storage.googleapis.com` allowed for that step. Without a `version` and without the CLI in the image, the skill fails. See [Install the CLI in the image](/docs/agents/#install-the-cli-in-the-image).

## How kōjō runs it

```sh
grok --prompt-file <prompt file> --output-format streaming-json --yolo -m <model> \
  --no-auto-update --rules "<system text>" [--max-turns N] \
  [--deny Bash --deny Edit --deny Write --disallowed-tools … --no-subagents] \
  --disable-web-search [--trust] [--plugin-dir=<dir> …] <args>
```

- **System text.** `--rules` takes it in the command line, so it is limited to 120 KiB and may not hold a NUL byte; otherwise the run fails with that reason.
- **Environment.** `GROK_HOME` points at `config` in the agent's home, whose `config.toml` names one MCP server, `kojo` ([the bridge](/docs/agents/#the-bridge)). Telemetry, trace upload, feedback, auto-update and managed MCP servers are turned off. Unless `repository_plugins` is on, `GROK_CLAUDE_*_ENABLED` and `GROK_CURSOR_*_ENABLED` are `0` for agents, rules, skills, MCP servers and hooks, so Grok does not read another tool's configuration from the repository.
- **Narrowed skills.** Without `exec`, the shell tool is denied; without both editing tools, `Edit` and `Write` are, and subagents are turned off so they cannot hand the tool back.
- **Web.** `--disable-web-search` unless the engine's `web` is on.
- **Repository configuration.** Grok reads `.grok`, `.mcp.json` and `.cursor/mcp.json` from the workspace; with `repository_plugins` off and one present, the skill runs on kōjō's agent. With it on, kōjō passes `--trust`.

## Cost

Grok reports usage for each model response and a total cost. kōjō prices each response with the engine's `price`: the input tokens and the tokens written to xAI's cache at `input_per_mtok`, the tokens read from the cache at `cached_input_per_mtok` (nothing without that rate), the output tokens at `output_per_mtok`. It records the reported cost beside its own figure and decides nothing from it. `--max-turns` is a backstop.

## Plugins

Plugins are fetched at their pinned commit and passed as `--plugin-dir=<dir>`.

## See also

[Coding-agent CLIs](/docs/agents/), [External MCP servers](/docs/mcp-servers/), [Security](/docs/security/#coding-agent-clis-and-mcp-servers).
