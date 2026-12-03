<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/logo-lockup-dark.svg">
    <img src="assets/logo-lockup-light.svg" alt="kōjō 工場" height="96">
  </picture>
</p>

<p align="center">
  <b>A software factory you run yourself. Any model. One binary plus Postgres. "Done" defined as code.</b>
</p>

<p align="center">
  <a href="https://xavidop.github.io/kojo/">Docs</a> ·
  <a href="https://xavidop.github.io/kojo/docs/quickstart/">Quick start</a> ·
  <a href="https://xavidop.github.io/kojo/docs/skills/">Skills</a> ·
  <a href="https://xavidop.github.io/kojo/docs/security/">Security model</a> ·
  <a href="https://xavidop.github.io/kojo/docs/config-reference/">kojo.yaml reference</a>
</p>

<p align="center">
  <a href="https://github.com/xavidop/kojo/actions/workflows/ci.yml"><img src="https://github.com/xavidop/kojo/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-Apache_2.0-blue.svg" alt="License: Apache 2.0"></a>
</p>

---

> **工場 (kōjō)**: a factory. Work comes in, goes through stations that each do one thing, is inspected against a standard, and leaves with a record of how it was made.

kōjō is an open-source, self-hostable software factory: autonomous agents that build features, fix bugs, review pull requests, audit security and keep codebases healthy on a schedule. It runs in your own infrastructure as a single Go binary plus Postgres, works with any LLM, and lets a team define what "done" means as code in its repositories.

```
 GitHub · GitLab · Forgejo ─┐                          ┌─ Postgres   queue · sessions · memory · audit · config revisions
 Slack · Teams · Discord    ├─▶  kōjō core  ───────────┼─ sandbox    Docker Sandboxes (sbx) · Kubernetes Agent Sandbox · E2B
 Mattermost · CLI · MCP    ─┘    holds credentials     ├─ models     embedded gateway, or any OpenAI-compatible one
                                 never runs repo code  └─ skills     .factory/ in your repos · org · built-in

 request ▸ orchestrator ▸ skill subagents (fresh context, in a sandbox) ▸ goal critic ▸ merge policy ▸ draft pull request
```

- **Runs where your code is.** `docker compose` on one VM, or a Helm chart on any Kubernetes cluster. Postgres is the only hard dependency: the queue, sessions, team memory, the audit log and the configuration all live there.
- **Any model.** Tiers (`fast`, `strong`) map to models on Anthropic, OpenAI, Google, OpenRouter or a local Ollama, or to an OpenAI-compatible gateway such as [hikyaku](https://github.com/xavidop/hikyaku). Fully air-gapped installs work with local models.
- **Credentials never enter a sandbox.** The core holds the forge tokens and never executes a repository command. Untrusted code (the repository's, and whatever a model writes) runs in a microVM or gVisor sandbox with deny-all egress. A proxy injects short-lived read-only credentials on allowlisted hosts; the sandbox only ever sees placeholders. Pushes are made by the core, through the forge's API, to `kojo/*` branches.
- **"Done" is code, and it is enforced.** A skill is three files in `.factory/skills/<name>/`: instructions and tool limits (`SKILL.md`), acceptance criteria (`goals.yaml`: commands that must exit 0, limits on the diff, a rubric), and the sandbox (`kit.yaml`). A goal critic checks every result against them and sends rejected work back, up to `max_attempts`. Work that still falls short is published as a draft with the report, never dropped and never dressed up.
- **Draft pull requests by default.** A merge policy decides what happens to a change. Asking a human in chat, and merging low-risk changes once required checks are green, are opt-in per repository.
- **Products in several repositories.** Link the repositories of one product (an API, its web client, its SDKs): a session changes them together and opens one pull request per repository that changed. kōjō never merges such a change.
- **Deploy once, operate from the dashboard.** Skills, repositories, schedules, model tiers, budgets, the merge policy and access are changed live, each change a versioned revision with one-click rollback. No redeploy. Skills go through draft → test → eval → activate. `.factory/` files in git stay supported, and `kojo config export` / `kojo config apply` keep GitOps possible.
- **Every session is traced, replayable and costed.** Each orchestrator turn, subagent, tool call, sandbox command and critic verdict is a recorded step. OpenTelemetry traces, Prometheus metrics, an append-only audit log, and per-session and per-day spend caps.

## Built-in skills

All shipped skills live in this repository, under [`skills/`](skills/), in the same format a repository uses for its own.

| Skill | What it does |
|---|---|
| `triage` | Classifies a new issue, checks for duplicates and missing information, replies with a triage note |
| `reproduce-bug` | Turns a bug report into a failing test, without fixing anything |
| `fix-bug` | Writes a minimal, tested fix for a reproduced bug |
| `build-feature` | Builds a feature end to end: acceptance criteria, plan, implementation, tests, docs, verification |
| `review-pr` | Reviews a pull request for correctness, security and missing tests |
| `security-audit` | Finds vulnerabilities with evidence, severity and a specific fix; its report stays out of public places |
| `dependency-review` | Applies safe dependency upgrades and reports the ones that need a decision |
| `daily-digest` | Summarises a repository's last day |
| `stale-issue-triage` | Checks old issues against the current code |
| `flaky-test-hunt` | Runs the suite repeatedly and reports tests that fail intermittently |
| `release-watch` | Reports upstream releases worth acting on |
| `port-sdk` | Ports a change from one language's SDK to another, idiomatically, with its tests; it reads the source repository next to the workspace |

A repository overrides any of them by adding a skill of the same name to its `.factory/skills/`; the org's skills sit in between.

## Install

**Kubernetes** (sandboxes through [Agent Sandbox](https://github.com/kubernetes-sigs/agent-sandbox) with Kata or gVisor):

```sh
helm install kojo oci://ghcr.io/xavidop/charts/kojo -f values.yaml
```

**One VM** (sandboxes through Docker Sandboxes, `sbx`): Postgres runs in docker compose, kōjō runs on the host next to `sbx`, which is driven through its CLI. [`deploy/systemd/kojo.service`](deploy/systemd/kojo.service) runs it as a service.

```sh
curl -fsSL https://xavidop.github.io/kojo/install.sh | sh    # installs the kojo binary and checks its checksum
docker compose -f deploy/compose/docker-compose.yml up -d    # Postgres with pgvector
kojo setup github --public-url https://kojo.example.com      # registers the GitHub App, writes its key to ./secrets
kojo setup slack                                             # prints the Slack app manifest
kojo serve -f kojo.yaml
kojo doctor --remote                                         # checks isolation, egress, permissions, branch protection
```

The [install guide](https://xavidop.github.io/kojo/docs/install/) has the prerequisites of each path and a sample `kojo.yaml`; `kojo config validate` checks yours without starting anything.

The [quick start](https://xavidop.github.io/kojo/docs/quickstart/) walks through the one-VM path, from the binary to a first draft pull request.

## Run it locally

A checkout runs the whole factory locally with replayed model responses: no cloud account, no model key.

```sh
git clone https://github.com/xavidop/kojo && cd kojo
make build
make eval          # every skill with fixtures, in real sandboxes, on recorded model responses
make dev-sbx       # Postgres, a throwaway Forgejo, a Slack mock and kōjō on http://localhost:8080
make e2e           # issue → draft pull request, Slack mention → reply, live config change → rollback
```

`make dev-sbx` uses Docker Sandboxes when `sbx` is installed and plain containers otherwise (`scripts/dev-sbx.sh --docker`; fine to develop with, not an isolation boundary). `make dev-kind` brings up the Kubernetes stack on kind, with gVisor and Cilium, through the Helm chart.

Then ask for something: comment `@kojo-bot fix this` on the demo repository's issue in Forgejo (http://localhost:3000), mention kōjō in Slack, or use a terminal:

```sh
export KOJO_SERVER=http://localhost:8080 KOJO_TOKEN=dev-admin-token-not-a-secret
kojo run --repo forgejo/kojo-dev/demo --issue 1 "fix this"
kojo sessions list
kojo sessions logs <session>
```

A skill in a repository looks like this (`.factory/skills/fix-bug/`):

```yaml
# goals.yaml: what "done" means for this skill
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

`kojo skills validate .factory/skills` checks skill files in CI, and `kojo eval fix-bug` measures a skill against fixture repositories before it is allowed to go live. `kojo eval fix-bug --history github/acme/api` measures it on issues that repository already fixed, judged by the tests each fix added.

## Commands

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

Exit codes: `0` ok, `1` the thing asked for failed (a session, an eval, a doctor check), `2` usage or configuration, `3` infrastructure.

## Status

What this version covers:

| | |
|---|---|
| Surfaces | GitHub (App), GitLab, Forgejo/Gitea, Slack, Mattermost, Discord, Microsoft Teams, CLI, MCP |
| Sandbox drivers | `k8s` (passes the driver conformance suite on kind with gVisor; Kata and in-sandbox Docker are not verified yet), `sbx` (passes the conformance suite and the end-to-end scenarios against sbx v0.55.0 on macOS; Linux with KVM is not verified yet), `e2b` (E2B Cloud, a self-hosted E2B or CubeSandbox; the sandboxes reach the network only through kojo-proxy), `docker` (plain containers, development only) |
| Memory | Team memory, per-person memory, and lessons learned from maintainers' reviews of kōjō's pull requests |
| Self-improvement | Proposals for changing a skill's instructions and goals, built from its evidence, measured by evals and approved by a person; off by default |
| Several repositories | Linked repositories of one product, changed in one session, one pull request each |
| Not in this version | ACP |

The [design document](docs/design.md) explains the reasoning; [CLAUDE.md](CLAUDE.md) records where the build departs from it.

## Documentation

- [Concepts](https://xavidop.github.io/kojo/docs/concepts/): requests, sessions, the orchestrator, subagents, the goal critic, the merge policy
- [Skills](https://xavidop.github.io/kojo/docs/skills/) and the [built-in skills](https://xavidop.github.io/kojo/docs/built-in-skills/)
- [Managing kōjō](https://xavidop.github.io/kojo/docs/manage/): revisions, rollback and roles, with a page each for the [dashboard](https://xavidop.github.io/kojo/docs/manage/dashboard/), the CLI, git, MCP and the HTTP API
- [Sandboxes](https://xavidop.github.io/kojo/docs/sandboxes/) and the [security model](https://xavidop.github.io/kojo/docs/security/)
- [Models](https://xavidop.github.io/kojo/docs/models/), [surfaces](https://xavidop.github.io/kojo/docs/surfaces/), [linked repositories](https://xavidop.github.io/kojo/docs/multi-repo/), [schedules](https://xavidop.github.io/kojo/docs/schedules/), [memory](https://xavidop.github.io/kojo/docs/memory/), [self-improvement](https://xavidop.github.io/kojo/docs/self-improvement/)
- [Deploy](https://xavidop.github.io/kojo/docs/deploy/), [observability](https://xavidop.github.io/kojo/docs/observability/), [evals](https://xavidop.github.io/kojo/docs/evals/)
- [CLI reference](https://xavidop.github.io/kojo/docs/cli/) and the [`kojo.yaml` reference](https://xavidop.github.io/kojo/docs/config-reference/)

## Contributing

Contributions are welcome: see [CONTRIBUTING.md](CONTRIBUTING.md). Commits are signed off (DCO); there is no CLA. Security reports go through [SECURITY.md](SECURITY.md).

## License

[Apache-2.0](LICENSE).
