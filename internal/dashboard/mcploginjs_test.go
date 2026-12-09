package dashboard

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The pure parts of settings/mcplogin.js, the MCP servers form's logins,
// run under node. Dates are written in the browser's own time zone, so the
// scripts run in UTC.

// The state line of a server's login says who connected it and when, and
// what to do when it cannot be used. The account is the provider's text,
// so it is made one plain line.
func TestTheLoginStateLine(t *testing.T) {
	var got [][]string
	runJS(t, "settings/mcplogin.js's stateLine", `const { stateLine } = await import('./settings/mcplogin.js');
const now = new Date('2026-12-09T10:00:00Z');
const on = { kind: 'oauth', status: 'connected', account: 'kojo-bot', connected_by: 'ana', connected_at: '2026-12-08T09:30:00Z', refreshable: true };
console.log(JSON.stringify([
  stateLine(on, now),
  stateLine({ ...on, account: '' }, now),
  stateLine({ ...on, refreshable: false, expiry: '2026-12-09T14:00:00Z' }, now),
  stateLine({ kind: 'oauth', status: 'not_connected' }, now),
  stateLine({ ...on, status: 'needs_login', refreshable: false, expiry: '2026-12-02T08:00:00Z' }, now),
  stateLine({ kind: 'oauth', status: 'no_key' }, now),
  stateLine({ ...on, last_failure: 'the server asked for more scope: issues:write' }, now),
  stateLine({ ...on, refreshable: false, expiry: '2026-12-09T08:00:00Z' }, now),
  stateLine({ ...on, status: 'needs_login', expiry: '2026-12-02T08:00:00Z', last_failure: 'the provider refused the refresh token (invalid_grant)' }, now),
  stateLine({ ...on, status: 'no_key' }, now),
  stateLine({ kind: 'client_credentials', status: 'connected' }, now),
  stateLine(on, now, { org: true }),
  stateLine({ kind: 'oauth', status: 'not_connected' }, now, { org: true }),
  stateLine({ ...on, account: 'kojo\n-bot\u202e', connected_at: '2025-11-30T12:00:00Z' }, now),
  stateLine({ ...on, status: 'needs_login', expiry: undefined }, now),
  stateLine(null, now),
]));`, &got, "TZ=UTC")
	require.Len(t, got, 16)
	assert.Equal(t, []string{"● Connected as kojo-bot · by ana, 8 Dec"}, got[0])
	assert.Equal(t, []string{"● Connected · by ana, 8 Dec"}, got[1], "without an account")
	assert.Equal(t, []string{"● Connected as kojo-bot · by ana, 8 Dec · until 9 Dec 14:00, then sign in again"}, got[2], "without a refresh token")
	assert.Equal(t, []string{"○ Not connected"}, got[3])
	assert.Equal(t, []string{"▲ Sign-in expired 2 Dec"}, got[4])
	assert.Equal(t, []string{"▲ No secrets key: set secrets.key in kojo.yaml"}, got[5])
	assert.Equal(t, []string{"● Connected as kojo-bot · by ana, 8 Dec", "Last failure: the server asked for more scope: issues:write"}, got[6],
		"a last failure on a connected login is a second line")
	assert.Equal(t, []string{"▲ Sign-in expired 9 Dec"}, got[7], "past its expiry with no refresh token, before a dial finds it lost")
	assert.Equal(t, []string{"▲ Sign-in expired 2 Dec", "Last failure: the provider refused the refresh token (invalid_grant)"}, got[8])
	assert.Equal(t, []string{"▲ Sealed under a key kojo.yaml no longer lists: connect again"}, got[9],
		"a stored login under a key that is gone, while secrets.key is set")
	assert.Equal(t, []string{"● Client credentials: kōjō asks for a token when it needs one"}, got[10])
	assert.Equal(t, []string{"● Connected for the organisation as kojo-bot · by ana, 8 Dec"}, got[11], "an inherited server on a repository's page")
	assert.Equal(t, []string{"○ Not connected for the organisation"}, got[12])
	assert.Equal(t, []string{"● Connected as kojo -bot · by ana, 30 Nov 2025"}, got[13],
		"the provider's account is one line with no format character, and another year is written")
	assert.Equal(t, []string{"▲ Sign-in expired"}, got[14], "a provider that gave no expiry")
	assert.Empty(t, got[15])
}

// The buttons of a server's login: Connect for one that is not connected,
// Connect again and Disconnect for one that is stored, none for client
// credentials, which keep no login. Connect is about the saved entry, so
// it waits while the form has changes, and it needs secrets.key.
func TestTheLoginButtons(t *testing.T) {
	type button struct {
		Action   string `json:"action"`
		Label    string `json:"label"`
		Disabled bool   `json:"disabled"`
		Title    string `json:"title"`
	}
	var got [][]button
	runJS(t, "settings/mcplogin.js's buttonsFor", `const { buttonsFor } = await import('./settings/mcplogin.js');
const st = (status, more) => ({ kind: 'oauth', status, ...more });
console.log(JSON.stringify([
  buttonsFor(st('not_connected'), false),
  buttonsFor(st('needs_login'), false),
  buttonsFor(st('connected'), false),
  buttonsFor({ kind: 'client_credentials', status: 'connected' }, false),
  buttonsFor(st('not_connected'), true),
  buttonsFor(st('connected'), true),
  buttonsFor(st('no_key'), false),
  buttonsFor(st('no_key'), true),
  buttonsFor(st('no_key', { connected_at: '2026-12-08T09:30:00Z' }), false),
  buttonsFor(null, false),
]));`, &got)
	require.Len(t, got, 10)
	connect := button{Action: "connect", Label: "Connect"}
	again := button{Action: "connect", Label: "Connect again"}
	disconnect := button{Action: "disconnect", Label: "Disconnect"}
	assert.Equal(t, []button{connect}, got[0])
	assert.Equal(t, []button{again, disconnect}, got[1])
	assert.Equal(t, []button{again, disconnect}, got[2])
	assert.Empty(t, got[3], "client credentials")
	assert.Equal(t, []button{{Action: "connect", Label: "Connect", Disabled: true, Title: "Save your changes first"}}, got[4])
	assert.Equal(t, []button{{Action: "connect", Label: "Connect again", Disabled: true, Title: "Save your changes first"}, disconnect}, got[5],
		"Disconnect is about the saved login and stays")
	noKey := []button{{Action: "connect", Label: "Connect", Disabled: true, Title: "No secrets key: set secrets.key in kojo.yaml"}}
	assert.Equal(t, noKey, got[6])
	assert.Equal(t, noKey, got[7], "saving would not help")
	assert.Equal(t, []button{again, disconnect}, got[8], "sealed under a key that is gone: connecting again seals it under the current one")
	assert.Equal(t, []button{connect}, got[9], "no saved login")
}

// The dialog Connect shows before the browser leaves: where it goes, the
// authorization server when it is on another host, and that sessions act as
// the account signed in with.
func TestTheConnectDialog(t *testing.T) {
	type text struct {
		Title         string   `json:"title"`
		Lines         []string `json:"lines"`
		ContinueLabel string   `json:"continueLabel"`
		CancelLabel   string   `json:"cancelLabel"`
	}
	var got []text
	runJS(t, "settings/mcplogin.js's dialogText", `const { dialogText } = await import('./settings/mcplogin.js');
const s = { server: 'tracker', host: 'auth.tracker.example' };
console.log(JSON.stringify([
  dialogText({ ...s, issuer: 'https://auth.tracker.example' }),
  dialogText({ ...s, issuer: 'https://login.tracker.example/tenant' }),
  dialogText({ ...s, issuer: 'https://AUTH.tracker.example:443/oauth' }),
]));`, &got)
	require.Len(t, got, 3)
	const goes, act = "Your browser will go to auth.tracker.example to sign in.",
		"Every session that may use this server will act as the account you sign in with; use a service account."
	assert.Equal(t, text{Title: "Connect tracker", Lines: []string{goes, act}, ContinueLabel: "Continue to auth.tracker.example", CancelLabel: "Cancel"}, got[0])
	assert.Equal(t, []string{goes, "Authorization server: https://login.tracker.example/tenant", act}, got[1].Lines, "the issuer's host is another")
	assert.Equal(t, []string{goes, act}, got[2].Lines, "the same host, written another way")
}

// What the page says when the browser comes back from a sign-in, by the
// callback's result.
func TestTheSignInResultMessages(t *testing.T) {
	var got []string
	runJS(t, "settings/mcplogin.js's resultMessage", `const { resultMessage } = await import('./settings/mcplogin.js');
console.log(JSON.stringify(['connected', 'denied', 'expired', 'state', 'issuer', 'other_admin', 'replaced', 'exchange', 'no_key', 'boom', 'constructor']
  .map((c) => resultMessage(c, 'tracker')).concat([resultMessage('connected', '<b>x</b>'), resultMessage('expired', '')])));`, &got)
	assert.Equal(t, []string{
		"Connected tracker",
		"The sign-in was cancelled at the provider",
		"The sign-in took longer than 10 minutes: connect again",
		"This sign-in was not started in this browser, or was used already",
		"The answer came from another authorization server than the one asked: nothing was stored",
		"Sign in to kōjō as the admin who pressed Connect",
		"The server's entry changed while you signed in: connect again",
		"The provider gave no token: see the server log",
		"No secrets key: set secrets.key in kojo.yaml",
		"The sign-in did not finish",
		"The sign-in did not finish",
		"Connected the server",
		"The sign-in took longer than 10 minutes: connect again",
	}, got, "a name from the address that is not a server's name is not repeated")
}

// The Login choice: a server's entry says which it is, and choosing another
// keeps only that login's fields, and the client certificate, which stands
// beside any of them.
func TestALoginChoiceKeepsOnlyItsOwnFields(t *testing.T) {
	var got struct {
		Choices []string         `json:"choices"`
		Applied []map[string]any `json:"applied"`
		Before  map[string]any   `json:"before"`
	}
	runJS(t, "settings/mcplogin.js's loginChoice and applyChoice", `const { loginChoice, applyChoice } = await import('./settings/mcplogin.js');
const u = 'https://mcp.tracker.example/mcp';
const full = { url: u, tools: ['*'], client_cert: 'acme-client', oauth: { client: 'crm-client', client_id: 'pub', scopes: ['read'], issuer: 'https://auth.example', registration: 'dynamic' } };
console.log(JSON.stringify({
  choices: [{ url: u }, { url: u, credential: 'linear' }, { url: u, oauth: {} }, { url: u, oauth: { grant: 'client_credentials', client: 'c' } },
    { url: u, oauth: { grant: 'authorization_code' } }, { url: u, oauth: null, credential: 'linear' }].map(loginChoice),
  applied: [
    applyChoice({ url: u, tools: ['*'], credential: 'linear', client_cert: 'acme-client' }, 'oauth'),
    applyChoice(full, 'client_credentials'),
    applyChoice({ url: u, tools: [], oauth: { grant: 'client_credentials', client: 'c', scopes: ['read'] } }, 'oauth'),
    applyChoice(full, 'credential'),
    applyChoice({ url: u, tools: [], credential: 'linear', client_cert: 'acme-client' }, 'none'),
    applyChoice({ url: u, tools: [], credential: 'linear' }, 'credential'),
  ],
  before: full,
}));`, &got)
	assert.Equal(t, []string{"none", "credential", "oauth", "client_credentials", "oauth", "credential"}, got.Choices)
	require.Len(t, got.Applied, 6)
	u := "https://mcp.tracker.example/mcp"
	assert.Equal(t, map[string]any{"url": u, "tools": []any{"*"}, "client_cert": "acme-client", "oauth": map[string]any{}}, got.Applied[0],
		"an OAuth sign-in with no field set is an empty block")
	assert.Equal(t, map[string]any{"url": u, "tools": []any{"*"}, "client_cert": "acme-client",
		"oauth": map[string]any{"grant": "client_credentials", "client": "crm-client", "scopes": []any{"read"}, "issuer": "https://auth.example"}}, got.Applied[1],
		"client credentials have no client ID and no registration")
	assert.Equal(t, map[string]any{"url": u, "tools": []any{}, "oauth": map[string]any{"client": "c", "scopes": []any{"read"}}}, got.Applied[2])
	assert.Equal(t, map[string]any{"url": u, "tools": []any{"*"}, "client_cert": "acme-client", "credential": ""}, got.Applied[3])
	assert.Equal(t, map[string]any{"url": u, "tools": []any{}, "client_cert": "acme-client"}, got.Applied[4])
	assert.Equal(t, map[string]any{"url": u, "tools": []any{}, "credential": "linear"}, got.Applied[5])
	assert.Equal(t, map[string]any{"client": "crm-client", "client_id": "pub", "scopes": []any{"read"}, "issuer": "https://auth.example", "registration": "dynamic"},
		got.Before["oauth"], "a copy: the entry it was given is left alone")
}

// The credential selects offer the credentials of kojo.yaml of the types
// each field takes, with their type and hosts, and keep a name the entry
// has that kojo.yaml does not.
func TestTheCredentialSelectsOfferTheirTypes(t *testing.T) {
	type option struct {
		Value string `json:"value"`
		Label string `json:"label"`
	}
	var got [][]option
	runJS(t, "settings/mcplogin.js's credentialOptions", `const { credentialOptions } = await import('./settings/mcplogin.js');
const list = [
  { name: 'acme-client', type: 'client_cert', hosts: ['mcp.acme.test'] },
  { name: 'aws-tools', type: 'aws', hosts: ['tools.execute-api.eu-west-1.amazonaws.com'] },
  { name: 'crm-client', type: 'oauth_client', hosts: ['crm.acme.test'] },
  { name: 'linear', type: 'header', hosts: ['mcp.linear.app'] },
  { name: 'open', type: 'header', hosts: [] },
  { name: 'wiki', type: 'basic', hosts: ['wiki.acme.test', 'wiki2.acme.test:8443'] },
];
console.log(JSON.stringify([
  credentialOptions(list, 'credential', 'linear'),
  credentialOptions(list, 'credential', 'gone'),
  credentialOptions(list, 'client_cert', 'acme-client'),
  credentialOptions(list, 'client', ''),
  credentialOptions(list, 'client', 'linear'),
  credentialOptions(null, 'client_cert', ''),
]));`, &got)
	require.Len(t, got, 6)
	plain := []option{
		{Value: "aws-tools", Label: "aws-tools · aws · tools.execute-api.eu-west-1.amazonaws.com"},
		{Value: "linear", Label: "linear · header · mcp.linear.app"},
		{Value: "open", Label: "open · header · any host"},
		{Value: "wiki", Label: "wiki · basic · wiki.acme.test, wiki2.acme.test:8443"},
	}
	assert.Equal(t, plain, got[0], "every type but client_cert and oauth_client")
	assert.Equal(t, append(append([]option{}, plain...), option{Value: "gone", Label: "gone · not in kojo.yaml"}), got[1])
	assert.Equal(t, []option{{Value: "acme-client", Label: "acme-client · client_cert · mcp.acme.test"}}, got[2])
	assert.Equal(t, []option{{Value: "crm-client", Label: "crm-client · oauth_client · crm.acme.test"}}, got[3])
	assert.Equal(t, []option{{Value: "crm-client", Label: "crm-client · oauth_client · crm.acme.test"},
		{Value: "linear", Label: "linear · header · not a type this field takes"}}, got[4])
	assert.Empty(t, got[5], "no list")
}

// The MCP servers form says which login it will not save: client
// credentials without their client, a client beside a client ID, and a
// credential login with no credential chosen, which would be saved as no
// login without a word.
func TestTheMCPFormSaysWhichLoginItWillNotSave(t *testing.T) {
	var got []string
	runJS(t, "settings/mcp.js's problems", `const { problems } = await import('./settings/mcp.js');
const u = 'https://crm.example.com/mcp';
console.log(JSON.stringify([
  problems({ crm: { url: u, tools: ['*'], oauth: { grant: 'client_credentials' } } }),
  problems({ crm: { url: u, tools: ['*'], oauth: { client: 'crm-client', client_id: 'pub' } } }),
  problems({ crm: { url: u, tools: ['*'], choice: 'credential', credential: '' } }),
  problems({ crm: { url: u, tools: ['*'], oauth: { grant: 'client_credentials', client: 'crm-client' } }, wiki: { url: u, tools: [], oauth: { client_id: 'pub' } } }),
  problems({ crm: { url: u, tools: ['*'], choice: 'credential', credential: 'linear' }, docs: { command: ['npx'], tools: [], envRows: [] } }),
]));`, &got)
	assert.Equal(t, []string{
		"Server crm signs in with client credentials: choose its client, a credential of type oauth_client.",
		"Server crm names a client and a client ID: keep one. A client has its secret in kojo.yaml; a client ID is a public client.",
		"Server crm signs in with a credential: choose one, or choose another login.",
		"",
		"",
	}, got)
}
