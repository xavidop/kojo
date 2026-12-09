package core_test

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/mcpclient"
	"github.com/xavidop/kojo/internal/mcplogin"
	"github.com/xavidop/kojo/internal/mcplogin/mcplogintest"
	"github.com/xavidop/kojo/internal/secrets"
	"github.com/xavidop/kojo/internal/store"
)

// A curator's source signs in with its server's login, as a session's dial
// does (docs/design.md §17.11 and §17.12): the login belongs to the server
// of the scope whose settings/mcp holds it, and a source whose login does
// not resolve is not read.

// readWhoami reads the tracker's whoami once, then hands in nothing.
const readWhoami = `
- purpose: curate
  turns:
    - tool_calls:
        - { name: tracker__whoami, input: {} }
    - tool_calls:
        - { name: submit_curation, input: { summary: "Nothing needs to change.", operations: [] } }
`

// loginSource is a curator harness whose repository's own settings/mcp has
// the tracker server at an OAuth fake, signing in with oauth, and whose
// settings/knowledge names it as a source with its whoami tool. The engine
// resolves logins with a resolver on the harness's store, and dials the
// fake through the guard with loopback allowed, counting each dial.
func loginSource(t *testing.T) (h *harness, mw *watchedModels, fake *mcplogintest.Server, r *mcplogin.Resolver, entry config.MCPServer, dials func() int) {
	t.Helper()
	fake = mcplogintest.New(t, mcplogintest.Options{})
	h, _ = curateHarness(t, readWhoami)
	keys, err := secrets.New(strings.Repeat("k", 32), nil)
	require.NoError(t, err)
	r = mcplogin.New(mcplogin.Deps{Store: h.store, Keys: keys, PublicURL: "http://kojo.test", Dev: true,
		PrivateHosts: []string{"127.0.0.1"}, Log: slog.New(slog.DiscardHandler)})
	h.engine.Logins = r
	var mu sync.Mutex
	n := 0
	h.engine.MCPDial = func(ctx context.Context, url string, o mcpclient.Options) (*mcpclient.Client, error) {
		mu.Lock()
		n++
		mu.Unlock()
		o.Dev, o.PrivateHosts = true, append(o.PrivateHosts, "127.0.0.1")
		return mcpclient.DialURL(ctx, url, o)
	}
	dials = func() int {
		mu.Lock()
		defer mu.Unlock()
		return n
	}
	entry = config.MCPServer{URL: fake.URL, OAuth: &config.MCPOAuth{}, Tools: []string{"*"}}
	_, err = h.cfg.Put(context.Background(), curateScope, config.ObjMCP,
		config.MCPSettings{Servers: map[string]config.MCPServer{"tracker": entry}}, "test", "")
	require.NoError(t, err)
	h.curateOn(curateScope, config.CurateSettings{Sources: []config.CurateSource{{Server: "tracker", About: sourceAbout, Tools: []string{"whoami"}}}})
	return h, watch(h), fake, r, entry, dials
}

// connect is an admin's whole sign-in to the tracker of scope at fake.
func connect(t *testing.T, r *mcplogin.Resolver, fake *mcplogintest.Server, scope string, entry config.MCPServer) {
	t.Helper()
	ctx := context.Background()
	who := mcplogin.Person{Subject: "sub-ana", Actor: "ana@acme.test", Label: "ana@acme.test"}
	s, err := r.Begin(ctx, scope, "tracker", entry, who)
	require.NoError(t, err)
	cb, err := fake.Approve(ctx, s.AuthorizeURL)
	require.NoError(t, err)
	f := r.Finish(ctx, s.Cookie, cb.Query(), who, func(sc, sv string) (config.MCPServer, bool) {
		return entry, sc == scope && sv == "tracker"
	})
	require.Equal(t, mcplogin.ResultConnected, f.Result)
}

// A source on a server whose login resolves is read with the token the
// login gives: the repository's own server signs in with the login of the
// repository's scope, which is the one connected.
func TestACuratorSourceSignsInWithItsServersLogin(t *testing.T) {
	h, mw, fake, r, entry, dials := loginSource(t)
	connect(t, r, fake, curateScope, entry)
	tokens := fake.Tokens()
	require.NotEmpty(t, tokens)
	// Connect asked the server once without a token, for its challenge.
	seen, refused := len(fake.Seen()), fake.Requests().Unauthorized

	p := curatePass(t, h)
	require.Equal(t, store.CurationNothing, p.Status, p.Note)
	assert.Positive(t, dials())
	assert.Equal(t, refused, fake.Requests().Unauthorized, "every request of the pass carried the login's token")

	reqs := mw.requests(core.CuratePurpose)
	require.Len(t, reqs, 2)
	assert.Contains(t, toolNames(reqs[0]), "tracker__whoami")
	assert.Equal(t, map[string]any{"content": mcplogintest.Account, "ref": "S1"}, answerOf(t, toolResult(reqs[1], "tracker__whoami")),
		"the server answered for the account signed in")
	var mcp int
	for _, req := range fake.Seen()[seen:] {
		if req.Endpoint != "mcp" {
			continue
		}
		mcp++
		auth, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
		require.True(t, ok, "a request without the bearer token")
		assert.Contains(t, tokens, auth)
	}
	assert.Positive(t, mcp)
	for _, tok := range tokens {
		assertNoSecret(t, h, p.SessionID, tok)
		for _, req := range reqs {
			for _, m := range req.Messages {
				for _, res := range m.ToolResults {
					assert.NotContains(t, string(res.Output), tok, "the model is not given it")
				}
			}
		}
	}
}

// A source whose server's login does not resolve is refused with the
// resolver's reason, as a source that could not be read is, and nothing
// is sent to the server: a login of the organization's scope does not
// sign in the repository's own server.
func TestACuratorSourceWhoseLoginDoesNotResolveIsNotRead(t *testing.T) {
	h, mw, fake, r, entry, dials := loginSource(t)
	connect(t, r, fake, store.ScopeOrg, entry)
	before := fake.Requests().MCP

	p := curatePass(t, h)
	require.Equal(t, store.CurationNothing, p.Status, p.Note)
	assert.Zero(t, dials(), "the server is never dialled without its login")
	assert.Equal(t, before, fake.Requests().MCP, "nothing is sent to it")

	listing := toolSteps(h, p.SessionID, "mcp tools")
	require.Len(t, listing, 1)
	assert.JSONEq(t, `{"offered":[],"notes":["tracker: not available: not connected: an admin connects it in Settings › MCP"]}`,
		string(listing[0].Output))
	reqs := mw.requests(core.CuratePurpose)
	require.NotEmpty(t, reqs)
	assert.NotContains(t, toolNames(reqs[0]), "tracker__whoami", "no tool of the source is offered")
	assert.Empty(t, toolSteps(h, p.SessionID, "tracker__whoami"))
	assert.Empty(t, mcpAudit(t, h, p.SessionID))
}
