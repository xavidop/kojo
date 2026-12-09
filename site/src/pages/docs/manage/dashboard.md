---
layout: ../../../layouts/DocsLayout.astro
title: The dashboard
description: "A tour of the kōjō dashboard with screenshots. Sign-in, the overview, sessions and their replay, the Run dialog, the Skills studio and kōjō's own proposals, evals, memory, schedules, settings with history and rollback, the audit log and doctor."
---

# The dashboard

The dashboard is the web UI of a running kōjō. It is where a team watches what the factory is doing, replays a session step by step, edits and tests skills, and changes settings with a form instead of a YAML file. `kojo serve` serves it on the same port as the API and the webhooks (`server.listen`, default `:8080`): open `server.public_url` in a browser.

<figure>
  <img src="/screenshots/dashboard-overview.webp" alt="The Overview screen: sessions of the last seven days by status, spend against the daily cap, and the Limits table with the install, each team, repository, skill and person against its limits, three queued sessions held." width="2000" height="1265" loading="lazy" />
  <figcaption>The Overview. The screenshots on this page come from the demo data of <code>go run ./test/dashdev</code>, so the repositories, people and amounts are made up.</figcaption>
</figure>

Everything a screen does goes through the [HTTP API](/docs/manage/api/), so anything you do here can also be scripted. What you may do depends on your [role](/docs/manage/#roles); a page you cannot change is shown read-only.

## Sign-in

The web UI signs people in with OpenID Connect, configured under `server.auth.oidc` in `kojo.yaml`.

1. `GET /auth/login` starts the authorization code flow with PKCE (S256), a state and a nonce. They are kept in a signed cookie, `__Host-kojo_oidc`, whose signed value also holds when it expires, 10 minutes later: the callback refuses it after that, even from a client that sends it again.
2. The identity provider redirects to `<public_url>/auth/callback`. Register that URL as the redirect URI.
3. kōjō checks the state, exchanges the code, verifies the ID token and its nonce, and requires an `email` claim and an `email_verified` claim that is true (see [verified email addresses](#verified-email-addresses)). An address with a character that lowercases into an ASCII letter (the Kelvin sign into `k`) is refused: emails are compared without case, so it would read as someone else's. With `allowed_domains` set, other email domains are refused.
4. The user is recorded and gets a session cookie, `__Host-kojo_session`: signed with HMAC-SHA256, valid 12 hours, `HttpOnly`, `SameSite=Lax` and `Secure`. The `__Host-` prefix makes a browser keep a cookie only when it is `Secure` and set by this host for the whole site, so a sibling subdomain cannot plant a sign-in cookie of its own. When the public URL is http (development), the cookies are named `kojo_oidc` and `kojo_session`, without `Secure`. The sign-in is recorded in the audit log as `auth.login`. The browser then goes to the page the login link named in `next` (`/auth/login?next=/sessions`) when that is a path on this site, and to the home page otherwise: a value with a scheme, a host, a second leading slash, a backslash or a control character is not followed.
5. `GET /auth/logout` clears the cookie.

Set `server.auth.session_secret`. Without it kōjō generates a random secret at start, which signs everyone out on a restart and does not work with more than one replica.

Roles are not stored in the cookie. They are read from the `rbac` object on every request, so a role change applies at once.

A signed-in user whom `rbac` does not name gets `viewer` only when `server.auth.oidc.allowed_domains` is set. Without that restriction, anyone the identity provider signs in could look around, so such a user has no role: every API call answers 403 with a message to ask an admin for access.

Other ways in:

- **API tokens.** `server.auth.tokens` in `kojo.yaml` lists static tokens, each with a `name`, a `token` of at least 16 characters and a `role` (default `operator`). Send one as `Authorization: Bearer <token>`. The CLI and MCP clients use tokens (`--token` or `KOJO_TOKEN`). The web UI has no token sign-in: it works with the session cookie only.
- **Development mode.** With `dev: true` and no OIDC, every request without a token is a local admin, when it is made to `localhost`, a loopback address (`127.0.0.1`, `[::1]`, any port) or the host of `server.public_url`. A request to any other name gets `421`: a web page can point its own name at your machine (DNS rebinding) and reach kōjō from your browser, and the name it was made to is what tells it apart. Do not expose such a server.

`kojo.yaml` must configure OIDC or at least one token, unless `dev: true` is set.

### Verified email addresses

Roles are given to email addresses, so the address in the ID token decides who someone is. An identity provider that does not vouch for an address may let a person set any address on their account, an admin's included. kōjō therefore signs someone in only when the ID token's `email_verified` claim is `true`:

| `email_verified` | `trust_unverified_email` off (default) | `trust_unverified_email: true` |
|---|---|---|
| `true` | Signed in | Signed in |
| `false` | Refused | Refused |
| Missing | Refused, with a page that names the setting | Signed in |

Some providers never send the claim; Microsoft Entra ID and AD FS are among them. For such a provider, set `server.auth.oidc.trust_unverified_email: true`, and only when the provider issues addresses your organization assigns (accounts in your own directory, not addresses users type in). `kojo doctor` warns while it is on.

This is a change for providers that leave the claim out: earlier versions accepted a token without `email_verified` and refused only one where it was false. After an upgrade, people of such a provider cannot sign in until an admin sets `trust_unverified_email`; API tokens are not affected. Google sends the claim, so a Google sign-in works as before.

```yaml
server:
  auth:
    oidc:
      issuer: https://login.microsoftonline.com/<tenant ID>/v2.0
      client_id: "${OIDC_CLIENT_ID}"
      client_secret: "${OIDC_CLIENT_SECRET}"
      allowed_domains: [example.com]
      trust_unverified_email: true
```

## Sessions

The Overview shows the last seven days: sessions per day by status, spend against the budgets, the goal critic's pass rate per skill, and the latest sessions. Its **Limits** section lists the install when it has a daily or monthly cap, then each team, each repository with [limits](/docs/models/#limits-per-team-and-repository), and each skill and person with limits or spend this month, with its spend over the last 24 hours and this month and its running sessions against them, and how many of its queued sessions a limit holds back; caps per trigger are listed below it. People are listed to operators and admins only; a viewer sees a note instead. A session held by its requester's limit says only `its requester's running-session limit`, not who. **Sessions** is the full list, filtered by repository, status and surface. A session that a limit keeps from starting is marked **held**, with the limit, for example `team platform has 2 of its 2 running sessions`. The sessions [evals](/docs/evals/) start, several per case, are hidden unless you tick **Show eval sessions**.

<figure>
  <img src="/screenshots/dashboard-sessions.webp" alt="The Sessions screen: a table of sessions with status, repository, trigger, cost, tokens and duration, and filters above it; two queued sessions are marked held, one by its team's cap and one by its repository's." width="2000" height="1265" loading="lazy" />
  <figcaption>Sessions, with what triggered each one, what it cost and how it ended.</figcaption>
</figure>

### Start a session

**Run a session** starts work by hand. Choose a repository, optionally a skill ("Let the orchestrator choose" is the default), write what it should do, and optionally name an issue or a pull request by number. A dry run does the work but pushes and posts nothing. It needs the `operator` role and does the same as [`kojo run`](/docs/manage/cli/#sessions).

<figure>
  <img src="/screenshots/dashboard-run-dialog.webp" alt="The Run a session dialog with a repository, a skill selector, a text box with a feature request, an issue number field and a dry run checkbox." width="2000" height="1265" loading="lazy" />
  <figcaption>The Run dialog.</figcaption>
</figure>

### One session

A session's page shows what was asked, the result, the goal critic's report check by check, the risk assessment the merge policy made, and the config revisions and skill versions the session ran with. A change across [linked repositories](/docs/multi-repo/) lists its pull requests, one per repository. A running session can be cancelled from here. A session that a limit keeps from starting says which, and whether it waits for a slot or for the spend to fall back under the limit. At the bottom is the diff of the session's change.

When kōjō continued one of the session's pull requests, **Follow-ups on #N** lists the rounds of that pull request, oldest first: each round's session, whether a mention (and whose) or a failed check (and which) started it, how it ended (`pushed`, `branch_moved`, `answered`, ...) and the commit it pushed, with how many of the repository's rounds are used. A [follow-up](/docs/surfaces/triggers/#follow-ups) session shows the same panel for the pull request it continued, marks itself in the list, and names the session that opened the pull request under **Request**. `GET /api/v1/sessions/{id}` returns the rounds as `follow_ups`. On [a person's pull request](/docs/red-ci/#commits-on-a-persons-pull-request), the panel is **Follow-ups on a person's pull request #N**: it names the pull request's branch, and no session opened it.

A session that a [red default branch](/docs/red-ci/#a-red-default-branch) started has the trigger "red default branch", in the list too. Its **Request** names the failed check, linked, with the branch and the red commit, and folds the output of the failed checks.

<figure>
  <img src="/screenshots/dashboard-session-red.webp" alt="A session page titled Fix failing checks on main: outcome draft pr opened, the summary of a rounding fix, the critic report, a Request panel with the folded output of the failed checks, requester ci:main, trigger red default branch, the failed check unit on main at its commit, and a low risk assessment." width="2000" height="1265" loading="lazy" />
  <figcaption>A red default branch's fix: the trigger, the failed check and its folded output.</figcaption>
</figure>

<figure>
  <img src="/screenshots/dashboard-session-followup.webp" alt="A follow-up session's page: a failed lint check started it; its summary, its critic report, a Follow-ups on #419 panel with two rounds, the first asked for by a reviewer and this one, each with its pushed commit, and the request naming the session that opened the pull request, round 2." width="2000" height="1265" loading="lazy" />
  <figcaption>The second follow-up round on a pull request, started by a failed check: both rounds and the commit each pushed.</figcaption>
</figure>

<figure>
  <img src="/screenshots/dashboard-session.webp" alt="A session page: status, outcome, cost and duration at the top, then the summary, the critic report with its checks, the follow-ups on its pull request, the request, the risk assessment and the revisions it ran with." width="2000" height="1265" loading="lazy" />
  <figcaption>A finished session: the summary, the critic's report, the follow-ups on its pull request, the risk score and the revisions it ran with.</figcaption>
</figure>

A session a production alert started has the trigger `alert via sentry` or `alert via datadog`. Its Request panel links the issue, with its [Sentry](/docs/surfaces/sentry/) project or [Datadog](/docs/surfaces/datadog/) service, environment and how often it happened (Sentry reports a count; for Datadog, which does not, the row says when the issue was first seen), and folds the error report the session was given.

A session that wrote a [plan](/docs/plan-first/) before changing code shows it under **Plan**: what asked for it, the approach, the files likely to change, the risks, the tests, what the work leaves alone, the rough cost, the revision, and what writing it cost. While the plan waits, a banner says so, the panel shows the deadline, and an operator can **Approve plan** or **Decline** it there; a message from **Messages** asks for a revised plan instead. Once decided, the panel says who decided and when.

<figure>
  <img src="/screenshots/dashboard-session-plan.webp" alt="The Plan panel of a session waiting for the go-ahead on its first revision: what asked for the plan, the deadline, the approach, the files likely to change, the risks, the tests, what the work leaves alone, the rough cost, and Approve plan and Decline buttons." width="2000" height="1265" loading="lazy" />
  <figcaption>A plan waiting for the go-ahead, revised once at a maintainer's request.</figcaption>
</figure>

While a session is queued or running, **Messages**, between the summary and the replay, lets an operator tell it something without cancelling it: a correction or a detail, up to 4000 characters. Its next model step reads the message as guidance, which cannot change a skill's goals, constraints or limits; a message does not stop the session, the Cancel button does. The section lists every message the session was given, from the dashboard and from mentions and chat threads, with who sent it, from where and when, and whether it is waiting for the next step, was read (by the orchestrator, or by which subagent), or was not read because the work ended first. [Talking to a session at work](/docs/surfaces/triggers/#talking-to-a-session-at-work) has the rules.

<figure>
  <img src="/screenshots/dashboard-session-messages.webp" alt="A running session's page: the request and the revisions it ran with at the top, then a Messages section with three messages, two marked as read by the build-feature subagent and by the orchestrator and one waiting for the next step, and a box to write a new one with a Send button." width="2000" height="1265" loading="lazy" />
  <figcaption>A running session with the messages people sent it, and the box to send another.</figcaption>
</figure>

An operator can **Share** a session: kōjō makes a link to a [shareable report](/docs/observability/reports/) of it, a read-only, redacted page that anyone with the link can open without signing in, and shows the link with its expiry and a **Copy link** button. Each Share makes a new link. When `settings/reports` does not allow the session one, or the session is confidential, the dialog says why. An admin sees **Revoke all links** in the same dialog, which ends every link to the session's report made so far, the ones in pull request descriptions included.

### Replay

Below that is the replay: every recorded step as a tree, one row per step with a waterfall of durations. It covers orchestrator turns, subagents, model turns, tool calls, sandbox commands, critic verdicts, merge decisions, surface actions, the sandbox lifecycle, the plans written before code changed, and the messages people sent, at the moment a model read them. Filter by kind and text, jump between failures, and open a step to see its input and output. Commands are shown as a terminal would show them. A tool call that wrote lines of the session's change is marked with how many (`+18 in the change`), and its detail lists each file with the line ranges it wrote (`+`) and removed (`−`). `/sessions/<id>?step=<step id>` opens the page with that step unfolded, open and in view.

<figure>
  <img src="/screenshots/dashboard-replay.webp" alt="The replay of a session: a tree of steps with the orchestrator, a subagent, sandbox creation, model turns, tool calls, commands and the goal critic, each with a duration bar, and one tool call open with the file and lines it wrote that are in the session's change." width="2000" height="1265" loading="lazy" />
  <figcaption>The replay tree with a tool call open: the lines it wrote that are in the session's change, then its input and output. <code>kojo sessions logs</code> prints the same steps.</figcaption>
</figure>

### Diff

The diff of the session's change, file by file. In a column of its own, each block of changed lines links to the step that last wrote it, by its number in the replay; hovering the link shows the step's tool, skill and intent, and a `·` marks lines no tool call wrote (a kit's setup, a check of the goal critic). Following a link opens that step in the replay. How the steps are worked out is in [Session replay](/docs/observability/#where-each-changed-line-came-from); when they could not be, the diff says why.

<figure>
  <img src="/screenshots/dashboard-session-diff.webp" alt="The diff of a session: two files, each changed block with a link such as #13, #14 or #16 to the step of the replay that wrote it, in a column left of the line numbers." width="2000" height="1265" loading="lazy" />
  <figcaption>Each block of the diff names the step that wrote it: #14 rounded the last page up, #16 added the comment below it.</figcaption>
</figure>

## Skills

**Skills** lists what the org or one repository resolves to, with the layer each skill comes from (the repository, the org or built in) and the layers it overrides, and the drafts in progress.

<figure>
  <img src="/screenshots/dashboard-skills.webp" alt="The Skills screen: a table of the organisation's skills with their description, the layer they come from, model tier, number of tools and what they can reach, with fix-bug marked ready for review." width="2000" height="1265" loading="lazy" />
  <figcaption>The skills in use and where each one comes from; fix-bug has a change proposed by kōjō waiting for review.</figcaption>
</figure>

### Skills studio

The studio changes a skill in four steps: draft, test, eval, activate. A draft never runs in a real session.

<figure>
  <img src="/screenshots/dashboard-studio.webp" alt="The Skills studio for a draft of fix-bug: four steps across the top (Edit, Test, Eval, Activate), a form with the description, model tier and tools, and a validation panel." width="2000" height="1265" loading="lazy" />
  <figcaption>The Skills studio. Edit has a form view, a raw editor per file and a view of the changes against the active version, with validation as you type.</figcaption>
</figure>

#### 1. Draft

Create a draft for a scope and a skill name. Without files, the draft copies the skill that scope currently resolves to. For a built-in skill that is how you customise it: the copy becomes a skill of the scope and shadows the built-in. For a new name the draft starts with a `SKILL.md` skeleton.

- A draft holds the skill's files: `SKILL.md`, `goals.yaml`, `kit.yaml`. Together they may be at most 1 MiB.
- Every save names the version it edited. A save from a stale version is refused with 409, so two editors do not overwrite each other.
- An edit clears the draft's test sessions and its eval run: they measured the previous content.
- Reading a draft returns its validation: schema errors, and separately the ways its kit exceeds the scope's `settings/egress`. It also returns the active version, for a diff.

Requires `skill:edit`.

#### 2. Test

A test runs the draft against a repository, optionally against a chosen issue or pull request, as a dry run in a throwaway sandbox. Nothing is pushed and nothing is posted. The diff and the critic's report are in the test session's result, and the session ID is attached to the draft. The repository must be enabled: a test is not a way to read a repository kōjō does not work on.

Requires `skill:edit`.

#### 3. Eval

An eval runs the draft against the skill's eval fixtures in the background. The run is attached to the draft with its pass rate. See [Evals](/docs/evals/).

Requires `skill:edit`.

#### 4. Activate

Activation checks, in order:

1. The files validate.
2. The kit stays inside the scope's `settings/egress`.
3. `SKILL.md` names the same skill as the draft.
4. With `require_second_reviewer`: the person activating wrote none of the draft. Its author and everyone who saved its files since are its editors, listed in the draft's `editors`, and none of them may activate it.
5. With `require_eval`: the draft has an eval run that finished, with a pass rate of at least `min_eval_pass_rate`. A skill that has no eval fixtures cannot be measured that way. It needs a test run of this draft that the goal critic accepted instead. Saving a draft forgets its earlier tests, so the proof is always of the current content.

What happens next depends on the scope's skills source:

| Source | Activation does |
|---|---|
| `dashboard` | Writes a new `skill/<name>` revision in the draft's scope and makes it active. New sessions use it at once. |
| `git` | Opens a pull request that writes the files to `.factory/skills/<name>/` in the source repository, from a `kojo/skill-<name>-<id>` branch. The skill changes when that pull request is merged. |

In both cases the draft is deleted and the activation is recorded in the audit log as `skill.activate`.

Requires `operator`.

#### Proposals kōjō makes

With [self-improvement](/docs/self-improvement/) on, **Skills** has a section "Proposed by kōjō": the changes kōjō proposed to its own skills, with their status, their eval next to the version in use's, and how many goals each loosens. A skill with an open proposal carries its status in the skill list, and an operator can press **Propose a change** on a skill that self-improvement covers. A proposal's draft is listed among the drafts as "proposed by kōjō".

A proposal's page (`/skills/proposals/<id>`) is where it is decided. It shows, from the top: what it loosens, in a box that is never folded away; the rationale, each change with the evidence it cites; the evidence, each item linked to its session, pull request or review; the diff against the version in use now; and the eval, case by case, for the version in use and the proposal. **Approve and activate** runs the activation above, for a person signed in only, and **Reject** takes an optional reason. To change the proposal first, or to test it, open it in the studio: the studio shows that kōjō proposed it, and saving refuses anything that would widen the skill.

<figure>
  <img src="/screenshots/dashboard-proposal.webp" alt="A proposal page for fix-bug, ready for review: the pass rates, 100% for the proposal against 75% for the version in use, a box saying it loosens the bar in one way (max_attempts raised from 3 to 4), its facts with 9 pieces of evidence, the rationale with two changes and the evidence references each answers, and the first four evidence items: two goal critic results, a lesson and a pull request." width="2000" height="1265" loading="lazy" />
  <figcaption>A change kōjō proposed to fix-bug; what it loosens stays at the top, above the numbers and the rationale.</figcaption>
</figure>

#### Deleting a skill

Deleting a dashboard-managed skill writes a revision marked `deleted`. Resolution then uses the git-backed skill of that name in the same scope, if there is one, and otherwise falls through to the next layer: the org's skill, or the built-in one. Built-in skills and git-backed skills cannot be deleted from the dashboard.

> **Changed after 0.3.0.** In 0.3.0 and earlier, a deleted dashboard copy also hid the git-backed skill of its name in that scope. It no longer does: deleting the copy hands the name back to git. If you deleted a copy to keep a git skill from running, remove the skill from git (`.factory/skills/<name>/` in the repository, or in the org's skills repository), or leave it out of the repository's `skills` list in `repos`.

## Evals

**Evals** lists the eval runs, newest first, with the skill, the pass rate, the cost, who started each run and when; a run of a draft says so, and so does a run on the history of a repository. Filter it by skill. **Cases** opens a run: its models and duration, and each case with its result, its attempts, its cost and how close its diff is to the human fix. **Run an eval** evaluates a skill's active version and needs `skill:edit`; to evaluate a draft, run the eval from the studio. See [Evals](/docs/evals/).

<figure>
  <img src="/screenshots/dashboard-evals.webp" alt="The Evals screen: five eval runs with their status, pass rate, cost, who ran them and when, two of them on the history of a repository, and one fixture run of fix-bug open with its models and four cases, three passed and one failed, each with attempts, cost and similarity to the human fix." width="2000" height="1265" loading="lazy" />
  <figcaption>An open run; the failed case names the check that failed.</figcaption>
</figure>

With the `operator` role, **Run an eval** can also run a skill on issues a repository already fixed: choose the repository, give the test command, the number of cases (at most 50) and how far back to look, and an engine when a coding-agent CLI is set up for the organisation or that repository. The run first checks every case in a sandbox without calling a model, then waits as **awaiting confirmation** with the valid cases and the most running them can cost. Nothing runs on live models until someone with the `operator` role presses **Run**. An open history run shows the repository, how many merged pull requests were looked at, the valid and invalid cases, the bound and who confirmed it; each case links to its issue and to the pull request that fixed it, says whether it passed the fix's tests, failed them, or was invalid and why, gives the goal critic's verdict, the similarity to the fix, the cost and the time, and links to its sessions: **Replay** for the skill's session, **Tests** for the run of the fix's tests on its result, **Check** for the validation. The pull requests that were left out are listed under the cases with the reason. See [Evals from your own history](/docs/evals/#evals-from-your-own-history).

<figure>
  <img src="/screenshots/dashboard-evals-confirm.webp" alt="An eval of build-feature on the history of github/acme/web awaiting confirmation: 9 merged pull requests looked at, 3 valid cases and 1 invalid, and a banner saying no model has run yet, that the 3 cases stop at the 5 dollar per-session budget, at most 15 dollars in all, and how much of the daily budget is spent, with a Run 3 cases button." width="2000" height="1265" loading="lazy" />
  <figcaption>A history eval after validation: the bound, and the button that starts the model runs.</figcaption>
</figure>

## Memory

**Memory** has four tabs:

- **Memories**, in three views: the team's, what was learned from reviews (every memory of kind `lesson`) and your own. Each memory shows its ID, topic, kind, skill, the repository it applies to and where it came from. Search a view, narrow it to one repository and, for the team's, one kind; add a memory for the team or only for yourself; delete one. **Show retired** lists the memories a curator's proposal retired or replaced, with what became of each, and an operator's **Restore** makes one live again.
- **Sources**: each MCP server of the organization or one repository with the team's [note on it](/docs/knowledge/#notes-on-sources). An operator writes or edits a note there; a repository that keeps its knowledge in git shows the note's file read-only, with its path.
- **Flags**: the [flags](/docs/knowledge/#flags) sessions raised, the open ones unless another status is chosen, filtered by repository and skill, each linked to the step that raised it. An operator dismisses one with a reason.
- **Proposals**: the curator's proposals, newest first, with their scope, status, why each ran and how many operations it holds.

On Flags and Proposals an operator has **Curate now**, which starts a curator's pass over the organization or one enabled repository and opens its proposal. Who may see and delete which memories is described in [Memory](/docs/memory/#who-can-see-and-delete-what).

<figure>
  <img src="/screenshots/dashboard-memory.webp" alt="The Memory page on its Memories tab, Team view: tabs for Memories, Sources, Flags and Proposals, a search box with repository and kind filters and a Show retired box, and a table of team memories, each with its text and ID, topic, kind (fact, procedure or lesson), skill, the repository it applies to, where it came from (a curator's proposal, a session, a review, a person) and when it was saved, with a Delete button." width="2000" height="1265" loading="lazy" />
  <figcaption>The Memories tab, Team view; the Sources, Flags and Proposals tabs are next to it.</figcaption>
</figure>

A curator's proposal has a page of its own (`/memory/proposals/<id>`): its status, scope, why it ran and how many flags it read; what it proposes; its operations in four sections (memory changes, files, flags dismissed, for people), each with what it replaces beside what it proposes and the evidence it cites; and the decision. An operator signed in to the dashboard ticks operations, may change their text and topic first, and presses **Approve selected** or **Approve all**, or rejects the proposal with a reason. An emptied box on a ticked operation stops the approval before anything is sent. In a repository that keeps its knowledge in git, approving a change to a file opens a pull request, and the page says the proposal waits for it. [Approving](/docs/knowledge/#approving) says what each choice does.

A link inside a dialog that opens another page of the dashboard closes the dialog once that page is shown.

## Campaigns

**Campaigns** runs one task across many repositories, one session each, a few at a time, within a cost bound you confirm. The list shows each campaign's status, how many of its repositories are over and what it spent of its bound. **New campaign** takes the task and the repositories (ticked, a team's, or a pattern); nothing runs until you confirm the bound on the campaign's page. That page has a row per repository with its session, its pull request and the pull request's state, and the buttons to continue after the pilot, retry failed repositories, or cancel. [Campaigns](/docs/campaigns/) explains the bound, the pilot and the pace.

<figure>
  <img src="/screenshots/dashboard-campaigns-pilot.webp" alt="A campaign paused after its pilot: a banner with a Continue with 5 more button, and a table of its repositories with each session's status, outcome, pull request, pull request state and cost; one repository is skipped as not enabled." width="2000" height="1265" loading="lazy" />
  <figcaption>A campaign after its pilot.</figcaption>
</figure>

## Schedules

**Schedules** lists every schedule with its last and next run. Create one with a form, or describe it in words: a model proposes the schedule, and nothing is stored until you confirm it. A schedule created here goes into the org's list; a repository's own schedules come from its [`.factory/schedules.yaml`](/docs/manage/git/). Editing, disabling or deleting one of those opens a pull request that changes the file: the edit dialog says so, and its button reads **Open pull request**.

<figure>
  <img src="/screenshots/dashboard-schedules.webp" alt="The Schedules screen: a list of schedules with their cron expression, skill, repositories, last run and next run." width="2000" height="1265" loading="lazy" />
  <figcaption>Schedules, with their last and next run.</figcaption>
</figure>

## Settings

There is one settings page per [runtime config object](/docs/manage/objects/): repositories, models and budgets, limits, merge policy, egress and credentials, activation, skills source, access, memory, self-improvement, knowledge, plan first and reports. Each page shows the role the object needs and is read-only without it. Saving takes an optional message and writes a new revision.

Next to the form is the object's history: its revisions, a diff for the selected one, and **rollback**, which makes an earlier revision the active one. The merge policy, egress, memory, self-improvement, knowledge, plan first and reports pages have a selector for the org or one repository. A repository without its own value shows the org's, and saving creates an override. Self-improvement is the exception: a repository does not inherit the org's value, so without one of its own it is off there.

Each repository on the Repositories page has its automatic triggers, the skills it is limited to, its linked repositories and, under **Follow-ups and failed checks**, follow-up rounds on failed checks, the rounds per pull request, the label that lets kōjō commit to a person's pull request, and **Fix a red default branch** (see [Fixing red CI](/docs/red-ci/)). A repository's row says when it follows up failed checks and when it fixes a red default branch.

<figure>
  <img src="/screenshots/dashboard-settings-followup.webp" alt="The Repositories settings of github/acme/web open at Follow-ups and failed checks: Follow up on a failed check ticked, Rounds per pull request empty, the label field set to kojo:fixup, and Fix a red default branch ticked." width="2000" height="1265" loading="lazy" />
  <figcaption>A repository's follow-up settings, with a label of its own and the red default branch turned on.</figcaption>
</figure>

<figure>
  <img src="/screenshots/dashboard-settings-models.webp" alt="The Models and budgets settings page, scrolled down: the strong tier with its provider, model, prices, request limit and fallbacks, the Budgets panel with per-session, per-day and per-month caps, and a history panel with revisions on the right." width="2000" height="1265" loading="lazy" />
  <figcaption>Models and budgets. The history panel on the right lists the object's revisions and rolls back to one.</figcaption>
</figure>

A repository's merge policy kept in its `.factory/factory.yaml` is edited through a pull request. The page says so above the form ("Kept in .factory/factory.yaml", or the number of kōjō's open pull request on the file, which the form then starts from), the trigger permission is the org's and cannot be changed there, and the button reads **Open pull request**. Saving opens the pull request, or adds a commit to the open one; the toast links to it. The same holds for rollback. See [Editing a setting that lives in git](/docs/manage/git/#editing-a-setting-that-lives-in-git).

<figure>
  <img src="/screenshots/dashboard-settings-merge-policy-pr.webp" alt="The merge policy page for github/acme/api with a banner naming the open pull request #1, the trigger permission select disabled, and an Open pull request button." width="2000" height="1265" loading="lazy" />
  <figcaption>A repository's merge policy kept in <code>.factory/factory.yaml</code>, with kōjō's pull request on it open.</figcaption>
</figure>

On **Repositories**, an admin sees **Move to the repository** on a configured repository that keeps its merge policy and schedules in kōjō. It opens one pull request that creates the repository's `.factory/factory.yaml` and `.factory/schedules.yaml` from them ([Moving from the dashboard](/docs/manage/git/#moving-from-the-dashboard)).

### Coding-agent engines and MCP servers

<figure>
  <img src="/screenshots/dashboard-settings-agents.webp" alt="Settings, Agents: a table of the engines in this scope with their model, version, the skills that run on them, the default and doctor's check of each, then the skills assigned to an engine and a form for each coding-agent CLI." width="2000" height="1265" loading="lazy" />
  <figcaption>Settings, Agents, with demo data.</figcaption>
</figure>

**Agents** edits [`settings/agents`](/docs/manage/objects/#settingsagents). A table at the top lists the engines that apply in the scope with their model, version, the skills that run on them and doctor's check of each (the same list as `kojo agents`); below it are the default engine, the skills that run on another one, and a block for each [coding-agent CLI](/docs/agents/): its credential by name (never a key), model, version, timeout, `base_url`, whether it may search the web, the extra hosts and flags, and its plugins pinned to a commit. In a repository the page shows the org's entries read-only and edits the repository's own, with `repository_plugins`; a repository with no entries of its own has nothing to save until one is added. The page says what it will not save before it asks the server: an engine without its credential name, its model or one of its three prices, and a skill listed on two rows.

<figure>
  <img src="/screenshots/dashboard-settings-mcp.webp" alt="Settings, MCP servers: the tracker server with its note on this source, which says tracker is the support team's queue and to trust Linear when the two differ, and a line saying to edit it under Memory, Sources, then its URL, the Login select set to OAuth sign-in, the Client and Client ID fields, a client certificate select, and a state line saying connected as kojo-bot, by ana@acme.test, with the buttons Connect again and Disconnect, above a checklist of the tools the server offers and the skills that may use it, and the object's history on the right." width="2000" height="1265" loading="lazy" />
  <figcaption>Settings, MCP servers, with demo data: a server connected with OAuth, with its note.</figcaption>
</figure>

**MCP servers** edits [`settings/mcp`](/docs/manage/objects/#settingsmcp). Each server shows its URL or command, its login, environment, hosts, the tools offered, the skills that may use it, the timeout and the result limit, and each of the scope's own servers the team's [note on it](/docs/knowledge/#notes-on-sources), read-only, with a link to Memory, Sources, where it is written and edited. A remote server's **Login** is None, A credential (a `kojo.yaml` credential by name), OAuth sign-in or OAuth client credentials, with the client, client ID, scopes, issuer and registration under **More**, and a **Client certificate** beside it ([Logins for MCP servers](/docs/mcp-servers/logins/)). For a remote server the tools are a checklist of what the server offers now, with its read-only and destructive hints; for a local one, which only runs in a sandbox, tool names are typed. Ticking "Offer every tool the server lists" keeps the tools chosen until then, so unticking it brings them back, and a variable with no name is refused, not left out. Both pages need the `admin` role to change and show the list of engines to the `operator` role.

A server that signs in with OAuth has a state line (Connected as an account, by whom and when; Sign-in expired; Not connected; the last failure) and, for an admin signed in to the dashboard, **Connect**, or **Connect again** and **Disconnect**. Connect waits until the form is saved, asks the server where to sign in, and opens a dialog that names the host the browser will go to before it leaves; the provider sends the browser back to this page, which says how the sign-in ended ([Connect](/docs/mcp-servers/logins/#connect)). Disconnect asks first, then deletes the login and revokes its tokens where the provider allows it. Logins that no server signs in with any more are listed under **Logins without a server**, with the reason, and **Remove**.

<figure>
  <img src="/screenshots/dashboard-settings-mcp-connect.webp" alt="Settings, MCP servers, with a dialog titled Connect crm over the form. It says the browser will go to a host to sign in, and that every session that may use this server will act as the account signed in with, so use a service account. Its buttons are Cancel and Continue to the host." width="2000" height="1265" loading="lazy" />
  <figcaption>Connect names the host the browser goes to before it leaves.</figcaption>
</figure>

On a session's page, **Engine per skill** says where each skill's subagent ran, with the reason when a CLI was set but the skill ran on kōjō's agent, and **Request** shows the engine the request asked for. The replay shows a CLI's run as one step with its engine, version, model, turns, the cost by kōjō's price and the cost the CLI reported, and under it the CLI's tool calls and the calls it made through kōjō. The Run dialog has an **Engine** field that lists the CLI engines `settings/agents` sets up for the chosen repository ("Default" is what the settings say for each skill), the evals dialog has one, for fixture runs and for runs on a repository's history, for the operator role, once a CLI is set up, and the Skills screen shows each skill's engine and MCP servers. A server the skill's front matter names is marked there when its `skills` list leaves the skill out, and when no scope declares it: the skill gets neither.

**Export & apply** downloads the whole runtime config as YAML and applies a document, with a dry run first. It is the same as [`kojo config export` and `kojo config apply`](/docs/manage/cli/#config-as-code) and needs the `admin` role.

<figure>
  <img src="/screenshots/dashboard-settings-config.webp" alt="The Export and apply page after a preview: buttons to download or show the export, an edited export loaded into the apply box, and a result saying two of three objects would change, with one row per object." width="2000" height="1265" loading="lazy" />
  <figcaption>Export &amp; apply after <strong>Preview changes</strong>; <strong>Apply</strong> is offered only for the exact text that was previewed.</figcaption>
</figure>

## Audit log and doctor

The **Audit log** is the append-only record of who did what: sign-ins, config changes and rollbacks, skill activations, session starts and ends, sandboxes, and pull requests opened and merged. Filter it by actor, action, session and time, and export it as newline-delimited JSON.

<figure>
  <img src="/screenshots/dashboard-audit.webp" alt="The Audit log: a table of entries with time, actor, action, target and session, and filters above it." width="2000" height="1265" loading="lazy" />
  <figcaption>The audit log.</figcaption>
</figure>

**Doctor** runs the checks of [`kojo doctor`](/docs/cli/#kojo-doctor) on the running server and shows the report: the database, the sandbox driver and its isolation, egress, the forges, branch protection on every enabled repository, the activation policy, budgets, limits, the model providers and the model tiers.

<figure>
  <img src="/screenshots/dashboard-doctor.webp" alt="The Doctor screen: a list of checks, each marked ok, warning or failed, with a detail line." width="2000" height="1265" loading="lazy" />
  <figcaption>Doctor on the demo server, whose fake sandbox driver fails the isolation check.</figcaption>
</figure>

## Every screen

The web UI is a single-page app embedded in the binary, written as plain ES modules. Its static files carry one `ETag` per build, so a browser reloads them after an upgrade and not before. Every screen is a client of the API below, so everything it does can also be scripted.

| Path | Screen |
|---|---|
| `/` | Overview: the last seven days of sessions, one column per day, with spend, the install, each team, repository, skill and person against its limits, the goal critic's pass rate per skill, and the latest sessions |
| `/sessions` | The session list, filtered by repository, status and surface, and the Run dialog |
| `/sessions/<id>` | One session: what was asked, its plan with approve and decline, the result, the config revisions and skill versions it ran with, the messages people sent it and a box to send one, the replay, the diff with the step that wrote each block, cancel, and Share for a link to its read-only report. `?step=<step id>` opens that step of the replay |
| `/campaigns` | Campaigns with their progress and spend; the New campaign dialog |
| `/campaigns/<id>` | One campaign: its cost bound to confirm, a row per repository with its session and pull request, continue, retry and cancel |
| `/schedules` | Every schedule with its last and next run; add, edit, disable and delete; the history of the org's schedule list |
| `/skills` | The skills the org or one repository resolves to, with the layer each comes from and the layers it overrides, the proposals kōjō made, and the drafts in progress |
| `/skills/drafts/<id>` | The Skills studio for one draft |
| `/skills/proposals/<id>` | A change kōjō proposed to one of its skills: rationale, evidence, diff, eval comparison, approve and reject |
| `/evals` | Eval runs per skill with their cases; start a run |
| `/memory` | Memory: the team's memories, what was learned from reviews with a link to each review, and your own, with search, add, delete, retired memories and restore; the notes on MCP servers; the flags sessions raised; the curator's proposals and Curate now |
| `/memory/proposals/<id>` | A curator's proposal for team memory: its operations with the evidence each cites, approve all or some, with their text edited, and reject |
| `/settings/repos` | Repositories |
| `/settings/models` | Models and budgets |
| `/settings/agents` | Which engine runs each skill, and how each coding-agent CLI is set up, for the org or one repository |
| `/settings/mcp` | The external MCP servers skills may use, with the tools each remote server offers now, for the org or one repository |
| `/settings/limits` | Spend limits per team, repository, skill and person, and caps on running sessions per team, repository, person and trigger |
| `/settings/merge-policy` | Merge policy, for the org or one repository |
| `/settings/egress` | Egress and credential limits, for the org or one repository |
| `/settings/activation` | The activation policy |
| `/settings/skills-source` | The skills source |
| `/settings/memory` | Learning from reviews, per-person memory, and links between a person's logins |
| `/settings/self-improvement` | Whether kōjō proposes changes to the skills of the org or one repository |
| `/settings/knowledge` | Whether sessions may flag knowledge, when the curator reviews team memory and which MCP servers it may read, for the org or one repository, and whether a repository's curated knowledge goes to git |
| `/settings/plan` | When sessions write a plan and wait for the go-ahead before changing code, for the org or one repository |
| `/settings/reports` | Which sessions may have a shareable report, and how long a link works, for the org or one repository |
| `/settings/access` | Users, teams, the repositories each team owns, and roles |
| `/settings/config` | Export the whole config as YAML, and apply a document, with a dry run |
| `/audit` | The audit log, filtered by actor, action, session and time, and its export |
| `/doctor` | Run the doctor checks of the running server |

## Known limits

- Skills have no history or rollback screen. Their revisions are in the API (`/api/v1/revisions` with `object=skill/<name>`).
- The form view of the studio rewrites a YAML file without its comments. It warns before it touches a file that has any; the raw editor keeps them.
- The merge policy's approvals cannot be decided in the dashboard: they happen in chat. A session's plan can be.
- There is no sign-in with an API token. The web UI needs OIDC, or development mode.
