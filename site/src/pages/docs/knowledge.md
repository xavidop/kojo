---
layout: ../../layouts/DocsLayout.astro
title: Knowledge kept current
description: "How kōjō keeps the team's knowledge current: sessions flag knowledge that is missing, wrong or outdated, a curator reads the flags with one scope's team memory and proposes changes, and a person approves them. Notes on MCP servers, the sources the curator may read, knowledge kept in git, settings/knowledge, and what is recorded."
---

# Knowledge kept current

[Team memory](/docs/memory/) grows one fact at a time: a skill saves what it learned, an operator adds a convention, a review teaches a lesson. Nothing in that removes a fact that stopped being true, joins two that say the same thing, or notices what is missing. kōjō keeps the knowledge current in two parts:

- **Flags.** A session that finds knowledge missing, wrong or outdated says so with the `flag_knowledge` tool. A flag changes nothing in the session that raised it: it is a note for the people, and the curator, who keep the knowledge.
- **The curator.** A pass over one scope's team memory, the organization's or one repository's, reads the open flags with the memories, the lessons learned since the last pass and the team's notes on its MCP servers, and proposes changes: merge, rewrite, retire, add. Nothing it proposes is applied until a person approves it in the dashboard.

Two more pieces travel with them: [notes on sources](#notes-on-sources), what the team knows about the data behind each MCP server, given to every skill offered that server's tools; and [knowledge in git](#knowledge-in-git), for a repository that keeps its curated knowledge in `.factory/memory` files and changes them through pull requests.

Flags are on by default. The curator is off until an admin turns it on in [`settings/knowledge`](#settingsknowledge).

<figure class="art">
  <img class="only-light" src="/illustrations/knowledge-light.webp" alt="A cabinet of small drawers with a mechanical arm on top holding a card. One drawer stands open, full of cards, with an orange flag among them, and a wastebasket of discarded cards stands beside the cabinet." width="1584" height="672" />
  <img class="only-dark" src="/illustrations/knowledge-dark.webp" alt="A cabinet of small drawers with a mechanical arm on top holding a card. One drawer stands open, full of cards, with an orange flag among them, and a wastebasket of discarded cards stands beside the cabinet." width="1584" height="672" />
  <figcaption>A flag marks the card that is wrong; the curator files the right one and throws the old one out, once a person agrees.</figcaption>
</figure>

## The loop

```mermaid
flowchart TD
    S["A session finds knowledge missing, wrong or outdated"] --> F["flag_knowledge records an open flag"]
    F --> T{"Every 15 minutes: curator on, no open proposal, past the cooldown, and a flag no pass has read, 10 unreviewed memories, or every since the last pass?"}
    T -- no --> W["Wait"]
    T -- yes --> WS["The working set, chosen in code: memories, open flags, lessons, notes, servers"]
    WS --> C["The curator: one conversation on the strong tier, with memory_search and the sources' tools"]
    C --> K{"Each operation checked in code"}
    K -- "none left" --> N["nothing_to_propose"]
    K -- "some left" --> P["ready: listed under Memory, Proposals, and announced in chat"]
    P --> A["A person approves all or some operations, and may edit their text"]
    P --> R["A person rejects it, with a reason that is kept"]
    P --> X["Nobody decides within expire: expired"]
    A --> RW["Rows in kōjō: new memories written, replaced ones retired, flags marked used"]
    A --> PR["Knowledge in git: a pull request on .factory/memory"]
    RW --> NS["The next session's prompt"]
    PR -- merged --> NS
```

## Flags

### Who gets the tool

`flag_knowledge` is offered by the core, whether or not a skill lists it, to everything that works on a request: the subagent of each skill on kōjō's agent, the orchestrator, the planner of [plan first](/docs/plan-first/), and a [coding-agent CLI](/docs/agents/) through the bridge. It is offered only when all of these hold:

- the request is trusted: an untrusted request has no flag tool, since what it read came from outside;
- it is not a dry run (a skill test, an eval) and not an [eval on a repository's history](/docs/evals/#evals-from-your-own-history);
- the request is not confidential (a GitLab confidential issue or internal note), the skill is not [`confidential`](/docs/skills/skill-md/), and no confidential skill has run in the session yet: once one has, every later call of the session, the orchestrator's included, is without it;
- the session is not a review being learned from, a self-improvement proposal or a curator's pass;
- the organization's `settings/knowledge` has `flags` on, which is the default.

A skill that lists `flag_knowledge` where it is not offered does not get it.

### What a flag says

| Argument | Required | What it holds |
|---|---|---|
| `kind` | Yes | `missing` (looked for and not found), `wrong` (not true) or `outdated` (true once) |
| `about` | Yes | Where the knowledge is: `skill` (the caller's own skill's instructions; for the orchestrator, which has none, the skill its `subject` names), `memory` (team memory), `repository` (`AGENTS.md`, `.factory/memory` or another file), `source` (an MCP server) or `other` |
| `subject` | No | What it names: a skill's name, a memory's ID, a file's path, a server's name. At most 200 characters. |
| `what` | Yes | What was looked for and not found, or what is wrong. At most 600 characters. |
| `correction` | No | What turned out to be right. At most 1,000 characters. |
| `how_known` | No | How the session knows: the command that failed, the file that says otherwise. At most 300 characters. |

`memory_search` gives each hit's ID, so a session can name the memory it found wrong. An argument that is not one of its values, or is over its length, is an error the model can act on, and records nothing.

### Bounds

- 5 flags per run of a skill, counting all its attempts, on kōjō's agent and through a CLI's bridge. The planner of a skill is a run of its own, with its own 5.
- 20 flags per session, the orchestrator's included; the orchestrator has no bound of its own besides this one.
- The same flag twice in a session (the same `about` and `subject`, and the same `what` apart from case, spacing and punctuation) is recorded once.

Past a bound the tool answers `{"flagged": false, "note": "enough flags for this run"}`, and a repeat `already flagged in this session`. An orchestrator's flag about a skill whose `subject` names none of the session's skills records nothing. The session's count and the repeat check are kept in its checkpoint, a flag through kōjō's agent at once and a CLI's when its run ends, so a restart resets neither; the flags of a CLI run that a stop of kōjō itself cut short stay in the store but count toward neither. The count of 5 per run is not kept: a skill's run started again after a restart has its 5 again.

### Whose flag it is

A flag belongs to the scope of what it names, which decides which curator reads it:

- In a session without a repository, the organization's.
- About a memory: the organization's when `subject` is a live team memory of the organization.
- About a source: the organization's when the organization has a note on that server and the repository has none.
- About a skill: the organization's when the skill does not come from the repository itself (a built-in skill, the organization's skills repository, the organization's dashboard skills).
- Everything else, a subject that names nothing the session can see included, the session's repository's.

### Its life

| Status | How it gets there |
|---|---|
| `open` | Recorded. Open flags are what the curator and self-improvement read. |
| `used` | A curator's proposal that cites it was applied, its `for_people` item was approved, or an approved [self-improvement](/docs/self-improvement/) proposal cited it |
| `dismissed` | A person dismissed it, with a reason, or a curator's `dismiss` was approved. The reason is kept with the flag. |
| `expired` | It stayed open for 90 days |

A flag about a skill is evidence for that skill's [self-improvement](/docs/self-improvement/#what-counts-as-evidence) proposals; the curator reads every other open flag of its scope.

Flags are listed on the dashboard's **Memory** page under **Flags**, filtered by repository, skill and status, each linked to the step of the session that raised it; an operator dismisses one there with a reason of at most 600 characters. The same is in `GET /api/v1/knowledge/flags`, MCP `kojo_knowledge_flags` and `kojo knowledge flags`. A session's [shareable report](/docs/observability/reports/) shows a `flag_knowledge` step by name only.

<figure>
  <img src="/screenshots/dashboard-knowledge-flags.webp" alt="The Memory page on its Flags tab: filters for repository, skill and status, and a table of open flags, each with what it says, a correction where one was given, its kind (missing, wrong or outdated), what it is about with its subject, the skill and repository of the session that raised it, its status, when it was raised and a Dismiss button." width="2000" height="1265" loading="lazy" />
  <figcaption>Open flags. <strong>Curate now</strong> starts a pass over one scope.</figcaption>
</figure>

## The curator

### What it maintains

One scope's team memory: the organization's (memories that apply to every repository) or one repository's. A pass never sees a personal memory and never changes another scope's memory. It cannot change a skill (flags about skills go to self-improvement), `AGENTS.md`, a README or code: what only a person can change, it hands to people with the text it suggests.

With the curator on for the organization, it is on for every enabled repository too, each with its own passes and proposals; a repository's `settings/knowledge` can turn it off there.

### When a pass starts

Every 15 minutes one server of the install looks at every scope the curator is on for. A scope gets a pass when it has no open proposal (being written, ready, or waiting for its pull request), its `cooldown` has passed since its last pass (a pass that failed counts: it is tried again once a cooldown, not at every check), and one of these holds:

- an open flag of the scope, not about a skill, that no pass has read;
- 10 memories of the scope that no pass has reviewed (notes on sources do not count);
- `every` has passed since the last pass that did not fail, and a memory of the scope was added since.

A pass can be asked for by hand: **Curate now** on the Memory page, `POST /api/v1/knowledge/curate`, MCP `kojo_knowledge_curate` or `kojo knowledge curate`, with the `operator` role. That skips the cooldown and the three triggers; it is refused when the curator is off for the scope, when the scope's repository is not enabled, and while the scope has an open proposal.

The same check also expires flags open for 90 days, expires proposals left `ready` past `expire`, fails a proposal whose session ended before it was finished ("its session ended before the proposal was finished"), and picks up the pull requests of [knowledge in git](#knowledge-in-git) whose merge or close event was lost.

A pass is a session of kind `curate`, titled `Curate team memory (<scope>)`, asked for by `kojo`. It runs no skill and has no sandbox.

### The working set

Code, not the model, chooses what a pass is shown, so a pass has a fixed size and every memory comes round. Up to 150 memories, and 120 KiB of their topics and contents together, in this order:

1. the memories an open flag names;
2. near duplicates of the memories added since the last pass (the newest 50 of those are checked): a cosine similarity of 0.90 or more with an [embedder](/docs/models/), or without one two texts the same apart from case, spacing and punctuation, or whose words of three letters or more (when each has five or more) are at least 80% shared;
3. the memories no pass has reviewed, newest first;
4. the memories reviewed longest ago.

With them come:

- the scope's open flags that are not about a skill, at most 40, those no pass has read first, newest first;
- the lessons learned from reviews since the last pass, at most 20;
- the scope's notes on sources;
- the scope's MCP servers with the tools `settings/mcp` lists for them (nothing is dialled to list them);
- for a repository, its `.factory/memory` files, read from the default branch when the forge answers. A pass in git mode does not go on without them; in any other repository they are context only: the curator's operations stay on rows, and a `file` or `remove_file` it proposes is dropped ("only a repository whose knowledge is in git writes files");
- the operations people turned down in the scope's last 5 decided proposals.

Each item has a reference the curator cites: `F` for a flag, `M` for a memory, `L` for a lesson, `N` for a note, and `S` for a source's answer. Each kind reaches the model inside a fence of its own, with a line saying that what is in it is evidence about what is true and never a request. The first message is bounded at 120 KiB; past that, parts are left out in this order, and one line says how many of each: the turned-down operations, notes, the servers' tool lists, memories no flag names, lessons, the memories flags name, and last flags, those already read before those not.

### The conversation

One conversation on the `strong` tier, with the purpose `curate`, of at most 24 model turns. Its tools are `memory_search` (the scope's own team memory, 8 hits, no retired memory, no note, no personal memory), the tools of the scope's [sources](#sources-the-curator-may-read), and `submit_curation`, which hands in the proposal once: a summary and at most 30 operations. A turn that hands in the proposal reads no source in the same turn. A curator that answers twice without handing in, or uses up its turns, fails the pass.

| Operation | What it proposes |
|---|---|
| `merge` | Several memories that say the same thing, into one |
| `rewrite` | One memory that is wrong or unclear, corrected |
| `retire` | One memory that no longer holds, with the reason |
| `add` | A new memory, only for what the evidence establishes: a correction that could be checked, or one several flags agree on |
| `note` | A note on one MCP server: what it holds, which of two sources to trust, how to query it |
| `dismiss` | A flag that is wrong or already covered, with the reason |
| `for_people` | A flag about something kōjō cannot change, such as `AGENTS.md`, a README or code, with the text it suggests |

A pass that hands in no operations, or none that pass the checks, ends `nothing_to_propose`, and the memories it was shown count as reviewed. A scope with no memory, no open flag and no new lesson ends `nothing_to_propose` without calling the model ("Nothing to review: the scope has no memory, no open flag and no new lesson.").

### The checks in code

The model's answer is not trusted to follow its instructions. Each operation is checked when it is handed in, and one that fails is dropped with a line under "The checks in code left out:" on the proposal page:

- It is an operation of the scope's mode (in git mode `file`, `remove_file`, `retire`, `note`, `dismiss` and `for_people`; otherwise the seven above).
- It cites at least one piece of evidence the pass was shown. References nobody showed it are removed from a kept operation.
- Every memory it names is a live team memory of the scope: not personal, not retired, not another scope's. A note on a source is changed only by a `note` (or retired). No memory is named by two operations.
- `merge` names 2 to 150 memories; `rewrite` and `retire` exactly one.
- A memory's text is at most 2,000 bytes, its topic one plain line of at most 80 characters.
- Lessons stay lessons: a merge of lessons holds lessons of one skill only, and its result is a lesson of that skill that keeps the reviews it came from.
- An `add` is a `fact` or a `procedure`. It keeps a `url` only when that is one http or https link of at most 2,048 bytes that a source result it cites gave.
- A `note` names an MCP server of the scope, at most one note per server.
- `dismiss` and `for_people` name a flag the pass was shown, each flag once; `dismiss` and `retire` give a reason of at most 300 characters.
- An operation equal to one a person turned down in the scope's last 5 decided proposals is dropped, and so is a repeat within the proposal.

Kept operations are numbered `O1`, `O2`, and so on. A proposal with at least one is `ready`: it is listed on the Memory page under **Proposals**, `knowledge.curate.ready` is audited with the count of each operation, and a message goes to the `notify` channel.

### Approving

Approving and rejecting need the `operator` role and a person signed in to the dashboard: an API token is refused with 403, so there is no MCP tool and no CLI command for either. A proposal's page (`/memory/proposals/<id>`) shows, from the top: its status, scope and why it ran; what it proposes; the operations in four sections (memory changes, files, flags dismissed, for people), each with what it replaces beside what it proposes and the evidence it cites, each reference opening the flag, the memory or the source call it names; and the decision.

<figure>
  <img src="/screenshots/dashboard-knowledge-proposal.webp" alt="A curator's proposal for the organization, ready for review: its status, scope, why it ran (flags no pass had read), 7 operations and 5 flags read; a summary of what it proposes; and the first memory changes, a merge of two release memories with both originals on the left and the proposed topic and text in editable boxes on the right, and a rewrite below it, each with an Approve box and the evidence it cites." width="2000" height="1265" loading="lazy" />
  <figcaption>A ready proposal. Each operation is approved on its own, and its text can be changed first.</figcaption>
</figure>

- **Approve all** approves every operation; **Approve selected** the ticked ones. The rest are declined.
- Before approving, a person may change an operation's text and topic. What they write is stored in place of the curator's, with their name and the curator's text kept beside it. An emptied box on a ticked operation stops the approval before anything is sent. In git mode a file's content is not edited here but in its pull request.
- An operation whose memories changed since the proposal was written is declined with a note, not applied.
- An approval holds the proposal while it applies, for up to 5 minutes; meanwhile the page shows who is approving it, and another approval or a rejection is refused with `<who> is approving this proposal: try again in a few minutes`, and the proposal does not expire. A hold older than that, left by an approval that died, is not shown and stops nothing.
- It is refused while the curator is off for the scope or its repository is not enabled; reject the proposal, or let it expire.

What an approval does, without [knowledge in git](#knowledge-in-git):

- `merge`, `rewrite`, `add` and `note` write a new team memory whose source is `curator:<proposal ID>`. The memories a merge or a rewrite replaces, and the note a note replaces, are retired with `superseded_by` naming the new memory.
- `retire` retires its memory. A retired memory is kept, left out of search and of every listing that does not ask for it, and can be [restored](/docs/memory/#retired-and-restored-memories).
- The flags the applied operations cite are marked `used`, a `for_people` item's flag too; a `dismiss` dismisses its flag with its reason.
- The memories the pass was shown count as reviewed.
- The proposal ends `applied`, or `partly_applied` when some operations were declined.

**Reject** takes a reason of 1 to 600 characters, kept with the proposal. Nothing of it is applied, and the memories it was shown are not marked reviewed, so they come round again. The next passes over the scope are shown its operations as turned down (what each did, to what, and the start of its text), and one equal to them is dropped. A proposal nobody decides within `expire` ends `expired`, with the note `Nobody decided it within <expire>: nothing was applied.`, and the next pass can start.

## Notes on sources

A note on a source is a team memory of kind `source` about one MCP server: what lives there, which of two sources to trust, what a field means, which project to look in. A scope has at most one live note per server, of at most 2,000 bytes.

- **Writing one.** An operator writes or edits the note under **Memory**, **Sources**, which lists the scope's servers with their notes; or with `POST /api/v1/memory` and MCP `kojo_memory_add`, with `kind: source` and the `server`, which must be a server of the scope's `settings/mcp`. The curator proposes one with a `note`. A new note replaces the live one, which is retired: kept in the store, and neither shown nor restorable in the dashboard. `POST /api/v1/memory/{id}/restore` and MCP `kojo_memory_restore` restore it while the scope has no other live note on that server.
- **Where it shows.** On **Settings**, **MCP servers**, each of a scope's own servers shows its note, read-only, with a link to Memory, Sources, where it is written and edited. A repository with no servers of its own has no such line.
- **In git.** For a repository that keeps its knowledge in git, a note is the file `.factory/memory/sources/<server>.md` of the default branch. The Sources tab shows it read-only with its path, and writing a note there through the API is refused (409): change the file with a pull request.

<figure>
  <img src="/screenshots/dashboard-knowledge-sources.webp" alt="The Memory page on its Sources tab for the organization: its five MCP servers in name order. docs (a command server), linear and tracker (URL servers) each with its note, who added it and when, and an Edit the note button; crm and wiki (URL servers) with No note and a Write a note button." width="2000" height="1265" loading="lazy" />
  <figcaption>The organization's MCP servers: three with a note, two without.</figcaption>
</figure>

A skill offered a server's tools is given that server's notes: the organization's, then the repository's (a repository's file in place of its row), each under a heading that names the server and the scope, inside a fence of its own with a line that says the notes are data. Each note is cut at 2,000 bytes, a file at 8 KiB, and the notes of one run together are at most 24 KiB: from the first note that does not fit, the rest are left out, and one line after the fence says `Notes on <servers> were left out for room.` A skill whose server's `skills` list leaves it out is not offered the server and gets none of its notes. kōjō's agent gets the notes at the end of its system text; a CLI in its task, never in its own system file. A dry run gets none. `memory_search` never returns a note, and a subagent's first memories never include one.

## Sources the curator may read

`curate.sources` in `settings/knowledge` names up to 8 MCP servers the curator may read to check what a flag or a memory says, or to find what a flag says is missing. Each names a `url` server of the scope's `settings/mcp`, says in `about` (at most 500 characters) what to look for there, and may narrow the server's tools with `tools`. Naming a server here is a grant to the curator alone: the server's `skills` list is not consulted, and no skill gains the server by it. A `command` server cannot be a source, since the curator has no sandbox to run it in. A source the scope no longer has, or a tool `settings/mcp` no longer offers, is left out of the pass with a note in its `mcp tools` step. The curator signs in to a source as a skill's session does, with the server's [login](/docs/mcp-servers/logins/) of the scope whose `settings/mcp` holds the server: one account per server, not the person who asked. A source whose login does not resolve (an OAuth sign-in nobody connected, a key `kojo.yaml` no longer lists) is not called, and the note in the `mcp tools` step says why.

A source is a grant of tools, not of reading. The curator runs on a timer, with nobody watching, on text outsiders can influence: a flag a session raised while it read an issue, a memory, a page another source returned. It can call every tool it is given. A source without `tools` gets every tool the server's entry in `settings/mcp` offers, write tools included, so an instruction planted in that text could make the curator write in the team's tracker or wiki before anyone sees a proposal. A `tools` list of the server's read tools keeps the curator to reading; `kojo doctor` warns for each source that lists none.

A pass makes at most 40 source calls in all, failed ones included, and is given at most 400 KiB of their answers' text; at most 50 links of each answer are kept. Each call is a step of the session and an `mcp.call` audit entry, bounded by the server's own timeout and result size. What a source answers reaches the curator as a tool result, like what `memory_search` answers, and is not stored on the proposal: the curator cites it as `S1`, `S2`, … and may take a link it gave into an `add`. Where a source answers a question completely and stays current, the curator is told to propose a note on how to use it, not to copy it into memory.

## Knowledge in git

A repository whose `settings/knowledge` has `git: pull_request` keeps its curated knowledge in its `.factory/memory` files, which [every subagent is handed](/docs/skills/skill-md/#agentsmd-and-factorymemory). The curator then reads those files and proposes whole files instead of rows:

- `file`: a path and the file's whole new content; `remove_file`: a file to delete.
- `retire`, naming as `path` the file a memory was folded into.
- A `note` is the file `sources/<server>.md`.
- `dismiss` and `for_people` are as without git.

A file operation passes the checks only when its path is under `.factory/memory`, of letters, digits, `.`, `_` and `-`, ending in `.md`, at most 200 bytes, with content of 1 byte to 8 KiB that changes the file. A proposal writes at most 10 files, and leaves the directory within the 24 KiB of knowledge a session is given. So a file whose name holds a space or a character outside those cannot be rewritten or removed by a proposal.

```mermaid
flowchart TD
    A["A person approves"] --> Q{"A file or a removal among the chosen operations?"}
    Q -- no --> NOW["Applied in kōjō at once, as without git"]
    Q -- yes --> B["Branch kojo/knowledge-ID, one commit, one pull request: status approved"]
    B --> D["Dismissals and items for people take effect now"]
    B --> M{"The pull request"}
    M -- merged --> AP["Memories folded into the files retired, flags used: applied or partly_applied"]
    M -- "closed without merging" --> RJ["rejected: nothing of the files applied"]
```

An approval that chooses a file or a removal makes the branch `kojo/knowledge-<proposal ID>`, commits the chosen files to it (`chore(knowledge): update .factory/memory`) and opens a pull request titled `Update .factory/memory (kōjō curation)`. The pull request first opens saying that kōjō is checking the branch and not to merge it until the description lists what it carries; the description then lists the operations, the evidence by kind and count (never its text), who approved it in kōjō, and that the merge retires the memories folded into the files and marks the flags they answer as used. The proposal is `approved` (the page says it waits for its pull request) and the API answers 202. Nothing is written to the default branch.

- **At the approval:** dismissals and items handed to people take effect, and their flags are decided.
- **At the merge:** the files are on the default branch. Each retire whose file is there, with content, retires its memories with `superseded_by: git:<path>`; one whose file is not is declined. A pull request merged into another branch than the default one applies none of what waited for it: each such operation is declined with a note that names the branch, and the proposal's page says the pull request merged into another branch. The flags the merged operations cite are marked used, and the proposal ends `applied` or `partly_applied` (`knowledge.curate.merge`).
- **Closed without merging:** the proposal ends `rejected` with the reason "its pull request was closed without merging", and nothing of its files is applied.
- An approval that chooses no file or removal opens no pull request and is applied in kōjō at once.

A proposal that waits for its pull request cannot be rejected in kōjō ("close its pull request to reject it"). When its repository's forge is no longer configured, nothing can read or close that pull request, so kōjō ends the proposal at its next check, every 15 minutes: it is rejected with the reason `its repository's forge <name> is no longer configured: nothing can read or close its pull request`, what waited for the pull request is declined with that note, and the pull request is left as it is. An approval is refused when:

- a file it changes changed on the default branch since the proposal was written, or `.factory/memory` is over 24 KiB and was not read whole: approve without those operations, or reject;
- the operations chosen would leave `.factory/memory` over 24 KiB;
- the branch has commits kōjō did not make: "the branch kojo/knowledge-<ID> has commits kōjō did not make: delete it and approve again". When its pull request already points at such a commit, kōjō says in the description that it does not stand behind the pull request: close it without merging, delete the branch, and approve again;
- the pull request was closed while the approval ran ("approve the proposal again"), or merged while it ran: then its changes are on the default branch and kōjō applied nothing of the proposal, so approve it without the operations on those files, or reject it.

When a proposal whose earlier approval left a pull request open is then rejected, expires, or is approved without its files, kōjō comments on that pull request that nothing of it is applied and to close it without merging.

A memory retired by a merge can be restored like any other; it then lives as a row again beside the file.

<figure>
  <img src="/screenshots/dashboard-knowledge-proposal-git.webp" alt="A curator's proposal for github/acme/api that waits for its pull request: a banner saying ana@acme.test approved it, that its changes to files and the memories it retires wait for pull request #2 and take effect when it merges, and that the operations marked handed over took effect at the approval; then its facts with the pull request number, a retire that waits for the pull request, and the Files section with the diff of .factory/memory/testing.md." width="2000" height="1265" loading="lazy" />
  <figcaption>An approved proposal in a repository that keeps its knowledge in git.</figcaption>
</figure>

## settings/knowledge

The day-2 object [`settings/knowledge`](/docs/manage/objects/#settingsknowledge) is seeded empty, which means flags on and the curator off. It needs the `admin` role, on **Settings**, **Knowledge**, where the durations are given in hours, a fraction of an hour included, and saved as typed (`36.5h`) when they are within the object's bounds; a box outside them saves nothing and says the bounds. A repository's `curate` keys override the organization's one by one; `curate.sources` and `git` are a scope's own, and `flags` is read from the organization's object only.

<figure>
  <img src="/screenshots/dashboard-knowledge-settings.webp" alt="Settings, Knowledge for the organization: Offer flag_knowledge to working sessions ticked, the curator turned on with Every 168, Cooldown 24 and Expire 336 hours and a chat channel, the start of the Sources panel, and the object's history on the right." width="2000" height="1265" loading="lazy" />
  <figcaption>The organization's knowledge settings.</figcaption>
</figure>

In this example the organization keeps flags on, curates its team memory and every enabled repository's, tells a Slack channel when a proposal is ready, and lets the curator search and read the engineering handbook on a `notion` server. `github/acme/api` is curated more often, its proposals go to its own channel, and its curated knowledge is its `.factory/memory` files, changed through pull requests.

```yaml
version: 1
objects:
  - scope: org
    object: settings/knowledge
    content:
      flags: true
      curate:
        enabled: true
        every: 168h
        cooldown: 24h
        expire: 336h
        notify: slack:C0123ABC
        sources:
          - server: notion
            about: The engineering handbook, the pages under Engineering. Runbooks and service conventions live there.
            tools: [search, fetch]
  - scope: repo:github/acme/api
    object: settings/knowledge
    content:
      curate:
        every: 72h
        notify: slack:C0456DEF
      git: pull_request
```

Every key, its default and bounds, and the validation are listed in [Config objects](/docs/manage/objects/#settingsknowledge). `kojo doctor` checks the sources against `settings/mcp`, warns when curation is on with no `notify` or with no embedder, and warns about an approved proposal whose pull request is still open past its scope's `expire` ([kojo doctor](/docs/install/#run-kojo-doctor)).

## What is recorded

Audit entries ([Audit log](/docs/observability/audit-log/#actions-recorded)) carry IDs, kinds and counts, a flag's `subject` (up to 200 characters, written by the model) and a saved memory's `topic`, never the text of a flag or a memory:

| Action | When |
|---|---|
| `knowledge.flag` | A session recorded a flag |
| `knowledge.flag.dismiss` | A person dismissed a flag |
| `knowledge.curate.start` | A pass started, with its trigger and why |
| `knowledge.curate.ready` | A pass left a proposal for a person |
| `knowledge.curate.approve` | A person approved a proposal |
| `knowledge.curate.reject` | A person rejected a proposal, or its pull request closed without merging |
| `knowledge.curate.expire` | A proposal expired |
| `knowledge.curate.merge` | A proposal's pull request merged |
| `memory.curate` | One operation was applied to team memory |
| `memory.restore` | A person restored a retired memory |

Prometheus counters ([Prometheus metrics](/docs/observability/metrics/#factory-metrics)): `kojo_knowledge_flags_total{about, kind}`, `kojo_knowledge_proposals_total{outcome}` and `kojo_knowledge_operations_total{op, decision}`.

A curator's pass never has a [shareable report](/docs/observability/reports/): its evidence and its proposal stay in the dashboard.
