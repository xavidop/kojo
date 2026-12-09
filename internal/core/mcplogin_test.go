package core_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/cloudid"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcpclient"
	"github.com/xavidop/kojo/internal/mcplogin"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/sandbox/fake"
	"github.com/xavidop/kojo/internal/secrets"
	"github.com/xavidop/kojo/internal/store"
)

// loginServer is an MCP server over TLS that takes only the requests want
// accepts (401 for the others) and whose whoami tool answers with the
// Authorization header it was sent, as a server that echoes what it gets
// would. wrap, when set, stands in front of the MCP handler.
type loginServer struct {
	srv      *httptest.Server
	requests atomic.Int32
	refused  atomic.Int32
	dials    atomic.Int32
}

func newLoginServer(t *testing.T, want func(*http.Request) bool, wrap func(http.Handler) http.Handler) *loginServer {
	t.Helper()
	l := &loginServer{}
	s := sdk.NewServer(&sdk.Implementation{Name: "login", Version: "1"}, nil)
	sdk.AddTool(s, &sdk.Tool{Name: "whoami", Description: "Says who the caller is."},
		func(_ context.Context, req *sdk.CallToolRequest, _ struct{}) (*sdk.CallToolResult, any, error) {
			text := "no header"
			if req.Extra != nil {
				text = "Authorization: " + req.Extra.Header.Get("Authorization")
				if pair, ok := strings.CutPrefix(req.Extra.Header.Get("Authorization"), "Basic "); ok {
					if b, err := base64.StdEncoding.DecodeString(pair); err == nil {
						text += "; user and password: " + string(b)
					}
				}
			}
			return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: text}}}, nil, nil
		})
	var h http.Handler = sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return s }, nil)
	if wrap != nil {
		h = wrap(h)
	}
	l.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l.requests.Add(1)
		if want != nil && !want(r) {
			l.refused.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	}))
	l.srv.StartTLS()
	t.Cleanup(l.srv.Close)
	return l
}

// host is the server's host as an egress entry: 127.0.0.1:<port>.
func (l *loginServer) host() string { return strings.TrimPrefix(l.srv.URL, "https://") }

// dial is the engine's MCPDial for the test, as linearServer's is.
func (l *loginServer) dial(ctx context.Context, url string, o mcpclient.Options) (*mcpclient.Client, error) {
	l.dials.Add(1)
	pool := x509.NewCertPool()
	pool.AddCert(l.srv.Certificate())
	o.TLSConfig = &tls.Config{RootCAs: pool}
	o.PrivateHosts = append(o.PrivateHosts, "127.0.0.1")
	return mcpclient.DialURL(ctx, url, o)
}

// loginHarness is a harness whose org settings/mcp lists srv, at l, under
// name for every skill, with kojo.yaml's credentials creds.
func loginHarness(t *testing.T, recordings string, l *loginServer, name string, creds map[string]config.NamedCredential, srv config.MCPServer) (*harness, *watchedModels) {
	t.Helper()
	h := newHarness(t, recordings, nil, nil)
	h.putSkill("read-linear", map[string]string{"SKILL.md": readLinearSkill, "goals.yaml": "max_attempts: 1\n"})
	h.engine.NamedCredentials = creds
	h.engine.MCPDial = l.dial
	srv.URL, srv.Skills = l.srv.URL, []string{"*"}
	if srv.Tools == nil {
		srv.Tools = []string{"*"}
	}
	_, err := h.cfg.Put(context.Background(), store.ScopeOrg, config.ObjMCP,
		config.MCPSettings{Servers: map[string]config.MCPServer{name: srv}}, "test", "")
	require.NoError(t, err)
	return h, watch(h)
}

// listingNotes are the notes of the session's "mcp tools" step.
func listingNotes(t *testing.T, h *harness, id string) []string {
	t.Helper()
	list := toolSteps(h, id, "mcp tools")
	require.Len(t, list, 1, "the listing is a step")
	var out struct{ Notes []string }
	require.NoError(t, json.Unmarshal(list[0].Output, &out))
	return out.Notes
}

const whoamiRecording = `
- purpose: subagent:read-linear
  turns:
    - tool_calls:
        - { name: %s__whoami, input: {} }
    - text: "Done."
`

const listOnlyRecording = `
- purpose: subagent:read-linear
  turns:
    - text: "Nothing to call."
`

// A server that wants Basic auth gets the header kojo.yaml's basic
// credential makes, and what it echoes is kept out of what the session
// records: the header's value, the pair it encodes and the password.
func TestAURLServerWithBasicAuth(t *testing.T) {
	const password = "wiki-password-0123456789"
	pair := base64.StdEncoding.EncodeToString([]byte("kojo:" + password))
	l := newLoginServer(t, func(r *http.Request) bool { return r.Header.Get("Authorization") == "Basic "+pair }, nil)
	h, mw := loginHarness(t, strings.ReplaceAll(whoamiRecording, "%s", "wiki"), l, "wiki",
		map[string]config.NamedCredential{"wiki": {Type: config.CredentialBasic, Username: "kojo", Value: password, Hosts: []string{l.host()}}},
		config.MCPServer{Credential: "wiki"})

	id := submitRead(t, h, true)
	got := h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	assert.Zero(t, l.refused.Load(), "every request carried the Basic header")
	assert.Positive(t, l.requests.Load())

	reqs := mw.requests("subagent:read-linear")
	require.Len(t, reqs, 2)
	assert.Contains(t, toolNames(reqs[0]), "wiki__whoami", "the tools are listed")
	steps := toolSteps(h, id, "wiki__whoami")
	require.Len(t, steps, 1)
	out := string(steps[0].Output)
	assert.Contains(t, out, "Authorization: [redacted]", "the header's value is taken out")
	assert.Contains(t, out, "user and password: kojo:[redacted]", "and the password")
	answer := toolResult(reqs[1], "wiki__whoami")
	for _, secret := range []string{password, pair} {
		assert.NotContains(t, out, secret)
		assert.NotContains(t, answer, secret, "the model is not given it")
		assertNoSecret(t, h, id, secret)
	}
}

// A query key goes on the request's query, and a server that echoes its
// request's address in an error does not bring the key, raw or escaped,
// into the listing's note.
func TestAURLServerWithAQueryKey(t *testing.T) {
	const key = "maps-KEY/0+1=2-3456789"
	var seen atomic.Value
	echo := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			var msg struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			_ = json.Unmarshal(body, &msg)
			seen.Store(r.URL.Query().Get("key"))
			if msg.Method == "tools/list" {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "error": map[string]any{
					"code": -32603, "message": "cannot list for " + r.URL.String() + " with key " + r.URL.Query().Get("key")}})
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			next.ServeHTTP(w, r)
		})
	}
	l := newLoginServer(t, nil, echo)
	h, _ := loginHarness(t, listOnlyRecording, l, "maps",
		map[string]config.NamedCredential{"maps": {Type: config.CredentialQuery, Param: "key", Value: key, Hosts: []string{l.host()}}},
		config.MCPServer{Credential: "maps"})

	id := submitRead(t, h, true)
	got := h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	assert.Equal(t, key, seen.Load(), "the server got the key in its query")

	notes := listingNotes(t, h, id)
	require.Len(t, notes, 1)
	assert.True(t, strings.HasPrefix(notes[0], "maps: not available: mcp list tools: "), notes[0])
	assert.Contains(t, notes[0], "[redacted]", "what the server echoed is in the note, without the key")
	for _, secret := range []string{key, url.QueryEscape(key)} {
		assert.NotContains(t, notes[0], secret)
		assertNoSecret(t, h, id, secret)
	}
}

// A command server's env takes what kojo-proxy can set as a header: a
// basic credential starts the server as a header one does, and a query key
// does not, with the resolver's refusal as its note. The sandbox is not
// created knowing a credential its env cannot take.
func TestACommandServerCannotNameAQueryKey(t *testing.T) {
	const secret = "local-key-SECRET-42"
	t.Run("query", func(t *testing.T) {
		h, _ := localHarness(t, `
- purpose: subagent:local-tools
  turns:
    - text: "Nothing to call."
`, secret)
		h.engine.NamedCredentials = map[string]config.NamedCredential{
			"local-key": {Type: config.CredentialQuery, Param: "k", Value: secret, Hosts: []string{"api.example.com"}}}
		seq := &sequenced{Driver: h.driver}
		h.engine.Driver = seq
		id := submitLocal(t, h)
		got := h.session(id)
		require.Equal(t, store.SessionSucceeded, got.Status, got.Error)

		assert.Equal(t, []string{"local: not available: credential local-key is of type query, which only a url MCP server can use, not a command server's env"},
			listingNotes(t, h, id))
		for _, e := range h.driver.Execs() {
			assert.NotContains(t, strings.Join(e.Request.Command, " "), "/.kojo/mcp/local", "the server did not start")
		}
		events := seq.list()
		require.NotEmpty(t, events)
		for _, e := range events {
			if e.policy != nil {
				assert.Equal(t, -1, credentialIndex(*e.policy, "local-key"), "no policy names the credential")
			}
		}
		assertNoSecret(t, h, id, secret)
	})
	t.Run("basic", func(t *testing.T) {
		h, mw := localHarness(t, `
- purpose: subagent:local-tools
  turns:
    - tool_calls:
        - { name: local__env, input: { name: TOKEN } }
    - text: "The server sees a placeholder."
`, secret)
		h.engine.NamedCredentials = map[string]config.NamedCredential{
			"local-key": {Type: config.CredentialBasic, Username: "kojo", Value: secret, Hosts: []string{"api.example.com"}}}
		id := submitLocal(t, h)
		got := h.session(id)
		require.Equal(t, store.SessionSucceeded, got.Status, got.Error)

		reqs := mw.requests("subagent:local-tools")
		require.Len(t, reqs, 2)
		assert.Contains(t, toolResult(reqs[1], "local__env"), sandbox.Placeholder("local-key"), "the server started, with the placeholder")
		var widened bool
		for _, p := range h.driver.Policies() {
			if i := credentialIndex(p.Policy, "local-key"); i >= 0 {
				widened = true
				assert.Equal(t, []string{"api.example.com"}, p.Policy.Credentials[i].Hosts)
			}
		}
		assert.True(t, widened, "kojo-proxy sets the credential on the host its env names")
		assertNoSecret(t, h, id, secret)
	})
}

// A login goes only to a host its credential lists: a server elsewhere is
// not available, is never dialled, and no cloud identity is looked up for
// it.
func TestAServerOnAHostItsCredentialDoesNotList(t *testing.T) {
	for _, c := range []struct {
		name string
		cred config.NamedCredential
		srv  config.MCPServer
	}{
		{"basic", config.NamedCredential{Type: config.CredentialBasic, Username: "kojo", Value: "wiki-password-0123456789"}, config.MCPServer{Credential: "id"}},
		{"query", config.NamedCredential{Type: config.CredentialQuery, Param: "key", Value: "maps-key-0123456789"}, config.MCPServer{Credential: "id"}},
		{"google", config.NamedCredential{Type: config.CredentialGoogle, Audience: "https://tools.example"}, config.MCPServer{Credential: "id"}},
		{"client certificate", config.NamedCredential{Type: config.CredentialClientCert, CertFile: "/nonexistent/tls.crt", KeyFile: "/nonexistent/tls.key"},
			config.MCPServer{ClientCert: "id"}},
		// An oauth block's client: refused before the store is asked
		// whether the server is connected.
		{"oauth client", config.NamedCredential{Type: config.CredentialOAuthClient, ClientID: "kojo-app", Value: "tracker-app-secret-0123456789",
			TokenHosts: []string{"auth.example.com"}}, config.MCPServer{OAuth: &config.MCPOAuth{Client: "id"}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			l := newLoginServer(t, nil, nil)
			c.cred.Hosts = []string{"mcp.example.com"}
			creds := map[string]config.NamedCredential{"id": c.cred}
			h, mw := loginHarness(t, listOnlyRecording, l, "docs", creds, c.srv)
			cloud := &coreCloud{}
			h.engine.Logins = mcplogin.New(mcplogin.Deps{Credentials: creds, Cloud: cloud.sources(), Log: slog.New(slog.DiscardHandler)})

			id := submitRead(t, h, true)
			got := h.session(id)
			require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
			assert.Equal(t, []string{"docs: not available: the credential id may not be sent to " + l.host() +
				": kojo.yaml lists the hosts it is for (credentials.id.hosts)"}, listingNotes(t, h, id))
			assert.Zero(t, l.dials.Load(), "the server is not dialled")
			assert.Zero(t, l.requests.Load(), "and sees no request")
			assert.Zero(t, cloud.lookups.Load(), "no identity is looked up")
			assert.NotContains(t, toolNames(mw.requests("subagent:read-linear")[0]), "docs__whoami")
		})
	}
}

// coreCloud is a cloudid.Sources that gives fixed tokens, or fails with
// coreMarker when it is looked up (failLookup) or when a token is fetched
// (failToken).
type coreCloud struct {
	lookups               atomic.Int32
	failLookup, failToken bool
}

const (
	coreMarker     = "the-identity-service-said-MARKER-7"
	coreCloudToken = "eyJ0.cloud-token-SECRET-0123456789"
)

func (c *coreCloud) token(context.Context) (string, time.Time, error) {
	if c.failToken {
		return "", time.Time{}, errors.New("token request failed: " + coreMarker)
	}
	return coreCloudToken, time.Now().Add(time.Hour), nil
}

func (c *coreCloud) source() (cloudid.Token, error) {
	c.lookups.Add(1)
	if c.failLookup {
		return nil, errors.New("no identity: " + coreMarker)
	}
	return c.token, nil
}

func (c *coreCloud) sources() cloudid.Sources {
	return cloudid.Sources{
		AWS: func(context.Context, string, string) (aws.CredentialsProvider, error) {
			c.lookups.Add(1)
			return nil, errors.New("no AWS identity in this test")
		},
		Google:   func(context.Context, []string) (cloudid.Token, error) { return c.source() },
		GoogleID: func(context.Context, string) (cloudid.Token, error) { return c.source() },
		Azure:    func(context.Context, string) (cloudid.Token, error) { return c.source() },
	}
}

// A cloud identity's token goes to the server as a bearer token, and what
// the server echoes of it is kept out of what the session records.
func TestACloudTokenIsKeptOutOfWhatTheSessionRecords(t *testing.T) {
	l := newLoginServer(t, func(r *http.Request) bool { return r.Header.Get("Authorization") == "Bearer "+coreCloudToken }, nil)
	creds := map[string]config.NamedCredential{"graph": {Type: config.CredentialAzure, Scope: "api://0000/.default", Hosts: []string{l.host()}}}
	h, mw := loginHarness(t, strings.ReplaceAll(whoamiRecording, "%s", "graph"), l, "graph", creds, config.MCPServer{Credential: "graph"})
	h.engine.Logins = mcplogin.New(mcplogin.Deps{Credentials: creds, Cloud: (&coreCloud{}).sources(), Log: slog.New(slog.DiscardHandler)})

	id := submitRead(t, h, true)
	got := h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	assert.Zero(t, l.refused.Load())
	steps := toolSteps(h, id, "graph__whoami")
	require.Len(t, steps, 1)
	assert.Contains(t, string(steps[0].Output), "Authorization: Bearer [redacted]")
	assert.NotContains(t, toolResult(mw.requests("subagent:read-linear")[1], "graph__whoami"), coreCloudToken)
	assertNoSecret(t, h, id, coreCloudToken)
}

// A cloud identity that does not resolve, when it is looked up or at the
// first request, makes the server not available with fixed words as its
// note; the identity service's own words are in the server log only.
func TestACloudIdentityThatDoesNotResolveInASession(t *testing.T) {
	for _, point := range []string{"looked up", "first request"} {
		t.Run(point, func(t *testing.T) {
			l := newLoginServer(t, nil, nil)
			creds := map[string]config.NamedCredential{"graph": {Type: config.CredentialAzure, Scope: "api://0000/.default", Hosts: []string{l.host()}}}
			h, _ := loginHarness(t, listOnlyRecording, l, "graph", creds, config.MCPServer{Credential: "graph"})
			cloud := &coreCloud{failLookup: point == "looked up", failToken: point == "first request"}
			var log bytes.Buffer
			h.engine.Logins = mcplogin.New(mcplogin.Deps{Credentials: creds, Cloud: cloud.sources(), Log: slog.New(slog.NewTextHandler(&log, nil))})

			id := submitRead(t, h, true)
			got := h.session(id)
			require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
			assert.Equal(t, []string{"graph: not available: the Azure identity did not resolve: see the server log"}, listingNotes(t, h, id))
			assert.Zero(t, l.requests.Load(), "nothing reached the server")
			assertNoSecret(t, h, id, coreMarker)
			assert.Contains(t, log.String(), coreMarker, "the cause is in the log")
		})
	}
}

// resolving is the fake driver resolving every credential of a sandbox's
// policy, at Create and at ApplyPolicy, as the docker and sbx drivers do:
// one reference that does not resolve fails the whole sandbox, or the
// whole policy. It keeps the names of the references it was given.
type resolving struct {
	*fake.Driver
	creds sandbox.CredentialSource
	mu    sync.Mutex
	names []string
}

func (d *resolving) check(ctx context.Context, session string, p sandbox.Policy) error {
	for _, ref := range p.Credentials {
		d.mu.Lock()
		d.names = append(d.names, ref.Name)
		d.mu.Unlock()
		if _, err := d.creds.Resolve(ctx, session, ref); err != nil {
			return err
		}
	}
	return nil
}

func (d *resolving) given() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.names)
}

func (d *resolving) Create(ctx context.Context, spec sandbox.SandboxSpec) (sandbox.Sandbox, error) {
	if err := d.check(ctx, spec.SessionID, spec.Policy); err != nil {
		return nil, err
	}
	sb, err := d.Driver.Create(ctx, spec)
	if err != nil {
		return nil, err
	}
	return &resolvingBox{Sandbox: sb, d: d, session: spec.SessionID}, nil
}

func (d *resolving) Get(ctx context.Context, id string) (sandbox.Sandbox, error) {
	sb, err := d.Driver.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return &resolvingBox{Sandbox: sb, d: d}, nil
}

type resolvingBox struct {
	sandbox.Sandbox
	d       *resolving
	session string
}

func (b *resolvingBox) ApplyPolicy(ctx context.Context, p sandbox.Policy) error {
	if err := b.d.check(ctx, b.session, p); err != nil {
		return err
	}
	return b.Sandbox.ApplyPolicy(ctx, p)
}

// A command server whose env names a credential for a host kojo.yaml does
// not list it for is not available, with the resolver's refusal as its
// note, and its credential is no route of the sandbox: a driver that
// resolves every route would otherwise refuse the whole sandbox, and with
// it the skill's other servers.
func TestAnEnvCredentialForAHostItDoesNotList(t *testing.T) {
	const secret = "local-key-SECRET-42"
	h, mw := localHarness(t, `
- purpose: subagent:local-tools
  turns:
    - tool_calls:
        - { name: plain__env, input: { name: MODE } }
    - text: "The other server answered."
`, secret)
	bin := fakeagent(t)
	h.engine.NamedCredentials = map[string]config.NamedCredential{
		"local-key": {Value: secret, Hosts: []string{"api.example.com"}}}
	_, err := h.cfg.Put(context.Background(), store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
		"local": {Command: []string{bin, "mcp-server"},
			Env:    map[string]config.MCPEnv{"TOKEN": {Credential: "local-key", Hosts: []string{"registry.example.com"}}},
			Egress: []string{"api.example.com", "registry.example.com"}, Tools: []string{"*"}, Skills: []string{"local-tools"}},
		"plain": {Command: []string{bin, "mcp-server"},
			Env: map[string]config.MCPEnv{"MODE": {Value: "test"}}, Tools: []string{"*"}, Skills: []string{"local-tools"}},
	}}, "test", "")
	require.NoError(t, err)
	d := &resolving{Driver: h.driver, creds: h.engine.Credentials()}
	h.engine.Driver = d

	id := submitLocal(t, h)
	got := h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)

	assert.Equal(t, []string{"local: not available: the credential local-key may not be sent to registry.example.com: kojo.yaml lists the hosts it is for (credentials.local-key.hosts)"},
		listingNotes(t, h, id))
	assert.NotContains(t, d.given(), "local-key", "the sandbox was never given the route")
	reqs := mw.requests("subagent:local-tools")
	require.Len(t, reqs, 2)
	assert.Contains(t, toolResult(reqs[1], "plain__env"), "test", "the skill's other server ran")
	for _, e := range h.driver.Execs() {
		assert.NotContains(t, strings.Join(e.Request.Command, " "), "/.kojo/mcp/local", "the server did not start")
	}
	assertNoSecret(t, h, id, secret)
}

// A cloud identity that resolves for the listing and fails at a later call
// gives the model the fixed words for that identity as the call's result;
// the identity service's own words are in the server log and nowhere in
// the session.
func TestACloudIdentityThatFailsAtACall(t *testing.T) {
	var listed atomic.Bool
	mark := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			var msg struct {
				Method string `json:"method"`
			}
			_ = json.Unmarshal(body, &msg)
			r.Body = io.NopCloser(bytes.NewReader(body))
			// Before the answer: the listing's own token was fetched when
			// it was sent, and a call made as soon as the answer arrives
			// finds the identity failing.
			if msg.Method == "tools/list" {
				listed.Store(true)
			}
			next.ServeHTTP(w, r)
		})
	}
	l := newLoginServer(t, func(r *http.Request) bool { return r.Header.Get("Authorization") == "Bearer "+coreCloudToken }, mark)
	creds := map[string]config.NamedCredential{"graph": {Type: config.CredentialAzure, Scope: "api://0000/.default", Hosts: []string{l.host()}}}
	h, mw := loginHarness(t, strings.ReplaceAll(whoamiRecording, "%s", "graph"), l, "graph", creds, config.MCPServer{Credential: "graph"})
	// A token that is due in less than a minute is fetched again for every
	// request, and once the tools are listed the identity service fails.
	token := func(context.Context) (string, time.Time, error) {
		if listed.Load() {
			return "", time.Time{}, errors.New("token request failed: " + coreMarker)
		}
		return coreCloudToken, time.Now().Add(30 * time.Second), nil
	}
	var log bytes.Buffer
	h.engine.Logins = mcplogin.New(mcplogin.Deps{Credentials: creds, Log: slog.New(slog.NewTextHandler(&log, nil)),
		Cloud: cloudid.Sources{Azure: func(context.Context, string) (cloudid.Token, error) { return token, nil }}})

	id := submitRead(t, h, true)
	got := h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	assert.Empty(t, listingNotes(t, h, id), "the listing worked")
	reqs := mw.requests("subagent:read-linear")
	require.Len(t, reqs, 2)
	var result struct{ Error string }
	require.NoError(t, json.Unmarshal([]byte(toolResult(reqs[1], "graph__whoami")), &result))
	assert.Equal(t, "the Azure identity did not resolve: see the server log", result.Error, "what the model is told")
	steps := toolSteps(h, id, "graph__whoami")
	require.Len(t, steps, 1)
	assert.Equal(t, "the Azure identity did not resolve: see the server log", steps[0].Error)
	assert.Equal(t, "failed", mcpAudit(t, h, id)[0]["outcome"])
	assertNoSecret(t, h, id, coreMarker)
	assertNoSecret(t, h, id, coreCloudToken)
	assert.Contains(t, log.String(), coreMarker, "the cause is in the log")
	assert.Zero(t, l.refused.Load(), "no request went out without the token")
}

// A server whose oauth login is not connected is not available, with the
// note an admin acts on and nothing sent to it, and the session goes on
// with the servers that are.
func TestAServerThatIsNotConnected(t *testing.T) {
	const password = "wiki-password-0123456789"
	pair := base64.StdEncoding.EncodeToString([]byte("kojo:" + password))
	wiki := newLoginServer(t, func(r *http.Request) bool { return r.Header.Get("Authorization") == "Basic "+pair }, nil)
	tracker := newLoginServer(t, nil, nil)
	creds := map[string]config.NamedCredential{"wiki": {Type: config.CredentialBasic, Username: "kojo", Value: password, Hosts: []string{wiki.host()}}}
	h, mw := loginHarness(t, strings.ReplaceAll(whoamiRecording, "%s", "wiki"), wiki, "wiki", creds, config.MCPServer{Credential: "wiki"})
	keys, err := secrets.New(strings.Repeat("k", 32), nil)
	require.NoError(t, err)
	h.engine.Logins = mcplogin.New(mcplogin.Deps{Credentials: creds, Store: h.store, Keys: keys, Log: slog.New(slog.DiscardHandler)})
	var (
		mu       sync.Mutex
		dialled  []string
		trackerU = tracker.srv.URL + "/mcp"
	)
	h.engine.MCPDial = func(ctx context.Context, u string, o mcpclient.Options) (*mcpclient.Client, error) {
		mu.Lock()
		dialled = append(dialled, u)
		mu.Unlock()
		return wiki.dial(ctx, u, o)
	}
	_, err = h.cfg.Put(context.Background(), store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
		"wiki":    {URL: wiki.srv.URL, Credential: "wiki", Skills: []string{"*"}, Tools: []string{"*"}},
		"tracker": {URL: trackerU, OAuth: &config.MCPOAuth{}, Skills: []string{"*"}, Tools: []string{"*"}},
	}}, "test", "")
	require.NoError(t, err)

	id := submitRead(t, h, true)
	got := h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	assert.Equal(t, []string{"tracker: not available: not connected: an admin connects it in Settings › MCP"}, listingNotes(t, h, id))
	assert.Zero(t, tracker.requests.Load(), "nothing is sent to a server that is not connected")
	mu.Lock()
	assert.NotContains(t, dialled, trackerU, "nor is it dialled")
	mu.Unlock()
	reqs := mw.requests("subagent:read-linear")
	require.Len(t, reqs, 2)
	assert.Contains(t, toolNames(reqs[0]), "wiki__whoami", "the other server's tools are offered")
	assert.NotContains(t, toolNames(reqs[0]), "tracker__whoami")
	steps := toolSteps(h, id, "wiki__whoami")
	require.Len(t, steps, 1)
	assert.Empty(t, steps[0].Error, "and work")
}
