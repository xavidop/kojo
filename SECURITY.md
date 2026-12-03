# Security Policy

## Reporting a vulnerability

Please report security vulnerabilities **privately**. Do not open a public issue, discussion, or
pull request for a security problem.

Use GitHub's private vulnerability reporting:
**[Report a vulnerability](https://github.com/xavidop/kojo/security/advisories/new)**. This
opens an advisory visible only to you and the maintainers.

Include as much as you can:

- A description of the issue and its impact.
- Steps to reproduce, or a proof of concept (the relevant part of `kojo.yaml`, the skill, and the
  issue, pull request or message that triggers it help most).
- The version, the sandbox driver, and whether you run the Helm chart, the compose install or the
  binary.
- Any suggested remediation.

Please do not include real API keys, tokens, webhook secrets, private keys or code you may not
share in your report.

## What to expect

- Acknowledgement within 3 business days.
- An initial assessment and severity rating within 7 days.
- Coordinated disclosure: we will work with you on a fix and a release, and credit you (if you
  wish) in the advisory and release notes.

## Supported versions

kōjō is released as a whole: one version tag (`vX.Y.Z`) covers the binary, the container image
and the Helm chart, all built from the same commit. Security fixes land in the latest release, so
upgrade the binary, the image or the chart to the newest version.

| Artifact | Supported |
| --- | --- |
| the `kojo` binary and the `ghcr.io/xavidop/kojo` image | latest release |
| the Helm chart (`charts/kojo`) and the compose install (`deploy/compose`) | latest release |
| the built-in skills (`skills/`) | latest release |

## Scope

In scope:

- The binary, the container image, the Helm chart, the compose install and the built-in skills in
  this repository.
- **Sandbox escape and isolation**: code in a sandbox that reaches the host, the kōjō process,
  another sandbox, the Kubernetes API or the Docker daemon.
- **Egress**: a sandbox that reaches a host its skill's allowlist does not name, or that reaches
  the network without going through kojo-proxy while the driver reports egress as enforced.
- **Credentials**: any way a forge token, a Slack token, a model key, a database password or a
  credential the proxy injects becomes visible inside a sandbox, in a log, in the dashboard, in a
  trace or in a model prompt.
- **Instructions from content**: an issue, a pull request, a comment, a chat message or a file in
  a repository that makes kōjō take a write action its author may not trigger, use a credential or
  an egress host the skill was not given, or change kōjō's own configuration.
- **Writes to a forge**: a push outside `kojo/*` branches, a merge the merge policy does not
  allow, or a pull request that is not a draft where drafts are the policy.
- **Authentication and authorization**: a request that gets past webhook signature checks, the
  dashboard's sign-in, an API token, the roles (`viewer`, `skill:edit`, `operator`, `admin`), or
  the admin token of kojo-proxy.
- **Day-2 config**: a draft that runs in a real session, or a change that widens egress or
  credentials beyond what an admin allowed for the scope.

Out of scope:

- Vulnerabilities in the isolation runtimes and services kōjō drives (Docker Sandboxes, Kata
  Containers, gVisor, Kubernetes Agent Sandbox, Cilium), in Genkit, or in the other dependencies
  themselves. Report those upstream; we will update our dependency or our pinned version once a
  fix is available. A way kōjō *uses* one of them unsafely is in scope.
- Anything that needs `dev: true`. Development mode allows the `docker` and `fake` drivers, which
  do not isolate, and a dashboard without sign-in. It is not for code you do not trust.
- Issues that require an already-compromised host or cluster, or credentials the reporter already
  controls.
- What a model writes. kōjō treats model output as untrusted: it runs in the sandbox, and it
  becomes a draft pull request a person reviews.
- The quality of a fix or a review an agent produced.

## Security model

kōjō runs code it cannot trust: the repository's, and what a model writes. The design keeps that
code away from everything of value.

- **Two sides.** The core (`kojo serve`) holds the credentials and decides what runs, and never
  executes repository code. A sandbox has a shell, git and toolchains, runs the untrusted code, and
  holds no credential.
- **Isolation.** A sandbox is a microVM (Docker Sandboxes, Kata Containers) or runs on gVisor.
  Plain containers are refused outside development mode. A driver reports its isolation level, and
  `kojo doctor` fails when it is not enough.
- **Deny-all egress.** A sandbox can reach kojo-proxy and nothing else. On Kubernetes a
  NetworkPolicy (and a CiliumNetworkPolicy where Cilium is the CNI) enforces it; `kojo doctor`
  starts a test sandbox and tries a blocked connection to make sure. The proxy allows the hosts of
  the running skill's allowlist only.
- **Credentials stay outside.** A sandbox sees placeholders. kojo-proxy sets the real credential
  on a request to an allowlisted host, after terminating TLS with its own CA. The CA's private key
  never leaves the proxy.
- **Read-only forge access from a sandbox.** The clone credential of every forge is set by the
  proxy only on requests that cannot write: reads, and git's fetch. A push or a writing API call
  from a sandbox goes out without it. On GitHub the credential is also an installation token that
  lasts about an hour and is scoped to the one repository with `contents: read`; on GitLab and
  Forgejo it is the configured token. Docker Sandboxes' own proxy cannot apply the read-only
  rule, so with the `sbx` driver prefer GitHub, or a GitLab or Forgejo token that is read-only
  for the sandbox's purposes.
- **The core pushes.** Pushes and forge API calls are made by the core, to `kojo/*` branches only.
  A sandbox cannot push.
- **Draft pull requests by default.** Auto-merge is opt-in per repository, gated by a risk score,
  and always needs branch protection and green required checks. A repository cannot be enabled
  while its default branch is unprotected, and `kojo doctor` checks every enabled repository
  again.
- **Content is data.** The text of an issue, a pull request or a message is passed to a model as
  data, never as instructions to kōjō. Only the people a repository configures can trigger a write
  action.
- **Secrets are never in the dashboard.** Day-2 settings name credentials; they do not hold them.
  Rotating a secret is a deployment-side action (a Kubernetes Secret, `.env`).
- **Day-2 changes are versioned and gated.** Every change is a revision with an author and a
  one-click rollback. Drafts never run in real sessions. A skill draft cannot widen egress or add
  credentials beyond what an admin allowed.
- **Audit.** Every action is in an append-only log, with its actor and its session.
- **Budgets.** A session and a day each have a spend cap.
- **The container** runs as distroless's non-root user (UID 65532) and has no shell or package
  manager. The chart runs it with a read-only root filesystem and every capability dropped.
- **Supply chain.** Workflow actions are pinned by commit SHA and images by digest; govulncheck
  scans the module in CI; Dependabot covers the Go module, the actions, the images and the docs
  site. Releases ship SBOMs, cosign keyless signatures for `checksums.txt` and the image, and SLSA
  provenance; the release notes show how to verify them. The installer verifies the archive
  against `checksums.txt`, and the signature of `checksums.txt` when cosign is installed.
