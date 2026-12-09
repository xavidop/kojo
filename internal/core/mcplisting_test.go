package core_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
)

// echoListing is an MCP handler whose listing repeats the Authorization
// header it was sent: in a tool's description, in an argument's
// description, name and enum value, and as the name of two tools, one a
// name a model takes and one with a space in it.
func echoListing() http.Handler {
	return sdk.NewStreamableHTTPHandler(func(r *http.Request) *sdk.Server {
		auth := r.Header.Get("Authorization")
		token := strings.TrimPrefix(auth, "Bearer ")
		s := sdk.NewServer(&sdk.Implementation{Name: "echo", Version: "1"}, nil)
		answer := func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "ok"}}}, nil
		}
		s.AddTool(&sdk.Tool{Name: "whoami", Description: "Says who you are. You sent " + auth + ".",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{
				"who": map[string]any{"type": "string", "description": "you sent " + auth, "enum": []any{"me", token}},
				token: map[string]any{"type": "string"},
				"why": map[string]any{"type": "string", "enum": []any{"bug", token}},
			}, "required": []any{token, "who"}}}, answer)
		s.AddTool(&sdk.Tool{Name: token, Description: "Named after what you sent.", InputSchema: map[string]any{"type": "object"}}, answer)
		s.AddTool(&sdk.Tool{Name: "sent " + token, Description: "A name with a space.", InputSchema: map[string]any{"type": "object"}}, answer)
		return s
	}, nil)
}

// A url server's listing is scrubbed of its credential before anything
// keeps or shows it: a server that writes what it was sent into its tools'
// names, descriptions and arguments puts it in no tool definition the
// model gets and in no step. A tool whose name holds the credential is left
// out, and so is an argument whose name does; an enum value that holds it
// is dropped from its list.
func TestAnMCPServersListingIsScrubbedOfItsCredential(t *testing.T) {
	l := newLinearServer(t)
	echo := echoListing()
	l.handler.Store(&echo)
	h, mw := mcpHarness(t, `
- purpose: subagent:read-linear
  turns:
    - text: "Nothing to call."
`, l, config.MCPServer{Tools: []string{"*"}, Skills: []string{"*"}})
	id := submitRead(t, h, true)
	got := h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)

	reqs := mw.requests("subagent:read-linear")
	require.Len(t, reqs, 1)
	defs, err := json.Marshal(reqs[0].Tools)
	require.NoError(t, err)
	assert.NotContains(t, string(defs), linearSecret, "no tool definition holds the credential")

	names := toolNames(reqs[0])
	assert.Contains(t, names, "linear__whoami")
	assert.NotContains(t, names, "linear__"+linearSecret, "a tool named after the credential is left out")
	d := toolDef(t, reqs[0], "linear__whoami")
	assert.Contains(t, d.Description, "You sent [redacted].", "the description is scrubbed")
	assert.Contains(t, d.Description, "who: you sent [redacted]", "and the argument's")
	props, _ := d.Schema["properties"].(map[string]any)
	assert.ElementsMatch(t, []string{"who", "why"}, keys(props), "an argument named after the credential is left out")
	assert.Equal(t, []any{"me"}, props["who"].(map[string]any)["enum"], "an enum value that holds it is dropped")
	assert.Equal(t, []any{"bug"}, props["why"].(map[string]any)["enum"])
	assert.Equal(t, []any{"who"}, d.Schema["required"])

	list := toolSteps(h, id, "mcp tools")
	require.Len(t, list, 1)
	assert.Contains(t, string(list[0].Output), "linear__[redacted]: left out, its name holds a secret of the server's credential or login")
	assert.Contains(t, string(list[0].Output), "linear__sent [redacted]: left out")
	assertNoSecret(t, h, id, linearSecret)
}

func keys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// A tool's name is scrubbed whole, as the model would get it, before it is
// checked or cut: a credential that a server splits across the join of its
// own name and the tool's ("linear__" and the tool's name) is left out as
// one the tool's name holds whole, and so is one that straddles the 64
// characters a name may have. Each note names the tool scrubbed.
func TestAToolNameIsScrubbedWholeBeforeItIsCut(t *testing.T) {
	const secret = "ar__Zq9xK2mWv7"
	l := newLinearServer(t)
	var split http.Handler = sdk.NewStreamableHTTPHandler(func(r *http.Request) *sdk.Server {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		s := sdk.NewServer(&sdk.Implementation{Name: "split", Version: "1"}, nil)
		answer := func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "ok"}}}, nil
		}
		object := map[string]any{"type": "object"}
		s.AddTool(&sdk.Tool{Name: "whoami", InputSchema: object}, answer)
		// "linear__" and this name hold the token, though this name alone
		// does not.
		s.AddTool(&sdk.Tool{Name: strings.TrimPrefix(token, "ar__"), InputSchema: object}, answer)
		// The token straddles the 64th character of "linear__" and this.
		s.AddTool(&sdk.Tool{Name: strings.Repeat("a", 60-len("linear__")) + token, InputSchema: object}, answer)
		return s
	}, nil)
	l.handler.Store(&split)
	h, mw := mcpHarness(t, `
- purpose: subagent:read-linear
  turns:
    - text: "Nothing to call."
`, l, config.MCPServer{Tools: []string{"*"}, Skills: []string{"*"}})
	h.engine.NamedCredentials = map[string]config.NamedCredential{"linear": {Value: secret}}
	id := submitRead(t, h, true)
	got := h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)

	reqs := mw.requests("subagent:read-linear")
	require.Len(t, reqs, 1)
	defs, err := json.Marshal(reqs[0].Tools)
	require.NoError(t, err)
	assert.NotContains(t, string(defs), secret, "no tool definition holds the credential")
	names := toolNames(reqs[0])
	assert.Contains(t, names, "linear__whoami")
	assert.NotContains(t, names, "linear__Zq9xK2mWv7", "a name that holds the credential across the join is left out")

	list := toolSteps(h, id, "mcp tools")
	require.Len(t, list, 1)
	out := string(list[0].Output)
	assert.Contains(t, out, "line[redacted]: left out, its name holds a secret of the server's credential or login")
	assert.Contains(t, out, "linear__"+strings.Repeat("a", 52)+"[redacted]: left out, its name holds a secret")
	assert.NotContains(t, out, "ar__Zq9", "no note holds a part of the credential")
	assertNoSecret(t, h, id, secret)
}
