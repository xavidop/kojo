# Contributing to kōjō

Thanks for your interest. This guide explains how to build and test kōjō, how the repository is
laid out, what a change needs before it merges, and how to add a skill or a sandbox driver.
Contributions are welcome, especially new skills.

## Ground rules

- Be kind. See the [Code of Conduct](CODE_OF_CONDUCT.md).
- **Never commit real credentials**: not in code, tests, fixtures, recordings, example configs or
  issue reports.
- Open an issue before a large change, so we agree on scope before you build it.
- Report security problems privately, as described in [SECURITY.md](SECURITY.md).
- **Sign off your commits** (`git commit -s`). kōjō uses the
  [Developer Certificate of Origin](https://developercertificate.org/): the `Signed-off-by` line
  certifies that you wrote the change or may submit it under the project's license. There is no
  CLA to sign.

kōjō is licensed under the [Apache License 2.0](LICENSE). A contribution is made under the same
license.

## Build and test

You need **Go 1.27 or newer**. kōjō is one Go module and one binary.

```bash
git clone https://github.com/xavidop/kojo
cd kojo
make build       # go build ./... and write bin/kojo
make all         # what CI runs: fmt, vet, check-claims, schema-check, test, lint
```

**Run `make all` before each commit.** CI runs the same checks, plus the race detector, coverage
and the suites below.

Other targets (`make help` lists them all):

```bash
make test             # unit tests, the surfaces against fakes, driver conformance on the fake driver
make race             # the same with the race detector
make lint             # golangci-lint
make lint-integration # golangci-lint -tags integration
make integration      # go test -tags integration ./... against a throwaway Postgres with pgvector (needs Docker)
make conformance      # the driver conformance suite; DRIVER=docker|k8s|sbx runs it on a real driver
make dev-sbx          # the local stack: kōjō, Postgres, Forgejo, the Slack mock, mock models
make dev-kind         # the same on a kind cluster, through the Helm chart, with Cilium and gVisor
make e2e              # the end-to-end scenarios of test/e2e, against the running dev stack
make dev-down         # stop both stacks and delete their data
make eval             # the skill evals with recorded models (kojo eval --all --local); SKILL=<name> for one
make record           # the evals against the live model, written as recordings to review (needs ANTHROPIC_API_KEY)
make vuln             # govulncheck, minus the IDs in .github/govulncheck-ignore (reasons inside)
make schema           # regenerate schemas/*.json and the config reference page from the Go structs
make check-claims     # the README and the docs against the CLI: every command named exists, every command is documented
make notices          # regenerate THIRD_PARTY_LICENSES.csv and THIRD_PARTY_NOTICES.md after a dependency change
make docker           # build the image locally as ghcr.io/xavidop/kojo:dev
make toolchain        # build the sandbox toolchain image as ghcr.io/xavidop/kojo-toolchain:dev and smoke-test it
make helm-lint        # helm lint the chart with every values file under charts/kojo/ci, and validate the kojo.yaml it renders
make helm-test        # install the chart on a kind cluster with chart-testing (needs Docker)
make site-build       # build the docs site (Node 22 through nvm)
make site-linkcheck   # build the site and fail on a broken internal link
```

### Build tags

A build tag turns a set of files on at build time. kōjō uses two:

- `integration` marks the suites that need something outside the process: Postgres, a Docker
  daemon, a kind cluster, the `sbx` CLI. `make all` does not run them. CI type-checks them with
  `go vet -tags integration` and lints them with the same tag, so a refactor cannot leave them
  behind. A suite whose backend is missing skips itself and says which capability was missing;
  `scripts/conformance.sh` turns a driver that was skipped as a whole into a failure.
- `e2e` marks the end-to-end scenarios of `test/e2e`. They run against a dev stack that is
  already up and find it through the `KOJO_E2E_*` variables the dev scripts write to
  `.kojo/e2e.env`. `make e2e` runs them, and fails when a scenario skipped itself.

### The local stacks

Both stacks run with no cloud account and no API key. A throwaway Forgejo is the forge, with a
demo repository (a small POSIX sh program with a real bug), an issue that reports the bug, a
maintainer account and the bot account kōjō acts as. The Slack mock of `test/slackmock` records
what kōjō posts and delivers mentions and button clicks on request. The mock model provider
answers every model call from `testdata/recordings/dev`; `KOJO_LIVE_MODELS=1` calls the real
providers instead.

- `make dev-sbx` uses `deploy/compose` with its development overlay. Where kōjō runs depends on
  the sandbox driver:
  - With Docker Sandboxes (`sbx`) installed, kōjō runs **on your machine** (`bin/kojo serve`, in
    the foreground) and the other services in compose. The `sbx` CLI talks to the sandboxd of
    the host it runs on, so kōjō cannot drive it from a container. That is also how the real
    single-VM install works (`deploy/compose`, `deploy/systemd`).
  - Without it, or with `scripts/dev-sbx.sh --docker`, everything runs in compose on the docker
    driver. Sandboxes are plain containers on an internal network whose only other member is
    the `kojo-proxy` service. Fine to develop kōjō, not an isolation boundary. CI uses this mode.
- `make dev-kind` runs `test/kind/up.sh` (a kind cluster with Cilium, a node image with gVisor,
  and the pinned Agent Sandbox release), then installs `charts/kojo` from the working tree.
  `test/kind/versions.env` pins every version of that stack, and the chart vendors the same Agent
  Sandbox release (`scripts/vendor-agent-sandbox.sh`).

With a stack up, comment `@kojo-bot fix this` on the issue of the demo repository and watch the
session in the dashboard, or run `make e2e`.

## Repository layout

- `cmd/kojo`: the binary. `kojo serve` is the server, `kojo proxy` the standalone egress proxy,
  and the rest is the CLI.
- `internal/`: everything else in Go.
  - `core`: the orchestrator, the subagents, the goal critic, the merge policy and the scheduler.
  - `surfaces`: where requests come from and answers go: `github`, `gitlab`, `forgejo`, `bitbucket`, `slack`,
    behind the `forge` and `chat` interfaces.
  - `sandbox`: the driver interface and the drivers: `k8s` (Kubernetes Agent Sandbox), `sbx`
    (Docker Sandboxes), `docker` (plain containers, development only) and `fake` (tests).
  - `proxy`: kojo-proxy, the egress proxy that allowlists hosts and injects credentials.
  - `store`: Postgres. The job queue, sessions, team memory, the audit log, schedules and the
    day-2 config revisions, with an in-memory store for tests.
  - `skills`: the `.factory/` loader, skill layering, validation and kit generation.
  - `config`: `kojo.yaml` (the deployment config) and the day-2 config that is edited in the
    dashboard.
  - `models`: the model gateway, the mock provider and the recorder.
  - `dashboard`: the web UI and its API.
  - `doctor`, `eval`: what `kojo doctor` and `kojo eval` run.
- `skills/`: the built-in skills. All of them are public; each is a `SKILL.md`, a `goals.yaml`
  and a `kit.yaml`.
- `evals/`: the fixture repositories `kojo eval` runs skills on, and the configs `make eval`
  and `make record` use.
- `schemas/`: the JSON Schemas of `kojo.yaml` and the `.factory/` files, generated by
  `make schema`.
- `charts/kojo`: the Helm chart.
- `deploy/compose`: the single-VM install (Postgres in a container, kōjō on the host next to
  `sbx`), and the development overlay that runs everything in compose.
- `deploy/systemd`: the unit that runs `kojo serve` on the host.
- `deploy/toolchain`: the image a sandbox runs when a skill's kit names none.
- `test/`: `conformance` (the suite every sandbox driver must pass), `e2e` (the end-to-end
  scenarios), `kind` (the kind stack) and `slackmock` (the Slack mock).
- `testdata/recordings`: the recorded model responses the mock provider replays: `evals/` for
  the skill evals, `dev/` for the dev stacks and the end-to-end scenarios.
- `site/`: the Astro documentation site. `site/public/install.sh` is the installer.
- `scripts/` and `.github/scripts/`: what the Makefile and CI call.
- `docs/design.md`: the design document.

## Tests

Each layer catches a different kind of mistake. Put a test in the lowest layer that can catch
yours.

| Layer | What | Runs |
|---|---|---|
| Unit | The orchestrator, the critic, the merge policy, config revisions, skill layering, schema validation | `make test`, every pull request |
| Driver conformance | One shared suite against every sandbox driver: create, exec, copy, destroy, persistence across restarts, egress allow and deny, credential injection, no secret visible inside the sandbox, TTL cleanup | fake and docker on every pull request; k8s on kind on every pull request; sbx where the runner has KVM |
| Surfaces | GitHub (recorded webhooks and API fakes), GitLab, Forgejo, Bitbucket (API fakes from its documented payloads), the Slack mock | every pull request |
| End to end | Whole flows on a dev stack (`test/e2e`): a comment on a Forgejo issue to a draft pull request, a Slack mention to a threaded reply, a day-2 change that applies live and rolls back | every pull request with mock models, nightly with live models |
| Skill evals | `kojo eval` for every skill that has fixtures, against the fixture repositories | every pull request with recorded models, nightly with a live model |
| Security | `test/security`: prompt injection in an issue, requests from people who may not trigger writes, tool and path limits of a subagent, the `kojo/*` branch rule. Blocked egress, credential injection that cannot write, and no secret inside a sandbox are the conformance suite's and the proxy's tests | every pull request (`make test`); the driver side with the conformance suite |

- **Every package gets tests**, with testify (`assert`, `require`), table-driven where it fits.
- **No network in unit tests.** A surface tests against a fake of its forge or of Slack, model
  calls against the mock provider, the store against the in-memory store.
- **Recordings are test data.** A recording is picked by who is calling (`purpose`) and by a
  substring of the prompt (`match`), so a changed prompt can stop matching. `make record` runs
  the evals against the live model and writes what it answered to
  `out/recordings/evals/recorded/`. Review a recording like code, make sure no key or token is in
  it, and move what you keep into `testdata/recordings/`.
- **A skipped test is reported.** The sbx suite needs hardware virtualization. Where a runner has
  none, CI shows the job as skipped and says so in the run summary. It never shows it as passed.

## Adding a skill

A skill is a directory under `skills/` with three files: `SKILL.md` (the role, the instructions,
the tools and the model tier), `goals.yaml` (what "done" means: the checks, the constraints and
the judge's rubric) and `kit.yaml` (the sandbox image, its resources, the egress allowlist and the
credentials by name). Open a skill request first if you are not sure it fits. The checklist:

- **Least privilege.** The kit allows the hosts and names the credentials the skill needs, and no
  more. A skill never gets a credential it can push with: the core pushes.
- **Acceptance criteria that can fail.** Prefer commands that must exit 0 over a judge's opinion,
  and cap the diff size.
- **Validation.** `kojo skills validate` accepts it, against the schemas in `schemas/`.
- **An eval.** Add a fixture under `evals/` that the skill can be run on, and put the result of
  `kojo eval <skill>` in the pull request.
- **Recordings.** Add the model responses the eval replays to `testdata/recordings/evals/`
  (`make record` produces them from a live model).
- **Docs.** Its page under `site/src/pages/docs/`, and the skills table of the README.

## Adding or changing a sandbox driver

A driver is a package under `internal/sandbox/` that implements the `Driver` and `Sandbox`
interfaces. Drivers are kept thin, so that a breaking change in an upstream API stays inside one
package. The rules:

- **The conformance suite is the contract.** Add the driver to `test/conformance` behind
  `//go:build integration` and make every case pass. A case the driver cannot support is skipped
  with the missing capability named, never deleted.
- **`Health` tells the truth.** It reports the isolation level, and whether a sandbox has any way
  out except the proxy. `kojo doctor` and the dashboard repeat what it says.
- **No credential in a sandbox.** Not in its environment, its files, its command lines or its
  logs. Credentials are set by kojo-proxy on allowlisted hosts.
- **Isolation.** A driver that does not give a sandbox its own kernel (a microVM) or a user-space
  one (gVisor) is for development and must require `dev: true`.
- **Deployment.** If the driver needs something from the install, add it to the Helm chart
  (`charts/kojo`) or the compose file, and to `kojo doctor`.

## Commits and pull requests

- Keep pull requests focused, and reference the issue they resolve.
- Use [Conventional Commits](https://www.conventionalcommits.org/) (`feat:`, `fix:`, `docs:`,
  `chore:`, `refactor:`, `test:`, `ci:`). Releases and the changelog are generated from them:
  `fix:` makes a patch release, `feat:` a minor one, and `feat!:` or `BREAKING CHANGE:` a major
  one.
- Sign off every commit: `git commit -s` adds the `Signed-off-by` line the DCO asks for.
- Keep commits small; each one passes `make all`.
- Scopes are `cli`, `core`, `critic`, `merge`, `scheduler`, `config`, `store`, `sandbox`, `proxy`,
  `models`, `skills`, `dashboard`, `doctor`, `eval`, `schema`, `helm`, `compose`, `site`, a surface
  (`github`, `gitlab`, `forgejo`, `bitbucket`, `slack`, `mcp`) or a driver (`k8s`, `sbx`, `docker`).
- Fill out the pull request template.
- CI must be green before review.
