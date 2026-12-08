---
layout: ../../layouts/DocsLayout.astro
title: Overview
description: What kōjō is, what runs where, what is in this version, and where each topic is documented.
---

# kōjō documentation

kōjō (工場, "factory") is a software factory you run yourself. Its agents build features, fix bugs, review pull requests and audit security end to end, when someone asks or on a schedule. It is one Go binary plus Postgres. It runs in your infrastructure, with the model provider you choose.

<figure class="art">
  <img class="only-light" src="/illustrations/overview-light.webp" alt="A small factory with a sawtooth roof; an envelope goes in on a roller track at one side, and a wrapped orange parcel comes out at the other." width="1584" height="672" />
  <img class="only-dark" src="/illustrations/overview-dark.webp" alt="A small factory with a sawtooth roof; an envelope goes in on a roller track at one side, and a wrapped orange parcel comes out at the other." width="1584" height="672" />
  <figcaption>A request goes in, and a change that passed its checks comes out as a pull request.</figcaption>
</figure>

## Start

The [quick start](/docs/quickstart/) goes from nothing to a first session on one of your repositories: install the binary, start kōjō on one machine, connect GitHub, ask for a piece of work and read the draft pull request. [Install](/docs/install/) is the full reference, with Kubernetes, GitLab, Forgejo and Slack.

To look at kōjō without an account or a model key, run the [local development stack](/docs/development/local-stacks/): a throwaway forge with a demo repository, and recorded model answers.

## What it does

1. A request arrives: a mention of the bot on an issue or pull request, a Slack message, `kojo run`, an MCP client, or a schedule.
2. kōjō decides whether the author may trigger work and whether that work may change code.
3. A session is queued in Postgres. A worker claims it and runs the orchestrator.
4. The orchestrator delegates to skills. Each skill runs as a subagent with its own tools, against a sandbox that holds a clone of the repository.
5. A goal critic checks each result against the skill's `goals.yaml`: commands that must pass, limits on the diff, and a rubric. A result that falls short goes back with the reasons.
6. If the work changed code, the merge policy decides how to publish it. The default is a draft pull request.

[Concepts](/docs/concepts/) describes each step, the session states and the limits that apply.

<figure>
  <img src="/screenshots/dashboard-session.webp" alt="A session page in the dashboard: status, outcome, cost and duration at the top, then the summary, the critic report with its checks, and the request." />
  <figcaption>One session in the <a href="/docs/manage/dashboard/">dashboard</a>: what was asked, what the critic checked, what it cost and the pull request it opened. The screenshot comes from the demo data of <code>go run ./test/dashdev</code>.</figcaption>
</figure>

## What makes it different

| Property | How |
|---|---|
| It runs in your infrastructure | One binary, `kojo`, is the server, the egress proxy and the CLI. State is in Postgres. See [Deploy](/docs/deploy/). |
| Any model | Skills name a tier, not a model. You map the tiers (`fast` and `strong` are required) to models of Anthropic, OpenAI, Google AI, OpenRouter or Ollama, or to an OpenAI-compatible gateway. See [Models](/docs/models/). |
| Credentials stay out of the sandbox | The core holds the tokens and never runs repository code. Sandboxes run the code, see placeholders, and reach the network only through a proxy with an allowlist. The proxy sets a forge credential only on requests that read. See [Security](/docs/security/). |
| "Done" is code | A skill is three files in `.factory/skills/<name>/`: instructions, acceptance criteria and sandbox requirements. See [Skills](/docs/skills/). |
| Draft pull requests by default | Asking a human or merging low-risk changes are modes you opt into. See [Merge policy](/docs/merge-policy/). |
| Sessions can be replayed and are costed | Model turns, tool calls, sandbox commands and critic verdicts are stored as steps, with tokens and cost. See [Observability](/docs/observability/). |
| Changes without a redeploy | Models, budgets, policies, repositories, roles, schedules and skills are versioned config with rollback. See [Managing kōjō](/docs/manage/). |

## Where things are

**Start**

- [Quick start](/docs/quickstart/): from nothing to a first session on your repository.
- [Install](/docs/install/): Compose on one VM, Helm, or the binary, then the first run.
- [Concepts](/docs/concepts/): requests, sessions, the orchestrator, subagents, the goal critic, the trust boundary.

**Skills**

- [Skills](/docs/skills/): the `.factory/` layout and how skills resolve; the files [`SKILL.md`](/docs/skills/skill-md/), [`goals.yaml`](/docs/skills/goals/) and [`kit.yaml`](/docs/skills/kit/); [reference repositories](/docs/skills/reference-repositories/) and a [worked example](/docs/skills/example/).
- [Built-in skills](/docs/built-in-skills/): the fourteen skills in the binary, for [changing code](/docs/built-in-skills/changing-code/), [reviews and audits](/docs/built-in-skills/reviews-and-audits/) and [scheduled upkeep](/docs/built-in-skills/scheduled-upkeep/).
- [Schedules](/docs/schedules/): `schedules.yaml`, the cron syntax, schedules proposed in words.
- [Evals](/docs/evals/): `kojo eval`, fixtures, evals from your own history, the activation gate.

**Configure**

- [kojo.yaml reference](/docs/config-reference/): every key of the deployment config, generated from the Go structs.
- [Models](/docs/models/): tiers, providers, budgets, prices, the replay provider.
- [Sandboxes](/docs/sandboxes/): choosing a driver by where sandboxes run: [sbx](/docs/sandboxes/sbx/) on one machine, [k8s](/docs/sandboxes/k8s/) on Kubernetes, [e2b](/docs/sandboxes/e2b/) at a sandbox service, [docker and fake](/docs/sandboxes/docker/) for development; and [kojo-proxy](/docs/sandboxes/proxy/), egress allowlists and credential injection.
- [Surfaces](/docs/surfaces/): code platforms ([GitHub](/docs/surfaces/github/), [GitLab](/docs/surfaces/gitlab/), [Forgejo](/docs/surfaces/forgejo/)), chat platforms ([Slack](/docs/surfaces/slack/), [Mattermost](/docs/surfaces/mattermost/), [Discord](/docs/surfaces/discord/), [Microsoft Teams](/docs/surfaces/teams/)), issue trackers ([Linear](/docs/surfaces/linear/), [Jira](/docs/surfaces/jira/), [Asana](/docs/surfaces/asana/)), error tracking ([Sentry](/docs/surfaces/sentry/), [Datadog](/docs/surfaces/datadog/)) and tools (the CLI, MCP), and [who may trigger what](/docs/surfaces/triggers/).
- [Merge policy](/docs/merge-policy/): the modes, the risk score, auto-merge, approvals.
- [Products in several repositories](/docs/multi-repo/): linked repositories, changed together, one pull request each.
- [Campaigns](/docs/campaigns/): one task across many repositories, a session each, at a bounded pace and cost, with a pilot first.
- [Managing kōjō](/docs/manage/): what changes after the first deployment, roles, revisions and rollback. Then one page per tool: the [dashboard](/docs/manage/dashboard/) with screenshots, the [CLI](/docs/manage/cli/), [git](/docs/manage/git/), [MCP](/docs/manage/mcp/), the [HTTP API](/docs/manage/api/), and the [config objects](/docs/manage/objects/) key by key.

**Operate**

- [Deploy](/docs/deploy/): a [single VM with Compose](/docs/deploy/compose/) or [Kubernetes with Helm](/docs/deploy/helm/); several replicas, upgrades, secrets.
- [CLI reference](/docs/cli/): every command and flag.
- [Observability](/docs/observability/): traces, logs, session replay, cost; with [metrics](/docs/observability/metrics/) and the [audit log](/docs/observability/audit-log/).
- [Security](/docs/security/): the model, its caveats, what `kojo doctor` checks.

**Project**

- [Development](/docs/development/): building, the repository, releases; with the [local stacks](/docs/development/local-stacks/) and [testing](/docs/development/testing/).
- [Contributing](/docs/contributing/): how to propose a change.

## Schemas and machine-readable docs

The JSON Schemas of the files kōjō reads are published with this site. `kojo schema` prints the same documents.

| Schema | Describes |
|---|---|
| [kojo.schema.json](/schema/kojo.schema.json) | `kojo.yaml`, the deployment config |
| [skill.schema.json](/schema/skill.schema.json) | The front matter of a `SKILL.md` |
| [goals.schema.json](/schema/goals.schema.json) | `goals.yaml` |
| [kit.schema.json](/schema/kit.schema.json) | `kit.yaml` |
| [factory.schema.json](/schema/factory.schema.json) | `.factory/factory.yaml` |
| [schedules.schema.json](/schema/schedules.schema.json) | `.factory/schedules.yaml` |
| [config-export.schema.json](/schema/config-export.schema.json) | The file `kojo config export` writes |

For coding agents, [llms.txt](/llms.txt) is an index of these pages and [llms-full.txt](/llms-full.txt) is all of them in one Markdown file.
