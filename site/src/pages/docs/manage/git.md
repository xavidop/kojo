---
layout: ../../../layouts/DocsLayout.astro
title: Manage with git
description: "Keep a repository's skills, schedules and merge policy in its .factory directory. What kōjō reads from git, when it reads it, what a broken file does, and how to choose between the dashboard and git."
---

# Manage with git

A repository can carry its own part of the runtime config in a `.factory/` directory, so a change to how kōjō works on that repository is a commit: reviewed, merged and reverted like code.

## What kōjō reads from a repository

| File | Becomes | Details |
|---|---|---|
| `.factory/skills/<name>/` with `SKILL.md`, `goals.yaml`, `kit.yaml` | The repository's own skills. They shadow the org's and the built-in ones of the same name. | [Skills](/docs/skills/) |
| `.factory/schedules.yaml` | The `schedules` object in the repository's scope | [Schedules](/docs/schedules/) |
| `.factory/factory.yaml` | The repository's `settings/merge_policy` | [factory.yaml](/docs/skills/#factoryyaml) |

Everything else in the runtime config is org-wide and is not read from a repository: models and budgets, egress limits, the activation policy, which repositories are enabled, and access. Change those in the [dashboard](/docs/manage/dashboard/), with [`kojo config apply`](/docs/manage/cli/#config-as-code) or through the [HTTP API](/docs/manage/api/).

## When it is read

```mermaid
sequenceDiagram
    participant Dev as Developer
    participant Forge
    participant Kojo as kōjō
    participant PG as Postgres
    Dev->>Forge: merge a change to .factory/ on the default branch
    Forge->>Kojo: push webhook
    Kojo->>Forge: read .factory/ at the default branch
    Kojo->>PG: new revisions in the repository's scope
    Note over Kojo: the same read happens when a session starts
```

kōjō reads `.factory/` at the repository's default branch on a push webhook to that branch, and again when a session starts. A change on another branch has no effect until it is merged.

## What a repository cannot decide

`.factory/` is written by whoever can change the default branch, which is a wider group than kōjō's admins. So some things are not taken from it:

- `trigger_permission` in `factory.yaml` is ignored. Who may trigger work is set by an admin.
- `mode: auto_merge` in `factory.yaml` only works on a repository an admin has opted in with `allow_auto_merge`.
- A skill whose `kit.yaml` asks for hosts or credentials beyond the scope's `settings/egress` is dropped when skills are resolved and reported as a problem.

## A broken file changes nothing

A `factory.yaml` or `schedules.yaml` that does not parse or validate is reported and ignored: the last good version stays in force. Removing `schedules.yaml` stops its schedules. Removing `factory.yaml`, or its `merge_policy` key, takes back an override that came from git, and the org's policy applies again.

Check skill files before they are pushed:

```sh
kojo skills validate .factory/skills
```

## Dashboard or git

`settings/skills_source` chooses one source of truth per scope.

| Scope | `dashboard` | `git` |
|---|---|---|
| Org (`org`, default `dashboard`) | Org skills are `skill/<name>` revisions in Postgres | Org skills are read from `.factory/skills/` of `skills_repo`, at its default branch |
| Repository (`repo`, default `git`) | The repository's `.factory/skills/` are ignored; its skills are `skill/<name>` revisions in its scope | The repository's skills are read from its `.factory/skills/`, at its default branch |

Resolution order for a session is the repository's skills, then the org's, then the built-in ones. A skill records which layers it shadows, and the skills listing shows them.

With `git`, hand edits arrive with the next push: kōjō reads `.factory/` again on a push webhook to the default branch and when a session starts. With `dashboard`, `kojo config export` is the way to keep a copy in a repository: the export contains every `skill/<name>` object with its files.

The file formats are described in [Skills](/docs/skills/).

## Keeping the rest in git too

The org-wide objects have no file in a repository, but the whole runtime config can be exported to one and applied from CI. See [Config as code](/docs/manage/cli/#config-as-code).
