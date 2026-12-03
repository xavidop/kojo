package slack

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestToMrkdwn(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "plain text", in: "nothing special", want: "nothing special"},
		{name: "bold with asterisks", in: "this is **important**", want: "this is *important*"},
		{name: "bold with underscores", in: "this is __important__", want: "this is *important*"},
		{name: "italic with asterisks", in: "this is *subtle*", want: "this is _subtle_"},
		{name: "italic with underscores", in: "this is _subtle_", want: "this is _subtle_"},
		{name: "bold and italic", in: "***both***", want: "*_both_*"},
		{name: "italic inside bold", in: "**a *b* c**", want: "*a _b_ c*"},
		{name: "two bolds on a line", in: "**one** and **two**", want: "*one* and *two*"},
		{name: "two italics on a line", in: "*one* *two*", want: "_one_ _two_"},
		{name: "strikethrough", in: "~~gone~~", want: "~gone~"},
		{name: "arithmetic is not emphasis", in: "2 * 3 * 4 and 2*3*4", want: "2 * 3 * 4 and 2*3*4"},
		{name: "snake case is not emphasis", in: "set max_retry_count and my__dunder__name", want: "set max_retry_count and my__dunder__name"},

		{name: "link", in: "see [the PR](https://example.com/pr/1)", want: "see <https://example.com/pr/1|the PR>"},
		{name: "link with a title", in: `[docs](https://example.com "Docs")`, want: "<https://example.com|docs>"},
		{name: "link with a query", in: "[q](https://example.com/?a=1&b=2)", want: "<https://example.com/?a=1&amp;b=2|q>"},
		{name: "link with a bold label", in: "[**bold**](https://example.com)", want: "<https://example.com|bold>"},
		{name: "bold link", in: "**[PR 7](https://example.com/7)**", want: "*<https://example.com/7|PR 7>*"},
		{name: "image", in: "![diagram](https://example.com/d.png)", want: "<https://example.com/d.png|diagram>"},
		{name: "autolink", in: "<https://example.com/x>", want: "<https://example.com/x>"},
		{name: "mail link", in: "[ana](mailto:ana@example.com)", want: "<mailto:ana@example.com|ana>"},
		{name: "relative link", in: "edit [main.go](cmd/main.go)", want: "edit main.go (cmd/main.go)"},
		{name: "bare URL is left alone", in: "see https://example.com/a_b_c", want: "see https://example.com/a_b_c"},

		{name: "heading", in: "# Summary", want: "*Summary*"},
		{name: "deep heading", in: "### Next steps ###", want: "*Next steps*"},
		{name: "heading with bold", in: "## **Result**: ok", want: "*Result: ok*"},
		{name: "hashtag is not a heading", in: "#release went out", want: "#release went out"},

		{name: "bullets", in: "- one\n* two\n+ three", want: "• one\n• two\n• three"},
		{name: "nested bullets", in: "- one\n  - inner **bold**", want: "• one\n  • inner *bold*"},
		{name: "numbered list", in: "1. one\n2) two", want: "1. one\n2. two"},
		{name: "task list", in: "- [ ] todo\n- [x] done", want: "• ☐ todo\n• ☑ done"},
		{name: "quote", in: "> said **this**", want: "> said *this*"},
		{name: "rule", in: "above\n\n---\n\nbelow", want: "above\n\n──────────\n\nbelow"},

		{name: "inline code is verbatim", in: "run `go test **./...**` now", want: "run `go test **./...**` now"},
		{name: "inline code is escaped", in: "use `a < b && c`", want: "use `a &lt; b &amp;&amp; c`"},
		{name: "double backticks", in: "the `` `tick` `` char", want: "the ``tick`` char"},
		{name: "unmatched backtick", in: "a ` b **c**", want: "a ` b *c*"},
		{
			name: "code fence loses its language and keeps its content",
			in:   "before\n```go\nif a < b && *p == **q {\n\t// **not bold**\n}\n```\nafter **bold**",
			want: "before\n```\nif a &lt; b &amp;&amp; *p == **q {\n\t// **not bold**\n}\n```\nafter *bold*",
		},
		{name: "tilde fence", in: "~~~\n# not a heading\n~~~", want: "```\n# not a heading\n```"},
		{name: "indented fence in a list", in: "- step\n  ```sh\n  make *all*\n  ```", want: "• step\n```\n  make *all*\n```"},
		{name: "unterminated fence is closed", in: "```\ncode", want: "```\ncode\n```"},
		{
			name: "table becomes a code block",
			in:   "| job | status |\n|-----|--------|\n| lint | **ok** |\n\ndone",
			want: "```\n| job | status |\n|-----|--------|\n| lint | **ok** |\n```\n\ndone",
		},

		{name: "escaping", in: "a < b && b > c", want: "a &lt; b &amp;&amp; b &gt; c"},
		{name: "user mention is kept", in: "ask <@U123ABC> or <@W9>", want: "ask <@U123ABC> or <@W9>"},
		{name: "channel reference is kept", in: "in <#C123|build> and <#C456>", want: "in <#C123|build> and <#C456>"},
		{name: "broadcast is defused", in: "<!channel> wake up <!here>", want: "&lt;!channel&gt; wake up &lt;!here&gt;"},
		{name: "html is escaped", in: "<b>bold</b>", want: "&lt;b&gt;bold&lt;/b&gt;"},
		{name: "windows line endings", in: "one\r\ntwo", want: "one\ntwo"},
		{name: "empty", in: "", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, toMrkdwn(tt.in))
		})
	}
}

func TestSplitMrkdwn(t *testing.T) {
	t.Parallel()

	t.Run("short text is one chunk", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, []string{"hello\nworld"}, splitMrkdwn("\nhello\nworld\n\n", 100))
		assert.Empty(t, splitMrkdwn(" \n\n ", 100))
	})

	t.Run("cuts between lines", func(t *testing.T) {
		t.Parallel()
		lines := make([]string, 40)
		for i := range lines {
			lines[i] = strings.Repeat("x", 9) // 10 units with its newline
		}
		chunks := splitMrkdwn(strings.Join(lines, "\n"), 100)
		require.Greater(t, len(chunks), 1)
		for _, c := range chunks {
			assert.LessOrEqual(t, units(c), 100)
			for l := range strings.SplitSeq(c, "\n") {
				assert.Equal(t, strings.Repeat("x", 9), l, "no line is cut")
			}
		}
		assert.Equal(t, strings.Join(lines, "\n"), strings.Join(chunks, "\n"), "nothing is lost")
	})

	t.Run("prefers a paragraph break", func(t *testing.T) {
		t.Parallel()
		first := strings.Repeat("a", 30) + "\n" + strings.Repeat("b", 30)
		second := strings.Repeat("c", 30) + "\n" + strings.Repeat("d", 30)
		chunks := splitMrkdwn(first+"\n\n"+second, 100)
		assert.Equal(t, []string{first, second}, chunks)
	})

	t.Run("closes and reopens a code block", func(t *testing.T) {
		t.Parallel()
		code := make([]string, 30)
		for i := range code {
			code[i] = strings.Repeat("c", 9)
		}
		text := "intro\n```\n" + strings.Join(code, "\n") + "\n```\noutro"
		chunks := splitMrkdwn(text, 100)
		require.Greater(t, len(chunks), 2)

		var got []string
		for i, c := range chunks {
			assert.LessOrEqual(t, units(c), 100, "chunk %d", i)
			assert.Zero(t, strings.Count(c, "```")%2, "chunk %d has balanced fences: %q", i, c)
			assert.NotContains(t, c, "```\n```", "chunk %d has no empty code block", i)
			for l := range strings.SplitSeq(c, "\n") {
				if l != "```" {
					got = append(got, l)
				}
			}
		}
		want := append(append([]string{"intro"}, code...), "outro")
		assert.Equal(t, want, got, "every line survives, in order")
	})

	t.Run("cuts a line that is too long", func(t *testing.T) {
		t.Parallel()
		words := strings.TrimSpace(strings.Repeat("word ", 100))
		chunks := splitMrkdwn(words, 60)
		require.Greater(t, len(chunks), 1)
		for _, c := range chunks {
			assert.LessOrEqual(t, units(c), 60)
			assert.False(t, strings.HasPrefix(c, " ") || strings.HasSuffix(c, " "), "cut at a space: %q", c)
		}
		assert.Equal(t, words, strings.Join(chunks, " "))

		solid := strings.Repeat("x", 250)
		chunks = splitMrkdwn(solid, 60)
		assert.Equal(t, solid, strings.Join(chunks, ""))
	})

	t.Run("counts astral characters twice", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, 2, units("🏭"))
		assert.Equal(t, 2, units("工場"))
		chunks := splitMrkdwn(strings.Repeat("🏭", 100), 60)
		for _, c := range chunks {
			assert.LessOrEqual(t, units(c), 60)
			assert.True(t, strings.HasPrefix(c, "🏭"), "no character is cut in half")
		}
		assert.Equal(t, strings.Repeat("🏭", 100), strings.Join(chunks, ""))
	})
}

func TestTruncate(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "short", truncate("short", 10))
	assert.Equal(t, "exactly 10", truncate("exactly 10", 10))
	assert.Equal(t, "a long se…", truncate("a long sentence", 10))
	assert.Equal(t, "🏭🏭…", truncate("🏭🏭🏭🏭", 6))
}

func TestFromSlackText(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "plain", in: "hello", want: "hello"},
		{name: "entities", in: "a &lt; b &amp;&amp; c &gt; d", want: "a < b && c > d"},
		{name: "escaped entity stays literal", in: "write &amp;lt; for less-than", want: "write &lt; for less-than"},
		{name: "bare link", in: "see <https://example.com/x?a=1&amp;b=2>", want: "see https://example.com/x?a=1&b=2"},
		{name: "labelled link", in: "see <https://example.com|the docs>", want: "see [the docs](https://example.com)"},
		{name: "autolinked domain", in: "<http://example.com|example.com> is down", want: "http://example.com is down"},
		{name: "mail", in: "<mailto:ana@example.com|ana@example.com>", want: "ana@example.com"},
		{name: "channel", in: "in <#C123|build>", want: "in #build"},
		{name: "other user", in: "ask <@U2BOB>", want: "ask <@U2BOB>"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, fromSlackText(tt.in))
		})
	}
}

func TestStripMention(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		text string
		bot  string
		want string
	}{
		{name: "leading mention", text: "<@U0BOT> fix the build", bot: "U0BOT", want: "fix the build"},
		{name: "mention with a label", text: "<@U0BOT|kojo> fix the build", bot: "U0BOT", want: "fix the build"},
		{name: "mention and a colon", text: "<@U0BOT>: fix the build", bot: "U0BOT", want: "fix the build"},
		{name: "mention in the middle", text: "hey <@U0BOT> fix the build", bot: "U0BOT", want: "hey fix the build"},
		{name: "mention at the end", text: "fix the build <@U0BOT>", bot: "U0BOT", want: "fix the build"},
		{name: "mentioned twice", text: "<@U0BOT> ping <@U0BOT>", bot: "U0BOT", want: "ping"},
		{name: "other users stay", text: "<@U0BOT> ask <@U2BOB>", bot: "U0BOT", want: "ask <@U2BOB>"},
		{name: "only the mention", text: "<@U0BOT>", bot: "U0BOT", want: ""},
		{name: "no mention", text: "  status?  ", bot: "U0BOT", want: "status?"},
		{name: "a colon that is the user's", text: ":wave: hello", bot: "U0BOT", want: ":wave: hello"},
		{name: "unknown bot: leading mention goes", text: "<@U0BOT> ask <@U2BOB>", bot: "", want: "ask <@U2BOB>"},
		{name: "unknown bot: later mentions stay", text: "ask <@U2BOB> now", bot: "", want: "ask <@U2BOB> now"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, stripMention(tt.text, tt.bot))
		})
	}
}
