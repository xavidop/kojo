package core

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/alerts"
)

// An alert is an event nobody asked for: its session has no person, so no
// personal memory is read or written for it.
func TestAlertHasNoPerson(t *testing.T) {
	req := store.Request{Surface: "sentry", Kind: store.KindAlert, Actor: store.Actor{ID: "alert:sentry:api", Name: "Sentry alert", Trusted: true}}
	assert.Empty(t, personOf(config.MemorySettings{}, req))
}

func TestAlertText(t *testing.T) {
	t.Run("a message event", func(t *testing.T) {
		text := alertText(alerts.Alert{Source: "sentry", IssueID: "7", Project: "api", Title: "Payment provider answered 503\nretry later", Level: "warning"})
		assert.Contains(t, text, "sentry issue 7 in project api\n")
		assert.Contains(t, text, "Title: Payment provider answered 503 retry later\n", "a header line stays one line")
		assert.Contains(t, text, "no exception or stack trace")
		assert.NotContains(t, text, "Stack trace")
	})

	t.Run("no application frames", func(t *testing.T) {
		text := alertText(alerts.Alert{Source: "sentry", IssueID: "7", Project: "api", Exceptions: []alerts.Exception{{Type: "TypeError",
			Value: "x is undefined", Frames: []alerts.Frame{{File: "node_modules/a.js", Line: 1, ContextLine: -1}, {Module: "b", ContextLine: -1}}}}})
		assert.Contains(t, text, "TypeError: x is undefined\n")
		assert.True(t, strings.HasSuffix(text, "  b\n  node_modules/a.js:1"), "the frame that raised first comes first")
		assert.NotContains(t, text, "application code")
	})

	t.Run("the frame that raised first, with its source", func(t *testing.T) {
		seen := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
		text := alertText(alerts.Alert{Source: "sentry", IssueID: "7", ShortID: "API-7", Project: "api", Environment: "production", Release: "api@1.2",
			Transaction: "/cart", Rule: "New errors", Count: 37, Users: 5, FirstSeen: seen, LastSeen: seen.Add(time.Hour), URL: "https://sentry.test/7/",
			Exceptions: []alerts.Exception{
				{Type: "KeyError", Value: "'sku'", Frames: []alerts.Frame{{File: "cart.py", Line: 3, ContextLine: -1}}},
				{Type: "ValueError", Value: "bad cart", Frames: []alerts.Frame{
					{File: "app.py", Function: "main", Line: 90, ContextLine: -1},
					{File: "cart.py", Function: "total", Line: 12, InApp: true, Context: []string{"def total(items):", "    return sum(i.price for i in items)", ""}, ContextLine: 1},
				}},
			}})
		assert.Contains(t, text, "sentry issue API-7 in project api: https://sentry.test/7/\n")
		for _, l := range []string{"Environment: production", "Release: api@1.2", "Transaction: /cart", "Alert rule: New errors",
			"Events: 37, users: 5", "First seen: 2026-12-01T09:00:00Z, last seen: 2026-12-01T10:00:00Z"} {
			assert.Contains(t, text, l+"\n")
		}
		assert.Contains(t, text, "  cart.py:12 in total (application code)\n    def total(items):\n  >     return sum(i.price for i in items)\n")
		assert.Less(t, strings.Index(text, "ValueError"), strings.Index(text, "KeyError"), "the last exception raised comes first")
		assert.Less(t, strings.Index(text, "cart.py:12"), strings.Index(text, "app.py:90"), "newest frame first")
	})

	t.Run("bounds", func(t *testing.T) {
		var frames []alerts.Frame
		for i := range 60 {
			frames = append(frames, alerts.Frame{File: fmt.Sprintf("f%02d.go", i), Line: i + 1, InApp: i%2 == 0,
				Context: []string{strings.Repeat("y", 1000)}, ContextLine: 0})
		}
		text := alertText(alerts.Alert{Source: "sentry", IssueID: "7", Project: "api", Exceptions: []alerts.Exception{
			{Type: "Error", Value: strings.Repeat("x", 5000), Frames: frames}}})
		assert.Equal(t, maxAlertValue, strings.Count(text, "x"), "the message is cut")
		assert.Equal(t, maxAlertFrames, strings.Count(text, ".go:"), "40 frames are written")
		assert.Contains(t, text, "f59.go:60")
		assert.NotContains(t, text, "f19.go:20")
		assert.Contains(t, text, "… 20 more frames")
		assert.NotContains(t, text, strings.Repeat("y", maxAlertLine+1), "a source line is cut")

		var many []alerts.Exception
		for range 20 {
			many = append(many, alerts.Exception{Type: "Error", Value: strings.Repeat("z", 1900), Frames: frames[:2]})
		}
		text = alertText(alerts.Alert{Source: "sentry", IssueID: "7", Project: "api", Exceptions: many})
		assert.LessOrEqual(t, len(text), maxAlertText+len("…"), "the whole request is cut")
		assert.True(t, strings.HasSuffix(text, "…"))
	})
}

func TestAlertLines(t *testing.T) {
	assert.Empty(t, alertLines(nil))
	got := alertLines(&store.AlertRef{Source: "sentry", IssueID: "7", ShortID: "API-7", URL: "https://sentry.test/7/",
		Title: "@ana broke [it](javascript:alert(1))", Count: 37, FirstSeen: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)})
	assert.Contains(t, got, `Sentry issue [API\-7](https://sentry.test/7/): `)
	assert.Contains(t, got, "@\u200bana broke \\[it\\]\\(javascript\\:alert\\(1\\)\\)", "the title is inert")
	assert.Contains(t, got, "37 events since 2026-12-01.")
	assert.Contains(t, got, "stays a draft")

	got = alertLines(&store.AlertRef{Source: "sentry", IssueID: "7", URL: "javascript:alert(1)"})
	assert.Contains(t, got, "Sentry issue 7\n")
	assert.NotContains(t, got, "javascript:", "only an http(s) address is linked")
}

func TestCapForAlert(t *testing.T) {
	for _, act := range []string{actAutoMerge, actAskMerge, actAskOpen, actReadyPR} {
		assert.Equal(t, actDraftPR, capForAlert(decision{Action: act}).Action, act)
	}
	d := decision{actDraftPR, "the critic rejected it"}
	assert.Equal(t, d, capForAlert(d), "a draft keeps its own reason")
}
