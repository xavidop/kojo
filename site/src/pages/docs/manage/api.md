---
layout: ../../../layouts/DocsLayout.astro
title: HTTP API
description: "The JSON API under /api/v1: authentication, CSRF, and every endpoint for sessions, skills and drafts, skill proposals, team knowledge, config objects, revisions and rollback, schedules, audit, evals and memory."
---

# HTTP API

The API is JSON under `/api/v1`. Authenticate with the session cookie plus the `X-Kojo-Csrf` header, or with a bearer token. Request bodies are limited to 4 MiB and unknown fields are refused. Errors are `{"error": "..."}` with a 400, 401, 403, 404, 409 or 500 status.

## Authentication

- **API tokens.** `server.auth.tokens` in `kojo.yaml` lists static tokens, each with a `name`, a `token` of at least 16 characters and a `role` (default `operator`). Send one as `Authorization: Bearer <token>`.
- **The session cookie** of a user signed in through the [dashboard](/docs/manage/dashboard/#sign-in), together with the `X-Kojo-Csrf` header on requests that change state.

Each endpoint below names the lowest [role](/docs/manage/#roles) that may call it.

## CSRF

A request that changes state and is authenticated by the session cookie must carry the header `X-Kojo-Csrf` with any non-empty value. Without it the API answers 403. Requests authenticated with an API token do not need the header. The web UI sends it on every request that is not a `GET`.

A browser only sends a custom header to another origin after a CORS preflight, and kōjō approves none.

## Sign-in and identity

| Method | Path | Role | Does |
|---|---|---|---|
| `GET` | `/auth/login` | None | Starts the OIDC flow |
| `GET` | `/auth/callback` | None | Finishes the OIDC flow |
| `GET` | `/auth/logout` | None | Clears the session cookie |
| `GET` | `/api/v1/auth` | None | Says whether OIDC is configured and whether the caller is signed in |
| `GET` | `/api/v1/me` | `viewer` | The caller's identity and roles, the version, the forges, the sandbox driver |
| `GET` | `/api/v1/users` | `admin` | Users who signed in, with their roles |

## Sessions

| Method | Path | Role | Does |
|---|---|---|---|
| `GET` | `/api/v1/stats` | `viewer` | Sessions by status, spend and critic pass rate per skill, last seven days. Also `pull_request_outcomes`: what became of the pull requests opened in the last 30 days, per repository and skill, with the merge rate and the human-edit rate |
| `GET` | `/api/v1/sessions` | `viewer` | Lists sessions, each result without its diff and provenance. Query: `status`, `repo`, `surface`, `since`, `before`, `limit` (default 50, at most 200), and `exclude_trigger` to leave out the sessions of some triggers (`eval,skill_test`, comma-separated or repeated). A session that a [limit](#limits) keeps from starting has `held` |
| `POST` | `/api/v1/sessions` | `operator` | Starts a session |
| `GET` | `/api/v1/sessions/{id}` | `viewer` | One session with its result, its diff and the step that wrote each block of it (`provenance`), the follow-up rounds of its pull requests (`follow_ups`), and `held` when a [limit](#limits) keeps it from starting |
| `GET` | `/api/v1/sessions/{id}/steps` | `viewer` | The session's steps: the replay |
| `POST` | `/api/v1/sessions/{id}/cancel` | `operator` | Requests cancellation |
| `GET` | `/api/v1/sessions/{id}/messages` | `viewer` | What people told the session while it worked, oldest first, with `takes_messages` and, when it takes none, `closed_because` |
| `POST` | `/api/v1/sessions/{id}/messages` | `operator` | Sends the session a message: `{"text": "..."}` |
| `POST` | `/api/v1/sessions/{id}/plan/approve` | `operator` | Gives the go-ahead on the plan the session waits on |
| `POST` | `/api/v1/sessions/{id}/plan/decline` | `operator` | Declines the plan the session waits on: it ends without changing anything |
| `POST` | `/api/v1/sessions/{id}/report` | `operator` | Makes a link to the session's [shareable report](/docs/observability/reports/); body optional: `{"ttl": "72h"}` |
| `GET` | `/api/v1/sessions/{id}/report` | `operator` | The report page itself, as HTML |
| `DELETE` | `/api/v1/sessions/{id}/report` | `admin` | Revokes every link to the session's report made so far |

The body of `POST /api/v1/sessions` has `repo`, `text`, `skill`, `number`, `is_pr`, `dry_run`, `plan`, `engine` and `inputs`, the fields of [`kojo run`](/docs/cli/#kojo-run). `plan: true` asks for a [plan](/docs/plan-first/) and a person's go-ahead before code changes; it cannot be combined with `dry_run`. `inputs` carries named values for the skills, and two kinds of repository: `reference.<name>` a [reference repository](/docs/skills/reference-repositories/) to read, `linked.<name>` a [linked repository](/docs/multi-repo/) the session may also change, where `<name>` is the repository's last path segment. A request for an input it may not have is answered with `400`. `engine` (`kojo`, `claude-code`, `codex`, `grok` or `agy`) runs every skill of the session on that [engine](/docs/agents/) instead of the one `settings/agents` names; it needs the `operator` role, and a name that is none of those is `400`. A session that is not trusted cannot name one: it is refused and audited as `request.reject` (`engine_untrusted`). A skill the engine cannot run fails with the reason instead of falling back.

```sh
curl -X POST -H "Authorization: Bearer $KOJO_TOKEN" -H "Content-Type: application/json" \
  "$KOJO_SERVER/api/v1/sessions" \
  -d '{"repo": "github/acme/api", "number": 420, "text": "add the endpoint and its page", "inputs": {"linked.web": "github/acme/web"}}'
```

`POST /api/v1/sessions/{id}/messages` gives a queued or running session a correction or a detail. Its next model step reads it as guidance from a maintainer, inside the same fence as the request's own text; it cannot change a skill's goals, constraints, tools or limits, and it does not stop the session: cancelling is `POST /api/v1/sessions/{id}/cancel`. The answer is `202` with the stored message (`id`, `seq`, `status` `pending`). A message has at most 4000 characters and a session takes at most 20; beyond either, and for a session that takes no messages (waiting for an approval, over, read-only, a dry run), the answer is `400` with the reason. Each message has `status` `pending` until a model of the session reads it, then `delivered` with `delivered_to` (`orchestrator` or `subagent:<skill>`) and `delivered_at`, or `unread` when the session's work ended first. [Talking to a session at work](/docs/surfaces/triggers/#talking-to-a-session-at-work) has the rules.

```sh
curl -X POST -H "Authorization: Bearer $KOJO_TOKEN" -H "Content-Type: application/json" \
  "$KOJO_SERVER/api/v1/sessions/ses_01j.../messages" \
  -d '{"text": "keep the old endpoint working until the next release"}'
```

`POST /api/v1/sessions/{id}/plan/approve` and `.../plan/decline` decide the [plan](/docs/plan-first/) a session waits on. They take no body and answer `202` with the session. A session that waits on no plan, a plan already decided, one whose revision is being written, or one whose deadline passed is answered with `400` and the reason. To ask for a revised plan instead, send the session a message.

```sh
curl -X POST -H "Authorization: Bearer $KOJO_TOKEN" "$KOJO_SERVER/api/v1/sessions/ses_01j.../plan/approve"
```

A session's `result` has `pr_url`, `pr_number` and `branch` for its primary pull request and, under `pull_requests`, every pull request it opened, one per repository that changed, each with `repo`, `number`, `url`, `branch` and `draft`. When the merge policy asked in chat, `approval` says how the question ended: `approved`, `denied`, or `expired` when nobody answered before its deadline. A [follow-up](/docs/surfaces/triggers/#follow-ups) session's request has `follow_up` (`session`, the one that opened the pull request, empty on a person's pull request; `branch`; `trigger`, `mention` or `check_failed`; `check` for a failed check; `foreign: true` when it commits to [a person's pull request](/docs/red-ci/#commits-on-a-persons-pull-request)), and its result `round` and, when it pushed, `commit`. `follow_ups` lists, for each pull request the session opened or continued that has follow-ups, its `repo`, `number`, `url`, `branch`, `opened_by` (empty for a person's pull request), `foreign`, `max_rounds` and `rounds`, each with `round`, `session_id`, `trigger`, `check`, `actor`, `status`, `outcome`, `commit` and `created_at`. A session that a [red default branch](/docs/red-ci/#a-red-default-branch) started has the trigger `branch_red`, a request with `ref` (the branch), `sha` (the red commit) and `check` (`name`, `url`, `sha` of the first failing check), and ends with the outcome `already_green` when no check of the head failed any more at its start. A session whose mention stacked a pull request on a person's, though its author or the label asked for commits, has the reason in its request's `stacked`.

A session that wrote a plan has it in `result.plan`, from the moment it is posted: `skill`, `task`, `why` (what asked for it), `approach`, `files`, `risks`, `tests`, `not_doing`, `estimate` (`typical_usd` and `samples`, the median cost of recent sessions of the skill; `cap_usd`, the per-session budget), `revision` and `max_revisions`, `cost_usd` (what writing it cost, part of the session's cost), `status` (`pending`, `revising`, `approved`, `declined` or `expired`), `approval_id`, `deadline`, `url` (where it was posted), `decided_by`, `decided_at` and `reason`. A session whose plan was declined or expired ends `succeeded` with the outcome `plan_declined` or `plan_expired`.

### Shareable reports

`POST /api/v1/sessions/{id}/report` makes a link to a read-only, redacted [report](/docs/observability/reports/) of the session that anyone with the link can open without signing in. The answer is `201` with `session`, `url` (`<server.public_url>/r/<token>`) and `expires_at`. The link works for `settings/reports.ttl` (default 30 days), or for `ttl` when that is shorter; `ttl` is at least `1h`. Each call makes a new link, audited as `report.link` without the link.

```sh
curl -X POST -H "Authorization: Bearer $KOJO_TOKEN" -H "Content-Type: application/json" \
  "$KOJO_SERVER/api/v1/sessions/ses_01j.../report" -d '{"ttl": "72h"}'
```

A session `settings/reports` does not allow, or a confidential one, is answered `403` with the reason; a server without `server.auth.session_secret` answers `503`. `GET` on the same path returns the page as `text/html` under the same rules and headers as a link, audited as `report.export`: `kojo sessions report --html` uses it. `DELETE` revokes every link to the session's report made so far, the ones in pull request descriptions included, and answers `200` with `revoked` and `revocations`, the number of revocations so far; a link made afterwards works.

The page itself is `GET /r/<token>`, outside `/api/v1` and with no authentication: the token is the key.

## Limits

| Method | Path | Role | Does |
|---|---|---|---|
| `GET` | `/api/v1/limits` | `viewer` | Every team, repository, skill, person and trigger with its [limits](/docs/models/#limits-per-team-and-repository) and what counts against them now; people for `operator` and up |

The answer has:

- `install`: the budgets of `settings/models` (`per_session_usd`, `per_day_usd`, `per_month_usd`), the install's spend over the last 24 hours (`spent_day_usd`) and this calendar month (`spent_month_usd`), and its `running`, `queued` and `held` sessions.
- `teams`: each team that owns repositories in `rbac` or has limits, with its `repos`, its limits (`per_day_usd`, `per_month_usd`, `max_running`; absent means none), `spent_day_usd`, `spent_month_usd`, `running`, `queued`, and `held`, the queued sessions this limit holds back now.
- `repos`: the same for each repository that is enabled, belongs to a team, has limits, spent something this month, or has sessions running or queued, with its `team`.
- `skills`: each skill with [limits](/docs/models/#limits-per-skill-and-person) or spend this month: `per_day_usd`, `per_month_usd`, `spent_day_usd`, `spent_month_usd` and `held`.
- `people`: for the `operator` role and up, each person with an entry in `settings/limits` or spend this month, most spent first, at most 200: `name` (the key), `default` when `people.default` is what applies to them, their limits, `spent_day_usd`, `spent_month_usd`, `running`, `queued` and `held`. `people_default` is `people.default`. For a viewer, `people` is empty and `people_hidden` is `true`.
- `triggers`: each trigger with a cap: `max_running`, `running`, `queued` and `held`.
- `workers`: how many sessions the replica that answered runs at once.

`held` on a session says why it does not start: `reason` in words, and either `cap` (`scope` `repo`, `team`, `trigger` or `person`; `name`; `running`; `max_running`) or `budget` (`scope` `install`, `team`, `repo`, `skill` or `person`; `name`; `window` `day` or `month`; `spent_usd`; `limit_usd`). For scope `person` the reason does not name the person, `name` is empty, and the counts and amounts are 0, because every viewer reads it. It is worked out when the session is read, from the limits and the running sessions at that moment.

```sh
curl -H "Authorization: Bearer $KOJO_TOKEN" "$KOJO_SERVER/api/v1/limits"
```

## Campaigns

A [campaign](/docs/campaigns/) runs one task as one session per repository.

| Method | Path | Role | Does |
|---|---|---|---|
| `GET` | `/api/v1/campaigns` | `viewer` | Lists campaigns, newest first. Query: `status` (`pending`, `running`, `paused`, `done`, `cancelled`), `limit` (default 50) |
| `POST` | `/api/v1/campaigns` | `operator` | Creates a pending campaign; answers `201` with it |
| `GET` | `/api/v1/campaigns/{id}` | `viewer` | A campaign and where each of its repositories stands |
| `POST` | `/api/v1/campaigns/{id}/confirm` | `operator` | Starts a pending campaign. Body: `max_cost_usd`, at least the estimate as it is now |
| `POST` | `/api/v1/campaigns/{id}/continue` | `operator` | Starts a paused campaign again. Body (optional): `max_cost_usd`, the new bound |
| `POST` | `/api/v1/campaigns/{id}/cancel` | `operator` | Cancels a campaign and asks its open sessions to stop. On a cancelled campaign, asks its open sessions again |
| `POST` | `/api/v1/campaigns/{id}/retry` | `operator` | Runs the failed repositories again, each as its next attempt |

The body of `POST /api/v1/campaigns` has `task` (required unless `skill` is given), `title` (one line, at most 200 characters), `skill`, `inputs` (no name may start with `KOJO_`), the repositories as any of `repos` (a list of `forge/owner/name`), `team` (a team of `rbac`) and `match` (a pattern over enabled repositories, where `*` does not cross a `/`), `max_parallel` (1 to 50, default 5) and `pilot` (default 3, 0 for none). The answer is the campaign: `repos` it will run on, `skipped` with a `reason` each, `items` (one per repository: `state`, `sessions`, `error`, `cost_usd`), `estimate` (`per_session_usd`, `max_cost_usd`, and `problem` when the cost cannot be bounded), `status`, `paused` (`pilot`, `cost` or `bound`), `problem` (why the cost is not bounded, while paused at `bound`), `max_cost_usd` once confirmed, and who created and confirmed it.

`GET /api/v1/campaigns/{id}` adds `rows`, one per repository: `status` (the newest session's, or `pending`, `failed` or `cancelled` when it has none), `session_id`, `cost_usd` (every attempt), `outcome`, `pull_request` (`repo`, `number`, `url`, `branch`, `draft`), `pr_state` (`open`, `merged`, `closed`), `attempts` and `error`; and `totals`: `repos`, `by_status`, `over` (done, failed or cancelled), `spent_usd`, `merged` and `open` pull requests. A listing has `totals` and no `rows`.

Mistakes (a refused selection, a title too long, a bound below the estimate, continuing a campaign that is not paused or whose cost is not bounded) answer `400` with the reason; an unknown ID `404`. A cancel that could not ask every open session to stop answers `500` (the server log names the sessions); the campaign is cancelled all the same, and cancelling it again asks them again.

```sh
curl -X POST -H "Authorization: Bearer $KOJO_TOKEN" -H "Content-Type: application/json" \
  -d '{"title": "Logger v3", "task": "Move from logger v2 to v3.", "match": "github/acme/svc-*"}' \
  "$KOJO_SERVER/api/v1/campaigns"
```

## Skills and drafts

| Method | Path | Role | Does |
|---|---|---|---|
| `GET` | `/api/v1/skills` | `viewer` | The skills a repository (`repo` query) or the org resolves to |
| `GET` | `/api/v1/skills/{name}` | `viewer` | One resolved skill with its files |
| `DELETE` | `/api/v1/skills/{name}` | `operator` | Deletes a dashboard-managed skill from a scope (`scope` query) |
| `POST` | `/api/v1/skills/validate` | `viewer` | Validates skill files against the schemas and a scope's egress limits |
| `GET` | `/api/v1/tools` | `viewer` | The tool catalog, the tiers, and the allowed credentials and hosts |
| `GET` | `/api/v1/schemas` | `viewer` | The names of the JSON Schemas |
| `GET` | `/api/v1/schemas/{name}` | `viewer` | One JSON Schema |
| `GET` | `/api/v1/drafts` | `viewer` | Lists drafts (`scope` query) |
| `POST` | `/api/v1/drafts` | `skill:edit` | Creates a draft |
| `GET` | `/api/v1/drafts/{id}` | `viewer` | A draft with its validation, the active version and its eval |
| `PUT` | `/api/v1/drafts/{id}` | `skill:edit` | Saves a draft's files |
| `DELETE` | `/api/v1/drafts/{id}` | `skill:edit` | Deletes a draft |
| `POST` | `/api/v1/drafts/{id}/test` | `skill:edit` | Runs the draft as a dry-run session |
| `POST` | `/api/v1/drafts/{id}/eval` | `skill:edit` | Starts an eval of the draft |
| `POST` | `/api/v1/drafts/{id}/activate` | `operator` | Activates the draft. The draft of a proposal is activated only by a person signed in, never with an API token |

A draft kōjō proposed (`proposal_id` set, author `kojo`) cannot be deleted: reject its proposal instead. Saving it is refused while the proposal is not `ready` and when the files would widen the skill, and the proposal records who edited it and what it loosens now.

## Skill proposals

The changes kōjō proposes to its own skills. See [Self-improvement](/docs/self-improvement/).

| Method | Path | Role | Does |
|---|---|---|---|
| `GET` | `/api/v1/proposals` | `viewer` | Lists proposals, newest first, without their files. Query: `scope`, `skill`, `open=true` (only those being written, measured or waiting for a person), `limit` (default 100, at most 500) |
| `POST` | `/api/v1/proposals` | `operator` | Asks kōjō to propose a change to one skill now. Body: `skill`, `scope` (default `org`). Refused (400) when self-improvement is off for the skill, when the evidence is below `min_evidence`, or while the skill has an open proposal. Answers 202 with the `proposal` and its `session` |
| `GET` | `/api/v1/proposals/{id}` | `viewer` | One proposal with its `draft`, the `active` version in use, the `change` it makes against that version now (`widens`, `loosens`), its `eval` and the `baseline` eval of the version in use, `has_fixtures` and `accepted_test` |
| `POST` | `/api/v1/proposals/{id}/approve` | `operator`, a person | Activates the proposal's draft through the activation gate. Body: `message`. Refused with 403 for an API token, whatever its role; refused with 400 unless the proposal is `ready`, when it would widen the skill in use, or when the approver edited it, last or at any time before, and the policy needs a second reviewer |
| `POST` | `/api/v1/proposals/{id}/reject` | `operator` | Closes an open proposal and deletes its draft. Body: `reason` (optional), kept so the same change is not proposed again |

Start one and read it back:

```sh
curl -X POST "$KOJO_SERVER/api/v1/proposals" \
  -H "Authorization: Bearer $KOJO_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"scope": "org", "skill": "fix-bug"}'

curl -H "Authorization: Bearer $KOJO_TOKEN" "$KOJO_SERVER/api/v1/proposals/$PROPOSAL_ID"
```

## Team knowledge

The flags sessions raise and the curator's proposals for team memory. See [Knowledge kept current](/docs/knowledge/).

| Method | Path | Role | Does |
|---|---|---|---|
| `GET` | `/api/v1/knowledge/flags` | `viewer` | Lists flags, newest first, as `flags`. Query: `scope` (`org` or `repo:<forge/owner/name>`: whose flag it is), `repo` (the repository of the session that raised it), `skill`, `status` (`open`, `used`, `dismissed`, `expired`), `about` (`skill`, `memory`, `repository`, `source`, `other`), `before` (a flag ID: the flags older than it), `limit` (default 100, at most 500) |
| `POST` | `/api/v1/knowledge/flags/{id}/dismiss` | `operator` | Dismisses an open flag. Body: `reason`, 1 to 600 characters, required. Answers with the flag; 400 for a flag that is not open |
| `GET` | `/api/v1/knowledge/proposals` | `viewer` | Lists the curator's proposals, newest first, as `proposals`, without the files a proposal in git mode was written against. Query: `scope`, `status` (`proposing`, `ready`, `approved`, `applied`, `partly_applied`, `rejected`, `nothing_to_propose`, `failed`, `expired`), `open=true` (only `proposing`, `ready` and `approved`), `limit` (default 100, at most 500) |
| `GET` | `/api/v1/knowledge/proposals/{id}` | `viewer` | One proposal as `proposal`, with `memories` and `flags`: every team memory and flag its operations and evidence name, by ID, retired memories and decided flags included. `approving` (`by`, `at`) is set while an approval holds the proposal, which is at most 5 minutes |
| `POST` | `/api/v1/knowledge/proposals/{id}/approve` | `operator`, a person | Approves a `ready` proposal. Body: `all: true`, or `operations` (the IDs to approve, such as `["O1", "O3"]`), not both; and `edits`, by operation ID, each with `content` and `topic` to store in place of the curator's (an empty field keeps it). Answers 200 when applied, or 202 with status `approved` when it opened a pull request (knowledge in git). Refused with 403 for an API token, whatever its role; 400 for a proposal that is not `ready`, a scope whose curator is off or whose repository is not enabled, an operation or edit the proposal does not allow, and in git mode a choice that leaves `.factory/memory` over 24 KiB; 409 while another approval holds it (the answer names who), when it was decided in the meantime, and for the git conflicts [Knowledge in git](/docs/knowledge/#knowledge-in-git) lists; 503 when the forge does not answer |
| `POST` | `/api/v1/knowledge/proposals/{id}/reject` | `operator`, a person | Rejects a `ready` proposal; nothing of it is applied. Body: `reason`, 1 to 600 characters, required. Refused with 403 for an API token; 400 for a proposal that is not `ready`, or that waits for its pull request ("close its pull request to reject it"); 409 while an approval holds it (the answer names who) |
| `POST` | `/api/v1/knowledge/curate` | `operator` | Starts a curator's pass over one scope now. Body: `scope` (default `org`). Refused (400) when the curator is off for the scope, its repository is not enabled, or it has an open proposal. Answers 202 with the `proposal` and its `session` |

Approve two operations of a proposal, the first with a changed text:

```sh
curl -X POST "$KOJO_SERVER/api/v1/knowledge/proposals/$PROPOSAL_ID/approve" \
  -H "Cookie: $KOJO_SESSION_COOKIE" -H "X-Kojo-Csrf: $KOJO_CSRF" \
  -H "Content-Type: application/json" \
  -d '{"operations": ["O1", "O3"], "edits": {"O1": {"content": "Releases are cut from main every Tuesday, once the changelog is reviewed."}}}'
```

## Config and revisions

| Method | Path | Role | Does |
|---|---|---|---|
| `GET` | `/api/v1/config` | `viewer` | Every active object (`scope` query), with the role each needs |
| `GET` | `/api/v1/config/object` | `viewer` | One active object. Query: `scope` (default `org`), `object`. A repository's merge policy or schedules also have `git_managed`, `file` (what the default branch's file makes), and `pending` (`number`, `url`, `content`) while kōjō's pull request on the file is open; one kept in git with no revision yet answers `200` without `revision` |
| `PUT` | `/api/v1/config/object` | `operator` or `admin`, by object | Writes a new revision and activates it. Body: `content`, `message`, and optionally `base_revision`, the revision the change was made from: when another one is active, the write is refused with 409. A repository's merge policy or schedules kept in `.factory/` answer `202` with the pull request instead, and `base_revision` does not apply to them ([Editing a setting that lives in git](/docs/manage/git/#editing-a-setting-that-lives-in-git)) |
| `GET` | `/api/v1/config/export` | `admin` | The whole config as YAML, or JSON with `format=json` |
| `POST` | `/api/v1/config/apply` | `admin` | Applies an export (YAML or JSON body, at most 16 MiB). `dry_run=1` writes nothing. Objects a repository keeps in `.factory/` become pull requests, listed in `pull_requests` (`scope`, `object`, `action`, `number`, `url`, `notes`) |
| `GET` | `/api/v1/revisions` | `viewer` | An object's history. Query: `scope`, `object`, `limit` (default 50, at most 200) |
| `GET` | `/api/v1/revisions/{id}` | `viewer` | One revision |
| `POST` | `/api/v1/revisions/{id}/activate` | `operator` or `admin`, by object | Rollback. Of a setting a repository keeps in `.factory/`, a pull request (`202`) |

## Schedules, repositories and the rest

| Method | Path | Role | Does |
|---|---|---|---|
| `GET` | `/api/v1/schedules` | `viewer` | Every schedule of every scope with its last and next run |
| `POST` | `/api/v1/schedules/parse` | `operator` | Turns a description in words into a schedule proposal. Stores nothing. |
| `GET` | `/api/v1/repos` | `viewer` | The configured repositories and the ones the forges can reach. For an `admin`, `factory=1` adds to each configured one `factory` (`factory_yaml`, `merge_policy_key`, `schedules_yaml`, `movable`) or `factory_error`, read from its default branch |
| `POST` | `/api/v1/repos/<forge>/<owner>/<name>/factory` | `admin` | Opens one pull request that moves the repository's merge policy and schedules into `.factory/`. Answers `202` with `pull_request`, `created` and `left_alone`. See [Moving from the dashboard](/docs/manage/git/#moving-from-the-dashboard) |
| `GET` | `/api/v1/agents` | `operator` | The [coding-agent engines](/docs/agents/) that apply. Query: `repo` (`forge/owner/name`; merges the repository's `settings/agents` over the org's; `400` when malformed). One row per engine: `engine`, `model`, `version` (the configured pin, empty for none), `skills` (the skills `settings/agents` runs on it), `default`, and `doctor` (`status` and `detail`). The first row is `kojo`; the CLI engines follow, sorted by name. Doctor's verdict is kept 60 seconds per engine entry, and requests that arrive while an entry is checked wait for that check. |
| `GET` | `/api/v1/mcp/servers` | `admin` | The [MCP servers](/docs/mcp-servers/) that apply. Query: `scope` (`org`, the default, or `repo:<id>`; `400` when malformed). One row per server: `name`, `url` or `command`, `tools_allowed`, `skills`, and `live`, the tools a `url` server offers now (`name`, `description`, `read_only`, `destructive`; at most 500, and 1,024 bytes of each description), or `null` for a `command` server, which only runs in a sandbox, and for a server that cannot be reached, whose `error` then says why in fixed words. Credentials, headers and environment values are never in a row. Servers are dialled eight at a time, ten seconds each; a server that takes the request and never answers can hold its place up to five seconds longer, while the client's notice that it gave up waits for an answer. Names and descriptions come from the server: treat them as data. |
| `GET` | `/api/v1/audit` | `viewer` | The audit log. Query: `actor`, `session`, `action`, `since`, `until`, `before`, `limit` (default 100, at most 500) |
| `GET` | `/api/v1/audit/export` | `operator` | The audit log as newline-delimited JSON. Query: `since`, `until` |
| `GET` | `/api/v1/evals` | `viewer` | Eval runs. Query: `skill`, `limit` |
| `POST` | `/api/v1/evals` | `skill:edit` | Starts an eval of a skill. Body: `skill`, and `engine` to run every case on that engine (it needs the `operator` role) |
| `GET` | `/api/v1/evals/{id}` | `viewer` | One eval run |
| `POST` | `/api/v1/evals/history` | `operator` | Starts an [eval from a repository's history](/docs/evals/#evals-from-your-own-history). Body: `skill`, `repo`, `test_cmd`, `limit` (1 to 50, required), `since` (a date or an RFC 3339 time; default 90 days ago), `engine`. It mines and checks the cases without a model and stops as `validated`; answers `202` with the run's `id` |
| `POST` | `/api/v1/evals/{id}/confirm` | `operator` | Runs the valid cases of a validated history eval on live models. Body: `max_cost_usd`, the bound the run reported (`history.estimate.max_cost_usd`); refused when the bound is now higher, when it cannot be bounded, or while the daily budget is spent. Answers `202` with the run |
| `GET` | `/api/v1/memory` | `viewer` | [Memory](/docs/memory/). Query: `q` to search, `repo`, `limit`, `scope` (`team`, the default; `mine`, your personal memory; `all`, both), `skill`, `source` (exact, or a prefix when it ends with `:`; `review:` lists the lessons learned from reviews), `person` (a person's key: your own, or anyone's with the `admin` role, which is audited), `kind` (`fact`, `procedure`, `lesson` or `source`; a memory without a kind is listed only when `kind` is left out), `server` (the notes on one MCP server; it implies `kind=source`, and another kind with it is 400) and `retired=true` (retired memories only). Notes on sources are listed only with `kind=source` or `server`. A search leaves out retired memories and notes, so `q` with `retired=true`, `kind=source` or `server` is 400. A repository's notes come with `files`, the notes it keeps in `.factory/memory/sources/` by server, or `files_error` when they could not be read |
| `POST` | `/api/v1/memory` | `viewer` | Adds a memory. Body: `content`, `topic`, `repo`, `scope` (`team`, the default, needs `operator`; or `personal`, your own memory, any role), and `kind` (`fact`, `procedure` or `source`; without it the memory has none; `lesson` is refused). With `kind: source` it is the team's [note](/docs/knowledge/#notes-on-sources) on `server`, a server of the scope's `settings/mcp`, at most 2,000 bytes, with the `operator` role: it replaces the scope's live note on that server, which is retired, and is 409 for a repository that keeps that note in `.factory/memory/sources/<server>.md` |
| `POST` | `/api/v1/memory/{id}/restore` | `operator` | Makes a retired team memory live again. 400 for a personal memory; 409 for a memory that is not retired (of two restores at once, the one that comes second gets it), for one restored and retired again since the restore read it, and for a note on a server that has another live note in its scope |
| `DELETE` | `/api/v1/memory/{id}` | `viewer` | Deletes a memory. A team memory needs `operator`; a personal one is deleted by its owner or by an `admin`, and is `404` to anyone else |
| `DELETE` | `/api/v1/memory?person=<key>` | `viewer` | Deletes every personal memory of one person: your own, or anyone's with the `admin` role. Answers with the number deleted |
| `GET` | `/api/v1/doctor` | `operator` | Runs the doctor checks on the server and returns the report |

The times in `since` and `until` are RFC 3339. `before` is the ID of the last row of the previous page.

## MCP servers' logins

kōjō signs in to an [MCP server](/docs/mcp-servers/) whose entry in `settings/mcp` has an `oauth` block; a login an admin connects is kept sealed with `secrets.key` ([Logins for MCP servers](/docs/mcp-servers/logins/)). These six routes connect, list and remove those logins and name the credentials of `kojo.yaml`.

| Method | Path | Role | Does |
|---|---|---|---|
| `POST` | `/api/v1/mcp/logins/connect` | `admin`, signed in to the dashboard | Starts an admin's OAuth sign-in to an MCP server. Body: `server`, and `scope` (`org`, the default, or `repo:<id>`), whose own `settings/mcp` holds the server's entry. Sets a flow cookie and answers `issuer`, `authorize_url` and `host`; the page sends the browser to `authorize_url`. Only a person signed in to the dashboard can connect: an API token gets `403`, because the sign-in comes back to the browser that started it. A server whose entry is in another scope's object is `400`, one in no object `404`, and without `secrets.key` it is `503` |
| `GET` | `/mcp/oauth/callback` | None | Where the authorization server sends the browser back. It finishes the sign-in with the flow cookie and the admin signed in to that browser, clears the cookie, and redirects to `/settings/mcp` with `result`: `connected`, `denied`, `expired`, `state`, `issuer`, `other_admin`, `replaced`, `exchange` or `no_key` |
| `GET` | `/mcp/oauth/client.json` | None | kōjō's client ID metadata document, which an authorization server fetches when kōjō names this address as its client ID. `404` without `server.public_url` |
| `GET` | `/api/v1/mcp/logins` | `admin` | The logins. Query: `scope` (`org` or `repo:<id>`; `400` when malformed). Answers `secrets_key` (whether `kojo.yaml` sets it); `logins`, one per server of the scope (a repository's `settings/mcp` merged over the org's) that signs in with OAuth or client credentials, with `scope`, `server`, `kind`, `status` (`connected`, `not_connected`, `needs_login` or `no_key`) and, for a stored login, `issuer`, `account`, `connected_by`, `connected_at`, `expiry`, `refreshable`, `scopes` and `last_failure`; and `leftovers`, the stored logins no server signs in with any more (`scope`, `server`, `resource`, `issuer`, `connected_by`, `connected_at` and `reason`), of the scope, or of every scope when `scope` is left out. Without `scope` the logins are the org's. It reads what kōjō stored and asks no server; no token, secret or sealed part is in it |
| `DELETE` | `/api/v1/mcp/logins?scope=<scope>&server=<name>` | `admin` | Removes the login of `server` kept under `scope` (`org` by default), or a login without a server, then revokes its tokens at the provider when the provider has a revocation endpoint, best effort. An admin's API token may do it. Answers `removed` and `revoked`; no such login is `404`, a malformed scope or name `400`. Audited as `mcp.logout` |
| `GET` | `/api/v1/credentials` | `admin` | The `name`, `type` and `hosts` of each credential of `kojo.yaml`, sorted by name, for choosing one in `settings/mcp`. No value, username, file path, client ID or token host |

## Change one object

`PUT /api/v1/config/object` writes a new revision of one object and activates it:

```sh
curl -X PUT "$KOJO_SERVER/api/v1/config/object?scope=org&object=settings/activation" \
  -H "Authorization: Bearer $KOJO_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"content": {"require_eval": true, "min_eval_pass_rate": 0.7, "require_second_reviewer": true}, "message": "gate activation on evals"}'
```

A client that reads an object, changes it and writes it back can send the ID of the revision it read as `base_revision`. When someone activated another revision in between, nothing is written and the answer is `409` with `{"error": "it changed since you loaded it: reload and try again"}`; read the object again and redo the change. `kojo limits set` and `unset` work this way. Without `base_revision` the last write wins, as the dashboard's forms do.

```sh
curl -X PUT "$KOJO_SERVER/api/v1/config/object?scope=org&object=settings/limits" \
  -H "Authorization: Bearer $KOJO_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"content": {"skills": {"fix-bug": {"per_day_usd": 20}}}, "base_revision": "rev_01m9...", "message": "cap fix-bug"}'
```

A repository's merge policy or schedules that the repository keeps in `.factory/` are not written this way: the answer is `202` with the pull request that changes the file. The answers and refusals are listed in [Editing a setting that lives in git](/docs/manage/git/#editing-a-setting-that-lives-in-git). `POST /api/v1/config/apply` checks each such object before it writes anything, writes the revisions, then opens the pull requests; when one of those fails, the revisions stay, and applying the same document again is idempotent.

## Revisions and rollback

Every object has a history. List it, newest first:

```sh
curl -H "Authorization: Bearer $KOJO_TOKEN" \
  "$KOJO_SERVER/api/v1/revisions?scope=org&object=settings/merge_policy"
```

A rollback activates an earlier revision:

```sh
curl -X POST -H "Authorization: Bearer $KOJO_TOKEN" \
  "$KOJO_SERVER/api/v1/revisions/$REVISION_ID/activate"
```

What a rollback checks and records is in [Revisions and rollback](/docs/manage/#revisions-and-rollback).

The server also exposes `/healthz`, `/readyz`, the forge webhooks, the Slack routes and `/mcp`, and `/metrics` on a port of its own. They are covered in [Observability](/docs/observability/) and [Surfaces](/docs/surfaces/).
