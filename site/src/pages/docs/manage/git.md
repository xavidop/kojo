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

In either mode, a skill kept in the dashboard for a scope shadows the git skill of the same name in that scope, until the dashboard copy is deleted.

With `git`, hand edits arrive with the next push: kōjō reads `.factory/` again on a push webhook to the default branch and when a session starts. With `dashboard`, `kojo config export` is the way to keep a copy in a repository: the export contains every `skill/<name>` object with its files. To move a scope to git for good, export it as files (next section).

The file formats are described in [Skills](/docs/skills/).

## Moving a scope to git

A team that started in the dashboard can move a scope's skills, and a repository's merge policy and schedules, into `.factory/` files, so later changes are reviewed in git. `kojo config export --factory` writes them (admin role):

```sh
kojo config export --factory ./api/.factory --scope repo:github/acme/api
kojo config export --factory ./skills-repo/.factory --scope org
```

| Scope | Files written |
|---|---|
| `repo:<forge/owner/name>` | `skills/<name>/…` for each dashboard skill of the repository that is not deleted, `factory.yaml` with its `merge_policy` (unless it is `inherit`), `schedules.yaml` with its schedules |
| `org` | `skills/<name>/…` only. The org's skills repository is read for skills and nothing else, so the org's merge policy and schedules stay in the dashboard. |

What the command does:

- It reads the same document as `kojo config export` and writes only the objects of the scope you name.
- `trigger_permission` is left out of `factory.yaml`, because a repository cannot set it. When kōjō reads the file, the repository takes the org's `trigger_permission`; the command says so when the repository had another one.
- A file whose content starts with `#!` is written executable (`0755`), every other `0644`.
- Every path is checked, and the files are written inside the directory only. A path that would land outside it stops the command before anything is written.
- A file that already exists with other content stops the command before anything is written, and the command names it. `--force` replaces such files. A file that exists with the same content is reported `unchanged`. Files the export does not name are left alone.
- It prints each file as `written`, `unchanged` or `replaced`, then the objects of the scope that stay in the dashboard (egress limits, plan and the like), then the next steps.

The files take effect once they are on the default branch and kōjō has read them:

```mermaid
flowchart TD
    D["Dashboard objects of one scope"] -- "kojo config export --factory" --> F[".factory/ files: skills/, factory.yaml, schedules.yaml"]
    F -- "pull request, merged to the default branch" --> B["Default branch"]
    B -- "push webhook, or a session starts" --> R["kōjō reads .factory/"]
    R -- "factory.yaml, schedules.yaml" --> P["The repository's merge policy and schedules are replaced"]
    R -- "skills/" --> S{"settings/skills_source reads git for this scope?"}
    S -- no --> DB["The files are ignored"]
    S -- yes --> C{"A dashboard copy of the skill in this scope?"}
    C -- "yes, not deleted" --> DC["The dashboard copy runs"]
    C -- "no, or deleted" --> GS["The git skill runs"]
    DC -.->|"delete the copy"| GS
```

1. Commit the files as `.factory/` in the repository (for `org`, in the org's skills repository) and merge them to the default branch.
2. `factory.yaml` and `schedules.yaml` then replace the repository's `settings/merge_policy` and `schedules`: there is nothing to delete for them. Each later read puts the files back over an edit made in the dashboard, so change them in git from then on.
3. Skills are read from git only when `settings/skills_source` says so: `repo: git` (the default) for repositories, `org: git` with `skills_repo` naming the skills repository for the org. The command prints the current values.
4. A dashboard copy shadows the git skill of the same name in its scope until it is deleted, and deleting it hands the name to the git skill. Once kōjō has read the files, delete the copies in the dashboard, or apply the document the command prints, which marks each exported skill `deleted`:

```sh
kojo config apply -i - <<'EOF'
version: 1
objects:
  - scope: repo:github/acme/api
    object: skill/fix-bug
    content:
      deleted: true
EOF
```

Deleting a copy before the files are read leaves the name to the org's or the built-in skill until then.

## Keeping the rest in git too

The org-wide objects have no file in a repository, but the whole runtime config can be exported to one and applied from CI. See [Config as code](/docs/manage/cli/#config-as-code).
