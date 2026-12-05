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
flowchart TD
  req["Issue · pull request · chat message<br/>CLI · MCP · schedule"] --> orch[Orchestrator]
  orch --> sub["Skill subagent<br/>fresh context per skill"]
  sub <-->|every command| sandbox[("Sandbox<br/>deny-all egress")]
  sandbox -->|allowlisted hosts only| proxy["kojo-proxy<br/>adds credentials on the way out"]
  sub --> critic[Goal critic]
  critic -. "rejected: try again" .-> sub
  critic --> policy[Merge policy]
  policy --> pr["Pull request<br/>draft by default"]
```

The core holds the credentials and never runs a repository command. Everything a repository or a model wants to run happens in the sandbox, which reaches the network only through kojo-proxy: it allows the hosts a skill names and adds credentials on the way out, so no secret is ever inside. Pushes are made by the core, through the forge's API, to `kojo/*` branches, and to the branch of a person's open pull request in the same repository when its author asked or the `kojo:commit` label was added by someone allowed to trigger work; the forge adapters read that pull request themselves before writing.

<p align="center">
  <img src="site/public/screenshots/dashboard-session.webp" alt="The dashboard's session page: the request, the critic's report, the risk assessment, the pull requests and the step-by-step replay." width="100%">
  <br><sub>Every session is recorded step by step: what was asked, what each subagent ran, what the critic decided, and what it cost.</sub>
</p>

## Works with

| | |
|---|---|
| **Code platforms** | GitHub (App), GitLab, Forgejo and Gitea, Bitbucket Cloud |
| **Chat** | Slack, Mattermost, Discord, Microsoft Teams |
| **Trackers** | Linear, Jira Cloud, Asana: a ticket assigned to kōjō, labelled for it or mentioning it starts work on the repository the ticket maps to, and the result comes back to the ticket |
| **Error tracking** | Sentry and Datadog Error Tracking: an alert rule or monitor that fires for an error in production starts a session on the repository the project or service maps to, which ends in a draft pull request a person reviews |
| **Clients** | The `kojo` CLI, MCP for editors and coding agents, the HTTP API, the dashboard |
| **Models** | Anthropic, OpenAI, Google Gemini (API key or Vertex AI), Azure OpenAI and Microsoft Foundry, Amazon Bedrock, OpenRouter, Ollama, or any OpenAI-compatible gateway such as [hikyaku](https://github.com/xavidop/hikyaku) |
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

To check your own skills on every pull request that changes them, add the GitHub Action `uses: xavidop/kojo@v0`: it validates them, runs their evals and comments the pass rate ([Skills CI](https://xavidop.github.io/kojo/docs/skills/ci/)).

<details>
<summary><b>Try it from a checkout, with no cloud account and no model key</b></summary>

<br>

```sh
git clone https://github.com/xavidop/kojo && cd kojo
make build
make eval          # every skill against its fixtures, in real sandboxes, on recorded model responses
make dev-sbx       # Postgres, a throwaway Forgejo, Slack and Sentry mocks and kōjō on http://localhost:8080
make e2e           # issue → draft pull request, Slack mention → reply, live config change → rollback,
                   # a campaign over four repositories, a Sentry alert → draft pull request, config export
```

Then comment `@kojo-bot fix this` on the demo repository's issue in Forgejo (http://localhost:3000), or use the CLI:

```sh
export KOJO_SERVER=http://localhost:8080 KOJO_TOKEN=dev-admin-token-not-a-secret
kojo run --repo forgejo/kojo-dev/demo --issue 1 "fix this"
kojo sessions list
```

`make dev-kind` brings up the Kubernetes stack on kind instead, with gVisor and Cilium. See [Development](https://xavidop.github.io/kojo/docs/development/).

</details>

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
