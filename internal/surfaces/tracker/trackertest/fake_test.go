package trackertest_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/surfaces/tracker"
	"github.com/xavidop/kojo/internal/surfaces/tracker/trackertest"
)

func TestFake(t *testing.T) {
	ctx := context.Background()
	f := trackertest.New("jira")
	id := f.AddTicket(tracker.Ticket{Key: "PAY-7", Title: "Refunds fail", Status: "To Do"})
	tk, err := f.GetTicket(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "jira", tk.Tracker)
	assert.Equal(t, "https://tracker.test/jira/"+id, tk.URL)
	_, err = f.GetTicket(ctx, "nope")
	require.ErrorIs(t, err, tracker.ErrNotFound)

	u, err := f.Comment(ctx, id, "hello")
	require.NoError(t, err)
	assert.Contains(t, u, tk.URL)
	assert.Equal(t, []trackertest.Posted{{TicketID: id, Text: "hello"}}, f.Posted())
	tk, err = f.GetTicket(ctx, id)
	require.NoError(t, err)
	require.Len(t, tk.Comments, 1, "kōjō's comment is on the ticket")

	require.NoError(t, f.Move(ctx, id, tracker.StageStarted))
	assert.Empty(t, f.Moved(), "no status configured: nothing moves")
	f.Statuses = map[tracker.Stage]string{tracker.StageStarted: "In Progress"}
	require.NoError(t, f.Move(ctx, id, tracker.StageStarted))
	require.NoError(t, f.Move(ctx, id, tracker.StageStarted))
	assert.Len(t, f.Moved(), 1, "a ticket already there is left alone")

	body, err := json.Marshal([]tracker.Event{{Kind: tracker.EventAssigned, TicketID: id, DeliveryID: "d1"}})
	require.NoError(t, err)
	r := httptest.NewRequest(http.MethodPost, "/webhooks/jira", bytes.NewReader(body))
	_, err = f.ParseWebhook(r, body)
	require.ErrorIs(t, err, tracker.ErrBadSignature)
	r.Header.Set(trackertest.SignatureHeader, f.Sign(body))
	d, err := f.ParseWebhook(r, body)
	require.NoError(t, err)
	assert.Equal(t, id, d.Events[0].TicketID)
}
