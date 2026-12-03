package teams

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/surfaces/chat"
)

func TestToTeams(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		in       string
		extended string
		classic  string // empty: the same as extended
	}{
		{"plain text", "All tests pass.", "All tests pass.", ""},
		{"emphasis passes through", "**bold**, *italic*, _italic_ and ~~gone~~", "**bold**, *italic*, _italic_ and ~~gone~~", ""},
		{"code spans are verbatim", "run `a < b && c` then `` x`y ``", "run `a < b && c` then `` x`y ``", ""},
		{"an unmatched backtick is text", "a ` b < c", "a ` b &lt; c", ""},
		{"links pass through", "see [the PR](https://forge.example.com/a/b/pulls/7 \"title\")", "see [the PR](https://forge.example.com/a/b/pulls/7)", ""},
		{"a link's query is not escaped", "[a & b](https://example.com/?a=1&b=2)", "[a &amp; b](https://example.com/?a=1&b=2)", ""},
		{"an image becomes a link", "![build status](https://ci.example.com/badge.png)", "[build status](https://ci.example.com/badge.png)", ""},
		{"an image without a label", "![](https://ci.example.com/badge.png)", "[https://ci.example.com/badge.png](https://ci.example.com/badge.png)", ""},
		{"an autolink becomes a link", "at <https://kojo.example.com/s/1>.", "at [https://kojo.example.com/s/1](https://kojo.example.com/s/1).", ""},
		{"a mail address", "write <mailto:ana@example.com>", "write [ana@example.com](mailto:ana@example.com)", ""},
		{"a relative link is written out", "see [the docs](docs/setup.md) and [x](x)", "see the docs (docs/setup.md) and x", ""},
		{"HTML is escaped", "<b>bold</b> & <img src=\"https://evil.example/p.png\">", "&lt;b>bold&lt;/b> &amp; &lt;img src=\"https://evil.example/p.png\">", ""},
		{"a forged mention is escaped", "<at>Everyone</at> look", "&lt;at>Everyone&lt;/at> look", ""},
		{"an entity is shown as written", "&lt;script&gt;", "&amp;lt;script&amp;gt;", ""},

		{"lines of a paragraph break", "one\ntwo\nthree", "one  \ntwo  \nthree", ""},
		{"paragraphs stay", "one\n\ntwo", "one\n\ntwo", ""},
		{"a hard break is kept", "one  \ntwo\\\nthree", "one  \ntwo\\\nthree", ""},
		{"windows line ends", "one\r\ntwo", "one  \ntwo", ""},

		{"headings", "# One\n## Two ##\ntext", "# One\n## Two\n\ntext", ""},
		{"a deep heading", "#### Details", "#### Details", "**Details**"},
		{"a deep heading with bold", "##### The **risk**", "##### The **risk**", "**The risk**"},
		{"not a heading", "#12 is fixed", "#12 is fixed", ""},

		{"a list after text", "Reasons:\n- one\n* two\n+ three", "Reasons:\n\n- one\n- two\n- three", ""},
		{"text after a list", "- one\n- two\nDone.", "- one\n- two\n\nDone.", ""},
		{"a continued item", "- one\n  more of one\n- two", "- one  \n  more of one\n- two", ""},
		{"a nested list", "- one\n  - inner\n- two", "- one\n  - inner\n- two", ""},
		{"an ordered list", "1. one\n2) two", "1. one\n2. two", ""},
		{"a task list", "- [x] built\n- [ ] deployed", "- [x] built\n- [ ] deployed", "- ☑ built\n- ☐ deployed"},

		{"a quote", "> one\n> two\nafter", "> one  \n> two\n\nafter", ""},
		{"a quote with a gap", "> one\n>\n> two", "> one\n>\n> two", ""},
		{"an alert", "> [!WARNING]\n> This is a **draft**.", "> **Warning**  \n> This is a **draft**.", ""},
		{"a rule", "above\n\n* * *\n\nbelow", "above\n\n---\n\nbelow", ""},

		{"a code block is verbatim", "```go\nif a < b && c {\n\t**x**\n}\n```", "```go\nif a < b && c {\n\t**x**\n}\n```", ""},
		{"a code block after text", "Run:\n```sh\nmake all\n```\nThen push.", "Run:\n\n```sh\nmake all\n```\n\nThen push.", ""},
		{"the language is one word", "``` js title=\"x\"\n1\n```", "```js\n1\n```", ""},
		{"a tilde fence", "~~~\na\n~~~", "```\na\n```", ""},
		{"backticks inside the code", "````md\n```go\nx\n```\n````", "````md\n```go\nx\n```\n````", ""},
		{"an unclosed code block", "```\nx < y", "```\nx < y\n```", ""},
		{"a table", "| a | b |\n|---|:-:|\n| 1 | <2> |", "| a | b |\n|---|:-:|\n| 1 | &lt;2> |", "```\n| a | b |\n|---|:-:|\n| 1 | <2> |\n```"},
		{"a table after text", "Results:\n| a | b |\n|---|---|\n| 1 | 2 |\ndone", "Results:\n\n| a | b |\n|---|---|\n| 1 | 2 |\n\ndone", "Results:\n\n```\n| a | b |\n|---|---|\n| 1 | 2 |\n```\n\ndone"},
		{"pipes without a separator are text", "| not | a table |", "| not | a table |", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.extended, toTeams(tt.in, true))
			classic := tt.classic
			if classic == "" {
				classic = tt.extended
			}
			assert.Equal(t, classic, toTeams(tt.in, false), "without extended Markdown")
		})
	}
}

// TestToTeamsOnWhatTheCoreSends converts a message of the shape the engine
// posts when it asks to merge: a link, a risk line and reasons.
func TestToTeamsOnWhatTheCoreSends(t *testing.T) {
	t.Parallel()
	in := "https://forge.example.com/acme/api/pulls/7\nRisk **medium** (0.45)\n- touches `internal/auth`\n- no test changed\nIt merges once the required checks are green.\n\n[Session](https://kojo.example.com/sessions/s_1)"

	got := toTeams(in, true)

	assert.Equal(t, strings.Join([]string{
		"https://forge.example.com/acme/api/pulls/7  ",
		"Risk **medium** (0.45)",
		"",
		"- touches `internal/auth`",
		"- no test changed",
		"",
		"It merges once the required checks are green.",
		"",
		"[Session](https://kojo.example.com/sessions/s_1)",
	}, "\n"), got)
}

func TestSplitMarkdown(t *testing.T) {
	t.Parallel()

	t.Run("nothing to send", func(t *testing.T) {
		t.Parallel()
		assert.Nil(t, splitMarkdown(" \n\n ", 100))
	})

	t.Run("a short text is one chunk", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, []string{"one\n\ntwo"}, splitMarkdown("\none\n\ntwo\n", 100))
	})

	t.Run("cuts at a blank line", func(t *testing.T) {
		t.Parallel()
		first := strings.Repeat("a", 60)
		second := strings.Repeat("b", 60)
		third := strings.Repeat("c", 60)

		chunks := splitMarkdown(first+"\n"+second+"\n\n"+third, 150)

		assert.Equal(t, []string{first + "\n" + second, third}, chunks)
	})

	t.Run("a code block is closed and reopened with its language", func(t *testing.T) {
		t.Parallel()
		var lines []string
		for range 30 {
			lines = append(lines, strings.Repeat("x", 20))
		}
		text := "Output:\n\n```sh\n" + strings.Join(lines, "\n") + "\n```\n\nDone."

		chunks := splitMarkdown(text, 200)

		require.Greater(t, len(chunks), 2)
		var code []string
		for i, c := range chunks {
			assert.LessOrEqual(t, units(c), 200, "chunk %d", i)
			assert.Zero(t, strings.Count(c, "```")%2, "chunk %d leaves a code block open:\n%s", i, c)
			if i > 0 && i < len(chunks)-1 {
				assert.True(t, strings.HasPrefix(c, "```sh\n"), "chunk %d reopens the block:\n%s", i, c)
			}
			for _, l := range strings.Split(c, "\n") {
				if strings.HasPrefix(l, "x") {
					code = append(code, l)
				}
			}
		}
		assert.Equal(t, lines, code, "no line of code is lost or repeated")
		assert.True(t, strings.HasSuffix(chunks[len(chunks)-1], "Done."))
	})

	t.Run("a fence that was only just opened moves to the next chunk", func(t *testing.T) {
		t.Parallel()
		text := strings.Repeat("a", 90) + "\n```\n" + strings.Repeat("b", 80) + "\n```"

		chunks := splitMarkdown(text, 100)

		require.Len(t, chunks, 2)
		assert.Equal(t, strings.Repeat("a", 90), chunks[0])
		assert.Equal(t, "```\n"+strings.Repeat("b", 80)+"\n```", chunks[1])
	})

	t.Run("a line longer than a message is cut at a space", func(t *testing.T) {
		t.Parallel()
		word := strings.Repeat("w", 9)
		text := strings.TrimSpace(strings.Repeat(word+" ", 60))

		chunks := splitMarkdown(text, 120)

		require.Greater(t, len(chunks), 1)
		for i, c := range chunks {
			assert.LessOrEqual(t, units(c), 120, "chunk %d", i)
			for _, w := range strings.Fields(c) {
				assert.Equal(t, word, w, "no word is cut")
			}
		}
		assert.Equal(t, 60, len(strings.Fields(strings.Join(chunks, " "))))
	})

	t.Run("lengths are counted in UTF-16 units", func(t *testing.T) {
		t.Parallel()
		text := strings.Repeat("😀", 100) // two units each
		chunks := splitMarkdown(text, 120)
		require.Greater(t, len(chunks), 1)
		for _, c := range chunks {
			assert.LessOrEqual(t, units(c), 120)
			assert.True(t, strings.ToValidUTF8(c, "") == c, "no character is cut in half")
		}
		assert.Equal(t, text, strings.Join(chunks, ""))
	})

	t.Run("a long message of the real size", func(t *testing.T) {
		t.Parallel()
		paragraph := strings.Repeat("The quick brown fox jumps over the lazy dog. ", 20)
		text := strings.TrimSpace(strings.Repeat(paragraph+"\n\n", 40))

		chunks := splitMarkdown(toTeams(text, true), maxMessageText)

		require.Len(t, chunks, 4)
		for _, c := range chunks {
			assert.LessOrEqual(t, units(c), maxMessageText)
		}
	})
}

func TestTruncate(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "short", truncate("short", 10))
	assert.Equal(t, "exactly 10", truncate("exactly 10", 10))
	assert.Equal(t, "a long se…", truncate("a long sentence", 10))
	assert.Equal(t, "word…", truncate("word      and more", 10), "no space before the ellipsis")
	assert.Equal(t, "😀😀…", truncate("😀😀😀😀", 5), "an emoji is two units and is never cut")
	assert.Equal(t, 3, units("a😀"))
}

func TestApprovalCard(t *testing.T) {
	t.Parallel()
	ap := chat.Approval{
		ID:    "ap_01J",
		Title: "Open a pull request?",
		Text:  "Fixes the queue.\n\n2 file(s), +10 −3 · risk **low** (0.10)\n- only tests and `internal/queue` changed",
		Options: []chat.Option{
			{Value: "approve", Label: "Approve", Style: "primary"},
			{Value: "deny", Label: "Deny", Style: "danger"},
		},
	}

	card, err := approvalCard(ap, true, "")
	require.NoError(t, err)

	assert.Equal(t, "AdaptiveCard", card["type"])
	assert.Equal(t, "1.4", card["version"])
	body := card["body"].([]any)
	require.Len(t, body, 3)
	assert.Equal(t, map[string]any{"type": "TextBlock", "text": "Open a pull request?", "weight": "Bolder", "size": "Medium", "wrap": true}, body[0])
	assert.Equal(t, map[string]any{
		"type": "TextBlock", "wrap": true,
		"text": "Fixes the queue.\n\n2 file(s), +10 −3 · risk **low** (0.10)\n\n- only tests and `internal/queue` changed",
	}, body[1])

	set := body[2].(map[string]any)
	assert.Equal(t, "ActionSet", set["type"], "the buttons sit in an ActionSet, where every client honours a fallback")
	actions := set["actions"].([]any)
	require.Len(t, actions, 2)
	data := cardData{Kojo: &cardChoice{Approval: "ap_01J", Value: "approve"}}
	assert.Equal(t, map[string]any{
		"type": "Action.Execute", "title": "Approve", "verb": "kojo.approval", "style": "positive", "data": data,
		"fallback": map[string]any{"type": "Action.Submit", "title": "Approve", "style": "positive", "data": data},
	}, actions[0])
	deny := actions[1].(map[string]any)
	assert.Equal(t, "destructive", deny["style"])
	assert.Equal(t, cardData{Kojo: &cardChoice{Approval: "ap_01J", Value: "deny"}}, deny["data"])

	t.Run("resolved", func(t *testing.T) {
		t.Parallel()
		card, err := approvalCard(ap, false, "Approved by **Ana Ruiz**")
		require.NoError(t, err)
		body := card["body"].([]any)
		require.Len(t, body, 3)
		assert.Equal(t, map[string]any{
			"type": "TextBlock", "text": "Approved by **Ana Ruiz**", "wrap": true, "isSubtle": true, "separator": true, "spacing": "Medium",
		}, body[2])
		assert.NotContains(t, mustJSON(t, card), "Action.", "a decided card has no buttons")
	})

	t.Run("resolved without an outcome only loses its buttons", func(t *testing.T) {
		t.Parallel()
		card, err := approvalCard(ap, false, " ")
		require.NoError(t, err)
		assert.Len(t, card["body"].([]any), 2)
	})

	t.Run("defaults", func(t *testing.T) {
		t.Parallel()
		card, err := approvalCard(chat.Approval{ID: "ap_1"}, true, "")
		require.NoError(t, err)
		body := card["body"].([]any)
		require.Len(t, body, 2)
		assert.Equal(t, "Approval needed", body[0].(map[string]any)["text"])
		actions := body[1].(map[string]any)["actions"].([]any)
		require.Len(t, actions, 2)
		assert.Equal(t, "Approve", actions[0].(map[string]any)["title"])
		assert.Equal(t, "Deny", actions[1].(map[string]any)["title"])
	})

	t.Run("a button without a label or a style", func(t *testing.T) {
		t.Parallel()
		card, err := approvalCard(chat.Approval{ID: "ap_1", Title: "Pick", Options: []chat.Option{{Value: "later", Label: " "}}}, true, "")
		require.NoError(t, err)
		action := card["body"].([]any)[1].(map[string]any)["actions"].([]any)[0].(map[string]any)
		assert.Equal(t, "later", action["title"])
		assert.NotContains(t, action, "style")
	})

	t.Run("what cannot be asked", func(t *testing.T) {
		t.Parallel()
		many := make([]chat.Option, 7)
		for i := range many {
			many[i] = chat.Option{Value: string(rune('a' + i))}
		}
		for name, bad := range map[string]chat.Approval{
			"no ID":            {Title: "Open PR?"},
			"an empty value":   {ID: "ap_1", Options: []chat.Option{{Label: "Go"}}},
			"a value twice":    {ID: "ap_1", Options: []chat.Option{{Value: "a"}, {Value: "a"}}},
			"too many options": {ID: "ap_1", Options: many},
		} {
			_, err := approvalCard(bad, true, "")
			assert.Error(t, err, name)
		}
	})
}

func TestCardSegments(t *testing.T) {
	t.Parallel()

	t.Run("a TextBlock's Markdown", func(t *testing.T) {
		t.Parallel()
		md := "## Summary\nFixed *one* thing and __another__, ***really***.\n> [!NOTE]\n> quoted `code`\n\n1. first\n2. second\n- [x] done\n- [ ] open\n\n---\nSee ![shot](https://example.com/s.png) and <https://example.com> and <b>."

		segments := cardSegments(md)

		require.Len(t, segments, 1)
		assert.Equal(t, strings.Join([]string{
			"**Summary**",
			"Fixed _one_ thing and **another**, **_really_**.",
			"**Note**",
			"quoted `code`",
			"1. first\n2. second\n- ☑ done\n- ☐ open",
			"———",
			"See [shot](https://example.com/s.png) and [https://example.com](https://example.com) and <b>.",
		}, "\n\n"), segments[0].(map[string]any)["text"])
	})

	t.Run("code is monospace, line by line", func(t *testing.T) {
		t.Parallel()
		segments := cardSegments("Before\n```go\nfunc f() {\n\treturn **x**\n\n}\n```\nAfter")

		require.Len(t, segments, 3)
		assert.Equal(t, "Before", segments[0].(map[string]any)["text"])
		assert.Equal(t, "After", segments[2].(map[string]any)["text"])
		code := segments[1].(map[string]any)
		assert.Equal(t, "Container", code["type"])
		assert.Equal(t, "emphasis", code["style"])
		var lines []string
		for _, item := range code["items"].([]any) {
			block := item.(map[string]any)
			assert.Equal(t, "RichTextBlock", block["type"])
			run := block["inlines"].([]any)[0].(map[string]any)
			assert.Equal(t, "Monospace", run["fontType"])
			lines = append(lines, run["text"].(string))
		}
		assert.Equal(t, []string{"func f() {", "    return **x**", " ", "}"}, lines, "indentation and empty lines survive, Markdown is not applied")
	})

	t.Run("a table is shown as written", func(t *testing.T) {
		t.Parallel()
		segments := cardSegments("| a | b |\n|---|---|\n| 1 | 2 |")
		require.Len(t, segments, 1)
		assert.Len(t, segments[0].(map[string]any)["items"], 3)
	})

	t.Run("a long code block is cut", func(t *testing.T) {
		t.Parallel()
		segments := cardSegments("```\n" + strings.Repeat("line\n", 100) + "```")
		require.Len(t, segments, 1)
		items := segments[0].(map[string]any)["items"].([]any)
		require.Len(t, items, maxCardCodeLines+1)
		assert.Equal(t, "…", items[maxCardCodeLines].(map[string]any)["inlines"].([]any)[0].(map[string]any)["text"])
	})

	t.Run("a long text is cut", func(t *testing.T) {
		t.Parallel()
		card, err := approvalCard(chat.Approval{ID: "ap_1", Text: strings.Repeat("word ", 5000)}, true, "")
		require.NoError(t, err)
		text := card["body"].([]any)[0].(map[string]any)["text"].(string)
		assert.LessOrEqual(t, units(text), maxCardText)
		assert.True(t, strings.HasSuffix(text, "…"))
	})

	assert.Empty(t, cardSegments(" \n "))
}

func TestLRU(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	c := newLRU[string, int](2, time.Minute, func() time.Time { return now })

	assert.True(t, c.addIfAbsent("a", 1))
	assert.False(t, c.addIfAbsent("a", 9), "a is there already")
	c.put("b", 2)
	v, ok := c.get("a") // a is now the most recently used
	assert.True(t, ok)
	assert.Equal(t, 1, v)

	c.put("c", 3) // evicts b, the least recently used
	_, ok = c.get("b")
	assert.False(t, ok)
	_, ok = c.get("a")
	assert.True(t, ok)
	assert.Equal(t, 2, c.size())

	c.remove("a")
	assert.True(t, c.addIfAbsent("a", 4), "a was forgotten")
	c.put("a", 5)
	v, _ = c.get("a")
	assert.Equal(t, 5, v)

	// Entries expire.
	now = now.Add(2 * time.Minute)
	_, ok = c.get("a")
	assert.False(t, ok)
	assert.True(t, c.addIfAbsent("c", 6), "c expired")

	// A cache never holds less than one entry, and without a TTL keeps it.
	one := newLRU[string, int](0, 0, func() time.Time { return now })
	one.put("x", 1)
	now = now.Add(1000 * time.Hour)
	_, ok = one.get("x")
	assert.True(t, ok)
	one.put("y", 2)
	_, ok = one.get("x")
	assert.False(t, ok)
}
