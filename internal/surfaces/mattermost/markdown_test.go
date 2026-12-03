package mattermost

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestToMattermost(t *testing.T) {
	const z = zeroWidthSpace
	for _, tc := range []struct{ name, in, want string }{
		{"plain Markdown is untouched", "# Title\n\n**bold** _it_ [link](https://x.example) ~~gone~~\n\n| a | b |\n|---|---|\n| 1 | 2 |", "# Title\n\n**bold** _it_ [link](https://x.example) ~~gone~~\n\n| a | b |\n|---|---|\n| 1 | 2 |"},
		{"channel-wide mentions", "@channel @all @here @Channel", "@" + z + "channel @" + z + "all @" + z + "here @" + z + "Channel"},
		{"user mentions", "thanks @octocat, (@ana) and @bo.", "thanks @" + z + "octocat, (@" + z + "ana) and @" + z + "bo."},
		{"at the start of a line", "one\n@all two", "one\n@" + z + "all two"},
		{"email addresses", "mail ana@example.com", "mail ana@example.com"},
		{"a lone at sign", "meet @ 5pm, a @ b", "meet @ 5pm, a @ b"},
		{"inline code", "run `echo @all` now, @all", "run `echo @all` now, @" + z + "all"},
		{"double backticks", "``a ` @all`` @all", "``a ` @all`` @" + z + "all"},
		{"an unclosed backtick is text", "it`s @all", "it`s @" + z + "all"},
		{"fenced code", "```sh\nnpm i @scope/pkg\n```\n@here", "```sh\nnpm i @scope/pkg\n```\n@" + z + "here"},
		{"tilde fence", "~~~\n@all\n~~~", "~~~\n@all\n~~~"},
		{"an unclosed fence runs to the end", "```\n@all\nmore @here", "```\n@all\nmore @here"},
		{"a longer fence closes only with as many", "````\n```\n@all\n````\n@all", "````\n```\n@all\n````\n@" + z + "all"},
		{"windows line ends", "a\r\nb @all", "a\nb @" + z + "all"},
		{"surrounding blank lines", "\n\nhello\n\n", "hello"},
		{"empty", "", ""},
	} {
		assert.Equal(t, tc.want, toMattermost(tc.in), tc.name)
	}
}

func TestSegmentsPutTogetherAreTheText(t *testing.T) {
	for _, in := range []string{
		"",
		"plain",
		"a `b` c ``d`` e",
		"```go\ncode\n```\ntext `x`\n~~~\nmore\n~~~\n",
		"```\nnever closed",
		"`unclosed and ```not a fence``` here",
		"   ```\nindented fence\n   ```",
		"    ```\nfour spaces is not a fence\n",
	} {
		var b strings.Builder
		for _, seg := range segments(in) {
			b.WriteString(seg.text)
		}
		assert.Equal(t, in, b.String())
	}

	segs := segments("a `b` c\n```\nd\n```\ne")
	require.Len(t, segs, 5)
	assert.Equal(t, []segment{{"a ", false}, {"`b`", true}, {" c\n", false}, {"```\nd\n```\n", true}, {"e", false}}, segs)
}

func TestTruncate(t *testing.T) {
	assert.Equal(t, "short", truncate("short", 10))
	assert.Equal(t, "exactly 10", truncate("exactly 10", 10))
	assert.Equal(t, "a long se…", truncate("a long sentence", 10))
	assert.Equal(t, "word…", truncate("word and more", 6), "no space before the ellipsis")
	assert.Equal(t, "ééé…", truncate("ééééééé", 4), "characters, not bytes")
	assert.Empty(t, truncate("anything", 0))
}

// checkPieces asserts what every split must hold: no piece over the limit,
// none empty, and every code block that is opened in a piece closed in it.
func checkPieces(t *testing.T, pieces []string, limit int) {
	t.Helper()
	for i, p := range pieces {
		assert.LessOrEqual(t, utf8.RuneCountInString(p), limit, "piece %d is too long", i)
		assert.NotEmpty(t, strings.TrimSpace(p), "piece %d is empty", i)
		open := false
		for line := range strings.SplitSeq(p, "\n") {
			if _, isFence := parseFence(line); isFence {
				open = !open
			}
		}
		assert.False(t, open, "piece %d leaves a code block open:\n%s", i, p)
	}
}

func TestSplitMarkdown(t *testing.T) {
	t.Run("a short text is one piece", func(t *testing.T) {
		assert.Equal(t, []string{"hello\n\nworld"}, splitMarkdown("\nhello\n\nworld\n", 100))
		assert.Nil(t, splitMarkdown(" \n\n ", 100))
		assert.Equal(t, []string{strings.Repeat("x", 100)}, splitMarkdown(strings.Repeat("x", 100), 100), "exactly the limit")
	})

	t.Run("cuts at a blank line", func(t *testing.T) {
		text := "first paragraph here\nstill the first\n\nsecond paragraph here\nstill the second\n\nthird one"
		pieces := splitMarkdown(text, 60)
		checkPieces(t, pieces, 60)
		assert.Equal(t, []string{"first paragraph here\nstill the first", "second paragraph here\nstill the second\n\nthird one"}, pieces)
	})

	t.Run("cuts between lines when there is no blank line", func(t *testing.T) {
		text := strings.TrimSpace(strings.Repeat("a line of text\n", 10))
		pieces := splitMarkdown(text, 50)
		checkPieces(t, pieces, 50)
		assert.Equal(t, text, strings.Join(pieces, "\n"), "the lines are all there, in order")
	})

	t.Run("cuts a long line at a space", func(t *testing.T) {
		text := strings.TrimSpace(strings.Repeat("word ", 40))
		pieces := splitMarkdown(text, 50)
		checkPieces(t, pieces, 50)
		assert.Equal(t, strings.Fields(text), strings.Fields(strings.Join(pieces, " ")), "no word is cut or lost")
	})

	t.Run("cuts a line without spaces where it must", func(t *testing.T) {
		text := strings.Repeat("x", 130)
		pieces := splitMarkdown(text, 50)
		checkPieces(t, pieces, 50)
		assert.Equal(t, text, strings.Join(pieces, ""))
	})

	t.Run("closes a code block and opens it again", func(t *testing.T) {
		var code []string
		for i := range 12 {
			code = append(code, "line "+string(rune('a'+i))+" of code")
		}
		text := "Here is the diff:\n\n```diff\n" + strings.Join(code, "\n") + "\n```\n\nThat is all."
		pieces := splitMarkdown(text, 80)
		checkPieces(t, pieces, 80)
		require.Greater(t, len(pieces), 2)

		var got []string
		for i, p := range pieces {
			if i > 0 && i < len(pieces)-1 {
				assert.True(t, strings.HasPrefix(p, "```diff\n"), "piece %d reopens the block with its language:\n%s", i, p)
			}
			for line := range strings.SplitSeq(p, "\n") {
				if strings.HasPrefix(line, "line ") {
					got = append(got, line)
				}
			}
		}
		assert.Equal(t, code, got, "every line of code is there once, in order")
		assert.True(t, strings.HasSuffix(pieces[len(pieces)-1], "That is all."))
	})

	t.Run("cuts a long line of code without touching it", func(t *testing.T) {
		long := strings.Repeat("ab ", 40) // 120 characters with spaces
		text := "```\n" + long + "\n```"
		pieces := splitMarkdown(text, 50)
		checkPieces(t, pieces, 50)
		var code strings.Builder
		for _, p := range pieces {
			for line := range strings.SplitSeq(p, "\n") {
				if _, isFence := parseFence(line); !isFence {
					code.WriteString(line)
				}
			}
		}
		assert.Equal(t, long, code.String(), "spaces in code survive")
	})

	t.Run("closes a block the text leaves open", func(t *testing.T) {
		text := "```\n" + strings.TrimSpace(strings.Repeat("code line\n", 20))
		pieces := splitMarkdown(text, 60)
		checkPieces(t, pieces, 60)
	})

	t.Run("a post-sized text", func(t *testing.T) {
		var b strings.Builder
		for i := range 400 {
			b.WriteString("Paragraph with some words in it, number ")
			b.WriteString(strings.Repeat("x", i%7))
			b.WriteString(".\n\n")
			if i%50 == 10 {
				b.WriteString("```go\n" + strings.Repeat("fmt.Println(\"é\")\n", 300) + "```\n\n")
			}
		}
		pieces := splitMarkdown(b.String(), maxPostRunes)
		checkPieces(t, pieces, maxPostRunes)
		assert.Greater(t, len(pieces), 2)
		assert.Equal(t, strings.Count(b.String(), "Paragraph"), strings.Count(strings.Join(pieces, "\n"), "Paragraph"))
		assert.Equal(t, strings.Count(b.String(), "Println"), strings.Count(strings.Join(pieces, "\n"), "Println"))
	})
}
