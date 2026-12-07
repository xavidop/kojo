---
layout: ../../../layouts/DocsLayout.astro
title: agy
description: "Run a skill on agy, Google's Antigravity CLI: the credential, the engine entry, the commands kōjō uses, why web must be on, the install and its pinning limit, plugins, and how its cost is counted."
---

# agy

`agy` is Google's Antigravity CLI, which runs Gemini models. Set it up as the engine `agy` of the [`settings/agents`](/docs/manage/objects/#settingsagents) object. [Coding-agent CLIs](/docs/agents/) explains what a run does for every CLI; this page is what is specific to `agy`.

<figure class="art">
  <img class="only-light" src="/illustrations/agents-light.webp" alt="A rack on the wall holds four different tool heads. A sealed glass booth holds a bench with a robot arm; the one tool head mounted on the arm is orange, and one cable leaves the booth through a hatch." width="1584" height="672" />
  <img class="only-dark" src="/illustrations/agents-dark.webp" alt="A rack on the wall holds four different tool heads. A sealed glass booth holds a bench with a robot arm; the one tool head mounted on the arm is orange, and one cable leaves the booth through a hatch." width="1584" height="672" />
  <figcaption>One of four engines on the arm: the booth, the cable and the checks around it are kōjō's.</figcaption>
</figure>

## Set it up

The key is a Gemini API key as a named credential. kōjō sets it in `x-goog-api-key` on `generativelanguage.googleapis.com` (or on `base_url`'s host), where `agy` reads it as `GEMINI_API_KEY`. kōjō's settings for `agy` select the Gemini API as its model provider, so no sign-in is needed.

```yaml
# kojo.yaml
credentials:
  gemini:
    value: ${GEMINI_API_KEY}
    hosts: [generativelanguage.googleapis.com]
```

```yaml
# settings/agents
skills:
  fix-bug: agy
engines:
  agy:
    credential: gemini
    model: gemini-3.8-flash-medium
    version: <the version the update manifest serves>
    price: {input_per_mtok: 0.75, output_per_mtok: 3.75, cached_input_per_mtok: 0.075}
    web: true
```

Replace the `version` value with the one the update manifest serves now (the `version` field of its `linux_amd64.json` or `linux_arm64.json`); the placeholder is refused by validation. `version` may be left out when the image already holds `agy`, but `kojo doctor` then warns. `model` is a name `agy models` lists. `base_url` is passed as `GOOGLE_GEMINI_BASE_URL`, and is the address without `/v1beta`.

## Web must be on

`agy`'s `search_web` tool cannot be turned off by any setting kōjō found, and it is not under the sandbox's egress allowlist. So `agy` runs a skill only when the engine has `web: true` and the run may use it; otherwise the skill runs on kōjō's agent (reason `web tools cannot be turned off on agy`), or fails when the request named `agy`. `web` never applies to a history eval or a confidential skill, so those never run on `agy`.

## Install

kōjō reads `agy`'s update manifest for the platform (`linux_amd64.json` or `linux_arm64.json`), checks that the manifest's version is the pinned one and its download is on `storage.googleapis.com`, downloads over https, checks the sha512, and installs the binary as `$HOME/.local/bin/agy`. The step is called `agent install`, and the update manifest's host and `storage.googleapis.com` are allowed for it. The manifest names the newest build only, so pinning an older version fails with "the updater serves another version than the one pinned". The checksum comes from the same host as the tarball: it catches a corrupt download, not a compromised manifest. Without a `version` and without the CLI in the image, the skill fails; `kojo doctor` warns about an `agy` engine with no `version`.

## How kōjō runs it

`agy` has no system-prompt option, so kōjō writes the system text to a file and runs a short shell command that joins it and the prompt file into the one argument `-p` takes:

```sh
agy -p "<system text and prompt>" --output-format stream-json \
  --dangerously-skip-permissions --model <model> <args>
```

The prompt is one command-line element, so the system text and the prompt together are limited to 120 KiB; a larger one fails the attempt with that reason. `HOME` is pointed at the agent's home, since `agy` has no configuration variable; its settings (`.gemini/antigravity-cli/settings.json`) hold `modelProvider: gemini`, and `.gemini/config/mcp_config.json` names one MCP server, `kojo` ([the bridge](/docs/agents/#the-bridge)). Updates are turned off.

- **No turn or budget flag.** `agy` has none, so `max_steps` and the budgets are enforced by kōjō alone, after each step.
- **MCP calls.** `agy` calls a server's tool through a tool of its own, `call_mcp_tool`, which names the server and the tool. kōjō reads them from the call, so a call to the `kojo` server is the bridge's one step, as on the other CLIs.

## Skills agy cannot run

`agy` has deny rules for commands and for writing files, and they do not cover every tool it has: on `agy` 1.5.25 a workflow's script ran a command with both rules set. So a skill whose `tools` lack `exec`, or lack both `write_file` and `edit_file`, does not run on `agy` (reason `skill tools cannot be narrowed on agy`): it runs on kōjō's agent, or fails when the request named `agy`. kōjō writes neither rule.

## Cost

`agy` reports token usage with each step and no cost. kōjō prices each step with the engine's `price`. `agy` reports the tokens Google read from its cache apart from the input tokens; kōjō prices them at `cached_input_per_mtok`, and at nothing without that rate.

## Plugins and repository configuration

Plugins are fetched at their pinned commit and copied into `.gemini/config/plugins/<name>/` in the agent's home. `agy` reads `.agents/` (`mcp_config.json`, `hooks.json`, `plugins/`, rules and skills) and `.agent/` from the workspace and its parents up to the repository root, and has no switch to turn that off. With `repository_plugins` off and one of those present, the skill runs on kōjō's agent (reason `repository agent configuration: <path>`). A root `AGENTS.md` or `GEMINI.md` is an instruction file and does not count.

## See also

[Coding-agent CLIs](/docs/agents/), [External MCP servers](/docs/mcp-servers/), [Security](/docs/security/#coding-agent-clis-and-mcp-servers).
