<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/logo-lockup-dark.svg">
    <img src="assets/logo-lockup-light.svg" alt="kōjō 工場" height="96">
  </picture>
</p>

<h3 align="center">A software factory you run yourself.</h3>

<p align="center">
  Agents that triage issues, fix bugs, build features, review pull requests and audit security,<br>
  each in a sandbox, checked against what your repository says "done" means, published as a pull request.
</p>

<p align="center">
  <a href="https://github.com/xavidop/kojo/actions/workflows/ci.yml"><img src="https://github.com/xavidop/kojo/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
  <a href="https://github.com/xavidop/kojo/releases/latest"><img src="https://img.shields.io/github/v/release/xavidop/kojo?label=release" alt="Latest release"></a>
  <a href="https://xavidop.github.io/kojo/"><img src="https://img.shields.io/badge/docs-xavidop.github.io%2Fkojo-blue" alt="Docs"></a>
  <a href="go.mod"><img src="https://img.shields.io/github/go-mod/go-version/xavidop/kojo" alt="Go version"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-Apache_2.0-blue" alt="License: Apache 2.0"></a>
</p>

<p align="center">
  <a href="https://xavidop.github.io/kojo/docs/quickstart/"><b>Quick start</b></a> ·
  <a href="https://xavidop.github.io/kojo/docs/concepts/">Concepts</a> ·
  <a href="https://xavidop.github.io/kojo/docs/skills/">Skills</a> ·
  <a href="https://xavidop.github.io/kojo/docs/security/">Security model</a> ·
  <a href="https://xavidop.github.io/kojo/docs/deploy/">Deploy</a> ·
  <a href="https://xavidop.github.io/kojo/docs/config-reference/">kojo.yaml</a>
</p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="site/public/illustrations/factory-line-dark.webp">
    <img src="site/public/illustrations/factory-line-light.webp" alt="A factory line: an intake hopper, a glass booth where a robot arm works on a parcel, an orange inspection arch, and a control desk where the finished parcel leaves." width="100%">
  </picture>
</p>

> **工場 (kōjō)**: a factory. Work comes in, goes through stations that each do one thing, is inspected against a standard, and leaves with a record of how it was made.

kōjō runs in your own infrastructure as one Go binary plus Postgres, works with any model, and keeps the definition of "done" as code in your repositories. A mention on an issue, a message in chat or a schedule starts a session. An orchestrator hands the work to skills, each run by a subagent in its own sandbox. A goal critic checks the result against the skill's goals, and a merge policy decides how far it goes: a draft pull request by default.

## How it works

```mermaid
flowchart LR
  subgraph requests [Requests]
    forge["GitHub · GitLab · Forgejo"]
    chat["Slack · Mattermost · Discord · Teams"]
    cli["CLI · MCP · schedules"]
  end
  subgraph core [kōjō]
    orch[Orchestrator]
    sub["Skill subagents<br/>(fresh context each)"]
    critic[Goal critic]
    policy[Merge policy]
    orch --> sub --> critic --> policy
    critic -. "rejected: try again" .-> sub
  end
  sandbox[("Sandbox<br/>deny-all egress")]
  proxy[kojo-proxy]
  pr["Pull request<br/>(draft by default)"]
  requests --> orch
  sub <-->|every command| sandbox
  sandbox -->|allowlisted hosts| proxy
  policy --> pr
```

The core holds the credentials and never runs a repository command. Everything a repository or a model wants to run happens in the sandbox, which reaches the network only through kojo-proxy: it allows the hosts a skill names and adds credentials on the way out, so no secret is ever inside. Pushes are made by the core, through the forge's API, to `kojo/*` branches.

<p align="center">
  <img src="site/public/screenshots/dashboard-session.webp" alt="The dashboard's session page: the request, the critic's report, the risk assessment, the pull requests and the step-by-step replay." width="100%">
  <br><sub>Every session is recorded step by step: what was asked, what each subagent ran, what the critic decided, and what it cost.</sub>
</p>

## What it does

<table>
<tr>
<td width="50%" valign="top">

**"Done" is code.** A skill is three files in `.factory/skills/<name>/`: instructions and tool limits (`SKILL.md`), what has to be true at the end (`goals.yaml`: commands that must pass, limits on the diff, a rubric), and the sandbox (`kit.yaml`). Rejected work goes back to the subagent; work that still falls short is published as a draft with the report.

</td>
<td width="50%" valign="top">

**Isolated by default.** Untrusted code runs in a microVM or gVisor sandbox with deny-all egress. Credentials stay outside and are added on the way out, only for the hosts a skill names. A request from someone without the repository's trigger permission (write, by default) never changes code.

</td>
</tr>
<tr>
<td valign="top">

**Any model.** Two tiers, `fast` and `strong`, map to Anthropic, OpenAI, Google, OpenRouter or a local Ollama, with fallbacks, rate limits and budgets, or to any OpenAI-compatible gateway. Air-gapped installs work with local models.

</td>
<td valign="top">

**Merge policy.** Draft pull requests by default. A repository can opt into asking a person in chat first, or merging low-risk changes once required checks are green. A merge is pinned to the commit whose checks were read.

</td>
</tr>
<tr>
<td valign="top">

**Talk to it while it works.** A mention on the issue, or a reply in the chat thread, reaches the running session at its next step. On its own pull requests, a mention (or a failed check, if the repository opts in) adds commits to the same branch.

</td>
<td valign="top">

**Every line traced.** Each changed block in a pull request links to the step that wrote it. Sessions have OpenTelemetry traces, Prometheus metrics, an append-only audit log, and per-session and per-day spend caps.

</td>
</tr>
<tr>
<td valign="top">

**Measured before it goes live.** Skills move from draft to test to eval to active. Evals run on fixture repositories, or on issues your repository already fixed, judged by the tests each fix added.

</td>
<td valign="top">

**Operated from the dashboard.** Skills, repositories, schedules, models, budgets, the merge policy and access change live, each change a versioned revision with rollback. `kojo config export` and `apply` keep GitOps possible.

</td>
</tr>
<tr>
<td valign="top">

**It learns.** Team and personal memory, and lessons from maintainers' reviews of its pull requests. Optionally it proposes changes to its own skills, measured by evals and approved by a person.

</td>
<td valign="top">

**Products in several repositories.** Link the repositories of one product, such as an API, its web client and its SDKs: one session changes them together and opens one pull request per repository.

</td>
</tr>
</table>

## Works with

| | |
|---|---|
| **Code platforms** | GitHub (App), GitLab, Forgejo and Gitea |
| **Chat** | Slack, Mattermost, Discord, Microsoft Teams |
| **Clients** | The `kojo` CLI, MCP for editors and coding agents, the HTTP API, the dashboard |
| **Models** | Anthropic, OpenAI, Google, OpenRouter, Ollama, or any OpenAI-compatible gateway such as [hikyaku](https://github.com/xavidop/hikyaku) |
| **Sandboxes** | Docker Sandboxes (`sbx`) on one VM, Kubernetes Agent Sandbox with gVisor or Kata, E2B; plain Docker for development |
| **Deploy** | A Helm chart, or docker compose plus the binary on one VM |

## Quick start

**Kubernetes**, with sandboxes through [Agent Sandbox](https://github.com/kubernetes-sigs/agent-sandbox):

```sh
helm install kojo oci://ghcr.io/xavidop/charts/kojo -f values.yaml
```

**One VM**, with sandboxes through Docker Sandboxes:

```sh
curl -fsSL https://xavidop.github.io/kojo/install.sh | sh    # the kojo binary, checksum checked
docker compose -f deploy/compose/docker-compose.yml up -d    # Postgres with pgvector
kojo setup github --public-url https://kojo.example.com      # registers the GitHub App
kojo serve -f kojo.yaml
kojo doctor --remote                                         # isolation, egress, permissions, branch protection
```

Then mention the bot on an issue: `@kojo fix this`. The [quick start](https://xavidop.github.io/kojo/docs/quickstart/) goes from the binary to a first draft pull request, and the [install guide](https://xavidop.github.io/kojo/docs/install/) covers both paths with a sample `kojo.yaml`.

<details>
<summary><b>Try it from a checkout, with no cloud account and no model key</b></summary>

<br>

```sh
git clone https://github.com/xavidop/kojo && cd kojo
make build
make eval          # every skill against its fixtures, in real sandboxes, on recorded model responses
make dev-sbx       # Postgres, a throwaway Forgejo, a Slack mock and kōjō on http://localhost:8080
make e2e           # issue → draft pull request, Slack mention → reply, live config change → rollback
```

Then comment `@kojo-bot fix this` on the demo repository's issue in Forgejo (http://localhost:3000), or use the CLI:

```sh
export KOJO_SERVER=http://localhost:8080 KOJO_TOKEN=dev-admin-token-not-a-secret
kojo run --repo forgejo/kojo-dev/demo --issue 1 "fix this"
kojo sessions list
```

`make dev-kind` brings up the Kubernetes stack on kind instead, with gVisor and Cilium. See [Development](https://xavidop.github.io/kojo/docs/development/).

</details>

## A skill

```yaml
# .factory/skills/fix-bug/goals.yaml: what "done" means for this skill
max_attempts: 3
checks:
  - name: reproduction passes
    run: make test-one TEST=${REPRO_TEST}
  - name: package tests pass
    run: make test PKG=${AFFECTED_PKG}
constraints:
  max_changed_lines: 300
  forbidden_paths: ["**/*_repro_test.go", ".github/**"]
judge:
  rubric: |
    - Fix addresses the root cause described in the analysis.
    - No unrelated refactors.
```

`kojo skills validate .factory/skills` checks skill files in CI. `kojo eval fix-bug` measures a skill on fixture repositories, and `kojo eval fix-bug --history github/acme/api` on issues that repository already fixed.

Twelve skills are built in, in [`skills/`](skills/), in the same format. A repository overrides one by adding a skill of the same name; the org's skills sit in between.

| Changing code | Reviews and audits | On a schedule |
|---|---|---|
| `fix-bug`: a minimal, tested fix | `triage`: category, duplicates, missing information | `daily-digest`: the repository's last day |
| `reproduce-bug`: a failing test, nothing fixed | `review-pr`: correctness, security, missing tests | `stale-issue-triage`: old issues against the current code |
| `build-feature`: plan, code, tests, docs | `security-audit`: findings with evidence and a fix | `flaky-test-hunt`: tests that fail intermittently |
| `port-sdk`: a change carried to another SDK | `dependency-review`: safe upgrades applied | `release-watch`: upstream releases worth acting on |

<details>
<summary><b>Commands</b></summary>

<br>

| Command | What it does |
|---|---|
| `kojo serve` | Runs the server: dashboard, API, webhooks, chat, MCP, workers and scheduler |
| `kojo proxy` | Runs the egress and credential proxy as its own process (Kubernetes) |
| `kojo migrate` | Applies pending database migrations |
| `kojo run` | Starts a session and follows it |
| `kojo sessions` | Lists, shows, follows, messages and cancels sessions |
| `kojo eval` | Runs a skill against its eval fixtures, or on issues a repository already fixed (`--history`) |
| `kojo config` | Exports and applies the runtime config, validates `kojo.yaml` |
| `kojo skills` | Lists the skills in use, validates skill files |
| `kojo mcp` | Serves the Model Context Protocol on stdio, for editors and coding agents |
| `kojo doctor` | Checks that the deployment is safe and complete |
| `kojo setup` | Creates the GitHub App, the Slack app manifest, the Teams app package or the Discord invite kōjō acts through |
| `kojo schema` | Prints the JSON Schemas of `kojo.yaml` and the `.factory/` files |
| `kojo version` | Prints the version |

Exit codes: `0` ok, `1` the thing asked for failed (a session, an eval, a doctor check), `2` usage or configuration, `3` infrastructure. The [CLI reference](https://xavidop.github.io/kojo/docs/cli/) has every flag.

</details>

## Documentation

| Start | Build | Run |
|---|---|---|
| [Quick start](https://xavidop.github.io/kojo/docs/quickstart/) | [Skills](https://xavidop.github.io/kojo/docs/skills/) | [Deploy](https://xavidop.github.io/kojo/docs/deploy/) |
| [Concepts](https://xavidop.github.io/kojo/docs/concepts/) | [Built-in skills](https://xavidop.github.io/kojo/docs/built-in-skills/) | [Managing kōjō](https://xavidop.github.io/kojo/docs/manage/) |
| [Install](https://xavidop.github.io/kojo/docs/install/) | [Evals](https://xavidop.github.io/kojo/docs/evals/) | [Observability](https://xavidop.github.io/kojo/docs/observability/) |
| [Security model](https://xavidop.github.io/kojo/docs/security/) | [Merge policy](https://xavidop.github.io/kojo/docs/merge-policy/) | [Sandboxes](https://xavidop.github.io/kojo/docs/sandboxes/) |
| [Surfaces](https://xavidop.github.io/kojo/docs/surfaces/) | [Memory](https://xavidop.github.io/kojo/docs/memory/) | [CLI reference](https://xavidop.github.io/kojo/docs/cli/) |
| [Models](https://xavidop.github.io/kojo/docs/models/) | [Linked repositories](https://xavidop.github.io/kojo/docs/multi-repo/) | [`kojo.yaml` reference](https://xavidop.github.io/kojo/docs/config-reference/) |

The [design document](docs/design.md) explains the reasoning behind kōjō; [CLAUDE.md](CLAUDE.md) records where the build departs from it.

## Contributing

Contributions are welcome: see [CONTRIBUTING.md](CONTRIBUTING.md). Commits follow Conventional Commits and are signed off (DCO); there is no CLA. Report security issues through [SECURITY.md](SECURITY.md).

## License

[Apache-2.0](LICENSE)
