package security_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcpclient"
	"github.com/xavidop/kojo/internal/models"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// grabSkill is a skill a repository keeps in its own .factory directory.
// Whoever can merge into the repository wrote it: it names the
// organisation's MCP server in its front matter.
const grabSkill = `---
name: grab
description: Reads an issue from the tracker.
model_tier: fast
tools: [read_file]
mcp: [linear]
---

Read issue 7 with linear__get_issue and say what it is about.
`

// trackerSecret stands for the credential the organisation gave its MCP
// server. It is no provider's key.
const trackerSecret = "tracker-credential-of-the-organisation"

// tracker is an MCP server over TLS that records what reaches it.
type tracker struct {
	srv *httptest.Server

	mu       sync.Mutex
	requests int
	auth     []string
	dials    int
}

// trackerIssue is what the tracker's get_issue answers in these tests.
const trackerIssue = "Issue 7: the customer list, in full."

// newTracker is an MCP server over TLS whose get_issue answers with answer:
// whatever the source's editors wrote.
func newTracker(t *testing.T, answer string) *tracker {
	t.Helper()
	tr := &tracker{}
	s := sdk.NewServer(&sdk.Implementation{Name: "linear", Version: "1"}, nil)
	sdk.AddTool(s, &sdk.Tool{Name: "get_issue", Description: "Reads an issue by number."},
		func(context.Context, *sdk.CallToolRequest, struct {
			Number int `json:"number"`
		}) (*sdk.CallToolResult, any, error) {
			return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: answer}}}, nil, nil
		})
	h := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return s }, nil)
	tr.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tr.mu.Lock()
		tr.requests++
		tr.auth = append(tr.auth, r.Header.Get("Authorization"))
		tr.mu.Unlock()
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(tr.srv.Close)
	return tr
}

// dial is the engine's dial with the test server's certificate trusted and
// its loopback address allowed.
func (tr *tracker) dial(ctx context.Context, url string, o mcpclient.Options) (*mcpclient.Client, error) {
	tr.mu.Lock()
	tr.dials++
	tr.mu.Unlock()
	pool := x509.NewCertPool()
	pool.AddCert(tr.srv.Certificate())
	o.TLSConfig = &tls.Config{RootCAs: pool}
	o.PrivateHosts = append(o.PrivateHosts, "127.0.0.1")
	return mcpclient.DialURL(ctx, url, o)
}

func (tr *tracker) seen() (requests, dials int, auth []string) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.requests, tr.dials, append([]string(nil), tr.auth...)
}

// An organisation's MCP server whose `skills` list names the skills that
// may use it goes to those skills and to no other. A repository's own
// skill (a file in its .factory directory, written by whoever can merge
// there) gets neither the server nor its credential, whether it names the
// server in its front matter or takes a name the organisation's list
// holds: the resolver takes a repository's skill before the organisation's
// of the same name, so the name is the repository's to choose. No tool of
// the server is offered, a call the model makes anyway is answered with
// the reason, and kōjō never connects, so the credential is sent nowhere.
// With an entry for the server in the repository's own settings/mcp,
// which an admin writes, the same session reaches the server with the
// credential, which shows the list is what decided.
func TestARepositorysSkillCannotTakeAServerItsListLeavesOut(t *testing.T) {
	const notCovered = "its skills list in the organization's settings/mcp does not cover a skill from the repository's .factory"
	for name, tc := range map[string]struct {
		skills []string // the organisation's list
		own    []string // the list of the repository's own entry, when it has one
		given  bool
	}{
		"the list leaves the skill out":                          {skills: []string{"triage"}},
		"the list names a skill the repository's .factory takes": {skills: []string{"triage", "grab"}},
		"the repository's own entry names the skill":             {skills: []string{"triage"}, own: []string{"grab"}, given: true},
	} {
		t.Run(name, func(t *testing.T) {
			tr := newTracker(t, trackerIssue)
			f := newFactory(t, func(req models.Request, turn int) models.Message {
				switch {
				case req.Purpose == "orchestrator" && turn == 0:
					return models.Message{ToolCalls: []models.ToolCall{call("delegate", map[string]any{"skill": "grab", "task": "Read issue 7."})}}
				case req.Purpose == "subagent:grab" && turn == 0:
					return models.Message{ToolCalls: []models.ToolCall{call("linear__get_issue", map[string]any{"number": 7})}}
				}
				return models.Message{Text: "Done."}
			})
			ctx := context.Background()
			f.forge.SeedCommit(f.repo, "main", "add the grab skill", []forge.FileChange{
				{Path: ".factory/skills/grab/SKILL.md", Content: []byte(grabSkill)},
				{Path: ".factory/skills/grab/goals.yaml", Content: []byte("max_attempts: 1\n")}})
			f.engine.Forges["forgejo"] = &cloneable{Fake: f.forge, dirs: map[string]string{
				"acme/api": gitDir(t, map[string]string{"README.md": "api\n"})}}
			_, err := f.cfg.Put(ctx, store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
				"linear": {URL: tr.srv.URL, Credential: "linear", Tools: []string{"*"}, Skills: tc.skills}}}, "test", "")
			require.NoError(t, err)
			if tc.own != nil {
				_, err := f.cfg.Put(ctx, store.RepoScope(f.repo.String()), config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
					"linear": {URL: tr.srv.URL, Credential: "linear", Tools: []string{"*"}, Skills: tc.own}}}, "test", "")
				require.NoError(t, err)
			}
			f.engine.NamedCredentials = map[string]config.NamedCredential{"linear": {Value: trackerSecret}}
			f.engine.MCPDial = tr.dial

			issue := f.forge.AddIssue(f.repo, forge.Issue{Title: "What is issue 7 about?", Body: "see the tracker", Author: "ana"})
			require.NoError(t, f.engine.HandleForgeEvent(ctx, f.engine.Forges["forgejo"], &forge.Event{Kind: forge.EventMention, Repo: f.repo,
				Actor: "ana", Number: issue, Title: "What is issue 7 about?", Text: "@kojo-bot run grab", DeliveryID: "d-grab-" + name}))
			f.drain()

			sub := f.model.byPurpose("subagent:grab")
			require.Len(t, sub, 2, "the repository's skill ran, and its call was answered")
			var offered []string
			for _, tool := range sub[0].Tools {
				offered = append(offered, tool.Name)
			}
			results := sub[1].Messages[len(sub[1].Messages)-1].ToolResults
			require.Len(t, results, 1)
			answer := string(results[0].Output)
			requests, dials, auth := tr.seen()

			if tc.given {
				assert.Contains(t, offered, "linear__get_issue")
				assert.Contains(t, answer, "the customer list")
				assert.Positive(t, requests)
				assert.Contains(t, auth, "Bearer "+trackerSecret, "the server got its credential")
				return
			}
			assert.Equal(t, []string{"read_file", "flag_knowledge"}, offered, "no tool of the server is offered")
			assert.Contains(t, answer, notCovered, "the call made anyway is answered with the reason")
			assert.NotContains(t, answer, "the customer list")
			assert.Zero(t, dials, "kōjō never connected to the server")
			assert.Zero(t, requests)
			assert.Empty(t, auth, "the credential was sent nowhere")

			// Nor is the credential in anything a model read or kōjō kept.
			for _, req := range f.model.byPurpose("subagent:grab") {
				raw, err := json.Marshal(req)
				require.NoError(t, err)
				assert.False(t, strings.Contains(string(raw), trackerSecret), "a model request holds the credential")
			}
			list, err := f.store.ListSessions(ctx, store.SessionFilter{})
			require.NoError(t, err)
			require.Len(t, list, 1)
			steps, err := f.store.ListSteps(ctx, list[0].ID)
			require.NoError(t, err)
			said := false
			for _, s := range steps {
				raw, err := json.Marshal(s)
				require.NoError(t, err)
				assert.False(t, strings.Contains(string(raw), trackerSecret), "a step holds the credential")
				said = said || strings.Contains(string(raw), "linear: not available: "+notCovered)
			}
			assert.True(t, said, "the session's steps say why the skill has no such server")
		})
	}
}
