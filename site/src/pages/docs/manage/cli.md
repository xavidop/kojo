---
layout: ../../../layouts/DocsLayout.astro
title: Manage with the CLI
description: "Run kōjō day to day from a terminal. Point the CLI at the server, start and follow sessions, list and validate skills, run evals, and export and apply the whole runtime config from CI."
---

# Manage with the CLI

The `kojo` binary that runs the server is also its client. Use it for work that belongs in a terminal or a pipeline: starting and following sessions, checking skill files before a push, and keeping the runtime config in a file. Every flag of every command is in the [CLI reference](/docs/cli/); this page is the working subset.

## Point the CLI at the server

The client commands talk to a running server over the [HTTP API](/docs/manage/api/). They need its URL and an API token:

```sh
export KOJO_SERVER=https://kojo.example.com
export KOJO_TOKEN=...   # a token from server.auth.tokens in kojo.yaml
```

`--server` and `--token` do the same per command. A token carries one [role](/docs/manage/#roles), and a command fails with 403 when the role is too low: starting a session needs `operator`, exporting and applying the config needs `admin`.

## Sessions

Start a piece of work and follow it until it ends:

```sh
kojo run --repo github/acme/api --skill build-feature --issue 415
kojo run --repo github/acme/api --issue 412 "fix this"
kojo run --repo github/acme/api --pr 418 --skill review-pr
kojo run --repo github/acme/api --skill security-audit --dry-run "audit the auth package"
kojo run --repo github/acme/api --plan --issue 416 "add CSV export"
```

Without `--skill` the orchestrator chooses the skill. `--dry-run` does the work but pushes and posts nothing, and prints the diff. `--plan` has the session write a [plan](/docs/plan-first/) and wait for the go-ahead before it changes code; the command prints the plan and stops there. `--engine kojo|claude-code|codex|grok|agy` runs every skill of the session on that engine instead of the one `settings/agents` names for it; the operator role can set it, and a name that is none of these is a usage error. `--detach` prints the session ID and returns.

Look at sessions afterwards:

```sh
kojo sessions list --repo github/acme/api --status failed
kojo sessions show <session>
kojo sessions logs <session> --follow
kojo sessions message <session> use the v2 client, not v1
kojo sessions cancel <session>
kojo sessions approve <session>
kojo sessions decline <session>
```

`kojo sessions message` corrects a session at work without cancelling it: its next model step reads the message as guidance. See [Talking to a session at work](/docs/surfaces/triggers/#talking-to-a-session-at-work). `kojo sessions approve` and `decline` answer the plan a session waits on; a message to it asks for a revised plan.

`kojo sessions report <session>` prints a link to the session's [shareable report](/docs/observability/reports/), a read-only page for people without a dashboard account; `--html report.html` writes the page to a file instead.

`kojo sessions logs` prints the same replay the dashboard shows: orchestrator turns, subagents, tool calls, sandbox commands and the goal critic's verdicts.

## Campaigns

A [campaign](/docs/campaigns/) runs one task in many repositories. `create` prints the repositories, the ones it skipped and the most it can cost, and asks before anything runs:

```sh
kojo campaigns create --title "Logger v3" --task "Move from logger v2 to v3." --match 'github/acme/svc-*'
kojo campaigns show <campaign>
kojo campaigns continue <campaign>
kojo campaigns retry <campaign>
kojo campaigns cancel <campaign>
```

A campaign with a pilot pauses after its first repositories; look at their pull requests, then `continue`.

## Knowledge

Sessions flag knowledge they found missing, wrong or outdated, and a curator proposes changes to team memory; a person approves them in the dashboard ([Knowledge kept current](/docs/knowledge/)). The CLI reads both and starts a pass:

```sh
kojo knowledge flags --status open --skill fix-bug
kojo knowledge proposals --open
kojo knowledge proposals <proposal>
kojo knowledge curate --scope repo:github/acme/api
```

- `flags` lists flags, newest first: time, status, what the flag is about, its kind, the repository and skill of the session that raised it, its subject and the first 80 characters of what it says. `--scope` (`org` or `repo:<forge/owner/name>`), `--repo`, `--skill`, `--status` (`open`, `used`, `dismissed`, `expired`), `--about` and `--limit` (default 100, at most 500) narrow it.
- `proposals` lists the curator's proposals. With an ID it shows that proposal: its operations with the decision on each (with what each names, the curator's own text and topic when a person edited them, the evidence it cites, the memories it wrote, and where the memories it replaces came from), and, for a repository that keeps its memory in git, its pull request (or that it is not opened yet, with its branch) and who is approving it now. `--scope` and `--open` (only proposals that are not final) narrow the list.
- `curate` starts a pass over one scope (`--scope`, default `org`) and prints the proposal's ID, its session, the session's address and the proposal's page in the dashboard. It needs the `operator` role. The proposal waits for a person.

Text a session or a memory wrote is cleaned before it is printed: escape sequences are dropped and any other control or format character becomes a space. In the lists it is one line, cut to 80 characters for a flag's text or a proposal's summary. `proposals <id>` prints each operation's whole text, one cleaned line per non-empty line of the original, indented under the operation, with what the operation touches (memories, flag, file, skill or server) and its reason; when a person edited the text before approving it, the curator's own text follows as "Curator's text". `--json` prints the server's answer as it came. There is no command to approve or reject a proposal: that is for a person signed in to the dashboard, and an API token is refused.

## Limits

`kojo limits` prints every [limit](/docs/models/#limits-per-team-and-repository) and what counts against it now: the install's spend in the last 24 hours and this month, then one table each for teams, repositories, skills, people and triggers. A cell reads `$1.50 of $4.00` (spent, then the limit) or `1 of 2` (running, then the cap). People are listed to the `operator` role and up; a viewer sees `people: hidden`. `--json` prints the server's answer as it came.

```sh
kojo limits
kojo limits --json
```

`set` changes one entry and `unset` removes limits from it. Only the flags given change. A skill has no `--max-running` (a session's skill is often not known until the orchestrator delegates) and a trigger has only `--max-running`:

```sh
kojo limits set team platform --per-day 50 --max-running 3
kojo limits set repo github/acme/api --per-month 300
kojo limits set skill fix-bug --per-day 20 --per-month 300
kojo limits set person default --per-day 10 --max-running 2
kojo limits set person alice@example.com --per-day 25
kojo limits set trigger eval --max-running 2
kojo limits set install --per-month 3000

kojo limits unset skill fix-bug --per-day
kojo limits unset person alice@example.com
kojo limits unset install --per-month
```

A person is an email or `<surface>:<id>` (`github:alice`, `token:ci-nightly`), or `default` for everyone without an entry of their own. A person's entry replaces the default as a whole, so `kojo limits set person bob@example.com` with no flag exempts Bob from it, and the command says so. `unset` with no flag removes the whole entry.

Teams, repositories, skills, people and triggers are `settings/limits`, which needs the `admin` role. `install` is the daily and monthly budget of `settings/models`, which an `operator` can change; `unset install` never removes `per_session_usd`.

The command reads the object, changes the entry and writes it back naming the revision it read. When someone changed the object in between, nothing is written and the command fails with `settings/limits changed since it was read: run the command again`.

## Skills

```sh
kojo skills list --repo github/acme/api
kojo skills validate .factory/skills
```

`kojo skills list` shows what a repository resolves to and the layer each skill comes from: the repository, the org, or built in. `kojo skills validate` checks skill directories without a server, so it fits a pre-commit hook or a CI job on the repository that holds them.

Run a skill against its eval fixtures and fail the job below a pass rate:

```sh
kojo eval fix-bug --min-pass-rate 0.8
```

`--engine` takes the same names (it needs the operator role, which starting an eval alone does not) and runs every case's skill on that engine, with `--local`, against a server and with `--history`.

See [Evals](/docs/evals/).

## Config as code

`kojo config export` writes every active runtime config object as one YAML document, and `kojo config apply` loads such a document. Together they keep the runtime config in a repository: export it once, review changes as pull requests, apply from CI.

```mermaid
flowchart LR
    S["Running kōjō"] -- "kojo config export" --> F["kojo-config.yaml in a repository"]
    F -- "pull request and review" --> M["Merged"]
    M -- "kojo config apply, from CI" --> S
```

### Export

`kojo config export` writes every active object of every scope as one YAML document. It holds no secrets.

```sh
kojo config export -o kojo-config.yaml
```

| Flag | Meaning |
|---|---|
| `-o`, `--output` | Write to this file instead of standard output |
| `--factory` | Write one scope as `.factory/` files into this directory instead of one document. See [Moving a scope to git](/docs/manage/git/#moving-a-scope-to-git). |
| `--scope` | With `--factory`: `org` or `repo:<forge/owner/name>`. With `--pr`: `repo:<forge/owner/name>` |
| `--force` | With `--factory`: replace files whose content differs |
| `--pr` | With `--scope repo:<forge/owner/name>`: kōjō opens a pull request on the repository that creates its `.factory/factory.yaml` and `.factory/schedules.yaml`, and nothing is written here. See [Moving from the dashboard](/docs/manage/git/#moving-from-the-dashboard). |

The document has a `version` (always `1`) and a list of `objects`, each with `scope`, `object` and `content`. Its schema is [config-export.schema.json](/schema/config-export.schema.json).

```yaml
version: 1
objects:
  - scope: org
    object: settings/activation
    content:
      require_eval: true
      min_eval_pass_rate: 0.7
      require_second_reviewer: false
  - scope: org
    object: settings/skills_source
    content:
      org: dashboard
      repo: git
```

### Apply

`kojo config apply` loads such a document.

```sh
kojo config apply -i kojo-config.yaml --dry-run
kojo config apply -i kojo-config.yaml
```

| Flag | Meaning |
|---|---|
| `-i`, `--input` | The document to apply. `-` reads standard input. Required. |
| `--dry-run` | Show what would change without writing |

- Every object in the document is validated before anything is written. If one is invalid, nothing is applied.
- An object that equals the active revision is left alone, so applying from CI is idempotent.
- An object that differs becomes a new active revision with the message `kojo config apply`.
- Objects that the document does not list are not touched. Apply never deletes.
- Each listed object replaces the active one as a whole.
- The guards of the API apply: enabling a repository needs a protected default branch, and the `rbac` object must keep an admin.
- A repository's merge policy or schedules that its default branch keeps in `.factory/` becomes a pull request on the repository, not a revision, unless it equals the active revision: then it is left alone like any other object, and kōjō's open pull request keeps its changes. Apply prints one line per pull request (`opened`, `updated` or `unchanged`, the object, the number and its link; with `--dry-run`, what it would do). The revisions are written first: when opening a pull request then fails, they stay, and applying again is idempotent.

Both commands talk to a running server (`--server` or `KOJO_SERVER`) and need a token with the `admin` role (`--token` or `KOJO_TOKEN`).

### Validate kojo.yaml

`kojo config validate` checks the boot config, `kojo.yaml`, and nothing else: it expands `${VAR}` references, applies defaults and reports every problem. It does not contact a server. To check a runtime config document, use `kojo config apply --dry-run`.

## Engines and MCP servers

```sh
kojo agents
kojo agents --repo github/acme/api
kojo mcp servers --scope repo:github/acme/api
kojo mcp logins
kojo mcp logout tracker --scope org
```

`kojo agents` lists the coding-agent engines that apply: `kojo` (kōjō's own agent) and each CLI in `settings/agents`, with the model, the skills that run on it, whether it is the default, and doctor's verdict. It needs the `operator` role and exits 0 whatever doctor says of an engine. `--repo` adds the repository's own settings to the org's. A verdict is kept for 60 seconds on the server. `--json` prints the server's answer as it came.

`kojo mcp servers` lists the servers of `settings/mcp` that apply in `--scope` (`org` by default, or `repo:<forge>/<owner>/<name>`), with the tools each `url` server offers now. It needs the `admin` role. A server that cannot be reached shows an error and no tools. The table drops control characters from names and descriptions that servers supply; `--json` prints them as they came. `kojo mcp` without a subcommand serves MCP on stdio.

`kojo mcp logins` lists the login of each server that signs in with OAuth or client credentials, with the columns `SERVER`, `SCOPE`, `STATUS` (`connected`, `not_connected`, `needs_login` or `no_key`), `ACCOUNT`, `BY` (who connected it), `SINCE` and `EXPIRES` (when its token expires), times in UTC. `--scope` is `org` or `repo:<forge>/<owner>/<name>`; without it the command lists the org's logins. Under `Logins without a server:` come the stored logins that no server signs in with any more, with the reason: of every scope without `--scope`, of that scope with it. When `kojo.yaml` has no `secrets.key`, without which no login is kept, the last line says `no secrets key: set secrets.key in kojo.yaml`. The command reads what the server stored and asks no MCP server; it shows no token or secret. `--json` prints the server's answer as it came.

`kojo mcp logout <server>` removes the login of that server kept under `--scope` (`org` by default), or a login without a server, and revokes its tokens at the provider when the provider has a revocation endpoint. It prints whether they were revoked; a login that does not exist exits 1. After that, sessions cannot call the server until an admin connects it again.

Both need the `admin` role. Connecting a server that signs in with OAuth is done in the [dashboard](/docs/manage/dashboard/#coding-agent-engines-and-mcp-servers) (Settings › MCP): the sign-in happens in the admin's browser.

## Check the deployment

```sh
kojo doctor --remote
```

`--remote` asks the running server to run its checks and prints the report: the database, the sandbox driver and its isolation, egress, the forges, branch protection on every enabled repository, the activation policy, budgets, the model providers and the model tiers. Without `--remote` the checks run from the local `kojo.yaml`.

## What the CLI does not do

- Roll back an object to an earlier revision. Use the [dashboard](/docs/manage/dashboard/#settings) or the [HTTP API](/docs/manage/api/#revisions-and-rollback), or apply an older export.
- Edit skill drafts. Drafts live in the [Skills studio](/docs/manage/dashboard/#skills-studio); a skill kept in git is edited in its repository.
- Decide approvals. They happen in chat.
