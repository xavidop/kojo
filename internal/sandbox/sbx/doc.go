// Package sbx is the sandbox driver for Docker Sandboxes: one microVM per
// session, each with its own kernel and a private Docker daemon.
//
// # How it drives sbx
//
// The driver shells out to the `sbx` CLI, which talks to the local sandboxd
// daemon. Docker's HTTP API and SDK only cover cloud sandboxes (a paid
// product), so the CLI is the one documented way to drive local ones. Every
// command line is built in commands.go and run through the Runner seam, so an
// upstream flag change is a one-file edit and the unit tests run against a
// recording fake.
//
// The driver was written against sbx v0.55.0 and the v3 kit format
// (github.com/docker/sandbox-kit-spec). MinVersion is the oldest release that
// has every capability the generated kits use.
//
// # What a sandbox is
//
// Create generates a v3 workload kit for the skill (kit.go): a descriptor with
// the egress allowlist (network-policy@1) and one credential@1 entry per
// credential and host, plus a Dockerfile that starts FROM the skill's image
// and adds the workspace directory. `sbx create` builds the kit and starts a
// mountless sandbox from it: the workspace lives inside the microVM, survives
// stop and start, and is deleted with the sandbox. No host directory is
// shared with a sandbox.
//
// Exec, CopyIn and CopyOut go through `sbx exec` (copies are tar streams over
// exec, so nothing a sandbox produced is written to the host filesystem).
//
// # Guarantees
//
//   - Isolation is a microVM. The sandbox has no path to the host Docker
//     daemon; NeedsDocker starts the image's engine inside the VM. sbx
//     starts the engine an image brings and installs none: an image with
//     the Docker client only (kōjō's toolchain image) gets no daemon.
//   - A real credential never enters the sandbox, its kit, its environment or
//     a command line. The kit names services only. Values are handed to
//     `sbx secret set --sandbox` on stdin and sbx's host proxy writes them
//     into the request header on the hosts the kit lists. The sandbox sees
//     KOJO_CRED_<NAME> placeholders.
//   - Egress is deny by default: the kit's runtime allowlist and the rules
//     ApplyPolicy adds for the sandbox are enforced by sbx's host proxy,
//     outside the VM.
//   - A command that times out is killed inside the VM, with every process it
//     started, and reported with exit code 124.
//
// # Caveats
//
//   - The host needs hardware virtualization (KVM on Linux, Apple silicon on
//     macOS), a signed-in sbx (`sbx login`) and a global network preset.
//     kōjō expects `sbx policy init deny-all`: under `balanced` or `allow-all`
//     every sandbox can also reach the preset's hosts, and Health reports
//     EgressEnforced false for `allow-all`.
//   - sbx fixes credential routes when a sandbox is created. ApplyPolicy
//     refreshes the values of the credentials the kit declared and changes
//     the allowlist, but it cannot add a credential the kit did not declare:
//     that needs a new sandbox.
//   - The image must meet sbx's base image contract: /bin/sh, /bin/bash, tar,
//     git, CA certificates and a non-root `agent` user with uid 1000. The
//     default images are Docker's shell templates.
//   - "*.example.com" matches one label in sbx, not any depth.
//   - sbx has no disk size setting and no TTL for local sandboxes: Disk is
//     ignored and expired sandboxes are removed by Reap.
//   - kōjō must run where sbx runs. The CLI reaches sandboxd through a
//     per-user endpoint that Docker does not document for use from a
//     container.
//
// Everything this package assumes beyond what the docs state is listed in
// assumptions.go.
package sbx
