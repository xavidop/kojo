---
layout: ../../../layouts/DocsLayout.astro
title: Logins for MCP servers
description: "How kōjō signs in to a remote MCP server: a header, Basic auth, a key in the query string, a client certificate, an AWS, Google or Azure identity, an OAuth sign-in an admin connects, or OAuth client credentials. Where each secret lives, where it may be sent, and what to do when a login stops working."
---

# Logins for MCP servers

A remote (`url`) [MCP server](/docs/mcp-servers/) usually wants to know who is calling. kōjō dials every remote server from its own process, so the login is used there and is never handed to a sandbox, a coding-agent CLI or a model. A server can send a secret back, so what it answers (its tool list, a tool's result, an error) has each secret of its login taken out wherever it appears whole or query-escaped before a model, a CLI, a session's steps or the dashboard's tool list sees it; a secret sent back in another form, encoded or in part, is not recognised. The secrets stay in `kojo.yaml` and its environment, which also lists the hosts each may be sent to; the [`settings/mcp`](/docs/manage/objects/#settingsmcp) object only names them. The one exception is an OAuth sign-in: what it gives kōjō is kept in Postgres, sealed under `secrets.key`.

| Login | What each request to the server gets | In `settings/mcp` | In `kojo.yaml` | Needs `secrets.key` |
|---|---|---|---|---|
| [A header](#a-header) | The credential's value in one header, `Authorization: Bearer <value>` by default | `credential: <name>` | a credential of type `header` (the default) | No |
| [Basic auth](#basic-auth) | `Authorization: Basic` with the user name and password | `credential: <name>` | type `basic` | No |
| [A key in the query string](#a-key-in-the-query-string) | `<param>=<value>` in the query | `credential: <name>` | type `query` | No |
| [A client certificate](#a-client-certificate) | The certificate in the TLS handshake, beside any other login | `client_cert: <name>` | type `client_cert` | No |
| [AWS](#aws) | A Signature Version 4 in its headers | `credential: <name>` | type `aws` | No |
| [Google](#google) | `Authorization: Bearer` an ID token or an access token | `credential: <name>` | type `google` | No |
| [Azure](#azure) | `Authorization: Bearer` a Microsoft Entra ID token | `credential: <name>` | type `azure` | No |
| [OAuth sign-in](#oauth-sign-in) | `Authorization: Bearer` the access token an admin's sign-in gave | `oauth: {}`, then Connect | an `oauth_client` credential only for a client registered with a secret | Yes |
| [OAuth client credentials](#oauth-client-credentials) | `Authorization: Bearer` a token kōjō asks for with the client's secret | `oauth: {grant: client_credentials, client: <name>}` | type `oauth_client` | No |

A server has one login (`credential` and `oauth` exclude each other) and may have a client certificate beside it. A server with neither has no login. The login goes on requests to the server's own origin (scheme, host and port) and on no other request: a redirect is followed only to that origin, so configure each server at its final address.

<figure class="art">
  <img class="only-light" src="/illustrations/mcp-logins-light.webp" alt="A key cabinet stands open, its keys on hooks and one hook empty. Beside it a robot arm holds the missing key, which is orange, up to the keyhole of a closed server cabinet." width="1584" height="672" />
  <img class="only-dark" src="/illustrations/mcp-logins-dark.webp" alt="A key cabinet stands open, its keys on hooks and one hook empty. Beside it a robot arm holds the missing key, which is orange, up to the keyhole of a closed server cabinet." width="1584" height="672" />
  <figcaption>kōjō takes the key from the cabinet and turns it itself; the key does not go into a sandbox, a CLI or a model.</figcaption>
</figure>

## Where a credential may go

Every type of credential but `header` needs `hosts` in `kojo.yaml`: the only hosts what it gives may be sent to, written as egress entries (`mcp.example.com`, `*.example.com`, or either with `:port` for a port other than 443 and 80). A `header` credential without `hosts` goes to whatever host the day-2 objects name, and `kojo doctor` warns about it (`credential <name>`); see [Named credentials](/docs/security/#named-credentials).

- **The server's host** (with its port when that is not 443 or 80) must be on the `hosts` of each credential its entry names: `credential`, `client_cert`, and `oauth.client`. Otherwise nothing is looked up and nothing is sent: the session leaves the server out, `kojo doctor`'s `mcp <server>` line fails, and Connect answers `400`, each with the same words: `the credential <name> may not be sent to <host>: kojo.yaml lists the hosts it is for (credentials.<name>.hosts)`. An `oauth.client` is checked at every dial, before a stored login is read. kōjō reads `kojo.yaml` only when it starts, so narrowing the client's `hosts` takes effect on each kōjō server as it restarts: from then on its dials do not send the connected server's token, and its Connect sends no request, not even to discover the authorization server. Until then a server with the old file goes on as before. A login made with `client_id`, kōjō's metadata document or a dynamic registration names no credential, and no `hosts` apply to it.
- **An `oauth_client`'s secret** goes only to a token endpoint or a revocation endpoint whose host is on the credential's `token_hosts`, which that type requires. Its `hosts` are then the MCP servers whose tokens it may get. A token endpoint elsewhere is refused before the secret is sent: `the credential <name> may not be sent to <host>: kojo.yaml lists the token endpoints' hosts it is for (credentials.<name>.token_hosts)`.
- **Tokens.** An access token, from a sign-in or from client credentials, is sent to the server it was asked for (its own origin) and, for a sign-in's, to the revocation endpoint at a [Disconnect](#disconnect) or when the sign-in could not be stored. A sign-in's refresh token is sent to the token endpoint the sign-in used, and to the revocation endpoint in those two cases. Both endpoints are stored with the login and bound to it by its seal: a row whose endpoint was changed outside kōjō does not open, and nothing is sent from it.
- **A client certificate** goes to the server's own origin only; see [A client certificate](#a-client-certificate).
- **Addresses.** A server is reached over https, or over plain http in dev mode. For a server that signs in with OAuth or client credentials, the server, its authorization server and every endpoint kōjō takes from metadata are reached over https, or over plain http to a loopback host in dev mode. kōjō dials them itself, with no proxy from its environment, and refuses an address that is not public unless kōjō is in dev mode or the host is in `mcp.private_hosts`; link-local and metadata addresses are refused whatever that list says ([Remote servers](/docs/mcp-servers/#remote-servers)). An address written as an IP address is refused in more cases; see [Limits](#limits).

A credential's type also decides who may name it. A `url` server's `credential` may be a `header`, `basic`, `query`, `aws`, `google` or `azure` credential. A `client_cert` credential is named only as a server's `client_cert`, an `oauth_client` only as an `oauth` block's `client`. Kits, engines, plugins and a local server's `env` take `header` credentials, and all of them but engines take `basic` ones; the other types are for `url` servers alone.

## OAuth sign-in

Most hosted MCP servers sign people in with OAuth. An admin connects the server once in the dashboard, signing in at the provider in a browser, and every session that may use the server acts as that account from then on. kōjō uses the authorization code grant with PKCE (S256) and the `resource` parameter.

```yaml
# kojo.yaml
server:
  public_url: https://kojo.example.com
secrets:
  key: ${KOJO_SECRETS_KEY}
```

```yaml
# settings/mcp
servers:
  tracker:
    url: https://mcp.tracker.example.com/mcp
    oauth: {}
    tools: [search_issues, get_issue]
    skills: [triage]
```

Write the block as `oauth: {}` when it sets nothing: the `oauth` key being there is what makes the server sign in with OAuth, and `oauth:` with no value is an empty value, which leaves the server with no login. The block's keys are in [`settings/mcp`](/docs/manage/objects/#settingsmcp): `grant`, `client_id`, `client`, `scopes`, `issuer` and `registration`.

### The secrets key

`secrets.key` in `kojo.yaml` is the key kōjō seals what a sign-in gives it with: the access and refresh tokens, a dynamic registration's client secret, and the state a browser carries through a sign-in. It is at least 32 bytes (`openssl rand -hex 32`) and is a key of its own, not derived from `server.auth.session_secret`, so changing the session secret signs people out of the dashboard and leaves the servers connected. Without it kōjō starts, and no server that signs in with OAuth can be connected or used. Only the OAuth sign-in needs it; the other logins keep nothing. The Helm chart generates one and keeps it ([The secrets key](/docs/deploy/helm/#the-secrets-key)); with Docker Compose it is `KOJO_SECRETS_KEY` in the environment file ([Compose](/docs/deploy/compose/)).

Connect also needs `server.public_url` to be https (plain http is accepted in dev mode): the provider sends the browser back to `<server.public_url>/mcp/oauth/callback`.

### Connect

Save the server first, then press **Connect** on its row in Settings › MCP. Only a person signed in to the dashboard with the `admin` role can connect a server; an API token gets `403` ("only a person signed in to the dashboard can connect an MCP server; an API token cannot"), because the sign-in happens in a browser and comes back to the browser that started it.

```mermaid
sequenceDiagram
    participant A as Admin's browser
    participant K as kōjō, any server
    participant M as MCP server
    participant S as Authorization server
    A->>K: POST /api/v1/mcp/logins/connect with scope and server
    K->>M: initialize without a token
    M-->>K: 401 and its challenge
    K->>M: its protected resource metadata
    K->>S: authorization server metadata, a registration when needed
    K->>K: the attempt sealed into the login's row
    K-->>A: issuer, authorize_url, host, and the flow cookie
    Note over A: the dialog names the host the browser goes to
    A->>S: sign in, consent
    S-->>A: redirect to /mcp/oauth/callback with code, state and iss
    A->>K: the callback, with the flow cookie and the dashboard session
    K->>S: code, PKCE verifier and resource, for tokens
    K->>K: tokens sealed into the row, audit mcp.login
    K-->>A: back to Settings › MCP with the result
```

<figure>
  <img src="/screenshots/dashboard-settings-mcp-connect.webp" alt="Settings, MCP servers, with a dialog titled Connect crm over the form. It says the browser will go to a host to sign in, and that every session that may use this server will act as the account signed in with, so use a service account. Its buttons are Cancel and Continue to the host." width="2000" height="1265" loading="lazy" />
  <figcaption>Connect asks before the browser leaves: the dialog names the host the sign-in happens at.</figcaption>
</figure>

Before the browser leaves, the dialog names the host it will go to, and the authorization server when that is on another host. Sign in there only when it is the provider of the server you are connecting (see [Limits](#limits)).

The sign-in's state (the state value, the PKCE verifier, the scope and server, the address, the issuer, the client ID and a hash of who started it) travels in the `kojo_mcp_oauth` cookie, sealed with the secrets key, HttpOnly, SameSite=Lax, valid 10 minutes and cleared at the callback that brings its own state back, or comes after its 10 minutes (named `__Host-kojo_mcp_oauth` when `server.public_url` is https). A callback with another state, or for another admin, leaves it: another site's link to the callback, or an older Connect's callback in another tab, does not end the sign-in under way. The callback checks, in order, that the cookie opens and is within its 10 minutes, that the admin signed in to this browser is the one who pressed Connect, that the state is the cookie's, that the provider sent no error, that an `iss`, when sent, is the issuer's, and that a code came; then, holding the login's row, that the state is the newest attempt's and has not been used, and that `iss` came when the issuer's metadata says it sends one; then that the server's entry still names the address, issuer and client of the sign-in. Only then is the code exchanged, with the PKCE verifier and the resource. A login already in use is replaced only when the new tokens are written. The callback clears the cookie whatever the result and redirects to Settings › MCP with the result; the code and the state go no further.

<figure>
  <img src="/screenshots/dashboard-settings-mcp.webp" alt="Settings, MCP servers: the tracker server with its note on this source, which says tracker is the support team's queue and to trust Linear when the two differ, and a line saying to edit it under Memory, Sources, then its URL, the Login select set to OAuth sign-in, the Client and Client ID fields, a client certificate select, and a state line saying connected as kojo-bot, by ana@acme.test, with the buttons Connect again and Disconnect, above a checklist of the tools the server offers and the skills that may use it, and the object's history on the right." width="2000" height="1265" loading="lazy" />
  <figcaption>A server connected with OAuth: its state line, Connect again and Disconnect.</figcaption>
</figure>

### What kōjō is to the provider

kōjō signs in as a client of the provider's authorization server. Which client depends on the `oauth` block:

| The block names | kōjō signs in as | Kept as |
|---|---|---|
| `client: <name>` | A client registered by hand with a secret: an `oauth_client` credential of `kojo.yaml` (its `client_id`, its secret in `value`). The secret goes only to the `token_hosts`. | `client` |
| `client_id: <id>` | A public client registered by hand, with no secret | `manual` |
| neither, `registration: document` | kōjō's client ID metadata document: the client ID is the address `<server.public_url>/mcp/oauth/client.json`, which the authorization server fetches. It needs an https `server.public_url` and an authorization server whose metadata says it reads such documents. | `document` |
| neither, `registration: dynamic` | A client kōjō registers itself at the authorization server's registration endpoint (dynamic client registration), asking for a public client with the authorization code and refresh token grants. A secret the server gives anyway is sealed with the login. The registration is reused by the next sign-in to the same issuer with the same callback address. | `dynamic` |
| neither (`registration: auto`, the default) | The metadata document when the authorization server reads them and `server.public_url` is https, else dynamic registration | `document` or `dynamic` |

`client` and `client_id` exclude each other. To register kōjō by hand, give the provider the callback address `<server.public_url>/mcp/oauth/callback`. When the authorization server reads no metadata documents and has no registration endpoint, Connect says so and asks for a client registered by hand.

A login made with the metadata document keeps the client ID it was made with: the document's address under the `server.public_url` of that time. The document kōjō serves always names the current `server.public_url`'s address as its client ID and its callback, so once `server.public_url` changes, the login's client ID no longer leads to a document that names it, and the authorization server can refuse the login's next refresh. [Connect again](#connect-again) after changing `server.public_url`.

### The issuer

kōjō finds the authorization server from the MCP server: it sends an `initialize` without a token, reads the `401`'s challenge, then the protected resource metadata (the challenge's `resource_metadata`, else the well-known address at the server's path, else at its root). The issuer is the first authorization server that document names; without the document, the server's own origin. Then it reads that issuer's metadata.

A discovered issuer's authorization and token endpoints must be on the issuer's own host and port: kōjō sends a person or a secret elsewhere only to an issuer the entry names. A registration or revocation endpoint elsewhere is left out. Set `issuer` in the `oauth` block for a server that names no authorization server, or whose authorization server keeps its endpoints on another host; the endpoints may then be anywhere kōjō may reach.

The authorization server must offer PKCE with S256. An authorization endpoint whose own query names one of the parameters kōjō sets (`redirect_uri`, `state` and the others), or a request object, is refused.

### Scopes

`scopes` in the block are exactly the scopes kōjō asks for. Without them it asks for the scope the server's challenge names, else the `scopes_supported` of its resource metadata, and in those two cases it adds `offline_access` when the authorization server lists it, so the provider gives a refresh token. A scope is 1 to 128 printable ASCII characters, with no space, `"` or `\`.

When the server later answers `403` asking for more scope, that call fails and the login's last failure says `the server asked for more scope`, followed by the scope it named (left out when it holds one of the login's tokens or secrets). Nobody is asked while a session runs: add the scope to `scopes` and connect again.

### One account per server

Every session that may use the server acts as the account the admin signed in with, whoever asked for the session. Sign in with a service account made for kōjō, with the access the skills need, not with your own. A server in the org's `settings/mcp` has one login, used by every repository that inherits the entry; a server in a repository's own `settings/mcp` has its own login, connected from that repository's page.

### What the page shows

Settings › MCP shows a line under each server that signs in with OAuth or client credentials:

- `● Connected as <account> · by <admin>, <day>`. The account is read from the ID token the provider sent with the tokens, if it sent one (its email, else its `preferred_username`, `name` or `sub`). It is shown, never verified, and the ID token is not kept. On a repository's page a login inherited from the org says `Connected for the organisation`.
- `· until <day> <time>, then sign in again` after it, for a login without a refresh token.
- `▲ Sign-in expired <day>`, for a login that lost its grant or whose token ran out with nothing to renew it.
- `▲ Sealed under a key kojo.yaml no longer lists: connect again`, or `▲ No secrets key: set secrets.key in kojo.yaml`.
- `○ Not connected`, or on a repository's page, for a login it inherits from the org, `○ Not connected for the organisation`.
- `Last failure: …`, the login's last failure in kōjō's own words, never the provider's.
- `● Client credentials: kōjō asks for a token when it needs one`, for client credentials, which keep no login.

The buttons are **Connect** (**Connect again** once a login is stored) and **Disconnect**. Connect waits until the form's changes are saved. `kojo mcp logins`, the MCP tool `kojo_mcp_logins` and `GET /api/v1/mcp/logins` give the same states as `connected`, `not_connected`, `needs_login` and `no_key` (admin role); none of them shows a token or a secret.

### What a session does with it

A session reads the login when a skill first lists or calls the server's tools, after checking a `client` the entry names against its `hosts` (see [Where a credential may go](#where-a-credential-may-go)); nothing is discovered then. A session never waits for a person: a server whose login is missing, expired or refused is left out of that run, and the skill's `mcp tools` step says why, for example `tracker: not available: not connected: an admin connects it in Settings › MCP`.

```mermaid
flowchart TD
    A["A skill first lists or calls the server's tools"] --> K{"Does the oauth block name a client that kojo.yaml does not allow for the server's host?"}
    K -- "yes" --> X["The server is left out of the run; the mcp tools step says why"]
    K -- "no" --> B["Read the login's row"]
    B --> C{"Connected, made for the entry as it is now, sealed under a listed key?"}
    C -- "no" --> X
    C -- "yes" --> D{"With a refresh token: less than a minute (or half its lifetime) left on the access token? Without one: past its expiry?"}
    D -- "no" --> F["Send the request with the access token"]
    D -- "yes" --> E["Hold the row: take a newer token another server wrote, or else refresh at the stored token endpoint; a login with no refresh token is lost"]
    E -- "new token written" --> F
    E -- "refused or lost" --> Y["The dial or the call fails, with the reason"]
    F --> G{"401?"}
    G -- "no" --> H["The server's answer"]
    G -- "yes" --> R{"A refresh token kept?"}
    R -- "yes" --> I["Renew once, as above, and send the request once more"]
    R -- "no" --> J["Send the request once more only when the row holds another token, else the 401 is the answer"]
    I --> H
    J --> H
```

- **Refresh.** A token with less than a minute left, or less than half its lifetime when it lives under two minutes, is refreshed first, holding the login's row in Postgres for the refresh and the write, so several sessions and several kōjō servers refresh it once: whoever comes second takes the new token from the row. A token whose answer gave no expiry is used until the server answers `401`.
- **A `401`** renews the token once and sends the request again; that answer, a second `401` included, is the answer. A login without a refresh token has nothing to renew with: the request is sent once more only when the row holds another token than the one refused (a later Connect's), and otherwise the `401` is the answer.
- **A refresh that may pass** (no answer, a timeout, `5xx`, `408`, `429`) changes nothing and fails only that dial or call.
- **A lost grant.** When the provider refuses the refresh token with `invalid_grant`, or a login without a refresh token reaches its expiry, the login becomes `needs_login`, its tokens are dropped, and `mcp.login.lost` is audited by `kojo`. An admin connects the server again.
- **Another refusal** at refresh leaves the login connected and records `refresh failed: …` as its last failure, until a refresh succeeds.

Each refresh kōjō sends is counted in `kojo_mcp_login_refresh_total{server, outcome}`, with outcome `ok`, `failed` or `lost` ([Metrics](/docs/observability/metrics/)). A login without a refresh token that is found past its expiry is counted `lost` too, though nothing is sent.

### A sign-in without a refresh token

A provider that gives no refresh token gives a login that lasts as long as its access token. The page shows when that is (`until <day> <time>, then sign in again`). Once it has passed the page says `Sign-in expired`, and the next session or doctor check that reaches the server finds the login lost, marks it `needs_login` and audits `mcp.login.lost`. Ask the provider for a refresh token (`offline_access`, which kōjō asks for when it finds it listed, or the provider's own setting), or connect again when it expires.

### Connect again

**Connect again** runs the same sign-in. The login in use keeps working until the new sign-in's callback succeeds, and an attempt nobody finishes changes nothing. The tokens it replaces are not revoked: a provider may count the old and the new token as one grant. Connect again after a lost grant, after the entry's address, issuer or client changed, after `server.public_url` changed for a login made with kōjō's metadata document, after `secrets.key` changed without the old key in `previous_keys`, or to grant more scope.

### Disconnect

**Disconnect** (also `kojo mcp logout <server> --scope <scope>`, the MCP tool `kojo_mcp_login_remove` and `DELETE /api/v1/mcp/logins`, admin role, an API token included) deletes the stored login first, then revokes its tokens at the provider's revocation endpoint (RFC 7009): the refresh token, then the access token. Revocation is best effort, within 15 seconds, and is audited in `mcp.logout` with whether the tokens were revoked. A sign-in that was under way stores nothing when it comes back, unless a newer sign-in with the same client (not a dynamic registration, which goes with the login) began before its tokens came back: its login is then stored, and the newer one replaces it when that one finishes; the tokens it got are revoked the same way (audited `mcp.login.discard`), as are those of an older sign-in whose code came back after a newer one began.

Nothing is revoked when the provider's metadata named no revocation endpoint, when the endpoint does not answer, when the stored login does not open (no secrets key, or a key `kojo.yaml` no longer lists), or, for a client registered with a secret, when no `oauth_client` credential of `kojo.yaml` with the login's client ID lists the login's server in its `hosts` and the revocation endpoint's host in its `token_hosts`. The tokens then stay valid at the provider until they expire there. Sessions that start after the Disconnect get none of the server's tools. A session that dialled the server before keeps the access token it read for that dial and sends it until it is due for renewal or the server answers `401`; the renewal then finds no login and the call fails.

### Logins without a server

A stored login that no entry signs in with any more is kept, unused, until an admin removes it, so a rollback of `settings/mcp` needs no new sign-in. That happens when the server is removed from the object, when its `url` changes (a change of its query aside), when the `issuer` or the client it names changes, when it stops signing in with OAuth, or when its repository leaves `repos`. Settings › MCP lists them under **Logins without a server**, with the reason, and **Remove** disconnects one as Disconnect does. `kojo mcp logins` lists them too, and `kojo doctor` warns about each one (`mcp login <scope>/<server>`).

### Several kōjō servers

The logins are in Postgres, so any kōjō server can finish a sign-in another one started and every server uses the same login. All of them need the same `secrets.key`: a callback that reaches a server with another key cannot open the flow cookie and ends `expired`, and a login sealed under a key a server does not list is `no_key` there. Tokens from client credentials and cloud identities are kept in each server's memory.

### Rotating the key

`secrets.previous_keys` lists earlier keys that kōjō still opens what was sealed with. Each kōjō server seals every stored login again under the current key when it starts (a pass of at most 10 minutes; one that is cut short goes on at the next start). Rotate in this order:

1. Put the new key in `secrets.previous_keys` on every server and restart them all, so each can open what the new key will seal.
2. Make the new key `secrets.key` and put the old one in `previous_keys`, then restart every server. Each seals the stored logins again under the new key.
3. Restart every server once more after that rollout ends: a server still on the old key during the rollout may have sealed a login with it. Then run `kojo doctor`. Its `mcp logins` line warns while logins are still sealed under a previous key and is not printed once there are none. A login a restart leaves counted has a part that does not open under that key (a sign-in begun at another address than the server's now, or a column edited outside kōjō): Connect again or Disconnect replaces it.
4. Only then remove the old key from `previous_keys`.

When the count does not reach zero after every server restarted with the new key, read the servers' logs. A pass that stopped early (its 10 minutes ran out, or the database failed) says so, and the next start goes on. A part that does not open with the key it names is logged as `mcp login: a login's sealed part does not open, and is left under its key` (or `pending part`): that login cannot be used under any key, so connect the server again or remove the login, and it no longer counts. Removing the old key while the count is above zero leaves every login it counts unusable until it is connected again. The Helm chart's version of these steps is in [The secrets key](/docs/deploy/helm/#the-secrets-key).

The seal also binds each stored login to its scope, server and address, and to the issuer, client, registration and endpoints kept beside it in clear. A login copied onto another server's row, or a row whose clear columns were edited outside kōjō, does not open: a session or doctor that reaches the server says `not connected: an admin connects it in Settings › MCP`, and the server log says the login's sealed part does not open. The settings page reads the row without opening it, so it may still say Connected. Connect the server again. An entry whose `url` was edited after the sign-in no longer matches its login: the server shows Not connected, the old login is listed under [Logins without a server](#logins-without-a-server) with `the server's address changed`, and sessions leave the server out as not connected. Connect it again at the new address and remove the old login, or put the address back.

## OAuth client credentials

A server that takes a machine-to-machine client needs no person: kōjō asks for a token with the client's ID and secret when a dial needs one.

```yaml
# kojo.yaml
credentials:
  billing-app:
    type: oauth_client
    client_id: kojo-billing
    value: ${BILLING_CLIENT_SECRET}
    token_hosts: [auth.billing.example.com]
    hosts: [mcp.billing.example.com]
```

```yaml
# settings/mcp
servers:
  billing:
    url: https://mcp.billing.example.com/mcp
    oauth:
      grant: client_credentials
      client: billing-app
      scopes: [invoices.read]
    tools: [list_invoices]
```

The authorization server is discovered as for a sign-in, before the first token and again after a token request that failed, and the request carries the `resource` parameter and the scopes (the entry's, else the discovered ones). The token is kept in the kōjō server's memory, not in Postgres, until no more than a minute of it is left (half its lifetime for a token that lives less than two minutes) or the server answers `401`. Nothing is stored or audited, there is nothing to connect, and `secrets.key` is not needed. The same `oauth_client` credential can also be the `client` of a sign-in, for a provider that registers kōjō by hand with a secret.

## A header

The login from before the other types: a value in one header.

```yaml
# kojo.yaml
credentials:
  docs-key:
    value: ${DOCS_KEY}
    header: X-Api-Key
    format: "%s"
    hosts: [mcp.docs.example.com]
```

```yaml
# settings/mcp
servers:
  docs:
    url: https://mcp.docs.example.com/mcp
    credential: docs-key
    tools: ["*"]
```

`header` defaults to `Authorization` and `format` to `Bearer %s`. The value is at least 8 bytes: kōjō takes it out of whatever the server answers, and a shorter one would blank ordinary words.

## Basic auth

A user name and password, for a server behind a gateway that asks for Basic auth.

```yaml
# kojo.yaml
credentials:
  wiki:
    type: basic
    username: kojo
    value: ${WIKI_PASSWORD}
    hosts: [wiki.example.com]
```

```yaml
# settings/mcp
servers:
  wiki:
    url: https://wiki.example.com/mcp
    credential: wiki
    tools: [search, get_page]
```

Each request gets `Authorization: Basic` and the base64 of `username:password`. The user name may not hold a colon.

## A key in the query string

An API key that the server reads from the address.

```yaml
# kojo.yaml
credentials:
  maps:
    type: query
    param: key
    value: ${MAPS_KEY}
    hosts: [maps.example.com]
```

```yaml
# settings/mcp
servers:
  maps:
    url: https://maps.example.com/mcp
    credential: maps
    tools: [geocode]
```

`param` is 1 to 64 letters, digits, `_`, `.`, `~` or `-`. kōjō adds `param=value` to the query of each request to the server, in place of a parameter of that name the `url` already has; the rest of the query is kept as written. A key in an address ends up in the server's access logs more easily than a header does: prefer a header when the server takes one.

## A client certificate

A PEM certificate and key that kōjō presents in the TLS handshake, for a server behind mutual TLS. It stands beside any login, or alone.

```yaml
# kojo.yaml
credentials:
  internal-tls:
    type: client_cert
    cert_file: /etc/kojo/tls/tls.crt
    key_file: /etc/kojo/tls/tls.key
    hosts: [mcp.internal.example.com]
  internal-key:
    value: ${INTERNAL_MCP_KEY}
    hosts: [mcp.internal.example.com]
```

```yaml
# settings/mcp
servers:
  internal:
    url: https://mcp.internal.example.com/mcp
    client_cert: internal-tls
    credential: internal-key
    tools: [lookup]
```

- **Which requests carry it.** The requests to the server's own origin (scheme, host and port), and no other. That includes, for a server that signs in with OAuth or client credentials, the probe and metadata requests that are on that origin, and an authorization server's metadata, registration and token requests when they are on that same origin. On any other origin it is never presented, even when the credential's `hosts` list that host. A revocation at Disconnect presents none; the revocation of a sign-in's tokens that could not be stored presents it, as the sign-in's token request did.
- **The files.** `cert_file` and `key_file` are absolute paths; the certificate file may hold its chain. Loading `kojo.yaml` does not read them: kōjō reads them at first use, and again whenever either file's modification time changes, so a rotated certificate needs no restart. Write the new key and certificate before the old ones expire.
- **Doctor.** `kojo doctor`'s `mcp <server>` line fails when the certificate does not parse (`certificate <cert_file> does not parse`), when the key is not its key (`certificate <cert_file> does not match its key`) or once it has expired (`certificate <cert_file> expired on <day>`), and warns from 14 days before it expires (`certificate <cert_file> expires on <day>`).

## Cloud identities

kōjō's own cloud identity can sign a server's requests: the identity the kōjō process runs with, found the way the cloud's SDK finds it, never a key in `kojo.yaml`. Each type needs `hosts`. A Google or Azure token is kept in memory until a minute before it expires; AWS credentials are fetched by the AWS SDK, a role's again a minute before they expire. When the identity cannot be found or refuses, the server is left out with `the <AWS|Google|Azure> identity did not resolve: see the server log`, and the cloud's own words go to the server log.

### AWS

```yaml
# kojo.yaml
credentials:
  gateway:
    type: aws
    region: us-east-1
    service: execute-api
    role_arn: arn:aws:iam::123456789012:role/kojo-mcp
    hosts: [abc123.execute-api.us-east-1.amazonaws.com]
```

```yaml
# settings/mcp
servers:
  gateway:
    url: https://abc123.execute-api.us-east-1.amazonaws.com/prod/mcp
    credential: gateway
    tools: ["*"]
```

Each request is signed with Signature Version 4 for `service` in `region`, in its headers (`Authorization`, `X-Amz-Date`, and `X-Amz-Security-Token` for temporary credentials), never in the query. The signature covers the body's SHA-256. A server address whose query has a part that does not decode (`a=%zz`) is not sent to, since signing would drop that part: write it percent-encoded. The credentials are the AWS SDK's default chain (environment, shared files, IRSA or EKS Pod Identity, the instance's role); with `role_arn`, kōjō assumes that role with them through STS, as the session `kojo`, which is the name CloudTrail shows.

### Google

```yaml
# kojo.yaml
credentials:
  tools-run:
    type: google
    audience: https://tools-abc123-uc.a.run.app
    hosts: [tools-abc123-uc.a.run.app]
```

```yaml
# settings/mcp
servers:
  tools:
    url: https://tools-abc123-uc.a.run.app/mcp
    credential: tools-run
    tools: ["*"]
```

`audience` gets an ID token for that audience, which is what Cloud Run and IAP check; `scopes` gets an access token with those scopes instead. Exactly one of the two. Either is sent as `Authorization: Bearer`. The identity is Application Default Credentials. An ID token needs a service account's credentials (a key file, impersonation, workload identity federation or the metadata server): a person's `gcloud` login cannot make one.

### Azure

```yaml
# kojo.yaml
credentials:
  graph-tools:
    type: azure
    scope: api://00000000-0000-0000-0000-000000000000/.default
    hosts: [mcp.contoso.example.com]
```

```yaml
# settings/mcp
servers:
  graph-tools:
    url: https://mcp.contoso.example.com/mcp
    credential: graph-tools
    tools: ["*"]
```

Each request gets `Authorization: Bearer` a Microsoft Entra ID token for `scope`, from `DefaultAzureCredential`: the environment, workload identity, managed identity, then the developer tools' logins.

## When it does not work

After a sign-in the browser comes back to Settings › MCP with a result, which the page says in words:

| Result | The page says | What happened |
|---|---|---|
| `connected` | Connected `<server>` | The login is stored. The page says it only when the listing shows the login connected; otherwise "The sign-in did not finish", or, when the listing could not be read, that whether it finished is not known. |
| `denied` | The sign-in was refused or cancelled at the provider | The provider sent back an error: you refused, or it did. |
| `expired` | The sign-in took longer than 10 minutes: connect again | The flow is past its 10 minutes, or the browser's flow cookie is missing or does not open (another browser, or a kōjō server with another `secrets.key`). |
| `state` | This sign-in was not started in this browser, or was used already | The state is not the one this browser's cookie holds, not the newest attempt's, or was used already; or, while the code was exchanged, the login was disconnected or a sign-in with another client began. |
| `issuer` | The answer came from another authorization server than the one asked: nothing was stored | The `iss` is not the issuer's, or is missing where the issuer's metadata says it sends one (the attempt is then used up). |
| `other_admin` | Sign in to kōjō as the admin who pressed Connect | The browser is signed in to the dashboard as someone else, or as nobody. |
| `replaced` | The server's entry changed while you signed in: connect again | The entry is gone or names another address, issuer or client. Nothing was exchanged. |
| `exchange` | The provider gave no token: see the server log | The provider sent no code, the token endpoint refused the code or gave no token kōjō keeps (a Bearer token of at least 8 printable ASCII characters), or the login could not be stored. |
| `no_key` | No secrets key: set secrets.key in kojo.yaml | `kojo.yaml` has no `secrets.key`. |

Connect itself can be refused before the browser leaves, with words that say why: `403` for an API token; `503` without `secrets.key`; `400` for a `server.public_url` that is not https, a server whose entry is in another scope's object (the words name that scope), or what discovery refused (an endpoint on another host than the issuer's, no PKCE with S256, no way to register a client, a credential's hosts); `404` for a server or a credential nothing configures; `502` when a server kōjō asked (the MCP server, the authorization server, its registration endpoint) failed.

`kojo doctor` checks each `url` server as a session would dial it, and says for a login what follows. Asking a running server (`kojo doctor --remote`, `GET /api/v1/doctor`) needs the operator role, not admin: an operator can make kōjō dial every server with its stored login, a refresh included, and reads these words, which can name the host (with its port) of an address the server's challenge or metadata named. They never hold a token.

| `mcp <server>` says | Meaning |
|---|---|
| `connected, <n> tools offered, login: <kind>`, then `, signed in as <account>` for an OAuth login | ok. The kind is `none`, `header`, `basic`, `query`, `aws`, `google`, `azure`, `oauth` or `client_credentials`. |
| `no secrets key: set secrets.key in kojo.yaml` | An OAuth server, and no key. |
| `sign-in needs an https server.public_url` | An OAuth server, and no address to come back to. |
| `the logins could not be read` | Skipped: doctor has no database to read logins from. |
| `sign-in expired on <day>: connect again in Settings › MCP`, or `sign-in expired: connect again in Settings › MCP` | The login lost its grant. |
| `not connected: an admin connects it in Settings › MCP` | No login, a sign-in not finished, one made for what the entry no longer names, or one that does not open. |
| `its login is sealed with a key kojo.yaml does not list: add it to secrets.previous_keys or connect again` | The key changed without the old one in `previous_keys`. |
| `the sign-in was refused (HTTP 401)`, or `(HTTP 403)` | The server refused the OAuth or client credentials token. |
| `the AWS identity did not resolve: see the server log` (or Google, Azure) | The cloud identity was not found, or refused. |
| `the credential <name> may not be sent to <host>: kojo.yaml lists the hosts it is for (credentials.<name>.hosts)` | The credential's `hosts` do not cover the server. |
| `certificate <cert_file> …` | See [A client certificate](#a-client-certificate). |

Words that quote the login's resolver are made one line (control and format characters become spaces) and cut at 512 characters, ending in `...` when they were longer. Two more lines appear only when something is off: `mcp login <scope>/<server>` warns about a [login without a server](#logins-without-a-server) (`a login without a server (<reason>): remove it in Settings › MCP or with kojo mcp logout`), and `mcp logins` warns while logins are sealed under a previous key (`<n> logins are sealed under a previous key: restart a kōjō server to seal them again before that key is removed from secrets.previous_keys (one still counted after a restart does not open under that key: connect it again or disconnect it)`) and fails when the logins cannot be read. `database pool` warns when the pool holds fewer than 4 connections, since a login's refresh then takes turns with the scheduler, self-improvement, the curator and campaign updates.

The audit log records `mcp.login` (by the admin who connected; the scope, server, issuer and granted scopes), `mcp.logout` (by whoever disconnected; whether the tokens were revoked) `mcp.login.lost` (by `kojo`; the reason) and `mcp.login.discard` (by `kojo`, when a sign-in got its tokens after the login was disconnected or a newer sign-in began: nothing is stored and the tokens are revoked; whether they were), each with the target `<scope>/<server>` ([Audit log](/docs/observability/audit-log/)).

## Limits

- **A private authorization server is named by host name, and so is a private server that signs in with OAuth or client credentials.** An authorization server on a private network is reached through a host name that `mcp.private_hosts` lists, as a private MCP server is. Connect and a client credentials token request refuse an issuer, an endpoint, or the server's own `url`, written as a private IP address, even when `mcp.private_hosts` lists the address and in dev mode (`kōjō reaches a private address only through a host name that mcp.private_hosts lists`); a loopback address is taken in dev mode or when the list names it. A server with any other login is dialled at a private IP address that the list names.
- **kōjō is one public client wherever it signs in with its metadata document.** An authorization server that passes the sign-in on to another provider can then have that provider's code sent to its own token endpoint, and only a provider that sends `iss` lets kōjō see that. Sign in only at the provider of the server you are connecting: the Connect dialog names the host before the browser goes there.
- **One account per server.** Every session that may use a server acts as the one account connected to it; there is no sign-in per person.
