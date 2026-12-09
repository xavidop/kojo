---
layout: ../../layouts/DocsLayout.astro
title: External MCP servers
description: "Give a skill's subagent the tools of MCP servers kōjō does not ship: remote servers kōjō connects to and local servers that run in the sandbox. Configuration, credentials, which skills and tools, trust, limits, and how calls are recorded."
---

# External MCP servers

kōjō serves MCP itself ([Manage with MCP](/docs/manage/mcp/)), and a skill's subagent can also call the tools of MCP servers that kōjō does not ship: Linear, Sentry, Notion, an internal API. An admin declares the servers once in the `settings/mcp` object. A server that lists skills goes to those skills and no other; a server that lists none goes to the skills whose own front matter names it. The tools are offered to kōjō's own agent and to a [coding-agent CLI](/docs/agents/) running the skill, so a skill has the same tools on every engine.

<figure class="art">
  <img class="only-light" src="/illustrations/mcp-servers-light.webp" alt="A workshop switchboard with a row of sockets stands by a work table. Cables run from it to four separate outbuildings, passing one checkpoint gate on the way. One cable is plugged in, and its plug is orange." width="1584" height="672" />
  <img class="only-dark" src="/illustrations/mcp-servers-dark.webp" alt="A workshop switchboard with a row of sockets stands by a work table. Cables run from it to four separate outbuildings, passing one checkpoint gate on the way. One cable is plugged in, and its plug is orange." width="1584" height="672" />
  <figcaption>Every call goes through one checkpoint: kōjō's own code, which lists, gates, records and bounds it.</figcaption>
</figure>

kōjō is the only MCP client. A CLI does not connect to a server itself: it gets the tools through the `kojo` server in its configuration (the [bridge](/docs/agents/#the-bridge)), and kōjō makes the call. That is what keeps the server's credential out of the CLI's hands.

## Declare a server

A server is either remote (`url`) or local (`command`). Credentials are named in `kojo.yaml` and referred to by name.

```yaml
# kojo.yaml
credentials:
  linear:
    value: ${LINEAR_API_KEY}
    hosts: [mcp.example.com]
  github-pat:
    value: ${GITHUB_PAT}
    hosts: [api.github.com]
mcp:
  private_hosts: []        # hosts a url server may resolve to a private address for
```

```yaml
# settings/mcp
version: 1
objects:
  - scope: org
    object: settings/mcp
    content:
      servers:
        linear:
          url: https://mcp.example.com/mcp
          credential: linear
          tools: [list_issues, get_issue, create_issue]
          skills: [triage, fix-bug]
        github-tools:
          command: [npx, -y, "@acme/github-mcp@1.4.2"]
          env:
            GITHUB_TOKEN: {credential: github-pat, hosts: [api.github.com]}
          egress: [api.github.com, registry.npmjs.org]
          tools: ["*"]
```

The keys are in [`settings/mcp`](/docs/manage/objects/#settingsmcp). A server's name is 1 to 20 lowercase letters, digits and dashes; `kojo` is reserved, because it is the name of kōjō's own server in a CLI's configuration. A repository's object adds servers to the org's, and a server with the same name replaces the org's.

Which skills may use a server depends on whether the server has a `skills` list:

- **With a `skills` list**, the server goes to the skills the list names, or to every skill when it is `["*"]`, and to no other.
- **Without one**, the server goes to the skills whose `SKILL.md` front matter names it, with `mcp: [linear]` ([SKILL.md](/docs/skills/skill-md/)).

**`skills` is a limit.** A server with `skills: [triage]` is offered to `triage` only. A skill that names the server in its own front matter without being on the list does not get it: none of the server's tools is offered, a call made anyway is refused, the server is never contacted, a local server is never started and brings no credential or host into the sandbox (with one exception on `sbx`, whose credential routes are fixed when a sandbox is created, for every skill the session may run on that image: when another of those skills is given the server, a refused skill whose own kit allows one of the credential's hosts has the credential set on its requests there), and the subagent's `mcp tools` step says `linear: not available: its skills list in settings/mcp does not name <skill>`. [`kojo doctor`](/docs/security/#what-kojo-doctor-checks) warns about each such skill and server (`mcp <server> skill <skill>`), since the skill otherwise just runs without the tools: add the skill to the list, or take the server out of the skill's `mcp`.

**A list in the org's object does not cover a repository's `.factory` skills.** A skill in a repository's `.factory/skills/` is written by whoever can change that repository's default branch, and it can have any name: a repository's skill is taken before the org's skill of the same name ([how skills are resolved](/docs/skills/#resolution-order)). So a name on the list of a server in the org's `settings/mcp` gives the server to the skill of that name that was written in kōjō (in the dashboard, for the org or for a repository), that comes from the org's skills repository, or that is built in, and not to a `.factory` skill of that name. The `.factory` skill is refused the server like any skill the list leaves out, and its `mcp tools` step says `linear: not available: its skills list in the organization's settings/mcp does not cover a skill from the repository's .factory`. Whoever can change a `SKILL.md` there therefore cannot give a skill a server an admin kept to named skills, neither by naming the server nor by naming the skill after one on the list. That includes sessions on the org's skills repository itself, where its skills are that repository's `.factory` skills.

To give a repository's `.factory` skill a server, an admin writes an entry for the server in that repository's own `settings/mcp` with the skill on its `skills` list. A repository's entry replaces the org's entry of the same name whole, and its list covers the repository's skills by name, `.factory` ones included:

```yaml
# settings/mcp of one repository
version: 1
objects:
  - scope: repo:github/acme/api
    object: settings/mcp
    content:
      servers:
        linear:
          url: https://mcp.example.com/mcp
          credential: linear
          tools: [get_issue]
          skills: [release-notes]
```

Two kinds of entry are open to a `.factory` skill without that: a server whose list is `["*"]`, which every skill gets, and a server without a `skills` list, which every skill that names it in `mcp:` gets, with the server's credential behind its tools. Give a server a list of names unless that is what you want. For a server that signs in with an admin's OAuth login, that credential is the admin's account at the provider, and `kojo doctor` warns about such a server without a list, or with `"*"` in it (`mcp <server> skills`, and `mcp <server> skills <repo>` for an enabled repository's own entry that differs from the org's). A session sees the org's servers and those of its own repository, so a server defined in one repository's `settings/mcp` object is also out of reach of every other repository's skills.

`tools` is required: it lists the tool names offered, or `"*"`. Nothing outside it is offered or callable. kōjō does not read a tool's `readOnlyHint` or other annotations to decide anything; the dashboard shows them so an admin can choose.

Tools are offered as `<server>__<tool>` (`linear__get_issue`). A name over 64 characters, or with anything but letters, digits, `_` and `-`, is left out, and the subagent's `mcp tools` step says so. A tool that was left out cannot be called: a call that names it is refused.

## Remote servers

A `url` server uses Streamable HTTP. kōjō connects from its own process, so the server's login is used there and never enters a sandbox. The entry chooses one login, and may add a client certificate beside it:

| Login | In the entry | Where the secret is |
|---|---|---|
| A header (default `Authorization: Bearer <value>`) | `credential` | `kojo.yaml` |
| Basic auth | `credential` | `kojo.yaml` |
| A key in the query string | `credential` | `kojo.yaml` |
| An AWS, Google or Azure identity | `credential` | kōjō's own cloud identity |
| An OAuth sign-in, which an admin connects in Settings › MCP | `oauth: {}` | Postgres, sealed under `secrets.key` |
| OAuth client credentials | `oauth: {grant: client_credentials, client: <name>}` | `kojo.yaml`; the token in kōjō's memory |
| A client certificate, beside any of these | `client_cert` | the files `kojo.yaml` names |

[Logins for MCP servers](/docs/mcp-servers/logins/) describes each, with an example, and what to do when one stops working. The server's host (`host:port` for a port other than 443 and 80) must be on the `hosts` of each credential the entry names, which every type but a `header` credential requires; otherwise the server is not dialed. A local server's `env` credential is checked the same way against the hosts it names. A server's `url` is written in ASCII, an internationalized name in its `xn--` form: a host with any other character or a percent-escape is refused, and nothing is sent to it. See [Named credentials](/docs/security/#named-credentials).

- **https.** `http://` is accepted only in dev mode, and dev mode also lets a server resolve to a private address (except the always-refused ones below).
- **Private addresses.** An address that is not public is refused unless its host is in `kojo.yaml`'s `mcp.private_hosts` (names only, no port). kōjō's network guard, shared with kojo-proxy, always refuses link-local and metadata addresses, whatever `private_hosts` or `allow_private` say.
- **No proxy.** kōjō dials the server itself: `HTTPS_PROXY` and the other proxy variables of kōjō's environment are not used, because the guard checks the address kōjō connects to, and through a proxy that would be the proxy's. A kōjō that reaches the internet only through such a proxy cannot use `url` servers.
- **Redirects.** A redirect is followed only to the same scheme, host and port. Another redirect is an error, and the login is sent only on requests to the configured address. Configure the server at its final address.
- **Connection.** Connected when the run first lists or calls the server's tools, and kept until the subagent's run ends.

## Local servers

A `command` server runs inside the session's sandbox, because its code is not kōjō's.

- **Where.** In `$HOME/.kojo/mcp/<server>/`, not the workspace, so the repository's files do not shape it and what it writes is not part of the change. A command relative to the workspace (`./srv`) does not resolve.
- **Transport.** The FIFO pattern of the bridge, reversed: a long `Exec` runs the command with its stdout streaming to kōjō, and requests are short `Exec` writes.
- **When.** It starts when the run first lists its tools, and stops when the attempt ends, before the goal critic's checks run the repository's code in the sandbox; its `egress` hosts and credentials leave the policy then. If the critic sends the work back, it starts again at the next call.
- **Environment.** `env` values are strings, or `{credential: <name>, hosts: [<host>, …]}`, which the sandbox sees as a placeholder. `hosts` is required and each must be in the server's `egress`: kojo-proxy sets the credential's header on those hosts only. A server whose secret is not an HTTP header (a database password) has to run outside the sandbox, as a `url` server.
- **Egress.** `egress` is added to the run's policy while the server runs.
- **No sandbox, no local server.** A skill whose kit needs no sandbox cannot use one; its tools are missing and the step says why.
- **Forks.** A server whose `env` names a credential does not start in a session on a fork's pull request, or one whose pull request cannot be read: the fork's code runs in the same sandbox and could use the credential while the server runs. Its tools are left out, and the `mcp tools` step and the audit log (`mcp.skip`, reason `fork`) say why.

## Trust

- An untrusted request gets no MCP tools.
- Alert and red-CI sessions do get them. Their text comes from outside: list tools with care in a repository that maps alerts.
- What a server says about its tools reaches the model inside a fence that marks it as data, and a tool's argument schema keeps only its structure (types, properties, required, items, bounds, single-word enums). A tool's name, its properties' names and its enum values are the server's own words and reach the model outside that fence, as the schema: each is one word of at most 64 characters (letters, digits, `_`, `-`, in a property's name also `.`, in an enum value also `.`, `:` and `/`), and anything else is left out. A model's arguments are passed to the server as JSON, never as shell syntax. A tool's result reaches the model as a tool result, so as data.
- The plan-first planner gets no MCP tools: its tools are read-only, and MCP tools carry no marking kōjō trusts.
- A skill's own `exec` can, while a local server runs, use the server's credential on its hosts: the placeholder works for any process in the sandbox.

## Calls

A call is a `tool` step named `<server>__<tool>` with its input and output clipped to 4096 bytes, an `mcp.call` audit entry (server, tool, skill and outcome, no arguments) and a count in `kojo_mcp_calls_total{server, outcome}`. The outcomes are `ok`, `tool_error` (the tool reported a failure), `failed` (no answer), `refused` (the tool is not listed for the server, or is not one the run was offered) and `dry_run`. A call is bounded by the server's `timeout` (default 60 seconds, at most 10 minutes) and `max_result_bytes` (default 64 KiB, at most 1 MiB). The arguments are checked to be one JSON object and sent to the server as the model wrote them. An answer of a `url` server over 16 MiB fails the call, as a line of a local server over 16 MiB ends its connection, and a tool listing over 4 MiB in all fails (its pages past the hundredth are not read). When a connection has closed, kōjō dials again and repeats the call, so a tool that is not idempotent can run twice. Before an answer or an error of a server is recorded or reaches the model, kōjō replaces the value of each credential the server names (a `url` server's `credential`, a local server's `env` credentials) with `[redacted]`, in case the server or a host it called sent it back. It does so before it cuts an answer to `max_result_bytes`, so the cut never leaves the first part of a value. That is why `kojo.yaml` is refused with a credential whose `value` is shorter than 8 bytes: a value that short cannot be kept out of a text without taking ordinary words with it.

A dry run (an eval, a skill test, an eval from history) never reaches a real server. An eval case can give canned answers in its `case.yaml`: `mcp: {linear: {get_issue: {text: "…"}}}`. Any other call answers "not available in a dry run".

## Notes on sources

A tool list says what a server can do, not what lives behind it: which Linear team holds the bugs, which of two wikis is current, which field holds the priority. The team writes that down as a note on the server, one per server and scope, of at most 2,000 bytes, under **Memory**, **Sources** in the dashboard (or `POST /api/v1/memory` and MCP `kojo_memory_add` with `kind: source`). A skill offered a server's tools is given the organization's note on it, then the repository's, inside a fence of its own with a line that says the notes are data; kōjō's agent at the end of its system text, a coding-agent CLI in its task. A skill whose server's `skills` list leaves it out gets neither the tools nor the notes. A repository that keeps its knowledge in git keeps its notes as `.factory/memory/sources/<server>.md`. Bounds, and how a curator proposes notes, are in [Knowledge kept current](/docs/knowledge/#notes-on-sources).

## Sources the curator reads

`curate.sources` in [`settings/knowledge`](/docs/knowledge/#sources-the-curator-may-read) names `url` servers of this object that the [curator](/docs/knowledge/#the-curator) may call to check what a flag or a memory says, with the tools it may use. Naming a server there is a grant to the curator alone: the server's `skills` list is not consulted, and no skill gains the server by it. The curator signs in to a source with the server's [login](/docs/mcp-servers/logins/), as a session does; a source whose login does not resolve is not called. Each of the curator's calls is a step and an `mcp.call` audit entry, like a skill's, and a pass makes at most 40.

## Look at them

<figure>
  <img src="/screenshots/dashboard-settings-mcp.webp" alt="Settings, MCP servers: the tracker server with its note on this source, which says tracker is the support team's queue and to trust Linear when the two differ, and a line saying to edit it under Memory, Sources, then its URL, the Login select set to OAuth sign-in, the Client and Client ID fields, a client certificate select, and a state line saying connected as kojo-bot, by ana@acme.test, with the buttons Connect again and Disconnect, above a checklist of the tools the server offers and the skills that may use it, and the object's history on the right." width="2000" height="1265" loading="lazy" />
  <figcaption>Settings, MCP servers: a server that signs in with OAuth, connected, with its note.</figcaption>
</figure>

Settings, MCP servers edits `settings/mcp`. Each of the scope's own servers shows the team's note on it, read-only, with a link to Memory, Sources, where it is written and edited. Each `url` server has a Login select (None, A credential, OAuth sign-in, OAuth client credentials) and a client certificate; a server that signs in with OAuth shows whether it is connected, with Connect and Disconnect ([Logins](/docs/mcp-servers/logins/#connect)). For a `url` server it lists the tools the server offers now with their read-only and destructive hints, so an admin picks from real names; for a `command` server it asks for names, since the server only runs in a sandbox. `kojo mcp servers` and `GET /api/v1/mcp/servers` give the same list, and `kojo mcp logins` and `GET /api/v1/mcp/logins` the logins (admin). `kojo doctor` checks each server (see [Security](/docs/security/#what-kojo-doctor-checks)).
