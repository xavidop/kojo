package alerts_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/surfaces/alerts"
)

// An alert travels as JSON (the fake's webhook body, the dashboard): what
// the source did not say is left out, and times survive the round trip.
func TestAlertJSON(t *testing.T) {
	b, err := json.Marshal(alerts.Alert{Source: "sentry", IssueID: "42", Project: "api"})
	require.NoError(t, err)
	assert.JSONEq(t, `{"source":"sentry","issue_id":"42","project":"api"}`, string(b))

	seen := time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)
	in := alerts.Alert{Source: "sentry", IssueID: "42", FirstSeen: seen, Exceptions: []alerts.Exception{{Type: "TypeError",
		Frames: []alerts.Frame{{File: "app.js", Line: 3, InApp: true, Context: []string{"a", "b"}, ContextLine: 1}}}}}
	b, err = json.Marshal(in)
	require.NoError(t, err)
	var out alerts.Alert
	require.NoError(t, json.Unmarshal(b, &out))
	assert.Equal(t, in, out)
}
