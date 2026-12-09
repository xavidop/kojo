# kōjō 工場 — Open-Source Self-Hosted Software Factory

**Status:** Draft design · **Author:** Xavi · **Date:** 2026-12-02

---

## 1. Summary

kōjō is an open-source, self-hostable **software factory**: autonomous agents that triage issues, reproduce bugs, write fixes, review PRs, and keep codebases healthy on a schedule. It runs in your own infrastructure — a single Go binary plus Postgres — works with any LLM, and lets teams define *what "done" means* as code in their repositories.

It is inspired by the design of [Strands Factory](https://strandsagents.com/blog/introducing-strands-factory/) (AWS), but is not tied to AWS, Bedrock, AgentCore or CDK.

### Goals

- **Deploy anywhere:** `docker compose up` on a VM, or a Helm chart on any Kubernetes cluster.
- **One hard dependency:** Postgres. No Redis, Kafka, or separate vector DB.
- **Model-agnostic:** any provider via a model gateway, including fully air-gapped local models.
- **Deploy once, operate from the dashboard:** after install, skills, schedules, models, budgets and policies are changed live from the dashboard (day 2), versioned and hot-reloaded, with no redeploy (§6.4). Repo-level `.factory/` files in git stay supported.
- **Secure by default:** no credentials inside sandboxes, deny-all egress, draft PRs only, enforced by `kojo doctor`.
- **Observable:** every session traced, replayable, and costed.

### Non-goals (v1)

- A hosted SaaS offering.
- Per-person memory, mobile app, Teams/Discord/Mattermost.
- Auto-merge enabled by default.
- Building our own isolation runtime (we orchestrate existing ones).

---

## 2. What we take from Strands Factory — and what we change

| Strands Factory | kōjō |
|---|---|
| Agent runtime with credentials, no shell (AgentCore Runtime) | Core Go binary holds credentials, never runs user commands |
| Separate sandbox runtime with shell, git, persistent workspace | Pluggable sandbox drivers: Docker Sandboxes, K8s Agent Sandbox, E2B-compatible |
| Orchestrator without workflow graph, delegating to subagents with fresh context; skills define roles and tool limits | Same model, built on Genkit Go |
| Critic agent checks acceptance criteria, up to 3 attempts | Goal critic with configurable retries; failures still produce a draft PR with a report |
| Team/personal memory in AgentCore Memory | Team memory in Postgres + pgvector (personal memory later) |
| Bedrock models | Model gateway (hikyaku) — any LLM |
| AWS CDK stacks | Helm chart + docker compose |
| Some scheduled jobs rely on internal skills | **All** shipped skills live in the public repo |
| Roadmap: risk-classified auto-merge | Merge policy engine, opt-in per repo |

---

## 3. Architecture

```mermaid
flowchart TB
    subgraph Surfaces
        F[Forges<br/>GitHub · GitLab · Forgejo]
        S[Slack<br/>DMs · threads · approvals]
        C[CLI + MCP/ACP<br/>terminal · editors]
    end

    subgraph Core["kōjō — single Go binary (holds credentials, no shell)"]
        O[Orchestrator<br/>skill subagents]
        G[Goal critic<br/>acceptance checks]
        M[Merge policy<br/>draft PR default]
        D[Dashboard<br/>scheduler · traces · replay]
        O --> G --> M
    end

    subgraph Backends["Pluggable backends (your infra)"]
        P[(Postgres<br/>queue · memory · audit · sessions)]
        SB[Sandbox driver<br/>Docker sbx · K8s Agent Sandbox · E2B]
        MG[Model gateway<br/>hikyaku · any LLM]
        SK[Skills<br/>.factory/ + sandbox kits]
    end

    F --> Core
    S --> Core
    C --> Core
    Core --> P
    Core --> SB
    Core --> MG
    Core --> SK
```

### Trust boundary

```
┌──────────────────────────── kōjō core ────────────────────────────┐
│ forge tokens · Slack token · model keys · Postgres creds          │
│ decides what runs; never executes repo code                       │
└──────────────┬─────────────────────────────────────▲──────────────┘
               │ exec / copy (driver API)            │ results, diffs, logs
┌──────────────▼──────────── sandbox ───────────────┴──────────────┐
│ shell · git · toolchains · private Docker daemon                  │
│ sees placeholder tokens only; egress via allowlisted proxy        │
│ runs untrusted code (repo code, LLM-generated code)               │
└───────────────────────────────────────────────────────────────────┘
```

---

## 4. Components

### 4.1 Surfaces

| Surface | v1 | Notes |
|---|---|---|
| **GitHub** (incl. Enterprise Server) | ✅ | Self-registered GitHub App via manifest flow; webhooks for mentions, issues, PRs, check runs |
| **GitLab** | ✅ | Webhook + project/group access token |
| **Forgejo/Gitea** | ✅ | Webhook + token |
| **Slack** | ✅ | DMs, threaded replies, interactive approvals ("Open PR?", "Merge?"), Socket Mode for clusters without public ingress |
| **CLI** | ✅ | `kojo run`, `kojo sessions`, `kojo eval`, `kojo doctor`, `kojo setup` |
| **MCP / ACP** | ✅ | Expose the factory to editors and other coding agents |
| Teams, Discord, Mattermost | v2 | Same chat adapter interface |

All surfaces normalise into a single `Request` (who, where, what, thread reference) that is enqueued in Postgres.

### 4.2 Orchestrator

- One orchestrating agent per session, **no fixed workflow graph**.
- Delegates to **subagents** spawned with fresh context; each subagent is defined by a skill (role, tools, model tier, sandbox kit).
- Model tiers: e.g. `fast` for triage/classification, `strong` for fixes and reviews — mapped to concrete models in `kojo.yaml`.
- Durable sessions: state is checkpointed to Postgres so work survives restarts and can run for hours.
- Built with **Genkit Go** (flows, tool calling, tracing).

### 4.3 Goal critic

- Evaluates each subagent result against the skill's **acceptance criteria** (deterministic checks first, LLM judge second).
- On failure, returns feedback and retries, up to `max_attempts` (default 3).
- After the last attempt it still produces a draft PR (or comment) with a clear failure report rather than silently dropping work.
- Deterministic checks: commands that must exit 0 (tests, lint, build), files that must/must not change, diff size limits.
- LLM checks: rubric-based ("does the fix address the reported root cause?").

### 4.4 Merge policy

- Default: **draft PRs only**.
- Opt-in auto-merge per repo, gated by a **risk score** = deterministic rules (paths touched, diff size, dependency type, test coverage of changed lines) + a small classifier model.
- Always requires branch protection and green required checks (verified by `kojo doctor`).
- Slack approval buttons as a human gate for medium-risk changes.

### 4.5 Scheduler

- Cron-like jobs defined in `.factory/schedules.yaml` or via natural language in Slack/dashboard (converted to a stored schedule and shown for confirmation).
- Built-in jobs: daily activity digest, dependency review, stale issue triage, flaky test hunt, model/library release watch.

### 4.6 Dashboard

- Sessions list with status, repo, trigger, cost, tokens, duration.
- **Session replay:** every orchestrator step, subagent call, tool call, sandbox command and critic verdict.
- Schedules, eval results, audit log.
- **Day-2 control plane** (§6.4): Skills studio plus live settings for repos, schedules, models, budgets, merge policy and RBAC; every change versioned with one-click rollback.
- Served by the same binary; auth via OIDC (GitHub/GitLab/Google/any IdP).

### 4.7 Postgres

Single datastore for:

| Concern | Implementation |
|---|---|
| Job queue | `FOR UPDATE SKIP LOCKED` worker pattern |
| Sessions & checkpoints | JSONB state per step |
| Team memory | pgvector embeddings + metadata (repo, topic, source) |
| Audit log | Append-only table, every action with actor and session |
| Schedules | Table + leader-elected scheduler loop |
| Eval results | Per skill, per run |
| Day-2 config | `config_revisions` (scope, object, content, author, parent); active pointer per object; `LISTEN/NOTIFY` for hot reload |
| Skill drafts | `skill_drafts` (scope, name, base revision/SHA, files, author, eval results) |
| Skill index | Resolved skills per repo (name, layer, revision/SHA), rebuilt on activation and push webhooks |

### 4.8 Model gateway

- hikyaku (YAML-configured relay on Genkit) in front of all model calls.
- Any provider: Anthropic, OpenAI, Google, Bedrock, Azure, OpenRouter, plus Ollama/vLLM for air-gapped installs.
- Per-tier routing, fallbacks, budgets and rate limits.
- Can run embedded in the kōjō binary or as a separate service.

---

## 5. Sandbox drivers

### 5.1 Interface

```go
type Driver interface {
    Create(ctx context.Context, spec SandboxSpec) (Sandbox, error)
    Get(ctx context.Context, id string) (Sandbox, error)
    Destroy(ctx context.Context, id string) error
}

type Sandbox interface {
    ID() string
    Exec(ctx context.Context, cmd ExecRequest) (ExecResult, error) // streaming stdout/stderr
    CopyIn(ctx context.Context, dst string, r io.Reader) error
    CopyOut(ctx context.Context, src string) (io.ReadCloser, error)
    ApplyPolicy(ctx context.Context, p Policy) error              // egress + credentials
}

type SandboxSpec struct {
    Image        string
    Resources    Resources       // cpu, memory, disk
    Workspace    WorkspaceSpec   // persistent volume size, repo to clone
    Policy       Policy          // from the skill's kit
    NeedsDocker  bool            // agent needs its own Docker daemon
    TTL          time.Duration
}

type Policy struct {
    EgressAllow []string         // hostnames
    Credentials []CredentialRef  // injected by proxy, never mounted
}
```

Drivers are kept thin so breaking changes in upstream (experimental) APIs stay inside one adapter.

### 5.2 Docker Sandboxes (`sbx`) — default for VM / compose installs

- Each session gets a dedicated **microVM** with its own kernel and a **private Docker daemon**, with no path back to the host; free and standalone, no Docker Desktop required.
- Agents can run `docker build` / `docker compose` for reproductions without privileged Docker-in-Docker.
- **Credential injection:** sandbox sees placeholders; the host-side proxy sets real auth headers on allowed hosts (also for registry logins).
- **Egress:** kit YAML (`network-policy@1`, `credential@1`) — kōjō generates a kit per skill.
- Works on headless Linux (file-based secret fallback).
- Caveats: Sandboxes API/SDK is experimental; requires hardware virtualization on the host; Docker's cloud sandboxes need a paid subscription (local is free).

### 5.3 Kubernetes Agent Sandbox — default for the Helm chart

- [`kubernetes-sigs/agent-sandbox`](https://github.com/kubernetes-sigs/agent-sandbox) (SIG Apps subproject).
- Delegates isolation to runtimes via RuntimeClass:
  - **Kata Containers** (VM-grade isolation) — default when the session needs its own Docker daemon.
  - **gVisor** — when nodes can't run VMs.
- Mapping:

| Agent Sandbox CRD | kōjō concept |
|---|---|
| `SandboxTemplate` | One per skill (image, toolchains, resources, runtime class) |
| `SandboxWarmPool` | Pre-warmed pods per template for fast start (Slack responsiveness) |
| `SandboxClaim` | One per session |
| `Sandbox` | Session's stateful pod: stable identity, persistent workspace |

- **What kōjō must add on K8s** (not provided by Agent Sandbox):
  - **Egress/credential proxy** (`kojo-proxy`, Go or Envoy): swaps placeholder tokens for real ones on allowlisted hosts.
  - **Network policy:** Cilium FQDN policies (or NetworkPolicy + proxy-only egress) so all sandbox traffic goes through `kojo-proxy`.
  - Both driven from the same per-skill kit definition used for `sbx`.
- Caveat: project is young — pin a release in the Helm chart.

### 5.4 E2B-compatible remote driver

- One driver covers **E2B Cloud**, **self-hosted E2B** (Apache-2.0; Terraform/Nomad deployment) and **CubeSandbox** (E2B-SDK compatible, self-hosted microVMs).
- For teams that already run one of these or want managed sandboxes.
- Daytona (AGPL) can be supported as a separate service via its API; never embedded in kōjō.

### 5.5 Choosing a driver

| Environment | Driver |
|---|---|
| Single VM / docker compose / laptop | `sbx` |
| Kubernetes with nested virt or bare metal | `k8s` + Kata |
| Kubernetes without VM support | `k8s` + gVisor (no in-sandbox Docker) |
| Existing E2B / CubeSandbox | `e2b` |

---

## 6. Factory-as-code

### 6.1 Repository layout

```
.factory/
├── factory.yaml            # repo-level settings (merge policy, models, budgets)
├── schedules.yaml          # recurring jobs
├── skills/
│   ├── triage/
│   │   ├── SKILL.md        # role, instructions, tools
│   │   ├── goals.yaml      # acceptance criteria
│   │   └── kit.yaml        # sandbox image + egress + credentials
│   ├── reproduce-bug/
│   ├── fix-bug/
│   └── review-pr/
└── memory/                 # optional seed knowledge (conventions, architecture notes)
```

- Org-level defaults come from a shared repo (e.g. `org/.factory`) and are overridden per repo.
- Compatible with the `SKILL.md` convention and honours `AGENTS.md`, so existing skills/instructions are reused.
- Repo-level skills can be edited in git or from the dashboard; org-level skills and settings live in the dashboard by default (§6.4).

### 6.2 Example skill

`.factory/skills/fix-bug/SKILL.md`

```markdown
---
name: fix-bug
description: Write a minimal, tested fix for a reproduced bug.
model_tier: strong
tools: [read_file, edit_file, exec, git_diff]
kit: ./kit.yaml
---

You receive a bug report and a failing reproduction test.
1. Find the root cause; do not patch symptoms.
2. Make the smallest change that makes the reproduction pass.
3. Do not modify the reproduction test.
4. Run the full test suite for the affected package.
```

`.factory/skills/fix-bug/goals.yaml`

```yaml
max_attempts: 3
checks:
  - name: reproduction passes
    run: make test-one TEST=${REPRO_TEST}
  - name: package tests pass
    run: make test PKG=${AFFECTED_PKG}
  - name: lint
    run: make lint
constraints:
  max_changed_lines: 300
  forbidden_paths: ["**/*_repro_test.go", ".github/**"]
judge:
  rubric: |
    - Fix addresses the root cause described in the analysis.
    - No unrelated refactors.
    - Code follows the repo's conventions (see AGENTS.md).
```

`.factory/skills/fix-bug/kit.yaml`

```yaml
image: ghcr.io/kojo-dev/toolchain-go:1.25
resources: { cpu: 4, memory: 8Gi, disk: 40Gi }
needs_docker: true
egress:
  allow:
    - proxy.golang.org
    - sum.golang.org
    - github.com
credentials:
  - name: github
    hosts: [github.com, api.github.com]
    scope: contents:read   # push happens from core, not sandbox
```

### 6.4 Day-2 operations from the dashboard

After the first deployment (Helm or compose), **all ongoing changes happen in the dashboard**: no `helm upgrade`, no restart, no redeploy. The deployment config only holds what is needed to boot; everything the team tunes over time is runtime config, versioned in Postgres and hot-reloaded.

**Day 0/1 vs day 2**

| Set at deploy time (`kojo.yaml` / Helm values) | Changed live from the dashboard (day 2) |
|---|---|
| Database URL, public URL, OIDC issuer | Skills, goals, sandbox kits |
| Forge app IDs/keys, Slack tokens, model provider keys (secrets) | Which repos are enabled, per-repo settings |
| Sandbox driver and its cluster wiring | Schedules |
| Initial admin users | Model tier → model mapping, budgets |
| | Merge policy and risk thresholds |
| | Egress allowlists and which credentials a skill may use (by name) |
| | RBAC: users, roles, teams |

Secrets are never entered or shown in the dashboard; it only references credentials by name. Rotating a secret stays a deployment-side action (Kubernetes Secret, Vault, env).

**How changes apply**

- Every change creates a new **config revision** in Postgres (`config_revisions`: scope, object, content, author, parent, created_at).
- The core watches for new revisions (`LISTEN/NOTIFY`) and hot-reloads them; in-flight sessions keep the revision they started with, new sessions pick up the new one.
- Every session records the revision IDs (and skill SHAs where git-backed) it ran with, so replay and audit show exactly what was in effect.
- **Rollback** = activate any previous revision, one click.

**Skills: draft → test → activate**

1. **Draft:** editable in the Skills studio (form + raw views for `SKILL.md`, `goals.yaml`, `kit.yaml`, validated live against the JSON schemas; pickers for model tier, tools, credential names, egress hosts; diff against the active version). Drafts never run in real sessions.
2. **Test:** run the draft against a chosen issue/PR in a throwaway sandbox (nothing pushed), and/or run `kojo eval` from the UI; results attach to the draft.
3. **Activate:** becomes the live revision, optionally gated on a minimum eval pass rate.

**Where skills live: dashboard or git**

Each scope chooses its source of truth:

| Source | Behaviour |
|---|---|
| `dashboard` (default for org-level skills and settings) | Postgres is the source of truth; activate applies immediately. Optional **export** writes the current state to a repo as `.factory/` files for backup/review. |
| `git` (default for repo-level `.factory/`) | Git is the source of truth; in the dashboard, "activate" opens a PR (or commits directly where allowed). The skill reloads when the change lands. Hand edits in git show up on the next push webhook. |

Resolution order for a session: repo `.factory/` → org skills → built-in skills (built-ins are read-only; "customise" forks them into the org scope). The studio always shows which layer a skill comes from and what it overrides.

**Permissions (RBAC)**

| Role | Can |
|---|---|
| `viewer` | Browse config, skills, history, metrics |
| `skill:edit` | Create/edit drafts, run tests and evals |
| `operator` | Activate/rollback skills and day-2 settings (repos, schedules, models, budgets) |
| `admin` | Merge policy, egress/credential allowlists, RBAC, source-of-truth mode |

Skill text is effectively code the agents run, so drafts can't widen egress or add credentials beyond what an `admin` has allowed for that scope; every change is in the audit log; and `kojo doctor` flags scopes where changes can be activated without an eval or a second reviewer.

**Config as code, still possible**

`kojo config export` / `kojo config apply` dump and load the full day-2 state as YAML, so teams that want GitOps can keep it in a repo and apply it from CI, and new installs can be seeded from an existing one.

### 6.5 `kojo.yaml` (deployment config)

```yaml
server:
  public_url: https://kojo.example.com
  auth:
    oidc:
      issuer: https://accounts.google.com
      client_id: ${OIDC_CLIENT_ID}

database:
  url: ${DATABASE_URL}

forges:
  github:
    app_id: ${GITHUB_APP_ID}
    private_key_file: /secrets/github-app.pem
    webhook_secret: ${GITHUB_WEBHOOK_SECRET}

chat:
  slack:
    mode: socket          # or http
    bot_token: ${SLACK_BOT_TOKEN}
    app_token: ${SLACK_APP_TOKEN}

models:
  gateway: embedded       # or http://hikyaku:8080
  # tiers and budgets: initial values only, then managed in the dashboard (day 2)
  tiers:
    fast:   { provider: anthropic, model: claude-haiku-5-5 }
    strong: { provider: anthropic, model: claude-opus-5-5 }
  budgets:
    per_session_usd: 10
    per_day_usd: 200

sandbox:
  driver: k8s             # sbx | k8s | e2b
  k8s:
    runtime_class: kata
    warm_pool_size: 3
    proxy_image: ghcr.io/kojo-dev/kojo-proxy:latest

defaults:                 # initial values only, then managed in the dashboard (day 2)
  merge_policy: draft_only
  skills_repo: my-org/.factory

# Everything below is only the initial seed: after install these are
# managed live in the dashboard (day 2) and stored as config revisions.
seed:
  skills_source:
    org: dashboard          # dashboard | git
    repo: git
  activation:
    require_eval: true
    min_eval_pass_rate: 0.7
```

---

## 7. Task lifecycle (example: bug report → draft PR)

```mermaid
sequenceDiagram
    participant U as User (GitHub/Slack)
    participant K as kōjō core
    participant Q as Postgres
    participant S as Sandbox
    participant L as Model gateway

    U->>K: @kojo fix this (issue #123)
    K->>Q: enqueue Request
    K->>Q: claim job (SKIP LOCKED), create session
    K->>L: orchestrator plans (triage → reproduce → fix → review)
    K->>S: Create(spec from reproduce-bug kit)
    loop subagents
        K->>L: subagent step (fresh context)
        K->>S: Exec(commands)
        S-->>K: output, diffs
        K->>K: goal critic checks (retry ≤ N)
    end
    K->>K: merge policy → draft PR
    K->>U: PR link + summary (GitHub comment / Slack thread)
    K->>S: Destroy (or keep for TTL)
    K->>Q: audit log, costs, traces
```

Git push and forge API calls are always made by the core with short-lived tokens — never from inside the sandbox.

---

## 8. Security model

| Control | Default |
|---|---|
| Credentials in sandbox | Never; proxy-injected placeholders only |
| Sandbox egress | Deny-all; per-skill allowlist |
| Isolation | microVM (sbx, Kata) or gVisor; never plain containers |
| Forge tokens | GitHub App installation tokens (≈1h), minimal permissions |
| Pushes | Only to `kojo/*` branches; core performs push |
| Merges | Draft PRs only; auto-merge opt-in per repo |
| Branch protection | Required; `kojo doctor` refuses to enable a repo without it |
| Instructions from content | Issue/PR text is data; only maintainers (configurable) can trigger write actions |
| Audit | Append-only log of every action, exportable |
| Budgets | Per-session and per-day spend caps |
| Day-2 changes | Versioned revisions with rollback; drafts never run in real sessions; RBAC on edit/activate; can't exceed admin-approved egress/credentials; secrets never in the dashboard |

`kojo doctor` checks: DB connectivity and migrations, driver health and isolation level, proxy enforcement (attempts a blocked egress from a test sandbox), forge app permissions, branch protection on enabled repos, model gateway reachability, budget config.

---

## 9. Observability

- **OpenTelemetry** traces for every flow (Genkit emits them natively); export to any OTLP backend.
- Metrics: sessions by status, critic pass rate per skill, attempts per task, cost/tokens per skill and repo, sandbox startup time, PR merge rate and human-edit rate.
- Session replay in the dashboard, backed by stored traces + sandbox command logs.

---

## 10. Evals

- `kojo eval <skill>` runs a skill against:
  - fixture repos with seeded bugs, and/or
  - historical closed issues with known fixing PRs (replayed at the pre-fix commit).
- Reports pass rate, attempts, cost, and diff similarity to the human fix.
- Required to pass a configurable threshold before a skill is enabled for a repo; re-run when models or skills change.

---

## 11. Local development and testing

Both sandbox drivers are tested locally with no cloud account: **Docker Sandboxes (`sbx`) on the developer's machine** and **kind** for the Kubernetes driver.

### 11.1 Local stacks

| Target | What runs | Command |
|---|---|---|
| `dev-sbx` | kōjō + Postgres in docker compose, sandboxes via local `sbx` | `make dev-sbx` |
| `dev-kind` | kind cluster with kōjō (Helm), Postgres, Agent Sandbox controller, kojo-proxy, Cilium | `make dev-kind` |

Both stacks also start:
- **Forgejo** (container) as a throwaway forge with seeded repos and issues, so forge flows run without GitHub.
- A **mock model** behind the gateway (hikyaku/Genkit) that replays recorded responses; `KOJO_LIVE_MODELS=1` switches to real providers.
- A **Slack mock** (records outgoing messages, can send events and button clicks); a real Slack workspace is optional.

### 11.2 kind specifics

- **Agent Sandbox:** install the pinned release manifest into the cluster.
- **Runtime:** kind nodes are containers, so Kata (needs VMs) isn't practical there. kind uses **gVisor** (`runsc` added to the node image and registered as a RuntimeClass) and, for quick loops, a `runc` RuntimeClass labelled `insecure-dev` that `kojo doctor` refuses outside dev mode.
- **Egress:** Cilium as the CNI (default CNI disabled in the kind config) so FQDN egress policies and the kojo-proxy path are tested for real.
- **Kata** coverage runs in a scheduled CI job on a cluster with nested virtualization or bare-metal nodes.

### 11.3 Test layers

| Layer | What | Runs on |
|---|---|---|
| Unit | Orchestrator, critic, merge policy, config revisions, skill layering, schema validation | `go test`, every PR |
| **Driver conformance** | One shared suite run against every sandbox driver: create/exec/copy/destroy, persistence across restarts, egress allow/deny, credential placeholder → injection, no secret visible inside the sandbox, TTL cleanup | `sbx` locally and on CI runners with KVM; `k8s` on kind |
| Surfaces | GitHub (recorded webhooks + API fakes), GitLab, Forgejo (live container), Slack mock | Every PR |
| End-to-end | Full flows on the kind stack: issue → reproduce → fix → draft PR on Forgejo; Slack mention → threaded reply → approval button; schedule fires; dashboard day-2 change hot-reloads and rolls back | Every PR (mock models), nightly (live models) |
| Skill evals | `kojo eval` for every built-in skill against fixture repos | Nightly + on skill changes |
| Security | Escape attempts from the sandbox, blocked egress, secret scanning of sandbox filesystems and logs, prompt-injection fixtures in issues/PRs | Nightly |

End-to-end scenarios can be written as **tamesu** tests (REST + browser), which also cover the dashboard UI.

### 11.4 CI notes

- `sbx` needs hardware virtualization: use CI runners that expose KVM (self-hosted, or hosted runners with nested virtualization). Where KVM isn't available, the `sbx` conformance job is skipped and reported, never silently passed.
- kind jobs pin the kind node image, Cilium and Agent Sandbox versions, matching the Helm chart.
- Recorded model responses live in `testdata/recordings/` and are re-recorded with `make record` when prompts change.

---

## 12. Deployment

### docker compose (single VM)

```bash
curl -fsSL https://kojo.dev/install.sh | sh   # installs kojo + sbx
kojo setup github        # opens GitHub App manifest flow, stores keys
kojo setup slack         # Slack app manifest
docker compose up -d     # kojo + postgres
kojo doctor
```

### Helm (Kubernetes)

```bash
helm repo add kojo https://charts.kojo.dev
helm install kojo kojo/kojo -f values.yaml
```

The chart installs: kōjō deployment (HA with leader election for the scheduler), `kojo-proxy`, Agent Sandbox CRDs/controller (optional, pinned version), SandboxTemplates per skill, Cilium/NetworkPolicy rules, optional bundled Postgres (or external).

---

## 13. Source repository layout

```
kojo/
├── cmd/kojo/                 # CLI + server entrypoint
├── internal/
│   ├── core/                 # orchestrator, critic, merge policy, scheduler
│   ├── surfaces/             # github, gitlab, forgejo, slack, mcp
│   ├── sandbox/              # driver interface + sbx, k8s, e2b
│   ├── proxy/                # kojo-proxy (egress + credential injection)
│   ├── store/                # postgres: queue, sessions, memory, audit
│   ├── skills/               # .factory loader, layering, validation, kit generation
│   ├── config/               # day-2 config revisions, hot reload, export/apply
│   ├── models/               # gateway client / embedded hikyaku
│   └── dashboard/            # web UI + API
├── skills/                   # official skills (all public)
├── deploy/
│   ├── compose/
│   └── helm/
├── evals/                    # fixture repos + harness
├── test/
│   ├── conformance/          # shared sandbox driver suite
│   ├── e2e/                  # tamesu scenarios against dev-kind
│   └── kind/                 # kind config, gVisor node image, Cilium values
├── testdata/recordings/      # recorded model responses
├── schemas/                  # JSON schemas for kojo.yaml and .factory files
└── docs/
```

---

## 14. Scope and roadmap

### v1

- Surfaces: GitHub, GitLab, Forgejo, **Slack**, CLI, MCP.
- Skills: triage, reproduce-bug, fix-bug, review-pr, dependency-review, daily digest.
- Drivers: `sbx`, `k8s` (Agent Sandbox + Kata/gVisor + kojo-proxy).
- Postgres-only storage, team memory, scheduler, dashboard with replay.
- Day-2 dashboard: Skills studio (draft/test/activate), live repos/schedules/models/budgets/merge policy, revisions with rollback, RBAC, `kojo config export/apply`.
- Draft PRs only; `kojo doctor`; `kojo eval`.
- docker compose + Helm.
- `make dev-sbx` and `make dev-kind` local stacks; driver conformance suite green on both.

### v2

- E2B-compatible driver.
- Risk-scored auto-merge (opt-in).
- Teams / Discord / Mattermost.
- Per-person memory.
- SDK porting skill across languages.

### v3

- Learning from maintainer feedback (review comments → memory).
- Self-improvement: factory proposes changes to its own skills/goals, validated by evals and approved by a maintainer.

---

## 15. Licensing and governance

- **License:** Apache-2.0 (maximises adoption and enterprise comfort). Alternative considered: AGPL-3.0 to deter hosted clones — rejected for v1.
- **Contributions:** DCO sign-off, no CLA.
- **Dependencies:** avoid embedding AGPL components (e.g. Daytona) — integrate only over network APIs.
- **Strands Factory code:** design is reimplemented, not forked. If any code is reused, verify the license of `strands-agents/devtools` first.

---

## 16. Risks and open questions

- **Competition:** GitHub, Google and AWS are moving into the same space; AWS could ship a managed Strands Factory. Differentiation: portability, any model, factory-as-code, scheduled maintenance.
- **Upstream maturity:** Docker Sandboxes API and Kubernetes Agent Sandbox are both early — thin drivers and pinned versions.
- **Virtualization requirements:** microVM isolation needs nested virt or bare metal; gVisor fallback limits in-sandbox Docker.
- **Cost and latency:** goal loops multiply model calls; budgets and per-skill model tiers are mandatory.
- **Prompt injection via issues/PRs:** strict separation of who can trigger write actions; content treated as data.
- **Open:** should model tiers also be switchable per skill from the dashboard, or only globally? Embed hikyaku or require it as a separate service? Default skills repo hosted by the project or vendored? How to express acceptance criteria for non-code tasks (docs, release notes)?

---

## 17. Designs added after the first build

The first build covered §1–§16. The designs below were approved after it: §17.1–§17.5 on 2026-12-04, built for 0.4.0; §17.6–§17.9 on 2026-12-05, built for 0.5.0; and §17.10 on 2026-12-06. Each is written as it was approved. Review and the security audit of the same release changed parts of each; `CLAUDE.md` records what was built where it differs, as it does for §1–§16.

### 17.1 Production errors from Sentry

Decided: an alert may open a pull request, which is always a draft and is never merged automatically. A mapping can be set to `mode: report` for a read-only session.

**Intent.** Bugs reach kōjō only when someone files an issue. A team running Sentry already knows about an error before anyone files one. An alert rule in Sentry should be able to start a session that reproduces the error and fixes it in the right repository, ending with a draft pull request that links the Sentry issue.

**Goals, non-goals, anti-goals**

- Goals:
  - Sentry issue alerts, on sentry.io and self-hosted, start sessions on a mapped repository.
  - Repeated alerts for one Sentry issue do not pile up, and error storms are bounded.
  - The outcome reaches a chat channel when asked.
- Non-goals:
  - PagerDuty and Grafana; the contract leaves room for them, and Datadog came next (§17.2).
  - Writing back to Sentry: its public API documents no way to comment on an issue.
  - Sentry `issue` webhooks (created, resolved) as triggers, and metric alerts.
- Anti-goals:
  - An attacker who can make the application throw an error, and so controls the message, gets a change merged or gets text into the instructions.
  - Personal data from events (user, IP, cookies, headers, breadcrumbs) reaches a model, the store or a pull request.

**How Sentry delivers** (docs.sentry.io, read 2026-12-04)

- **Integration.** An internal integration with "Alert Rule Action" enabled can be chosen in an issue alert rule ("Send a notification via an integration"). Each firing is a POST to the integration's webhook URL.
- **Headers:**
  - `Content-Type`;
  - `Request-ID`, unique per delivery;
  - `Sentry-Hook-Resource`: `installation`, `event_alert`, `issue`, `metric_alert`, `error`, `comment`, `seer` or `preprod_artifact`;
  - `Sentry-Hook-Timestamp`;
  - `Sentry-Hook-Signature`.
- **Signature:** the HMAC-SHA256 hex digest of the exact body bytes, keyed with the integration's client secret. The timestamp is not signed.
- **Timing:** Sentry waits 1 second for an answer and then counts a timeout.
- **The `event_alert` payload:** `action: "triggered"`, `data.triggered_rule`, and `data.event`, the whole event:
  - the exceptions, `exception.values[].{type, value, stacktrace.frames[]}`, each frame with `filename`, `abs_path`, `function`, `module`, `lineno`, `colno`, `in_app`, `context_line`, `pre_context` and `post_context`;
  - `issue_id`, `issue_url`, `web_url`, and `url` (`https://sentry.io/api/0/projects/{org}/{project}/events/{event_id}/`);
  - `title`, `culprit`, `level`, `release`, and `environment` (or the `environment` tag);
  - `tags`, `user`, `request`, `contexts` and `breadcrumbs`.

  The adapter's test payload is built from the documented example.
- **Issue details:** `GET /api/0/organizations/{org}/issues/{issue_id}/` with `Authorization: Bearer <token>`. It returns `shortId`, `title`, `culprit`, `permalink`, `level`, `status` (`resolved`, `unresolved` or `ignored`), `count` (a string), `userCount`, `firstSeen` and `lastSeen`.
- **Base URL:** configurable: sentry.io, `us.sentry.io`, `de.sentry.io`, or self-hosted.

**The contract: `internal/surfaces/alerts`.** A small package like `internal/surfaces/tracker`:

```go
type Frame struct { File, Function, Module string; Line int; InApp bool; Context []string /* pre, line, post */ }
type Exception struct { Type, Value string; Frames []Frame /* oldest first, as Sentry sends */ }
type Alert struct {
    Source, IssueID, Project, Environment, Release, Title, Culprit, Level string
    EventID, Rule, URL /* web URL of the issue */ string
    ShortID string; Count, Users int; FirstSeen, LastSeen time.Time; Status string // filled by Enrich
    Exceptions []Exception; Transaction string
}
type Delivery struct { Alerts []Alert; DeliveryID string }
type Source interface {
    Name() string
    ParseWebhook(r *http.Request, body []byte) (*Delivery, error) // verify, parse; no network
    Enrich(ctx context.Context, a *Alert) error                    // issue details through the API
    Check(ctx context.Context) error                                // credentials, for doctor
}
var ErrBadSignature, ErrIgnored error
```

Only these fields are copied out of an event. `user`, `request`, `contexts`, `breadcrumbs`, `extra`, and every tag other than release, environment and transaction are never read into an `Alert`. `alertstest.Fake` mirrors `trackertest.Fake` for the core's tests.

**The adapter: `internal/surfaces/sentry`**

- **Config** (`kojo.yaml`): `alerts.sentry: {base_url, org, client_secret, token}`, as `config.Sentry`.
  - Everything but `base_url` (default `https://sentry.io`) is required.
  - `base_url` must be https unless `dev`.
  - `server.public_url` must be https unless `dev`, as for trackers.
  - The secret and the token are redacted by `Redacted()`.
- **`ParseWebhook`** checks the signature first, in constant time. It ignores (`ErrIgnored`):
  - a `Sentry-Hook-Resource` other than `event_alert`;
  - an `action` other than `triggered`;
  - an organization other than the configured one.

  The organization and project slugs come from `data.event.url`. `DeliveryID` is `Request-ID`.
- **`Enrich`** calls the issue endpoint with a 10 s timeout and maps `shortId`, `permalink`, `status`, `count` (parsed from the string), `userCount`, `firstSeen` and `lastSeen`.
- **`Check`** calls `GET /api/0/organizations/{org}/` with the token.

**Repository mapping** (day-2 `repos`, as `config.AlertSource`):

```yaml
repos.<id>.alerts:
  - source: sentry
    project: <slug>
    environment: <name>      # optional
    skill: <name>            # optional
    mode: fix | report       # default fix
    notify: <surface:channel> # optional
    max_per_day: <0..100>    # default 10
```

It is validated in `DecodeObject` like `tickets`. Exactly one enabled match runs. No match, or several, is audited as `request.reject` (`alert_unmapped`, `alert_ambiguous`) and nothing else happens, because there is nowhere to answer.

**Flow**

1. **The route.** `POST /webhooks/sentry` reads the body and calls `ParseWebhook`:
   - a bad signature gets 401;
   - an ignored delivery gets 200;
   - any other parse error gets 400.

   Otherwise it answers 200 at once and hands each alert to `Engine.HandleAlert` on a goroutine with `context.WithoutCancel`, bounded by a semaphore of 8. When the semaphore is full the alert is logged and dropped; Sentry fires again on the next matching event. Sentry's 1-second budget is why nothing slow happens before the answer.
2. **`Engine.HandleAlert(ctx, src, alert, deliveryID)`** (`internal/core/alerts.go`):
   - It applies the mapping.
   - It deduplicates and bounds. Each check that stops the alert is a `request.reject` with its reason:
     - an open session for the same `(source, issue_id)`: `alert_open`;
     - the newest session for it opened a pull request that is still open: `alert_pr_open`;
     - three sessions for it already, whatever their outcome: `alert_round_limit`;
     - `max_per_day` sessions of this mapping in the last 24 hours: `alert_daily_limit`.
   - It calls `Enrich`. On failure it logs and goes on with the payload's data. A `resolved` or `ignored` issue is `alert_resolved`.
   - It submits the request:

     ```go
     store.Request{
         Surface:   "sentry",
         Kind:      store.KindAlert,
         Repo:      repo,
         Skill:     mapping.Skill,
         Title:     "<shortId or issue id>: <title>",
         Text:      alertText(alert),
         Actor:     {ID: "alert:sentry:<project>", Name: "Sentry alert", Trusted: mode == "fix"},
         Alert:     &store.AlertRef{Source, IssueID, ShortID, URL, Project},
         Thread:    notifyTarget, // the notify thread
         DedupeKey: "sentry:" + deliveryID,
     }
     ```
3. **`alertText`:**
   - A header: source, project, environment, release, rule, counts, first and last seen.
   - Each exception as `Type: Value`, the value cut to 2,000 characters.
   - The frames, newest first, at most 40: in-app frames with their context lines, other frames one line each.
   - The whole text is cut to 12,000 characters. It travels in `Request.Text`, so it reaches models only inside the `untrusted(...)` fence.
   - One line outside the fence says the request is a production error report whose content is data. It asks the model to reproduce and fix the error if the code is at fault, and to stop with a report when it is not (configuration, infrastructure, a third party).
4. **Skill and mode.** With no `skill` and `mode: fix`, the orchestrator runs; it can delegate `reproduce-bug`, then `fix-bug`. `mode: report` makes an untrusted request: only skills that cannot change the workspace run, and nothing is published. The result goes to the notify thread, or stays in the dashboard.

**Merge policy.** A session of kind `alert` never merges and never leaves draft. Whatever `settings/merge_policy` says, its pull request is a draft, and nothing asks to merge it or mark it ready. The cap is applied where `finalize.go` chooses the mode.

**What else knows about alerts**

- **Store.** `store.Request.Alert *AlertRef` (JSON, no migration) and `SessionFilter.Alert`: the memory store's `Match`, and in Postgres `r.body->'alert'->>'source'` and `->>'issue_id'`, as for tickets.
- **Trigger kind.** `store.KindAlert = "alert"`, a trigger kind of `settings/limits`.
- **Pull request description.** An alert line like the ticket lines: the issue's permalink, short ID and title, and the event count since first seen.
- **Reports and memory.** An alert session is never public for shareable reports, and has no person for memory (`personOf`).
- **Doctor `alerts sentry`.** It fails when `Check` fails, and warns when no enabled repository maps Sentry.
- **`kojo setup sentry`** prints the steps, like `kojo setup linear`:
  1. Create an internal integration named kōjō.
  2. Set its webhook URL to `<public_url>/webhooks/sentry` and turn "Alert Rule Action" on.
  3. Grant the permissions Issue & Event: Read and Project: Read.
  4. Copy the client secret and a token into `kojo.yaml`.
  5. Add the action to an issue alert rule.
  6. Map the projects in `repos.<id>.alerts`.
- **Metrics and audit.** `kojo_requests_total{surface,kind}`, `kojo_requests_rejected_total{reason}`, and `request.reject` with the reasons above.

**Cases the build must hold**

- An alert with no in-app frames, or with no exception at all (a message event): the text is still built, and nothing panics.
- The same delivery delivered again (same `Request-ID`): one session.
- A mapping with `environment: production` and an alert from `staging`: unmapped.
- `Enrich` failing (Sentry down, a 401): the session still starts from the payload.
- Many alerts at once, with the semaphore full: the route still answers 200 and logs the drop.
- A repository on `auto_merge`: its alert session still opens a draft.
- Text from the event reaches the model only inside the fence, and user and request data never enter an `Alert`.

**Tests**

- The adapter, against the documented payload with a signature computed in the test, and against httptest fakes of the two endpoints.
- The core, with the memory store, a fake forge backed by real git, the fake driver and mock recordings.
- The alert filter, in the store suite on memory and Postgres.

### 17.2 Datadog Error Tracking alerts

Decided: Error Tracking issues only, not every kind of monitor.

**Intent.** Teams on Datadog instead of Sentry get what Sentry users got. An error in production starts a session with the stack trace, which opens a draft pull request or, with `mode: report`, writes a report. Datadog is a second `alerts.Source` next to Sentry, so the core's alert handling applies unchanged: the mapping, bounds, trust, drafts only, follow-ups, closing-keyword defusal, and the description's alert line.

**Goals, non-goals, anti-goals**

- Goals:
  - A Datadog Error Tracking monitor (new issue, regression or high impact) starts a session, mapped by service and environment.
  - The error and its stack frames come from Datadog's API, not from the webhook body.
  - `kojo setup datadog` prints the exact webhook, header and payload to configure, and doctor checks the keys.
- Non-goals:
  - Metric, log, APM, synthetics and other monitors.
  - Datadog incidents and cases.
  - Writing back to Datadog (issue state, comments).
  - Mapping by Datadog's `git_repository_url`: the operator's mapping decides, as for Sentry.
- Anti-goals:
  - Anyone who knows the webhook URL starting work.
  - Attacker-chosen text reaching the instructions.
  - A session merging anything.

**What Datadog offers** (docs.datadoghq.com and the v2 OpenAPI description in DataDog/datadog-api-client-go, read 2026-12-04)

- **The Webhooks integration:**
  - **Delivery.** It POSTs a body the user writes as a template of `$VARIABLES`. Datadog retries 5 times, only on 5xx, and allows 15 s per request.
  - **No signature.** The options for authentication are basic auth in the URL, custom headers (JSON) that can use custom variables marked hidden, or OAuth 2.0 client credentials.
  - **Useful variables:**
    - `$ID`: the event ID;
    - `$EVENT_TYPE`: `error_tracking_alert` for Error Tracking monitors;
    - `$ALERT_ID`: the monitor ID;
    - `$ALERT_TRANSITION`: `Triggered`, `Re-Triggered`, `Recovered`, `No Data`, `Warn`, `Renotify` and others;
    - `$ALERT_SCOPE`: the comma-separated tags that triggered the alert;
    - `$ALERT_CYCLE_KEY`, `$TAGS`, `$ORG_ID`, `$LINK` and `$DATE`.
- **Error Tracking monitors** are multi alerts, intended as one per issue. The query groups `.by("issue.id")` and can group by other attributes, such as `service` or `env`. The message has `{{issue.attributes.error.*}}` variables and multi-alert variables such as `{{[issue.id].name}}`.
- **`GET /api/v2/error-tracking/issues/{issue_id}?include=samples`:**
  - **Keys.** It needs the `DD-API-KEY` and `DD-APPLICATION-KEY` headers, and the application key needs `error_tracking_read`.
  - **Host.** `api.<site>`, where `<site>` is one of `datadoghq.com`, `us3.datadoghq.com`, `us5.datadoghq.com`, `datadoghq.eu`, `ap1.datadoghq.com`, `ap2.datadoghq.com`, `ddog-gov.com` or `us2.ddog-gov.com`.
  - **Issue attributes:** `error_type`, `error_message`, `file_path`, `function_name`, `service`, `platform`, `state`, `first_seen` and `last_seen` (in ms), `first_seen_version` and `last_seen_version`, `languages`, `is_crash`.
  - **Samples.** Each sample, an `included` item, carries:
    - `error_stack`: `language`, and `frames`, each with `text` (the frame as printed), `code_snippet` (`lines`, `offset`) and `git_file_location` (`filepath`, `first_line`, `last_line`, `ref`, `repo_id`);
    - `service`, `version`, `git_commit_sha`, `git_repository_url` and `timestamp`;
    - RUM and session fields, which are left out.
  - **Choosing samples.** `filter[samples.biases]` picks them: `latest`, `git_metadata`, `trace`, `session_replay` or `exception_replay`.

**Design**

- **Config:** `alerts.datadog` in `kojo.yaml`, as `config.DatadogAlerts`:
  - `site`, one of the sites above, default `datadoghq.com`;
  - `api_key` and `app_key`, interpolated from the environment and never logged;
  - `webhook_secret`, at least 32 bytes;
  - optionally `base_url`, for tests and proxies; https unless `dev`.

  It needs an https `server.public_url`, as Sentry does. `repos.<id>.alerts` entries take `source: datadog`, and for Datadog `project` is the service name, matched without case.
- **Route.** `POST /webhooks/datadog`.
  - **Authentication.** The secret arrives in the custom header `X-Kojo-Webhook-Secret`, set through a hidden custom variable, and is compared in constant time. A wrong or missing secret gets 401 and starts nothing.
  - **Answers.** As on the Sentry route: 200 for accepted, ignored or dropped, then 401, 400 or 413.
- **Payload.** kōjō documents one template with no free text, and `kojo setup datadog` prints it:

  ```json
  {"id":"$ID","event_type":"$EVENT_TYPE","alert_id":"$ALERT_ID","transition":"$ALERT_TRANSITION","cycle_key":"$ALERT_CYCLE_KEY","scope":"$ALERT_SCOPE","org_id":"$ORG_ID","date":"$DATE"}
  ```
- **`ParseWebhook`:**
  - **What it takes.** Only `event_type: error_tracking_alert` with a `Triggered` or `Re-Triggered` transition; everything else is ignored.
  - **The scope.** It reads `issue.id:<id>`, `service:<name>` and `env:<name>` from `scope`. The monitor must group by `issue.id` and `service`, and by `env` if entries name environments. Without an issue ID or a service, the delivery is ignored, and the adapter logs once per monitor what the monitor must group by.
  - **The result.** `DeliveryID` is `$ID`, and the Alert gets:
    - `Source: "datadog"` and `IssueID`;
    - `Project`, the service, and `Environment`, the env;
    - `Rule`, the monitor ID;
    - `URL`: `https://app.<site>/monitors/<alert_id>`, or the issue's own URL if Datadog documents one.
- **`Enrich`:**
  - **The call.** Datadog's API, with a 10 s client timeout.
  - **Service check.** It refuses, as ignored and logged, an issue whose `service` differs from the scope's, ignoring case, so a scope cannot map an issue to another service's repository.
  - **What it fills:**
    - `Title`: `error_type: error_message`, or the message alone;
    - `Culprit`: `function_name` in `file_path`;
    - `Release`: `last_seen_version`;
    - `FirstSeen` and `LastSeen`;
    - `Status`: `RESOLVED` and `IGNORED` become resolved and ignored, anything else unresolved, so the core's handling of resolved issues applies;
    - `Exceptions`: one, with `Type` and `Value` from the issue and frames from the newest sample that has an `error_stack`, preferring the `git_metadata` bias, then `latest`.
  - **Frames** come from `git_file_location.filepath` and `first_line`, plus the `code_snippet` lines. `InApp` is true when the frame has a `git_file_location`. Without one, `Function` and `File` are parsed from `text` where that is cheap; otherwise the raw text goes in `Function`. Datadog's frame order is checked against Sentry's convention and converted if needed.
  - **IDs and counts.** `ShortID` is the first 8 characters of the issue ID, since Datadog has none. `Count` and `Users` stay 0: the impact is another endpoint, and it is not needed.
  - **Never read:** RUM sessions, users, replays, traces, and the event itself.
- **Core.** It needs little: anything that said "Sentry" now takes the source's display name.
  - The commit message is "Fix Datadog issue <8 chars>".
  - The actor is `alert:datadog:<service>`.
  - The docs strings and the description's alert line name the source.
- **Doctor `alerts datadog`.** `GET /api/v1/validate` checks the API key. One read-only call checks the application key and its `error_tracking_read`: a GET of an issue that does not exist answers 404 when the key is authorized and 403 when the permission is missing. Doctor also warns when no enabled repository has a `source: datadog` entry.
- **`kojo setup datadog`** prints steps and calls no API:
  - the webhook name `kojo` and the URL `<public_url>/webhooks/datadog`;
  - the hidden custom variable `KOJO_WEBHOOK_SECRET`, and the custom header `{"X-Kojo-Webhook-Secret": "$KOJO_WEBHOOK_SECRET"}`;
  - the payload above;
  - the monitor query (`error-tracking("…").source("backend").new().rollup("count").by("issue.id")…`), and `@webhook-kojo` in the monitor's message.
- **Left to the builder:** the Go type names in `internal/surfaces/datadog`, how far to parse a frame's `text` per language, and whether to check `org_id` (an optional `alerts.datadog.org_id`).

**Cases the build must hold**

- **Bad secret.** A delivery without the secret header, or with a wrong one of the same length: 401, and nothing queued.
- **Another service.** A scope whose `service:` differs from the issue's service in the API: ignored, logged, and nothing queued.
- **Other events.** `Recovered`, `Renotify`, `No Data` and event types other than Error Tracking: ignored.
- **No stack.** An issue with no sample, or a sample without `error_stack`: the session still starts, with the issue's type, message and file, and no frames.
- **Redelivery.** The same `$ID` delivered twice, as Datadog retries on 5xx: one session, through the core's delivery dedupe.

**Tests.** httptest fakes built from the v2 OpenAPI description and the webhooks docs. The assumptions not checked against a live Datadog are `$ALERT_SCOPE`'s format for a multi alert grouped by `issue.id`, and how the custom header is delivered.

### 17.3 Campaigns: one change across many repositories

Decided: a campaign pauses after a pilot of 3 repositories by default.

**Intent.** Platform teams make the same change in dozens of repositories: move to logger v3, bump a base image, rename a config key. Before campaigns, that was one `kojo run` per repository, by hand, with nothing tracking the set. A campaign is one request that becomes one session per repository, at a bounded pace, with a page that shows where each repository stands and what its pull request became.

**Goals, non-goals, anti-goals**

- Goals:
  - Choose repositories by list, team or pattern.
  - See and confirm the cost bound before anything runs.
  - A pilot that pauses for a person.
  - Bounded parallelism.
  - Survive restarts, and run once across replicas.
  - Continue, cancel all, and retry failed repositories.
  - Status, pull request state and cost for each repository.
- Non-goals:
  - One pull request spanning repositories: that is what linked repositories do.
  - Campaigns started from chat or forge mentions.
  - Scheduled campaigns.
  - Editing a campaign's task after it started.
- Anti-goals:
  - Fifty bad pull requests before anyone looks; the pilot exists for this.
  - A restart or a second replica starting a repository twice.
  - A campaign spending past the amount the person confirmed.

**What it builds on**

- **Session creation.** `POST /api/v1/sessions` builds a `store.Request` and calls `Engine.Submit`, which checks the repository is enabled and enqueues. A request's `Kind` becomes its session's trigger.
- **Dedupe.** `Store.Enqueue` returns `ErrDuplicate` for a `DedupeKey` it has seen before, which is the basis for running once across replicas.
- **History evals** are the precedent for a parent object over many sessions: one JSON row, an estimate-and-confirm flow, and polling in one process. They do not survive a restart and have no cancel-all. Campaigns must do better, so their progress is driven from the store, not from a goroutine per campaign.
- **Limits.** `settings/limits` caps running sessions per repository, team and trigger.
- **Grouping.** Repository entries have no labels: `rbac.teams.<name>.repos` is the only grouping.
- **Pull requests.** `SessionResult.PullRequests` lists a session's pull requests, and `store.PullRequest` keeps each one's state current from forge events.
- **Cancel.** `Store.RequestCancel` works per session.

**The object**

```go
type Campaign struct {
    ID, Title, Task, Skill string          // Skill optional: empty runs the orchestrator
    Inputs   map[string]string             // as POST /sessions inputs (no KOJO_ prefix)
    Selector CampaignSelector              // what the person asked for
    Repos    []string                      // resolved at creation, sorted
    Skipped  []CampaignSkip                // {Repo, Reason}: matched but cannot run (disabled, skill not allowed)
    MaxParallel int                        // default 5, 1..50
    Pilot       int                        // default 3, 0 = no pilot
    Status   string                        // pending (awaiting confirm), running, paused, done, cancelled
    Paused   string                        // why: "pilot", "cost", ""
    Estimate CampaignEstimate              // {PerSessionUSD, MaxCostUSD, Problem}, as HistoryEstimate
    MaxCostUSD float64                     // what the person confirmed
    Items    []CampaignItem                // one per repo: {Repo, Sessions []string (attempts, newest last), State, Error}
    Author, ConfirmedBy string
    CreatedAt, ConfirmedAt, UpdatedAt, EndedAt time.Time
}
type CampaignSelector struct { Repos []string; Team string; Match string } // at least one; combined as a union
```

- **Item states:** `pending`; `started` (a session exists, and its status is read from the session); `done` (its newest session is over); `failed` (it could not be submitted, with `Error`); `cancelled`.
- **What the dashboard shows** for each repository (queued, running, succeeded, no change or failed; the pull request and its state; cost) is computed when read, from the newest session and `store.PullRequest`, not stored twice.
- **Storage:** migration 5, `campaigns (id text primary key, status text not null, body jsonb not null, created_at timestamptz not null default now())`.
- **Store methods:**
  - `CreateCampaign`;
  - `GetCampaign`;
  - `ListCampaigns(filter{Status, Limit})`, newest first, 50 by default;
  - `UpdateCampaign(ctx, id, fn func(*Campaign) error)`, which runs `fn` under a row lock (`SELECT … FOR UPDATE` in a transaction) so two replicas never interleave; `fn`'s error aborts the change. The memory store uses a mutex.

  IDs come from `store.NewID("cmp")`.
- **Sessions point back** through `store.Request.Campaign` (JSON, no migration) and `SessionFilter.Campaign`.

**Creating and confirming** (operator role; `Engine.CreateCampaign`, `Engine.ConfirmCampaign`)

- **`POST /api/v1/campaigns`:** `{title, task, skill?, inputs?, repos?, team?, match?, max_parallel?, pilot?}`.
  - **Resolving repositories.** The listed repositories, plus the team's, plus the enabled repositories whose ID matches `match` (`path.Match`, for example `github/acme/svc-*`).
  - **Filtering.** Enabled repositories whose entry allows the skill are kept; the others go to `Skipped` with a reason. The request is refused when nothing remains, or when more than 500 do.
  - **The estimate,** as for history evals: the number of repositories × `settings/models` `budgets.per_session_usd`. It carries a `Problem` when there is no per-session budget or a tier has no price.
  - **The answer.** Status `pending`, audited `campaign.create`, and 201 with the campaign.
- **`POST /api/v1/campaigns/{id}/confirm {max_cost_usd}`:**
  - **Refused** when the estimate has a `Problem`, when `max_cost_usd` is below the estimate (the person must have seen the number), or when the campaign is not `pending`.
  - **Otherwise** it sets `running`, `ConfirmedBy`, `ConfirmedAt` and `MaxCostUSD`, audited `campaign.confirm`.

**Running: the feeder.** `Engine.feedCampaigns` runs on the engine's periodic loop, and once more when a campaign session ends. For each `running` campaign, inside `UpdateCampaign`:

1. **Refresh items.** An item `started` whose newest session is over becomes `done`.
2. **Spend.** The sum of the campaign's sessions' `CostUSD`. At or past `MaxCostUSD`, the campaign becomes `paused` with `Paused: "cost"`, and starts nothing.
3. **Pilot.** When `Pilot > 0` and the campaign has not been continued past the pilot, nothing beyond the first `Pilot` items starts. Once those are all `done` or `failed`, the campaign becomes `paused` with `Paused: "pilot"`.
4. **Start.** While the campaign's open sessions (queued, running, waiting) are fewer than `MaxParallel`, take the next `pending` item and `Submit` a request:
   - `Surface: "campaign"`, `Kind: store.KindCampaign`, `Repo`, `Skill`, `Inputs`;
   - `Title: campaign.Title` and `Text: campaign.Task`;
   - `Actor: {ID: author, Email: the author's email if known, Trusted: true}`: an operator made and confirmed it, as with `POST /sessions`;
   - `Campaign: id` and `DedupeKey: "campaign:<id>:<repo>:<attempt>"`.

   `ErrDuplicate` means another replica already started that item: find its session and record it. A rejection, such as a repository disabled since or a skill no longer allowed, makes the item `failed` with the reason.
5. **Finish.** When every item is `done`, `failed` or `cancelled`, the campaign is `done`, with `EndedAt`.

Because the state is in the store and starts are deduplicated, a restart or a second replica picks up where it was.

**Operating** (operator role; each audited `campaign.<verb>`)

- **`POST /campaigns/{id}/continue`:** `paused` becomes `running`. After a pilot it marks the pilot passed. After a cost pause it is refused unless the body raises `max_cost_usd` above what was spent.
- **`POST /campaigns/{id}/cancel`:** `cancelled`, with `RequestCancel` on every open session of the campaign and pending items `cancelled`.
- **`POST /campaigns/{id}/retry`:** failed items, and done items whose newest session failed, go back to `pending` with the next attempt, and a `done` campaign goes back to `running`. With nothing failed, it is refused with a clear message.
- **`GET /campaigns` and `GET /campaigns/{id}`** (viewer role): the campaign as `CampaignView`. For each item it gives the newest session's ID, status, cost and outcome, its pull request (number, URL, draft) and that pull request's `store.PullRequest` state. Totals come by state, with spend and merged pull requests.

**Pull requests.** A campaign session's pull request description gets a line naming the campaign, with a link to its dashboard page (`<server.public_url>/campaigns/<id>`), next to where the ticket and alert lines go. Branch names stay as they are.

**Limits.** `campaign` joins the trigger kinds of `settings/limits`, so `triggers.campaign.max_running` bounds all campaigns together. Team and repository limits apply as they do to any session.

**Surfaces**

- **Dashboard:** a Campaigns entry in the navigation, and two pages:
  - `/campaigns`: the list with status, progress and spend, and a New campaign dialog (title, task, skill, repositories/team/match, max parallel, pilot);
  - `/campaigns/:id`: a confirm banner with the cost bound, a table per repository (session, status, pull request and its state, cost), and Continue, Cancel and Retry.
- **CLI:** `kojo campaigns create --title --task [--skill] [--repo …] [--team] [--match] [--max-parallel] [--pilot] [--input k=v …] [--yes]`. It creates the campaign, prints the repositories, the skipped ones with reasons, and the bound, then asks to confirm unless `--yes`, as `eval --history` does. Also `kojo campaigns list`, `show <id>`, `continue <id>`, `cancel <id>` and `retry <id>`, with `--json` on list, show and create.
- **MCP:** `kojo_campaigns`, `kojo_campaign`, `kojo_campaign_create`, `kojo_campaign_confirm`, `kojo_campaign_continue`, `kojo_campaign_cancel`, `kojo_campaign_retry`.
- **API client:** a client method for each operation, in `internal/client`.

**Cases the build must hold**

- `match` and `team` overlap: each repository appears once.
- A repository disabled after the campaign was confirmed: its item fails with the reason, and the rest go on.
- A pilot larger than the number of repositories: no pause, and the campaign finishes.
- Cancel while the feeder is starting a session on another replica: no session is left running for a cancelled campaign, because the feeder re-checks the status under the lock.
- Never more than `MaxParallel` open sessions.
- Two engines on one store start each repository once.
- A new engine on the same store carries on after a restart.

**Tests.**
- The store suite on memory and Postgres, concurrent updates included.
- The core, with several repositories in a fake forge backed by real git, the fake driver and mock recordings.
- API, role and MCP coverage tests, the CLI against a stub server, and the pages in Chromium against `test/dashdev`.

### 17.4 Export to `.factory/`

**Intent.** Teams that start in the dashboard and later want their skills reviewed in git had no way to move them: `kojo config export` writes one YAML document, not the `.factory/` layout kōjō reads.

**What it does:** `kojo config export --factory <dir> --scope <scope> [--force]`

- **Flags.**
  - `--scope` is required with `--factory`: `org` or `repo:<forge/owner/name>`.
  - `--factory` and `-o/--output` are exclusive.
  - It is a flag rather than a subcommand for the claim checks, the same reason `eval --history` is a flag.
- **Source.** It reads the existing `GET /config/export` document (admin role); there is no new endpoint.
- **What it writes,** for that scope only:
  - **Skills:** `skills/<name>/<path>` for every `skill/<name>` object that is not deleted, one file per entry of its files. This is the layout the activation pull request writes and the skill loaders read.
  - **Repository scope only, `factory.yaml`:** `merge_policy:` from the scope's `settings/merge_policy`, when it exists and is not `inherit`. `trigger_permission` is left out: `.factory/factory.yaml` cannot set it, and the file would mislead.
  - **Repository scope only, `schedules.yaml`:** the scope's `schedules` object, in the form `ParseSchedules` accepts, converted if the shapes differ.
  - **Org scope:** skills only. The org's skills repository (`settings/skills_source.skills_repo`) reads `.factory/skills`, and nothing else of `.factory/` is read at org scope.
- **Paths.** Every path is checked (relative, no `..`, not absolute, no backslash) and written through `os.Root` opened on `<dir>`, which is created if missing, so nothing lands outside it.
- **File modes.** The export carries none: a file whose content starts with `#!` is written `0755`, every other `0644`.
- **Overwriting.**
  - A file that exists with the same bytes is "unchanged".
  - With different bytes the command stops before writing anything and lists the files, unless `--force`.
  - Files in `<dir>` that the export does not name are left alone.
- **Output:**
  - each file, marked `written`, `unchanged` or `replaced`;
  - the scope's objects that stay in the dashboard (everything except skills, merge policy and schedules);
  - the next steps, written to be true of the resolver: a repository scope's dashboard skills are added on top of git skills, so after the git copy is merged the dashboard copies must be deleted for git to take effect, and `settings/skills_source` decides whether git is read at all. The output says exactly that, with the commands.

**Cases the build must hold**

- Exporting into a directory that already holds a hand-edited skill file: nothing is written, and the file is named.
- A skill file path in the export like `../x` or `/etc/x`: refused, and nothing is written.
- The written directory reads back through the skill loaders into the same skill files; `factory.yaml` decodes into `skills.FactoryFile`; `schedules.yaml` parses into the same schedules.

### 17.5 A read-only fetch rule that holds (kojo-proxy and sbx)

**Intent.** Every forge adapter marks its clone credential `ReadOnly`, and kojo-proxy is meant to set it only on requests that cannot write. GitLab's and Forgejo's credential is the configured token, which can write. On sbx, sbx's own proxy injects credentials and enforced none of this.

**The bug in kojo-proxy** (all drivers but sbx). `readOnlyRequest` accepted any POST whose path ends in `/git-upload-pack`. GitLab's `POST /api/v4/projects/:id/repository/files/:file_path` and Forgejo's `POST /api/v1/repos/{owner}/{repo}/contents/{filepath}` create a file at a path the caller chooses. So `.../files/git-upload-pack`, or `x.git%2Fgit-upload-pack`, got the credential and wrote to the repository from a sandbox.

**The rule as designed.** A POST gets a read-only credential only when all of these hold, on the request URL as forwarded:

- `URL.RawPath` is empty: no escapes that change the path, and git does not escape these paths.
- The path is clean (`path.Clean(p) == p`): no `//`, no `.` or `..` segments, no trailing slash.
- It ends in `.git/git-upload-pack`. All four forges' clone URLs end in `.git`.
- No segment equals `api`, in any case: GitLab's `/api/v4`, Forgejo's `/api/v1`, GitHub Enterprise's `/api/v3`, and installs under a subpath.

GET, HEAD and OPTIONS stay as they were. Review then made `.git` optional (Go modules, Cargo and pip fetch without it) and narrowed the API test to an `api` segment followed by a version, `graphql`, `forgejo` or `packages`. The security audit of the same release replaced the rule: the credential is now set on git's fetch only (`GET …/info/refs?service=git-upload-pack` and `POST …/git-upload-pack`), and every other request goes without it. `CLAUDE.md` ("Clone credentials") describes that rule.

**sbx, as deny rules.** Measured on the real sbx v0.55.0 on macOS (2026-12-04):

- **Deny rules work.** `sbx policy deny network --sandbox ID HOST --method M [--path GLOB]` works on a kit host whose credential sbx injects. A blocked request gets sbx's own 403 with the body `Blocked by local rule for HOST:443`.
- **A deny always wins** over an allow, whatever the path, so "deny POST, allow POST to upload-pack" cannot be written. The rule has to be deny rules that match every other POST path.
- **Path globs:**
  - `?` is refused ("must not contain a query");
  - a trailing `/` and dot segments are refused ("must be canonical");
  - `**` matches zero or more segments, and `*` does not cross `/`;
  - a negated class `[!a]` matches `/`, so every negated class must also exclude it: `[!/a]`;
  - matching is case-insensitive.
- **Cost.** A rule takes about 0.4 s to add.

The rules added for each host of a `ReadOnly` credential, scoped to the sandbox:

1. `--method PUT,PATCH,DELETE` (the path defaults to `/**`).
2. `--method POST --path`, with each of:
   - `/**/api/**`;
   - `/git-u*`: a fetch path with no segment before it;
   - a last segment that does not start with `git-u`:
     - `/**/[!/g]*`, `/**/[!/][!/i]*`, `/**/[!/][!/][!/t]*`, `/**/[!/][!/][!/][!/-]*`, `/**/[!/][!/][!/][!/][!/u]*`;
     - the short segments `/**/[!/]`, `/**/[!/][!/]`, `/**/[!/][!/][!/]`, `/**/[!/][!/][!/][!/]`;
   - a segment before a `git-u*` one that does not end in `.git`:
     - `/**/*[!/t]/git-u*`, `/**/*[!/i]t/git-u*`, `/**/*[!/g]it/git-u*`, `/**/*[!/.]git/git-u*`;
     - `/**/[!/]/git-u*`, `/**/[!/][!/]/git-u*`, `/**/[!/][!/][!/]/git-u*`.

What gets through on sbx is GET, HEAD, OPTIONS, and a POST to a path whose last segment starts with `git-u` right after a `.git` segment, outside any `api` segment. No forge has a writing endpoint of that shape; kojo-proxy's rule is the exact one.

**How the sbx driver applies the rules**

- **Generated, not hand-written.** A pure function, `readOnlyRules()`, produces the rules. It is tested against a small glob matcher that implements the semantics measured above, with the same request table as kojo-proxy's rule.
- **When.** In `Create`, right after `sbx create` succeeds and before the secrets are stored, with the usual cleanup on failure.
- **`ApplyPolicy`** tracks rule IDs per host in the driver's state file. It adds rules for a host that became read-only and removes them for one that no longer is.
  - A rule ID is parsed from the `Added rule <uuid>` output.
  - Rules are removed with `sbx policy rm network --sandbox ID --id <uuid>`, because removing by resource did not remove HTTP rules.
- **Recorded assumptions.** `internal/sandbox/sbx/assumptions.go` records what the driver assumes: deny precedence, the glob semantics and the 403 body.

**Cases the build must hold**

- A POST path with percent-escapes (`%2F`, `%2e`) reaching kojo-proxy: the credential is refused.
- A GitLab project in a subgroup (`/group/sub/project.git/git-upload-pack`): it still fetches under both rules.
- `ApplyPolicy` called twice with the same read-only credential adds no duplicate rules, and withdrawing the credential removes them.
- A live check against the real sbx (`TestRealReadOnlyCredential`):
  - a GET carries the credential;
  - writes, the GitLab files API path, a fetch path without `.git`, and `git-receive-pack` get sbx's 403;
  - a fetch path reaches the upstream.

### 17.6 Fixing red CI beyond kōjō's own pull requests

Decided:
- A failed check on the default branch starts a fix only where an operator turned it on, and the fix is always a draft.
- On a person's pull request, kōjō commits to their branch when the pull request's author asks, or when the pull request carries the label `kojo:commit` added by someone with `trigger_permission`. Any other mention stacks a pull request on theirs, as before.

**Intent.** Follow-ups fix failed checks on kōjō's own pull requests only. Two cases still need a person:
- The default branch goes red and stays red until someone notices.
- A person asks kōjō to fix their pull request and gets a second pull request stacked on theirs, which they must merge into their branch.

**Goals, non-goals, anti-goals**

- Goals:
  - A red default branch gets a draft fix without anyone asking.
  - A person's own pull request gets kōjō's commits on its branch when they want them.
  - With the label on, failed checks on that pull request get fix rounds, as on kōjō's pull requests.
- Non-goals:
  - Fixing checks on release or other long-lived branches.
  - Pushing to a fork's branch.
  - Starting work from a "label added" event.

    The label is read when a mention or failed check arrives, as plan-first reads its label, because no adapter handles label events today.
- Anti-goals:
  - kōjō pushing to a branch nobody asked it to touch.
  - A core bug letting a push reach any branch other than the one pull request's head.
  - Fix sessions piling up behind a flaky or long-red branch.
  - Text from CI output reaching the instructions.

**What exists**

- **The event.** Every adapter turns a CI failure into `forge.EventCheckFailed`:
  - **GitHub:** `check_run` and `check_suite`. Both fire for one failure.
  - **GitLab:** a failed pipeline.
  - **Forgejo:** `workflow_run` and `action_run_failure`. Its `status` event carries no branch.
  - **Bitbucket:** a failed commit status.

  The event carries the branch (`Ref`), the commit and, when the forge says so, the pull request number. Nothing marks the default branch: the core compares `Ref` with the repository's default branch, as the push path does.
- **Today's handling.** A failure that is not a follow-up runs `auto.check_failed`, with the trust of the event's actor.
  - **GitHub** uses the webhook's `sender`.
  - **GitLab** uses the pipeline's `user`, and **Forgejo** the run's trigger user. That is normally the person who pushed, so the session can be trusted and publish under the merge policy, with no draft cap.
- **Follow-ups.**
  - The code is `checkFollowUp`, `mentionFollowUp` and `loadFollowUp`, in `internal/core/followup.go`.
  - A follow-up clones `refs/heads/<branch>` and pushes with `CommitFiles(forge.WithExpectedHead(…))`.
  - `loadFollowUp` refuses any branch that is not `kojo/*`, and so does every adapter's `checkBranch`. `test/security` holds that branch rule.
- **Pull requests.** `forge.PullRequest` has no head repository and no fork flag. A mention on someone else's pull request clones `refs/pull/N/head` and opens a pull request based on their branch.
- **The default branch's head** is already returned by `GetRepo`, so no new forge method is needed for it.
- **`forge.WithPullRequest(ctx, isPR bool)`** already exists. It says whether a number names an issue or a pull request, so the push below needs a context key of its own.

**A. The default branch goes red**

- **Config.** `repos.<id>.follow_up.default_branch: true` (operator; default off).
- **Intake.** When an `EventCheckFailed` arrives:
  - **Matching.** It is not a follow-up on kōjō's pull request. Its `Ref` is the repository's default branch, and its commit is that branch's current head, from `GetRepo`.
  - **With the setting off,** today's `auto.check_failed` path is unchanged, so an upgrade changes nothing. With it on, this path replaces that one for the default branch.
  - **One fix at a time.** If an earlier fix session for this repository is open, or its pull request is still open, the event is audited `request.reject` with `red_open` and nothing else happens.
  - **Stale events.** A commit that is not the head any more is `red_stale`.
  - **After a declined fix.** When a fix pull request was closed without merging in the last 24 hours, and no commit since has made the branch green, the event is `red_declined`. A flaky or long-red branch then gets at most one draft a day.
  - **The request:**
    - Kind `store.KindBranchRed = "branch_red"`, a new trigger kind of `settings/limits`.
    - Skill `auto.check_failed`, else the orchestrator.
    - Actor `ci:<default branch>` with `Trusted: true`: the operator's setting is the trust, as with alerts. The request has no person.
    - `DedupeKey branch_red:<repo>@<sha>`, so GitHub's two events make one session.
  - **The text** holds the check's name, link and failure output from `CheckRuns(sha)`. It travels as `Request.Text`, inside the `untrusted(...)` fence.
- **Session start.** It reads the default branch's head and its checks again. If no check of the head fails, the session ends `succeeded` with outcome `already_green` and changes nothing; that covers a flaky test and a hand fix. Otherwise it clones the head.
- **Result.** A draft pull request against the default branch. It is never merged, never marked ready and never asked about, whatever the merge policy says, using the same cap as alerts. The description names the failed check (linked) and the red commit. A round the critic rejected is still a draft; it is never pushed anywhere else.
- **Rounds on the draft.** Failed checks on the fix's own draft start no rounds, as with alerts: its actor `ci:<branch>` has no permission to borrow. A trusted person's mention on it is a follow-up, as on any kōjō pull request.

**B. Commits on a person's pull request**

- **When a mention commits to the branch.** A trusted mention (the author has `trigger_permission`) on an open pull request that is not kōjō's commits to that pull request's own branch when both of these hold:
  1. The mention's author is the pull request's author, or the pull request has the label `repos.<id>.follow_up.label` (default `kojo:commit`) and the label was added by someone with `trigger_permission`.
     - **Reading the label.** The labels are read through `GetIssue(WithPullRequest)`. Who added the label comes from a new read-only forge method, `LabelAddedBy(ctx, repo, number, label)`: GitHub's issue timeline `labeled` events, GitLab's resource label events, Forgejo's issue timeline.
     - **Why the adder matters.** On GitHub anyone with triage access can add labels, and on GitLab a Reporter can. A label added by someone without `trigger_permission` does not count.
     - **Bitbucket.** Its pull requests have no labels, so there only the author's own mention commits to their branch.
  2. The branch is eligible:
     - the pull request is open;
     - its head repository is the base repository, not a fork;
     - its branch is not the default branch;
     - its branch is not the base of another open pull request (a `develop` or release branch);
     - `BranchProtection` does not report the branch protected.

  Otherwise it stacks, as today. When a reason other than the label kept it from committing, the acknowledgement says which one.
- **Forks.** `forge.PullRequest` gains `HeadRepo` (`owner/name`) and `Fork bool`, filled by every adapter and by the fake. A pull request whose head repository is unknown counts as a fork.
- **The request** is a follow-up: `Request.FollowUp` with `Trigger: "mention"`, `Branch: <head branch>`, and a new `Foreign: true` saying the branch is not kōjō's.
  - `loadFollowUp` accepts a branch outside `kojo/*` only when `Foreign` is set.
  - At session start it checks eligibility again: open, same head branch, not a fork, not protected.
  - The session clones `refs/heads/<branch>` at its current head.
- **The push** is `CommitFiles(forge.WithExpectedHead(ctx, head), forge.WithTargetPullRequest(ctx, number), repo, branch, …)`. `WithTargetPullRequest` is a new context key.
  - Every adapter's `checkBranch` accepts a branch outside `kojo/*` only when the context names a pull request and an expected head.
  - The adapter then reads that pull request itself and refuses (`forge.ErrBranchRefused`) unless:
    - it is open;
    - its head branch is exactly `branch`;
    - it is not from a fork;
    - `branch` is not the default branch.

    So a mistake in the core cannot push to any other branch.
  - The fake forge does the same. `test/security`'s branch rule gains these cases.
  - A moved branch behaves as in follow-ups: nothing is pushed, both commits go in a comment, and the session ends `branch_moved` with no retry.
- **The merge policy** governs merging and marking ready, which kōjō never does on a person's pull request. So the push does not wait for an `ask` approval, and a high risk score does not stop it. The author asked, or someone allowed to trigger work added the label, and the pull request's own review still applies. The round's comment states the risk.
- **What kōjō never does on a person's pull request:**
  - merge it;
  - change its draft state, title or description;
  - push a round the critic rejected.

  Each round ends with a comment on the pull request: what changed (the commit), the critic's verdict and the risk. A rejected round's comment says what was tried, and nothing is pushed.
- **Rounds.** `follow_up.max_rounds` per pull request applies, counted as for kōjō's pull requests.
- **Failed checks on a labeled pull request.** With `follow_up.checks` on and the label present, a failed check on the pull request's current head starts a round, as for kōjō's pull requests: once per commit, not while a session on it is open, and bounded by `max_rounds`.
  - **Trust** is borrowed from whoever added the label. Their permission is read again at each round and must meet `trigger_permission`; otherwise nothing runs (`request.reject`). This also covers Dependabot's and Renovate's pull requests, once a maintainer labels them.
  - **An author's own mention** without the label does not turn check rounds on.
- **Memory.** A mention's session has the mention author as its person. A check round has none.

**Cases the build must hold**

- A fork's pull request: it stacks, and the acknowledgement says why.
- A mention by someone other than the author, with no label: it stacks, as today.
- The branch moves between the read and the push: nothing is pushed, and the session ends `branch_moved`.
- An adapter refuses `CommitFiles` to a branch outside `kojo/*` in each of these cases:
  - without a pull request in the context;
  - with a pull request whose head is another branch;
  - with a closed pull request;
  - with a fork's pull request;
  - to the default branch;
  - without an expected head.
- GitHub's `check_run` and `check_suite` for one red commit: one session.
- A red commit that is no longer the head: `red_stale`.
- A second red commit while a fix is open: `red_open`.
- The head is green again at session start: `already_green`, and no pull request.
- A labeled pull request whose labeler lost write access: a failed check starts nothing.
- A label added by someone with triage access only: a mention by someone other than the author stacks, and failed checks start nothing.
- A `develop` → `main` pull request whose `develop` is protected, or is the base of another open pull request: it stacks.
- A fix pull request closed unmerged, then another red commit within 24 hours: `red_declined`.
- `kojo:commit` on a Bitbucket pull request: there are no labels, and only the author's mention commits.
- CI output reaches models only inside the fence.

### 17.7 Two skills: `write-tests` and `docs-sync`

Decided:
- `write-tests` counts as done when:
  - only test files change;
  - the tests pass;
  - when the change alters behaviour, at least one new test fails on the code from before the change.
- `docs-sync` counts as done when:
  - only documentation changes;
  - an optional docs check passes;
  - a judge confirms each edit follows from the code.

  "Nothing to update" is a success.

**Intent.** Two cheap, frequent chores for people reviewing a pull request:
- Tests for the lines it touched.
- Docs that still describe the code.

Both run on a pull request. Their commits follow §17.6 B: they go on the person's branch when the author asked or the label is on, and are stacked otherwise. A run started by `auto.pr_opened` has no asker, so only the label puts its commits on the branch. `docs-sync` also runs after a merge.

The skills do not depend on §17.6 B being built: routing is decided at intake, so until it is built they stack.

**Goals, non-goals, anti-goals**

- Goals:
  - Tests that see the change.
  - Docs edits that are true of the code.
  - Both skills verified by the goal critic, not only by a judge.
  - Eval cases, a docs section each, and the two critic additions below.
- Non-goals:
  - Coverage measured by each language's coverage tool.
  - Writing a changelog.
  - Docs in another repository.
- Anti-goals:
  - Tests that pass whatever the code does.
  - A `write-tests` run that "fixes" the code under test.
  - Docs that name commands, flags or keys that do not exist.

**What the core gains besides the critic**

- **`auto.<event>` takes a skill or a list of skills.** Each skill starts its own session, so a repository running `review-pr` on `pr_opened` can add `docs-sync`. The JSON Schema and the docs change accordingly.
- **No loops on kōjō's own pushes.** A `pr_updated` event whose actor is kōjō's own bot account starts nothing, so `auto.pr_updated: [docs-sync]` cannot loop on kōjō's own push.
- **The judge reads the pull request.** For a pull-request session, the judge also gets the pull request's diff, clipped to 60 KiB, inside the `untrusted(...)` fence. Today it sees only the session's own diff, which cannot show whether tests or docs follow the pull request's change.

**What the critic gains**

1. **`allowed_paths: [<glob>…]`,** a constraint next to `forbidden_paths`, with the same doublestar globs and the same `${VAR}` expansion. Every changed path must match at least one entry: added, modified, deleted, and both sides of a rename.
   - The entry `@tests` matches what `eval.IsTestPath` matches. Move that function to a package the core and `internal/eval` can both import (for example `internal/testpaths`).
   - Leave `merge.go`'s own `isTestPath` as it is: changing it would change risk scores.
2. **`on_base: true`,** a check option. The critic runs the check against the code from before the pull request, with the session's changes on top, in the workspace itself. That way installed dependencies, virtualenvs and generated files are still there; a separate worktree would lack them, and the new tests would fail for setup reasons:
   - It takes the files the pull request changed that the session did not change.
   - It checks them out at the merge base, and deletes the ones the pull request added.
   - It runs the check with `KOJO_ON_BASE=1`.
   - It restores those files from `HEAD`, the pull request's head; the workspace started there, and the session changed none of them.
   - It checks that the tree is the one from before the check, and fails the goal as an error if not.

   With `expect_failure: true`, this means "fails without the change".
   - **The merge base.** For a pull-request session whose skill has an `on_base` check, the core fetches the base branch (up to 200 commits, as follow-ups do) and finds the merge base. It records it in the checkpoint, and sets `KOJO_PR_BASE` for `exec` and for checks.
   - **When there is no base.** On a session without a pull request, an `on_base` check is reported skipped. Today the critic counts a skipped check as passed.
     - When the check has a value (its `skip_if_unset` variable is set) but no merge base was found, it is reported `unverified`. The result then publishes only as a draft, as when the critic rejects, with the reason in the description. This happens with a pull request deeper than the clone, or a base branch that moved more than 200 commits.
     - The core first fetches the pull request's `BaseSHA` and enough of the head's history to find the merge base, before giving up.

**`write-tests`**

- **Front matter:**
  - the same `model_tier` and kit as `fix-bug` (including `needs_docker`);
  - tools `get_pr`, `get_pr_diff`, `get_issue`, `read_file`, `list_files`, `search`, `write_file`, `edit_file`, `exec`, `git_diff`, `memory_search`, `set_output`;
  - outputs `TEST_CMD` and `NEW_TESTS_CMD`.
- **The instructions:**
  - Read the pull request's diff, and find the changed lines that are not tests.
  - Write tests in the repository's own framework and style, next to its existing tests.
  - Never edit code outside test files.
  - Set `TEST_CMD` to the command that runs the affected tests.
  - When the pull request changes behaviour (a feature or a fix), set `NEW_TESTS_CMD` to a command that runs only the new tests.
  - When it does not (a refactor), leave `NEW_TESTS_CMD` unset and say in the report why behaviour is unchanged.
- **`goals.yaml`:**
  - `max_attempts: 3`.
  - Check "tests pass": `run: ${TEST_CMD}`.
  - Check "new tests pass": `run: ${NEW_TESTS_CMD}`, `skip_if_unset: true`. Without it, `NEW_TESTS_CMD=false` would pass the next check.
  - Check "new tests see the change": `run: ${NEW_TESTS_CMD}`, `on_base: true`, `expect_failure: true`, `skip_if_unset: true`.
  - Constraints:
    - `allowed_paths: ["@tests"]`;
    - `forbidden_paths`: the CI files `fix-bug` forbids;
    - `max_changed_lines: 600`.
  - Judge rubric:
    - the tests exercise the lines the pull request changed;
    - the assertions are specific (no tautologies, no snapshot of everything);
    - the tests follow the repository's existing framework and style;
    - no existing test was weakened or skipped;
    - when `NEW_TESTS_CMD` is unset, the report explains why the change keeps behaviour, and the diff agrees.
- **Without a pull request** (`kojo run --skill write-tests` with a task naming code): it writes tests for what the task names, and the `on_base` check is skipped.

**`docs-sync`**

- **Front matter:**
  - a cheaper tier than `write-tests`;
  - tools `get_pr`, `get_pr_diff`, `read_file`, `list_files`, `search`, `write_file`, `edit_file`, `exec`, `git_diff`, `memory_search`;
  - a kit without Docker.
- **`goals.yaml`:**
  - `max_attempts: 2`.
  - Check "docs check": `run: ${DOCS_CHECK_CMD}`, `skip_if_unset: true`. The value comes only from a request input or a repository's override of the skill, on purpose: a value the model chose could be `true`.
  - Constraints:
    - `allowed_paths: ["**/*.md", "**/*.mdx", "**/*.rst", "**/*.adoc", "docs/**"]`;
    - `forbidden_paths: ["CHANGELOG*", "**/CHANGELOG*", ".factory/**", ".github/**", ".gitlab/**", ".forgejo/**"]`. Release tools write changelogs, and kōjō's own instructions and the forge templates are not documentation of the code.

    A repository that keeps docs elsewhere overrides the skill in `.factory/skills/docs-sync/`.
  - Judge rubric:
    - each edit follows from a change in the pull request's code;
    - every command, flag, config key and path the edits add or rename is spelled as the pull request's diff spells it;
    - docs unrelated to the change are untouched;
    - when nothing needed updating, the report says what was checked.
- **Triggers:**
  - a mention or `auto.pr_opened` on a pull request;
  - `kojo run --pr N --skill docs-sync`;
  - after a merge, through `repos.<id>.on_merge: [{skill: docs-sync, repos: [<itself>]}]`.

  Make `on_merge` accept the repository itself, which it refuses today, and give that session the merged pull request's number, so `get_pr_diff` reads what merged.
  - That session clones the default branch and opens its own pull request against it. This needs its own path: a session with a pull request number clones `refs/pull/N/head` and targets that pull request's branch today.
  - A pull request that an `on_merge` session opened starts no `on_merge` session when it merges, as pull requests from follow-ups already do not. So merging a docs pull request cannot loop.

**Evals** (at least two cases each, with hand-written mock recordings):
- **`write-tests`:**
  - a pull request that adds behaviour with no test, where the new test must fail on the base;
  - a refactor, with `NEW_TESTS_CMD` unset and the tests passing.
- **`docs-sync`:**
  - a pull request that renames a CLI flag the README still names;
  - one where nothing needs updating.
- **The harness.** `on_base` needs a base commit in the fixture. The case's seeded pull request diff (`pr-N.diff`) is reverse-applied to the fixture repository to make the base commit, and the fixture repository is the pull request's head.

**Docs and lists to update:**
- the skills table in `built-in-skills.md`;
- the changing-code page;
- the landing page's skill lists;
- the fixtures table in `evals.md`;
- `sandboxes.md`'s `needs_docker` list;
- the skills page's goal reference (`allowed_paths`, `on_base`);
- `TestBuiltinSkillsLoad`'s list;
- `CLAUDE.md`'s "Skills beyond §14".

**Cases the build must hold**

- A `write-tests` run that edits a non-test file fails `allowed_paths`.
- A renamed file whose old path is not allowed fails.
- An `on_base` check with no merge base is reported skipped, not passed.
- New tests that pass on the base, while `NEW_TESTS_CMD` is set, fail the goal.
- A `docs-sync` edit to `CHANGELOG.md` fails the goal.
- `NEW_TESTS_CMD=false`: the "new tests pass" check fails.
- New tests that fail on the base only because a dependency is missing: they cannot, because the check runs in the same workspace.
- An `on_base` check whose tree is not restored afterwards: the goal fails as an error.
- `auto.pr_updated: [docs-sync]`, and kōjō pushes to the branch: no new session.
- After a merge, `docs-sync` opens a pull request against the default branch, and its merge starts no further `docs-sync`.
- A pull request needing no docs change ends with no change and a report.

### 17.8 Limits for the install's month, skills and people

Decided:
- An install-wide monthly limit.
- Limits per skill, on spend only.
- Limits per person, on spend and running sessions, with a `default` entry for everyone who has no entry of their own.
- `kojo limits` to read them, and `kojo limits set|unset` to edit them.

**Intent.** Platform teams run campaigns and open kōjō to many people. Today's limits bound teams, repositories and triggers. Three gaps remain:
- nothing bounds a month for the whole install;
- nothing bounds one expensive skill;
- nothing stops one person from using up a team's budget or every worker.

**Goals, non-goals, anti-goals**

- Goals: the three limits; their usage on the API, the MCP tool, the Overview and `/settings/limits`; a CLI; doctor warnings.
- Non-goals:
  - `max_running` per skill. A session's skill is often unknown until the orchestrator delegates, so a claim cannot count it.
  - Limits in a repository's `factory.yaml`.
  - Alerts when a limit is near.
- Anti-goals:
  - A session counted against the wrong person.
  - People's spend shown to everyone who can open the dashboard.
  - A limit that silently passes because a key did not match.

**What exists**

- `settings/limits` (`internal/config/limits.go`) holds `teams`, `repos` and `triggers`.
- The install's daily cap is `settings/models` `budgets.per_day_usd`.
- `over` (`internal/core/limits.go`) checks in this order: install day, team, repository. It is called by `budgetWait` at start and `overBudget` at each model call.
- **Spend.** `SpendByRepo` sums `steps.cost_usd` by session repository. A cached month base is re-read hourly.
- **Caps.** `ClaimWithin` takes `store.Caps` and serializes capped claims with an advisory lock.
- **What sessions record.**
  - `sessions` has `repo`, `trigger` and `actor` (the actor's ID), but no person and no skill.
  - The model steps of a skill are named by purpose: `subagent:<skill>`, `judge:<skill>`, `plan:<skill>`.
  - `PersonKey` (`internal/core/memory.go`) makes `email:<addr>`, or `<surface>:<id>` when there is no email. Admins join logins in `settings/memory.identities`.

**Design**

- **The install's month:** `settings/models` `budgets.per_month_usd` (a calendar month, UTC), checked right after the install's day.
  - `LimitsReport.Install` gains `PerMonthUSD`; the month's spend is already summed.
  - Doctor warns when the daily limit is at or above the monthly one.
- **Skills:** `settings/limits` `skills.<name>: {per_day_usd, per_month_usd}`. `max_running` there is a validation error that names this design's reason.
  - **Spend.** `Store.SpendBySkill(ctx, from, to)` sums the cost of steps named `subagent:<skill>`, `judge:<skill>` or `plan:<skill>`. Orchestrator, risk and lesson calls count against no skill.
  - **Checks.** `generate` checks the skill named by the call's purpose after the install, team and repository checks.
  - **Over the limit.** That subagent stops with `budget reached: skill <name> …`. The orchestrator gets the delegate's failure, which says the skill is over its limit, and may go on with other skills.
  - **A stopped skill counts as failed.** It gets a `SkillResult` that did not pass, whether the subagent or its `judge:<skill>` call crossed the limit. So the session publishes at most a draft and never merges, as when the critic rejects. Its changes stay in the workspace and are delivered with the report, as when a session reaches its own per-session cap.
  - **Dry runs and self-improvement.** Evals, skill tests, history evals and self-improvement sessions do not count toward skill limits and are never stopped by them, so a skill over its limit can still be measured and improved. They are still bounded by the install, team and repository limits.
  - **Sessions started for the skill** (`Request.Skill`) wait at start through `budgetWait`, like other limits.
- **People:** `settings/limits` `people.<key>: {per_day_usd, per_month_usd, max_running}`.
  - **Keys.** A key is an email (`alice@example.com`) or `<surface>:<id>` (`github:alice`), in the form `PersonKey` gives without its `email:` prefix.
    - An API token is a person, `token:<name>`. A CI pipeline's token can get an entry of its own.
    - `people.default` applies, as a whole entry, to every person without an entry of their own. A person with an entry uses only that entry: a field it leaves out is unlimited, so `alice@example.com: {}` exempts Alice.
  - **Whose session.** A session has a person when a person asked for it: kinds mention, chat, manual, campaign (its creator) and ticket.
    - The person is computed at intake with `PersonKey` and `settings/memory.identities`, whether or not personal memory is on.
    - It is stored in the new `Request.Person`, and in a new `sessions.person` column (migration 7, `text NOT NULL DEFAULT ''` like `repo` and `trigger`, indexed) written by `Enqueue`. It is not nullable, because `NOT (person = ANY(…))` on NULL would hold every session without a person.
    - Sessions from events, schedules, alerts and red branches have no person and count against no one.
    - Changing `identities` later does not re-key past sessions.
  - **Spend.** `Store.SpendByPerson(ctx, from, to)`, with the same month cache as repositories.
  - **Caps.** `store.Caps` gains `People map[string]int` and `PersonDefault int`. Under the advisory lock, the Postgres claim counts running sessions by person and excludes every person at their cap, or at the default when they have no entry of their own (`NOT (person = ANY($capped))`). Sessions without a person are never held by it. The memory store does the same.
- **Privacy of holds and stops.** A person's hold or stop is worded without the person's key or amounts: "held: its requester's running-session limit", "stopped: its requester's daily limit was reached". Viewers see the held reason in session lists, and a stop reason is written into the pull request description, which may be public.
- **Order of checks:** install day, install month, team, repository, skill, person. `BudgetHold.Scope` gains `skill` and `person`. `kojo_budget_waits_total` and `kojo_budget_stops_total` get `limit="skill"` and `limit="person"`.
- **Validation:**
  - skill names follow the skill name rules;
  - person keys are an email or `<surface>:<id>`;
  - `default` is reserved;
  - every amount is non-negative;
  - `max_running` is 0 to 10000.
- **API and MCP:** `GET /api/v1/limits` gains `install.per_month_usd`, `skills` and `people`.
  - `people` is filled for the operator role and up, and left empty for viewers, because it names people's spend.
  - It lists everyone with an entry, plus anyone with spend this month, capped at 200 rows, with the most spent first.
  - MCP `kojo_limits` returns the same.
- **Dashboard:**
  - `/settings/limits` gains Skills and People panels, people with a Default row.
  - The models settings form gains the monthly budget.
  - The Overview's Limits section shows skills and, for operators, people.
- **CLI:**
  - `kojo limits [--json]` prints the report as tables: install, teams, repositories, skills, people and triggers.
  - `kojo limits set <team|repo|skill|person|trigger> <name> [--per-day USD] [--per-month USD] [--max-running N]` edits `settings/limits` (admin).
  - `kojo limits set install [--per-day USD] [--per-month USD]` edits `settings/models` budgets (operator).
  - `kojo limits unset <kind> <name> [--per-day] [--per-month] [--max-running]` removes the fields named, or the whole entry when none are named.
  - Both edit commands read the object, change it, and write it back with the revision they read.
    - The config API has no concurrency check today: the last writer wins. `PUT /config/object` gains an optional `base_revision`, and when the active revision is another one it answers 409 through `store.ErrConflict`.
    - The CLI sends `base_revision`, and on a 409 says to try again. The dashboard keeps writing without it, as today.
  - Client methods: `Limits`, `ConfigObject` and `PutConfigObject`.
- **Doctor `limits`** also warns about:
  - a skill limit naming a skill that does not resolve;
  - a malformed person key;
  - a person's limit above `people.default` (allowed, but worth seeing).
- **Docs:**
  - `models.md`'s limits section;
  - `manage/objects.md`'s `settings/limits` and `settings/models` examples, which are tested;
  - the CLI page;
  - a retaken screenshot of `/settings/limits`;
  - `CLAUDE.md`'s known limits line, which this replaces.

**Cases the build must hold**

- A session whose request names no skill: skill limits apply only to its subagents' calls.
- A skill limit reached mid-session: that subagent stops, other skills still run, and the report says why.
- A person with no entry: `people.default` applies. With no default either, nothing applies.
- A person capped at 1 running session: their second queued session is held while other people's sessions are claimed.
- A GitHub mention whose login `identities` maps to an email: counted under the email.
- A session from an `issue_opened` event: counts against no person.
- Two kōjō replicas claiming at once: a person's cap is never exceeded (the advisory lock).
- A viewer's `GET /limits`: no people rows.

### 17.9 Repository settings edited in kōjō go to the repository

Decided:
- A repository that keeps a setting in `.factory/` gets edits to it as a pull request, which takes effect when it merges.
- A repository without the file keeps edits in kōjō, as before. Moving it to git is a deliberate step: a "Move to the repository" button and `kojo config export --factory --pr` open one pull request that creates the files.

**Intent.** Two objects at repository scope come from files:
- `.factory/factory.yaml` gives `settings/merge_policy`.
- `.factory/schedules.yaml` gives `schedules`.

Before this design, an edit to either from the dashboard, the API, MCP or `kojo config apply` was saved only in kōjō.
- **Undone silently.** `SyncRepo` (`internal/skills/resolver.go`) copies the files into the scope on every push and before a session's first attempt (not dry runs). So the next one silently undid an edit to an object the file holds.
- **What `SyncRepo` writes.** It applies the merge policy's defaults, and replaces `trigger_permission` with the org's.
- **When the file has no `merge_policy` key,** `SyncRepo` leaves a dashboard-set merge policy alone, so that case was never undone.
- **`factory.yaml` holds only `merge_policy`:** it is decoded strictly into `skills.FactoryFile`. Skills already work the right way: activating a skill kept in git opens a pull request (`openSkillPR`, `internal/dashboard/skills.go`).

**Goals, non-goals, anti-goals**

- Goals:
  - An edit to a git-managed setting becomes a pull request that changes only that setting in the file.
  - Comments and key order are kept.
  - A second edit while the pull request is open adds to it.
  - The dashboard and the CLI show the pending pull request.
  - A repository moves to git in one step.
- Non-goals:
  - Org-scope settings: no repository file holds them.
  - `repos.<id>` entries, which are the operator's and live in the org-scope `repos` object.
  - Skills: they already open pull requests.
  - A way to bypass the pull request. `SyncRepo` would undo it; an urgent change is a merged pull request.
- Anti-goals:
  - An edit that looks saved but is undone later.
  - kōjō pushing to the default branch.
  - A pull request that rewrites a file people formatted by hand.
  - A file that no longer parses.
  - `trigger_permission` reaching `factory.yaml`, which cannot set it.

**When an object is git-managed.** Read at the default branch's head when the edit is made, through the same `ReadRepo` `SyncRepo` uses:
- `settings/merge_policy` at a repository's scope is git-managed when `.factory/factory.yaml` exists and has a `merge_policy` key. Without the key, `SyncRepo` already leaves a dashboard setting alone, so that case keeps today's behaviour.
- `schedules` is git-managed when `.factory/schedules.yaml` exists.

A file that exists but does not parse refuses the edit (422) with the parse error: fix the file in git first.

**One path for every writer: `core.Engine.ProposeFactoryChange`**

```go
type FactoryProposal struct {
    Repo, Object string          // repository id; config.ObjMergePolicy or config.ObjSchedules
    Content      json.RawMessage // the new object, as PUT /config/object takes it
    Actor, Message string        // who asked (identity(r).Actor()), their note
}
type FactoryResult struct {
    GitManaged bool
    PullRequest *forge.PullRequest // set when GitManaged
    Updated     bool               // an open pull request got a new commit
}
func (e *Engine) ProposeFactoryChange(ctx context.Context, p FactoryProposal) (*FactoryResult, error)
```

- **Validation first.** The content is validated as the config manager validates a put.
- **`trigger_permission`** is never written: `factory.yaml` cannot set it, and `SyncRepo` replaces it with the org's.
  - A proposal is refused (409) when the repository's live `trigger_permission` differs from the org's. After the merge, `SyncRepo` would quietly loosen or tighten it. The message says to set it at the org, or remove the repository's override first.
  - A proposal that changes only `trigger_permission` is refused for the same reason.
- **The branch.** Each proposal names its branch `kojo/config-merge-policy-<id>` or `kojo/config-schedules-<id>`, where `<id>` is short and random.
  - **The pending pull request** is the open pull request from kōjō whose head has that prefix, found through `ListPullRequests`.
  - **When there is one,** the new file is built from its branch's head, and committed there with `CommitFiles(WithExpectedHead(head))`. A moved head is retried once, after reading again.
  - **When there is none,** a new branch is created at the default branch's head, the commit is made, and a pull request is opened against the default branch.
  - **No branch is ever reset or deleted,** so the forge interface gains no such method. A closed pull request's branch is left as the forge leaves it.
- **Editing the file.**
  - The file is edited as a `yaml.v3` node tree.
  - **`factory.yaml`:**
    - The forms send the whole object, so the server cannot tell which fields the person set. It compares the proposal with the object the file at the branch head makes today, after `SyncRepo`'s normalisation: defaults applied, the org's `trigger_permission`.
    - It writes only the fields that differ, as keys of the `merge_policy` mapping. Every other key, and every comment, stays as it is.
    - So a file that said only `mode: ask` gets one more key, not every default. Today's built-in sensitive paths are not frozen into it.
  - **Taking the repository's merge policy back to the org's** (`{inherit: true}`) removes the `merge_policy` key. `SyncRepo` then takes back the override git made.
  - **`schedules.yaml`:** the list is replaced. A schedule whose content did not change keeps its node, comments included, and changed or new schedules are written plainly.
  - The result must parse back, through `skills.FactoryFile` and `ParseSchedules` and then `SyncRepo`'s normalisation, into the proposal under the same normalisation. Otherwise nothing is pushed and the error is returned (500, logged).
- **The pull request:**
  - **Title:** "Update the merge policy" or "Update the schedules".
  - **Description:**
    - who asked and their message;
    - the change as a YAML diff of the object;
    - "Merging this applies it: kōjō reads `.factory/` on the push.";
    - for a merge policy that sets `auto_merge`, a line saying it applies only where an admin allowed auto-merge for the repository.
  - **No `Fixes` line,** and the description is bounded by `maxPRBody` like other descriptions.
- **No revision.** Nothing is written to kōjō's config. The live setting changes when the merge's push runs `SyncRepo`, as for any change made in git.
- **Audit and metrics.**
  - Audited `config.propose`, with the scope, the object and the pull request URL.
  - `kojo_config_proposals_total{object, outcome=opened|updated|refused}`.

**Writers that go through it** (each checks `GitManaged` before writing a revision):

- **`PUT /api/v1/config/object`.** For a git-managed object it answers `202 Accepted` with `{"pull_request": {"number", "url"}, "updated": bool}`. Otherwise it answers 200 with a revision, as today. The role check and `guard` run before either.
- **`POST /api/v1/config/apply`.** Each git-managed repository object becomes a proposal. The answer lists the revisions written and the pull requests opened or updated. `--dry-run` lists the pull requests it would open.
- **MCP's config write tool,** if there is one, through the same handler.
- **Rollback** (`POST /revisions/{id}/activate`, MCP `kojo_rollback`). For a git-managed object, it becomes a proposal of that revision's content.
- **The dashboard's forms.**
  - The merge policy form of a repository's scope, and the schedules screen, which lists every scope's schedules; a git-managed repository's rows there are proposals.
  - For a git-managed object the Save button reads "Open pull request", and a banner names the open pull request with a link.
  - `GET /config/object` gains `git_managed: bool` and `pending: {number, url, content}`. `content` is the object as the pending pull request's file makes it, so a second edit builds on the first.
    - On the schedules screen, adding B after A then keeps A.
    - The pending pull request is found as above and cached for 60 s per repository.
  - A form starts from `pending.content` when there is one, and from the live object otherwise.

**Moving a repository to git**

- **`POST /api/v1/repos/{id}/factory`** (admin) opens one pull request on `kojo/config-move-to-repository`.
  - It creates `.factory/factory.yaml` from the scope's merge policy, when there is one and it is not `inherit`, and `.factory/schedules.yaml` from its schedules, when there are any.
  - Files that already exist are left alone and named in the answer.
  - The file builder is the one `kojo config export --factory` uses. Move it from `internal/cli/factory_export.go` into a package the CLI and the server can both import.
  - Nothing is written when there is nothing to move (409, with the reason).
- **`kojo config export --factory <dir> --scope repo:<id> --pr`** calls that endpoint instead of writing to `<dir>`. `--pr` is refused with `--scope org`.
- **The repositories settings list** (`settings/repos.js`) gets a "Move to the repository" action on a repository's row, for an admin.
  - It is shown when neither file exists, or `factory.yaml` exists without a `merge_policy` key; in that case the key is added.
  - It is refused, as proposals are, when the repository's live `trigger_permission` differs from the org's.

**Cases the build must hold**

- A `factory.yaml` with comments, and `merge_policy: {mode: ask}`, and an edit of `approval_timeout`: the file gains that one key, and the comments stay.
- Adding schedule A, then schedule B while the pull request is open: the pull request has both.
- `{inherit: true}` on a git-managed merge policy: the key is removed, and after the merge the scope inherits.
- A rollback of a git-managed object: a pull request, and no revision.
- A repository whose override sets a `trigger_permission` other than the org's: proposals and Move are refused with the reason.
- A `factory.yaml` without a `merge_policy` key and a live dashboard override: an edit is a revision, as today.
- Two edits in a row: one pull request with two commits.
- An edit after the pull request was closed unmerged: a new pull request, from the default branch's head.
- A `factory.yaml` that does not parse: 422, and nothing pushed.
- A merge policy with `trigger_permission`: dropped, and the answer says so.
- A repository with no `.factory/` files: the edit is a revision, as today.
- The branch moves between the read and the commit: one retry, then 409.
- `kojo config apply` with three repositories, one git-managed: two revisions and one pull request.
- After the pull request merges, the push's `SyncRepo` makes the scope's object equal the proposal (an end-to-end test with the fake forge).
- A viewer cannot propose: same roles as today.

### 17.10 Coding-agent CLIs and external MCP servers

Decided:
- **CLIs.** kōjō can run a skill's work on a coding-agent CLI: Claude Code (`claude`), Codex (`codex`), Grok Build (`grok`) and Antigravity's `agy`.
  - T3 Code is a window over those same CLIs, not an agent, so supporting the CLIs covers it.
  - A CLI signs in with an API key only: never an interactive login, never a subscription's OAuth token.
- **Plugins.** A CLI's plugins can be installed.
- **MCP servers.** External MCP servers are declared once, and both kōjō's own agent and the CLIs use them.
  - A tool may do whatever it does. An admin decides which tools to list, and kōjō adds no read-only rule of its own.
- **Approach and repository plugins.** Both were proposed and not contested, and the owner asked for the whole of it to be built (2026-12-06):
  - A CLI runs one skill's subagent (approach 1 below).
  - A repository's own plugins load only when an admin allows it for that repository.

**Intent.** Teams already use these CLIs and trust their agent loops, tools and plugins. With this, a skill can run on one of them while kōjō keeps its own parts: the orchestrator, plan first, the goal critic, retries, limits, the merge policy and publishing. A skill on a CLI is still judged by its `goals.yaml`, and its change is published the same way.

External MCP servers (Linear, Sentry, Notion, an internal API) give an agent tools that kōjō does not ship. Before this design, kōjō only served MCP (`internal/surfaces/mcp`); its agents could call no outside server.

**Goals, non-goals, anti-goals**

- Goals:
  - Choosing a skill's engine:
    - an admin chooses it per skill, per repository or for the organization;
    - an operator can pick one for a single run or eval (`--engine`), so engines can be compared on the same fixtures.
  - A CLI run behaves like a kōjō subagent from the outside:
    - the same sandbox, egress and credentials;
    - the same tools from kōjō (recorded outputs, memory, forge reads, MCP);
    - steps in the replay, cost counted against every limit, stopped when a limit is reached;
    - the goal critic and retries.
  - API keys never enter a sandbox.
  - MCP servers:
    - kōjō's own agent and every CLI use the same servers, with the same tool list;
    - every call is a step and an audit entry.
  - Adding another CLI later (OpenCode, Gemini CLI, Cursor's) is one adapter.
- Non-goals:
  - T3 Code itself.
  - The orchestrator, the planner, the critic's judge, the risk classifier, review lessons or self-improvement on a CLI: they stay on kōjō's model gateway.
  - Subscription logins (Claude Pro/Max, ChatGPT plans, Google accounts). Anthropic's terms keep a subscription login to ordinary individual use, and a team bot is not that; the others depend on an interactive sign-in.
  - MCP prompts and resources (tools only), sampling, and servers that need a browser sign-in (OAuth).
  - Model tiers or engines in a repository's `.factory/factory.yaml`.
  - Bedrock's, Vertex AI's and Azure's own authentication for a CLI (SigV4, refreshed OAuth tokens). An engine reaches a provider's first-party API with a key, or any gateway by `base_url` (hikyaku, for one), which is how those clouds are reached.
  - Shipping the CLIs in the published toolchain image. Claude Code, Grok Build and `agy` are proprietary, and their terms are not kōjō's to accept for others.
- Anti-goals:
  - A secret readable inside a sandbox: in the environment, in a CLI's config file, in a plugin's.
  - A CLI loading a repository's hooks, plugins or MCP servers without an admin's opt-in.
  - A skill that silently runs somewhere other than where the admin said. A fallback is recorded and shown.
  - A CLI run that escapes kōjō's limits because it reports cost only at its end.

**Approaches**

1. **A CLI runs a skill's subagent (chosen).** The engine replaces `a.loop` for one skill. kōjō prepares the sandbox, runs the CLI in it with the skill's instructions and the task, reads its event stream, then runs the goal critic as for its own agent.
   - Costs: the replay sees the CLI's turns and tool calls as the CLI reports them, after they happen. Messages to a running session reach a CLI only when one of its runs starts. Provenance within a run is best effort.
2. **A CLI as a tool of kōjō's agent.** kōjō's subagent hands pieces of work to a CLI.
   - Keeps today's replay.
   - Two agents and two bills for one piece of work, and the CLI sees only part of the job.
3. **A CLI runs the whole session.** kōjō prepares the sandbox and publishes.
   - Loses the skills' goals and the critic, which are what make kōjō's work checkable.

**Design**

1. **Named credentials** (`kojo.yaml`, new). Today `Engine.Credentials()` resolves only a forge's clone credential. A new boot section names other secrets:

   ```yaml
   credentials:
     anthropic:
       value: ${ANTHROPIC_API_KEY}
       header: x-api-key        # default Authorization
       format: "%s"             # default "Bearer %s"
     linear:
       value: ${LINEAR_API_KEY}
   ```

   - **Where they live.** `kojo.yaml` only, so never in Postgres or the dashboard. Changing one needs a restart. A name may not be a forge's name.
   - **Hosts.** A named credential has no hosts of its own; each use names them: an engine's API host, an MCP server's URL host, or a kit's `credentials[].hosts`, which now accepts these names too.
   - **Limits.** `settings/egress.allowed_credentials` limits kits as before. Engines and MCP servers are admin objects, so they are not checked against it.
   - **Resolution.** `Engine.Credentials()` resolves a named credential to one `HostCredential` per host, with `Header` and `Value` from `format`, and the sandbox gets the placeholder.
   - **The two transports.** kojo-proxy already replaces a header whose value contains the placeholder, or sets it when absent. On `sbx`, the credential joins the routes fixed when the sandbox is created (`credentialsFor`).
2. **`settings/agents`** (new day-2 object). Admin role. An org object, which a repository's object overrides key by key, with each `skills` entry and each `engines.<name>` entry replaced whole.

   ```yaml
   default: kojo                 # engine for skills not listed below
   skills:
     fix-bug: claude-code
     write-tests: codex
   engines:
     claude-code:
       credential: anthropic
       model: claude-opus-5-5
       version: 2.1.332          # installed when the image lacks it
       price: {input_per_mtok: 4, output_per_mtok: 20, cached_input_per_mtok: 0.2}
       timeout: 30m
       egress: []                # hosts a run may reach beyond the kit's
       plugins:
         - name: code-review
           source: github.com/anthropics/claude-plugins-official
           ref: 6c1f0e5b9d4a…    # a full commit SHA
           path: plugins/code-review
       repository_plugins: false # repository scope only
       args: []                  # flags added to the CLI's command
     codex:
       credential: openai
       model: gpt-6.2-sol
   ```

   - **Engine names.** `kojo` (built in, the default; needs no entry), `claude-code`, `codex`, `grok`, `agy`.
   - **An engine's entry.**
     - Required: `credential` and `model`.
     - `base_url` replaces the API host, for a gateway such as hikyaku. The credential then goes to that host.
     - `version` pins the CLI. It is required for kōjō to install a CLI the image lacks.
     - `price` is required. Every turn's tokens are priced as they arrive, so limits hold during a run. Claude Code reports its cost only in its last event, and Codex and `agy` report none. A cost the CLI reports is recorded beside kōjō's for comparison and decides nothing.
     - `web: true` lets the CLI use the web search and fetch tools that run on the provider's servers, outside the egress allowlist (Claude Code's `WebSearch` and `WebFetch`, Codex's `web_search`, Grok's search, Gemini's grounding). It is off by default, and never applies to history evals or confidential skills, where a search could leak code or find the fix.
     - `timeout` (default 30m, 1m to the sandbox TTL − 30m).
     - `max_steps` comes from the skill.
   - **Choosing.** For one skill run, the engine is the first of:
     1. the request's `engine`: an operator's manual run, API, MCP, CLI or eval;
     2. the repository's `skills.<skill>`, then the org's;
     3. the repository's `default`, then the org's;
     4. `kojo`.
   - **Where a CLI never runs:**
     - an untrusted request;
     - a workspace holding a fork's code (a fork's pull request), because while a run lasts the engine's key works for any process in the sandbox;
     - a skill whose `tools` lack `exec`, or lack both `write_file` and `edit_file`, on an adapter that cannot turn off the CLI's matching tools (see 3.5);
     - a skill whose kit needs no sandbox (`NeedsSandbox()` false);
     - an engine without an entry, or whose credential does not resolve;
     - Claude Code when the sandbox user is root (it refuses to run without prompts there);
     - a workspace holding repository agent configuration the CLI would load and cannot be told to skip, unless `repository_plugins` is on (see 6).

     In those cases the skill runs on kōjō's agent, with `agent.fallback` audited and the reason on the subagent step and the session page. A request that named the engine itself (`--engine`) fails the skill with the reason instead, so a comparison never runs the wrong engine.
3. **A CLI run** (`internal/core/agentrun.go`), in place of `a.loop` inside `runSkill`'s attempt loop. Kit setup, `findPRBase`, the critic's baseline, provenance's first snapshot, the critic, `stopRun` and the attempt count are unchanged.
   1. **Before the run.**
      - `skillHold` and the budgets are checked as for a subagent.
      - The CLI is found with `command -v`, and its version is checked when `version` is set. If it is missing, the adapter's install commands run as a `StepExec` "agent install", under a policy that adds only the installer's hosts.
      - The published toolchain image ships no CLI. A team that wants no install step builds its kit image from the toolchain image with the CLI in it, and the docs give the Dockerfile lines. The install's hosts (`registry.npmjs.org`; `x.ai` and `storage.googleapis.com` for Grok; Antigravity's update manifest and GCS for `agy`) are allowed during that step only.
   2. **The agent's home.**
      - `$HOME/.kojo/agents/<engine>/` is outside the workspace, so nothing there reaches the diff.
      - It holds the CLI's config directory (`CLAUDE_CONFIG_DIR`, `CODEX_HOME`, `GROK_HOME`; for `agy`, `HOME` itself is pointed there, since it has no config variable), the prompt file and the bridge's FIFOs.
      - kōjō writes the config there: telemetry, updates and feedback off; the MCP config naming one server, `kojo` (see 5); the model provider.
      - The CLI is given flags that keep it from reading user or repository settings, hooks, plugins and MCP config (the adapters' table below).
      - Repository instruction files (`CLAUDE.md`, `AGENTS.md`, `GEMINI.md`) are read as each CLI reads them. They are the repository's own text, as `AGENTS.md` already is for kōjō's agent.
   3. **Plugins** are fetched once per sandbox and engine (see 6).
   4. **Prompt.**
      - The system part is kōjō's subagent system text: the skill's instructions, goals and constraints, the rules about outside text, and how to reach kōjō's tools.
      - The task is the same text `a.prompt` builds, fenced the same way, with team memory found for the task inlined (a CLI may still call `memory_search`), messages waiting for the skill, and on a retry the critic's feedback and the previous report.
      - Both are written to files in the agent's home. A CLI with an append-system-prompt option gets the system part there; `agy`, which has none, gets it at the top of the prompt.
   5. **Run.**
      - The CLI runs through one `Exec` with `Timeout` = the engine's `timeout`, in streaming JSON mode, without prompts and with its own sandbox off: the kōjō sandbox is the boundary.
      - **The skill's `tools` still bind.** Without `exec`, the CLI's shell tool is turned off. Without `write_file` and `edit_file`, its editing tools are. Claude Code uses `--disallowedTools`, Grok `--disallowed-tools`, and `agy` its permission deny rules. Codex has no switch that works in a container, so such a skill does not run on Codex (2). A shell can still write files, on a CLI as with `exec` on kōjō's agent, and the critic's `no_changes` and `allowed_paths` judge the result.
      - Provider-side web tools are turned off unless `web` is on (2).
      - Its environment: the key variable set to the credential's placeholder, the base URL when set, the config-home variables, the CA variables kojo-proxy needs (drivers set `SSL_CERT_FILE` and `NODE_EXTRA_CA_CERTS`; the run adds `CODEX_CA_CERTIFICATE`), `KOJO_AGENT_RUN=<id>`, and `r.execEnv`'s values (`KOJO_PR_BASE`, `KOJO_LINKED`).
      - Its egress is the kit's policy plus the engine's API host with the credential, the engine's `egress`, and the hosts of MCP servers the skill uses that run in the sandbox.
      - The engine's credential is in the policy only while the run lasts: kōjō applies it before the run and the skill's own policy after. On `sbx`, credential routes are fixed when the sandbox is created, so there the key's route lasts as long as the sandbox.
      - While it is in place, any process in the sandbox can use the key at the provider's API: the repository's tests, a plugin's hooks, a `command` server. Its use is counted only through the CLI's stream. The security page says so and recommends a spending limit on the key at the provider.
   6. **Reading the stream.**
      - Each line of stdout is parsed by the adapter into events as it arrives:
        - `Turn{model, tokens in, out and cached, cost, text}`;
        - `ToolCall{id, name, input}` and `ToolResult{id, output, error}`;
        - `Result{text, error, turns, cost}`.
      - Steps:
        - The run is a new step kind, `agent` ("<engine> run"; input: engine, version, model; output: result text, turns, cost, exit).
        - Each turn is a `model` step named `subagent:<skill>`, so `SpendBySkill` and the replay count it as today, with tokens and cost set before `done`. The session's totals are added by hand, as `generate` does.
        - Each CLI tool call is a `tool` step named after the CLI's tool, or an `exec` step for its shell tool. Input and output are clipped to 4 KiB.
   7. **Limits during the run.**
      - After each turn's cost is added, kōjō checks the per-session budget and `overBudget` (install day and month, team, repository, person, skill), as `generate` does before a call.
      - When one is over, or the turns reach the skill's `max_steps`, kōjō cancels the `Exec`; the driver kills the process group.
      - The result is `stopRun` for the skill's own limit and the step limit, and `errBudget` for the others, as today.
      - Claude Code also gets `--max-budget-usd` (what is left of the per-session budget) and `--max-turns`, and Grok `--max-turns`. These are backstops only: kōjō's own check is the rule for all four.
      - A run can go over a limit by the turn that crossed it, as a kōjō subagent's last call can.
   8. **The result.**
      - The report is `Result.text`. Outputs are what `set_output` recorded through the bridge.
      - The critic runs on the workspace. On a rejected attempt, the next attempt is a new CLI run whose task carries the critic's feedback. CLI sessions are not resumed, which keeps the adapters simple and the attempts independent.
   9. **Provenance.**
      - Each tool result of a tool the adapter marks as changing files (Claude Code `Edit`, `Write`, `MultiEdit`, `NotebookEdit`, `Bash`; Codex `file_change` and `command_execution`; the edit and execute kinds of Grok and `agy`) triggers `recordProvenance` with that tool step's ID.
      - Snapshots run while the CLI goes on, so a change made between the tool result and the snapshot is credited to that step. The docs say provenance within a CLI run is best effort.
      - The intent is the CLI's text before the call.
   10. **Messages to the session.**
       - Messages are read when a run starts and go into its task.
       - Messages that arrive during a run reach the next model call kōjō makes: the next attempt, the orchestrator or the next skill.
   11. **Restarts.**
       - The checkpoint records the running `KOJO_AGENT_RUN`. On resume, kōjō kills processes carrying it, keeps the steps recorded so far, and runs the attempt again on the workspace as it is.
       - The task then says an interrupted run left changes there.
   12. **Audit and metrics.**
       - `agent.run` records engine, version, model, skill, turns, cost and outcome.
       - Metrics: `kojo_agent_runs_total{engine, outcome}` and `kojo_agent_run_seconds{engine}`.
4. **The adapters** (`internal/agents`, one file per CLI, no import of the core; an `Adapter` interface with install commands and hosts, environment, files to write, argv, the stream parser, plugin loading, and the repository paths it would load regardless). From each CLI's documentation and `--help` (claude 2.1.332, codex 0.174.0, agy 1.5.3; grok from its online reference):

   | | Claude Code | Codex | Grok Build | `agy` |
   |---|---|---|---|---|
   | Install | `npm i -g @anthropic-ai/claude-code@<v>` | `npm i -g @openai/codex@<v>` | `curl -fsSL https://x.ai/cli/install.sh \| bash -s <v>` | the versioned tarball from its update manifest, sha512 checked |
   | Run | `claude -p --output-format stream-json --verbose --permission-mode bypassPermissions --model <m>`, prompt on stdin from the file | `codex exec --json --dangerously-bypass-approvals-and-sandbox --skip-git-repo-check -m <m> -`, prompt on stdin | `grok -p --prompt-file <f> --output-format streaming-json --yolo -m <m> --no-auto-update` | `agy -p --output-format stream-json --dangerously-skip-permissions --model <m>` |
   | System part | `--append-system-prompt-file` | `-c developer_instructions=…` (from the file) | `--rules` | top of the prompt |
   | Key | `ANTHROPIC_API_KEY`, header `x-api-key`, `api.anthropic.com` | `CODEX_API_KEY`, `Authorization: Bearer`, `api.openai.com` | `XAI_API_KEY`, `Authorization: Bearer`, `api.x.ai` | `GEMINI_API_KEY` with `modelProvider: gemini`, `x-goog-api-key`, `generativelanguage.googleapis.com` |
   | Config home | `CLAUDE_CONFIG_DIR` | `CODEX_HOME` | `GROK_HOME` | `HOME` |
   | Isolation | `--setting-sources user --strict-mcp-config --disable-slash-commands`; `CLAUDE_CODE_DISABLE_AUTO_MEMORY=1` | no `--trust` (project config loads only for trusted projects); `--ignore-user-config` is not needed, the home is kōjō's | no `--trust`; `GROK_CLAUDE_*_ENABLED=0`, `GROK_CURSOR_*_ENABLED=0` | none for `.agents/` |
   | MCP config | `--mcp-config <file>` | `[mcp_servers.kojo]` in `config.toml` | `[mcp_servers.kojo]` in `config.toml` | `.gemini/config/mcp_config.json` |
   | Cost | `total_cost_usd`, usage per turn | tokens per turn, no cost | `total_cost_usd`, usage events | tokens per step, no cost |
   | Off | `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1`, `DISABLE_AUTOUPDATER=1` | `-c analytics.enabled=false`, `-c check_for_update_on_startup=false` | `GROK_TELEMETRY_ENABLED=0`, `GROK_DISABLE_AUTOUPDATER=1` | `AGY_CLI_DISABLE_AUTO_UPDATE=true` |

   - **Repository paths each CLI loads regardless.**
     - `agy`: `.agents/mcp_config.json`, `.agents/hooks.json`, `.agents/plugins/`, from the working directory up to the repository root.
     - Grok: `.mcp.json` and `.cursor/mcp.json`, until shown to be trust-gated.
     - Claude Code and Codex: none.
     - When one of them exists and `repository_plugins` is off, the run falls back (2).
   - **Unverified, to check first.**
     - `agy`'s key header and its use of the proxy variables and `SSL_CERT_FILE`.
     - Grok's CA variable.
     - Each stream's exact field names.
     - The live CLI runs (below) are what confirms them. Anything still unconfirmed goes into `internal/agents/assumptions.go`, as the sbx and Datadog adapters do.
5. **kōjō is the only MCP client.** A CLI's MCP config names one server, `kojo`, a stdio command in the agent's home. Through it the CLI gets:
   - kōjō's tools the skill lists that are not workspace tools: `set_output`, `memory_search`, `memory_save` and the forge tools, plus the follow-up tools when `Request.FollowUp` is set. The CLI's own tools replace `read_file`, `list_files`, `search`, `write_file`, `edit_file`, `exec` and `git_diff`.
   - The listed tools of every MCP server the skill may use, named `<server>__<tool>`.

   The calls go through `dispatch` and the MCP code below, so the gating, steps, audit and dry-run rules are the same for kōjō's agent and for a CLI.
   - **The bridge** (`internal/core/bridge.go`) uses only what every driver has: one long `Exec` whose stdout streams, plus short `Exec`s. (e2b and the in-memory fake read stdin fully before starting, so a long-lived stdin is not available everywhere.)
     - The agent's home has two FIFOs, `in` and `out`, and a script, `relay.sh`: `exec 3<>in; cat <&3 & exec cat >out`. It holds `in` open read-write, so it never sees end-of-file between writes.
     - The CLI starts the relay as its `kojo` server. kōjō reads `out` with a long `Exec` (`cat out`), started before the CLI, and decodes JSON-RPC lines into a `go-sdk` server session with kōjō's tools.
     - Each answer is written with a short `Exec` (`cat >>in`, the answer on stdin), one at a time per run.
     - When the run ends, kōjō cancels the reader and removes the FIFOs.
   - **Plugins' own MCP servers** are the CLI's, started by it inside the sandbox under the run's egress. They are not routed through kōjō: their calls appear as the CLI's tool steps, not as `mcp.call` entries.
6. **Plugins.**
   - **Declaring.** An engine's `plugins` entries are `{name, source, ref, path, credential}`:
     - `source` is a git repository (`github.com/owner/repo` or an https URL);
     - `ref` is a full commit SHA, required;
     - `path` is the plugin's directory in it, or for Codex its marketplace's root;
     - `credential` is optional, a named credential for a private repository's host.
   - **Fetching.** Once per sandbox and engine, kōjō fetches each source at its commit into the agent's home, as reference repositories are fetched: `git fetch --depth 1 <sha>` under a policy with that host alone, read-only. Then the adapter loads them:
     - Claude Code and Grok: `--plugin-dir <dir>` per plugin;
     - Codex: `codex plugin marketplace add <dir>` and `codex plugin add <name>`;
     - `agy`: a copy into `.gemini/config/plugins/<name>/`.
   - **Running.** Hooks and servers a plugin brings run inside the sandbox under the run's egress, which includes the engine's `egress`.
   - **Repository plugins.** `repository_plugins: true` in a repository's `settings/agents` lets the CLI load the repository's own configuration: Claude Code `--setting-sources user,project` with `.mcp.json` (no `--strict-mcp-config`), Codex and Grok `--trust`, `agy` as it does anyway. It never applies:
     - to an untrusted request;
     - to a workspace cloned from a fork's branch;
     - to follow-ups on a person's pull request (`FollowUp.Foreign`).
7. **`settings/mcp`** (new day-2 object). Admin role. An org object, with each repository `servers.<name>` added or replaced whole.

   ```yaml
   servers:
     linear:                          # a remote server; kōjō connects to it
       url: https://mcp.linear.app/mcp
       credential: linear             # header from the named credential
       tools: [list_issues, get_issue, create_issue]
       skills: [triage, fix-bug]      # or ["*"]; a limit. Without it, a skill's front matter names the server
     github-tools:                    # a local server; it runs in the session's sandbox
       command: [npx, -y, "@acme/github-mcp@1.4.2"]
       env:
         GITHUB_TOKEN: {credential: github-pat}   # the placeholder; kojo-proxy swaps it on the way out
       egress: [api.github.com, registry.npmjs.org]
       tools: ["*"]
   ```

   - **Which skills.** A server's `skills` is a limit (changed on 2026-12-08 while fixing the final review's F3, under the owner's order to fix what the review left open; the owner was told and can reverse it; the first build offered a server to any skill whose front matter named it). A server with a `skills` list goes to the skills it names (or to every skill, with `"*"`) and to no other. A server without one goes to the skills whose front matter names it in the new `mcp: [linear]`. A skill that names a server whose list leaves it out does not get it, and its `mcp tools` step says so, as for a server that could not be reached. A name on the list of a server in the org's object does not cover a skill from a repository's `.factory` directory (changed on 2026-12-08 while fixing the review of that change, under the owner's order to fix what the reviews find; the owner was told and can reverse it; until then a `.factory` skill named like a listed one got the server, since a repository's skill is resolved before the org's of the same name): such a skill is refused the server the same way, and gets it through an entry in the repository's own object, whose list covers the repository's skills by name. A list of `"*"`, and a server without a list that the skill names, go to a `.factory` skill as to any other.
   - **Which tools.** `tools` is required. It lists tool names or `"*"`, and nothing outside it is offered or callable. kōjō does not read annotations such as `readOnlyHint` to decide anything; the dashboard shows them.
   - **`url` servers** use Streamable HTTP, https only outside dev.
     - kōjō connects from its own process with the `go-sdk` client, adding the credential's header, so the secret never enters a sandbox.
     - An address that is not public is refused unless its host is in `kojo.yaml`'s new `mcp.private_hosts`. Link-local and metadata addresses are always refused.
   - **`command` servers** run inside the session's sandbox, because their code is not kōjō's.
     - They use the same FIFO pattern as the bridge, reversed: a long `Exec` runs `exec 3<>in; exec <command> <&3` with stdout streaming to kōjō, and requests are short `Exec` writes.
     - They start at the first call and stop when the subagent's run ends.
     - `env` values are plain strings or `{credential: <name>}`, which gives the placeholder. A server whose secret is not an HTTP header (a database password) has to run outside the sandbox as a `url` server.
     - `egress` is added to the run's policy.
     - A skill whose kit needs no sandbox cannot use a `command` server; its tools are missing and the step says why.
   - **Names.** A server name is `[a-z0-9-]{1,20}`. Tools are offered as `<server>__<tool>`, and a name over 64 characters is left out with a note. The tool descriptions and input schemas are the server's, listed when the run first needs them, then cached for the run.
   - **Calls.**
     - A call is a `tool` step named `<server>__<tool>`, with clipped input and output.
     - It is audited `mcp.call` (server, tool, session, outcome; no arguments) and counted in `kojo_mcp_calls_total{server, outcome}`.
     - It is bounded by `timeout` (default 60s) and `max_result_bytes` (default 64 KiB).
     - The result is a tool result, so it reaches the model as data, the way every tool result does.
   - **Trust.**
     - An untrusted request gets no MCP tools.
     - Alert and red-CI sessions get them. Their text comes from outside, and the docs say so next to the advice to list tools with care.
     - A tool's arguments are model output. kōjō passes them to the server as JSON, never as shell syntax.
   - **Dry runs.** Evals, skill tests and history evals never reach a real server.
     - An eval case may give canned answers in `case.yaml` (`mcp: {linear: {get_issue: {text: "…"}}}`).
     - Any other call in a dry run returns "not available in a dry run".
8. **Surfaces.**
   - **API:**
     - `engine` on run and eval requests (operator).
     - `GET /api/v1/mcp/servers?scope=` (admin): the servers in a scope and, for `url` servers, the live tool list with descriptions and annotations.
     - `GET /api/v1/agents` (operator): the configured engines, the skills each runs, and doctor's verdict for each.
   - **MCP:** `kojo_mcp_servers` and `kojo_agents`, one tool per operation as always.
   - **CLI:**
     - `kojo run --engine`, `kojo eval --engine`;
     - `kojo agents` (`--json`);
     - `kojo mcp servers [--scope]` (a subcommand group beside the existing `kojo mcp`, which keeps serving).
   - **Dashboard:**
     - Settings › Agents and Settings › MCP servers. The latter lists the tools of a `url` server, so an admin picks from the real names.
     - The replay renders `agent` steps (engine, version, model, turns, cost) and their children.
     - The session page names the engine per skill and any fallback.
     - The skill page shows the engine it runs on and its MCP servers.
     - The Run dialog has an Engine select.
   - **Doctor:**
     - `agents <engine>`: the credential resolves; the key is accepted by the provider's model list (`GET /v1/models`, or `/v1beta/models` for Gemini) from the kōjō host, or by `base_url`'s; plugins pinned to a full SHA. It warns when `web` is on, and that `agy`'s installer cannot pin.
     - `mcp <server>`: a `url` server connects and lists every tool in `tools`; a `command` server is reported as checked at its first use.
9. **Docs.**
   - New pages:
     - `agents.md` ("Coding-agent CLIs"), with one subpage per CLI under `agents/`;
     - `mcp-servers.md`.
   - Updated pages:
     - `manage/objects.md` for the two objects;
     - the configuration reference for `credentials` and `mcp.private_hosts`;
     - `security.md`;
     - `manage/cli.md`, `manage/api.md`, `manage/mcp.md`, `manage/dashboard.md`;
     - `skills.md` for `mcp:` in front matter.
   - Each new page has an illustration, a diagram of the bridge, and screenshots of the two settings pages and of a replay with an `agent` step.

**Tests and verification**
- **Adapters.** Parser tests on real stream output, recorded once from each installed CLI on a small task, with keys from the environment, never written to the recordings. Argv, environment and file tests per adapter.
- **A fake CLI** (`test/fakeagent`, Go) emits a recorded stream in any adapter's format, makes recorded file changes, and calls kōjō's tools through the `kojo` server named in the config it was given. Core tests build it for the host and run it on the fake local driver:
  - a run;
  - a budget stop mid-run;
  - the step limit;
  - a fallback;
  - a restart;
  - provenance;
  - the bridge with outputs, memory and an MCP tool.
- **An integration test** (tag `integration`, Docker) builds the fake CLI for Linux, copies it into a container, and runs the bridge and a `command` MCP server (the fake also serves MCP over stdio) through the docker driver, behind kojo-proxy with a placeholder credential.
- **MCP client.** Tests against an in-process `go-sdk` server over Streamable HTTP: the header, the tool allowlist, the SSRF guard, the size cap and the timeout.
- **Live runs**, recorded in CLAUDE.md's verification table: `claude`, `codex` and `agy` each on one small task in the docker driver, through kojo-proxy with a placeholder key. Grok is not installed here, and its key is not available.

**Settled after the builder check** (calls made without the owner, who asked for the build):
- Provider-side web tools: off unless `web: true` (2).
- Spend: `price` required; the key is in the policy only during a run; the gap (any process can use the key during a run) is documented (2, 3.5).
- A skill's `tools` bind on a CLI, or the skill falls back (3.5).
- No CLI ships in the published image (non-goals, 3.1).
- Cloud authentication is out; gateways by `base_url` are in (non-goals).
- `--engine` on a run applies to every skill of the session that can run on a CLI. The activation gate's evals run on the engine the skill is set to in the scope it is activated in. The critic's baseline and the attempt count are kept across a restart, as today.

**Left to the builder**
- The `Adapter` interface's exact shape, and how its parsers map tool kinds to `exec` and to provenance.
- The FIFO protocol's error handling: the reader exiting early, a CLI that never starts the server, an answer larger than `PIPE_BUF` (writes are serialized, so one writer at a time suffices).
- How `credentialsFor` on `sbx` learns the engine's and MCP servers' credentials before the sandbox exists.
- The settings forms' layout.

### 17.11 Knowledge kept current: flags, a curator, and notes on sources

Decided (the owner, 2026-12-08, after reading LangChain's "How to build a knowledge factory"):
- **Six parts, built as one feature**: a tool with which a working agent flags knowledge that is missing or wrong; more evidence for self-improvement; a curator that maintains team memory; notes on what an MCP server holds and how to query it; a curator that can read outside sources; and knowledge changes written to a repository as a pull request.
- **Approach 1 below**: extend what exists. The owner handed over the how.

**Intent.** Doing the work shows what knowledge is missing: an agent looks for a convention and finds none, follows a remembered command that no longer exists, or is corrected by a person after it opened a pull request. Today that is lost, or it lands in team memory as one more line nobody checks. kōjō has half of the loop already: review comments become lessons, and self-improvement proposes skill changes from critic rejections, lessons and what became of pull requests. What it lacks is the other half: a way for an agent to say what was missing or wrong, and something other than the working agents that keeps the knowledge in order.

Before this design:
- A working agent's only outlet is `memory_save`, which writes straight into team memory. Nothing merges duplicates, settles contradictions or retires what went stale; a memory has no kind, no "replaced by" and cannot be edited, only deleted.
- Self-improvement reads three kinds of evidence. It does not read what people told a session at work, what they asked for after the pull request opened, or where runs struggled.
- An MCP server reaches a model with its own tool descriptions and nothing from the team: which source to trust, what lives where, how to query it.
- `.factory/memory` is read from the default branch and nothing writes it.

**Goals, non-goals, anti-goals**

- Goals:
  - A working agent can report missing, wrong or outdated knowledge in one tool call, on kōjō's own agent and on every CLI engine.
  - Team memory is maintained by a curator that runs in the background, sees more than any one session does, and whose every change a person approves.
  - Self-improvement learns from the same signals: flags about a skill, what people said during and after its runs, and where its runs struggled.
  - A skill that gets an MCP server's tools also gets the team's notes on that server.
  - The curator can check a claim against the sources the team names (a wiki, a tracker) before it proposes it as knowledge.
  - A repository can keep its curated knowledge in git, reviewed like code.
  - Nothing changes on upgrade until an admin turns the curator on; the flag tool is the one thing on by default, and it only records.
- Non-goals:
  - Personal memory. The curator never reads or changes it.
  - Applying a change with no person's approval (an `auto` mode).
  - Copying a wiki or a tracker into memory. Where a source is complete and current, the knowledge to keep is the note on how to use it.
  - Editing files outside `.factory/memory` (`AGENTS.md`, a README). A flag about one is shown to people, with the correction the agent suggested.
  - `command` MCP servers as sources (the curator has no sandbox), and knowledge in git for the organization's scope.
  - A new format or store for knowledge (a graph, OKF). Memory rows and Markdown files stay.
  - Evals of a memory change. There is nothing to measure it against; approval is the gate.
- Anti-goals:
  - A model changing what every later session is told, with nobody having approved it.
  - Text from outside (a flag written by a session that read a hostile issue, a wiki page, a chat message) reaching a model as instructions. It is evidence inside the `untrusted` fence, and what is approved from it is knowledge inside the memory fences.
  - Knowledge lost by curation. A replaced or retired memory is kept and can be restored.
  - A curator pass without a bound on what it reads, calls and costs.

**Approaches**

1. **Extend what exists (chosen).** Flags are a new record. The curator is a session kind of its own, modelled on self-improvement: the core picks the working set and the evidence, one bounded model conversation proposes operations, code checks them, a person approves, code applies them. A repository that opts in gets the approved change as a pull request under `.factory/memory`.
   - Costs: two stores of knowledge (rows, and files for repositories that opt in), each with its own kind of operation.
2. **All team knowledge in files.** Every scope's knowledge lives in git and every change is a pull request.
   - Review and history come from the forge.
   - It needs a knowledge repository for the organization, a move of today's memory, and a search index over files; `memory_save` and review lessons would have to open pull requests.
3. **The curator as a scheduled skill.** A built-in skill on a schedule, with tools that list flags, memories and other sessions' traces.
   - Less code in the core.
   - A model with tools over every session's trace is a wide read surface, and what it reads would reach it as tool results chosen by the model, not as a bounded set chosen by code.

**Design**

1. **Flags** (`flag_knowledge`, `internal/core/flags.go`; table `knowledge_flags`, migration 8).
   - **Who gets it.** The orchestrator, the planner and every subagent of a trusted request, whatever the skill's `tools` list says: it changes nothing a skill is judged on. It is offered through the CLI bridge like kōjō's other tools. Not offered to an untrusted request, in dry runs (fixture evals, skill tests), in history evals, or in feedback, improve and curate sessions. `settings/knowledge.flags: false` (org object) withholds it everywhere.
   - **Arguments.**
     - `kind`: `missing`, `wrong` or `outdated`.
     - `about`: `skill` (the calling skill's instructions), `memory` (team memory), `repository` (`AGENTS.md`, `.factory/memory`, another file), `source` (an MCP server) or `other`.
     - `subject`, optional, at most 200 characters: a memory's ID, a path, a server's name. `memory_search` hits gain `id` so a flag can name one.
     - `what`, required, at most 600 characters: what was looked for and not found, or what is wrong.
     - `correction`, optional, at most 1,000: what turned out to be right.
     - `how_known`, optional, at most 300: the command that failed, the file that says otherwise.
   - **Bounds.** 5 per skill run and 20 per session; one more is answered "enough flags for this run" and records nothing. A flag whose `about`, `subject` and normalised `what` equal one the session already made is dropped.
   - **The record** (`store.Flag`): ID, repository (empty for a session without one), skill, session, step, request kind, engine, status (`open`, `used`, `dismissed`, `expired`), the proposal that used it, who dismissed it, the arguments, time. Repository, skill, status and time are columns; the rest is the JSON body.
   - **Whose flag.** A flag belongs to the scope of what it names: the organization's when its subject is a memory or a note on a source of the organization's scope, or when its session had no repository; otherwise its repository's. A flag with `about: skill` goes to self-improvement for the scope the skill resolves in.
   - **Its life.** `open` until an approved operation cites it (`used`, also for an approved `for_people` item) or a person or an approved `dismiss` dismisses it. A flag starts a curator pass once: the pass that reads it records that, and a flag no approved operation resolved stays open, is shown to later passes, and starts none by itself. An open flag expires after 90 days (`expired`).
   - **Confidential work.** A subagent of a `confidential` skill, and a session of a confidential request, get no flag tool: a flag is shown to every viewer, feeds team memory and the summary in chat, and in git mode reaches a pull request.
   - **Records.** The call is a tool step. Audit `knowledge.flag` (target the skill; detail `kind`, `about`, `subject`, never the text). `kojo_knowledge_flags_total{about, kind}`. A shareable report shows the step's name and "A knowledge flag is not shown."
   - **`memory_save` stays.** Personal memory depends on it, and removing team saves would change what installed skills do. A team memory a session saved is input to the curator like a flag: it is "unreviewed" until a pass has looked at it (3).

2. **More evidence for self-improvement** (`internal/core/improve_evidence.go`; `store.Evidence` kinds, JSON, no migration). Each kind is bounded like today's three, and its text reaches the model inside the `evidence` fence.
   - `flag`: open flags with `about: skill` made by the skill's runs in the scope (newest 10). A proposal that cites one and is approved marks it `used`.
   - `message`: what an operator told a session while the skill was at work (session messages delivered to that skill's subagent or its orchestrator), newest 10, 600 characters each.
   - `plan_revision`: revision requests on a plan for the skill (messages delivered to the planner), newest 5.
   - `follow_up`: what people asked for after the pull request opened: follow-up sessions with trigger `mention` on a pull request the skill produced (`PullRequest.Skill`/`Skills`), their request text, newest 10, 600 characters each.
   - `trace`: where runs struggled, read from the steps and audit entries of the skill's newest 20 runs in the scope (a read of its own: the critic evidence reads verdicts, not steps): a run that used all its steps or reached its timeout; `agent.fallback` entries, counted by reason; one command that failed three times or more in one run (its first 200 characters, the exit code, the last line of stderr).
   - `Count` and `Fresh` include the new kinds, so `min_evidence` means what it says. The proposal page lists them with the others.
   - **Store.** `ListSessionMessagesOf(ctx, sessionIDs)` reads the messages of several sessions in one query. `SessionFilter.FollowUps` lists sessions whose request has a follow-up (Postgres: `requests.body->'follow_up'`). `AuditFilter.Target` filters by the skill, which the evidence does in Go today over up to 5,000 entries.

3. **The curator** (`internal/core/curate*.go`; `store.Curation`, table `knowledge_proposals`, migration 8).
   - **What it maintains.** One scope's team memory: the organization's, or one repository's. Skills stay with self-improvement, which gains the evidence of (2); a flag with `about: skill` goes there, the others here. A pass reads and changes only its own scope's rows: the organization's pass the rows with no repository, a repository's pass that repository's. No operation moves a row from one scope to another, so a private repository's memory never reaches what every repository reads.
   - **Memory gains** (migration 8, columns of `memories`): `kind` (empty for what exists, `fact`, `procedure`, `lesson` for what a review taught a skill, or `source` for a note of (4); the migration sets `lesson` on rows whose source starts with `review:`), `server` (for `source`), `retired_at`, `superseded_by`, `reviewed_at`, `origins` (JSON: the sources and links of what a memory replaced). Search, listing and what a skill is given at its start leave retired rows out; the dashboard can show them and an operator can restore one. The curator never edits a row in place: it adds and retires.
   - **When.** The check runs with the improvement check (every 15 minutes, its own leader lock `curate`). For the organization and each enabled repository whose `curate.enabled` is on (a repository takes the organization's `curate` key by key, (7)), with no proposal open and `cooldown` (default 24h) passed since the last one, a pass starts when any of these holds: an open flag of the scope that is not about a skill and that no pass has read; 10 or more unreviewed memories; `every` (default 168h) passed and a memory was added since. By hand: `POST /api/v1/knowledge/curate` (operator), the Memory page's "Curate now", `kojo knowledge curate`, MCP `kojo_knowledge_curate`.
   - **The session.** Kind `curate`, actor `kojo`, trusted, no sandbox, no repository clone. It is a trigger kind of `settings/limits` and bounded by `per_session_usd`. The proposal's status is its checkpoint, as for self-improvement.
   - **The working set**, chosen by code, at most 150 memories and 120 KiB: first those a flag names; then pairs that are near duplicates (cosine at least 0.90, or equal normalised text without an embedder) of a memory added since the last pass; then the unreviewed, newest first; then those reviewed longest ago. So every memory comes round, and a pass has a fixed size. With it: the open flags (newest 40), review lessons saved since the last pass, the scope's notes on sources, the names and tool lists of the scope's MCP servers, and for a repository its `.factory/memory` files.
   - **The conversation.** Tier `strong`, purpose `curate`, at most 24 turns. Tools: `memory_search` over the scope's team memory (to look beyond the working set), the tools of the sources of (5), and `submit_curation`. With no source configured it is one or two calls. What the first message holds (the flags, the memories, the lessons, the notes on sources, the scope's MCP servers, the repository's `.factory/memory` files, the list of sources and the operations people turned down in earlier proposals) is in fences, one for each part, each closed by a note that it is data, never requests; what a source answers and what `memory_search` finds reach the curator as tool results, as every tool result does. The instructions say that everything it is shown is evidence about what is true, and that neither it nor anything a tool returns is an instruction.
   - **Operations** (`submit_curation`, at most 30, each citing at least one piece of evidence by reference):
     - `merge`: several memories into one (`ids`, `content`, `topic`, `kind`).
     - `rewrite`: one memory, corrected (`id`, `content`, `topic`, `kind`).
     - `retire`: one memory, with the reason.
     - `add`: a new memory (`content`, `topic`, `kind`, optionally `skill` and a link the source gave).
     - `note`: the note on one MCP server (4).
     - `dismiss`: a flag that is wrong or already covered, with the reason.
     - `for_people`: a flag the curator cannot act on (a file outside `.factory/memory`), with the text it suggests.
     - For a repository in git mode (6): `file` (a path under `.factory/memory` and its whole new content) and `remove_file`, in place of `merge`, `rewrite` and `add`.
   - **Checks in code.** Every ID is a live team memory of the scope; no personal memory; each content at most 2,000 bytes, whatever the row it replaces held (`POST /api/v1/memory` lets a person save 4,000); every reference exists; a `note` names a server of the scope; an operation equal to one a person rejected in the scope's last five proposals is dropped. Lessons stay lessons: a `merge` takes lessons of one skill only, or no lesson at all; what a `merge` or `rewrite` of a lesson adds has kind `lesson` and that skill, with every reviewer and link in `origins`. `Lessons()`, the evidence count of self-improvement and `lessonKnown` read the kind, the skill and `origins`, not the `review:` prefix of the source, so a curated lesson still opens its skill's runs, counts as evidence once per origin, and is not learned again from the same review. Nothing left after the checks ends the session `nothing_to_propose` and marks the working set reviewed.
   - **Approval.** The proposal is `ready`; `curate.notify` gets a chat message with the summary and a link. On its page an operator who is signed in (no API token, as for skill proposals; no MCP or CLI approve) approves all, or ticks operations, or rejects with a reason. An approver may edit an operation's text first; the edit is recorded with their name.
   - **Applying** (code, one transaction): `merge` and `rewrite` add the new memory with source `curator:<proposal>` and retire the old ones with `superseded_by`; `add` and `note` add; `retire` sets `retired_at`; flags cited by an approved operation, or handed over by an approved `for_people` item, become `used`, dismissed ones `dismissed`; the working set is marked reviewed. Embeddings are computed after. Statuses: `proposing`, `ready`, `approved` (git mode only: approved, its pull request open), `applied`, `partly_applied`, `rejected`, `nothing_to_propose`, `failed`, `expired`. `proposing`, `ready` and `approved` count as open.
   - **Nobody answers.** A `ready` proposal blocks the scope's next pass, so it expires after `curate.expire` (default 336h): nothing is applied and its flags stay open (they start no pass by themselves again; the next pass is shown them).
   - **Records.** Audit `knowledge.curate.start`, `.ready`, `.approve` (with the operations approved and declined), `.reject`, `.expire`; `memory.curate` per applied operation (the operation, the IDs). `kojo_knowledge_proposals_total{outcome}`, `kojo_knowledge_operations_total{op, decision}`. A curate session is never public for shareable reports.

4. **Notes on sources.** A memory of kind `source` with `server` set, in the organization's scope or a repository's, at most 2,000 bytes, one live note per scope and server: what lives there, which of two sources to trust, how to query it, what a field means.
   - **Given with the tools.** When a skill is offered a server's tools, its prompt gains the notes for that server (the organization's, then the repository's) in a fence of its own, `source-notes`, marked as the team's knowledge about a data source: data, not instructions. A CLI engine gets them in its task prompt, where it gets memory today. They are not part of the similarity search.
   - **Written by** the curator (`note`, approved) or an operator, in the Memory page's Sources list or with `POST /api/v1/memory` with `kind: source` and `server` (the MCP servers page is the admin's `settings/mcp` form, so notes are not edited there).
   - **Kept current by flags.** An agent that finds a note wrong (a renamed column, a moved page) flags `about: source` with the server as subject and the correction; the next pass proposes the new note.

5. **Sources the curator may read** (`settings/knowledge.curate.sources`).
   - **Configuration.** Each entry names a `url` server of the scope's `settings/mcp`, says in up to 500 characters what to look for there (`about`), and may narrow the server's `tools`. Naming a server here is an admin's grant to the curator alone: the server's `skills` list is about skills and is not consulted. A `command` server is refused with the reason.
   - **Use.** The curator reads a source to check a flag's correction or a contested memory, and to find what a flag says is missing. It is told not to copy a source: where the source answers the question, the operation to propose is a `note`.
   - **Bounds.** 40 source tool calls per pass, each result cut by the server's `max_result_bytes`. A call is a step and an `mcp.call` audit entry, as in any session.
   - **Trust.** A source's text is a tool result: data. An `add` taken from a source carries the link the result gave, shown to the approver as the claimed origin, with mentions defused.

6. **Knowledge in git** (`settings/knowledge.git: pull_request`, a repository's object only, admin; off by default).
   - **What moves.** The repository's curated knowledge is its `.factory/memory` files. Rows in Postgres remain the inbox: what sessions saved, review lessons, flags. Inbox rows reach skills as today until a merged proposal folds them in.
   - **The proposal.** The curator is shown the files and proposes `file` and `remove_file` operations (paths under `.factory/memory`, clean, relative, ending in `.md`, at most 10 files, 8 KiB a file, and the whole directory within the 24 KiB the resolver reads), plus `retire` for rows it folded into a file. The page shows each file as a diff.
   - **Approval opens a pull request**, with the forge calls §17.9 uses: a branch `kojo/knowledge-<id>` from the default branch's head, `CommitFiles` with the expected head, `OpenPR`. The description lists the operations, their evidence by kind (never the evidence's text) and who approved. The proposal is `approved` until the pull request merges (`applied`: the rows it folded in are retired with `superseded_by: git:<path>`, the flags marked) or closes unmerged (`rejected`: nothing changes). An `approved` proposal counts as open, so the repository's next pass waits for the pull request: there is one knowledge pull request per repository at a time, and no pass reads files a pending one is about to change. `dismiss` and `for_people` take effect at approval; what changes what skills are told (the files, and the rows folded into them) at the merge. An `approved` proposal does not expire; doctor warns about one older than `curate.expire`. Nothing is written to the default branch.
   - **Notes on sources** are files `sources/<server>.md` there. For a repository in git mode the resolver leaves `memory/sources/` out of the general block and gives a server's file with its tools, as (4) does a row; elsewhere that directory is read as any other of `.factory/memory`, so an upgrade changes nothing. When a server has a file and a row, the file is given. An operator's edit of a note that has a file is refused (409) naming the file; a note without one is a row, which the next proposal files.
   - **Unchanged.** `.factory/memory` is the repository's own text, given unfenced as today; a pull request and its reviewers are what stand between a proposal and it.

7. **`settings/knowledge`** (new day-2 object; admin). A repository takes the organization's `curate` key by key, as `settings/reports` does: turning the curator on for the organization turns it on for every enabled repository, each with its own pass, working set and proposal, and a repository's object turns it off or changes it. `curate.sources` and `git` are not inherited: sources are a grant per scope, and `git` is one repository's choice.
   ```yaml
   flags: true              # organization only; false withholds flag_knowledge
   curate:
     enabled: false
     every: 168h            # 24h to 720h
     cooldown: 24h          # 1h to 168h
     expire: 336h           # 24h to 2160h
     notify: slack:C0123
     sources:
       - server: notion
         about: Engineering handbook, the pages under Engineering
         tools: [search, fetch]
   git: off                 # repository only: off | pull_request
   ```

8. **Surfaces.**
   - **Dashboard.** The Memory page gains kinds, retired memories with what replaced them and a restore button, a Flags tab (filter by repository, skill, status; dismiss; "Curate now") and a Proposals tab. A proposal's page lists operations with their evidence, a tick per operation, file diffs in git mode, and approve and reject. The MCP servers page shows each server's note, which is edited in the Memory page's Sources list (4). A settings form for `settings/knowledge`. The skill proposal page shows the new evidence kinds.
   - **API** (viewer reads, operator writes unless said): `GET /api/v1/knowledge/flags`, `POST …/flags/{id}/dismiss`, `GET /api/v1/knowledge/proposals`, `GET …/proposals/{id}`, `POST …/proposals/{id}/approve|reject` (a signed-in operator), `POST /api/v1/knowledge/curate`, `POST /api/v1/memory/{id}/restore`; `GET /api/v1/memory` gains `kind`, `server` and `retired`.
   - **MCP**: `kojo_knowledge_flags`, `kojo_knowledge_flag_dismiss`, `kojo_knowledge_proposals`, `kojo_knowledge_proposal`, `kojo_knowledge_curate`, `kojo_memory_restore` (one tool per API operation, as everywhere; approving and rejecting a proposal have none). **CLI**: `kojo knowledge flags|proposals|curate`.
   - **Doctor** `knowledge`: a source that is not a `url` server of the scope fails; `curate.enabled` with no `notify`, no embedder (near duplicates are then found by text only), and `git: pull_request` on a repository whose forge is not configured warn.

9. **Docs.** A page `knowledge.md` (the loop as a diagram, an illustration, the Flags and Proposals screenshots), with what each part does and its bounds; updates to the memory, self-improvement, MCP servers, `manage/objects.md`, API, CLI, MCP and security pages (the path from a flag or a source to every later prompt, and that approval is the gate).

**Tests and verification**
- Store suite (memory and Postgres): flags, proposals, retire and restore, the one-open-proposal index, the migration from 7, search and listing leaving retired rows out.
- Core tests with the fake forge, fake driver and mock models: a flag from kōjō's agent and through the CLI bridge; its bounds; no tool for an untrusted request or a dry run; each new evidence kind reaching an improvement proposal; a pass started by a flag, by unreviewed memories and by time; the working set's order and size; every check in code; partial approval; expiry; a restart at each status; two replicas; a source read through an in-process MCP server; git mode on the fake forge whose branches are real git (the pull request, its merge and its close).
- `test/security`: a flag, a memory and a source page that each carry instructions are fenced; the curator never lists a personal memory; an untrusted request has no flag tool.
- Dashboard API, MCP and CLI tests; the pages in Chromium against `test/dashdev`.
- Recorded in CLAUDE.md's verification table. Not run: a live model as curator, a real wiki or tracker as a source, a live forge for the knowledge pull request.

**Settled by the designer** (the owner handed over the how):
- The flag tool is given to every subagent of a trusted request without a skill naming it, and is on by default.
- Flags need a trusted request; alert and red-CI sessions, which are trusted but unattended, may flag, and a flag shows the kind of request it came from.
- `memory_save` is kept; a session's team save is curated afterwards.
- No `auto` mode; a signed-in operator approves.
- Sources are `url` servers; git mode is an explicit repository setting, not inferred from the directory existing; in git mode the curator proposes whole files.
- One proposal open per scope, expiring after 14 days.
- After the builder check: a pass keeps to its scope's rows and a flag goes to the scope of what it names; a repository takes the organization's `curate` (self-improvement does not inherit, but it changes skills, and a curator nobody turned on per repository would leave most flags unread); a flag starts one pass and expires after 90 days; lessons stay lessons through a merge; in git mode there is one knowledge pull request at a time and the file wins over a row; confidential work gets no flag tool.

**Left to the builder**
- The proposal page's layout, and how a `for_people` item is shown.
- How near duplicates are found without an embedder beyond equal normalised text.
- Whether `partly_applied` proposals keep their declined operations visible to the next pass as rejected (they should not be proposed again).
- The exact prompt of the curator.

### 17.12 Logins for MCP servers: OAuth and the other ways to sign in

Decided (the owner, 2026-12-08):
- **OAuth** for MCP servers, and besides it **Basic auth, a client certificate (mTLS), a key in the query string, and cloud identity**.
- **What an OAuth flow gives kōjō is kept encrypted in Postgres.** This is an exception to "secrets are never stored in Postgres", recorded as one.
- **One account per server.** Every session that may use a server acts as the account an admin connected.
- The owner handed over the how. Approach 1 below.

**Intent.** §17.10 gave kōjō external MCP servers with one way to sign in: a fixed value in one header, from `kojo.yaml`. Most hosted MCP servers (issue trackers, docs, error tracking, CRMs) accept only OAuth: a person signs in once in a browser and the client keeps a token it has to refresh. Servers inside a company sit behind what that company already uses: a client certificate, Basic auth on a gateway, an API key in the URL, or the cloud's own identity (an IAM-signed request, an identity token). Today none of those can be connected, so the servers that hold a team's knowledge are the ones kōjō cannot read. This section adds those logins for `url` servers, with the rule §17.10 set kept whole: the login is used in kōjō's process and never reaches a sandbox, a CLI or a model.

Before this design:
- `mcpclient.Options` has one header and one value. No code reads `WWW-Authenticate`; a 401 is only reported (`the credential was refused (HTTP 401)`).
- `credentials.<name>` in `kojo.yaml` is a value, a header name, a format and hosts.
- Nothing secret is in Postgres, and there is no encryption helper anywhere in the binary. Nothing refreshes anything across replicas.

**Goals, non-goals, anti-goals**

- Goals:
  - An admin adds a hosted MCP server's address in the dashboard, presses Connect, signs in at the provider, and sessions can use the server. No restart, no edit of `kojo.yaml` when the provider registers clients itself.
  - A machine-to-machine OAuth client (client credentials) works with no person.
  - Basic auth, a client certificate, a query-string key, and AWS, Google and Azure identities work for `url` servers, each bound to the hosts `kojo.yaml` lists.
  - Several kōjō servers share one login: either can finish a Connect the other started, and they never refresh the same token twice.
  - A login that stops working says so where an admin looks (the MCP settings page, doctor), and a session without it goes on without that server's tools, as with any server that is not available.
- Non-goals:
  - A login per person. Per-person tokens would need each requester to sign in before their session runs; the owner chose one account per server.
  - The new logins for `command` servers, kits, engines and plugins. Those get credentials from kojo-proxy, which sets a header on a host; it would have to rewrite URLs, sign requests, present certificates and re-read tokens before they expire. Basic auth is the exception: it is a header, so it works everywhere a credential does.
  - Connect from the CLI or MCP (the flow needs the browser that started it). OAuth for kōjō's own MCP endpoint. Enterprise-managed authorization (the SDK's `extauth.EnterpriseHandler`). OAuth client authentication by certificate or signed JWT. The older HTTP+SSE transport.
  - Keeping an idle login alive on a schedule.
- Anti-goals:
  - A token, password, key or client secret in a step, a note, an audit entry, a log line, the dashboard, a report or an error text.
  - A token sent to another address than the one it was obtained for, including after someone edits the server's `url`.
  - A dashboard admin making kōjō present its cloud identity, a client certificate or a client secret to a host the person who deploys kōjō did not list.
  - A session waiting for a person to sign in.

**Approaches**

1. **kōjō's server owns the flow** (picked). Connect is a dashboard action: kōjō discovers the authorization server, registers itself if needed, redirects the admin, receives the callback and stores the result encrypted. A dial reads the stored token and refreshes it under a row lock. The static logins are new types of `credentials.<name>`. It needs an encryption key in `kojo.yaml` and one table. It is the only one of the three that works with several replicas and across restarts.
2. **The SDK's `AuthorizationCodeHandler` as it is**, with a fetcher that waits for the callback. Least code. But the handler keeps the state, the PKCE verifier and a dynamic registration in one process's memory with no hook to load or save them, so a callback that reaches another replica, or a restart, loses the flow; and it runs when a call gets a 401, which would make a session wait for a person.
3. **No stored tokens**: an operator runs the flow elsewhere and puts a refresh token in the environment. No exception to the Postgres rule. But providers rotate refresh tokens: the value in the environment is stale after its first use, and replicas cannot share the new one.

**Design**

1. **Two places, as before.** `kojo.yaml` holds secrets and says where each may go; `settings/mcp` (day-2, admin) names them. What is new in day-2 config holds no secret: an `oauth` block and a `client_cert` name.

   ```yaml
   # kojo.yaml
   secrets:
     key: ${KOJO_SECRETS_KEY}          # needed only for OAuth sign-in
   credentials:
     docs-key:  {value: "${DOCS_KEY}", hosts: [mcp.docs.example, mcp.internal.example]}   # type: header, as today
     wiki:      {type: basic, username: kojo, value: "${WIKI_PASSWORD}", hosts: [wiki.example]}
     maps:      {type: query, param: key, value: "${MAPS_KEY}", hosts: [maps.example]}
     internal:  {type: client_cert, cert_file: /etc/kojo/tls/tls.crt, key_file: /etc/kojo/tls/tls.key, hosts: [mcp.internal.example]}
     gateway:   {type: aws, region: us-east-1, service: bedrock-agentcore, hosts: [gw.example]}
     tools:     {type: google, audience: "https://tools-abc.a.run.app", hosts: [tools-abc.a.run.app]}
     graph:     {type: azure, scope: "api://0000/.default", hosts: [mcp.graph.example]}
     crm-app:   {type: oauth_client, client_id: abc, value: "${CRM_CLIENT_SECRET}", token_hosts: [auth.crm.example], hosts: [mcp.crm.example, mcp.billing.example]}
   ```

   ```yaml
   # settings/mcp
   servers:
     tracker:  {url: "https://mcp.tracker.example/mcp", oauth: {}, tools: [search_issues]}
     crm:      {url: "https://mcp.crm.example/mcp", oauth: {client: crm-app, scopes: [read]}, tools: [find_account]}
     billing:  {url: "https://mcp.billing.example/mcp", oauth: {grant: client_credentials, client: crm-app}, tools: [invoice]}
     internal: {url: "https://mcp.internal.example/mcp", client_cert: internal, credential: docs-key, tools: [lookup]}
   ```

2. **Credential types** (`credentials.<name>.type`, default `header`).

   | Type | Fields besides `hosts` | What a `url` server's request gets |
   |---|---|---|
   | `header` | `value`, `header`, `format` | as today |
   | `basic` | `username`, `value` (the password) | `Authorization: Basic …` |
   | `query` | `param`, `value` | the parameter added to the request's query |
   | `client_cert` | `cert_file`, `key_file` (PEM) | the certificate in the TLS handshake |
   | `aws` | `region`, `service`, optional `role_arn` | a SigV4 signature, from kōjō's default AWS credential chain |
   | `google` | `audience` or `scopes` (exactly one) | `Authorization: Bearer` an identity token for the audience, or an access token with the scopes, from Application Default Credentials |
   | `azure` | `scope` | `Authorization: Bearer` an Entra ID token from `DefaultAzureCredential` |
   | `oauth_client` | `client_id`, `value` (the client secret), `token_hosts` | nothing by itself: a server's `oauth` block names it as its `client` |

   - `hosts` is required for every type but `header` (which keeps today's doctor warning) and says where what the credential yields may be sent: an admin who points a server at another host gets a refusal, not kōjō's identity sent there. For an `oauth_client`, `hosts` are the MCP servers its tokens may go to and `token_hosts` (required) the hosts its secret may go to: the token and revocation endpoints. Without the first, an admin could get a token with the deployer's secret and have kōjō send it to a server of their own.
   - **One resolver.** Today two places resolve a server's credential: `urlCredential` in the core, through `namedCredential`, and doctor's `lookupCredential`. They become one function both call. It is told who is asking (a `url` server, a `command` server's `env`, a kit, an engine, a plugin), which `namedCredential` cannot tell today, and reads logins from the store, which doctor's check does not have today.
   - Every type but `header` and `basic` can be named only by a `url` MCP server; the resolver refuses it for a kit, an engine, a plugin and a `command` server's `env`, with the reason. `basic` resolves to a header value and works wherever `header` does, except as an engine's key, whose header and format its adapter sets.
   - `settings/mcp`'s `credential` takes any type but `client_cert` and `oauth_client`; `client_cert` takes that type only and may stand beside `credential` or `oauth`. The certificate is presented to the server's own origin (scheme, host and port) and to nothing else: the discovery probe and the protected resource metadata are on that origin and get it; an authorization server's metadata, registration, token endpoint and revocation get it only when they are on that same origin, never on another, even one its `hosts` list. `credential` and `oauth` exclude each other. The type is checked where `kojo.yaml` is visible (the dial and doctor), as a credential's existence is today.
   - A `client_cert`'s files are read at first use and again when either file's modification time changes, so a rotated certificate needs no restart.
   - The cloud identities are the ones the model providers of `bedrock`, `vertexai` and `azure` already resolve; tokens are cached in memory until one minute before they expire. No new module: the SigV4 signer is in `aws-sdk-go-v2`, identity tokens in `cloud.google.com/go/auth`.
   - A `query` key is added by the transport to a copy of the request, so the address the SDK and Go's `url.Error` report never has it.

3. **`oauth` on a server.**

   | Field | Meaning |
   |---|---|
   | `grant` | `authorization_code` (default: an admin signs in) or `client_credentials` |
   | `client_id` | a public client registered by hand (no secret) |
   | `client` | the name of an `oauth_client` credential: a client with a secret, registered by hand. Required for `client_credentials`; excludes `client_id` |
   | `scopes` | exactly what to ask for. Default: what the server's challenge or metadata names, plus `offline_access` when the authorization server lists it, so that a refresh token comes with the sign-in |
   | `issuer` | the authorization server, when the MCP server does not say |
   | `registration` | without `client` or `client_id`: `auto` (default), `document` or `dynamic` |

   - **Discovery** follows the MCP authorization specification: the server's `WWW-Authenticate` challenge or its protected resource metadata names the authorization server, whose metadata names the endpoints. A server with no such metadata is taken as its own authorization server unless `issuer` is set. An authorization server's metadata must name the issuer it was read for. When the issuer was discovered (not set in the entry), its authorization and token endpoints must be on the issuer's own host; otherwise Connect refuses, names the hosts, and says to set `issuer` if that authorization server is the right one. A hostile server could otherwise name itself issuer, send the admin to a trusted provider's sign-in and have kōjō post the code to its own token endpoint. PKCE with S256 always; the `resource` parameter is the server's address without query or fragment.
   - **Who kōjō is to the provider**, without `client` or `client_id`: a client ID metadata document that kōjō serves at `<server.public_url>/mcp/oauth/client.json` (when the authorization server says it reads them and `public_url` is https), else dynamic client registration. `registration: dynamic` is for a kōjō the provider cannot reach. With neither, Connect says to register a client by hand and set `client_id`. The redirect address is always `<server.public_url>/mcp/oauth/callback`.
   - **`client_credentials`** needs no Connect and no stored token: each kōjō server asks for a token at its first dial and keeps it in memory until one minute before it expires.
   - Every request of discovery, registration, exchange, refresh and revocation goes through `mcpclient.GuardedTransport` (public addresses only, except `mcp.private_hosts` and dev mode), refuses a redirect to another origin and has 15 seconds. `GuardedTransport` checks addresses only, so the flow itself requires https for every endpoint; plain http is accepted on loopback in dev mode and nowhere else. The SDK's metadata readers are looser in one way (plain http on loopback in every mode) and stricter in another (a literal private IP is refused whatever `mcp.private_hosts` lists), so kōjō checks each address before it calls them, and an authorization server on a private network is named by host name. Token and registration answers are read up to 64 KiB; metadata up to the SDK's 1 MiB. The addresses come from the server's own metadata, so they are untrusted: a client secret goes only to its credential's `token_hosts`.

4. **Connect** (dashboard, admin, a signed-in person or dev mode's local admin; an API token is refused with 403).

   ```mermaid
   sequenceDiagram
     participant A as Admin's browser
     participant K as kōjō (any replica)
     participant M as MCP server
     participant S as Authorization server
     A->>K: POST /api/v1/mcp/logins/connect {scope, server}
     K->>M: request without a token
     M-->>K: 401, where its metadata is
     K->>S: metadata, registration if needed
     K-->>A: {issuer, authorize_url} and the flow cookie
     Note over A: the dialog names the host to sign in at
     A->>S: sign in, consent
     S-->>A: redirect to /mcp/oauth/callback?code&state&iss
     A->>K: callback with both cookies
     K->>S: code and PKCE verifier for tokens
     K->>K: seal, store, audit mcp.login
     K-->>A: back to Settings › MCP, "Connected"
   ```

   - The flow's state (state value, PKCE verifier, scope, server, resource, issuer, client, who started it) is bound to the browser that started it by a cookie sealed with the secrets key, valid 10 minutes and cleared at the callback, so any replica can finish it and nobody can make an admin's browser finish a flow it did not start. The callback checks the state in constant time, `iss` against the discovered issuer when the authorization server sends it, and that the signed-in admin is the one who started.
   - Before the redirect the dialog shows the host the browser will go to (the authorization endpoint's), the issuer when it is another, and one sentence: every session that may use this server will act as the account you sign in with; use a service account.
   - `iss` in the callback is required when the authorization server's metadata says it sends one.
   - A dynamic registration made for an attempt is stored (sealed) as the row's pending part before the redirect, so a second attempt reuses it.
   - Connecting again replaces the login only when its callback succeeds: until then, and after an attempt nobody finished, the login in use keeps working. Audit: `mcp.login` by the admin (scope, server, issuer, scopes granted).

5. **What is stored.** Table `mcp_logins` (the next migration), one row per scope and server name:
   - In clear: scope, server, resource (the address the login is for), issuer, token endpoint, client ID and how it was registered, status (`registered`, `connected`, `needs_login`), scopes granted, the access token's expiry, who connected it and when, an account label when the token answer carried an ID token (shown only, not verified, one plain line), the last failure in fixed words, the key ID.
   - Sealed: access token, refresh token, a dynamic registration's client secret; and, apart from those, the pending registration of a Connect not yet finished. AES-256-GCM with a random nonce; the key is derived from `secrets.key` (HKDF-SHA256, label `kojo/secrets/v1`); the tokens' additional data is the scope, server and resource, and the issuer, client ID, registration, token endpoint and revocation endpoint, which stay in clear and are authenticated by the seal (the pending part's is the scope, server, resource and the word `pending`), so a row copied onto another server does not open, nor one whose clear fields were edited outside kōjō, and the endpoints a refresh and a revocation go to are believed only through the seal.
   - `secrets.key` is at least 32 bytes; `secrets.previous_keys` lists keys still accepted for reading. At start the leader (`TryLead("secrets")`) seals again every row under a previous key. Without `secrets.key`: Connect answers 503, a server with an `authorization_code` login is not available, and doctor fails it by name. Everything else in this section works without the key.
   - The chart generates the key next to the session secret (`<fullname>-generated`, key `KOJO_SECRETS_KEY`, kept by `lookup`, off to bring your own); the dev stacks generate one per install into their env file.
   - A login belongs to the scope whose `settings/mcp` holds the server's entry: the org's entry has one login for every repository; a repository's own entry (which replaces the org's whole) has its own.

6. **Using it.** `mcpSet.dial` and doctor's probe resolve a server's login in one place.
   - A stored login is used only when its status is `connected`, its resource is the entry's `url` now, and its issuer and client are the ones the entry names, where the entry names them. Nothing is discovered again at a dial: refresh goes to the stored token endpoint, and a provider that moved, or a changed `server.public_url` (the document's client ID), shows as a refresh that fails. Otherwise the server is not available, with the note `not connected: an admin connects it in Settings › MCP`.
   - An access token with less than a minute left is refreshed first. **Refresh takes the row** (`SELECT … FOR UPDATE`, through a store method shaped like `UpdateCampaign`, after an in-process lock per login): the holder reads the row again, and if another kōjō server already refreshed it, uses that; otherwise it calls the token endpoint (15 seconds) and writes the new tokens before it lets go. Refresh tokens rotate, and a provider that sees one used twice revokes the grant, so two replicas must never both send it.
   - A 401 with a token that is not yet due forces one refresh and one retry of that request. A second 401 is the server's answer.
   - A sign-in that came without a refresh token lasts until its access token expires; the settings page says so and until when.
   - `invalid_grant` at refresh sets `needs_login`, audited `mcp.login.lost` by `kojo`. A failure that may pass (5xx, 429, a timeout) changes nothing and fails only that dial.
   - A 403 that asks for more scope fails the call; the last failure names the scope. Nobody is asked at run time.
   - `redact` also replaces the access and refresh tokens, a Basic password and its header value, and a query key raw and escaped.
   - Counter `kojo_mcp_login_refresh_total{server, outcome}` (`ok`, `failed`, `lost`).

7. **Disconnect and leftovers.** `DELETE /api/v1/mcp/logins?scope=&server=` (admin, tokens allowed) deletes the row first, then revokes the tokens when the authorization server has a revocation endpoint (best effort, bounded, on a context that outlives the request), then audits `mcp.logout`: a provider that hangs cannot keep the login in place. Removing a server, or changing its `url`, `issuer` or `client_id`, deletes nothing: the login no longer matches and is not used. The settings page lists such logins under "Logins without a server" with Remove, and doctor warns about them.

8. **Surfaces.**
   - **Dashboard**, Settings › MCP: the credential field becomes a select of `kojo.yaml`'s credential names with their types and hosts (`GET /api/v1/credentials`, admin, never a value); a Login choice per `url` server (none, a credential, OAuth sign-in, OAuth client credentials) and a client certificate select; per server a state with Connect, Connect again or Disconnect:

     ```
     tracker   https://mcp.tracker.example/mcp   ● Connected as kojo-bot · by ana, 8 Dec     [Disconnect]
     crm       https://mcp.crm.example/mcp       ○ Not connected                             [Connect]
     wiki      https://wiki.example/mcp          ▲ Sign-in expired 2 Dec                     [Connect again]
     ```
   - **API**: `GET /api/v1/mcp/logins?scope=`, `POST /api/v1/mcp/logins/connect`, `DELETE /api/v1/mcp/logins`, `GET /api/v1/credentials` (all admin); `GET /mcp/oauth/callback` (the two cookies); `GET /mcp/oauth/client.json` (public). `GET /api/v1/mcp/servers` rows gain `login` (kind and status).
   - **MCP and CLI**: listing and disconnecting (`kojo_mcp_logins`, `kojo_mcp_login_remove`; `logins` and `logout` beside the command that lists MCP servers), and `kojo_credentials` for the credential names, types and hosts (one tool per API operation, as everywhere). No Connect.
   - **Doctor**, `mcp <name>`: a missing or mistyped credential, a credential type the server cannot use, a certificate that does not parse, does not match its key or has expired (a warning from 14 days before), no secrets key, not connected, sign-in expired; then the tool listing as today, with the login. A cloud identity that cannot be resolved is named with the provider's own words in the log and fixed words in the check.
   - **Docs**: `mcp-servers.md` stays the overview and gets its first subpage, `mcp-servers/logins.md` (one section per login, the Connect diagram, a screenshot of the settings page from `test/dashdev`, an illustration), `manage/objects.md` (`settings/mcp`), the config reference (generated), `security.md` (what is in Postgres and under which key, one account per server, what a database reader and a dashboard admin can and cannot do, and the limit below), the chart page. CLAUDE.md's secrets convention gains the exception.

9. **Other parts of kōjō.** The CLI engines see only the `kojo` relay, and `url` servers are dialled in kōjō's process, so every login here works for them with no change. §17.11's curator will reach its sources through the same dial. Reports and the replay show nothing new.

**Tests and verification**

- A fake MCP server and authorization server in one test package (`httptest`): protected resource metadata, the challenge, authorization server metadata, a client ID metadata document fetch, dynamic registration, authorize with PKCE checked, token, refresh with rotation and revocation of the grant on reuse, a revocation endpoint, `iss`. The same fake runs in `test/dashdev` so the pages can be driven in Chromium.
- In process with two `App`s on one Postgres (`integration`): Connect started on one and finished on the other; twenty dials on both at an expired token send one refresh; with the row lock taken out the fake revokes the grant and the test fails.
- Each anti-goal has a test: a hostile server's metadata naming a private address, another host for the token endpoint with a client secret, and a redirect; a row copied to another server; the server's `url` edited after Connect; a callback with another browser's state, a replayed one, a wrong `iss`, another admin; an API token on Connect; every token and key searched for in steps, notes, audit entries, logs and API answers.
- Each credential type against a fake that checks it: Basic, the query parameter (and the error text of a refused connection), a TLS server that requires a client certificate (and a rotated file), SigV4 checked by recomputing it from static credentials, Google tokens from a fake token endpoint and Azure's from a fake `azcore.TokenCredential`, as `internal/models` tests them.
- `storetest` for the login table and the locked update on both stores; `make schema-check`; the docs examples; `test/chart` for the key.
- Verification table: nothing here will have run against a real authorization server or a real cloud. The row says so and names what to check first (a provider that rotates refresh tokens, one with dynamic registration, one with a metadata document, a real IAM-protected gateway).

**Settled by the designer** (the owner handed over the how):

- The static logins are `kojo.yaml` credential types, not fields of `settings/mcp`: day-2 config names secrets and identities and never holds or aims them.
- A key of its own (`secrets.key`), not one derived from the session secret: changing the session secret signs everyone out, and should not also disconnect every server.
- A client secret registered by hand lives in `kojo.yaml`; only what a flow produces (tokens, a dynamic registration) is in Postgres.
- The flow is written on the SDK's `oauthex` (new to this repository) and `golang.org/x/oauth2` (which the dashboard's own sign-in uses), with its state in a cookie as that sign-in keeps it, not on the SDK's `AuthorizationCodeHandler`: the handler has hooks for tokens (`InitialTokenSource`, `NewTokenSource`) but none for the state, the verifier or a dynamic registration.
- Connect needs a person at the dashboard; an API token cannot connect, as it cannot approve a self-improvement proposal.
- Logins that no longer match are kept until removed, not deleted when the config changes: a rollback of `settings/mcp` then needs no new sign-in.
- Azure is included with AWS and Google although the owner said "cloud identity" without naming clouds: these are the three the model providers already authenticate to.
- After the builder check: a client with a secret is a credential type of its own with the hosts its tokens and its secret may go to; a discovered issuer's endpoints stay on its host; a dial compares the stored login with what the entry states and discovers nothing; Connect again keeps the working login until it succeeds; `offline_access` is asked for by default; a client certificate goes to the server's origin only.
- **A limit that stays.** kōjō is one public client everywhere when it uses the metadata document. An authorization server that passes the sign-in on to another provider can then have that provider's code sent to its own token endpoint; only a provider that sends `iss` lets kōjō see it. The dialog names the host the browser is sent to, and the docs say to sign in only at the provider of the server being connected.

**Left to the builder**

- Whether tokens reach the request through the SDK's `OAuthHandler` field or a `RoundTripper` of kōjō's own (SigV4 and the query key need the second anyway); how the POST body is replayed for the retry after a 401.
- Whether the flow's state is all in the sealed cookie or in the row with the cookie holding only the state value; either way under 4 KiB of cookie.
- The exact SigV4 call and payload hash for a streamed answer; the `idtoken` package's call; which claims of an ID token make the account label.
- Whether `TestMCPCoversTheAPI` counts Connect as an operation that needs a tool; if it does, a tool that answers that Connect is done in the dashboard.
- Where `logins` and `logout` hang in the CLI tree; the dashboard's dialog and state wording.
- `make e2e` gets no scenario: the dev stacks' mocks are reached by service name over plain http, which the flow accepts on loopback only. The in-process test with two `App`s is the end-to-end one.

## 18. References

- Strands Factory announcement — https://strandsagents.com/blog/introducing-strands-factory/
- Docker Sandboxes — https://www.docker.com/products/docker-sandboxes/
- Docker Sandboxes credentials — https://docs.docker.com/ai/sandboxes/security/credentials/
- Docker Sandboxes API (experimental) — https://docs.docker.com/reference/api/sandboxes/latest/
- Kubernetes Agent Sandbox — https://github.com/kubernetes-sigs/agent-sandbox · https://agent-sandbox.sigs.k8s.io/docs/
- Running Agents on Kubernetes with Agent Sandbox — https://kubernetes.io/blog/2026/03/20/running-agents-on-kubernetes-with-agent-sandbox
- E2B open source — https://e2b.dev/open-source
