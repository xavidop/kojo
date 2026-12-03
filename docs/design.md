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

## 17. References

- Strands Factory announcement — https://strandsagents.com/blog/introducing-strands-factory/
- Docker Sandboxes — https://www.docker.com/products/docker-sandboxes/
- Docker Sandboxes credentials — https://docs.docker.com/ai/sandboxes/security/credentials/
- Docker Sandboxes API (experimental) — https://docs.docker.com/reference/api/sandboxes/latest/
- Kubernetes Agent Sandbox — https://github.com/kubernetes-sigs/agent-sandbox · https://agent-sandbox.sigs.k8s.io/docs/
- Running Agents on Kubernetes with Agent Sandbox — https://kubernetes.io/blog/2026/03/20/running-agents-on-kubernetes-with-agent-sandbox
- E2B open source — https://e2b.dev/open-source
