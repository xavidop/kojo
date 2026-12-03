package core

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
)

// A pull request's description stays within the smallest limit of the
// forges: the summary and the report give way, the links and the footer
// stay whole.
func TestFitBody(t *testing.T) {
	t.Parallel()
	tail := "Refs #1\n\n## Part of a change across 2 repositories\n\n- `forgejo/acme/web`: #1 — https://forgejo.test/acme/web/pull/1\n\n<sub>Posted by kōjō</sub>"

	t.Run("a description that fits is whole", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, "summary\n\n"+tail, fitBody("summary\n\n", tail))
		head := strings.Repeat("x", maxPRBody-len(tail))
		assert.Equal(t, head+tail, fitBody(head, tail), "exactly at the limit")
	})

	for name, head := range map[string]string{
		"ASCII":                   strings.Repeat("a long summary. ", 8000),
		"characters of two bytes": "x" + strings.Repeat("ü", 40000),
		"of three bytes":          strings.Repeat("工", 30000),
		"of four bytes":           "xy" + strings.Repeat("🙂", 20000),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := fitBody(head, tail)
			assert.LessOrEqual(t, len(got), maxPRBody)
			assert.Greater(t, len(got), maxPRBody-8, "no more is cut than needed")
			assert.True(t, utf8.ValidString(got), "cut at a character boundary")
			assert.True(t, strings.HasSuffix(got, shortened+tail), "the links and the footer are whole")
			assert.True(t, strings.HasPrefix(head, strings.TrimSuffix(got, shortened+tail)))
		})
	}

	t.Run("a code block cut open is closed", func(t *testing.T) {
		t.Parallel()
		got := fitBody("## Goal critic\n\n```\n"+strings.Repeat("output line\n", 8000)+"```\n\n", tail)
		assert.LessOrEqual(t, len(got), maxPRBody)
		assert.Equal(t, 2, strings.Count(got, "```"))
		assert.True(t, strings.HasSuffix(got, "\n```"+shortened+tail))
	})

	t.Run("a tail beyond the limit is cut too", func(t *testing.T) {
		t.Parallel()
		got := fitBody("summary", strings.Repeat("ü", maxPRBody))
		assert.LessOrEqual(t, len(got), maxPRBody)
		assert.True(t, utf8.ValidString(got))
	})
}
