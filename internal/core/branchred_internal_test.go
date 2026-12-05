package core

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// A red default branch's fix changes code and nothing more: no team
// memory, no schedules, no linked repositories.
func TestOperatorTrustedLeavesOutRedFixes(t *testing.T) {
	assert.False(t, operatorTrusted(store.Request{Kind: store.KindBranchRed, Actor: store.Actor{ID: "ci:main", Trusted: true}}))
	assert.False(t, operatorTrusted(store.Request{Kind: store.KindAlert, Actor: store.Actor{Trusted: true}}))
	assert.True(t, operatorTrusted(store.Request{Kind: store.KindMention, Actor: store.Actor{ID: "ana", Trusted: true}}))
}

func TestCapForRed(t *testing.T) {
	for _, act := range []string{actAutoMerge, actAskMerge, actAskOpen, actReadyPR} {
		dec := capForRed(decision{act, "the policy"})
		assert.Equal(t, actDraftPR, dec.Action, act)
		assert.Contains(t, dec.Reason, "a failed check on the default branch")
	}
	draft := decision{actDraftPR, "rejected"}
	assert.Equal(t, draft, capForRed(draft), "a draft keeps its own reason")
}

func TestRedText(t *testing.T) {
	ev := &forge.Event{Title: "unit", Text: "see the run", HTMLURL: "https://ci.test/1"}
	text, check := redText(ev, []forge.CheckRun{
		{Name: "lint", State: forge.ChecksSuccess, Output: "fine"},
		{Name: "unit", State: forge.ChecksFailure, Output: "expected 5", URL: "https://ci.test/2"},
		{Name: "e2e", State: forge.ChecksFailure, Output: "timeout"},
	})
	assert.Equal(t, "Check failed: unit\nhttps://ci.test/2\n\nexpected 5\n\nCheck failed: e2e\n\n\ntimeout", text)
	assert.Equal(t, &store.CheckRef{Name: "unit", URL: "https://ci.test/2"}, check)

	text, check = redText(ev, nil)
	assert.Equal(t, "Check failed: unit\n\nsee the run", text, "the event's own words when the forge lists no failure")
	assert.Equal(t, &store.CheckRef{Name: "unit", URL: "https://ci.test/1"}, check)

	big := strings.Repeat("x", 15000)
	var runs []forge.CheckRun
	for range 5 {
		runs = append(runs, forge.CheckRun{Name: "unit", State: forge.ChecksFailure, Output: big})
	}
	text, _ = redText(ev, runs)
	assert.LessOrEqual(t, len(text), maxRedText)
	assert.Equal(t, 3, strings.Count(text, "Check failed: unit"), "as many whole checks as fit")
}

func TestRedLines(t *testing.T) {
	req := store.Request{Kind: store.KindBranchRed, Ref: "main", SHA: "0123456789abcdef0123456789abcdef01234567",
		Check: &store.CheckRef{Name: "unit *tests*", URL: "https://ci.test/2", SHA: "0123456789abcdef0123456789abcdef01234567"}}
	lines := redLines(req)
	assert.Contains(t, lines, "Fixes the failing check [unit \\*tests\\*](https://ci.test/2) on `main` at `0123456789ab`.")
	req.Check.URL = "javascript:alert(1)"
	assert.NotContains(t, redLines(req), "javascript:", "only web addresses are linked")
	assert.Empty(t, redLines(store.Request{Kind: store.KindMention}))
}

// A linked repository is read-only for a red fix, and the reason names
// what started the session.
func TestLinkedReadOnlyForNarrowTrust(t *testing.T) {
	red := linkedReadOnly(store.Request{Kind: store.KindBranchRed, Repo: "github/acme/web", Actor: store.Actor{ID: "ci:main", Trusted: true}})
	assert.Contains(t, red, "a failed check on the default branch started the session")
	assert.Contains(t, red, "github/acme/web")
	assert.NotContains(t, red, "alert")
	alert := linkedReadOnly(store.Request{Kind: store.KindAlert, Repo: "github/acme/api", Actor: store.Actor{Trusted: true}})
	assert.Contains(t, alert, "a production alert started the session")
}
