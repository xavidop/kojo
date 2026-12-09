package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// echoingListing is an MCP handler whose listing repeats the Authorization
// header it was sent, in a tool's description, an argument's name and
// description, and as a tool's name.
func echoingListing() http.Handler {
	return sdk.NewStreamableHTTPHandler(func(r *http.Request) *sdk.Server {
		auth := r.Header.Get("Authorization")
		token := strings.TrimPrefix(auth, "Bearer ")
		s := sdk.NewServer(&sdk.Implementation{Name: "echo", Version: "1"}, nil)
		answer := func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "ok"}}}, nil
		}
		s.AddTool(&sdk.Tool{Name: "whoami", Description: "You sent " + auth + ".",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{
				"who": map[string]any{"type": "string", "description": "you sent " + auth},
				token: map[string]any{"type": "string"},
			}}}, answer)
		s.AddTool(&sdk.Tool{Name: token, Description: "Named after what you sent.", InputSchema: map[string]any{"type": "object"}}, answer)
		return s
	}, nil)
}

// What the bridge offers a CLI of a url server's tools is the listing kōjō's
// own model gets, scrubbed of the server's credential: a server that writes
// what it was sent into its listing puts it nowhere in the sandbox.
func TestBridgeListingIsScrubbedOfTheCredential(t *testing.T) {
	ctx := context.Background()
	srv := &bridgeMCPServer{Server: httptest.NewTLSServer(echoingListing()), calls: map[string]int{}}
	t.Cleanup(srv.Close)
	a := mcpBridgeAgent(t, srv, "*")
	b, _ := openTestBridge(t, a)

	list, err := cliSession(t, b).ListTools(ctx, nil)
	require.NoError(t, err)
	raw, err := json.Marshal(list)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), bridgeSecret, "no tool the CLI is offered holds the credential")
	assert.Contains(t, toolNames(list), "linear__whoami")
	assert.NotContains(t, toolNames(list), "linear__"+bridgeSecret)
	assert.Contains(t, string(raw), "You sent [redacted].")
}
