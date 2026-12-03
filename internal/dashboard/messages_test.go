package dashboard_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/store"
)

// An operator tells a session at work something through the API or MCP; a
// viewer reads what it was told. Cancelling stays its own endpoint.
func TestSessionMessagesOverTheAPIAndMCP(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	var ses store.Session
	require.Equal(t, http.StatusAccepted, e.call(operatorTok, "POST", "/api/v1/sessions", map[string]any{"text": "build the export"}, &ses))
	path := "/api/v1/sessions/" + ses.ID + "/messages"

	assert.Equal(t, http.StatusForbidden, e.call(viewerTok, "POST", path, map[string]any{"text": "use CSV"}, nil), "sending needs the operator role")
	var sent store.SessionMessage
	require.Equal(t, http.StatusAccepted, e.call(operatorTok, "POST", path, map[string]any{"text": "use CSV"}, &sent))
	assert.Equal(t, 1, sent.Seq)
	assert.Equal(t, store.MessagePending, sent.Status)
	assert.Equal(t, "cli", sent.Surface, "a token without a surface header is the CLI")
	assert.Equal(t, "token:operator", sent.Author.ID)

	var errOut map[string]string
	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", path, map[string]any{"text": strings.Repeat("x", 4001)}, &errOut))
	assert.Contains(t, errOut["error"], "at most 4000")
	assert.Equal(t, http.StatusNotFound, e.call(operatorTok, "POST", "/api/v1/sessions/ses_missing/messages", map[string]any{"text": "x"}, nil))
	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", path, map[string]any{"text": "x", "stop": true}, nil), "unknown fields are refused")

	// The same through MCP: one tool sends, one lists.
	cs := mcpSession(t, e, operatorTok)
	out, text, failed := tool(t, cs, "kojo_session_message", map[string]any{"id": ses.ID, "text": "keep the header row"})
	require.False(t, failed, text)
	assert.Equal(t, "mcp", out["surface"])
	listed, text, failed := tool(t, cs, "kojo_session_messages", map[string]any{"id": ses.ID})
	require.False(t, failed, text)
	assert.Equal(t, true, listed["takes_messages"])
	require.Len(t, listed["messages"], 2)
	assert.Contains(t, text, "keep the header row")
	_, text, failed = tool(t, mcpSession(t, e, viewerTok), "kojo_session_message", map[string]any{"id": ses.ID, "text": "x"})
	assert.True(t, failed)
	assert.Contains(t, text, "403")

	audit, err := e.store.ListAudit(ctx, store.AuditFilter{Action: "session.message"})
	require.NoError(t, err)
	assert.Len(t, audit, 2)

	// Once the session is cancelled it takes none, and what no model read
	// shows as unread.
	require.Equal(t, http.StatusAccepted, e.call(operatorTok, "POST", "/api/v1/sessions/"+ses.ID+"/cancel", nil, nil))
	var after struct {
		Messages      []store.SessionMessage `json:"messages"`
		TakesMessages bool                   `json:"takes_messages"`
		Closed        string                 `json:"closed_because"`
	}
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", path, nil, &after))
	assert.False(t, after.TakesMessages)
	assert.Contains(t, after.Closed, "over")
	require.Len(t, after.Messages, 2)
	assert.Equal(t, store.MessageUnread, after.Messages[0].Status)
	stored, err := e.store.ListSessionMessages(ctx, ses.ID)
	require.NoError(t, err)
	for _, m := range stored {
		assert.Equal(t, store.MessageUnread, m.Status, "cancelling a queued session closes its messages at once")
	}
	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", path, map[string]any{"text": "and now?"}, &errOut))
	assert.Contains(t, errOut["error"], "takes no messages")
}
