package core

import (
	"regexp"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fenceOpening is the first line of a fence: its label and its token.
var fenceOpening = regexp.MustCompile(`^<([a-z][a-z-]*)-([0-9a-z]+)>\n`)

// tokenOf returns the token of the fence f opens with, checking that the
// fence is closed with the same one.
func tokenOf(t *testing.T, f string) string {
	t.Helper()
	m := fenceOpening.FindStringSubmatch(f)
	require.NotNil(t, m, "a fence: %q", f)
	require.Contains(t, f, "\n</"+m[1]+"-"+m[2]+">\n", "closed with its own token")
	return m[2]
}

// Every fence draws its own token: fences made one after another, in the
// same millisecond, never share one, so the fences of one prompt do not
// either; and the token does not follow the clock, so two fences made while
// it stands still still differ.
func TestEachFenceDrawsItsOwnToken(t *testing.T) {
	seen := map[string]bool{}
	for range 2000 {
		tok := tokenOf(t, fence("memories", "text", "note"))
		require.Regexp(t, `^[0-9a-z]{12}$`, tok, "the length and alphabet the fences' readers take")
		require.False(t, seen[tok], "the token %s was drawn twice", tok)
		seen[tok] = true
	}

	// In a synctest bubble the clock does not move while nothing waits.
	synctest.Test(t, func(t *testing.T) {
		a := tokenOf(t, untrusted("request", "one"))
		b := tokenOf(t, untrusted("request", "two"))
		assert.NotEqual(t, a, b, "two fences made at one instant")
	})
}
