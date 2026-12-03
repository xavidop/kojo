---
layout: ../../../layouts/DocsLayout.astro
title: sbx driver
description: "Sandboxes on one machine: each session in a Docker Sandboxes microVM on the host that runs kōjō. Requirements, configuration, how the driver works, egress and credentials, and its limits."
---

# sbx driver

The driver for sandboxes on one machine. This page is for whoever runs kōjō on a single host with hardware virtualization, as the [single VM install](/docs/deploy/compose/) does; [Sandboxes](/docs/sandboxes/#choosing-a-driver) compares it with the other kinds.

The `sbx` driver runs each session in a Docker Sandboxes microVM with its own kernel and a private Docker daemon. It drives the `sbx` CLI on the host: every operation is an `sbx` command (`sbx create`, `sbx exec`, `sbx secret set`, `sbx policy ...`, `sbx rm`).

What the driver assumes beyond Docker's documentation is listed in [assumptions.go](https://github.com/xavidop/kojo/blob/main/internal/sandbox/sbx/assumptions.go).

## Requirements

- kōjō runs on the same host as sbx, as a host process and not in a container. Postgres can run in compose next to it.
- sbx 0.48.0 or newer.
- Hardware virtualization: a usable `/dev/kvm` on Linux (KVM on, the user in the `kvm` group), or Apple silicon on macOS.
- The user kōjō runs as has signed in and set the deny-all network preset:

```sh
sbx login
sbx policy init deny-all
```

kōjō expects the `deny-all` preset. Under `balanced` or `allow-all`, every sandbox can also reach the preset's hosts, and under `allow-all` the driver reports egress as not enforced. To switch a host that already has another preset:

```sh
sbx policy reset --force && sbx policy init deny-all
```

## Configuration

The `sandbox` block of `kojo.yaml`:

```yaml
sandbox:
  driver: sbx
  ttl: 4h
  sbx:
    binary: sbx
    kits_dir: /var/lib/kojo/sbx-kits
```

| Key | Default | Meaning |
|---|---|---|
| `sandbox.sbx.binary` | `sbx` on `PATH` | The sbx CLI. |
| `sandbox.sbx.kits_dir` | `<user config dir>/kojo/sbx-kits` | Where kōjō writes the kit it generates per skill and its per-sandbox state. Every kōjō process that should see the same sandboxes must share it. |

## How it works

- For each sandbox, kōjō generates an sbx kit (v3 format): a descriptor with the skill's egress allowlist and one credential route per credential and host, and a Dockerfile that starts `FROM` the skill's image. The kit holds names and hosts, never a secret.
- sbx keeps the image of every kit it builds (several hundred megabytes each). kōjō's reaper removes a kit and its image once no sandbox has used it for a day. `make dev-down` removes the ones of the dev stack at once.
- No host directory is shared with a sandbox. The workspace lives inside the microVM.

## Egress and credentials

- sbx has its own proxy on the host, outside the microVM. It enforces the allowlist and sets the credential headers. kojo-proxy is not used with this driver, so `sandbox.proxy` has no effect.
- Credential values are handed to `sbx secret set --sandbox` on stdin. They appear in no kit, no environment and no command line.
- kōjō writes sbx's credential approvals file (`~/.config/sbx/credentials.yaml`) itself, because there is no terminal to approve a kit's credentials on.
- Inside a sandbox, `localhost` is the microVM itself. A forge that runs on the same machine as kōjō under a loopback name (the dev stack's Forgejo on `localhost:3000`) is reached as `host.docker.internal`: when a policy allows `localhost` or `127.0.0.1`, the driver passes git configuration that rewrites such URLs, on every command. Only git is covered. A forge with a name of its own needs none of this.

## Limits

- sbx fixes a sandbox's credential routes when it is created. kōjō therefore creates the sandbox with every credential the session's skills on that image declare. `ApplyPolicy` refreshes their values and changes the allowlist, but cannot add a credential later.
- sbx's proxy sets a credential on every request to its host. It cannot limit a credential to requests that only read, which kojo-proxy does (see [Credential injection](/docs/sandboxes/proxy/#credential-injection)). With a GitLab, Forgejo or Bitbucket repository, a sandbox on this driver can therefore use the configured token to write.
- `*.example.com` matches one label in sbx, not any depth. A credential host cannot be a wildcard.
- sbx has no disk size setting: a kit's `resources.disk` is ignored. CPU is rounded up to whole cores, and memory has a floor of 512 MiB, after `sandbox.max_resources` has lowered them.
- sbx has no TTL for local sandboxes. kōjō removes expired ones itself (see [Resources, timeouts and lifetime](/docs/sandboxes/#resources-timeouts-and-lifetime)).
