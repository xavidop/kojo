---
layout: ../../../layouts/DocsLayout.astro
title: Runtime config objects
description: "Every runtime config object, its scope, the role that may change it, its keys, defaults and validation, with an example of each: models, merge policy, egress, activation, skills source, repositories, RBAC, schedules, memory, self-improvement and skills."
---

# Runtime config objects

The runtime config is a set of objects. Each object lives in a scope:

- `org`: the organisation-wide value.
- `repo:<forge/owner/name>`: one repository's value, for example `repo:github/acme/api`.

| Object | Holds | Role to change | Read per repository |
|---|---|---|---|
| `settings/models` | Tier to model mapping, budgets | `operator` | No, org only |
| `settings/merge_policy` | Merge policy and risk rules | `admin` | Yes, a repository's value replaces the org's |
| `settings/egress` | The hosts and credentials a skill's kit may ask for | `admin` | Yes, a repository's value replaces the org's |
| `settings/activation` | The gate on activating a skill draft | `admin` | No, org only |
| `settings/skills_source` | Where skills are edited: dashboard or git | `admin` | No, org only |
| `repos` | Which repositories are enabled, and their switches | `operator` (`admin` for `allow_auto_merge`) | No, org only |
| `rbac` | Users, teams and roles | `admin` | No, org only |
| `schedules` | Recurring jobs | `operator` | The org's schedules and each repository's own all run |
| `settings/memory` | Learning from reviews, per-person memory, identity links | `admin` | Only `learn_from_reviews`: a repository's value overrides the org's |
| `settings/improvement` | Whether kōjō proposes changes to its own skills | `admin` | Yes, each scope has its own: a repository does not inherit the org's |
| `skill/<name>` | The files of one dashboard-managed skill | Through drafts only | Yes, a repository's skill shadows the org's |

Every object is decoded strictly: an unknown key is an error. An object is always written as a whole.

The API accepts any object in any scope, but only the objects marked above are read from a repository's scope. A `settings/models` object stored in a repository's scope has no effect.

## Read and change one object

Read the active revision of one object with the [HTTP API](/docs/manage/api/#config-and-revisions). `scope` defaults to `org`:

```sh
curl -H "Authorization: Bearer $KOJO_TOKEN" \
  "$KOJO_SERVER/api/v1/config/object?scope=org&object=settings/activation"
```

The answer has the `revision` (its `id`, `scope`, `object`, `content`, `author`, `message` and `created_at`) and the `role` a change needs.

Write the object with `PUT` on the same path. `content` is the whole object and `message` is recorded with the new revision. This gives the repository `github/acme/api` a merge policy of its own:

```sh
curl -X PUT "$KOJO_SERVER/api/v1/config/object?scope=repo:github/acme/api&object=settings/merge_policy" \
  -H "Authorization: Bearer $KOJO_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"content": {"mode": "ask"}, "message": "api: ask before opening pull requests"}'
```

The CLI has no command for a single object. Put the object in a document and apply it: `kojo config apply` changes only the objects its document lists, so a document with one object changes one object. It needs a token with the `admin` role, whatever the object.

```yaml
version: 1
objects:
  - scope: org
    object: settings/activation
    content:
      require_eval: true
      min_eval_pass_rate: 0.7
      require_second_reviewer: true
```

```sh
kojo config apply -i activation.yaml --dry-run
kojo config apply -i activation.yaml
```

Every example below is such a document, and `kojo config export` prints the current value of every object in the same form. See [Config as code](/docs/manage/cli/#config-as-code).

## settings/models

Seeded from `models.tiers` and `models.budgets` in `kojo.yaml`.

| Key | Default | Meaning |
|---|---|---|
| `tiers.<name>.provider` | From `kojo.yaml` | The model provider of the tier |
| `tiers.<name>.model` | From `kojo.yaml` | The model name. Required. |
| `tiers.<name>.fallbacks` | None | A list of `provider` and `model` pairs, tried in order when the tier's model fails |
| `tiers.<name>.price.input_per_mtok` | None | USD per million input tokens |
| `tiers.<name>.price.output_per_mtok` | None | USD per million output tokens |
| `tiers.<name>.requests_per_minute` | `0` (no limit) | Rate limit of the tier, per kōjō replica |
| `budgets.per_session_usd` | From `kojo.yaml` | Spend cap of one session, in USD. `0` means no cap. |
| `budgets.per_day_usd` | From `kojo.yaml` | Spend cap over the last 24 hours, every session of the install, evals included, in USD. `0` means no cap. |

Validation: the tiers `fast` and `strong` must exist, every tier needs a `model`, and budgets cannot be negative. The provider name is not checked when the object is saved; a provider the gateway does not know fails when the tier is called. Providers, prices and fallbacks are explained in [Models](/docs/models/).

This example runs both tiers on Anthropic, falls back from Opus to Sonnet when the `strong` model fails, gives both tiers a price so that the budgets count, limits their request rate, and caps a session at 10 USD and a day at 200 USD.

```yaml
version: 1
objects:
  - scope: org
    object: settings/models
    content:
      tiers:
        fast:
          provider: anthropic
          model: claude-haiku-5-5
          price:
            input_per_mtok: 0.10
            output_per_mtok: 0.50
          requests_per_minute: 120
        strong:
          provider: anthropic
          model: claude-opus-5-5
          fallbacks:
            - provider: anthropic
              model: claude-sonnet-5-5
          price:
            input_per_mtok: 4
            output_per_mtok: 20
          requests_per_minute: 30
      budgets:
        per_session_usd: 10
        per_day_usd: 200
```

## settings/merge_policy

Seeded with the mode from `defaults.merge_policy`. Keys: `inherit`, `mode`, `trigger_permission`, `merge_method`, `approval_timeout` and `risk` (`max_changed_lines`, `sensitive_paths`, `low_below`, `high_above`, `classifier`). They are documented with their defaults and validation in [Merge policy](/docs/merge-policy/).

In this example the org asks for an approval in chat before a pull request is opened ready for review, and opens a draft when nobody answers within an hour. It treats a diff of 300 lines as high risk and adds the classifier model's opinion to the risk rules. Its `sensitive_paths` list replaces the default one. The repository `github/acme/web` replaces the org's policy with `auto_merge`; the keys it leaves out take their defaults, not the org's values, and the mode only applies because the [`repos`](#repos) example sets `allow_auto_merge` for it.

```yaml
version: 1
objects:
  - scope: org
    object: settings/merge_policy
    content:
      mode: ask
      trigger_permission: write
      merge_method: squash
      approval_timeout: 1h
      risk:
        max_changed_lines: 300
        sensitive_paths:
          - ".github/**"
          - "deploy/**"
          - "**/migrations/**"
          - "**/auth/**"
          - "go.mod"
          - "go.sum"
        low_below: 0.3
        high_above: 0.6
        classifier: true
  - scope: repo:github/acme/web
    object: settings/merge_policy
    content:
      mode: auto_merge
      merge_method: rebase
```

## settings/egress

The outer limit of what any skill may reach. A skill whose kit asks for more is dropped when skills are resolved and reported as a problem; a draft that asks for more cannot be activated. Built-in skills are exempt: their kits are part of the release.

| Key | Default | Meaning |
|---|---|---|
| `allowed_hosts` | See below | Hostnames a kit may put on its egress allowlist. `*.example.com` matches subdomains. |
| `allowed_credentials` | The configured forges | Credential names a kit may use: `github`, `gitlab`, `forgejo` |

The seeded `allowed_hosts` are `proxy.golang.org`, `sum.golang.org`, `registry.npmjs.org`, `pypi.org`, `files.pythonhosted.org`, `crates.io`, `static.crates.io`, `index.crates.io`, `repo.maven.apache.org`, `rubygems.org`, `vuln.go.dev` and `api.osv.dev`, plus the hosts of the configured forges. That covers every host a built-in kit allows, so a built-in skill can be customised without widening the list.

Validation: each host is a hostname or a `*.domain` pattern. A bare `*` is refused, because it would turn deny-all into allow-all. See [kojo-proxy](/docs/sandboxes/proxy/#egress-allowlists) for how the allowlist is enforced.

In this example the org lets a kit reach the Go, npm and Python registries, GitHub and every host under `artifacts.example.com`, and use the `github` credential. The repository `github/acme/api` has a shorter list: a repository's object replaces the org's, it does not add to it.

```yaml
version: 1
objects:
  - scope: org
    object: settings/egress
    content:
      allowed_hosts:
        - proxy.golang.org
        - sum.golang.org
        - registry.npmjs.org
        - pypi.org
        - files.pythonhosted.org
        - github.com
        - "*.artifacts.example.com"
      allowed_credentials: [github]
  - scope: repo:github/acme/api
    object: settings/egress
    content:
      allowed_hosts:
        - proxy.golang.org
        - sum.golang.org
        - github.com
      allowed_credentials: [github]
```

## settings/activation

| Key | Default | Meaning |
|---|---|---|
| `require_eval` | `seed.activation.require_eval` (`false`) | A draft needs a finished eval before it can be activated. For a skill without eval fixtures, an accepted test run of the draft takes the eval's place. |
| `min_eval_pass_rate` | `seed.activation.min_eval_pass_rate` (`0`) | The pass rate that eval must reach, from 0 to 1 |
| `require_second_reviewer` | `false` | The draft's author cannot activate it; someone else must |

Validation: `min_eval_pass_rate` must be between 0 and 1. `kojo doctor` warns when skill changes can go live without an eval.

With this example a draft is activated only after an eval with a pass rate of at least 0.8, and by someone other than its author.

```yaml
version: 1
objects:
  - scope: org
    object: settings/activation
    content:
      require_eval: true
      min_eval_pass_rate: 0.8
      require_second_reviewer: true
```

## settings/skills_source

| Key | Default | Meaning |
|---|---|---|
| `org` | `dashboard` | Where org-level skills are edited: `dashboard` or `git` |
| `repo` | `git` | Where a repository's skills are edited: `git` or `dashboard` |
| `skills_repo` | `defaults.skills_repo` | The repository of org-level skills, as `forge/owner/name`. Required when `org` is `git`. |

Validation: `org` and `repo` must be `dashboard` or `git`, and `skills_repo` is required when `org` is `git`.

With this example org-level skills are read from `.factory/skills/` of `github/acme/factory-skills` and each repository's skills from its own `.factory/skills/`. Activating a draft in the dashboard then opens a pull request on the repository that holds the skill. See [Dashboard or git](/docs/manage/git/#dashboard-or-git).

```yaml
version: 1
objects:
  - scope: org
    object: settings/skills_source
    content:
      org: git
      repo: git
      skills_repo: github/acme/factory-skills
```

## repos

Seeded empty: no repository is enabled after install. kōjō rejects requests for a repository that is not enabled.

| Key | Default | Meaning |
|---|---|---|
| `repos.<id>.enabled` | `false` | kōjō works on this repository. `<id>` is `forge/owner/name`. |
| `repos.<id>.skills` | All | Limits the repository to these skills |
| `repos.<id>.auto` | None | Automatic triggers: a map from a forge event to the skill that runs on it without anyone mentioning kōjō |
| `repos.<id>.allow_auto_merge` | `false` | Lets the repository use the `auto_merge` merge policy. Only an admin can turn it on. |
| `repos.<id>.on_merge` | None | Follow-ups: when a pull request is merged in this repository, each entry starts its `skill` on each of its `repos`, with the merged pull request as the reference repository `source`. This is how [`port-sdk`](/docs/built-in-skills/changing-code/#port-sdk) follows an SDK to its siblings. |
| `repos.<id>.linked` | None | [Linked repositories](/docs/multi-repo/): the other repositories of the same product, as `forge/owner/name`. Every session on this repository clones them at `.kojo/linked/<name>`, may change the ones the requester may change, and opens one pull request per repository that changed. |
| `repos.<id>.follow_up.checks` | `false` | A failed check on an open pull request kōjō opened here starts a [follow-up](/docs/surfaces/triggers/#follow-ups) that commits to it, with the trust of whoever asked for the pull request while they still have it. A mention on such a pull request starts one whatever this says. |
| `repos.<id>.follow_up.max_rounds` | `3` | How many follow-ups one pull request gets, counted across sessions. `0` or unset means 3. |

The events of `auto` are `issue_opened`, `pr_opened`, `pr_updated` and `check_failed`. An automatic run may change code only when the author of the event has the repository's `trigger_permission`.

Validation: every key of `repos` must have the form `forge/owner/name`, and every key of `auto` must be one of the four events and name a skill. `follow_up.max_rounds` is 0 to 20, and `follow_up` takes no other key. Every `on_merge` entry names a skill and at least one other repository as `forge/owner/name`; a follow-up runs only on repositories that are enabled. A `linked` list has at most eight entries, each a `forge/owner/name` other than the repository itself and listed once, and no two whose last path segments are the same (they would be cloned into one directory); a linked repository that is not enabled is left out of sessions, and `kojo doctor` reports it.

Enabling a repository is refused unless its default branch is protected on the forge. kōjō reads the protection when the change is made, whether it comes from the dashboard, the API, `kojo config apply` or a rollback. With `dev: true` the check is skipped. `kojo doctor` repeats it for every enabled repository.

This example enables two repositories. `github/acme/api` is limited to four skills, gets a triage of every new issue and a review of every new pull request without anyone mentioning kōjō, and is linked to its web client, so a fix can change both. `github/acme/web` may use every skill and the `auto_merge` merge policy, and a failed check on one of kōjō's pull requests there starts a follow-up, at most two per pull request.

```yaml
version: 1
objects:
  - scope: org
    object: repos
    content:
      repos:
        github/acme/api:
          enabled: true
          skills: [triage, reproduce-bug, fix-bug, review-pr]
          auto:
            issue_opened: triage
            pr_opened: review-pr
          linked: [github/acme/web]
        github/acme/web:
          enabled: true
          allow_auto_merge: true
          follow_up:
            checks: true
            max_rounds: 2
```

## rbac

Seeded with the emails of `server.auth.admins`, each with the `admin` role.

| Key | Meaning |
|---|---|
| `users.<email>` | The list of roles of that email |
| `teams.<name>.members` | The emails in the team |
| `teams.<name>.roles` | The roles every member gets |

Validation: user keys must be email addresses, and every role must be `viewer`, `skill:edit`, `operator` or `admin`. A change to the org's `rbac` that would leave no admin is refused. An API token with the `admin` role in `kojo.yaml` counts as an admin; tokens with other roles do not.

In this example Ana is an admin, Ben is an operator, and the two members of the team `skill-authors` may edit skill drafts.

```yaml
version: 1
objects:
  - scope: org
    object: rbac
    content:
      users:
        ana@example.com: [admin]
        ben@example.com: [operator]
      teams:
        skill-authors:
          members: [cy@example.com, dee@example.com]
          roles: ["skill:edit"]
```

## schedules

Seeded empty. A repository's `.factory/schedules.yaml` is copied into that repository's scope on a push to the default branch and when a session starts. A file that does not parse changes nothing: the schedules of the last good version keep running. Removing the file stops its schedules.

| Key | Default | Meaning |
|---|---|---|
| `schedules[].name` | Required | Unique name within the object |
| `schedules[].cron` | Required | Five-field cron expression, or `@hourly`, `@daily`, `@weekly` |
| `schedules[].timezone` | `UTC` | IANA time zone |
| `schedules[].skill` | Required | The skill to run |
| `schedules[].prompt` | None | Extra instruction for each run |
| `schedules[].repos` | Every enabled repository | The repositories an org-level schedule runs on. Ignored in a repository's own schedules. |
| `schedules[].notify` | None | A Slack channel ID that gets the result |
| `schedules[].enabled` | `true` | Set `false` to pause the schedule |

Validation: names are required and unique, `skill` is required, and the cron expression must parse in its time zone. See [Schedules](/docs/schedules/).

In this example the org runs a digest on weekday mornings, Madrid time, on every enabled repository and posts the result to a Slack channel; reviews the dependencies of two repositories on Mondays; and keeps a weekly hunt for flaky tests defined but paused.

```yaml
version: 1
objects:
  - scope: org
    object: schedules
    content:
      schedules:
        - name: daily-digest
          cron: "0 8 * * 1-5"
          timezone: Europe/Madrid
          skill: daily-digest
          notify: C0123456789
        - name: weekly-dependency-review
          cron: "0 9 * * 1"
          timezone: Europe/Madrid
          skill: dependency-review
          prompt: Apply patch and minor upgrades only.
          repos: [github/acme/api, github/acme/web]
        - name: flaky-tests
          cron: "@weekly"
          skill: flaky-test-hunt
          enabled: false
```

A repository's own schedules normally come from its `.factory/schedules.yaml`: every sync replaces the `schedules` object of the repository's scope with what the file says, and removing the file empties a list that came from it. A list written to a repository's scope through the API or `kojo config apply` stays as long as the repository has no such file.

## settings/memory

Seeded empty, which means the defaults: kōjō learns from reviews, and people have a memory of their own. [Memory](/docs/memory/) describes what each switch controls.

| Key | Default | Meaning |
|---|---|---|
| `learn_from_reviews` | `true` | Learn lessons from what maintainers write in reviews of pull requests kōjō opened. In a repository's scope it overrides the org's value for that repository; leave it out there to follow the org. |
| `personal` | `true` | Per-person memory. With `false`, sessions neither read nor save personal memories. The ones already stored stay until their owners or an admin delete them. Read from the org's object only. |
| `identities[].email` | Required | The email of one person |
| `identities[].logins` | Required | That person's accounts as `surface:id`: `github:ana`, `gitlab:ana`, `forgejo:ana`, `slack:U02ABCDEF`, or `token:<name>` for an API token of `server.auth.tokens`. Read from the org's object only. |

Validation: every identity needs an email address and at least one login, a login is written `surface:id`, and one login cannot belong to two emails. Logins and emails compare without case.

A request made with a linked account reads and writes the personal memory of that email, the same one the person has in chat and in the dashboard. An account that is not linked has a personal memory of its own.

In this example the org learns from reviews, Ana's GitHub and Slack accounts and her API token are linked to her email, and learning is turned off for one repository.

```yaml
version: 1
objects:
  - scope: org
    object: settings/memory
    content:
      learn_from_reviews: true
      personal: true
      identities:
        - email: ana@example.com
          logins: ["github:ana", "slack:U02ABCDEF", "token:ana-laptop"]
        - email: ben@example.com
          logins: ["github:benb"]
  - scope: repo:github/acme/web
    object: settings/memory
    content:
      learn_from_reviews: false
```

To take a repository's override back, write an empty object to its scope:

```sh
curl -X PUT "$KOJO_SERVER/api/v1/config/object?scope=repo:github/acme/web&object=settings/memory" \
  -H "Authorization: Bearer $KOJO_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"content": {}, "message": "web: follow the org again"}'
```

## settings/improvement

Seeded off. It turns on [self-improvement](/docs/self-improvement/) for one scope: kōjō then proposes changes to that scope's skills from the evidence it gathers, measures each proposal with evals, and leaves it for a person to approve. The org's object covers the org's skills, with evidence from every repository. A repository's object covers the skills that repository resolves, with that repository's evidence only. A repository does not inherit the org's object: without one of its own, self-improvement is off for it.

| Key | Default | Meaning |
|---|---|---|
| `enabled` | `false` | Propose changes to this scope's skills |
| `skills` | All | Only these skills. Empty means every skill the scope resolves. |
| `min_evidence` | `3` | How many pieces of evidence a proposal needs |
| `window_days` | `30` | How far back evidence is read |
| `cooldown_days` | `7` | The least time between two proposals the periodic check makes for one skill. A proposal asked for by hand does not wait for it. |
| `notify` | None | The chat channel told when a proposal is ready for review: a channel ID for the only chat surface, or `surface:channel` |

Validation: `min_evidence` is at least 2 (one data point is not a pattern) and at most 1000, `window_days` and `cooldown_days` are between 1 and 365, and a skill is listed once.

In this example the org proposes changes to `fix-bug` and `review-pr` once five pieces of evidence have gathered, and tells a Slack channel. `github/acme/api` proposes for every skill it resolves, on its own evidence.

```yaml
version: 1
objects:
  - scope: org
    object: settings/improvement
    content:
      enabled: true
      skills: [fix-bug, review-pr]
      min_evidence: 5
      window_days: 30
      cooldown_days: 7
      notify: slack:C0123ABC
  - scope: repo:github/acme/api
    object: settings/improvement
    content:
      enabled: true
```

## Skill objects

An object named `skill/` plus the skill's name, for example `skill/fix-bug`. It holds one dashboard-managed skill of its scope.

| Key | Default | Meaning |
|---|---|---|
| `files` | None | A map from file name to content: `SKILL.md`, `goals.yaml`, `kit.yaml`. The formats are described in [Skills](/docs/skills/). |
| `deleted` | `false` | `true` marks the skill as removed from this scope, so resolution falls through to the next layer |

Validation: `files` must hold a `SKILL.md` unless `deleted` is `true`.

In the dashboard and the API, skills change through [drafts](/docs/manage/dashboard/#skills-studio): `PUT /api/v1/config/object` refuses a skill object. `kojo config export` includes every skill object, and `kojo config apply` writes the ones in its document without a draft, a test run or the activation gate, which is why it needs the `admin` role. It still checks each one: the files must validate, `SKILL.md` must name the skill the object names, and the kit must stay inside the scope's `settings/egress`. One skill that fails refuses the whole document.

This example is an org skill named `fix-vet` with its three files: the front matter and instructions, the acceptance criteria, and a kit that allows the Go module proxy, which the [`settings/egress`](#settingsegress) example permits.

```yaml
version: 1
objects:
  - scope: org
    object: skill/fix-vet
    content:
      files:
        SKILL.md: |
          ---
          name: fix-vet
          description: Fix what go vet reports in a Go repository, without changing behaviour.
          model_tier: fast
          tools: [read_file, list_files, search, edit_file, exec, git_diff]
          max_steps: 30
          ---

          Run `go vet ./...` from the repository root and fix every finding.

          1. Fix the cause of each finding. Do not silence one with a comment or by deleting the code it is about.
          2. Change nothing else: no refactors, and no formatting of lines you did not have to touch.
          3. Run `go vet ./...` and `go test ./...` again before you finish, and say what you changed.
        goals.yaml: |
          max_attempts: 2
          checks:
            - name: vet is clean
              run: go vet ./...
              timeout: 10m
            - name: tests pass
              run: go test ./...
              timeout: 20m
          constraints:
            max_changed_lines: 200
            forbidden_paths: [".github/**", "go.mod", "go.sum"]
          judge:
            model_tier: fast
            rubric: |
              - Every change answers a finding of go vet.
              - No finding was silenced instead of fixed.
        kit.yaml: |
          resources: { cpu: "2", memory: 4Gi, disk: 20Gi }
          egress:
            allow:
              - proxy.golang.org
              - sum.golang.org
```
